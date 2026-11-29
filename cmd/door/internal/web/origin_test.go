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
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestOriginAsABrowserWritesIt(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"https", "Desks.Example.org:443"}:  "https://desks.example.org",
		{"HTTPS", "desks.example.org"}:      "https://desks.example.org",
		{"https", "desks.example.org:8443"}: "https://desks.example.org:8443",
		{"http", "localhost:80"}:            "http://localhost",
		{"http", "localhost:443"}:           "http://localhost:443",
		{"https", "[::1]:443"}:              "https://[::1]",
	} {
		if got := Origin(in[0], in[1]); got != want {
			t.Errorf("Origin(%s, %s) = %s; want %s", in[0], in[1], got, want)
		}
	}
}

// A publicURL written with its default port, or in capitals, still
// matches what a browser sends.
func TestPublicURLNormalised(t *testing.T) {
	public, _ := url.Parse("https://Desks.Example.org:443/")
	s := &Server{cfg: Config{PublicURL: public}}
	req := httptest.NewRequest(http.MethodPost, "/signout", nil)
	req.Header.Set("Origin", "https://desks.example.org")
	if !s.sameOrigin(req) {
		t.Error("the browser's own Origin is refused")
	}
	req.Header.Set("Origin", "https://evil.example")
	if s.sameOrigin(req) {
		t.Error("another site's Origin passes")
	}
}
