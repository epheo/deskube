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
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// withClipboard is the bridge slice as the manager writes it while the
// clipboard is on.
func withClipboard(v *vdiv1alpha1.VdiInstance, addresses ...string) *discoveryv1.EndpointSlice {
	s := slice(v, addresses...)
	s.Ports = append(s.Ports, discoveryv1.EndpointPort{
		Name: ptr.To("clipboard"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(vdiv1alpha1.ClipboardPort),
	})
	return s
}

func clipDesktop() *vdiv1alpha1.VdiInstance {
	return &vdiv1alpha1.VdiInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "design", Name: "design-alice", UID: "desk-uid"},
		Spec:       vdiv1alpha1.VdiInstanceSpec{Owner: "alice"},
		Status: vdiv1alpha1.VdiInstanceStatus{
			Phase: vdiv1alpha1.PhaseReady, Bridge: "design-alice-bridge", Clipboard: true,
		},
	}
}

// The door dials the clipboard where the manager wrote it: the bridge
// slice's port clipboard, 8091 TCP, and no other port of it.
func TestClipboardAddressFromTheBridgeSlice(t *testing.T) {
	v := clipDesktop()
	good := withClipboard(v, "10.128.0.7")
	if addr, err := ClipboardAddress(good, v); err != nil || addr != "10.128.0.7:8091" {
		t.Fatalf("ClipboardAddress = %q, %v", addr, err)
	}
	if addr, err := Address(good, v); err != nil || addr != "10.128.0.7:8090" {
		t.Fatalf("the bridge beside it: %q, %v", addr, err)
	}
	six := withClipboard(v, "fd00::7")
	six.AddressType = discoveryv1.AddressTypeIPv6
	if addr, err := ClipboardAddress(six, v); err != nil || addr != "[fd00::7]:8091" {
		t.Fatalf("an IPv6 endpoint: %q, %v", addr, err)
	}
	for name, mutate := range map[string]func(*discoveryv1.EndpointSlice){
		"the bridge's alone":   func(s *discoveryv1.EndpointSlice) { s.Ports = s.Ports[:1] },
		"another desktop's":    func(s *discoveryv1.EndpointSlice) { s.OwnerReferences[0].UID = "other" },
		"no controller":        func(s *discoveryv1.EndpointSlice) { s.OwnerReferences[0].Controller = nil },
		"of another Service":   func(s *discoveryv1.EndpointSlice) { s.Labels[discoveryv1.LabelServiceName] = "x" },
		"of FQDNs":             func(s *discoveryv1.EndpointSlice) { s.AddressType = discoveryv1.AddressTypeFQDN },
		"no ready endpoint":    func(s *discoveryv1.EndpointSlice) { s.Endpoints[0].Conditions.Ready = ptr.To(false) },
		"of UDP":               func(s *discoveryv1.EndpointSlice) { s.Ports[1].Protocol = ptr.To(corev1.ProtocolUDP) },
		"of another number":    func(s *discoveryv1.EndpointSlice) { s.Ports[1].Port = ptr.To[int32](8092) },
		"of another name":      func(s *discoveryv1.EndpointSlice) { s.Ports[1].Name = ptr.To("agent") },
		"8090 named clipboard": func(s *discoveryv1.EndpointSlice) { s.Ports[0].Name = ptr.To("clipboard"); s.Ports = s.Ports[:1] },
		"not the manager's":    func(s *discoveryv1.EndpointSlice) { s.Labels[discoveryv1.LabelManagedBy] = "someone" },
		"of no name":           func(s *discoveryv1.EndpointSlice) { s.Ports[1].Name = nil },
		"no endpoint":          func(s *discoveryv1.EndpointSlice) { s.Endpoints = nil },
		"no address":           func(s *discoveryv1.EndpointSlice) { s.Endpoints[0].Addresses = nil },
		"of no number":         func(s *discoveryv1.EndpointSlice) { s.Ports[1].Port = nil },
	} {
		s := good.DeepCopy()
		mutate(s)
		if addr, err := ClipboardAddress(s, v); err == nil {
			t.Errorf("%s slice: dialled %s", name, addr)
		}
	}
	// The bridge too goes by its port's name.
	other := good.DeepCopy()
	other.Ports[0].Name = ptr.To("web")
	if addr, err := Address(other, v); err == nil {
		t.Errorf("a bridge port of another name: dialled %s", addr)
	}
}

