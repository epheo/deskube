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
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

// clipDesks is alice's desktop, as the cache and the apiserver say it:
// each get past the rights cache counted.
type clipDesks struct {
	mu    sync.Mutex
	v     *vdiv1alpha1.VdiInstance
	deny  bool
	err   error
	asked int
}

func (c *clipDesks) DesktopNow(ctx context.Context, caller desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	c.mu.Lock()
	c.asked++
	c.mu.Unlock()
	return c.Desktop(ctx, caller, ns, name)
}

func (c *clipDesks) Desktop(_ context.Context, caller desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.err != nil:
		return nil, c.err
	case c.deny || ns != c.v.Namespace || name != c.v.Name || c.v.Spec.Owner != caller.Username():
		return nil, desks.ErrNotYours
	}
	return c.v.DeepCopy(), nil
}

func (c *clipDesks) RequestPairing(context.Context, desks.Caller, string, string, string) (string, error) {
	return "", nil
}

func (c *clipDesks) Cached(context.Context, string, string) (*vdiv1alpha1.VdiInstance, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.v.DeepCopy(), true
}

func (c *clipDesks) set(fn func(*clipDesks)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

// clipAgent plays the desktop's clipboard agent behind the hub.
type clipAgent struct {
	mu   sync.Mutex
	sets []string
	gets int
	text string
	err  error
}

func (a *clipAgent) Set(_ context.Context, _ *vdiv1alpha1.VdiInstance, text []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.sets = append(a.sets, string(text))
	return nil
}

func (a *clipAgent) Get(context.Context, *vdiv1alpha1.VdiInstance) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gets++
	if a.err != nil {
		return nil, a.err
	}
	return []byte(a.text), nil
}

func (a *clipAgent) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.sets) + a.gets
}

type clipRig struct {
	*rig
	desk   *clipDesks
	agent  *clipAgent
	sess   *auth.Session
	cookie *http.Cookie
}

func newClipRig(t *testing.T) *clipRig {
	t.Helper()
	keys, err := auth.NewKeys(auth.RandomSecret())
	if err != nil {
		t.Fatal(err)
	}
	store := auth.NewStore(keys, names{"t-alice": "alice"}, time.Hour)
	cd := &clipDesks{v: &vdiv1alpha1.VdiInstance{}}
	cd.v.Namespace, cd.v.Name, cd.v.UID, cd.v.Spec.Owner = "ns", "alice-desk", "u", "alice"
	cd.v.Status.Phase, cd.v.Status.Bridge, cd.v.Status.Clipboard = vdiv1alpha1.PhaseReady, "alice-desk-bridge", true
	agent := &clipAgent{text: "from the desktop"}
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: store, Desktops: cd, Bridge: pairedBridge{}, Clipboard: agent,
		TTL: time.Minute, Ceiling: time.Hour, Recheck: time.Minute, PairTimeout: time.Minute,
	})
	fd := &fakeDesks{view: &desks.View{User: "alice"}}
	s, err := New(Config{Title: "Studio", Keys: keys, Store: store, Reviewer: names{}, Desks: fd, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	r := &clipRig{rig: &rig{srv: srv, store: store, desks: fd}, desk: cd, agent: agent}
	r.sess, r.cookie = r.signedIn(t)
	return r
}

// call is the player's call as its script makes it, unless told
// otherwise: the door's Origin, its CSRF header, alice's cookie.
type call struct {
	verb, path, origin, csrf, kind string
	body                           io.Reader
	noCookie                       bool
}

func (r *clipRig) do(t *testing.T, c call) (*http.Response, string) {
	t.Helper()
	path := c.path
	if path == "" {
		path = "/api/clipboard/ns/alice-desk/" + c.verb
	}
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+path, c.body)
	switch c.origin {
	case "":
		req.Header.Set("Origin", r.srv.URL)
	case "none":
	default:
		req.Header.Set("Origin", c.origin)
	}
	switch c.csrf {
	case "":
		req.Header.Set(csrfHeader, r.store.CSRF(r.sess))
	case "none":
	default:
		req.Header.Set(csrfHeader, c.csrf)
	}
	if c.kind != "" {
		req.Header.Set("Content-Type", c.kind)
	}
	if !c.noCookie {
		req.AddCookie(r.cookie)
	}
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(b)
}

