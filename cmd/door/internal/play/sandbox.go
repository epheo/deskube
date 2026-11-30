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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// The bridge's web client expects a same origin; the sandbox gives it an
// opaque one. What follows bridges that gap, the sandbox kept, as seen
// on moonlight-web-stream in Chromium:
//
//   - its script reads localStorage outside a try, which throws;
//   - its API paths are absolute, from config.js's path_prefix, and
//     would drop the link;
//   - a Worker's script must share the document's origin, which an
//     opaque one never does: hidden, the client decodes on the page;
//   - its fetches are cross origin, and ask for credentials.

// configPath is the bridge's config, the first script its pages load.
const configPath = "config.js"

const configVar = "window.__CONFIG_JS__"

// opaque is the Origin a sandboxed document sends.
const opaque = "null"

// sandboxShim runs before the bridge's script. Storage lives as long as
// the page: an opaque origin keeps none.
//
// The client asks credentials on every fetch. None go: no host cookie
// set some day, no HTTP auth, no client certificate an ingress asks for.
// XMLHttpRequest has no omit: withCredentials stays false, which from an
// opaque origin, where nothing is same origin, sends none. WebSocket has
// no say; the door strips Cookie and Authorization from its handshake,
// as from every /play request.
const sandboxShim = `(() => {
  if (self.origin !== "null") return;
  const fetch = window.fetch;
  window.fetch = function (input, init) {
    return fetch.call(this, input, Object.assign({}, init, { credentials: "omit" }));
  };
  Object.defineProperty(XMLHttpRequest.prototype, "withCredentials", {
    configurable: true, get: () => false, set: () => {},
  });
  for (const name of ["localStorage", "sessionStorage"]) {
    try { window[name]; continue; } catch (e) {}
    const m = new Map();
    const s = {
      getItem: (k) => (m.has(String(k)) ? m.get(String(k)) : null),
      setItem: (k, v) => { m.set(String(k), String(v)); },
      removeItem: (k) => { m.delete(String(k)); },
      clear: () => { m.clear(); },
      key: (i) => [...m.keys()][i] ?? null,
      get length() { return m.size; },
    };
    Object.defineProperty(window, name, { configurable: true, get: () => s });
  }
  delete window.Worker;
})();
`

// rewriteConfig gives the bridge's config the link's prefix and puts
// the shim before it. A config of another form fails the request: the
// player would call the bridge past the link.
func rewriteConfig(res *http.Response, prefix string) error {
	if res.StatusCode != http.StatusOK {
		return nil
	}
	if enc := res.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return errors.New("config.js came encoded " + enc)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
	if err != nil {
		return err
	}
	rest, ok := bytes.CutPrefix(bytes.TrimSpace(raw), []byte(configVar))
	if !ok {
		return errors.New("config.js does not set " + configVar)
	}
	rest, ok = bytes.CutPrefix(bytes.TrimSpace(rest), []byte("="))
	if !ok {
		return errors.New("config.js does not set " + configVar)
	}
	conf := map[string]any{}
	if err := json.Unmarshal(bytes.TrimSuffix(bytes.TrimSpace(rest), []byte(";")), &conf); err != nil {
		return errors.New("config.js: " + err.Error())
	}
	conf["path_prefix"] = prefix
	out, err := json.Marshal(conf)
	if err != nil {
		return err
	}
	body := sandboxShim + configVar + " = " + string(out) + ";\n"
	res.Body = io.NopCloser(strings.NewReader(body))
	res.ContentLength = int64(len(body))
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))
	res.Header.Set("Content-Type", "text/javascript; charset=utf-8")
	return nil
}

// frameCORS lets the frame read what it fetched, sent with no
// credentials: the link is the credential. No Allow-Credentials: a
// request from the frame that carried any could not read its answer.
// Another site sends its own Origin, which the door refuses.
func frameCORS(h http.Header, origin string) {
	for k := range h {
		if strings.HasPrefix(k, "Access-Control-") {
			h.Del(k)
		}
	}
	h.Add("Vary", "Origin")
	if origin != opaque {
		return
	}
	h.Set("Access-Control-Allow-Origin", opaque)
}

// preflight answers a frame's CORS preflight without the bridge, which
// would see a request with no user.
func preflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Origin") == opaque &&
		r.Header.Get("Access-Control-Request-Method") != ""
}

func answerPreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
	h.Set("Access-Control-Allow-Headers", "Content-Type")
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}
