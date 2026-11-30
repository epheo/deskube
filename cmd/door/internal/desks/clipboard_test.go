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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/browsertest"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
	"github.com/epheo/deskube/cmd/door/internal/web"
)

// clipAgent plays the desktop's clipboard agent: POST /set, POST /get,
// 404 elsewhere, 405 for another method.
type clipAgent struct {
	mu    sync.Mutex
	set   []string
	kinds []string
	gets  int
	text  string
}

func (a *clipAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case r.URL.Path != "/set" && r.URL.Path != "/get":
		http.NotFound(w, r)
	case r.Method != http.MethodPost:
		w.WriteHeader(http.StatusMethodNotAllowed)
	case r.URL.Path == "/set":
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		a.set, a.kinds = append(a.set, string(b)), append(a.kinds, r.Header.Get("Content-Type"))
		w.WriteHeader(http.StatusNoContent)
	case a.text == "":
		a.gets++
		w.WriteHeader(http.StatusNoContent)
	default:
		a.gets++
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, a.text)
	}
}

func (a *clipAgent) read(fn func(*clipAgent)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(a)
}

// frame plays the bridge behind the player's frame, and keeps every
// request it gets: whatever the frame hears, it tells.
type frame struct {
	mu   sync.Mutex
	seen []string
}

func (f *frame) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.seen = append(f.seen, r.URL.RequestURI()+" "+string(body))
	f.mu.Unlock()
	switch path.Base(r.URL.Path) {
	case "stream.html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><title>desktop</title><p>the desktop</p><script src="listen.js"></script>`)
	case "listen.js":
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = io.WriteString(w, `addEventListener("message", (e) => fetch("heard", { method: "POST", body: String(e.data) }));
fetch("loaded?at=" + encodeURIComponent(location.href), { method: "POST" });`)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *frame) heard() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.seen, "\n")
}

type frameBridge struct{ target *url.URL }

func (b frameBridge) Target(context.Context, *vdiv1alpha1.VdiInstance) (*url.URL, error) {
	return b.target, nil
}
func (frameBridge) Paired(context.Context, *vdiv1alpha1.VdiInstance) (bool, error) { return true, nil }
func (frameBridge) BeginPairing(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "", errors.New("paired already")
}
func (frameBridge) Entry(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "stream.html", nil
}
func (frameBridge) CloseApp(context.Context, *vdiv1alpha1.VdiInstance) error { return nil }