const plain = "text/plain; charset=utf-8"

func paste(text string) call {
	return call{verb: "set", kind: plain, body: strings.NewReader(text)}
}

// Both calls are refused as every other route refuses: another site's
// Origin, or none, no CSRF token of this session, no cookie.
func TestClipboardRefusedAsEveryRoute(t *testing.T) {
	r := newClipRig(t)
	other := r.store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice"})
	for _, verb := range []string{"set", "read"} {
		for what, c := range map[string]call{
			"Origin null":           {origin: "null"},
			"another site's Origin": {origin: "https://evil.example"},
			"no Origin":             {origin: "none"},
			"no CSRF token":         {csrf: "none"},
			"another session's":     {csrf: r.store.CSRF(other)},
			"a forged token":        {csrf: "forged"},
			"no cookie":             {noCookie: true},
		} {
			c.verb, c.kind, c.body = verb, plain, strings.NewReader("stolen")
			res, body := r.do(t, c)
			if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s with %s answered %s %s", verb, what, res.Status, body)
			}
			if strings.Contains(body, "from the desktop") {
				t.Errorf("%s with %s read the clipboard", verb, what)
			}
		}
	}
	if n := r.agent.calls(); n != 0 {
		t.Fatalf("refused calls reached the agent %d times", n)
	}
}

// The text goes both ways, verbatim, in answers no cache keeps, no
// browser sniffs and no frame shows, under the door pages' policy.
func TestClipboardMovesText(t *testing.T) {
	r := newClipRig(t)
	text := "pass\u00e9 word\r\n\ttabbed"
	res, body := r.do(t, paste(text))
	if res.StatusCode != http.StatusNoContent || body != "" {
		t.Fatalf("set answered %s %q", res.Status, body)
	}
	if len(r.agent.sets) != 1 || r.agent.sets[0] != text {
		t.Fatalf("the agent took %q", r.agent.sets)
	}
	res, body = r.do(t, call{verb: "read"})
	if res.StatusCode != http.StatusOK || body != "from the desktop" || res.Header.Get("Content-Type") != plain {
		t.Fatalf("read answered %s %q as %s", res.Status, body, res.Header.Get("Content-Type"))
	}
	page, _ := r.rig.do(t, http.MethodGet, "/signin", "", nil)
	for _, h := range []string{"Content-Security-Policy", "Cache-Control", "X-Content-Type-Options", "X-Frame-Options"} {
		if got, want := res.Header.Get(h), page.Header.Get(h); got != want || got == "" {
			t.Errorf("%s %q; the door's pages say %q", h, got, want)
		}
	}
	if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("headers %v", res.Header)
	}
	res, _ = r.do(t, call{verb: "copy"})
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("a third verb answered %s", res.Status)
	}
	if r.agent.calls() != 2 {
		t.Errorf("%d agent calls; want the two", r.agent.calls())
	}
}

