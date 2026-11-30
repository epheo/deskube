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
	"strings"
	"testing"
	"time"

	"github.com/epheo/deskube/cmd/door/internal/browsertest"
)

// probe asks as moonlight-web's client does, credentials included.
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
  document.body.textContent = "done " + JSON.stringify(out);
})();
`

// In Chromium, the bridge's page as the door serves it: its requests
// carry no credential the browser holds for the door's host.
func TestBrowserPlayPageConfined(t *testing.T) {
	r := newRig(t, time.Minute)
	_, src := r.open(t)
	r.backend.mu.Lock()
	r.backend.files = map[string]string{
		"page.html": `<!doctype html><html><head><script src="config.js"></script></head>` +
			`<body>waiting<script src="probe.js"></script></body></html>`,
		"probe.js": probe,
	}
	r.backend.mu.Unlock()

	// localhost, not 127.0.0.1: a browser keeps Secure cookies there over
	// plain HTTP.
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
		Fetch any `json:"fetch"`
		XHR   any `json:"xhr"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(text, "done ")), &out); err != nil {
		t.Fatalf("the page said %q", text)
	}
	if out.Fetch != float64(http.StatusOK) || out.XHR != float64(http.StatusOK) {
		t.Errorf("fetch %v, XMLHttpRequest %v; want both read, 200", out.Fetch, out.XHR)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.asked {
		if (strings.HasSuffix(a.path, "/api/fetch") || strings.HasSuffix(a.path, "/api/xhr")) &&
			(a.header.Get("Cookie") != "" || a.header.Get("Authorization") != "") {
			t.Errorf("%s reached the door with Cookie %q", a.path, a.header.Get("Cookie"))
		}
	}
}
