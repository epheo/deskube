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
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/browsertest"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// alicesStarts are a pool's desktop stopped, a declared one stopped, a
// claim in line, and a desktop that cannot start.
func alicesStarts(r *rig) {
	r.desks.view.Rows = []desks.Row{
		{Namespace: "ns", Name: "design-alice", UID: "du", Pool: "design", Assignment: vdiv1alpha1.AssignmentPersonal,
			State: desks.State{Label: "Stopped"}, Start: true, Open: true, GiveBack: true,
			Claim: &desks.Claim{Name: "design-x", UID: "cu", Phase: vdiv1alpha1.ClaimBound, DesktopName: "design-alice"},
			Steps: []desks.Step{
				{Label: "A seat for you", State: desks.StepDone},
				{Label: "Starting the desktop", State: desks.StepNow, Note: "Starting", Since: time.Now().Add(-12 * time.Second)},
				{Label: "Ready to stream", State: desks.StepTodo},
				{Label: "Connecting this browser", State: desks.StepTodo},
			}},
		{Namespace: "ns", Name: "alice-desk", UID: "au", State: desks.State{Label: "Stopped"}, Start: true, Open: true},
		{Namespace: "ns", Pool: "cad", Line: true, State: desks.State{Label: "2nd in line", Tone: desks.ToneWarn},
			Hint: "Every seat is taken. When one frees up, it starts for you.", GiveBack: true,
			Claim: &desks.Claim{Name: "cad-x", UID: "qu", Phase: vdiv1alpha1.ClaimWaiting, Position: 2}},
		{Namespace: "ns", Name: "lab-alice", UID: "lu", State: desks.State{Label: "Failed", Tone: desks.ToneDanger},
			Hint:    "the image needs nestedSandboxes: an admin sets it true on the desktop or its class",
			Problem: "Desktop ns/lab-alice, ImageNeedsUnmet: the image needs nestedSandboxes: an admin sets it true on the desktop or its class"},
	}
	r.desks.view.Offers = []desks.Offer{{Namespace: "ns", Name: "lab", Claimable: true, State: desks.State{Label: "Ready"}}}
}

func (r *rig) post(t *testing.T, path string, c *http.Cookie, csrf string, form url.Values) (*http.Response, string) {
	t.Helper()
	form.Set("csrf", csrf)
	return r.do(t, http.MethodPost, path, r.srv.URL, form, c)
}

// One Open per tile: it takes a seat on an offer, starts what is
// stopped, each as the person, and goes to the start.
func TestOpenTakesASeatOrStarts(t *testing.T) {
	r := newRig(t)
	alicesStarts(r)
	sess, c := r.signedIn(t)
	csrf := r.store.CSRF(sess)
	for _, step := range []struct {
		form url.Values
		to   string
	}{
		{url.Values{"ns": {"ns"}, "pool": {"lab"}}, startingPath + "?claim=lab-x&ns=ns"},
		{url.Values{"ns": {"ns"}, "name": {"design-alice"}, "uid": {"du"}, "claim": {"design-x"}, "claimuid": {"cu"}},
			startingPath + "?claim=design-x&ns=ns"},
		{url.Values{"ns": {"ns"}, "name": {"alice-desk"}, "uid": {"au"}}, startingPath + "?name=alice-desk&ns=ns"},
		// In line: Open goes to the line, and starts nothing.
		{url.Values{"ns": {"ns"}, "claim": {"cad-x"}, "claimuid": {"qu"}}, startingPath + "?claim=cad-x&ns=ns"},
	} {
		res, _ := r.post(t, "/desktops/open", c, csrf, step.form)
		if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != step.to {
			t.Errorf("open %v answered %s to %q; want %q", step.form, res.Status, res.Header.Get("Location"), step.to)
		}
	}
	if want := []string{"alice claim ns/lab"}; !slices.Equal(r.desks.acts, want) {
		t.Errorf("acts %v; want %v", r.desks.acts, want)
	}
	if want := []string{"alice design-x start", "alice alice-desk start"}; !slices.Equal(r.desks.running, want) {
		t.Errorf("starts %v; want %v", r.desks.running, want)
	}

	// Open twice on one offer: the second goes to the first's start.
	r.desks.claimErr = desks.ErrHeld{Why: "You already hold a desktop of this pool."}
	res, _ := r.post(t, "/desktops/open", c, csrf, url.Values{"ns": {"ns"}, "pool": {"design"}})
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != startingPath+"?claim=design-x&ns=ns" {
		t.Errorf("a second Open answered %s to %q", res.Status, loc)
	}
}

