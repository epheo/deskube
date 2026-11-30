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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// moonlightWeb plays moonlight-web-stream 3.0.2 behind PATH_PREFIX
// /play, as hack/bridge-e2e.sh of deskube-images drives it.
type moonlightWeb struct {
	*httptest.Server
	mu       sync.Mutex
	users    []string
	added    []map[string]any
	paired   bool
	approved chan struct{}
	// cancels are the bodies of POST /api/host/cancel.
	cancels []map[string]any
}

func newMoonlightWeb(t *testing.T) *moonlightWeb {
	m := &moonlightWeb{approved: make(chan struct{})}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Header.Get(vdiv1alpha1.BridgeUserHeader)
		if user == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m.mu.Lock()
		m.users = append(m.users, user)
		hosts := []map[string]any{}
		if len(m.added) > 0 {
			paired := "NotPaired"
			if m.paired {
				paired = "Paired"
			}
			hosts = append(hosts, map[string]any{"host_id": 7, "paired": paired})
		}
		m.mu.Unlock()
		enc := json.NewEncoder(w)
		switch r.Method + " " + r.URL.Path {
		case "GET /play/api/hosts":
			_ = enc.Encode(map[string]any{"hosts": hosts})
		case "POST /play/api/host":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.added = append(m.added, body)
			m.mu.Unlock()
			_ = enc.Encode(map[string]any{"host": map[string]any{"host_id": 7, "paired": "NotPaired"}})
		case "POST /play/api/pair":
			_, _ = w.Write([]byte(`{"Pin":"4693"}` + "\n"))
			w.(http.Flusher).Flush()
			select {
			case <-m.approved:
				m.mu.Lock()
				m.paired = true
				m.mu.Unlock()
				_, _ = w.Write([]byte(`{"Paired":{}}` + "\n"))
			case <-r.Context().Done():
			}
		case "POST /play/api/host/cancel":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			m.cancels = append(m.cancels, body)
			m.mu.Unlock()
			_ = enc.Encode(map[string]any{"success": true})
		case "GET /play/api/apps":
			if r.URL.Query().Get("host_id") != "7" {
				http.NotFound(w, r)
				return
			}
			_ = enc.Encode(map[string]any{"apps": []map[string]any{
				{"app_id": 1, "title": "Steam"}, {"app_id": 881448767, "title": "Desktop"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.Close)
	return m
}

func TestBridges(t *testing.T) {
	m := newMoonlightWeb(t)
	b := &Bridges{Client: &http.Client{}, Address: func(*vdiv1alpha1.VdiInstance) string {
		return strings.TrimPrefix(m.URL, "http://")
	}}
	v := &vdiv1alpha1.VdiInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "design", Name: "design-alice"},
		Spec:       vdiv1alpha1.VdiInstanceSpec{Owner: "alice"},
		Status:     vdiv1alpha1.VdiInstanceStatus{BasePort: 30016},
	}
	ctx := context.Background()
	if _, err := b.Target(ctx, v); !errors.Is(err, ErrNoBridge) {
		t.Fatalf("a desktop with no status.bridge has a bridge: %v", err)
	}
	v.Status.Bridge = "design-alice-bridge"

	if paired, err := b.Paired(ctx, v); err != nil || paired {
		t.Fatalf("Paired = %v, %v; want false", paired, err)
	}
	if paired, err := b.Paired(ctx, v); err != nil || paired {
		t.Fatalf("Paired again = %v, %v", paired, err)
	}
	m.mu.Lock()
	added := m.added
	m.mu.Unlock()
	if len(added) != 1 || added[0]["address"] != "127.0.0.1" || added[0]["http_port"] != float64(30016) {
		t.Fatalf("hosts added %v; want Sunshine on loopback at the base port, once", added)
	}

	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pin, err := b.BeginPairing(pctx, v)
	if err != nil || pin != "4693" {
		t.Fatalf("BeginPairing = %q, %v", pin, err)
	}
	close(m.approved)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if paired, _ := b.Paired(ctx, v); paired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not paired once approved: the pairing's answer was not held open")
		}
		time.Sleep(20 * time.Millisecond)
	}
	entry, err := b.Entry(ctx, v)
	if err != nil || entry != "stream.html?appId=881448767&dataTransport=websocket&hostId=7" {
		t.Fatalf("Entry = %q, %v", entry, err)
	}
	if err := b.CloseApp(ctx, v); err != nil {
		t.Fatalf("CloseApp = %v", err)
	}
	m.mu.Lock()
	if len(m.cancels) != 1 || m.cancels[0]["host_id"] != float64(7) {
		t.Errorf("cancels %v; want the owner's host, once", m.cancels)
	}
	m.mu.Unlock()
	b.mu.Lock()
	if len(b.locks) != 0 {
		t.Errorf("%d host locks left: the map grows with every desktop", len(b.locks))
	}
	b.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if u != "alice" {
			t.Fatalf("the bridge was told the user is %q; want the owner", u)
		}
	}
}