// agent plays the desktop's clipboard agent, as deskube-images builds
// it: POST /set and POST /get, 404 elsewhere, 405 for another method.
type agent struct {
	*httptest.Server
	mu    sync.Mutex
	set   [][]byte
	kinds []string
	gets  int
	// setCode, when set, answers a set: 502 tool failed, 503 busy, 504
	// timed out.
	setCode int
	// code, kind and text answer a get.
	code int
	kind string
	text string
}

func newAgent(t *testing.T) *agent {
	t.Helper()
	a := &agent{code: http.StatusOK, kind: "text/plain; charset=utf-8"}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		switch {
		case r.URL.Path != "/set" && r.URL.Path != "/get":
			http.NotFound(w, r)
		case r.Method != http.MethodPost:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case r.URL.Path == "/set":
			body, _ := io.ReadAll(io.LimitReader(r.Body, MaxClipboard+1))
			switch {
			case a.setCode != 0:
				w.WriteHeader(a.setCode)
			case r.Header.Get("Content-Type") != "text/plain; charset=utf-8":
				w.WriteHeader(http.StatusUnsupportedMediaType)
			case len(body) > MaxClipboard:
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			case !utf8.Valid(body):
				w.WriteHeader(http.StatusBadRequest)
			default:
				a.set, a.kinds = append(a.set, body), append(a.kinds, r.Header.Get("Content-Type"))
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			a.gets++
			w.Header().Set("Content-Type", a.kind)
			w.WriteHeader(a.code)
			_, _ = io.WriteString(w, a.text)
		}
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *agent) setAnswer(code int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setCode = code
}

func (a *agent) answer(code int, kind, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.code, a.kind, a.text = code, kind, text
}

// took is what the agent was set to, and as which type.
func (a *agent) took() ([]string, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	set := make([]string, 0, len(a.set))
	for _, b := range a.set {
		set = append(set, string(b))
	}
	return set, append([]string{}, a.kinds...)
}

// clipboards dial the agent at the slice's address, and nowhere else.
func (a *agent) clipboards(t *testing.T, s *discoveryv1.EndpointSlice) *Clipboards {
	t.Helper()
	want := net.JoinHostPort(s.Endpoints[0].Addresses[0], "8091")
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != want {
			return nil, fmt.Errorf("dialled %s, not the slice's %s", addr, want)
		}
		return (&net.Dialer{}).DialContext(ctx, network, a.Listener.Addr().String())
	}
	return &Clipboards{
		Client: &http.Client{Transport: &http.Transport{DialContext: dial}},
		Slices: func(_ context.Context, ns, name string) (*discoveryv1.EndpointSlice, bool) {
			return s, ns == s.Namespace && name == s.Name
		},
	}
}

