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

package desks_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// A pool's free seats are its status: an offer shows them to whoever
// may get the pool, asked as them, and to nobody who holds use alone.
func TestSeatsShowToPoolReadersOnly(t *testing.T) {
	ctx := context.Background()
	d := newDoor(t)
	carol := d.signIn(t, "t-carol")
	p := pool("seats", "carol")
	if err := admin.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(ctx, p) })

	counted := func(want bool) func() error {
		return func() error {
			o := offer(d.view(t, carol), "seats")
			switch {
			case o == nil:
				return errors.New("seats is not offered")
			case o.Counted != want:
				return fmt.Errorf("counted %v; want %v", o.Counted, want)
			case !want && o.Free != 0:
				return fmt.Errorf("a count of %d reaches who may not get the pool", o.Free)
			}
			return nil
		}
	}
	// carol holds use on the pool, as its subject: no get.
	eventually(t, "the offer, uncounted", counted(false))

	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "seats-reader", Namespace: pools},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdipools"}, ResourceNames: []string{"seats"},
			Verbs: []string{"get"},
		}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "seats-reader", Namespace: pools},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "carol"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "seats-reader"},
	}
	for _, obj := range []client.Object{role, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = admin.Delete(ctx, role) })
	eventually(t, "the offer, counted", func() error {
		if err := counted(true)(); err != nil {
			return err
		}
		live := &vdiv1alpha1.VdiPool{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(p), live); err != nil {
			return err
		}
		if o := offer(d.view(t, carol), "seats"); o.Free != live.Status.Free+live.Status.Warm || o.Free == 0 {
			return fmt.Errorf("free %d; the pool's status says %d and %d warm", o.Free, live.Status.Free, live.Status.Warm)
		}
		return nil
	})

	// Revoked, the count goes with the rights cache.
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the offer, uncounted again", counted(false))
}

// Leave the line deletes the person's own claim that waits, and only
// that: never another's, never one of another uid, never one that got
// its desktop meanwhile.
func TestLeaveTheLine(t *testing.T) {
	ctx := context.Background()
	d := newDoor(t)
	alice, bob := d.signIn(t, "t-alice"), d.signIn(t, "t-bob")
	p := pool("queue", "alice", "bob")
	p.Spec.Seats = 1
	if err := admin.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool offered", func() error {
		if o := offer(d.view(t, bob), "queue"); o == nil || !o.Claimable {
			return errors.New("queue is not offered to bob")
		}
		return nil
	})
	bobs := claimOn(t, d, bob, "queue")
	eventually(t, "bob's seat", func() error {
		if r := rowOf(d.view(t, bob), "queue"); r == nil || r.Claim.DesktopName == "" {
			return errors.New("bob holds no desktop yet")
		}
		return nil
	})
	alices := claimOn(t, d, alice, "queue")
	eventually(t, "alice in line", func() error {
		r := rowOf(d.view(t, alice), "queue")
		if r == nil || !r.Line || r.State.Label != "1st in line" || r.Open {
			return fmt.Errorf("alice's row %+v", r)
		}
		return nil
	})
	if r := rowOf(d.view(t, bob), "queue"); r.Line {
		t.Error("bob's seated claim is offered Leave the line")
	}

	for what, err := range map[string]error{
		"bob leaving alice's line":       d.desks.LeaveLine(ctx, bob, pools, alices.Name, alices.UID),
		"alice leaving with another uid": d.desks.LeaveLine(ctx, alice, pools, alices.Name, "another"),
		"alice leaving bob's claim":      d.desks.LeaveLine(ctx, alice, pools, bobs.Name, bobs.UID),
	} {
		if !errors.Is(err, desks.ErrNotYours) {
			t.Errorf("%s: %v", what, err)
		}
	}
	var held desks.ErrHeld
	if err := d.desks.LeaveLine(ctx, bob, pools, bobs.Name, bobs.UID); !errors.As(err, &held) {
		t.Errorf("bob left the line with his desktop: %v", err)
	}
	for _, c := range []*vdiv1alpha1.VdiClaim{alices, bobs} {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(c), &vdiv1alpha1.VdiClaim{}); err != nil {
			t.Fatalf("%s's claim, after refused leaves: %v", c.Spec.User, err)
		}
	}

	if err := d.desks.LeaveLine(ctx, alice, pools, alices.Name, alices.UID); err != nil {
		t.Fatal(err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(alices), &vdiv1alpha1.VdiClaim{}); !apierrors.IsNotFound(err) {
		t.Errorf("alice's claim after she left: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(bobs), &vdiv1alpha1.VdiClaim{}); err != nil {
		t.Errorf("bob's claim after alice left: %v", err)
	}
	// Cleaned up, the policy holds the pool while a desktop is held.
	if err := admin.Delete(ctx, bobs); err != nil {
		t.Fatal(err)
	}
}

// claimOn is user's claim on pool, made as the door makes it.
func claimOn(t *testing.T, d *door, who desks.Caller, pool string) *vdiv1alpha1.VdiClaim {
	t.Helper()
	ctx := context.Background()
	name, err := d.desks.Claim(ctx, who, pools, pool)
	if err != nil {
		t.Fatal(err)
	}
	c := &vdiv1alpha1.VdiClaim{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: pools, Name: name}, c); err != nil {
		t.Fatal(err)
	}
	if c.Spec.User != who.Username() || c.Spec.PoolName != pool {
		t.Fatalf("claim %s is %s's on %s", name, c.Spec.User, c.Spec.PoolName)
	}
	return c
}
