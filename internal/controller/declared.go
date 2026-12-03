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
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// The CRDs declare it selectable, so the API server answers the same
// field selector the cache's index does: a reader past the cache finds
// a desktop's claims and pairing requests too.
const desktopNameField = "spec.desktopName"

func indexDesktopName(obj client.Object) []string {
	if name := obj.(*vdiv1alpha1.VdiClaim).Spec.DesktopName; name != "" {
		return []string{name}
	}
	return nil
}

// indexFields registers the indexes the controllers list by.
func indexFields(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &vdiv1alpha1.VdiInstance{}, classNameField, indexClassName); err != nil {
		return err
	}
	for _, obj := range []client.Object{&vdiv1alpha1.VdiInstance{}, &vdiv1alpha1.VdiClass{}} {
		if err := indexer.IndexField(ctx, obj, runtimeClassField, indexRuntimeClass); err != nil {
			return err
		}
	}
	if err := indexer.IndexField(ctx, &vdiv1alpha1.VdiPairing{}, desktopNameField, indexPairingDesktop); err != nil {
		return err
	}
	return indexer.IndexField(ctx, &vdiv1alpha1.VdiClaim{}, desktopNameField, indexDesktopName)
}

// claimsOfDesktop lists the claims that name a desktop, in the order
// they are served. A claim being deleted no longer counts.
func claimsOfDesktop(
	ctx context.Context, reader client.Reader, desktop client.ObjectKey,
) ([]*vdiv1alpha1.VdiClaim, error) {
	list := &vdiv1alpha1.VdiClaimList{}
	named := client.MatchingFields{desktopNameField: desktop.Name}
	if err := reader.List(ctx, list, client.InNamespace(desktop.Namespace), named); err != nil {
		return nil, err
	}
	var claims []*vdiv1alpha1.VdiClaim
	for i := range list.Items {
		if c := &list.Items[i]; c.DeletionTimestamp.IsZero() {
			claims = append(claims, c)
		}
	}
	slices.SortFunc(claims, func(a, b *vdiv1alpha1.VdiClaim) int { return older(a, b) })
	return claims, nil
}

// desktopClaim returns the claim that starts and stops a desktop no pool
// controls, nil when none does, and tells each claim naming the desktop
// where it stands.
// No policy can read the desktop, so its owner is checked here: only
// the owner's claim counts, their oldest. A pool's desktop takes none:
// two claims would start and stop it.
func (r *VdiInstanceReconciler) desktopClaim(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (*vdiv1alpha1.VdiClaim, error) {
	claims, err := claimsOfDesktop(ctx, r.Client, client.ObjectKeyFromObject(vdi))
	if err != nil || len(claims) == 0 {
		return nil, err
	}
	pool, owner := pooledBy(vdi), vdi.Spec.Owner
	var held *vdiv1alpha1.VdiClaim
	for _, c := range claims {
		// creationTimestamp counts in seconds: a claim made in the second
		// of the one that holds the desktop may sort before it.
		if pool == "" && owner != "" && c.Spec.User == owner &&
			(held == nil || (!holds(held, vdi) && holds(c, vdi))) {
			held = c
		}
	}
	for _, c := range claims {
		want := vdiv1alpha1.VdiClaimStatus{Phase: vdiv1alpha1.ClaimRefused, ObservedGeneration: c.Generation}
		switch {
		case c == held:
			want.Phase, want.DesktopName = vdiv1alpha1.ClaimBound, vdi.Name
			if !ptr.Deref(vdi.Spec.Running, true) {
				// Before claims the idle stop and owners wrote false there. Only
				// an admin tells it from a power off git declares.
				want.Message = "VdiInstance " + vdi.Name + " is powered off by its spec.running: an admin turns it on"
			}
			if reason, message := quotaOf(vdi); reason != "" {
				want.Reason, want.Message = reason, message
			}
		case pool != "":
			want.Message = "VdiInstance " + vdi.Name + " is a desktop of pool " + pool + ": claim one there"
		case c.Spec.User != owner:
			want.Message = "only the owner of VdiInstance " + vdi.Name + " may claim it"
		default:
			want.Message = c.Spec.User + " already has claim " + held.Name + " on VdiInstance " + vdi.Name
		}
		if err := r.setClaimStatus(ctx, c, want); err != nil {
			return nil, err
		}
	}
	return held, nil
}

func holds(claim *vdiv1alpha1.VdiClaim, vdi *vdiv1alpha1.VdiInstance) bool {
	return claim.Status.Phase == vdiv1alpha1.ClaimBound && claim.Status.DesktopName == vdi.Name
}

// desktopGone tells the claims of a desktop that does not exist why they
// wait: it may be yet to come.
func (r *VdiInstanceReconciler) desktopGone(ctx context.Context, desktop client.ObjectKey) error {
	claims, err := claimsOfDesktop(ctx, r.Client, desktop)
	if err != nil {
		return err
	}
	for _, c := range claims {
		want := vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimWaiting, Message: "VdiInstance " + desktop.Name + " does not exist",
		}
		if err := r.setClaimStatus(ctx, c, want); err != nil {
			return err
		}
	}
	return nil
}

// beginPass does what no early return of a pass may skip: it closes
// the desktop to clients its owner did not pair, and settles which
// claim, if any, starts and stops the desktop.
func (r *VdiInstanceReconciler) beginPass(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, mark string, unmarkedHome bool,
) (*vdiv1alpha1.VdiClaim, error) {
	if err := r.closeToFormerClients(ctx, vdi, mark, unmarkedHome); err != nil {
		return nil, err
	}
	claim, err := r.desktopClaim(ctx, vdi)
	if err != nil {
		return nil, err
	}
	recordStop(vdi, claim)
	return claim, nil
}

// recordStop keeps on the desktop the stop of the claim that holds it:
// deleted while stopped, the claim leaves the desktop stopped, as the
// idle stop does with no claim. Else one oc delete vdiclaims --all
// would start every stopped desktop. One that never had a claim runs
// as declared.
// Only a claim that holds the desktop, or spec.running false as a pass
// sees it, ends the stop. No other change to the spec does: one commit
// bumping the image of many desktops would start every stopped one.
func recordStop(vdi *vdiv1alpha1.VdiInstance, claim *vdiv1alpha1.VdiClaim) {
	st := &vdi.Status
	switch {
	case !ptr.Deref(vdi.Spec.Running, true), claim != nil && ptr.Deref(claim.Spec.Running, true):
		st.IdleStopped = nil
	case claim != nil && st.IdleStopped == nil:
		now := metav1.Now()
		st.IdleStopped = &now
	}
}

// wantsRunning is the power state a desktop takes. Git declares
// spec.running; its owner's claim stops it on top, or the idle stop when
// no claim holds it. A pool carries its claim's running onto
// spec.running itself.
func wantsRunning(vdi *vdiv1alpha1.VdiInstance, claim *vdiv1alpha1.VdiClaim) bool {
	switch {
	case !ptr.Deref(vdi.Spec.Running, true):
		return false
	case claim != nil:
		return ptr.Deref(claim.Spec.Running, true)
	}
	return vdi.Status.IdleStopped == nil
}

// desktopOfClaim names the desktop a claim event concerns.
func desktopOfClaim(_ context.Context, obj client.Object) []reconcile.Request {
	claim := obj.(*vdiv1alpha1.VdiClaim)
	if claim.Spec.DesktopName == "" {
		return nil
	}
	desktop := types.NamespacedName{Name: claim.Spec.DesktopName, Namespace: claim.Namespace}
	return []reconcile.Request{{NamespacedName: desktop}}
}
