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
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

type names map[string]string

func (n names) Review(_ context.Context, token string) (string, error) {
	if u, ok := n[token]; ok {
		return u, nil
	}
	return "", auth.ErrRejected
}

type fakeDesks struct {
	mu      sync.Mutex
	view    *desks.View
	err     error
	running []string
	// acts logs every other write: claims, give backs, lines left.
	acts []string
	// claimErr is what Claim answers, when set.
	claimErr error
}

func (f *fakeDesks) Read(context.Context, desks.Caller) (*desks.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.view == nil {
		return nil, f.err
	}
	v := *f.view
	return &v, f.err
}

// set changes the view while a browser reads it.
func (f *fakeDesks) set(fn func(*desks.View)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.view)
}
func (f *fakeDesks) Claim(_ context.Context, c desks.Caller, ns, pool string) (string, error) {
	if f.claimErr != nil {
		return "", f.claimErr
	}
	f.acts = append(f.acts, c.Username()+" claim "+ns+"/"+pool)
	return pool + "-x", nil
}
func (f *fakeDesks) SetRunning(_ context.Context, c desks.Caller, _, claim string, _ types.UID, on bool) error {
	f.running = append(f.running, c.Username()+" "+claim+" "+map[bool]string{true: "start", false: "stop"}[on])
	return nil
}
func (f *fakeDesks) SetDesktopRunning(_ context.Context, c desks.Caller, _, name string, _ types.UID, on bool) error {
	f.running = append(f.running, c.Username()+" "+name+" "+map[bool]string{true: "start", false: "stop"}[on])
	return nil
}
func (f *fakeDesks) Restart(context.Context, desks.Caller, string, string, types.UID) error {
	return nil
}
func (f *fakeDesks) GiveBack(_ context.Context, c desks.Caller, ns, claim string, _ types.UID) error {
	f.acts = append(f.acts, c.Username()+" giveback "+ns+"/"+claim)
	return nil
}
func (f *fakeDesks) LeaveLine(_ context.Context, c desks.Caller, ns, claim string, uid types.UID) error {
	f.acts = append(f.acts, c.Username()+" leave "+ns+"/"+claim+" "+string(uid))
	return nil
}

type noDesktops struct{}

func (noDesktops) Desktop(context.Context, desks.Caller, string, string) (*vdiv1alpha1.VdiInstance, error) {
	return nil, desks.ErrNotYours
}
func (noDesktops) DesktopNow(context.Context, desks.Caller, string, string) (*vdiv1alpha1.VdiInstance, error) {
	return nil, desks.ErrNotYours
}
func (noDesktops) RequestPairing(context.Context, desks.Caller, string, string, string) (string, error) {
	return "", desks.ErrNotYours
}
func (noDesktops) Cached(context.Context, string, string) (*vdiv1alpha1.VdiInstance, bool) {
	return nil, false
}

type rig struct {
	srv   *httptest.Server
	store *auth.Store
	desks *fakeDesks
}

