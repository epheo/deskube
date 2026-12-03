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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epheo/deskube/cmd/door/internal/browsertest"
)

// probe asks as moonlight-web's client does, credentials included, then
// tries to reach another host three ways.
const probe = `(async () => {
  const base = window.__CONFIG_JS__.path_prefix;
  const out = {};
  try {
    out.fetch = (await fetch(base + "/api/fetch", { credentials: "include" })).status;
  } catch (e) { out.fetch = String(e); }
  out.xhr = await new Promise((done) => {
    const x = new XMLHttpRequest();
    x.open("GET", base + "/api/xhr");
    x.withCredentials = true;
    x.onload = () => done(x.status);
    x.onerror = () => done("error");
    x.send();
  });
  const refused = [];
  document.addEventListener("securitypolicyviolation", (e) => refused.push(e.effectiveDirective));
  try { await fetch(OTHER + "/fetch", { mode: "no-cors" }); out.other = "sent"; } catch (e) { out.other = "failed"; }
  await new Promise((done) => { const i = new Image(); i.onload = i.onerror = done; i.src = OTHER + "/img"; });
  await new Promise((done) => {
    try { const s = new WebSocket(OTHER.replace("http", "ws") + "/ws"); s.onerror = s.onclose = done; } catch (e) { done(); }
  });
  await new Promise((done) => setTimeout(done, 300));
  out.refused = refused.sort();
  document.body.textContent = "done " + JSON.stringify(out);
})();
`

// In Chromium, the bridge's page as the door serves it: its requests
// carry no credential the browser holds for the door's host, and it
// reaches no other host.
func TestBrowserPlayPageConfined(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	var mu sync.Mutex
	var elsewhere []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		mu.Lock()
		elsewhere = append(elsewhere, req.URL.Path)
		mu.Unlock()
	}))
	t.Cleanup(other.Close)
	r.backend.mu.Lock()
	r.backend.files = map[string]string{
		"page.html": `<!doctype html><html><head><script src="config.js"></script></head>` +
			`<body>waiting<script src="probe.js"></script></body></html>`,
		"probe.js": "const OTHER = " + jsonString(other.URL) + ";\n" + probe,
	}
	r.backend.mu.Unlock()

	// localhost, not 127.0.0.1: the other server's host must differ, and
	// a browser keeps Secure cookies there over plain HTTP.
	door := strings.Replace(r.door.URL, "127.0.0.1", "localhost", 1)
	c := browsertest.Start(t)
	// A cookie any site's request may carry: what a frame must not send.
	var set struct {
		Success bool `json:"success"`
	}
	c.Call(t, "Network.setCookie", map[string]any{
		"name": "ambient", "value": "1", "url": door + "/", "secure": true, "sameSite": "None",
	}, &set)
	if !set.Success {
		t.Fatal("the browser kept no cookie for the door")
	}
	c.Call(t, "Page.navigate", map[string]any{"url": door + src + "page.html"}, nil)
	text := c.Until(t, "done ")
	var out struct {
		Fetch   any      `json:"fetch"`
		XHR     any      `json:"xhr"`
		Other   string   `json:"other"`
		Refused []string `json:"refused"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(text, "done ")), &out); err != nil {
		t.Fatalf("the page said %q", text)
	}
	if out.Fetch != float64(http.StatusOK) || out.XHR != float64(http.StatusOK) {
		t.Errorf("fetch %v, XMLHttpRequest %v; want both read, 200", out.Fetch, out.XHR)
	}
	r.mu.Lock()
	for _, a := range r.asked {
		if (strings.HasSuffix(a.path, "/api/fetch") || strings.HasSuffix(a.path, "/api/xhr")) &&
			(a.header.Get("Cookie") != "" || a.header.Get("Authorization") != "") {
			t.Errorf("%s reached the door with Cookie %q", a.path, a.header.Get("Cookie"))
		}
	}
	r.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if len(elsewhere) != 0 || out.Other != "failed" {
		t.Errorf("the page reached another host: %v, fetch %s", elsewhere, out.Other)
	}
	if want := []string{"connect-src", "connect-src", "img-src"}; strings.Join(out.Refused, " ") != strings.Join(want, " ") {
		t.Errorf("the page's policy refused %v; want %v", out.Refused, want)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// lock asks for the pointer on a click, as the client's "Lock Mouse"
// does, and says what the browser answered. No pointerlockerror: the
// raw request Chromium does not support fires it too, before the plain
// one locks. Each request's promise says how it ended.
const lock = `const input = document.getElementById("input");
document.addEventListener("pointerlockchange", () => {
  document.body.dataset.said = document.pointerLockElement === input ? "locked" : "released";
});
input.addEventListener("mousedown", async () => {
  try { await input.requestPointerLock({ unadjustedMovement: true }); }
  catch (e) {
    if (e.name !== "NotSupportedError") { document.body.dataset.said = "refused " + e.name; return; }
    try { await input.requestPointerLock(); } catch (e2) { document.body.dataset.said = "refused " + e2.name; }
  }
});
`

// The bridge's page, as the door serves it, may lock the pointer on a
// click in it: games capture the mouse.
func TestBrowserPlayPageLocksThePointer(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	r.backend.mu.Lock()
	r.backend.files = map[string]string{
		"page.html": `<!doctype html><html><head><script src="config.js"></script></head>` +
			`<body><div id="input" style="position:fixed;inset:0"></div><script src="lock.js"></script></body></html>`,
		"lock.js": lock,
	}
	r.backend.mu.Unlock()
	c := browsertest.Start(t)
	c.Call(t, "Page.navigate", map[string]any{"url": r.door.URL + src + "page.html"}, nil)
	deadline := time.Now().Add(15 * time.Second)
	for c.Eval(t, "document.readyState === 'complete' && !!document.getElementById('input')") != "true" {
		if time.Now().After(deadline) {
			t.Fatal("the page never loaded")
		}
		time.Sleep(100 * time.Millisecond)
	}
	c.Click(t, "#input")
	said := ""
	for deadline = time.Now().Add(5 * time.Second); said == "" && time.Now().Before(deadline); {
		said = c.Eval(t, "document.body.dataset.said || ''")
		time.Sleep(100 * time.Millisecond)
	}
	if said != "locked" {
		t.Errorf("the page's pointer lock: %q; want locked", said)
	}
}
