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

package desks

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// Every write here is sent with the caller's own token: their RBAC and
// DeskuBe's admission policies decide, never the door's rights.

// ErrChanged is an object deleted or made again since the page was read.
var ErrChanged = errors.New("it changed since this page was read: look again")

// ErrHeld is an act the object's state holds back.
type ErrHeld struct{ Why string }

func (e ErrHeld) Error() string { return e.Why }

// Refusal is the apiserver's refusal of a write, in its own words: the
// caller's request, so theirs to read.
type Refusal struct{ Message string }

func (e Refusal) Error() string { return e.Message }

func writeErr(err error) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsUnauthorized(err):
		return ErrUnauthorized
	case apierrors.IsConflict(err), apierrors.IsNotFound(err), apierrors.IsInvalid(err) && uidInvalid(err):
		return ErrChanged
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err), apierrors.IsAlreadyExists(err):
		var status apierrors.APIStatus
		if errors.As(err, &status) {
			return Refusal{Message: status.Status().Message}
		}
	}
	return err
}

// uidInvalid is a merge patch whose metadata.uid names another object.
func uidInvalid(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	for _, c := range status.Status().Details.Causes {
		if c.Field == "metadata.uid" {
			return true
		}
	}
	return false
}

func mergePatch(body map[string]any) client.Patch {
	data, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return client.RawPatch(types.MergePatchType, data)
}

// Claim asks pool ns/name for a desktop, in the caller's own name, and
// returns the claim's name.
func (d *Desks) Claim(ctx context.Context, c Caller, ns, pool string) (string, error) {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return "", err
	}
	if d.poolOf(ctx, ns, pool) == nil {
		return "", ErrNotYours
	}
	use, err := d.may(ctx, token, cl, cachedRight, "use", "vdipools", ns, pool)
	if err != nil {
		return "", err
	}
	if !use {
		return "", ErrNotYours
	}
	claims, err := d.claimsOf(ctx, c.Username())
	if err != nil {
		return "", err
	}
	for _, claim := range claims {
		if claim.Namespace == ns && claim.Spec.PoolName == pool {
			return "", ErrHeld{Why: "You already hold a desktop of this pool."}
		}
	}
	claim := &vdiv1alpha1.VdiClaim{
		ObjectMeta: metav1.ObjectMeta{GenerateName: pool + "-", Namespace: ns},
		Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: pool, User: c.Username()},
	}
	if err := cl.Create(ctx, claim); err != nil {
		return "", writeErr(err)
	}
	d.settle(ctx, ns, claim.Name, &vdiv1alpha1.VdiClaim{}, func(found bool) bool { return found })
	return claim.Name, nil
}

// settleTime bounds a wait for the door's cache to show a write: the
// page the person goes to next reads the cache.
const settleTime = 3 * time.Second

// settle waits until done says the cache shows ns/name as the caller
// just wrote it, or settleTime goes by. done reads obj.
func (d *Desks) settle(ctx context.Context, ns, name string, obj client.Object, done func(found bool) bool) {
	ctx, cancel := context.WithTimeout(ctx, settleTime)
	defer cancel()
	for {
		found, err := d.cached(ctx, ns, name, obj)
		if err == nil && done(found) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// SetRunning starts or stops the caller's claim ns/name of that UID.
func (d *Desks) SetRunning(ctx context.Context, c Caller, ns, name string, uid types.UID, running bool) error {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return err
	}
	claim, err := d.claim(ctx, c, token, cl, ns, name, uid)
	if err != nil {
		return err
	}
	if err := writeErr(cl.Patch(ctx, claim, mergePatch(map[string]any{
		"metadata": map[string]any{"uid": uid},
		"spec":     map[string]any{"running": running},
	}))); err != nil {
		return err
	}
	seen := &vdiv1alpha1.VdiClaim{}
	d.settle(ctx, ns, name, seen, func(found bool) bool {
		return !found || seen.UID != uid || ptr.Deref(seen.Spec.Running, true) == running
	})
	return nil
}

// LeaveLine deletes the caller's claim ns/name, of that UID, that waits
// for a seat. Holding a desktop since the page was read, it stays: the
// desktop and its home go by Give back alone, which says so first.
func (d *Desks) LeaveLine(ctx context.Context, c Caller, ns, name string, uid types.UID) error {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return err
	}
	claim, err := d.claim(ctx, c, token, cl, ns, name, uid)
	if err != nil {
		return err
	}
	if claim.Spec.PoolName == "" || claim.Status.DesktopName != "" {
		return ErrHeld{Why: "It has a desktop now: open it, or give it back from its menu."}
	}
	// The version the check read: a seat given since makes it a conflict.
	rv := claim.ResourceVersion
	if err := writeErr(cl.Delete(ctx, claim, client.Preconditions{UID: &uid, ResourceVersion: &rv})); err != nil {
		return err
	}
	d.settle(ctx, ns, name, &vdiv1alpha1.VdiClaim{}, func(found bool) bool { return !found })
	return nil
}

