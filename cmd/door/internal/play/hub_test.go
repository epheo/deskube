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

package play

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// wantCSP is /play's policy for a door at origin, written out.
func wantCSP(origin string) string {
	ws := "ws" + strings.TrimPrefix(origin, "http")
	return "sandbox allow-scripts allow-pointer-lock; default-src " + origin + "; connect-src " + origin + " " + ws +
		"; script-src " + origin + " 'wasm-unsafe-eval'; style-src " + origin + " 'unsafe-inline'; frame-ancestors 'self'"
}

type fakeDesktops struct {
	mu       sync.Mutex
	v        *vdiv1alpha1.VdiInstance
	deny     bool
	err      error
	pins     []string
	asUser   []string
	requests int
}

func (f *fakeDesktops) Desktop(_ context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.err != nil:
		return nil, f.err
	case f.deny || f.v == nil || f.v.Namespace != ns || f.v.Name != name || f.v.Spec.Owner != c.Username():
		return nil, desks.ErrNotYours
	}
	return f.v.DeepCopy(), nil
}

func (f *fakeDesktops) DesktopNow(ctx context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	return f.Desktop(ctx, c, ns, name)
}

func (f *fakeDesktops) RequestPairing(_ context.Context, c desks.Caller, _, _, pin string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pins, f.asUser = append(f.pins, pin), append(f.asUser, c.Username())
	f.requests++
	return "req-1", nil
}

func (f *fakeDesktops) Cached(context.Context, string, string) (*vdiv1alpha1.VdiInstance, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.v.DeepCopy(), f.v != nil
}

func (f *fakeDesktops) set(fn func(*fakeDesktops)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

type fakeBridge struct {
	mu     sync.Mutex
	target *url.URL
	paired bool
	begun  int
	entry  string
	// closed are the desktops whose app it closed.
	closed   []string
	closeErr error
}

func (b *fakeBridge) Target(context.Context, *vdiv1alpha1.VdiInstance) (*url.URL, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.target, nil
}

func (b *fakeBridge) Paired(context.Context, *vdiv1alpha1.VdiInstance) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.paired, nil
}

func (b *fakeBridge) BeginPairing(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.begun++
	return "4693", nil
}

func (b *fakeBridge) Entry(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.entry, nil
}

func (b *fakeBridge) CloseApp(_ context.Context, v *vdiv1alpha1.VdiInstance) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = append(b.closed, v.Namespace+"/"+v.Name)
	return b.closeErr
}

type names map[string]string

func (n names) Review(_ context.Context, token string) (string, error) {
	if u, ok := n[token]; ok {
		return u, nil
	}
	return "", auth.ErrRejected
}

// backend plays the bridge: a page that sets a cookie and its own CSP,
// and a WebSocket that echoes.
type backend struct {
	*httptest.Server
	mu   sync.Mutex
	seen http.Header
	// config is its config.js, gzipped when asked, as a web server would.
	config string
	hits   int
	// files are pages and scripts it serves by name, as text.
	files map[string]string
}

func newBackend(t *testing.T) *backend {
	b := &backend{config: `window.__CONFIG_JS__ = {"path_prefix":"/play","theme":"dark"}`}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.seen = r.Header.Clone()
		b.hits++
		config := b.config
		file, isFile := b.files[path.Base(r.URL.Path)]
		b.mu.Unlock()
		if isFile {
			kind := "text/html; charset=utf-8"
			if strings.HasSuffix(r.URL.Path, ".js") {
				kind = "text/javascript; charset=utf-8"
			}
			w.Header().Set("Content-Type", kind)
			_, _ = io.WriteString(w, file)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/config.js") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				_, _ = io.WriteString(w, config)
				return
			}
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = io.WriteString(zw, config)
			_ = zw.Close()
			return
		}
		if r.Header.Get("Upgrade") == "" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Content-Security-Policy", "default-src *")
			w.Header().Set("Set-Cookie", "__Host-deskube-door=planted; Path=/; Secure")
			_, _ = io.WriteString(w, "bridge "+r.URL.Path)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Content-Security-Policy: default-src *\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
	}))
	t.Cleanup(b.Close)
	return b
}