func TestClipboardsSpeakTheAgentsCalls(t *testing.T) {
	ctx := context.Background()
	v := clipDesktop()
	a := newAgent(t)
	c := a.clipboards(t, withClipboard(v, "192.0.2.91"))

	if err := c.Set(ctx, v, []byte("pass word\n")); err != nil {
		t.Fatal(err)
	}
	if set, kinds := a.took(); len(set) != 1 || set[0] != "pass word\n" || kinds[0] != "text/plain; charset=utf-8" {
		t.Fatalf("the agent took %q as %q", set, kinds)
	}
	a.answer(http.StatusOK, "text/plain; charset=utf-8", "from the desktop: \u00e9t\u00e9")
	if text, err := c.Get(ctx, v); err != nil || string(text) != "from the desktop: \u00e9t\u00e9" {
		t.Fatalf("Get = %q, %v", text, err)
	}
	a.answer(http.StatusOK, "text/plain", "no charset said")
	if text, err := c.Get(ctx, v); err != nil || string(text) != "no charset said" {
		t.Fatalf("text/plain alone: %q, %v", text, err)
	}

	for _, tc := range []struct {
		what       string
		code       int
		kind, text string
		want       error
	}{
		{"empty", http.StatusNoContent, "", "", ErrClipboardEmpty},
		{"no text at all", http.StatusOK, "text/plain; charset=utf-8", "", ErrClipboardEmpty},
		{"over 1 MiB, said", http.StatusRequestEntityTooLarge, "", "", ErrClipboardTooLarge},
		{"over 1 MiB, sent", http.StatusOK, "text/plain; charset=utf-8", strings.Repeat("a", MaxClipboard+1), ErrClipboardTooLarge},
		{"an image", http.StatusUnsupportedMediaType, "", "", ErrClipboardNotText},
		{"HTML", http.StatusOK, "text/html; charset=utf-8", "<b>x</b>", ErrClipboardNotText},
		{"Latin-1", http.StatusOK, "text/plain; charset=iso-8859-1", "caf\xe9", ErrClipboardNotText},
		{"no UTF-8", http.StatusOK, "text/plain; charset=utf-8", "caf\xe9", ErrClipboardNotText},
		{"a failure", http.StatusInternalServerError, "", "", ErrClipboardAway},
		{"the tool failed", http.StatusBadGateway, "", "", ErrClipboardAway},
		{"busy", http.StatusServiceUnavailable, "", "", ErrClipboardBusy},
		{"timed out", http.StatusGatewayTimeout, "", "", ErrClipboardBusy},
	} {
		a.answer(tc.code, tc.kind, tc.text)
		if text, err := c.Get(ctx, v); !errors.Is(err, tc.want) || text != nil {
			t.Errorf("%s: Get = %d bytes, %v; want %v", tc.what, len(text), err, tc.want)
		}
	}
	a.answer(http.StatusOK, "text/plain", strings.Repeat("a", MaxClipboard))
	if text, err := c.Get(ctx, v); err != nil || len(text) != MaxClipboard {
		t.Errorf("1 MiB exactly: %d bytes, %v", len(text), err)
	}
	for _, tc := range []struct {
		what string
		code int
		text string
		want error
	}{
		{"over 1 MiB", 0, strings.Repeat("a", MaxClipboard+1), ErrClipboardTooLarge},
		{"no UTF-8", 0, "caf\xe9", ErrClipboardNotText},
		{"another type", http.StatusUnsupportedMediaType, "x", ErrClipboardNotText},
		{"the tool failed", http.StatusBadGateway, "x", ErrClipboardAway},
		{"busy", http.StatusServiceUnavailable, "x", ErrClipboardBusy},
		{"timed out", http.StatusGatewayTimeout, "x", ErrClipboardBusy},
	} {
		a.setAnswer(tc.code)
		if err := c.Set(ctx, v, []byte(tc.text)); !errors.Is(err, tc.want) {
			t.Errorf("a set, %s: %v; want %v", tc.what, err, tc.want)
		}
	}
	a.setAnswer(0)

	// Nowhere but the slice's endpoint.
	elsewhere := a.clipboards(t, withClipboard(v, "192.0.2.91"))
	moved := withClipboard(v, "192.0.2.92")
	elsewhere.Slices = func(context.Context, string, string) (*discoveryv1.EndpointSlice, bool) { return moved, true }
	if err := elsewhere.Set(ctx, v, []byte("x")); !errors.Is(err, ErrClipboardAway) {
		t.Fatalf("dialled another address: %v", err)
	}
	if err := c.Set(ctx, &vdiv1alpha1.VdiInstance{ObjectMeta: v.ObjectMeta}, []byte("x")); !errors.Is(err, ErrNoClipboard) {
		t.Errorf("a desktop with no bridge: %v", err)
	}
	if set, _ := a.took(); len(set) != 1 {
		t.Errorf("the agent took %d sets; want the one", len(set))
	}
}