// SetDesktopRunning starts or stops a desktop no pool controls through
// a claim of the caller's: the one they have, else a new one.
func (d *Desks) SetDesktopRunning(ctx context.Context, c Caller, ns, name string, uid types.UID, running bool) error {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return err
	}
	v, err := d.desktop(ctx, c, token, cl, cachedRight, ns, name)
	if err != nil {
		return err
	}
	if v.UID != uid {
		return ErrChanged
	}
	if pooledBy(v) != "" {
		return ErrNotYours
	}
	claims, err := d.claimsOf(ctx, c.Username())
	if err != nil {
		return err
	}
	for i := range claims {
		claim := &claims[i]
		if claim.Namespace == ns && claim.Spec.DesktopName == name && claim.Status.Phase != vdiv1alpha1.ClaimRefused {
			return d.SetRunning(ctx, c, ns, claim.Name, claim.UID, running)
		}
	}
	claim := &vdiv1alpha1.VdiClaim{
		ObjectMeta: metav1.ObjectMeta{GenerateName: name + "-", Namespace: ns},
		Spec:       vdiv1alpha1.VdiClaimSpec{DesktopName: name, User: c.Username(), Running: ptr.To(running)},
	}
	if err := cl.Create(ctx, claim); err != nil {
		return writeErr(err)
	}
	d.settle(ctx, ns, claim.Name, &vdiv1alpha1.VdiClaim{}, func(found bool) bool { return found })
	return nil
}

// Restart asks DeskuBe to restart the caller's desktop ns/name, that
// desktop and no other: the patch carries its UID.
func (d *Desks) Restart(ctx context.Context, c Caller, ns, name string, uid types.UID) error {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return err
	}
	v, err := d.desktop(ctx, c, token, cl, cachedRight, ns, name)
	if err != nil {
		return err
	}
	if v.UID != uid {
		return ErrChanged
	}
	if why := RestartHeld(v); why != "" {
		return ErrHeld{Why: why}
	}
	return writeErr(cl.Patch(ctx, v, mergePatch(map[string]any{
		"metadata": map[string]any{
			"uid":         uid,
			"annotations": map[string]any{annotationRestart: d.now().UTC().Format(time.RFC3339Nano)},
		},
	})))
}

// GiveBack deletes the caller's claim on a pool: its desktop and home
// go with it.
func (d *Desks) GiveBack(ctx context.Context, c Caller, ns, name string, uid types.UID) error {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return err
	}
	claim, err := d.claim(ctx, c, token, cl, ns, name, uid)
	if err != nil {
		return err
	}
	if claim.Spec.PoolName == "" {
		return ErrHeld{Why: "A claim on a desktop declared for you frees nothing: it is not given back."}
	}
	return writeErr(cl.Delete(ctx, claim, client.Preconditions{UID: &uid}))
}

// pairingClient names the bridge's client in Sunshine. Every viewer of
// the namespace reads it: it names no one.
const pairingClient = "browser"

// RequestPairing hands the PIN the desktop's bridge shows to the
// operator, in the caller's own name. It returns the request's name:
// the caller may not read it, the desktop's status.pairing says how it
// went.
func (d *Desks) RequestPairing(ctx context.Context, c Caller, ns, name, pin string) (string, error) {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return "", err
	}
	if _, err := d.desktop(ctx, c, token, cl, cachedRight, ns, name); err != nil {
		return "", err
	}
	// Created, never applied: apply reads first, and a request carries
	// its PIN.
	p := &vdiv1alpha1.VdiPairing{
		ObjectMeta: metav1.ObjectMeta{GenerateName: name + "-", Namespace: ns},
		Spec: vdiv1alpha1.VdiPairingSpec{
			DesktopName: name, User: c.Username(), PIN: pin, ClientName: pairingClient,
		},
	}
	if err := cl.Create(ctx, p); err != nil {
		return "", writeErr(err)
	}
	return p.Name, nil
}

// Cached is the desktop ns/name as the cache holds it, for whoever
// already checked it is the caller's.
func (d *Desks) Cached(ctx context.Context, ns, name string) (*vdiv1alpha1.VdiInstance, bool) {
	v := &vdiv1alpha1.VdiInstance{}
	ok, _ := d.cached(ctx, ns, name, v)
	return v, ok
}
