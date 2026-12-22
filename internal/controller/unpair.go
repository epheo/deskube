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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// Sunshine keeps the clients it paired in the home: unremoved, they
// stream and control the owner's sessions. spec.owner is set once, and
// a home a desktop of this name, deleted with orphans, left goes to its
// own owner alone, so a first owner, on a desktop someone paired
// clients on by hand, is the one way to clients its owner did not
// pair. A mark that changed with the admin Secret's key is another:
// whose clients they are is then unknown.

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
// early: a missing class would leave those clients streaming.
func (r *VdiInstanceReconciler) closeToFormerClients(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, mark string, unmarkedHome bool,
) error {
	st := &vdi.Status
	if unmarkedHome && firstOwner(vdi) && meta.FindStatusCondition(st.Conditions, ConditionUnpairPending) == nil {
		// A home taken before marks: whose clients it holds is unknown.
		setCondition(vdi, ConditionUnpairPending, true, "ClientsUnlisted", closedToClients)
	}
	if firstOwner(vdi) && meta.FindStatusCondition(st.Conditions, ConditionUnpairPending) == nil {
		// No pass of this operator wrote the condition: a new desktop, whose
		// Sunshine never ran, one on a home its owner left, or one from
		// before clientsOf: the clients are its owner's. Stored at once,
		// so no pass takes a later owner.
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
		setCondition(vdi, ConditionUnpairPending, true, "ClientsUnknown", closedToClients)
	}
	managers, err := r.legacyManagers(ctx, vdi)
	if err != nil {
		return err
	}
	return r.writeNetworkPolicy(ctx, vdi, closedPolicy(vdi.Name, st.BasePort, managers))
}