// asked is a request as it reached the door, before anything strips it.
type asked struct {
	path   string
	header http.Header
}

type rig struct {
	mu      sync.Mutex
	asked   []asked
	hub     *Hub
	store   *auth.Store
	desks   *fakeDesktops
	bridge  *fakeBridge
	backend *backend
	door    *httptest.Server
	alice   *auth.Session
}

func newRig(t *testing.T, ttl time.Duration) *rig {
	t.Helper()
	keys, err := auth.NewKeys(auth.RandomSecret())
	if err != nil {
		t.Fatal(err)
	}
	store := auth.NewStore(keys, names{"t-alice": "alice"}, time.Hour)
	be := newBackend(t)
	target, _ := url.Parse(be.URL + "/bridge")
	r := &rig{
		store: store, backend: be, bridge: &fakeBridge{target: target, paired: true},
		desks: &fakeDesktops{v: &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "alice-desk", UID: "uid-1"},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Owner: "alice"},
			Status:     vdiv1alpha1.VdiInstanceStatus{Phase: vdiv1alpha1.PhaseReady},
		}},
	}
	r.hub = NewHub(Config{
		Key: keys.Capability, Store: store, Desktops: r.desks, Bridge: r.bridge,
		TTL: ttl, Ceiling: time.Hour, Recheck: time.Second, PairTimeout: 5 * time.Second,
	})
	play := r.hub.Handler(func(req *http.Request) string { return "http://" + req.Host })
	r.door = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.asked = append(r.asked, asked{path: req.URL.Path, header: req.Header.Clone()})
		r.mu.Unlock()
		play.ServeHTTP(w, req)
	}))
	t.Cleanup(r.door.Close)
	r.alice = store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice"})
	return r
}

// open makes alice's link and returns its frame's path.
func (r *rig) open(t *testing.T) (string, string) {
	t.Helper()
	id, err := r.hub.Open(context.Background(), r.alice, "ns", "alice-desk")
	if err != nil {
		t.Fatal(err)
	}
	st, err := r.hub.Status(r.alice, id)
	if err != nil || st.State != StateReady {
		t.Fatalf("status %+v, %v; want ready", st, err)
	}
	return id, st.Src
}

// dial opens a WebSocket through the door and checks it echoes.
func (r *rig) dial(t *testing.T, src string) (net.Conn, *http.Response) {
	t.Helper()
	u, _ := url.Parse(r.door.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, _ = io.WriteString(conn, "GET "+src+"ws HTTP/1.1\r\nHost: "+u.Host+"\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade\r\nOrigin: null\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZQ==\r\n\r\n")
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade answered %s", res.Status)
	}
	_, _ = io.WriteString(conn, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo %q, %v", buf, err)
	}
	return &bufConn{Conn: conn, r: br}, res
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// cut waits for the door to close conn.
func cut(t *testing.T, conn net.Conn, within time.Duration) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(within))
	_, err := io.ReadAll(conn)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("the stream was not cut within %s", within)
	}
}

func held(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, err := conn.Read(make([]byte, 1))
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("the stream was cut: %v", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
}

func (r *rig) reason(t *testing.T, id string) string {
	t.Helper()
	st, err := r.hub.Status(r.alice, id)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateEnded {
		t.Fatalf("state %s; want ended", st.State)
	}
	return st.Reason
}

func (r *rig) checkHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	if got, want := h.Values("Content-Security-Policy"), wantCSP(r.door.URL); len(got) != 1 || got[0] != want {
		t.Errorf("%s: Content-Security-Policy %q; want only %q", what, got, want)
	}
	if got := h.Values("Referrer-Policy"); len(got) != 1 || got[0] != "no-referrer" {
		t.Errorf("%s: Referrer-Policy %q; want no-referrer", what, got)
	}
}

