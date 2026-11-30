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

package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// alicesDesks are a declared desktop and a pool's, in two namespaces.
func alicesDesks(r *rig) {
	r.desks.view.Rows = []desks.Row{
		{Namespace: "ns", Name: "alice-desk", UID: "au", State: desks.State{Label: "Ready", Tone: desks.ToneOK},
			Open: true, Stop: true, Restart: true},
		{Namespace: "other", Name: "design-alice", UID: "du", Pool: "design", Assignment: vdiv1alpha1.AssignmentPersonal,
			State: desks.State{Label: "Stopped"}, Start: true, GiveBack: true,
			Claim: &desks.Claim{Name: "design-x", UID: "cu", Phase: vdiv1alpha1.ClaimBound, DesktopName: "design-alice"}},
	}
	r.desks.view.Offers = []desks.Offer{{Namespace: "ns", Name: "lab", Claimable: true}}
}

// wantPageHeaders are every door page's.
func wantPageHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	want := httptest.NewRecorder().Header()
	pageHeaders(want)
	for k := range want {
		if h.Get(k) != want.Get(k) {
			t.Errorf("%s: %s is %q; want %q", what, k, h.Get(k), want.Get(k))
		}
	}
}

// Signed out, a desktop's address goes to sign in and comes back to it.
func TestDesktopLinkSignsInAndBack(t *testing.T) {
	r := newRig(t)
	res, _ := r.do(t, http.MethodGet, "/desktops/ns/alice-desk", "", nil)
	loc := res.Header.Get("Location")
	if res.StatusCode != http.StatusSeeOther || loc != "/signin?return=%2Fdesktops%2Fns%2Falice-desk" {
		t.Fatalf("answered %s to %q", res.Status, loc)
	}
	wantPageHeaders(t, "the redirect", res.Header)
	res, body := r.do(t, http.MethodGet, loc, "", nil)
	m := hiddenCSRF.FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, `name="return" value="/desktops/ns/alice-desk"`) {
		t.Fatalf("the sign-in page leads elsewhere: %s", body)
	}
	res, body = r.do(t, http.MethodPost, "/auth/token", r.srv.URL, url.Values{
		"token": {"t-alice"}, "csrf": {m[1]}, "return": {"/desktops/ns/alice-desk"},
	}, res.Cookies()...)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `data-to="/desktops/ns/alice-desk"`) {
		t.Fatalf("signed in to %s %s", res.Status, body)
	}
}

// Signed in, the page is that desktop's card alone, its acts and Open
// as the list has them, and acts on it come back to it.
func TestDesktopLinkShowsTheDesktop(t *testing.T) {
	r := newRig(t)
	alicesDesks(r)
	sess, c := r.signedIn(t)
	res, body := r.do(t, http.MethodGet, "/desktops/ns/alice-desk", "", nil, c)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("answered %s", res.Status)
	}
	wantPageHeaders(t, "the page", res.Header)
	for _, want := range []string{
		"<h1>alice-desk</h1>", `action="/desktops/open"`, `action="/desktops/stop"`, ">Restart<",
		`name="back" value="desktop"`, `data-list="/desktops/list?name=alice-desk&amp;ns=ns"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s: %s", want, body)
		}
	}
	for _, not := range []string{"design-alice", ">Claim<", `aria-label="lab"`} {
		if strings.Contains(body, not) {
			t.Errorf("the page shows %s, not of this desktop", not)
		}
	}

	_, body = r.do(t, http.MethodGet, "/desktops/list?ns=ns&name=alice-desk", "", nil, c)
	if !strings.Contains(body, `aria-label="alice-desk"`) || strings.Contains(body, "design-alice") {
		t.Errorf("the page's list is not the desktop's alone: %s", body)
	}

	form := url.Values{"csrf": {r.store.CSRF(sess)}, "ns": {"ns"}, "name": {"alice-desk"}, "uid": {"au"}, "back": {"desktop"}}
	res, _ = r.do(t, http.MethodPost, "/desktops/stop", r.srv.URL, form, c)
	if loc := res.Header.Get("Location"); loc != "/desktops/ns/alice-desk?said=stop" {
		t.Errorf("a stop from the page went to %q", loc)
	}
	form.Set("ns", "../../evil.example")
	res, _ = r.do(t, http.MethodPost, "/desktops/stop", r.srv.URL, form, c)
	if loc := res.Header.Get("Location"); loc != "/desktops/..%2F..%2Fevil.example/alice-desk?said=stop" {
		t.Errorf("a stop naming a path went to %q", loc)
	}
	form = url.Values{"csrf": {r.store.CSRF(sess)}, "ns": {"other"}, "claim": {"design-x"}, "claimuid": {"cu"}, "back": {"desktop"}}
	res, _ = r.do(t, http.MethodPost, "/desktops/giveback", r.srv.URL, form, c)
	if loc := res.Header.Get("Location"); loc != "/?said=giveback" {
		t.Errorf("a give back went to %q", loc)
	}

	_, body = r.do(t, http.MethodGet, "/desktops/confirm?act=restart&ns=ns&uid=au&claimuid=&back=desktop", "", nil, c)
	if !strings.Contains(body, `href="/desktops/ns/alice-desk">Cancel`) || !strings.Contains(body, `name="back" value="desktop"`) {
		t.Errorf("the confirm does not lead back: %s", body)
	}
}

// Another's desktop, one that does not exist, and one of a namespace
// the door does not serve answer alike, to the byte.
func TestDesktopLinkNotYoursIsOneAnswer(t *testing.T) {
	r := newRig(t)
	alicesDesks(r)
	_, c := r.signedIn(t)
	var first string
	for _, path := range []string{
		"/desktops/ns/bob-desk", "/desktops/ns/nothing", "/desktops/unserved/alice-desk",
		"/desktops/ns/design-alice", "/desktops/other/alice-desk", "/desktops/ns%2Fx/alice-desk",
	} {
		res, body := r.do(t, http.MethodGet, path, "", nil, c)
		if res.StatusCode != http.StatusNotFound || !strings.Contains(body, desks.ErrNotYours.Error()) {
			t.Errorf("%s answered %s %s", path, res.Status, body)
		}
		wantPageHeaders(t, path, res.Header)
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s answered other bytes than the first", path)
		}
		if strings.Contains(body, "bob") || strings.Contains(body, "unserved") || strings.Contains(body, "nothing") {
			t.Errorf("%s echoes its address", path)
		}
	}

	// Its list, the page's script reads, says so the same way.
	_, body := r.do(t, http.MethodGet, "/desktops/list?ns=ns&name=bob-desk", "", nil, c)
	if !strings.Contains(body, desks.ErrNotYours.Error()) || strings.Contains(body, "alice-desk") {
		t.Errorf("the list of another's desktop says %s", body)
	}
}

// Signed out, the page's list sends its script to sign in and back to
// the desktop.
func TestDesktopListSignsInAndBack(t *testing.T) {
	r := newRig(t)
	res, _ := r.do(t, http.MethodGet, "/desktops/list?ns=ns&name=alice-desk", "", nil)
	if res.StatusCode != http.StatusUnauthorized ||
		res.Header.Get("X-Door-Sign-In") != "/signin?return=%2Fdesktops%2Fns%2Falice-desk" {
		t.Errorf("answered %s with %q", res.Status, res.Header.Get("X-Door-Sign-In"))
	}
	res, _ = r.do(t, http.MethodGet, "/desktops/list", "", nil)
	if res.Header.Get("X-Door-Sign-In") != "/signin" {
		t.Errorf("the whole list's sign-in is %q", res.Header.Get("X-Door-Sign-In"))
	}
}