const (
	closedToClients      = "closed to clients until every paired one is unpaired"
	restartingToClients  = closedToClients + ": restarting the desktop, programs a client left end with its pod"
	restartingForLogin   = closedToClients + ": restarting the desktop on the current admin password"
	reasonAdminAPIFailed = "AdminAPIFailed"
	reasonRestarting     = "Restarting"
	reasonLoginRestart   = "RestartingForLogin"
	reasonHomeRefused    = "HomeRefused"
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
	if closed {
		// Unpaired with the rest.
		vdi.Status.BridgeClient = ""
		meta.RemoveStatusCondition(&vdi.Status.Conditions, ConditionBridgeClient)
	}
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

// unpair says why clients paired before are still there, nothing
// once they are gone, and when to look again, zero to wait for the
// pod's events. The desktop's condition gets no error text: it may hold
// the pod IP, and Argo CD shows it past RBAC; the log gets it.
// Closing the app ends the stream, not the programs a client started:
// they run on as the desktop user, and could watch the next screen,
// pair a client through the admin API on 127.0.0.1, or rewrite the
// app list. So the pod restarts, after the password changed, and the
// desktop opens on the new one alone.
func (r *VdiInstanceReconciler) unpair(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, log logr.Logger,
	mark string,
) (reason, message string, again time.Duration, err error) {
	if stamp := unpairStamp(vdi); stamp != "" {
		if c := meta.FindStatusCondition(vdi.Status.Conditions, ConditionUnpairPending); c.Reason == reasonRestarting {
			return r.restarted(ctx, vdi, stamp, log)
		}
		// Restarted for the current password: the unpair starts over on the new pod.
		if up, err := r.runs(ctx, vdi, stamp); err != nil || !up {
			return reasonLoginRestart, restartingForLogin, 0, err
		}
	}
	if !meta.IsStatusConditionTrue(vdi.Status.Conditions, ConditionStreamingReady) {
		// A stopped desktop stays closed: its next pod starts closed.
		return "SunshineNotRunning", closedToClients + ", once Sunshine runs", 0, nil
	}
	api, why, detail := r.adminAPI(ctx, vdi)
	if api == nil {
		log.Info("cannot unpair Sunshine's clients", "cause", detail)
		return reasonAdminAPIFailed, closedToClients + ": " + why, requeueStarting, nil
	}
	if firstOwner(vdi) {
		clients, err := api.PairedClients(ctx)
		if errors.Is(err, sunshine.ErrUnauthorized) {
			return r.loginRefused(ctx, vdi, log)
		}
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
		err := step.do(ctx)
		if errors.Is(err, sunshine.ErrUnauthorized) {
			return r.loginRefused(ctx, vdi, log)
		}
		if err != nil {
			log.Info("cannot unpair Sunshine's clients", "step", step.what, "cause", err.Error())
			return reasonAdminAPIFailed, closedToClients + ": " + step.what + " failed, retrying", requeueStarting, nil
		}
	}
	if reason, message := unpairedAll(ctx, api, log); reason != "" {
		return reason, message, requeueStarting, nil
	}
	// Still closed: whoever read the password before, with the web UI on,
	// could pair a client through it once open.
	if err := r.rotateAdminPassword(ctx, vdi, api); err != nil {
		log.Info("cannot change the admin password", "cause", err.Error())
		return reasonAdminAPIFailed, closedToClients + ": changing the admin password failed, retrying", requeueStarting, nil
	}
	log.Info("unpaired Sunshine's clients, and changed the admin password: restarting the desktop")
	return reasonRestarting, restartingToClients, time.Second, nil
}

// unpairedAll checks Sunshine lists no client.
func unpairedAll(ctx context.Context, api PairingClient, log logr.Logger) (reason, message string) {
	clients, err := api.PairedClients(ctx)
	if err != nil {
		log.Info("cannot unpair Sunshine's clients", "step", "listing clients", "cause", err.Error())
		return reasonAdminAPIFailed, closedToClients + ": listing clients failed, retrying"
	}
	if len(clients) > 0 {
		log.Info("clients left after unpairing", "clients", len(clients))
		return "ClientsRemain", closedToClients + ": Sunshine still lists paired clients, retrying"
	}
	return "", ""
}

// loginRefused restarts the pod when Sunshine refuses the Secret's
// password, no pending one to try: the Secret was made again, a new
// password in it, and the pod mounts the old one, never refreshed. Once
// per unpair: the pod restarted for it refusing too, it only retries.
func (r *VdiInstanceReconciler) loginRefused(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, log logr.Logger,
) (reason, message string, again time.Duration, err error) {
	pod, err := r.findPod(ctx, vdi)
	if err != nil {
		return "", "", 0, err
	}
	c := meta.FindStatusCondition(vdi.Status.Conditions, ConditionUnpairPending)
	if pod != nil && c != nil && c.Status == metav1.ConditionTrue && pod.Annotations[annotationUnpaired] == loginStamp(c) {
		log.Info("the desktop restarted for the admin password refuses it")
		return reasonAdminAPIFailed, closedToClients + ": Sunshine refuses the admin password, retrying", requeueStarting, nil
	}
	log.Info("Sunshine refuses the admin password, restarting the desktop on the current one")
	return reasonLoginRestart, restartingForLogin, time.Second, nil
}

// runs says whether the desktop's pod is the one stamp restarted, and
// its Sunshine answers.
func (r *VdiInstanceReconciler) runs(ctx context.Context, vdi *vdiv1alpha1.VdiInstance, stamp string) (bool, error) {
	pod, err := r.findPod(ctx, vdi)
	if err != nil {
		return false, err
	}
	return pod != nil && pod.DeletionTimestamp.IsZero() && pod.Annotations[annotationUnpaired] == stamp &&
		meta.IsStatusConditionTrue(vdi.Status.Conditions, ConditionStreamingReady), nil
}

// restarted waits for the pod the unpair restarted: its own, Ready, and
// its Sunshine on the new password. A client a program of the old pod
// paired meanwhile, through 127.0.0.1, goes too. Every reason here is
// reasonRestarting: another would take the unpair back to its start.
func (r *VdiInstanceReconciler) restarted(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, stamp string, log logr.Logger,
) (reason, message string, again time.Duration, err error) {
	if up, err := r.runs(ctx, vdi, stamp); err != nil || !up {
		return reasonRestarting, restartingToClients, 0, err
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

// unpairStamp names the restart under way, empty with none: when the
// desktop closed, once the password changed.
func unpairStamp(vdi *vdiv1alpha1.VdiInstance) string {
	c := meta.FindStatusCondition(vdi.Status.Conditions, ConditionUnpairPending)
	switch {
	case c == nil || c.Status != metav1.ConditionTrue:
		return ""
	case c.Reason == reasonRestarting:
		return c.LastTransitionTime.UTC().Format(time.RFC3339)
	case c.Reason == reasonLoginRestart:
		return loginStamp(c)
	}
	return ""
}

// loginStamp names a restart for the current password. The closing
// time stays while the desktop stays closed, and the rotation's restart
// comes after in the same unpair: without the suffix the template would
// not change, and that restart would never happen.
func loginStamp(c *metav1.Condition) string {
	return c.LastTransitionTime.UTC().Format(time.RFC3339) + "-login"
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

// Whose clients Sunshine holds is never a name: Argo CD viewers of a
// declared desktop, and whoever may read the namespace's volumes, would
// read it. A keyed hash of the owner, the key in the admin Secret. The
// home records the same mark: it outlives a desktop deleted with
// orphans, and tells whether one made again under its name is for the
// same owner.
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
	return keyedMark(key, []byte(owner))
}

// keyedMark tells one value from another without saying either, to
// whoever lacks key.
func keyedMark(key, value []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(value)
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// recordClients writes on the home whose clients it holds, once the
// desktop is open: during an unpair the record stays as it was.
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

// homeFate is what a pass does with the home under its desktop's name.
type homeFate int

const (
	// homeOwn: its own, one its own owner left, or one a deleted desktop
	// still controls, which ensureHome reports.
	homeOwn homeFate = iota
	// homeNone: none yet, a fresh one to make.
	homeNone
	// homeUnmarked: one this desktop took before marks, kept.
	homeUnmarked
	// homeRefused: one a former desktop left for another.
	homeRefused
)

// takeHome opens a pass: it revokes a former owner, says what the home
// is, and, unless refused, returns the key marks are made with.
// Revoking first: it needs no key, and a Secret a replaced desktop still
// controls ends the pass at ensureAdminSecret.
func (r *VdiInstanceReconciler) takeHome(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (home homeFate, key []byte, err error) {
	if err := r.revokeFormerOwner(ctx, vdi); err != nil {
		return homeOwn, nil, err
	}
	if home, err = r.formerHome(ctx, vdi); err != nil || home == homeRefused {
		return home, nil, err
	}
	key, err = r.ensureAdminSecret(ctx, vdi, home != homeOwn)
	return home, key, err
}

// formerHome reads the home a desktop of this name, deleted with
// orphans, may have left. Its files, autostart entries, user units and
// paired clients would all run in the owner's session: only the owner
// whose mark it records takes it. Another's mark, one made with a key
// since lost, any mark to a desktop with no owner, and none: refused.
// Unmarked is no one's known: left before marks, by a desktop with no
// owner, or stripped by whoever may patch volumes.
// Save one a full pass of this desktop took before marks, when a
// taken home got no controller: kept, its clients listed first. A
// desktop made again has had no full pass, and a refused one never
// gets one, so stripping a mark cannot open it.
// Past the cache until a full pass: a manager before labels left it
// unlabeled.
func (r *VdiInstanceReconciler) formerHome(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) (homeFate, error) {
	var read client.Reader = r.Client
	if vdi.Status.ObservedGeneration == 0 {
		read = cacheThenAPI{Client: r.Client, api: r.reader()}
	}
	pvc := &corev1.PersistentVolumeClaim{}
	err := read.Get(ctx, client.ObjectKey{Name: homeClaimName(vdi), Namespace: vdi.Namespace}, pvc)
	switch {
	case apierrors.IsNotFound(err):
		return homeNone, nil
	case err != nil:
		return homeOwn, err
	case metav1.GetControllerOf(pvc) != nil:
		return homeOwn, nil
	}
	record := pvc.Annotations[annotationClientsOf]
	switch {
	case record == "" && vdi.Status.ObservedGeneration > 0:
		return homeUnmarked, nil
	case record == "":
		return homeRefused, nil
	}
	secret := &corev1.Secret{}
	err = read.Get(ctx, client.ObjectKey{Name: adminSecretName(vdi), Namespace: vdi.Namespace}, secret)
	if client.IgnoreNotFound(err) != nil {
		return homeOwn, err
	}
	key := secret.Data[clientsKeyKey]
	if vdi.Spec.Owner != "" && len(key) > 0 && record == clientsMark(key, vdi.Spec.Owner) {
		return homeOwn, nil
	}
	return homeRefused, nil
}

// refuseHome closes the desktop and makes nothing: no Deployment, the
// home and the admin Secret untouched. Its claims still learn where they
// stand. The status names no person.
func (r *VdiInstanceReconciler) refuseHome(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) (ctrl.Result, error) {
	claim, err := r.desktopClaim(ctx, vdi)
	if err != nil {
		return ctrl.Result{}, err
	}
	recordStop(vdi, claim)
	message := "home " + homeClaimName(vdi) +
		", left by a former desktop of this name, is not known to be its owner's: delete it, and Deployment " +
		vdi.Name + " if it still mounts it, for a fresh home, or make the desktop again for its owner"
	// A former pod may still run on the home: the policy selects it too.
	// Failing that, it stops: removing the policy would open it to all.
	// Nobody, the manager included: it talks to no refused desktop.
	closed := closedPolicy(vdi.Name, vdi.Status.BasePort, nil)
	closeErr := r.writeNetworkPolicy(ctx, vdi, closed)
	var stopErr error
	if closeErr != nil {
		log := logf.FromContext(ctx).WithValues("desktop", client.ObjectKeyFromObject(vdi))
		log.Info("cannot close the former desktop's policy, stopping it", "cause", closeErr.Error())
		if stopErr = r.stopFormer(ctx, vdi); stopErr != nil {
			log.Info("cannot stop the former desktop", "cause", stopErr.Error())
			message += "; the former desktop may still take clients: its policy could not be closed, nor its Deployment stopped"
		} else {
			message += "; the former desktop is stopped: its policy could not be closed"
		}
	}
	setCondition(vdi, ConditionPodReady, false, reasonHomeRefused, message)
	setCondition(vdi, ConditionReady, false, reasonHomeRefused, "")
	vdi.Status.Phase, vdi.Status.StopAt = vdiv1alpha1.PhaseFailed, nil
	if err := r.Status().Update(ctx, vdi); err != nil {
		return ctrl.Result{}, err
	}
	if closeErr != nil && stopErr != nil {
		return ctrl.Result{}, closeErr
	}
	// Deleting an orphaned home wakes no desktop. A policy not closed is
	// tried again on the same beat.
	return ctrl.Result{RequeueAfter: requeueReady}, nil
}

// stopFormer scales to zero the Deployment a former desktop of this name
// left, deleted with orphans: a replicas patch, no owner reference
// change. One a desktop controls is no former one's.
func (r *VdiInstanceReconciler) stopFormer(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) error {
	dep := &appsv1.Deployment{}
	err := r.reader().Get(ctx, client.ObjectKey{Name: vdi.Name, Namespace: vdi.Namespace}, dep)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if metav1.GetControllerOf(dep) != nil || dep.Labels[labelManagedBy] != managedBy ||
		ptr.Deref(dep.Spec.Replicas, 1) == 0 {
		return nil
	}
	before := dep.DeepCopy()
	dep.Spec.Replicas = ptr.To(int32(0))
	return r.Patch(ctx, dep, client.MergeFrom(before))
}
