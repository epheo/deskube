/*
Copyright 2025 Thibaut Lapierre.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// Sunshine keeps the clients it paired in the home: unremoved, they
// stream and control the owner's sessions. spec.owner is set once, so
// a home holds clients its owner did not pair in two cases alone: a
// first owner, on a desktop someone paired clients on by hand, and a
// desktop made again on the home one of its name, deleted with
// orphans, left.

// unpairing says whether the desktop is closed to clients: Sunshine may
// hold others than the owner's. mark is the owner's, clientsMark.
// A first owner's desktop, once closed, stays closed until its list is
// read: those it finds are marked clientsBeforeOwner.
func unpairing(vdi *vdiv1alpha1.VdiInstance, mark string) bool {
	st := vdi.Status
	if st.ClientsOf != "" && st.ClientsOf != mark {
		return true
	}
	return firstOwner(vdi) && meta.IsStatusConditionTrue(st.Conditions, ConditionUnpairPending)
}

// settled says Sunshine holds the owner's clients alone, the desktop open.
func settled(vdi *vdiv1alpha1.VdiInstance, mark string) bool {
	return !unpairing(vdi, mark) && vdi.Status.ClientsOf == mark
}

// firstOwner is an owner on a desktop no owner had: an admin may have
// paired clients by hand, through the web UI, before.
func firstOwner(vdi *vdiv1alpha1.VdiInstance) bool {
	return vdi.Status.ClientsOf == "" && vdi.Spec.Owner != ""
}

// closeToFormerClients runs before any step that may end the pass
// early: a missing class would leave the former owner's clients
// streaming.
func (r *VdiInstanceReconciler) closeToFormerClients(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, mark string,
) error {
	st := &vdi.Status
	if st.ClientsOf == "" && meta.FindStatusCondition(st.Conditions, ConditionUnpairPending) == nil {
		clientsOf, adopting, known, err := r.adoptedClients(ctx, vdi)
		switch {
		case err != nil:
			return err
		case adopting && known:
			before := vdi.DeepCopy()
			st.ClientsOf = clientsOf
			if err := r.Status().Patch(ctx, vdi, client.MergeFrom(before)); err != nil {
				return err
			}
		case adopting && firstOwner(vdi):
			// A home no owner recorded: someone may have paired clients by hand.
			setCondition(vdi, ConditionUnpairPending, true, "ClientsUnlisted", closedToClients)
		}
	}
	if firstOwner(vdi) && meta.FindStatusCondition(st.Conditions, ConditionUnpairPending) == nil {
		// No pass of this operator wrote the condition: a new desktop, whose
		// Sunshine never ran, or one from before clientsOf, whose clients
		// are its owner's. Stored at once, so no pass takes a later owner.
		before := vdi.DeepCopy()
		st.ClientsOf = mark
		return r.Status().Patch(ctx, vdi, client.MergeFrom(before))
	}
	// Sunshine answered last pass: the list comes at the pass's end, and
	// a warm desktop's first holder neither waits nor sees it close.
	if firstOwner(vdi) && !unpairing(vdi, mark) &&
		!meta.IsStatusConditionTrue(st.Conditions, ConditionStreamingReady) {
		setCondition(vdi, ConditionUnpairPending, true, "ClientsUnlisted", closedToClients)
	}
	if !unpairing(vdi, mark) {
		setCondition(vdi, ConditionUnpairPending, false, "NoFormerClients", "")
		return nil
	}
	// A later step's reason stays: it says why the desktop is still closed.
	if !meta.IsStatusConditionTrue(st.Conditions, ConditionUnpairPending) {
		setCondition(vdi, ConditionUnpairPending, true, "FormerOwnerClients", closedToClients)
	}
	return r.writeNetworkPolicy(ctx, vdi, closedPolicy(vdi.Name, st.BasePort, r.ProbeExternal, r.ManagerNamespace))
}

const (
	closedToClients      = "closed to clients until the former owner's are unpaired"
	restartingToClients  = closedToClients + ": restarting the desktop, the former owner's programs end with its pod"
	reasonAdminAPIFailed = "AdminAPIFailed"
	reasonRestarting     = "Restarting"
	annotationUnpaired   = "vdi.desku.be/unpaired"
)

// unpairFormerClients closes the app, which ends every stream, unpairs
// every client, checks none is left, and changes the admin password.
// Only then does clientsOf take spec.owner, and the desktop open.
func (r *VdiInstanceReconciler) unpairFormerClients(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, result ctrl.Result,
	mark string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("desktop", client.ObjectKeyFromObject(vdi))
	before := vdi.DeepCopy()
	reason, message, again, err := r.unpair(ctx, vdi, settings, log, mark)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason != "" {
		setCondition(vdi, ConditionUnpairPending, true, reason, message)
		if !equality.Semantic.DeepEqual(before.Status, vdi.Status) {
			if err := r.Status().Update(ctx, vdi); err != nil {
				return ctrl.Result{}, err
			}
		}
		// A first owner's desktop closes here when its list fails.
		if err := r.ensureNetworkPolicy(ctx, vdi, settings, mark); err != nil {
			return ctrl.Result{}, err
		}
		if again > 0 && (result.RequeueAfter == 0 || result.RequeueAfter > again) {
			result.RequeueAfter = again
		}
		return result, nil
	}
	// Read before clientsOf moves: a first owner's list that found clients closed the desktop.
	closed := unpairing(vdi, mark)
	vdi.Status.ClientsOf = mark
	setCondition(vdi, ConditionUnpairPending, false, "Unpaired", "")
	if err := r.Status().Update(ctx, vdi); err != nil {
		return ctrl.Result{}, err
	}
	if !closed {
		return result, nil
	}
	// Opened only once clientsOf is stored: a pass that lost it would
	// close the app again, the new owner's session in it.
	if err := r.ensureNetworkPolicy(ctx, vdi, settings, mark); err != nil {
		return ctrl.Result{}, err
	}
	// Ready, and the new owner's pairing request, take a pass.
	result.RequeueAfter = time.Second
	return result, nil
}

// unpair says why the former owner's clients are still there, nothing
// once they are gone, and when to look again, zero to wait for the
// pod's events. The desktop's condition gets no error text: it may hold
// the pod IP, and Argo CD shows it past RBAC; the log gets it.
// Closing the app ends the stream, not the former owner's programs:
// they run on as the desktop user, and could watch the next screen,
// pair a client through the admin API on 127.0.0.1, or rewrite the
// app list. So the pod restarts, after the password changed, and the
// desktop opens on the new one alone.
func (r *VdiInstanceReconciler) unpair(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, log logr.Logger,
	mark string,
) (reason, message string, again time.Duration, err error) {
	if stamp := unpairStamp(vdi); stamp != "" {
		return r.restarted(ctx, vdi, stamp, log)
	}
	if !meta.IsStatusConditionTrue(vdi.Status.Conditions, ConditionStreamingReady) {
		// A stopped desktop stays closed: its next pod starts closed.
		return "SunshineNotRunning", closedToClients + ", once Sunshine runs", 0, nil
	}
	api, why, detail := r.adminAPI(ctx, vdi)
	if api == nil {
		log.Info("cannot unpair the former owner's clients", "cause", detail)
		return reasonAdminAPIFailed, closedToClients + ": " + why, requeueStarting, nil
	}
	if firstOwner(vdi) {
		clients, err := api.PairedClients(ctx)
		if err != nil {
			log.Info("cannot list the clients before a first owner", "cause", err.Error())
			return reasonAdminAPIFailed, closedToClients + ": listing clients failed, retrying", requeueStarting, nil
		}
		if len(clients) == 0 {
			return "", "", 0, nil
		}
		log.Info("clients were paired before the first owner, unpairing them", "clients", len(clients))
		// Closed, and stored as such, before their stream ends. Marked, a
		// retry that lists none, once unpaired, still rotates and restarts.
		vdi.Status.ClientsOf = clientsBeforeOwner
		setCondition(vdi, ConditionUnpairPending, true, "ClientsPairedBefore", closedToClients)
		if err := r.Status().Update(ctx, vdi); err != nil {
			return "", "", 0, err
		}
		if err := r.ensureNetworkPolicy(ctx, vdi, settings, mark); err != nil {
			return "", "", 0, err
		}
	}
	for _, step := range []struct {
		what string
		do   func(context.Context) error
	}{
		{"closing the app", api.CloseApp},
		{"unpairing", api.UnpairAll},
	} {
		if err := step.do(ctx); err != nil {
			log.Info("cannot unpair the former owner's clients", "step", step.what, "cause", err.Error())
			return reasonAdminAPIFailed, closedToClients + ": " + step.what + " failed, retrying", requeueStarting, nil
		}
	}
	if reason, message := unpairedAll(ctx, api, log); reason != "" {
		return reason, message, requeueStarting, nil
	}
	// Still closed: the former owner, who may have read the password with
	// the web UI on, could pair a client through it once open.
	if err := r.rotateAdminPassword(ctx, vdi, api); err != nil {
		log.Info("cannot change the admin password", "cause", err.Error())
		return reasonAdminAPIFailed, closedToClients + ": changing the admin password failed, retrying", requeueStarting, nil
	}
	log.Info("unpaired the former owner's clients, and changed the admin password: restarting the desktop")
	return reasonRestarting, restartingToClients, time.Second, nil
}

// unpairedAll checks Sunshine lists no client.
func unpairedAll(ctx context.Context, api PairingClient, log logr.Logger) (reason, message string) {
	clients, err := api.PairedClients(ctx)
	if err != nil {
		log.Info("cannot unpair the former owner's clients", "step", "listing clients", "cause", err.Error())
		return reasonAdminAPIFailed, closedToClients + ": listing clients failed, retrying"
	}
	if len(clients) > 0 {
		log.Info("clients left after unpairing", "clients", len(clients))
		return "ClientsRemain", closedToClients + ": Sunshine still lists paired clients, retrying"
	}
	return "", ""
}

// restarted waits for the pod the unpair restarted: its own, Ready, and
// its Sunshine on the new password. A client a program of the old pod
// paired meanwhile, through 127.0.0.1, goes too. Every reason here is
// reasonRestarting: another would take the unpair back to its start.
func (r *VdiInstanceReconciler) restarted(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, stamp string, log logr.Logger,
) (reason, message string, again time.Duration, err error) {
	pod, err := r.findPod(ctx, vdi)
	if err != nil {
		return "", "", 0, err
	}
	if pod == nil || !pod.DeletionTimestamp.IsZero() || pod.Annotations[annotationUnpaired] != stamp ||
		!meta.IsStatusConditionTrue(vdi.Status.Conditions, ConditionStreamingReady) {
		return reasonRestarting, restartingToClients, 0, nil
	}
	api, why, detail := r.adminAPI(ctx, vdi)
	if api == nil {
		log.Info("cannot check the restarted desktop", "cause", detail)
		return reasonRestarting, closedToClients + ": " + why, requeueStarting, nil
	}
	clients, err := api.PairedClients(ctx)
	if errors.Is(err, sunshine.ErrUnauthorized) {
		log.Info("the restarted desktop refuses the new admin password")
		return reasonRestarting, closedToClients + ": the restarted desktop refuses the new admin password, retrying",
			requeueStarting, nil
	}
	if err == nil && len(clients) > 0 {
		log.Info("clients paired before the restart, unpairing them", "clients", len(clients))
		if err = api.UnpairAll(ctx); err == nil {
			if _, message := unpairedAll(ctx, api, log); message != "" {
				return reasonRestarting, message, requeueStarting, nil
			}
		}
	}
	if err != nil {
		log.Info("cannot check the restarted desktop", "cause", err.Error())
		return reasonRestarting, closedToClients + ": checking the restarted desktop failed, retrying", requeueStarting, nil
	}
	log.Info("the restarted desktop holds no client, opening it")
	return "", "", 0, nil
}

// unpairStamp names the restart of the unpair under way, once the
// password changed: when the desktop closed. Empty before.
func unpairStamp(vdi *vdiv1alpha1.VdiInstance) string {
	c := meta.FindStatusCondition(vdi.Status.Conditions, ConditionUnpairPending)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != reasonRestarting {
		return ""
	}
	return c.LastTransitionTime.UTC().Format(time.RFC3339)
}

// stampUnpair carries the unpair's restart into the pod template, and
// says whether it did. Kept after: removed, it would restart the pod
// again. A time, not a name: whoever may read pods reads it.
func stampUnpair(vdi *vdiv1alpha1.VdiInstance, template *corev1.PodTemplateSpec) bool {
	stamp := unpairStamp(vdi)
	if stamp == "" || template.Annotations[annotationUnpaired] == stamp {
		return false
	}
	if template.Annotations == nil {
		template.Annotations = map[string]string{}
	}
	template.Annotations[annotationUnpaired] = stamp
	return true
}

// Whose clients Sunshine holds is never a name: the new owner, Argo CD
// viewers of a declared desktop, and whoever may read the namespace's
// volumes would read it. A keyed hash of the owner, the key in the
// admin Secret, which a rotation changes too: a new owner who noted
// the former mark cannot test names against it with the key they get.
// The home records the same mark: it, and Sunshine's state with it,
// outlives a desktop deleted with orphans, and one of the same name
// adopts it.
const (
	annotationClientsOf = "vdi.desku.be/clients-of"
	clientsKeyKey       = "clients-key"
	// clientsBeforeOwner marks clients paired before the first owner: no
	// one's, and no hex mark equals it.
	clientsBeforeOwner = "before-owner"
)

// clientsMark is owner's mark, empty for no owner.
func clientsMark(key []byte, owner string) string {
	if owner == "" {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(owner))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// recordClients writes on the home whose clients it holds, once the
// desktop is open: during an unpair it keeps the former owner's.
func recordClients(vdi *vdiv1alpha1.VdiInstance, pvc *corev1.PersistentVolumeClaim, mark string) {
	if !settled(vdi, mark) {
		return
	}
	if vdi.Status.ClientsOf == "" {
		delete(pvc.Annotations, annotationClientsOf)
		return
	}
	if pvc.Annotations == nil {
		pvc.Annotations = map[string]string{}
	}
	pvc.Annotations[annotationClientsOf] = vdi.Status.ClientsOf
}

// adoptedClients reads, on the first pass, a home a former desktop of
// this name left: the mark it records, and whether there is one. The
// owner's own mark makes the clients theirs; another, or one made with
// a key since lost, differs from the owner's and runs the full path.
func (r *VdiInstanceReconciler) adoptedClients(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (clientsOf string, adopting, known bool, err error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err = r.Get(ctx, client.ObjectKey{Name: homeClaimName(vdi), Namespace: vdi.Namespace}, pvc)
	if apierrors.IsNotFound(err) || (err == nil && metav1.IsControlledBy(pvc, vdi)) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	record := pvc.Annotations[annotationClientsOf]
	return record, true, record != "", nil
}
