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
	"cmp"
	"context"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

const (
	// A Moonlight pairing request times out on its own, the PIN is useless after this.
	pairingTTL     = 10 * time.Minute
	requeuePairing = 5 * time.Second

	pairingExpired = "expired, Moonlight gave up waiting for the PIN"
)

// PairingClient is the slice of the Sunshine admin API the controller uses.
type PairingClient interface {
	PendingPairings(ctx context.Context) ([]sunshine.PendingPairing, error)
	ApprovePairing(ctx context.Context, id, pin, name string) (bool, error)
	CloseApp(ctx context.Context) error
	UnpairAll(ctx context.Context) error
	UnpairClient(ctx context.Context, uuid string) (bool, error)
	PairedClients(ctx context.Context) ([]sunshine.PairedClient, error)
	ChangePassword(ctx context.Context, next string) error
	LastStream(ctx context.Context) (*sunshine.Stream, error)
}

// NewPairingClient builds the admin API client for one desktop.
type NewPairingClient func(host string, basePort int32, username, password string) PairingClient

// The manager holds create on pairing requests only to grant it: the
// owner Role carries it, and RBAC lets the manager write into a Role only
// what it holds. A request it made would name the manager, which owns
// no desktop: the requester policy refuses it, or a pass fails it.
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdipairings,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdipairings/status,verbs=update

func indexPairingDesktop(obj client.Object) []string {
	return []string{obj.(*vdiv1alpha1.VdiPairing).Spec.DesktopName}
}

// pairingsOf lists the requests that name a desktop. One being deleted
// no longer counts.
func pairingsOf(
	ctx context.Context, reader client.Reader, desktop client.ObjectKey,
) ([]*vdiv1alpha1.VdiPairing, error) {
	list := &vdiv1alpha1.VdiPairingList{}
	named := client.MatchingFields{desktopNameField: desktop.Name}
	if err := reader.List(ctx, list, client.InNamespace(desktop.Namespace), named); err != nil {
		return nil, err
	}
	var requests []*vdiv1alpha1.VdiPairing
	for i := range list.Items {
		if p := &list.Items[i]; p.DeletionTimestamp.IsZero() {
			requests = append(requests, p)
		}
	}
	return requests, nil
}

// desktopOfPairing names the desktop a request event concerns.
func desktopOfPairing(_ context.Context, obj client.Object) []reconcile.Request {
	p := obj.(*vdiv1alpha1.VdiPairing)
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: p.Spec.DesktopName, Namespace: p.Namespace}}}
}