// What is not the person's opens nothing, and says so as any other
// address does; a row changed since the page was read starts nothing.
func TestOpenRefusesWhatIsNotTheirs(t *testing.T) {
	r := newRig(t)
	alicesStarts(r)
	sess, c := r.signedIn(t)
	csrf := r.store.CSRF(sess)
	var first string
	for _, form := range []url.Values{
		{"ns": {"ns"}, "name": {"bob-desk"}},
		{"ns": {"unserved"}, "name": {"alice-desk"}},
		{"ns": {"ns"}, "claim": {"bob-claim"}},
		{"ns": {"ns"}},
	} {
		res, body := r.post(t, "/desktops/open", c, csrf, form)
		if res.StatusCode != http.StatusNotFound || !strings.Contains(body, desks.ErrNotYours.Error()) {
			t.Errorf("open %v answered %s", form, res.Status)
		}
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("open %v answered other bytes", form)
		}
	}
	res, _ := r.post(t, "/desktops/open", c, csrf, url.Values{"ns": {"ns"}, "name": {"alice-desk"}, "uid": {"another"}})
	if res.StatusCode != http.StatusConflict {
		t.Errorf("a desktop made again answered %s", res.Status)
	}
	if len(r.desks.running) != 0 || len(r.desks.acts) != 0 {
		t.Errorf("refused opens acted: %v %v", r.desks.running, r.desks.acts)
	}
}

// Leave the line is a form as every act: its CSRF token and Origin
// checked, then the person's own claim, by name and uid.
func TestLeaveTheLineRoute(t *testing.T) {
	r := newRig(t)
	alicesStarts(r)
	sess, c := r.signedIn(t)
	form := url.Values{"ns": {"ns"}, "claim": {"cad-x"}, "claimuid": {"qu"}}
	for what, origin := range map[string]string{"Origin null": "null", "another site": "https://evil.example"} {
		form.Set("csrf", r.store.CSRF(sess))
		if res, _ := r.do(t, http.MethodPost, "/desktops/leave", origin, form, c); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s answered %s", what, res.Status)
		}
	}
	if res, _ := r.post(t, "/desktops/leave", c, "", form); res.StatusCode != http.StatusForbidden {
		t.Errorf("no CSRF token answered %s", res.Status)
	}
	if len(r.desks.acts) != 0 {
		t.Fatalf("refused leaves acted: %v", r.desks.acts)
	}
	res, _ := r.post(t, "/desktops/leave", c, r.store.CSRF(sess), form)
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || loc != "/?said=leave" {
		t.Fatalf("leave answered %s to %q", res.Status, loc)
	}
	if want := []string{"alice leave ns/cad-x qu"}; !slices.Equal(r.desks.acts, want) {
		t.Errorf("acts %v; want %v", r.desks.acts, want)
	}
	if _, body := r.do(t, http.MethodGet, "/?said=leave", "", nil, c); !strings.Contains(body, "You left the line.") {
		t.Error("the page does not say the person left the line")
	}
}