func newRig(t *testing.T) *rig {
	t.Helper()
	keys, err := auth.NewKeys(auth.RandomSecret())
	if err != nil {
		t.Fatal(err)
	}
	reviewer := names{"t-alice": "alice"}
	store := auth.NewStore(keys, reviewer, time.Hour)
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: store, Desktops: noDesktops{}, Bridge: play.NoBridge{},
		TTL: time.Minute, Ceiling: time.Hour, Recheck: time.Minute, PairTimeout: time.Minute,
	})
	fd := &fakeDesks{view: &desks.View{User: "alice"}}
	s, err := New(Config{Title: "Studio", Keys: keys, Store: store, Reviewer: reviewer, Desks: fd, Hub: hub, Paste: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &rig{srv: srv, store: store, desks: fd}
}

// signedIn is alice's session cookie, as the browser holds it.
func (r *rig) signedIn(t *testing.T) (*auth.Session, *http.Cookie) {
	t.Helper()
	s := r.store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice"})
	rec := httptest.NewRecorder()
	r.store.SetCookie(rec, s)
	return s, rec.Result().Cookies()[0]
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (r *rig) do(t *testing.T, method, path, origin string, form url.Values, cookies ...*http.Cookie) (*http.Response, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, r.srv.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(b)
}

func TestForeignOriginRefused(t *testing.T) {
	r := newRig(t)
	sess, c := r.signedIn(t)
	csrf := url.Values{"csrf": {r.store.CSRF(sess)}}
	routes := []struct{ method, path string }{
		{http.MethodGet, "/"}, {http.MethodGet, "/desktops/list"}, {http.MethodPost, "/desktops/start"},
		{http.MethodPost, "/api/play/x/keep"}, {http.MethodPost, "/api/play/x/resize"},
		{http.MethodPost, "/signout"}, {http.MethodPost, "/auth/token"},
		{http.MethodGet, "/signin"},
	}
	for _, route := range routes {
		for _, origin := range []string{"null", "https://evil.example"} {
			res, _ := r.do(t, route.method, route.path, origin, csrf, c)
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s with Origin %s answered %s", route.method, route.path, origin, res.Status)
			}
		}
	}
	res, _ := r.do(t, http.MethodPost, "/desktops/start", "", csrf, c)
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("a write naming no Origin answered %s", res.Status)
	}
	if len(r.desks.running) != 0 {
		t.Errorf("a refused request acted: %v", r.desks.running)
	}
	res, _ = r.do(t, http.MethodPost, "/desktops/start", r.srv.URL, url.Values{
		"csrf": {r.store.CSRF(sess)}, "ns": {"ns"}, "claim": {"design-x"}, "claimuid": {"u"},
	}, c)
	if res.StatusCode != http.StatusSeeOther || len(r.desks.running) != 1 || r.desks.running[0] != "alice design-x start" {
		t.Fatalf("a same-origin start answered %s, acted %v", res.Status, r.desks.running)
	}
}

func TestFormsCarryCSRF(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	other := r.store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice"})
	for name, form := range map[string]url.Values{
		"none":            {"ns": {"ns"}, "claim": {"x"}},
		"another session": {"ns": {"ns"}, "claim": {"x"}, "csrf": {r.store.CSRF(other)}},
	} {
		res, _ := r.do(t, http.MethodPost, "/desktops/stop", r.srv.URL, form, c)
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: answered %s", name, res.Status)
		}
	}
	res, body := r.do(t, http.MethodPost, "/api/play/x/keep", r.srv.URL, url.Values{}, c)
	if res.StatusCode != http.StatusForbidden || !strings.Contains(body, "out of date") {
		t.Errorf("an API call without its CSRF header answered %s %s", res.Status, body)
	}
	if len(r.desks.running) != 0 {
		t.Errorf("a forged form acted: %v", r.desks.running)
	}
}

var hiddenCSRF = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func TestPastedTokenSignsIn(t *testing.T) {
	r := newRig(t)
	res, body := r.do(t, http.MethodGet, "/signin", "", nil)
	m := hiddenCSRF.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("sign-in page %s, CSRF %v", res.Status, m)
	}
	pre := res.Cookies()
	res, _ = r.do(t, http.MethodPost, "/auth/token", r.srv.URL, url.Values{"token": {"t-alice"}}, pre...)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("a sign-in form without its CSRF token answered %s", res.Status)
	}
	res, body = r.do(t, http.MethodPost, "/auth/token", r.srv.URL, url.Values{"token": {"t-alice"}, "csrf": {m[1]}}, pre...)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "Signed in as alice") {
		t.Fatalf("sign-in answered %s %q", res.Status, body)
	}
	var session *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == "__Host-deskube-door" {
			session = c
		}
	}
	if session == nil || !session.HttpOnly || !session.Secure || session.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie %+v", session)
	}
	res, body = r.do(t, http.MethodGet, "/", "", nil, session)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "Your desktops") {
		t.Fatalf("desktops page %s", res.Status)
	}
	res, body = r.do(t, http.MethodPost, "/auth/token", r.srv.URL, url.Values{"token": {"t-nobody"}, "csrf": {m[1]}}, pre...)
	if res.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "does not accept") {
		t.Fatalf("a token the cluster refuses answered %s", res.Status)
	}
}