// A stalled agent holds no call past agentTime.
func TestClipboardsGiveUp(t *testing.T) {
	v := clipDesktop()
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("start"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	a := &agent{Server: slow}
	c := a.clipboards(t, withClipboard(v, "192.0.2.91"))
	was := agentTime
	agentTime = 200 * time.Millisecond
	t.Cleanup(func() { agentTime = was })
	start := time.Now()
	if _, err := c.Get(context.Background(), v); !errors.Is(err, ErrClipboardAway) {
		t.Fatalf("a stalled answer: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the call outlived its context")
	}
}

type fakeClipboard struct {
	mu   sync.Mutex
	sets []string
	text string
}

func (f *fakeClipboard) Set(_ context.Context, _ *vdiv1alpha1.VdiInstance, text []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets = append(f.sets, string(text))
	return nil
}

func (f *fakeClipboard) Get(context.Context, *vdiv1alpha1.VdiInstance) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []byte(f.text), nil
}

// countingDesktops counts the gets as the person past the rights cache
// alone: a cached one may predate a revoked binding.
type countingDesktops struct {
	*fakeDesktops
	asked int
}

func (c *countingDesktops) DesktopNow(ctx context.Context, caller desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	c.asked++
	return c.Desktop(ctx, caller, ns, name)
}

// Each call asks as the person, then: an Open before it vouches for
// nothing, and a person who lost the desktop since moves no text.
func TestClipboardAsksEachCall(t *testing.T) {
	ctx := context.Background()
	keys, _ := auth.NewKeys(auth.RandomSecret())
	store := auth.NewStore(keys, names{}, time.Hour)
	v := clipDesktop()
	fd := &countingDesktops{fakeDesktops: &fakeDesktops{v: v}}
	clip := &fakeClipboard{text: "secret"}
	be := newBackend(t)
	h := NewHub(Config{
		Key: keys.Capability, Store: store, Desktops: fd, Bridge: &fakeBridge{target: mustURL(t, be.URL), paired: true},
		Clipboard: clip, TTL: time.Hour, Ceiling: time.Hour, Recheck: time.Hour, PairTimeout: time.Second,
	})
	alice := store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice"})
	bob := store.Start("bob", auth.MethodToken, auth.Grant{Token: "t-bob"})

	if _, err := h.Open(ctx, alice, v.Namespace, v.Name); err != nil {
		t.Fatal(err)
	}
	fd.asked = 0
	if err := h.SetClipboard(ctx, alice, v.Namespace, v.Name, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if text, err := h.ReadClipboard(ctx, alice, v.Namespace, v.Name); err != nil || string(text) != "secret" {
		t.Fatalf("ReadClipboard = %q, %v", text, err)
	}
	if fd.asked != 2 {
		t.Errorf("%d gets as alice for two calls", fd.asked)
	}

	// Not hers: bob is not the owner, whatever he may get.
	if _, err := h.ReadClipboard(ctx, bob, v.Namespace, v.Name); !errors.Is(err, desks.ErrNotYours) {
		t.Errorf("bob read alice's clipboard: %v", err)
	}
	// Her link still holds; her right does not.
	fd.set(func(f *fakeDesktops) { f.deny = true })
	if _, err := h.ReadClipboard(ctx, alice, v.Namespace, v.Name); !errors.Is(err, desks.ErrNotYours) {
		t.Errorf("a read after her right went: %v", err)
	}
	if err := h.SetClipboard(ctx, alice, v.Namespace, v.Name, []byte("late")); !errors.Is(err, desks.ErrNotYours) {
		t.Errorf("a set after her right went: %v", err)
	}
	fd.set(func(f *fakeDesktops) { f.deny, f.v.Status.Clipboard = false, false })
	if _, err := h.ReadClipboard(ctx, alice, v.Namespace, v.Name); !errors.Is(err, ErrNoClipboard) {
		t.Errorf("a read with the clipboard off: %v", err)
	}
	if len(clip.sets) != 1 || clip.sets[0] != "hello" {
		t.Errorf("the agent took %q", clip.sets)
	}

	none := NewHub(Config{Key: keys.Capability, Store: store, Desktops: fd, Bridge: NoBridge{}})
	if err := none.SetClipboard(ctx, alice, v.Namespace, v.Name, []byte("x")); !errors.Is(err, ErrNoClipboard) {
		t.Errorf("a hub with no clipboard: %v", err)
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