func TestCapability(t *testing.T) {
	key, other := []byte(strings.Repeat("a", 32)), []byte(strings.Repeat("b", 32))
	now := time.Now()
	c := Capability{ID: "x", Session: "s", User: "alice", Namespace: "ns", Desktop: "d", UID: "u", Expiry: now.Add(time.Minute).Unix()}
	tok := Sign(key, c)
	if got, err := Verify(key, tok, now); err != nil || got != c {
		t.Fatalf("Verify = %+v, %v; want the capability", got, err)
	}
	payload, sig, _ := strings.Cut(tok, ".")
	forged := c
	forged.User = "mallory"
	for name, bad := range map[string]string{
		"another key":   Sign(other, c),
		"altered":       Sign(key, forged)[:len(payload)] + "." + sig,
		"no signature":  payload,
		"cut signature": payload + "." + sig[:10],
	} {
		if _, err := Verify(key, bad, now); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	if _, err := Verify(key, tok, now.Add(2*time.Minute)); err == nil {
		t.Error("an expired capability verified")
	}
}

func TestHeadersOnEveryPlayResponse(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)

	res, err := http.Get(r.door.URL + "/play/forged.token/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("a forged link answered %s", res.Status)
	}
	r.checkHeaders(t, "refusal", res.Header)

	req, _ := http.NewRequest(http.MethodGet, r.door.URL+src+"index.html", nil)
	req.Header.Set("Cookie", "__Host-deskube-door=session")
	req.Header.Set("Authorization", "Bearer t-alice")
	req.Header.Set(vdiv1alpha1.BridgeUserHeader, "mallory")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || string(body) != "bridge /bridge/index.html" {
		t.Fatalf("relayed %s %q", res.Status, body)
	}
	r.checkHeaders(t, "relayed page", res.Header)
	if res.Header.Get("Set-Cookie") != "" {
		t.Error("the bridge set a cookie on the door's origin")
	}
	r.backend.mu.Lock()
	seen := r.backend.seen
	r.backend.mu.Unlock()
	if seen.Get("Cookie") != "" || seen.Get("Authorization") != "" {
		t.Errorf("the bridge got the person's credentials: %v", seen)
	}
	if got := seen.Values(vdiv1alpha1.BridgeUserHeader); len(got) != 1 || got[0] != "alice" {
		t.Errorf("the bridge was told the user is %v; want the link's, alice", got)
	}

	_, up := r.dial(t, src)
	r.checkHeaders(t, "WebSocket upgrade", up.Header)

	r.backend.Close()
	res, err = http.Get(r.door.URL + src)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("a bridge away answered %s", res.Status)
	}
	r.checkHeaders(t, "bridge away", res.Header)
}

// A frame sends Origin null; another site holding a link sends its own.
func TestForeignOriginRefused(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	for origin, want := range map[string]int{
		"https://evil.example": http.StatusForbidden, "null": http.StatusOK, r.door.URL: http.StatusOK,
	} {
		req, _ := http.NewRequest(http.MethodGet, r.door.URL+src, nil)
		req.Header.Set("Origin", origin)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("Origin %s answered %s; want %d", origin, res.Status, want)
		}
	}
}

func TestSignOutCutsAndRevokes(t *testing.T) {
	r := newRig(t, time.Minute)
	id, src := r.open(t)
	conn, _ := r.dial(t, src)
	r.store.End(r.alice, auth.SignedOut)
	cut(t, conn, 2*time.Second)
	if why := r.reason(t, id); why != "You signed out." {
		t.Errorf("reason %q", why)
	}
	res, err := http.Get(r.door.URL + src)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("a link of a signed-out session answered %s", res.Status)
	}
}

// A link nobody keeps lapses, and its stream with it; a kept one holds.
func TestExpiryCuts(t *testing.T) {
	r := newRig(t, 300*time.Millisecond)
	kept, keptSrc := r.open(t)
	keptConn, _ := r.dial(t, keptSrc)
	id, src := r.open(t)
	conn, _ := r.dial(t, src)
	for range 3 {
		time.Sleep(150 * time.Millisecond)
		if _, err := r.hub.Keep(r.alice, kept); err != nil {
			t.Fatal(err)
		}
	}
	r.hub.Recheck(context.Background())
	cut(t, conn, 2*time.Second)
	if why := r.reason(t, id); why != whyLapsed {
		t.Errorf("reason %q", why)
	}
	held(t, keptConn)
}