// An ended sign-in sends the browser to sign in again, and says why.
func TestEndedSessionSaysWhy(t *testing.T) {
	r := newRig(t)
	sess, c := r.signedIn(t)
	r.store.End(sess, auth.Expired)
	res, _ := r.do(t, http.MethodGet, "/player/x", "", nil, c)
	loc := res.Header.Get("Location")
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/signin?") || !strings.Contains(loc, "why=expired") {
		t.Fatalf("answered %s to %s", res.Status, loc)
	}
	if !strings.Contains(loc, "return=%2Fplayer%2Fx") {
		t.Errorf("the sign-in does not lead back: %s", loc)
	}
	_, body := r.do(t, http.MethodGet, loc, "", nil)
	if !strings.Contains(body, "Your sign-in ended. Sign in again.") {
		t.Error("the sign-in page does not say why")
	}
	res, body = r.do(t, http.MethodPost, "/api/play/x/keep", r.srv.URL, url.Values{}, c)
	if res.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "Your sign-in ended") {
		t.Errorf("the player's call answered %s %s", res.Status, body)
	}
}

func TestRejectedTokenSignsOut(t *testing.T) {
	r := newRig(t)
	sess, c := r.signedIn(t)
	r.desks.err = desks.ErrUnauthorized
	res, _ := r.do(t, http.MethodGet, "/", "", nil, c)
	if res.StatusCode != http.StatusSeeOther || !strings.Contains(res.Header.Get("Location"), "why=rejected") {
		t.Fatalf("answered %s to %s", res.Status, res.Header.Get("Location"))
	}
	if sess.Ended() != auth.Rejected {
		t.Errorf("the session lives on: %q", sess.Ended())
	}
}

func TestPagesStayOutOfFrames(t *testing.T) {
	r := newRig(t)
	res, _ := r.do(t, http.MethodGet, "/signin", "", nil)
	if !strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
		res.Header.Get("X-Frame-Options") != "DENY" || res.Header.Get("Referrer-Policy") != "same-origin" {
		t.Errorf("headers %v", res.Header)
	}
}

func TestGiveBackOnAPoolOnly(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	claim := &desks.Claim{Name: "design-x", UID: "cu", Phase: vdiv1alpha1.ClaimBound, Running: true, DesktopName: "design-alice"}
	r.desks.view.Rows = []desks.Row{
		{Namespace: "ns", Name: "design-alice", UID: "du", Pool: "design", Assignment: vdiv1alpha1.AssignmentPersonal,
			Claim: claim, GiveBack: true, Stop: true, State: desks.State{Label: "Ready"}},
		{Namespace: "ns", Name: "alice-desk", UID: "au", State: desks.State{Label: "Ready"}, Stop: true},
	}
	_, body := r.do(t, http.MethodGet, "/", "", nil, c)
	if n := strings.Count(body, ">Give back<"); n != 1 {
		t.Fatalf("%d Give back buttons; want the pool's only", n)
	}
	_, body = r.do(t, http.MethodGet, "/desktops/confirm?act=giveback&ns=ns&uid=du&claimuid=cu", "", nil, c)
	if !strings.Contains(body, "design-alice and its home, your files, are deleted for good.") {
		t.Errorf("the confirm does not say the files go: %s", body)
	}
	res, _ := r.do(t, http.MethodGet, "/desktops/confirm?act=giveback&ns=ns&uid=au", "", nil, c)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("a give back of a declared desktop was offered: %s", res.Status)
	}
}

func TestClaimOnlyWhenClaimable(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	r.desks.view.Offers = []desks.Offer{
		{Namespace: "ns", Name: "design", Claimable: true, State: desks.State{Label: "Ready"}},
		{Namespace: "ns", Name: "lab", Hint: "You may use this pool, but not claim here: an admin grants it."},
	}
	_, body := r.do(t, http.MethodGet, "/", "", nil, c)
	if n := strings.Count(body, `name="pool"`); n != 1 || !strings.Contains(body, `name="pool" value="design"`) {
		t.Fatalf("%d Opens of a pool; want design's only", n)
	}
}

