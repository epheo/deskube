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
	"net/http"
	"strings"
	"testing"
)

// A path the mux would clean answered its own redirect, without /play's
// sandbox: /play goes past the mux, and every answer carries it.
func TestPlayPathsCarryTheSandbox(t *testing.T) {
	r := newRig(t)
	// The door's own origin, as the server derives it with no public URL.
	o, ws := r.srv.URL, "ws"+strings.TrimPrefix(r.srv.URL, "http")
	want := "sandbox allow-scripts allow-pointer-lock; default-src " + o + "; connect-src " + o + " " + ws +
		"; script-src " + o + " 'wasm-unsafe-eval'; style-src " + o + " 'unsafe-inline'; frame-ancestors 'self'"
	for _, path := range []string{"/play/x/../y", "/play//x", "/play/x/./y", "/play/x"} {
		req, _ := http.NewRequest(http.MethodGet, r.srv.URL+"/", nil)
		req.URL.Opaque = path
		res, err := noRedirect().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if got := res.Header.Get("Content-Security-Policy"); got != want {
			t.Errorf("%s answered %s with CSP %q", path, res.Status, got)
		}
		if res.StatusCode == http.StatusMovedPermanently {
			t.Errorf("%s was redirected", path)
		}
	}
}