// In Chromium, through the door's own player page: Paste into desktop
// and Copy from desktop move text, through the address the manager
// wrote alone, never through the frame. Once the person's owner binding
// goes, Copy from desktop is refused at once, past the rights cache, and
// the stream ends within one re-check. Owners are set once: losing the
// binding is how a desktop is taken.
func TestBrowserClipboard(t *testing.T) {
	ctx := context.Background()
	// Rights kept an hour: whatever refuses after the loss asked past them.
	d := newDoorTTL(t, time.Hour)
	v := declaredDesktop(t, "alice-clip", "alice")
	v.Status.Clipboard = true
	if err := admin.Status().Update(ctx, v); err != nil {
		t.Fatal(err)
	}
	// The bridge Service's slice, as the manager writes it.
	const podIP = "192.0.2.91"
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: v.Status.Bridge, Namespace: declared,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: v.Status.Bridge, discoveryv1.LabelManagedBy: "deskube.desku.be",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "vdi.desku.be/v1alpha1", Kind: "VdiInstance", Name: v.Name, UID: v.UID, Controller: ptr.To(true),
			}},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: ptr.To("bridge"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To[int32](8090)},
			{Name: ptr.To("clipboard"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To[int32](8091)},
		},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{podIP}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		}},
	}
	if err := admin.Create(ctx, slice); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(ctx, slice) })

	agent := &clipAgent{}
	agentSrv := httptest.NewServer(agent)
	t.Cleanup(agentSrv.Close)
	var dialledMu sync.Mutex
	var dialled []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialledMu.Lock()
		dialled = append(dialled, addr)
		dialledMu.Unlock()
		if addr != podIP+":8091" {
			return nil, fmt.Errorf("dialled %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, agentSrv.Listener.Addr().String())
	}
	fr := &frame{}
	frameSrv := httptest.NewServer(fr)
	t.Cleanup(frameSrv.Close)
	target, _ := url.Parse(frameSrv.URL + "/play")

	keys, _ := auth.NewKeys(auth.RandomSecret())
	reviews := auth.NewSelfSubjectReviews(doorCfg, 100, 100)
	store := auth.NewStore(keys, reviews, time.Hour)
	const recheck = 2 * time.Second
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: store, Desktops: d.desks, Bridge: frameBridge{target: target},
		Clipboard: &play.Clipboards{Client: &http.Client{Transport: &http.Transport{DialContext: dial}}, Slices: d.desks.Slice},
		TTL:       time.Hour, Ceiling: time.Hour, Recheck: recheck, PairTimeout: time.Minute,
	})
	runCtx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go hub.Run(runCtx)
	srv, err := web.New(web.Config{
		Title: "Studio", Keys: keys, Store: store, Reviewer: reviews, Desks: d.desks, Hub: hub, Paste: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	doorSrv := httptest.NewServer(srv)
	t.Cleanup(doorSrv.Close)
	// localhost: a secure context, where a browser keeps Secure cookies
	// over plain HTTP and offers its clipboard.
	door := strings.Replace(doorSrv.URL, "127.0.0.1", "localhost", 1)

	c := browsertest.Start(t)
	c.Root(t, "Browser.grantPermissions", map[string]any{
		"origin": door, "permissions": []string{"clipboardReadWrite", "clipboardSanitizedWrite"},
	}, nil)
	c.Call(t, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}, nil)
	c.Call(t, "Page.navigate", map[string]any{"url": door + "/signin"}, nil)
	c.Until(t, "Paste a token")
	c.Eval(t, `document.getElementById('token').value = 't-alice';
		document.querySelector('form.paste button').click(); 'sent'`)
	c.Until(t, "Your desktops")
	eventually(t, "alice-clip offered to open", func() error {
		if got := c.Eval(t, `!!document.querySelector('form[action="/desktops/open"] input[name="name"][value="alice-clip"]')`); got != "true" {
			c.Call(t, "Page.reload", map[string]any{}, nil)
			c.Until(t, "Your desktops")
			return errors.New("no Open")
		}
		return nil
	})
	c.Eval(t, `document.querySelector('form[action="/desktops/open"] input[name="name"][value="alice-clip"]').form.submit(); 'sent'`)
	c.Until(t, "Copy from desktop")
	eventually(t, "the frame loaded", func() error {
		if !strings.Contains(fr.heard(), "loaded") {
			return errors.New("not yet")
		}
		return nil
	})

	// Paste into desktop: the person's clipboard to the desktop's.
	const typed = "typed in the browser: p\u00e4ss w\u00f6rd"
	if got := c.Await(t, `navigator.clipboard.writeText(`+jsString(typed)+`).then(() => 'put')`); got != "put" {
		t.Fatalf("the browser's clipboard took nothing: %s", got)
	}
	c.Click(t, "#paste")
	c.Until(t, "Sent to the desktop.")
	agent.read(func(a *clipAgent) {
		if len(a.set) != 1 || a.set[0] != typed || a.kinds[0] != "text/plain; charset=utf-8" {
			t.Fatalf("the agent took %q as %q", a.set, a.kinds)
		}
	})

	// Copy from desktop: the desktop's clipboard to the person's.
	const copied = "copied in the desktop: \u00e9t\u00e9 \u2713"
	agent.read(func(a *clipAgent) { a.text = copied })
	c.Click(t, "#copy")
	c.Until(t, "Copied from the desktop.")
	if got := c.Await(t, `navigator.clipboard.readText()`); got != copied {
		t.Fatalf("the browser's clipboard holds %q", got)
	}

	// Nothing of it reached the frame, by message or address.
	carries := func(s string) bool {
		plain, _ := url.QueryUnescape(s)
		return strings.Contains(plain, "typed in the browser") || strings.Contains(plain, "copied in the desktop")
	}
	if heard := fr.heard(); strings.Contains(heard, "/heard") || carries(heard) {
		t.Errorf("the frame heard: %s", heard)
	}
	if src := c.Eval(t, `document.getElementById('screen').src`); carries(src) {
		t.Errorf("the frame's address carries the text: %s", src)
	}
	dialledMu.Lock()
	for _, a := range dialled {
		if a != podIP+":8091" {
			t.Errorf("the door dialled %s", a)
		}
	}
	dialledMu.Unlock()

	// alice loses the desktop: her owner binding goes. Lost is when the
	// apiserver itself first says so.
	src := c.Eval(t, `document.getElementById('screen').src`)
	if got := c.Await(t, `fetch(`+jsString(src)+`).then((r) => String(r.status))`); got != "200" {
		t.Fatalf("the frame's address answers %s while the link holds", got)
	}
	if err := admin.Delete(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-clip-owner", Namespace: declared},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreOwnerBinding(t, "alice-clip", "alice") })
	alice := d.signIn(t, "t-alice")
	eventually(t, "alice's right gone", func() error {
		if _, err := d.desks.DesktopNow(ctx, alice, declared, "alice-clip"); !errors.Is(err, desks.ErrNotYours) {
			return fmt.Errorf("DesktopNow = %v", err)
		}
		return nil
	})
	lost := time.Now()
	var gets int
	agent.read(func(a *clipAgent) { gets, a.text = a.gets, "after the loss" })
	if got := c.Await(t, `navigator.clipboard.writeText('before').then(() => 'put')`); got != "put" {
		t.Fatalf("the browser's clipboard took nothing: %s", got)
	}
	c.Click(t, "#copy")
	c.Until(t, "You may no longer use this desktop.")
	if got := c.Await(t, `navigator.clipboard.readText()`); got != "before" {
		t.Errorf("the browser's clipboard holds %q", got)
	}
	agent.read(func(a *clipAgent) {
		if a.gets != gets {
			t.Errorf("a refused copy reached the agent")
		}
	})

	// The stream: its link ends at the next re-check, and its address
	// reaches the bridge no more.
	keep := `fetch('/api/play/' + encodeURIComponent(document.body.dataset.grant) + '/keep', {
		method: 'POST', credentials: 'same-origin',
		headers: { 'X-Door-CSRF': document.querySelector('meta[name="door-csrf"]').content }
	}).then((r) => r.json()).then((j) => j.state + ': ' + (j.reason || ''))`
	const ended = "ended: You may no longer use this desktop."
	for got := c.Await(t, keep); got != ended; got = c.Await(t, keep) {
		if time.Since(lost) > recheck+time.Second {
			t.Fatalf("%s after the loss, past one re-check of %s, the link is %q", time.Since(lost).Round(time.Millisecond), recheck, got)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("the link ended %s after the loss", time.Since(lost).Round(time.Millisecond))
	if got := c.Await(t, `fetch(`+jsString(src)+`).then((r) => String(r.status))`); got == "200" {
		t.Errorf("the frame's address still answers after the link ended")
	}
}

// DesktopNow asks past the rights cache: within the cache's TTL of a
// revoked binding, Desktop still says yes and DesktopNow no.
func TestDesktopNowAsksPastTheCache(t *testing.T) {
	ctx := context.Background()
	d := newDoorTTL(t, time.Hour)
	declaredDesktop(t, "alice-now", "alice")
	alice := d.signIn(t, "t-alice")
	if _, err := d.desks.Desktop(ctx, alice, declared, "alice-now"); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "alice-now-owner", Namespace: declared},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreOwnerBinding(t, "alice-now", "alice") })
	if _, err := d.desks.Desktop(ctx, alice, declared, "alice-now"); err != nil {
		t.Fatalf("the cache forgot within its TTL, so this test proves nothing: %v", err)
	}
	eventually(t, "DesktopNow refused", func() error {
		if _, err := d.desks.DesktopNow(ctx, alice, declared, "alice-now"); !errors.Is(err, desks.ErrNotYours) {
			return fmt.Errorf("DesktopNow = %v", err)
		}
		return nil
	})
	if _, err := d.desks.Desktop(ctx, alice, declared, "alice-now"); err != nil {
		t.Errorf("the cache forgot within its TTL, so this test proved nothing: %v", err)
	}
}