// settlePairings runs before anything else in a pass, which may end
// early, at a missing class say: kept, a request holds its PIN for
// admins and wildcard accounts to read. It fails and deletes every
// request but the newest servable one, and that one too once older
// than Moonlight's own wait. It returns the one left to serve, and how
// long it may still wait.
func (r *VdiInstanceReconciler) settlePairings(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (*vdiv1alpha1.VdiPairing, time.Duration, error) {
	requests, err := pairingsOf(ctx, r.Client, client.ObjectKeyFromObject(vdi))
	if err != nil {
		return nil, 0, err
	}
	served := servedPairing(vdi, requests)
	var left time.Duration
	if served != nil {
		left = pairingTTL - r.clock().Sub(served.CreationTimestamp.Time)
	}
	before := vdi.DeepCopy()
	st := vdi.Status.Pairing
	if served != nil && left <= 0 {
		if tracks(st, served) && !pairingFinal(st.Phase) {
			setPairing(st, vdiv1alpha1.PairingFailed, pairingExpired)
		}
	} else if served == nil && st != nil && st.Phase == vdiv1alpha1.PairingPending {
		setPairing(st, vdiv1alpha1.PairingFailed, "withdrawn before Sunshine accepted it")
	}
	// The outcome reaches the desktop before its request goes.
	if !equality.Semantic.DeepEqual(before.Status.Pairing, vdi.Status.Pairing) {
		if err := r.Status().Patch(ctx, vdi, client.MergeFrom(before)); err != nil {
			return nil, 0, err
		}
	}
	for _, p := range requests {
		var message string
		switch {
		case p == served && left > 0:
			continue
		case p == served:
			message = pairingExpired
		case pairingFinal(p.Status.Phase):
			// endPairing keeps the phase it has.
		case vdi.Spec.Owner == "" && !p.Spec.Admin:
			// Only admins read a request.
			message = "VdiInstance " + vdi.Name + " has no owner: an admin pairs it, with spec.admin"
		case !servable(vdi, p):
			// Names no person: an admin may pass it on to the requester,
			// who learns nothing of the owner.
			message = "only the owner of VdiInstance " + vdi.Name + " may pair it"
		default:
			message = "superseded by VdiPairing " + served.Name
		}
		if err := r.endPairing(ctx, p, vdiv1alpha1.PairingFailed, message); err != nil {
			return nil, 0, err
		}
	}
	if left <= 0 {
		return nil, 0, nil
	}
	return served, left, nil
}

// reconcilePairing hands the served request's PIN to Sunshine, records
// the outcome in status.pairing, and deletes the request once final.
// It runs after the instance status is written, with its own merge patch:
// a conflict on the instance must not lose an approval Sunshine accepted.
// A request's final phase is written after the instance's: a final
// request is never served again, so its outcome must be on the desktop
// first.
func (r *VdiInstanceReconciler) reconcilePairing(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, served *vdiv1alpha1.VdiPairing, result ctrl.Result,
	mark string,
) (ctrl.Result, error) {
	if served == nil {
		return result, nil
	}
	before := vdi.DeepCopy()
	again, detail := r.stepPairing(ctx, vdi, served, mark)
	if !equality.Semantic.DeepEqual(before.Status.Pairing, vdi.Status.Pairing) ||
		before.Status.BridgeClient != vdi.Status.BridgeClient {
		if err := r.Status().Patch(ctx, vdi, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}
	var err error
	if st := vdi.Status.Pairing; st.Phase == vdiv1alpha1.PairingPending {
		err = r.reportPairing(ctx, served, st.Phase, cmp.Or(detail, st.Message))
	} else {
		err = r.endPairing(ctx, served, st.Phase, st.Message)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if again > 0 && (result.RequeueAfter == 0 || again < result.RequeueAfter) {
		result.RequeueAfter = again
	}
	return result, nil
}

// servable is a request the desktop's owner made, or an admin's on a
// desktop with no owner: the requester policy holds spec.user to
// whoever created it, and spec.admin to who may create and update
// desktops. Create takes no name in RBAC, so any owner of the namespace
// may name any desktop. An admin's on a desktop with an owner would
// take it over. Clients it paired are no one's: a first owner's unpair
// lists them.
func servable(vdi *vdiv1alpha1.VdiInstance, p *vdiv1alpha1.VdiPairing) bool {
	if vdi.Spec.Owner == "" {
		return p.Spec.Admin
	}
	return !p.Spec.Admin && p.Spec.User == vdi.Spec.Owner
}

func pairingFinal(phase vdiv1alpha1.PairingPhase) bool {
	return phase == vdiv1alpha1.PairingPaired || phase == vdiv1alpha1.PairingFailed
}

// servedPairing is the newest servable request still open, nil when
// there is none. Another owner's never competes: it would withdraw the
// owner's.
func servedPairing(vdi *vdiv1alpha1.VdiInstance, requests []*vdiv1alpha1.VdiPairing) *vdiv1alpha1.VdiPairing {
	var served *vdiv1alpha1.VdiPairing
	for _, p := range requests {
		if !servable(vdi, p) || pairingFinal(p.Status.Phase) {
			continue
		}
		if served == nil || newerPairing(vdi.Status.Pairing, p, served) {
			served = p
		}
	}
	return served
}

// newerPairing orders two requests by creation. creationTimestamp counts
// in seconds: of two made in one second, the one no pass served yet came
// later.
func newerPairing(st *vdiv1alpha1.PairingStatus, a, b *vdiv1alpha1.VdiPairing) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return b.CreationTimestamp.Before(&a.CreationTimestamp)
	}
	if ta, tb := tracks(st, a), tracks(st, b); ta != tb {
		return tb
	}
	return a.Name > b.Name
}

// tracks says whether st is about the request. By uid: one made again
// under the name of a request already served would pass for it by name,
// final without Sunshine asked.
func tracks(st *vdiv1alpha1.PairingStatus, p *vdiv1alpha1.VdiPairing) bool {
	return st != nil && st.RequestUID == p.UID && st.RequestedAt != nil
}

// stepPairing moves the served request one step on and returns when to
// look again, zero when nothing waits, and what the request alone may
// say beyond the desktop's message.
func (r *VdiInstanceReconciler) stepPairing(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, req *vdiv1alpha1.VdiPairing, mark string,
) (time.Duration, string) {
	st := vdi.Status.Pairing
	if !tracks(st, req) {
		st = &vdiv1alpha1.PairingStatus{
			Request: req.Name, RequestUID: req.UID, ClientName: req.Spec.ClientName, RequestedAt: ptrNow(),
		}
		vdi.Status.Pairing = st
	}
	if pairingFinal(st.Phase) {
		return 0, ""
	}
	left := pairingTTL - time.Since(st.RequestedAt.Time)
	if left <= 0 {
		setPairing(st, vdiv1alpha1.PairingFailed, pairingExpired)
		return 0, ""
	}
	if unpairing(vdi, mark) {
		setPairing(st, vdiv1alpha1.PairingPending, "waiting for every paired client to be removed")
		return left, ""
	}
	if vdi.Status.Phase != vdiv1alpha1.PhaseReady {
		setPairing(st, vdiv1alpha1.PairingPending, "desktop is not ready")
		return left, ""
	}
	phase, message, detail := r.approve(ctx, vdi, req)
	setPairing(st, phase, message)
	if phase == vdiv1alpha1.PairingPending {
		return min(requeuePairing, left), detail
	}
	return 0, ""
}

// approve submits the PIN for each client waiting on Sunshine; the first
// one it is accepted for is paired.
// message goes on the desktop, and Argo CD shows it to whoever may view
// a declared desktop's Application, past RBAC: it names no address, no
// user, and no client but by the name its owner chose. An error's text
// may hold the pod IP or the manager's user, so it is the detail, for
// the request alone, which only admins read. The paired client's address
// goes to the log.
func (r *VdiInstanceReconciler) approve(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, req *vdiv1alpha1.VdiPairing,
) (phase vdiv1alpha1.PairingPhase, message, detail string) {
	api, message, detail := r.adminAPI(ctx, vdi)
	if api == nil {
		return vdiv1alpha1.PairingPending, message, detail
	}
	pending, err := api.PendingPairings(ctx)
	if err != nil {
		return vdiv1alpha1.PairingPending, adminAPIFailed, "admin API: " + err.Error()
	}
	if len(pending) == 0 {
		return vdiv1alpha1.PairingPending, "no Moonlight client is waiting for a PIN", ""
	}
	name := req.Spec.ClientName
	if name == "" {
		name = "moonlight"
	}
	// The bridge's client is named after its pod: Sunshine gives it a
	// random uuid, and that name tells it in the list, now or later.
	var bridgePod *corev1.Pod
	if slices.ContainsFunc(pending, fromBridge) {
		if bridgePod, err = r.findPod(ctx, vdi); err != nil {
			return vdiv1alpha1.PairingPending, "desktop is not ready", err.Error()
		}
	}
	for _, p := range pending {
		as := name
		if fromBridge(p) && bridgePod != nil {
			as = bridgeClientName(bridgePod)
		}
		ok, err := api.ApprovePairing(ctx, p.ID, req.Spec.PIN, as)
		if err != nil {
			return vdiv1alpha1.PairingPending, adminAPIFailed, "admin API: " + err.Error()
		}
		if ok {
			logf.FromContext(ctx).Info("paired a Moonlight client", "desktop", client.ObjectKeyFromObject(vdi),
				"request", req.Name, "client", p.Name, "address", p.Address, "as", as)
			if fromBridge(p) {
				recordBridgeClient(ctx, vdi, api, bridgePod)
			}
			return vdiv1alpha1.PairingPaired, "paired as " + name, ""
		}
	}
	return vdiv1alpha1.PairingFailed, "PIN rejected, start pairing again in Moonlight", ""
}

const adminAPIFailed = "Sunshine's admin API did not answer"

// reportPairing shows an admin how a pending request stands.
func (r *VdiInstanceReconciler) reportPairing(
	ctx context.Context, p *vdiv1alpha1.VdiPairing, phase vdiv1alpha1.PairingPhase, message string,
) error {
	if p.Status.Phase == phase && p.Status.Message == message {
		return nil
	}
	p.Status.Phase, p.Status.Message = phase, message
	return client.IgnoreNotFound(r.Status().Update(ctx, p))
}

// endPairing gives a request its final phase, unless it has one, and
// deletes it: its PIN stays no longer than it serves. Owners read no
// request, so the phase is for admins; the desktop's status.pairing
// keeps the outcome of the one it served.
func (r *VdiInstanceReconciler) endPairing(
	ctx context.Context, p *vdiv1alpha1.VdiPairing, phase vdiv1alpha1.PairingPhase, message string,
) error {
	if !pairingFinal(p.Status.Phase) {
		p.Status.Phase, p.Status.Message = phase, message
		if err := r.Status().Update(ctx, p); err != nil {
			return client.IgnoreNotFound(err)
		}
	}
	return client.IgnoreNotFound(r.Delete(ctx, p, client.Preconditions{UID: ptr.To(p.UID)}))
}

// pairingsGone fails the requests naming a desktop that does not exist,
// or is being deleted. Kept, each would hold its PIN until a desktop of
// that name came.
func (r *VdiInstanceReconciler) pairingsGone(ctx context.Context, desktop client.ObjectKey, why string) error {
	requests, err := pairingsOf(ctx, r.Client, desktop)
	if err != nil {
		return err
	}
	for _, p := range requests {
		if err := r.endPairing(ctx, p, vdiv1alpha1.PairingFailed, "VdiInstance "+desktop.Name+" "+why); err != nil {
			return err
		}
	}
	return nil
}

func (r *VdiInstanceReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func setPairing(st *vdiv1alpha1.PairingStatus, phase vdiv1alpha1.PairingPhase, message string) {
	st.Phase, st.Message = phase, message
	if phase == vdiv1alpha1.PairingPaired {
		st.PairedAt = ptrNow()
	}
}

func ptrNow() *metav1.Time {
	now := metav1.Now()
	return &now
}
