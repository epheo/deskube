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
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// Sunshine keeps the clients it paired in the home, which stays with
// the desktop when its owner changes: unremoved, the former owner's
// laptop streams and controls the new owner's sessions.

// unpairing says whether Sunshine may hold another's clients than the
// owner's.
func unpairing(vdi *vdiv1alpha1.VdiInstance) bool {
	return vdi.Status.ClientsOf != "" && vdi.Status.ClientsOf != vdi.Spec.Owner
}

// closeToFormerClients runs before any step that may end the pass
// early: a missing class would leave the former owner's clients
// streaming. A desktop with no pod yet has nothing to close.
func (r *VdiInstanceReconciler) closeToFormerClients(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) error {
	st := &vdi.Status
	if st.ClientsOf == "" && vdi.Spec.Owner != "" {
		// Nobody's clients to remove: a warm desktop's first holder must
		// not wait. Stored at once, so no pass takes a later owner for it.
		before := vdi.DeepCopy()
		st.ClientsOf = vdi.Spec.Owner
		return r.Status().Patch(ctx, vdi, client.MergeFrom(before))
	}
	if !unpairing(vdi) {
		setCondition(vdi, ConditionUnpairPending, false, "NoFormerClients", "")
		return nil
	}
	// A later step's reason stays: it says why the desktop is still closed.
	if !meta.IsStatusConditionTrue(st.Conditions, ConditionUnpairPending) {
		setCondition(vdi, ConditionUnpairPending, true, "FormerOwnerClients", closedToClients)
	}
	if st.BasePort == 0 {
		return nil
	}
	return r.writeNetworkPolicy(ctx, vdi, closedPolicy(vdi.Name, st.BasePort, r.ProbeExternal, r.ManagerNamespace))
}

const (
	closedToClients      = "closed to clients until the former owner's are unpaired"
	reasonAdminAPIFailed = "AdminAPIFailed"
)

// unpairFormerClients closes the app, which ends every stream, unpairs
// every client, checks none is left, and changes the admin password.
// Only then does clientsOf take spec.owner, and the desktop open.
func (r *VdiInstanceReconciler) unpairFormerClients(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, result ctrl.Result,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("desktop", client.ObjectKeyFromObject(vdi))
	before := vdi.DeepCopy()
	reason, message, retry := r.unpair(ctx, vdi, log)
	if reason != "" {
		setCondition(vdi, ConditionUnpairPending, true, reason, message)
		if !equality.Semantic.DeepEqual(before.Status, vdi.Status) {
			if err := r.Status().Update(ctx, vdi); err != nil {
				return ctrl.Result{}, err
			}
		}
		if retry && (result.RequeueAfter == 0 || result.RequeueAfter > requeueStarting) {
			result.RequeueAfter = requeueStarting
		}
		return result, nil
	}
	vdi.Status.ClientsOf = vdi.Spec.Owner
	setCondition(vdi, ConditionUnpairPending, false, "Unpaired", "")
	if err := r.Status().Update(ctx, vdi); err != nil {
		return ctrl.Result{}, err
	}
	// Opened only once clientsOf is stored: a pass that lost it would
	// close the app again, the new owner's session in it.
	if err := r.ensureNetworkPolicy(ctx, vdi, settings); err != nil {
		return ctrl.Result{}, err
	}
	// Ready, and the new owner's pairing request, take a pass.
	result.RequeueAfter = time.Second
	return result, nil
}

// unpair says why the former owner's clients are still there, nothing
// once they are gone. The desktop's condition gets no error text: it may
// hold the pod IP, and Argo CD shows it past RBAC; the log gets it.
func (r *VdiInstanceReconciler) unpair(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, log logr.Logger,
) (reason, message string, retry bool) {
	if !meta.IsStatusConditionTrue(vdi.Status.Conditions, ConditionStreamingReady) {
		// A stopped desktop stays closed: its next pod starts closed.
		return "SunshineNotRunning", closedToClients + ", once Sunshine runs", false
	}
	api, why, detail := r.adminAPI(ctx, vdi)
	if api == nil {
		log.Info("cannot unpair the former owner's clients", "cause", detail)
		return reasonAdminAPIFailed, closedToClients + ": " + why, true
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
			return reasonAdminAPIFailed, closedToClients + ": " + step.what + " failed, retrying", true
		}
	}
	clients, err := api.PairedClients(ctx)
	if err != nil {
		log.Info("cannot unpair the former owner's clients", "step", "listing clients", "cause", err.Error())
		return reasonAdminAPIFailed, closedToClients + ": listing clients failed, retrying", true
	}
	if len(clients) > 0 {
		log.Info("clients left after unpairing", "clients", len(clients))
		return "ClientsRemain", closedToClients + ": Sunshine still lists paired clients, retrying", true
	}
	// Still closed: the former owner, who may have read the password with
	// the web UI on, could pair a client through it once open.
	if err := r.rotateAdminPassword(ctx, vdi, api); err != nil {
		log.Info("cannot change the admin password", "cause", err.Error())
		return reasonAdminAPIFailed, closedToClients + ": changing the admin password failed, retrying", true
	}
	log.Info("unpaired the former owner's clients, and changed the admin password")
	return "", "", false
}