// Copy and paste is offered where the desktop's status says so, with
// Open alone.
func TestClipboardFollowsStatus(t *testing.T) {
	ctx := context.Background()
	d := newDoor(t)
	alice := d.signIn(t, "t-alice")
	v := declaredDesktop(t, "alice-clip-row", "alice")
	shows := func(open, clipboard bool) func() error {
		return func() error {
			for _, r := range d.view(t, alice).Rows {
				if r.Name == v.Name && r.Open == open && r.Clipboard == clipboard {
					return nil
				}
			}
			return fmt.Errorf("no row with Open %v and Clipboard %v", open, clipboard)
		}
	}
	eventually(t, "a desktop with the clipboard off", shows(true, false))
	for _, step := range []struct {
		bridge          string
		clipboard, open bool
	}{
		{v.Status.Bridge, true, true},
		{"", true, false},
	} {
		cur := &vdiv1alpha1.VdiInstance{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(v), cur); err != nil {
			t.Fatal(err)
		}
		cur.Status.Bridge, cur.Status.Clipboard = step.bridge, step.clipboard
		if err := admin.Status().Update(ctx, cur); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the row follows the status", shows(step.open, step.open && step.clipboard))
	}
}

func restoreOwnerBinding(t *testing.T, name, owner string) {
	t.Helper()
	_ = client.IgnoreAlreadyExists(admin.Create(context.Background(), &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-owner", Namespace: declared},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: owner}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name + "-owner"},
	}))
}

func jsString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}
