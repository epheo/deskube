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
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/browsertest"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

// sizeEntry is the bridge's page as the door's Bridges names it.
const sizeEntry = "stream.html?appId=1&dataTransport=websocket&hostId=7"

// sizeBridge plays the desktop's bridge: it closes the app when told,
// and serves the frame's page. Both go to one log, in order.
type sizeBridge struct {
	target *url.URL
	mu     sync.Mutex
	log    []string
	heard  []string
	err    error
	// hold, when set, keeps a close waiting until it closes.
	hold chan struct{}
	// files, when set, replace the frame's page and add its scripts.
	files map[string]string
}

func (b *sizeBridge) Target(context.Context, *vdiv1alpha1.VdiInstance) (*url.URL, error) {
	return b.target, nil
}
func (*sizeBridge) Paired(context.Context, *vdiv1alpha1.VdiInstance) (bool, error) { return true, nil }
func (*sizeBridge) BeginPairing(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "", errors.New("paired already")
}
func (*sizeBridge) Entry(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return sizeEntry, nil
}

func (b *sizeBridge) CloseApp(ctx context.Context, _ *vdiv1alpha1.VdiInstance) error {
	b.mu.Lock()
	hold := b.hold
	b.mu.Unlock()
	if hold != nil {
		// A test that fails while it holds would wait here for ever:
		// httptest's Close waits on every request.
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return b.err
	}
	b.log = append(b.log, "close")
	return nil
}