type oneDesktop struct{}

func (oneDesktop) Desktop(_ context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	if c.Username() != "alice" || name != "alice-desk" {
		return nil, desks.ErrNotYours
	}
	v := &vdiv1alpha1.VdiInstance{}
	v.Namespace, v.Name, v.UID, v.Spec.Owner = ns, name, "u", "alice"
	v.Status.Phase = vdiv1alpha1.PhaseReady
	return v, nil
}
func (o oneDesktop) DesktopNow(ctx context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	return o.Desktop(ctx, c, ns, name)
}
func (oneDesktop) RequestPairing(context.Context, desks.Caller, string, string, string) (string, error) {
	return "", nil
}
func (oneDesktop) Cached(context.Context, string, string) (*vdiv1alpha1.VdiInstance, bool) {
	return nil, false
}

type pairedBridge struct{}

func (pairedBridge) Target(context.Context, *vdiv1alpha1.VdiInstance) (*url.URL, error) {
	return url.Parse("http://127.0.0.1:1")
}
func (pairedBridge) Paired(context.Context, *vdiv1alpha1.VdiInstance) (bool, error) { return true, nil }
func (pairedBridge) BeginPairing(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "", nil
}
func (pairedBridge) Entry(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "stream.html?hostId=1", nil
}
func (pairedBridge) CloseApp(context.Context, *vdiv1alpha1.VdiInstance) error { return nil }

func TestOpenShowsThePlayer(t *testing.T) {
	keys, _ := auth.NewKeys(auth.RandomSecret())
	store := auth.NewStore(keys, names{"t-alice": "alice"}, time.Hour)
	hub := play.NewHub(play.Config{Key: keys.Capability, Store: store, Desktops: oneDesktop{}, Bridge: pairedBridge{},
		TTL: time.Minute, Ceiling: time.Hour, Recheck: time.Minute, PairTimeout: time.Minute})
	fd := &fakeDesks{view: &desks.View{User: "alice", Rows: []desks.Row{
		{Namespace: "ns", Name: "alice-desk", UID: "u", Open: true, Ready: true, State: desks.State{Label: "Ready"}},
	}}}
	s, err := New(Config{Title: "Studio", Keys: keys, Store: store, Reviewer: names{}, Desks: fd, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	r := &rig{srv: srv, store: store, desks: fd}
	sess, c := r.signedIn(t)

	res, _ := r.do(t, http.MethodPost, "/desktops/open", srv.URL, url.Values{
		"csrf": {store.CSRF(sess)}, "ns": {"ns"}, "name": {"alice-desk"},
	}, c)
	player := res.Header.Get("Location")
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(player, "/player/") {
		t.Fatalf("open answered %s to %s", res.Status, player)
	}
	res, body := r.do(t, http.MethodGet, player, "", nil, c)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `sandbox="allow-scripts allow-pointer-lock"`) {
		t.Fatalf("player %s %s", res.Status, body)
	}
	if strings.Contains(body, "/play/") {
		t.Error("the page carries the link: only the script asks for it")
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/play/"+strings.TrimPrefix(player, "/player/")+"/keep", nil)
	req.Header.Set("Origin", srv.URL)
	req.Header.Set(csrfHeader, store.CSRF(sess))
	req.AddCookie(c)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var st playReply
	_ = json.NewDecoder(res.Body).Decode(&st)
	_ = res.Body.Close()
	if st.State != play.StateReady || !strings.HasPrefix(st.Src, "/play/") || !strings.HasSuffix(st.Src, "/stream.html?hostId=1") ||
		st.SignInLeft < 3000 {
		t.Fatalf("keep answered %+v", st)
	}
	bob := store.Start("bob", auth.MethodToken, auth.Grant{Token: "t-bob"})
	rec := httptest.NewRecorder()
	store.SetCookie(rec, bob)
	res, _ = r.do(t, http.MethodGet, player, "", nil, rec.Result().Cookies()[0])
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("bob opened alice's player: %s", res.Status)
	}
}
