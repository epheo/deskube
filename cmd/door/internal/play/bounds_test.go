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
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// upgrade asks for a WebSocket on src and returns the answer's status.
func (r *rig) upgrade(t *testing.T, src string) (int, net.Conn) {
	t.Helper()
	u, _ := url.Parse(r.door.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, _ = io.WriteString(conn, "GET "+src+"ws HTTP/1.1\r\nHost: "+u.Host+"\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade\r\nOrigin: null\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZQ==\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, conn
}

// A second upgrade counts whatever it spells: ReverseProxy upgrades on
// Connection's upgrade token alone.
func TestEveryUpgradeCounts(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	r.dial(t, src)
	u, _ := url.Parse(r.door.URL)
	for _, h := range []string{"Upgrade: WebSocket\r\nConnection: keep-alive, Upgrade", "Upgrade: h2c\r\nConnection: upgrade"} {
		conn, err := net.Dial("tcp", u.Host)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, "GET "+src+"ws HTTP/1.1\r\nHost: "+u.Host+"\r\n"+h+"\r\nOrigin: null\r\n\r\n")
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		_ = conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusConflict {
			t.Errorf("%q beside a held stream answered %d", h, res.StatusCode)
		}
	}
}

// A link carries one stream: a copy of it, taken from the page or a
// proxy's log, opens none beside its person's.
func TestOneWebSocketPerLink(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	first, _ := r.dial(t, src)
	if code, _ := r.upgrade(t, src); code != http.StatusConflict {
		t.Fatalf("a second stream on one link answered %d", code)
	}
	_ = first.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		code, conn := r.upgrade(t, src)
		if code == http.StatusSwitchingProtocols {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the link opens no stream once the first is gone: %d", code)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestStreamsAndLinksPerPerson(t *testing.T) {
	r := newRig(t, time.Minute)
	for i := 0; i < maxStreamsPerUser; i++ {
		_, src := r.open(t)
		r.dial(t, src)
	}
	_, src := r.open(t)
	if code, _ := r.upgrade(t, src); code != http.StatusTooManyRequests {
		t.Fatalf("a stream past the person's bound answered %d", code)
	}
	first, _ := r.hub.Open(context.Background(), r.alice, "ns", "alice-desk")
	for i := 0; i < maxGrantsPerUser; i++ {
		if _, err := r.hub.Open(context.Background(), r.alice, "ns", "alice-desk"); err != nil {
			t.Fatal(err)
		}
	}
	if why := r.reason(t, first); why != whyCrowded {
		t.Fatalf("the oldest link past the bound: %q", why)
	}
}

func TestDotSegmentsRefused(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	for _, rest := range []string{"../play/x", "a/%2e%2e/b", "a/%2E./b", "a/./b", "%2e"} {
		req, _ := http.NewRequest(http.MethodGet, r.door.URL+"/", nil)
		req.URL.Opaque = src + rest
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s answered %s", rest, res.Status)
		}
		r.checkHeaders(t, rest, res.Header)
	}
}

// The session's id keys the door's memory: a link names it by hash.
func TestLinkNamesNoSessionID(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	token := strings.TrimSuffix(strings.TrimPrefix(src, Prefix), "/")
	c, err := Verify(r.hub.cfg.Key, token, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if c.Session == r.alice.ID || c.Session != sessionHash(r.alice.ID) {
		t.Fatalf("the link names the session as %q", c.Session)
	}
}

type slowDesktops struct {
	*fakeDesktops
	delay time.Duration
}

func (s slowDesktops) Desktop(ctx context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	time.Sleep(s.delay)
	return s.fakeDesktops.Desktop(ctx, c, ns, name)
}

func (s slowDesktops) DesktopNow(ctx context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	return s.Desktop(ctx, c, ns, name)
}

// One slow answer does not hold every other link's re-check, nor any
// lapse.
func TestRechecksRunAtOnce(t *testing.T) {
	r := newRig(t, time.Minute)
	for i := 0; i < maxGrantsPerUser; i++ {
		r.open(t)
	}
	r.hub.cfg.Desktops = slowDesktops{fakeDesktops: r.desks, delay: 300 * time.Millisecond}
	began := time.Now()
	r.hub.Recheck(context.Background())
	if took := time.Since(began); took > 1200*time.Millisecond {
		t.Fatalf("%d re-checks of 300 ms took %s: one after another", maxGrantsPerUser, took)
	}
}

func TestLapsesSweptApartFromRechecks(t *testing.T) {
	r := newRig(t, 300*time.Millisecond)
	r.hub.cfg.Recheck = time.Hour
	_, src := r.open(t)
	conn, _ := r.dial(t, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.hub.Run(ctx)
	cut(t, conn, 3*time.Second)
}

func TestLocksShrink(t *testing.T) {
	r := newRig(t, time.Minute)
	r.bridge.paired = false
	id, err := r.hub.Open(context.Background(), r.alice, "ns", "alice-desk")
	if err != nil {
		t.Fatal(err)
	}
	r.bridge.mu.Lock()
	r.bridge.paired = true
	r.bridge.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := r.hub.Status(r.alice, id)
		r.hub.mu.Lock()
		left := len(r.hub.pairing)
		r.hub.mu.Unlock()
		if st.State == StateReady && left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %s, %d pairing locks left", st.State, left)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