// Each tile has one way on: Open, Leave the line, or what to send an
// admin; and its menu the rest.
func TestTilesOfferOneWayOn(t *testing.T) {
	r := newRig(t)
	alicesStarts(r)
	_, c := r.signedIn(t)
	_, body := r.do(t, http.MethodGet, "/", "", nil, c)
	tiles := strings.Split(body, `<section class="tile`)[1:]
	if len(tiles) != 5 {
		t.Fatalf("%d tiles; want 5", len(tiles))
	}
	for i, want := range []string{
		`>Open</button>`, `>Open</button>`, `>Leave the line</button>`, `>What to send your admin</a>`, `>Open</button>`,
	} {
		if !strings.Contains(tiles[i], want) {
			t.Errorf("tile %d lacks %s: %s", i, want, tiles[i])
		}
	}
	if !strings.Contains(tiles[2], ">2nd in line<") {
		t.Errorf("the line's tile does not say its place: %s", tiles[2])
	}
	if !strings.Contains(tiles[3], ">Cannot start<") || !strings.Contains(tiles[3], `href="/desktops/starting?name=lab-alice&amp;ns=ns"`) {
		t.Errorf("the failed tile: %s", tiles[3])
	}
	if !strings.Contains(tiles[0], `data-own="desk-ns-design-x"`) || !strings.Contains(tiles[0], ">Open in its own window<") ||
		!strings.Contains(tiles[0], ">Give back<") {
		t.Errorf("the pool's tile menu: %s", tiles[0])
	}
	if strings.Contains(body, ">Start<") || strings.Contains(body, ">Claim<") {
		t.Error("a tile offers Start or Claim beside its Open")
	}
}

// The start shows its steps as status times them, the line its place,
// and a desktop that cannot start its own words, to copy for an admin.
func TestStartingPage(t *testing.T) {
	r := newRig(t)
	alicesStarts(r)
	_, c := r.signedIn(t)
	res, body := r.do(t, http.MethodGet, startingPath+"?ns=ns&claim=design-x", "", nil, c)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("answered %s", res.Status)
	}
	wantPageHeaders(t, "the start", res.Header)
	for _, want := range []string{
		"Starting design-alice", "A seat for you", "Starting the desktop", "(Starting)", ">12 s<", "Connecting this browser",
		`data-steps="/desktops/steps?ns=ns&amp;claim=design-x"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the start lacks %s: %s", want, body)
		}
	}
	for _, not := range []string{"data-auto", "progress", "about"} {
		if strings.Contains(body, not) {
			t.Errorf("the start says %s", not)
		}
	}

	_, body = r.do(t, http.MethodGet, startingPath+"?ns=ns&claim=cad-x", "", nil, c)
	if !strings.Contains(body, "In line for pool cad") || !strings.Contains(body, `action="/desktops/leave"`) {
		t.Errorf("the line's start: %s", body)
	}
	_, body = r.do(t, http.MethodGet, startingPath+"?ns=ns&name=lab-alice", "", nil, c)
	if !strings.Contains(body, "lab-alice cannot start") ||
		!strings.Contains(body, `readonly rows="3">Desktop ns/lab-alice, ImageNeedsUnmet: the image needs nestedSandboxes`) {
		t.Errorf("the failed start: %s", body)
	}
	if strings.Count(body, "href=") != strings.Count(body, `href="/`) {
		t.Errorf("the failed start links off the door: %s", body)
	}

	r.desks.view.Rows[1].Ready, r.desks.view.Rows[1].Start = true, false
	_, body = r.do(t, http.MethodGet, stepsPath+"?ns=ns&name=alice-desk", "", nil, c)
	if !strings.Contains(body, `data-auto`) || !strings.Contains(body, `name="name" value="alice-desk"`) ||
		strings.Contains(body, "<html") {
		t.Errorf("a ready start's steps: %s", body)
	}

	var first string
	for _, q := range []string{"ns=ns&name=bob-desk", "ns=other&name=alice-desk", "ns=ns&claim=bob-x", "ns=ns"} {
		res, body := r.do(t, http.MethodGet, startingPath+"?"+q, "", nil, c)
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s answered %s", q, res.Status)
		}
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s answered other bytes", q)
		}
	}
}