// The cache's event cuts at once, before any re-check.
func TestOwnerMoveCutsAtOnce(t *testing.T) {
	r := newRig(t, time.Minute)
	id, src := r.open(t)
	conn, _ := r.dial(t, src)
	moved := r.desks.v.DeepCopy()
	moved.Spec.Owner = "bob"
	r.hub.DesktopChanged(types.NamespacedName{Namespace: "ns", Name: "alice-desk"}, moved)
	cut(t, conn, time.Second)
	if why := r.reason(t, id); why != whyMoved {
		t.Errorf("reason %q", why)
	}
}

func TestDesktopMadeAgainCuts(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	conn, _ := r.dial(t, src)
	again := r.desks.v.DeepCopy()
	again.UID = "uid-2"
	r.hub.DesktopChanged(types.NamespacedName{Namespace: "ns", Name: "alice-desk"}, again)
	cut(t, conn, time.Second)
}

func TestFailedRecheckCuts(t *testing.T) {
	r := newRig(t, time.Minute)
	id, src := r.open(t)
	conn, _ := r.dial(t, src)
	r.hub.Recheck(context.Background())
	held(t, conn)
	r.desks.set(func(f *fakeDesktops) { f.deny = true })
	r.hub.Recheck(context.Background())
	cut(t, conn, time.Second)
	if why := r.reason(t, id); why != whyDenied {
		t.Errorf("reason %q", why)
	}
}

// An apiserver blip keeps the stream; no answer for two periods cuts it.
func TestUnansweredRecheckCuts(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	conn, _ := r.dial(t, src)
	r.desks.set(func(f *fakeDesktops) { f.err = errors.New("apiserver away") })
	r.hub.Recheck(context.Background())
	held(t, conn)
	r.hub.now = func() time.Time { return time.Now().Add(3 * time.Second) }
	r.hub.Recheck(context.Background())
	cut(t, conn, time.Second)
}

func TestRejectedTokenEndsTheSession(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	conn, _ := r.dial(t, src)
	r.desks.set(func(f *fakeDesktops) { f.err = desks.ErrUnauthorized })
	r.hub.Recheck(context.Background())
	cut(t, conn, time.Second)
	if r.alice.Ended() != auth.Rejected {
		t.Errorf("session ended %q; want rejected", r.alice.Ended())
	}
}

func TestLinkOfAnotherSession(t *testing.T) {
	r := newRig(t, time.Minute)
	id, _ := r.open(t)
	other := r.store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice"})
	if _, err := r.hub.Keep(other, id); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("another session kept the link: %v", err)
	}
}

