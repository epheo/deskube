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
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func get(t *testing.T, url, origin string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	// As a browser asks: the door must still read the config plain.
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(body)
}

// The bridge's config takes the link's prefix, the bridge's other keys
// kept, after the shim: its API calls then carry the link.
func TestConfigTakesTheLinksPrefix(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	res, body := get(t, r.door.URL+src+"config.js", "null")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("config.js answered %s: %s", res.Status, body)
	}
	shim, conf, ok := strings.Cut(body, configVar+" = ")
	if !ok || shim != sandboxShim {
		t.Fatalf("config.js does not start with the shim: %q", body)
	}
	got := map[string]any{}
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimSpace(conf), ";")), &got); err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSuffix(src, "/"); got["path_prefix"] != want || got["theme"] != "dark" {
		t.Errorf("config %v; want path_prefix %s and the bridge's theme", got, want)
	}
	if res.Header.Get("Content-Encoding") != "" || res.ContentLength != int64(len(body)) {
		t.Errorf("config.js sent with encoding %q, length %d of %d", res.Header.Get("Content-Encoding"),
			res.ContentLength, len(body))
	}
	r.checkHeaders(t, "config.js", res.Header)
}

// A config the door cannot read is refused: passed on, the player would
// call the bridge past the link.
func TestConfigOfAnotherFormRefused(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	for _, config := range []string{`window.__OTHER__ = {}`, `window.__CONFIG_JS__ = not json`} {
		r.backend.mu.Lock()
		r.backend.config = config
		r.backend.mu.Unlock()
		res, _ := get(t, r.door.URL+src+"config.js", "null")
		if res.StatusCode != http.StatusBadGateway {
			t.Errorf("config %q answered %s", config, res.Status)
		}
		r.checkHeaders(t, "config refused", res.Header)
	}
}

// The frame reads what it fetched, once: the bridge's own CORS goes.
// Without Origin null, as from the door's own page, there is none.
func TestFrameReadsItsFetches(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	res, _ := get(t, r.door.URL+src+"api/role", "null")
	if v := res.Header.Values("Access-Control-Allow-Origin"); len(v) != 1 || v[0] != "null" {
		t.Errorf("Access-Control-Allow-Origin %v; want null once", v)
	}
	if v := res.Header.Values("Access-Control-Allow-Credentials"); len(v) != 0 {
		t.Errorf("Access-Control-Allow-Credentials %v; want none: the frame sends no credentials", v)
	}
	res, _ = get(t, r.door.URL+src+"api/role", "")
	if v := res.Header.Get("Access-Control-Allow-Origin"); v != "" {
		t.Errorf("a request with no Origin got Access-Control-Allow-Origin %q", v)
	}
	res, _ = get(t, r.door.URL+"/play/forged.token/api/role", "null")
	if res.StatusCode != http.StatusForbidden || res.Header.Get("Access-Control-Allow-Origin") != "null" {
		t.Errorf("a forged link answered %s, readable %q", res.Status, res.Header.Get("Access-Control-Allow-Origin"))
	}
}

// A preflight is the door's to answer, for a live link only: the bridge
// never sees it.
func TestPreflightAnsweredByTheDoor(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	ask := func(path string) *http.Response {
		req, _ := http.NewRequest(http.MethodOptions, r.door.URL+path, nil)
		req.Header.Set("Origin", "null")
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		req.Header.Set("Access-Control-Request-Headers", "content-type")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	r.backend.mu.Lock()
	before := r.backend.hits
	r.backend.mu.Unlock()
	res := ask(src + "api/host/stream")
	if res.StatusCode != http.StatusNoContent || res.Header.Get("Access-Control-Allow-Origin") != "null" ||
		!strings.Contains(res.Header.Get("Access-Control-Allow-Methods"), http.MethodPost) {
		t.Errorf("a preflight answered %s %v", res.Status, res.Header)
	}
	r.checkHeaders(t, "preflight", res.Header)
	r.backend.mu.Lock()
	after := r.backend.hits
	r.backend.mu.Unlock()
	if after != before {
		t.Error("the bridge saw the preflight")
	}
	if res := ask("/play/forged.token/api/host/stream"); res.StatusCode != http.StatusForbidden {
		t.Errorf("a preflight with a forged link answered %s", res.Status)
	}
}

// The policy names the door's origin and its WebSocket twin; an origin
// a CSP source cannot name confines the page to nothing.
func TestPolicyNamesTheDoor(t *testing.T) {
	for origin, want := range map[string]string{
		"https://desks.example.org": "sandbox allow-scripts allow-pointer-lock; default-src https://desks.example.org; " +
			"connect-src https://desks.example.org wss://desks.example.org; " +
			"script-src https://desks.example.org 'wasm-unsafe-eval'; style-src https://desks.example.org 'unsafe-inline'; frame-ancestors 'self'",
		"http://localhost:18080": "sandbox allow-scripts allow-pointer-lock; default-src http://localhost:18080; " +
			"connect-src http://localhost:18080 ws://localhost:18080; " +
			"script-src http://localhost:18080 'wasm-unsafe-eval'; style-src http://localhost:18080 'unsafe-inline'; frame-ancestors 'self'",
		"http://[::1]:8080": "sandbox allow-scripts allow-pointer-lock; default-src 'none'; connect-src 'none'; " +
			"script-src 'none' 'wasm-unsafe-eval'; style-src 'none' 'unsafe-inline'; frame-ancestors 'self'",
		"https://a.example; script-src *": "sandbox allow-scripts allow-pointer-lock; default-src 'none'; connect-src 'none'; " +
			"script-src 'none' 'wasm-unsafe-eval'; style-src 'none' 'unsafe-inline'; frame-ancestors 'self'",
	} {
		if got := csp(origin); got != want {
			t.Errorf("csp(%q) = %q; want %q", origin, got, want)
		}
	}
}