// Signed out, a start's steps send the script to sign in, and back to
// the start.
func TestStepsSignInAndBack(t *testing.T) {
	r := newRig(t)
	res, _ := r.do(t, http.MethodGet, stepsPath+"?ns=ns&claim=design-x", "", nil)
	loc := res.Header.Get("X-Door-Sign-In")
	want := "/signin?" + url.Values{"return": {startingPath + "?ns=ns&claim=design-x"}}.Encode()
	if res.StatusCode != http.StatusUnauthorized || loc != want {
		t.Errorf("answered %s to %q; want %q", res.Status, loc, want)
	}
}

// Times say when, in the browser's zone, each from its own object; the
// idle stop warns its tile soonBefore it.
func TestTilesSayWhen(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	now := time.Now()
	r.desks.view.Rows = []desks.Row{
		{Namespace: "ns", Name: "soon", UID: "1", Ready: true, Open: true, StopAt: now.Add(3*time.Minute + 10*time.Second),
			FreeSince: now.Add(-time.Hour), State: desks.State{Label: "Ready"}},
		{Namespace: "ns", Name: "later", UID: "2", Ready: true, Open: true, StopAt: now.Add(2 * time.Hour),
			State: desks.State{Label: "Ready"}},
		{Namespace: "ns", Name: "shared", UID: "3", Ready: true, Open: true, StopAt: now.Add(time.Minute), IdleGivesBack: true,
			State: desks.State{Label: "Ready"}},
		{Namespace: "ns", Name: "kept", UID: "4", Pool: "design", Start: true, Open: true, State: desks.State{Label: "Stopped"},
			Claim: &desks.Claim{Name: "design-k", UID: "k", ReleaseAt: now.Add(72 * time.Hour)}},
	}
	_, body := r.do(t, http.MethodGet, "/", "", nil, c)
	tiles := strings.Split(body, `<section class="tile`)[1:]
	if len(tiles) != 4 {
		t.Fatalf("%d tiles", len(tiles))
	}
	stop := iso(r.desks.view.Rows[0].StopAt)
	for i, want := range [][]string{
		{` soon"`, "No session since ", "Stops at ", `datetime="` + stop + `"`, "in 3 minutes. Open keeps it running."},
		{"Stops at ", " if nobody opens it. Its files stay."},
		{` soon"`, "Goes back to its pool at ", "its files are deleted. Open keeps it."},
		{"Given back at ", ": the desktop and its files are deleted."},
	} {
		for _, w := range want {
			if !strings.Contains(tiles[i], w) {
				t.Errorf("tile %d lacks %q: %s", i, w, tiles[i])
			}
		}
	}
	if strings.HasPrefix(tiles[1], ` soon`) {
		t.Errorf("a stop two hours away warns: %s", tiles[1])
	}
}

// A count of seats free shows where the person may get the pool alone.
func TestSeatsShowOnlyWhenCounted(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	ready := desks.State{Label: "Ready", Tone: desks.ToneOK}
	r.desks.view.Offers = []desks.Offer{
		{Namespace: "ns", Name: "uncounted", Claimable: true, State: ready, Free: 3},
		{Namespace: "ns", Name: "counted", Claimable: true, State: ready, Counted: true, Free: 3},
		{Namespace: "ns", Name: "full", Claimable: true, State: ready, Counted: true},
	}
	_, body := r.do(t, http.MethodGet, "/", "", nil, c)
	tiles := strings.Split(body, `<section class="tile`)[1:]
	if strings.Contains(tiles[0], "free") || !strings.Contains(tiles[0], ">Ready<") {
		t.Errorf("an uncounted pool: %s", tiles[0])
	}
	if !strings.Contains(tiles[1], ">3 seats free<") {
		t.Errorf("a counted pool: %s", tiles[1])
	}
	if !strings.Contains(tiles[2], ">No seat free<") || !strings.Contains(tiles[2], "Open puts you in line") {
		t.Errorf("a full pool: %s", tiles[2])
	}
}