// At most 1 MiB, text/plain in UTF-8 alone.
func TestClipboardTakesText(t *testing.T) {
	r := newClipRig(t)
	if res, _ := r.do(t, paste(strings.Repeat("a", play.MaxClipboard))); res.StatusCode != http.StatusNoContent {
		t.Fatalf("1 MiB answered %s", res.Status)
	}
	var mp bytes.Buffer
	w := multipart.NewWriter(&mp)
	_ = w.WriteField("text", "x")
	_ = w.Close()
	for what, c := range map[string]call{
		"over 1 MiB":  {kind: plain, body: strings.NewReader(strings.Repeat("a", play.MaxClipboard+1))},
		"JSON":        {kind: "application/json", body: strings.NewReader(`"x"`)},
		"a form":      {kind: "application/x-www-form-urlencoded", body: strings.NewReader("text=x")},
		"multipart":   {kind: w.FormDataContentType(), body: &mp},
		"HTML":        {kind: "text/html; charset=utf-8", body: strings.NewReader("<b>x</b>")},
		"Latin-1":     {kind: "text/plain; charset=iso-8859-1", body: strings.NewReader("caf\xe9")},
		"no UTF-8":    {kind: plain, body: strings.NewReader("caf\xe9")},
		"no type":     {body: strings.NewReader("x")},
		"a bad type":  {kind: "text/plain; charset", body: strings.NewReader("x")},
		"half a rune": {kind: plain, body: strings.NewReader("\xe2\x82")},
		"a surrogate": {kind: plain, body: strings.NewReader("\xed\xa0\x80")},
	} {
		c.verb = "set"
		res, body := r.do(t, c)
		want := http.StatusUnsupportedMediaType
		if what == "over 1 MiB" {
			want = http.StatusRequestEntityTooLarge
		}
		if res.StatusCode != want {
			t.Errorf("%s answered %s %s", what, res.Status, body)
		}
	}
	if len(r.agent.sets) != 1 {
		t.Fatalf("the agent took %d sets; want the 1 MiB one", len(r.agent.sets))
	}
}

// Each call asks as the person, then, past the rights cache, whatever
// they opened before: a right revoked since, an owner of another name, the clipboard turned
// off, each refuses, and nothing reaches the agent.
func TestClipboardAsksEachCall(t *testing.T) {
	r := newClipRig(t)
	if _, err := r.desk.Desktop(context.Background(), r.sess, "ns", "alice-desk"); err != nil {
		t.Fatal(err)
	}
	r.desk.set(func(c *clipDesks) { c.asked = 0 })
	for range 3 {
		if res, _ := r.do(t, call{verb: "read"}); res.StatusCode != http.StatusOK {
			t.Fatalf("read answered %s", res.Status)
		}
	}
	if r.desk.asked != 3 {
		t.Fatalf("%d gets as alice for three reads", r.desk.asked)
	}
	before := r.agent.calls()
	for what, change := range map[string]func(*clipDesks){
		"her right revoked": func(c *clipDesks) { c.deny = true },
		"another owner":     func(c *clipDesks) { c.v.Spec.Owner = "bob" },
	} {
		r.desk.set(change)
		for _, c := range []call{{verb: "read"}, paste("late")} {
			res, body := r.do(t, c)
			if res.StatusCode != http.StatusNotFound || !strings.Contains(body, "You may no longer use this desktop.") {
				t.Errorf("%s: %s answered %s %s", what, c.verb, res.Status, body)
			}
		}
		r.desk.set(func(c *clipDesks) { c.deny, c.v.Spec.Owner = false, "alice" })
	}
	r.desk.set(func(c *clipDesks) { c.v.Status.Clipboard = false })
	res, body := r.do(t, call{verb: "read"})
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "Copy and paste is off for this desktop.") {
		t.Errorf("the clipboard off: %s %s", res.Status, body)
	}
	if r.agent.calls() != before {
		t.Errorf("refused calls reached the agent")
	}
	res, _ = r.do(t, call{path: "/api/clipboard/ns/bob-desk/read"})
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("another desktop answered %s", res.Status)
	}

	// A token the cluster refuses ends the session.
	r.desk.set(func(c *clipDesks) { c.v.Status.Clipboard, c.err = true, desks.ErrUnauthorized })
	res, body = r.do(t, call{verb: "read"})
	if res.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "signIn") || r.sess.Ended() != auth.Rejected {
		t.Errorf("a refused token: %s %s, session %q", res.Status, body, r.sess.Ended())
	}
}

