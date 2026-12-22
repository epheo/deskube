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
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

// clipboardOf is every desktop's clipboard: it asks nobody, as the agent.
type clipboardOf struct{ text string }

func (clipboardOf) Set(context.Context, *vdiv1alpha1.VdiInstance, []byte) error { return nil }
func (c clipboardOf) Get(context.Context, *vdiv1alpha1.VdiInstance) ([]byte, error) {
	return []byte(c.text), nil
}

// Bound through a group, everyone holds get, update and patch on every
// desktop of the namespace, and the manager bound no owner. The door
// goes by spec.owner: gus does nothing to gail's desktop, gail all.
func TestGroupBound(t *testing.T) {
	ctx := context.Background()
	d := newDoor(t)
	v := &vdiv1alpha1.VdiInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "gail-desk", Namespace: declared},
		Spec:       vdiv1alpha1.VdiInstanceSpec{Image: "registry.example/desktop:1", Owner: "gail"},
	}
	if err := admin.Create(ctx, v); err != nil {
		t.Fatal(err)
	}
	v.Status.Phase, v.Status.Bridge, v.Status.Clipboard = vdiv1alpha1.PhaseReady, "gail-desk-bridge", true
	if err := admin.Status().Update(ctx, v); err != nil {
		t.Fatal(err)
	}
	gail, gus := d.signIn(t, "t-gail"), d.signIn(t, "t-gus")
	keys, err := auth.NewKeys(auth.RandomSecret())
	if err != nil {
		t.Fatal(err)
	}
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: d.store, Desktops: d.desks, Bridge: bridge{target: echo(t)},
		Clipboard: clipboardOf{text: "gail's"},
		TTL:       time.Hour, Ceiling: time.Hour, Recheck: time.Hour, PairTimeout: time.Minute,
	})
	eventually(t, "gail's desktop", func() error {
		for _, r := range d.view(t, gail).Rows {
			if r.Name == v.Name && r.Open && r.Restart && r.Stop {
				return nil
			}
		}
		return errors.New("not shown, or not with its acts")
	})

	// gus may get and patch it by name: RBAC refuses him nothing here.
	as, err := client.New(asToken("t-gus"), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	direct := &vdiv1alpha1.VdiInstance{}
	if err := as.Get(ctx, client.ObjectKeyFromObject(v), direct); err != nil {
		t.Fatalf("gus cannot get it, so this proves nothing: %v", err)
	}
	before := direct.DeepCopy()
	direct.Annotations = map[string]string{"vdi.desku.be/restart": "now"}
	if err := as.Patch(ctx, direct, client.MergeFrom(before)); !apierrors.IsForbidden(err) {
		t.Errorf("gus restarted gail's desktop on the API: %v", err)
	}

	if rows := d.view(t, gus).Rows; len(rows) != 0 {
		t.Errorf("gus sees %v", rows)
	}
	for name, act := range map[string]func(s *auth.Session) error{
		"open":  func(s *auth.Session) error { _, err := hub.Open(ctx, s, declared, v.Name); return err },
		"read":  func(s *auth.Session) error { _, err := hub.ReadClipboard(ctx, s, declared, v.Name); return err },
		"paste": func(s *auth.Session) error { return hub.SetClipboard(ctx, s, declared, v.Name, []byte("x")) },
		"pair": func(s *auth.Session) error {
			_, err := d.desks.RequestPairing(ctx, s, declared, v.Name, "4693")
			return err
		},
		"restart": func(s *auth.Session) error { return d.desks.Restart(ctx, s, declared, v.Name, v.UID) },
		"stop":    func(s *auth.Session) error { return d.desks.SetDesktopRunning(ctx, s, declared, v.Name, v.UID, false) },
		"recheck": func(s *auth.Session) error { _, err := d.desks.DesktopNow(ctx, s, declared, v.Name); return err },
	} {
		if err := act(gus); !errors.Is(err, desks.ErrNotYours) {
			t.Errorf("gus's %s of gail's desktop: %v", name, err)
		}
		if err := act(gail); err != nil {
			t.Errorf("gail's %s: %v", name, err)
		}
	}
	claims := &vdiv1alpha1.VdiClaimList{}
	if err := admin.List(ctx, claims, client.InNamespace(declared), client.MatchingFields{"spec.desktopName": v.Name}); err != nil {
		t.Fatal(err)
	}
	if len(claims.Items) != 1 || claims.Items[0].Spec.User != "gail" {
		t.Errorf("claims on gail's desktop: %v", claims.Items)
	}

	// The group taken away ends gail's stream at the next re-check.
	id, err := hub.Open(ctx, gail, declared, v.Name)
	if err != nil {
		t.Fatal(err)
	}
	studioBinding := &rbacv1.RoleBinding{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: declared, Name: "studio"}, studioBinding); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, studioBinding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		studioBinding.ResourceVersion, studioBinding.UID = "", ""
		if err := admin.Create(ctx, studioBinding); err != nil {
			t.Error(err)
		}
	})
	eventually(t, "the stream of a person whose group lost the role", func() error {
		hub.Recheck(ctx)
		if st, err := hub.Status(gail, id); err != nil || st.State != play.StateEnded {
			return errors.New("still " + st.State)
		}
		return nil
	})
}
