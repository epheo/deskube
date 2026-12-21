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

package sunshine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The lines as Sunshine v2026.1128.53041 writes them, a test
// cluster's among them, with an encoder probe before the sessions, a
// session that ended, a client's address and name, and lines that only
// look alike.
func TestParseStream(t *testing.T) {
	data, err := os.ReadFile("testdata/sunshine.log")
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	at := func(line string) string { return "[2026-11-28 12:00:00.000]: Info: " + line + "\n" }
	for _, tc := range []struct {
		name, log string
		want      *Stream
	}{
		{"the last session", log, &Stream{Encoder: "libx264", Bitrate: 6988000, Width: 1920, Height: 1080}},
		{"no session", at("Creating encoder [libx264]"), nil},
		{"ended", log + at("CLIENT DISCONNECTED"), nil},
		{"on a GPU", log + at("New streaming session started [active sessions: 1]") + at("Creating encoder [hevc_nvenc]"),
			&Stream{Encoder: "hevc_nvenc", GPU: true, Width: 1920, Height: 1080}},
		{"an encoder not known", log + at("Creating encoder [h264_alice]"),
			&Stream{Encoder: EncoderOther, Bitrate: 6988000, Width: 1920, Height: 1080}},
		{"wlgrab's rate, out of bounds numbers", at("[wayland] Resolution: 9000x1080") +
			at("New streaming session started [active sessions: 1]") + at("[wlgrab] Requested frame rate [60fps]") +
			at("Streaming bitrate is 2000000000"), &Stream{FPS: 60, Height: 1080}},
	} {
		got, err := ParseStream(strings.NewReader(tc.log))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestLastStream(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "admin" || pass != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method+" "+r.URL.Path != "GET /api/logs" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("[2026-11-28 12:00:00.000]: Info: New streaming session started [active sessions: 1]\n"))
	}))
	defer srv.Close()
	host, webPort := splitHostPort(t, srv.URL)
	got, err := NewClient(Host{host, webPort - OffsetWeb}, "admin", "secret").LastStream(context.Background())
	if err != nil || got == nil || *got != (Stream{}) {
		t.Fatalf("%+v %v", got, err)
	}
}