// What the agent says, in the door's words.
func TestClipboardSaysWhy(t *testing.T) {
	r := newClipRig(t)
	for _, tc := range []struct {
		err  error
		c    call
		code int
		says string
	}{
		{play.ErrClipboardEmpty, call{verb: "read"}, http.StatusNoContent, ""},
		{play.ErrClipboardNotText, call{verb: "read"}, http.StatusUnsupportedMediaType, "holds no text"},
		{play.ErrClipboardTooLarge, call{verb: "read"}, http.StatusRequestEntityTooLarge, "over 1 MiB: copy less"},
		{play.ErrClipboardTooLarge, paste("x"), http.StatusRequestEntityTooLarge, "over 1 MiB: paste less"},
		{play.ErrClipboardAway, call{verb: "read"}, http.StatusBadGateway, "does not answer yet"},
		{play.ErrClipboardBusy, call{verb: "read"}, http.StatusServiceUnavailable, "is busy. Try again"},
		{play.ErrClipboardBusy, paste("x"), http.StatusServiceUnavailable, "is busy. Try again"},
		{play.ErrClipboardNotText, paste("x"), http.StatusUnsupportedMediaType, "Only text pastes"},
		{errors.New("boom"), call{verb: "read"}, http.StatusInternalServerError, "could not reach"},
	} {
		r.agent.err = tc.err
		res, body := r.do(t, tc.c)
		if res.StatusCode != tc.code || !strings.Contains(body, tc.says) {
			t.Errorf("%v on %s: %s %q", tc.err, tc.c.verb, res.Status, body)
		}
	}
}

// The buttons show where the desktop's status says the clipboard is on,
// and only there. The page hands the frame nothing: no message at all.
func TestPlayerOffersClipboardWhenOn(t *testing.T) {
	r := newClipRig(t)
	for _, on := range []bool{false, true} {
		r.desks.view.Rows = []desks.Row{{
			Namespace: "ns", Name: "alice-desk", UID: "u", Open: true, Ready: true, Clipboard: on, State: desks.State{Label: "Ready"},
		}}
		res, _ := r.rig.do(t, http.MethodPost, "/desktops/open", r.srv.URL, url.Values{
			"csrf": {r.store.CSRF(r.sess)}, "ns": {"ns"}, "name": {"alice-desk"},
		}, r.cookie)
		player := res.Header.Get("Location")
		if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(player, "/player/") {
			t.Fatalf("open answered %s to %s", res.Status, player)
		}
		_, body := r.rig.do(t, http.MethodGet, player, "", nil, r.cookie)
		offered := strings.Contains(body, ">Paste into desktop<") && strings.Contains(body, ">Copy from desktop<")
		if offered != on || strings.Contains(body, "Copy from desktop") != on {
			t.Errorf("status.clipboard %v: the player offers copy and paste: %v", on, offered)
		}
	}
	script, err := staticFiles.ReadFile("static/door.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(script), "postMessage") {
		t.Error("the door's script posts messages")
	}
}

// No log line carries the text, whatever fails.
func TestClipboardNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r := newClipRig(t)
	const secret = "hunter2-the-password"
	r.agent.text = secret
	for _, err := range []error{nil, errors.New("the agent failed"), play.ErrClipboardAway} {
		r.agent.err = err
		r.do(t, paste(secret))
		r.do(t, call{verb: "read"})
	}
	r.agent.err = nil
	r.do(t, call{verb: "set", kind: plain, body: strings.NewReader(secret + "\xff")})
	r.do(t, call{verb: "set", kind: "application/json", body: strings.NewReader(secret)})
	r.do(t, call{verb: "set", kind: plain, body: strings.NewReader(secret + strings.Repeat("a", play.MaxClipboard))})
	if !strings.Contains(logs.String(), "the agent failed") {
		t.Fatalf("nothing was logged, so this proves nothing: %q", logs.String())
	}
	if strings.Contains(logs.String(), "hunter2") {
		t.Fatalf("the text reached the log: %s", logs.String())
	}
}
