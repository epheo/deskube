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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
	"github.com/epheo/deskube/internal/controller"
)

// The door follows its served Secret, live, with the rights the manager
// grants it there and no more: a namespace added starts its cache, one
// taken out stops it, and ends its links at once.
func TestDoorFollowsItsServedSecret(t *testing.T) {
	ctx := context.Background()
	const name, home = "follow", "deskube-system"
	if desks.ServedKey != controller.DoorServedKey {
		t.Fatalf("the door reads %q, the manager writes %q", desks.ServedKey, controller.DoorServedKey)
	}
	served := types.NamespacedName{Namespace: home, Name: controller.DoorServed(name)}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: served.Name, Namespace: home}}
	if err := admin.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "follow-other", Namespace: home}}
	if err := admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(ctx, other) })
	// What the manager grants the door's account, by the manager's own
	// rules.
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "follow-served", Namespace: home}, Rules: controller.DoorServedRules(name),
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "follow-served", Namespace: home},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: doorUser}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
	}
	for _, obj := range []client.Object{role, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, obj) })
	}
	setServed := func(namespaces ...string) {
		t.Helper()
		eventually(t, "the Secret written", func() error {
			got := &corev1.Secret{}
			if err := admin.Get(ctx, served, got); err != nil {
				return err
			}
			got.Data = map[string][]byte{controller.DoorServedKey: []byte(strings.Join(namespaces, "\n"))}
			return admin.Update(ctx, got)
		})
	}

	// Only that Secret, by name.
	asDoor, err := client.New(doorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the door reads its served Secret", func() error {
		return asDoor.Get(ctx, served, &corev1.Secret{})
	})
	if err := asDoor.Get(ctx, client.ObjectKeyFromObject(other), &corev1.Secret{}); err == nil {
		t.Error("the door reads another Secret")
	}
	if err := asDoor.List(ctx, &corev1.SecretList{}, client.InNamespace(home)); err == nil {
		t.Error("the door lists the Secrets of its namespace")
	}
	if err := asDoor.List(ctx, &vdiv1alpha1.VdiDoorList{}); err == nil {
		t.Error("the door lists doors")
	}

	d, err := desks.New(doorCfg, scheme, nil, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := auth.NewKeys(auth.RandomSecret())
	store := auth.NewStore(keys, auth.NewSelfSubjectReviews(doorCfg, 100, 100), time.Hour)
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: store, Desktops: d, Bridge: bridge{target: echo(t)},
		TTL: time.Hour, Ceiling: time.Hour, Recheck: time.Hour, PairTimeout: time.Minute,
	})
	if err := d.OnDesktop(hub.DesktopChanged); err != nil {
		t.Fatal(err)
	}
	var unservedMu sync.Mutex
	var unserved []string
	d.OnUnserved(func(ns string) {
		unservedMu.Lock()
		unserved = append(unserved, ns)
		unservedMu.Unlock()
		hub.NamespaceGone(ns)
	})
	cctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = d.Start(cctx) }()
	go d.Follow(cctx, served)
	dd := &door{desks: d, store: store}
	alice := dd.signIn(t, "t-alice")
	v := declaredDesktop(t, "alice-follow", "alice")
	has := func(want bool) func() error {
		return func() error {
			for _, r := range dd.view(t, alice).Rows {
				if r.Name == v.Name && r.Namespace == declared {
					if want {
						return nil
					}
					return errors.New("still shown")
				}
			}
			if want {
				return errors.New("not shown")
			}
			return nil
		}
	}

	// The Secret empty, nothing served: it alone says what the door may
	// read.
	d.Settle(cctx, 5*time.Second)
	if got := d.Namespaces(); len(got) != 0 {
		t.Fatalf("serving %v before the Secret names any", got)
	}

	setServed(declared)
	eventually(t, "the namespace added served", func() error {
		if !d.Synced(declared) {
			return errors.New("not read")
		}
		return has(true)()
	})
	id, err := hub.Open(ctx, alice, declared, v.Name)
	if err != nil {
		t.Fatal(err)
	}

	setServed(pools)
	eventually(t, "the namespace taken out unserved", func() error {
		if d.Synced(declared) || !d.Synced(pools) {
			return fmt.Errorf("served %v", d.Namespaces())
		}
		return has(false)()
	})
	st, _ := hub.Status(alice, id)
	if st.State != play.StateEnded || st.Reason != play.WhyUnserved {
		t.Errorf("the link to a desktop no longer served is %s: %s", st.State, st.Reason)
	}
	if _, err := hub.Open(ctx, alice, declared, v.Name); !errors.Is(err, desks.ErrNotYours) {
		t.Errorf("a desktop no longer served opens: %v", err)
	}
	unservedMu.Lock()
	if !slices.Equal(unserved, []string{declared}) {
		t.Errorf("unserved %v", unserved)
	}
	unservedMu.Unlock()

	setServed(declared, pools)
	eventually(t, "served again", func() error {
		if !d.Synced(declared) {
			return errors.New("not read")
		}
		return has(true)()
	})

	if err := admin.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	eventually(t, "its Secret gone, nothing served", func() error {
		if got := d.Namespaces(); len(got) != 0 {
			return fmt.Errorf("serving %v", got)
		}
		return nil
	})
}
