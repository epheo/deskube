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
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Before anyone is known, a post costs the door a cookie lookup, and at
// most 16 KiB parsed in memory.
func TestBodiesAreBounded(t *testing.T) {
	r := newRig(t)
	res, body := r.do(t, http.MethodGet, "/signin", "", nil)
	pre := res.Cookies()
	csrf := hiddenCSRF.FindStringSubmatch(body)[1]

	res, _ = r.do(t, http.MethodPost, "/auth/token", r.srv.URL,
		url.Values{"token": {strings.Repeat("t", 20<<10)}, "csrf": {csrf}}, pre...)
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a 20 KiB form answered %s", res.Status)
	}

	var mp bytes.Buffer
	w := multipart.NewWriter(&mp)
	_ = w.WriteField("token", "t-alice")
	_ = w.WriteField("csrf", csrf)
	_ = w.Close()
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/auth/token", &mp)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Origin", r.srv.URL)
	for _, c := range pre {
		req.AddCookie(c)
	}
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("a multipart form answered %s", res.Status)
	}

	res, _ = r.do(t, http.MethodPost, "/auth/token", r.srv.URL, url.Values{"token": {"t-alice"}, "csrf": {csrf}})
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("a post with no cookie of the door's answered %s", res.Status)
	}

	res, _ = r.do(t, http.MethodPost, "/auth/token", r.srv.URL, url.Values{"token": {"t-alice"}, "csrf": {csrf}}, pre...)
	if res.StatusCode != http.StatusOK {
		t.Errorf("a plain sign-in answered %s", res.Status)
	}
}