func TestPairingAsTheOwner(t *testing.T) {
	r := newRig(t, time.Minute)
	r.bridge.paired = false
	id, err := r.hub.Open(context.Background(), r.alice, "ns", "alice-desk")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := r.hub.Status(r.alice, id); st.State != StatePairing || st.Src != "" {
		t.Fatalf("status %+v; want pairing, no link", st)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		r.desks.mu.Lock()
		n := r.desks.requests
		r.desks.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no pairing request")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r.desks.pins[0] != "4693" || r.desks.asUser[0] != "alice" {
		t.Fatalf("request %v as %v; want the bridge's PIN, as alice", r.desks.pins, r.desks.asUser)
	}
	r.bridge.mu.Lock()
	r.bridge.paired = true
	r.bridge.mu.Unlock()
	for {
		if st, _ := r.hub.Status(r.alice, id); st.State == StateReady {
			break
		}
		if time.Now().After(deadline.Add(2 * time.Second)) {
			t.Fatal("never ready once paired")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestPairingFailedSaysWhy(t *testing.T) {
	r := newRig(t, time.Minute)
	r.bridge.paired = false
	r.desks.v.Status.Pairing = &vdiv1alpha1.PairingStatus{
		Request: "req-1", Phase: vdiv1alpha1.PairingFailed, Message: "the PIN was not accepted",
	}
	id, err := r.hub.Open(context.Background(), r.alice, "ns", "alice-desk")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		if st, _ := r.hub.Status(r.alice, id); st.State == StateEnded {
			if st.Reason != "Pairing failed: the PIN was not accepted" {
				t.Fatalf("reason %q", st.Reason)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a failed pairing never ended the link")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestOnlyAReadyDesktopOpens(t *testing.T) {
	r := newRig(t, time.Minute)
	r.desks.v.Status.Phase = vdiv1alpha1.PhaseStarting
	if _, err := r.hub.Open(context.Background(), r.alice, "ns", "alice-desk"); err == nil {
		t.Fatal("a starting desktop opened")
	}
	r.desks.v.Status.Phase = vdiv1alpha1.PhaseReady
	bob := r.store.Start("bob", auth.MethodToken, auth.Grant{Token: "t-bob"})
	if _, err := r.hub.Open(context.Background(), bob, "ns", "alice-desk"); !errors.Is(err, desks.ErrNotYours) {
		t.Fatalf("bob opened alice's desktop: %v", err)
	}
}

func (b *fakeBridge) closes() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.closed)
}

// Resize closes the app of the link's own desktop, as its person, and
// of no other: a link of another session, a desktop no longer theirs,
// one made again, a link still pairing or ended, each closes nothing.
func TestResizeClosesTheApp(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, time.Minute)
	id, _ := r.open(t)
	st, err := r.hub.Resize(ctx, r.alice, id)
	if err != nil || st.State != StateReady || st.Src == "" {
		t.Fatalf("Resize = %+v, %v; want the link ready", st, err)
	}
	if got := r.bridge.closes(); len(got) != 1 || got[0] != "ns/alice-desk" {
		t.Fatalf("closed %v; want alice's desktop, once", got)
	}

	other := r.store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice"})
	if _, err := r.hub.Resize(ctx, other, id); !errors.Is(err, ErrNoGrant) {
		t.Errorf("another session resized: %v", err)
	}
	r.desks.set(func(f *fakeDesktops) { f.deny = true })
	if _, err := r.hub.Resize(ctx, r.alice, id); !errors.Is(err, desks.ErrNotYours) {
		t.Errorf("a desktop no longer hers resized: %v", err)
	}
	r.desks.set(func(f *fakeDesktops) { f.deny = false })
	if got := r.bridge.closes(); len(got) != 1 {
		t.Fatalf("closed %v; want the first close alone", got)
	}
	r.bridge.mu.Lock()
	r.bridge.closeErr = errors.New("sunshine away")
	r.bridge.mu.Unlock()
	if _, err := r.hub.Resize(ctx, r.alice, id); !errors.Is(err, ErrBridgeAway) {
		t.Errorf("a failed close answered %v", err)
	}
	r.bridge.mu.Lock()
	r.bridge.closeErr, r.bridge.closed = nil, nil
	r.bridge.mu.Unlock()

	r.desks.set(func(f *fakeDesktops) { f.v.UID = "uid-2" })
	if st, err := r.hub.Resize(ctx, r.alice, id); err != nil || st.State != StateEnded || st.Reason != whyDeleted {
		t.Errorf("a desktop made again: %+v, %v", st, err)
	}
	if st, err := r.hub.Resize(ctx, r.alice, id); err != nil || st.State != StateEnded {
		t.Errorf("an ended link: %+v, %v", st, err)
	}
	r.desks.set(func(f *fakeDesktops) { f.v.UID = "uid-1" })
	r.bridge.mu.Lock()
	r.bridge.paired = false
	r.bridge.mu.Unlock()
	pairing, err := r.hub.Open(ctx, r.alice, "ns", "alice-desk")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := r.hub.Resize(ctx, r.alice, pairing); err != nil || st.State != StatePairing {
		t.Errorf("a pairing link: %+v, %v", st, err)
	}
	if got := r.bridge.closes(); len(got) != 0 {
		t.Errorf("closed %v; want none", got)
	}
}
