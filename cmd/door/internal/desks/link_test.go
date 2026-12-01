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
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/browsertest"
	"github.com/epheo/deskube/cmd/door/internal/play"
	"github.com/epheo/deskube/cmd/door/internal/web"
)

// In Chromium, through the door's own pages: a desktop's address, opened
// signed out, signs in and lands back on it, with its acts and Open.
// alice's desktop in a namespace the door does not serve, bob's, and one
// that does not exist answer alike, to the byte: the address tells
// nothing RBAC does not let alice list.
func TestBrowserDesktopLink(t *testing.T) {
	ctx := context.Background()
	d := newDoor(t)
	v := declaredDesktop(t, "alice-link", "alice")
	declaredDesktop(t, "bob-link", "bob")

	// alice may get this one, with oc: the door serves its namespace not.
	const unserved = "door-unserved"
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: unserved}}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &vdiv1alpha1.VdiInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-link", Namespace: unserved},
		Spec:       vdiv1alpha1.VdiInstanceSpec{Image: "registry.example/desktop:1", Owner: "alice"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-view", Namespace: unserved},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "alice"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "deskube-door-reader-role"},
	}); err != nil {
		t.Fatal(err)
	}

	keys, _ := auth.NewKeys(auth.RandomSecret())
	reviews := auth.NewSelfSubjectReviews(doorCfg, 100, 100)
	store := auth.NewStore(keys, reviews, time.Hour)
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: store, Desktops: d.desks, Bridge: bridge{target: echo(t)},
		TTL: time.Minute, Ceiling: time.Hour, Recheck: time.Minute, PairTimeout: time.Minute,
	})
	srv, err := web.New(web.Config{
		Title: "Studio", Keys: keys, Store: store, Reviewer: reviews, Desks: d.desks, Hub: hub, Paste: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	doorSrv := httptest.NewServer(srv)
	t.Cleanup(doorSrv.Close)
	// localhost: a browser keeps Secure cookies there over plain HTTP.
	door := strings.Replace(doorSrv.URL, "127.0.0.1", "localhost", 1)
	link := "/desktops/" + declared + "/alice-link"

	c := browsertest.Start(t)
	c.Call(t, "Page.navigate", map[string]any{"url": door + link}, nil)
	c.Until(t, "Paste a token")
	c.Eval(t, `document.getElementById('token').value = 't-alice';
		document.querySelector('form.paste button').click(); 'sent'`)
	c.Until(t, "All your desktops")
	if got := c.Eval(t, "location.pathname"); got != link {
		t.Fatalf("signed in to %s, not back to %s", got, link)
	}
	if got := c.Eval(t, "document.querySelector('h1').textContent"); got != "alice-link" {
		t.Errorf("the page is headed %q", got)
	}
	cards := c.Eval(t, `Array.from(document.querySelectorAll('section.tile')).map((s) => s.getAttribute('aria-label')).join(',')`)
	if cards != "alice-link" {
		t.Errorf("the page shows %q; want alice-link alone", cards)
	}
	for _, act := range []string{"open", "stop"} {
		sel := `form[action="/desktops/` + act + `"] input[name="name"][value="alice-link"]`
		if got := c.Eval(t, `!!document.querySelector('`+sel+`')`); got != "true" {
			t.Errorf("no %s on the page", act)
		}
	}

	// The page's script reads the desktop again, and alone.
	v.Status.Phase = vdiv1alpha1.PhaseStopped
	if err := admin.Status().Update(ctx, v); err != nil {
		t.Fatal(err)
	}
	// Its one Open stays: it starts the desktop first.
	c.Until(t, "Stopped")
	if got := c.Eval(t, `!!document.querySelector('form[action="/desktops/open"]')`); got != "true" {
		t.Error("a stopped desktop offers no Open")
	}

	var answers []struct{ Status, Body string }
	raw := c.Await(t, `Promise.all([
		'/desktops/`+declared+`/bob-link', '/desktops/`+declared+`/no-such-desktop', '/desktops/`+unserved+`/alice-link',
	].map((p) => fetch(p, { credentials: 'same-origin' }).then((r) => r.text().then((b) =>
		({ Status: String(r.status), Body: b })))))
	.then((a) => JSON.stringify(a))`)
	if err := json.Unmarshal([]byte(raw), &answers); err != nil || len(answers) != 3 {
		t.Fatalf("the answers: %s", raw)
	}
	for i, a := range answers {
		if a.Status != "404" || !strings.Contains(a.Body, "you have no such desktop here") {
			t.Errorf("answer %d: %s %s", i, a.Status, a.Body)
		}
		if a != answers[0] {
			t.Errorf("answer %d differs from the first:\n%s\n%s", i, a.Body, answers[0].Body)
		}
	}

	// Signed out, the same address goes to sign in again, and says
	// nothing of the desktop.
	c.Eval(t, `document.querySelector('form[action="/signout"] button').click(); 'sent'`)
	c.Until(t, "You signed out.")
	c.Call(t, "Page.navigate", map[string]any{"url": door + "/desktops/" + unserved + "/alice-link"}, nil)
	c.Until(t, "Paste a token")
	if got := c.Eval(t, "document.querySelector('input[name=\"return\"]').value"); got != "/desktops/"+unserved+"/alice-link" {
		t.Errorf("the sign-in returns to %q", got)
	}
	_ = client.IgnoreNotFound(admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: unserved}}))
}