func (b *sizeBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	defer b.mu.Unlock()
	name := path.Base(r.URL.Path)
	if f, ok := b.files[name]; ok {
		if name == "stream.html" {
			b.log = append(b.log, "load "+r.URL.RawQuery)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		} else {
			w.Header().Set("Content-Type", "text/javascript")
		}
		_, _ = io.WriteString(w, f)
		return
	}
	switch name {
	case "stream.html":
		b.log = append(b.log, "load "+r.URL.RawQuery)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><title>desktop</title><p>the desktop</p><script src="listen.js"></script>`)
	case "listen.js":
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = io.WriteString(w, `addEventListener("message", (e) => fetch("heard", { method: "POST", body: String(e.data) }));`)
	case "heard":
		b.heard = append(b.heard, string(body))
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (b *sizeBridge) events() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.log)
}

type sizeRig struct {
	*rig
	desk   *clipDesks
	bridge *sizeBridge
	sess   *auth.Session
	cookie *http.Cookie
}

func newSizeRig(t *testing.T) *sizeRig {
	t.Helper()
	keys, err := auth.NewKeys(auth.RandomSecret())
	if err != nil {
		t.Fatal(err)
	}
	reviewer := names{"t-alice": "alice"}
	store := auth.NewStore(keys, reviewer, time.Hour)
	cd := &clipDesks{v: &vdiv1alpha1.VdiInstance{}}
	cd.v.Namespace, cd.v.Name, cd.v.UID, cd.v.Spec.Owner = "ns", "alice-desk", "u", "alice"
	cd.v.Status.Phase, cd.v.Status.Bridge = vdiv1alpha1.PhaseReady, "alice-desk-bridge"
	b := &sizeBridge{}
	bridgeSrv := httptest.NewServer(b)
	t.Cleanup(bridgeSrv.Close)
	b.target, _ = url.Parse(bridgeSrv.URL + "/play")
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: store, Desktops: cd, Bridge: b,
		TTL: time.Minute, Ceiling: time.Hour, Recheck: time.Minute, PairTimeout: time.Minute,
	})
	fd := &fakeDesks{view: &desks.View{User: "alice", Rows: []desks.Row{{
		Namespace: "ns", Name: "alice-desk", UID: "u", Open: true, Ready: true, State: desks.State{Label: "Ready"},
	}}}}
	s, err := New(Config{Title: "Studio", Keys: keys, Store: store, Reviewer: reviewer, Desks: fd, Hub: hub, Paste: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	r := &sizeRig{rig: &rig{srv: srv, store: store, desks: fd}, desk: cd, bridge: b}
	r.sess, r.cookie = r.signedIn(t)
	return r
}

// open is alice's link to her desktop, as the Open button makes it.
func (r *sizeRig) open(t *testing.T) string {
	t.Helper()
	res, _ := r.do(t, http.MethodPost, "/desktops/open", r.srv.URL, url.Values{
		"csrf": {r.store.CSRF(r.sess)}, "ns": {"ns"}, "name": {"alice-desk"},
	}, r.cookie)
	player := res.Header.Get("Location")
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(player, "/player/") {
		t.Fatalf("open answered %s to %s", res.Status, player)
	}
	return strings.TrimPrefix(player, "/player/")
}

func (r *sizeRig) resize(t *testing.T, id, origin, csrf string) (*http.Response, map[string]string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/api/play/"+id+"/resize", nil)
	req.Header.Set("Origin", origin)
	req.Header.Set(csrfHeader, csrf)
	req.AddCookie(r.cookie)
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out := map[string]string{}
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res, out
}

// The player's resize closes the desktop's app through its bridge, and
// answers as every play call: refused from another origin or without
// the session's CSRF token, and in words when it fails.
func TestResizeRoute(t *testing.T) {
	r := newSizeRig(t)
	id := r.open(t)
	csrf := r.store.CSRF(r.sess)
	for what, c := range map[string][2]string{
		"Origin null":           {"null", csrf},
		"another site's Origin": {"https://evil.example", csrf},
		"no CSRF token":         {r.srv.URL, ""},
	} {
		if res, _ := r.resize(t, id, c[0], c[1]); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s answered %s", what, res.Status)
		}
	}
	if got := r.bridge.events(); len(got) != 0 {
		t.Fatalf("refused calls acted: %v", got)
	}
	res, out := r.resize(t, id, r.srv.URL, csrf)
	if res.StatusCode != http.StatusOK || out["state"] != play.StateReady {
		t.Fatalf("resize answered %s %v", res.Status, out)
	}
	if got := r.bridge.events(); len(got) != 1 || got[0] != "close" {
		t.Fatalf("the bridge saw %v; want one close", got)
	}

	r.bridge.mu.Lock()
	r.bridge.err = errors.New("sunshine away")
	r.bridge.mu.Unlock()
	res, out = r.resize(t, id, r.srv.URL, csrf)
	if res.StatusCode != http.StatusBadGateway || out[keyWhy] != "The desktop's player does not answer yet. Try again in a moment." {
		t.Errorf("a failed close answered %s %v", res.Status, out)
	}
	r.desk.set(func(c *clipDesks) { c.deny = true })
	res, out = r.resize(t, id, r.srv.URL, csrf)
	if res.StatusCode != http.StatusNotFound || out[keyWhy] != "You may no longer use this desktop." {
		t.Errorf("a desktop no longer hers answered %s %v", res.Status, out)
	}
	res, _ = r.resize(t, "another", r.srv.URL, csrf)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("a link of nobody's answered %s", res.Status)
	}
	r.desk.set(func(c *clipDesks) { c.deny, c.err = false, errors.New("apiserver at 10.0.0.1 away") })
	res, out = r.resize(t, id, r.srv.URL, csrf)
	if res.StatusCode != http.StatusInternalServerError || out[keyWhy] != unreachable {
		t.Errorf("an apiserver away answered %s %v", res.Status, out)
	}
	r.desk.set(func(c *clipDesks) { c.err = desks.ErrUnauthorized })
	res, out = r.resize(t, id, r.srv.URL, csrf)
	if res.StatusCode != http.StatusUnauthorized || out["signIn"] == "" || r.sess.Ended() != auth.Rejected {
		t.Errorf("a refused token answered %s %v, session %q", res.Status, out, r.sess.Ended())
	}
}

// fitted is the size the player asks for a frame of w by h CSS pixels
// at ratio k: device pixels, within 3840x2160 its ratio kept, even.
func fitted(w, h, k float64) string {
	w, h = w*k, h*k
	fit := math.Min(1, math.Min(3840/w, 2160/h))
	even := func(n, lo, hi float64) int { return int(math.Min(hi, math.Max(lo, math.Round(n/2)*2))) }
	return fmt.Sprintf("%dx%d", even(w*fit, 320, 3840), even(h*fit, 200, 2160))
}

// In Chromium, through the door's own player page: the desktop takes
// the frame's size in device pixels at the stream's start, after a
// banner or a window's resizes settle, and as the door's Full screen
// button goes in and out. Each size closes the app first, then loads
// the frame once, its address the bridge's page and the size alone.
func TestBrowserPlayerFollowsTheWindow(t *testing.T) {
	r := newSizeRig(t)
	door := strings.Replace(r.srv.URL, "127.0.0.1", "localhost", 1)
	c := browsertest.Start(t)
	metrics := func(w, h int, k float64) {
		c.Call(t, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width": w, "height": h, "deviceScaleFactor": k, "mobile": false,
		}, nil)
	}
	metrics(1000, 700, 1)
	c.Call(t, "Page.navigate", map[string]any{"url": door + "/signin"}, nil)
	c.Until(t, "Paste a token")
	c.Eval(t, `document.getElementById('token').value = 't-alice';
		document.querySelector('form.paste button').click(); 'sent'`)
	c.Until(t, "Your desktops")
	c.Eval(t, `document.querySelector('form[action="/desktops/open"]').submit(); 'sent'`)
	c.Until(t, "Full screen")

	frameSize := func() string {
		var box []float64
		raw := c.Eval(t, `(() => { const r = document.getElementById('screen').getBoundingClientRect();
			return JSON.stringify([r.width, r.height, devicePixelRatio]); })()`)
		if err := json.Unmarshal([]byte(raw), &box); err != nil || len(box) != 3 {
			t.Fatalf("the frame's box: %s", raw)
		}
		return fitted(box[0], box[1], box[2])
	}
	// settled waits for n events, then a debounce and more without another.
	settled := func(n int) []string {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for len(r.bridge.events()) < n {
			if time.Now().After(deadline) {
				t.Fatalf("the bridge saw %v; want %d events", r.bridge.events(), n)
			}
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(1500 * time.Millisecond)
		got := r.bridge.events()
		if len(got) != n {
			t.Fatalf("the bridge saw %v; want %d events", got, n)
		}
		return got
	}
	// asked checks that the last two events are a close, then a load of
	// the bridge's page at size, and nothing but the size added.
	asked := func(got []string, size string) {
		t.Helper()
		n := len(got)
		if got[n-2] != "close" || !strings.HasPrefix(got[n-1], "load ") {
			t.Fatalf("the bridge saw %v; want a close, then a load", got)
		}
		q, err := url.ParseQuery(strings.TrimPrefix(got[n-1], "load "))
		if err != nil {
			t.Fatal(err)
		}
		w, h, _ := strings.Cut(size, "x")
		want := url.Values{
			"appId": {"1"}, "dataTransport": {"websocket"}, "hostId": {"7"},
			"videoSize": {"custom"}, "videoSizeCustom.width": {w}, "videoSizeCustom.height": {h},
		}
		if q.Encode() != want.Encode() {
			t.Fatalf("the frame's address asked %s; want %s", q.Encode(), want.Encode())
		}
	}

	// The first stream: the app closed first, so it launches at the size.
	got := settled(2)
	first := frameSize()
	asked(got, first)
	// The controls float over the stream: the frame takes the window.
	if first != "1000x700" {
		t.Fatalf("the frame is %s; want the window's 1000x700", first)
	}
	if allow := c.Eval(t, `document.getElementById('screen').allow`); strings.Contains(allow, "fullscreen") {
		t.Errorf("the frame may go full screen on its own: allow %q", allow)
	}
	events := 2

	// The frame shrinks with no window resized: the sign-in banner shows.
	before := frameSize()
	c.Eval(t, `document.getElementById('again').hidden = false; 'shown'`)
	events += 2
	asked(settled(events), frameSize())
	if frameSize() == before {
		t.Fatalf("the banner left the frame at %s", before)
	}
	c.Eval(t, `document.getElementById('again').hidden = true; 'hidden'`)
	events += 2
	asked(settled(events), before)

	// Three sizes within the debounce make one resize, at the last, in
	// device pixels, held within 3840x2160.
	r.bridge.mu.Lock()
	hold := make(chan struct{})
	r.bridge.hold = hold
	r.bridge.mu.Unlock()
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(hold) }) })
	metrics(1200, 800, 2)
	time.Sleep(300 * time.Millisecond)
	metrics(1400, 900, 2)
	time.Sleep(300 * time.Millisecond)
	metrics(2400, 1300, 2)
	windowed := frameSize()
	if w, _, _ := strings.Cut(windowed, "x"); w != "3840" {
		t.Fatalf("the frame asks %s; want 3840 wide at most", windowed)
	}
	c.Until(t, "Resizing to "+windowed+".")
	r.bridge.mu.Lock()
	r.bridge.hold = nil
	r.bridge.mu.Unlock()
	release.Do(func() { close(hold) })
	events += 2
	asked(settled(events), windowed)
	if text := c.Eval(t, `document.getElementById('size-said').textContent`); text != "" {
		t.Errorf("once loaded, the player still says %q", text)
	}

	// The door's Full screen button holds the stage, controls and all, and
	// says which keys reach the desktop. Headless, full screen is the
	// window's size: a size taken in it is followed, and the reload keeps
	// the stage full screen. Left alone, the controls stepped aside: the
	// top edge brings them back.
	c.Call(t, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1200, "y": 8}, nil)
	time.Sleep(400 * time.Millisecond)
	c.Click(t, "#fullscreen")
	held := func() string {
		return c.Eval(t, `String(document.fullscreenElement && document.fullscreenElement.id)`)
	}
	for deadline := time.Now().Add(5 * time.Second); held() != "stage"; {
		if time.Now().After(deadline) {
			t.Fatalf("full screen holds %q", held())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Chromium has Keyboard Lock: Esc is held to leave.
	c.Until(t, "Hold Esc to leave full screen.")
	metrics(1600, 900, 2)
	full := frameSize()
	events += 2
	asked(settled(events), full)
	if got := held(); got != "stage" {
		t.Errorf("after the reload, full screen holds %q", got)
	}
	c.Await(t, `document.exitFullscreen().then(() => 'out')`)
	settled(events)
	t.Logf("first %s, windowed %s, full screen %s", first, windowed, full)

	r.bridge.mu.Lock()
	defer r.bridge.mu.Unlock()
	if len(r.bridge.heard) != 0 {
		t.Errorf("the frame heard %v", r.bridge.heard)
	}
}