// The manifest names the door alone: a browser fetches it with no
// cookie, and it is the same with one.
func TestManifest(t *testing.T) {
	r := newRig(t)
	alicesStarts(r)
	res, body := r.do(t, http.MethodGet, manifestPath, "", nil)
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("answered %s %s", res.Status, res.Header.Get("Content-Type"))
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if m["name"] != "Studio" || m["start_url"] != "/" || m["scope"] != "/" || m["display"] != "standalone" {
		t.Errorf("manifest %v", m)
	}
	for _, name := range []string{"design", "alice", "lab", "cad"} {
		if strings.Contains(body, name) {
			t.Errorf("the manifest names %s: %s", name, body)
		}
	}
	if len(res.Cookies()) != 0 {
		t.Errorf("the manifest sets %v", res.Cookies())
	}
	_, c := r.signedIn(t)
	if _, signed := r.do(t, http.MethodGet, manifestPath, "", nil, c); signed != body {
		t.Errorf("signed in, the manifest is %s", signed)
	}
	for _, icon := range []string{"/static/icon-192.png", "/static/icon-512.png", "/static/icon.svg"} {
		if res, _ := r.do(t, http.MethodGet, icon, "", nil); res.StatusCode != http.StatusOK {
			t.Errorf("%s answered %s", icon, res.Status)
		}
	}
	res, body = r.do(t, http.MethodGet, "/signin", "", nil)
	csp := res.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "manifest-src 'self'") || strings.Contains(csp, "unsafe-inline") ||
		!strings.Contains(body, `<link rel="manifest" href="/manifest.webmanifest">`) {
		t.Errorf("CSP %q, page %s", csp, body)
	}
}

// In Chromium: Open on a stopped desktop starts it and shows its start,
// which plays it the moment it is Ready. The list's filter hides what
// does not match.
func TestBrowserStartPlaysOnceReady(t *testing.T) {
	r := newSizeRig(t)
	r.desks.set(func(v *desks.View) {
		v.Rows = []desks.Row{
			{Namespace: "ns", Name: "alice-desk", UID: "u", Start: true, Open: true, State: desks.State{Label: "Stopped"},
				Steps: []desks.Step{{Label: "Starting the desktop", State: desks.StepTodo}}},
			{Namespace: "ns", Name: "other-desk", UID: "o", Start: true, Open: true, State: desks.State{Label: "Stopped"}},
		}
	})
	_, port, err := net.SplitHostPort(strings.TrimPrefix(r.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	door := "http://localhost:" + port
	c := browsertest.Start(t)
	c.Call(t, "Page.navigate", map[string]any{"url": door + "/signin"}, nil)
	c.Until(t, "Paste a token")
	c.Eval(t, `document.getElementById('token').value = 't-alice';
		document.querySelector('form.paste button').click(); 'sent'`)
	c.Until(t, "Your desktops")

	c.Eval(t, `const f = document.getElementById('find'); f.value = 'other';
		f.dispatchEvent(new Event('input')); 'typed'`)
	if hidden := c.Eval(t, `String(document.querySelector('[aria-label="alice-desk"]').hidden)`); hidden != "true" {
		t.Errorf("the filter left alice-desk shown")
	}
	c.Eval(t, `const g = document.getElementById('find'); g.value = '';
		g.dispatchEvent(new Event('input')); 'cleared'`)

	c.Eval(t, `document.querySelector('section[aria-label="alice-desk"] form[action="/desktops/open"]:not([data-own])').submit(); 'sent'`)
	c.Until(t, "Starting alice-desk")
	r.desks.mu.Lock()
	started := slices.Clone(r.desks.running)
	r.desks.mu.Unlock()
	if !slices.Equal(started, []string{"alice alice-desk start"}) {
		t.Fatalf("the start reached the door as %v", started)
	}
	r.desks.set(func(v *desks.View) {
		v.Rows = []desks.Row{{Namespace: "ns", Name: "alice-desk", UID: "u", Open: true, Ready: true,
			State: desks.State{Label: "Ready"}}}
	})
	c.Until(t, "Full screen")
	if got := c.Eval(t, "location.pathname"); !strings.HasPrefix(got, "/player/") {
		t.Errorf("the start went to %s", got)
	}
}
