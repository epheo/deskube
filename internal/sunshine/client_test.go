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
	"encoding/json"
	"encoding/xml"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
)

// Real serverinfo from Sunshine 2026.914 on the proof VM, trimmed.
const serverInfoXML = `<?xml version="1.0" encoding="utf-8"?>
<root status_code="200"><hostname>desk-proof</hostname><appversion>7.1.431.-1</appversion><GfeVersion>3.23.0.74</GfeVersion><uniqueid>31B90309</uniqueid><HttpsPort>31984</HttpsPort><ExternalPort>31989</ExternalPort><PairStatus>0</PairStatus><state>SUNSHINE_SERVER_FREE</state></root>`

func TestServerInfoParse(t *testing.T) {
	var info ServerInfo
	if err := xml.Unmarshal([]byte(serverInfoXML), &info); err != nil {
		t.Fatal(err)
	}
	if info.StatusCode != 200 || info.Hostname != "desk-proof" || info.HTTPSPort != 31984 {
		t.Fatalf("%+v", info)
	}
	if info.SessionState() != "free" {
		t.Fatalf("state %q", info.SessionState())
	}
	info.State = "SUNSHINE_SERVER_BUSY"
	if info.SessionState() != "busy" {
		t.Fatalf("state %q", info.SessionState())
	}
}

func TestGetServerInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/serverinfo" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(serverInfoXML))
	}))
	defer srv.Close()
	host, port := splitHostPort(t, srv.URL)
	info, err := GetServerInfo(context.Background(), Host{host, port})
	if err != nil {
		t.Fatal(err)
	}
	if info.Hostname != "desk-proof" {
		t.Fatalf("%+v", info)
	}
}

func TestPairingAPI(t *testing.T) {
	var approved map[string]string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/pin":
			_, _ = w.Write([]byte(`{"pairings":[{"address":"10.0.0.1","id":"abc","name":"laptop"}]}`))
		case "POST /api/pin":
			_ = json.NewDecoder(r.Body).Decode(&approved)
			_, _ = w.Write([]byte(`{"status":` + strconv.FormatBool(approved["pin"] == "4693") + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host, webPort := splitHostPort(t, srv.URL)
	c := NewClient(Host{host, webPort - OffsetWeb}, "admin", "secret")

	pending, err := c.PendingPairings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "abc" || pending[0].Address != "10.0.0.1" {
		t.Fatalf("%+v", pending)
	}
	ok, err := c.ApprovePairing(context.Background(), "abc", "0000", "laptop")
	if err != nil || ok {
		t.Fatalf("wrong PIN accepted: %v %v", ok, err)
	}
	ok, err = c.ApprovePairing(context.Background(), "abc", "4693", "laptop")
	if err != nil || !ok {
		t.Fatalf("right PIN rejected: %v %v", ok, err)
	}
	if approved["pairing_id"] != "abc" || approved["name"] != "laptop" {
		t.Fatalf("%+v", approved)
	}

	bad := NewClient(Host{host, webPort - OffsetWeb}, "admin", "wrong")
	if _, err := bad.PendingPairings(context.Background()); err == nil {
		t.Fatal("bad credentials should fail")
	}
}

// The paths and bodies are those of the Sunshine deskube-images pins,
// v2026.1107.185223: src/confighttp.cpp at f787dcf.
func TestUnpairAPI(t *testing.T) {
	var calls []string
	paired := `[{"name":"alices-laptop","uuid":"u1","enabled":true}]`
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "admin" || pass != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// A browser-like request without a CSRF token is refused; one with
		// neither header is a script's.
		if r.Header.Get("Origin") != "" || r.Header.Get("Referer") != "" {
			http.Error(w, "Missing CSRF token", http.StatusBadRequest)
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "POST /api/apps/close":
			_, _ = w.Write([]byte(`{"status":true}`))
		case "POST /api/clients/unpair-all":
			paired = `[]`
			_, _ = w.Write([]byte(`{"status":true}`))
		case "POST /api/clients/unpair":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			_, _ = w.Write([]byte(`{"status":` + strconv.FormatBool(in["uuid"] == "u2") + `}`))
		case "GET /api/clients/list":
			_, _ = w.Write([]byte(`{"named_certs":` + paired + `,"status":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host, webPort := splitHostPort(t, srv.URL)
	c := NewClient(Host{host, webPort - OffsetWeb}, "admin", "secret")
	ctx := context.Background()

	clients, err := c.PairedClients(ctx)
	if err != nil || len(clients) != 1 || clients[0].UUID != "u1" || clients[0].Name != "alices-laptop" {
		t.Fatalf("%+v %v", clients, err)
	}
	// One it holds is removed, one it does not is no error.
	if removed, err := c.UnpairClient(ctx, "u2"); err != nil || !removed {
		t.Fatalf("u2: %v %v", removed, err)
	}
	if removed, err := c.UnpairClient(ctx, "u3"); err != nil || removed {
		t.Fatalf("u3: %v %v", removed, err)
	}
	if err := c.CloseApp(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.UnpairAll(ctx); err != nil {
		t.Fatal(err)
	}
	if clients, err = c.PairedClients(ctx); err != nil || len(clients) != 0 {
		t.Fatalf("%+v %v", clients, err)
	}
	want := []string{
		"GET /api/clients/list", "POST /api/clients/unpair", "POST /api/clients/unpair",
		"POST /api/apps/close", "POST /api/clients/unpair-all", "GET /api/clients/list",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %v, want %v", calls, want)
	}
}

// As savePassword at f787dcf: basic auth and the body's current
// password must both be Sunshine's.
func TestChangePassword(t *testing.T) {
	password := "old"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "admin" || pass != password {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status_code":401,"status":false,"error":"Unauthorized"}`))
			return
		}
		var in map[string]string
		if r.Method+" "+r.URL.Path != "POST /api/password" || json.NewDecoder(r.Body).Decode(&in) != nil {
			http.NotFound(w, r)
			return
		}
		if in["currentUsername"] != "admin" || in["currentPassword"] != password {
			http.Error(w, `{"status":false,"error":"Invalid Current Credentials"}`, http.StatusBadRequest)
			return
		}
		if in["newUsername"] != "admin" || in["newPassword"] == "" || in["newPassword"] != in["confirmNewPassword"] {
			http.Error(w, `{"status":false,"error":"Password Mismatch"}`, http.StatusBadRequest)
			return
		}
		password = in["newPassword"]
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	defer srv.Close()
	host, webPort := splitHostPort(t, srv.URL)
	ctx := context.Background()

	if err := NewClient(Host{host, webPort - OffsetWeb}, "admin", "old").ChangePassword(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	if password != "new" {
		t.Fatalf("password %q, want new", password)
	}
	err := NewClient(Host{host, webPort - OffsetWeb}, "admin", "old").ChangePassword(ctx, "newer")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("the old password: %v, want ErrUnauthorized", err)
	}
	if _, err := NewClient(Host{host, webPort - OffsetWeb}, "admin", "old").PairedClients(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a login with the old password: %v, want ErrUnauthorized", err)
	}
}

func TestUnpairAPIStatusFalse(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":false}`))
	}))
	defer srv.Close()
	host, webPort := splitHostPort(t, srv.URL)
	c := NewClient(Host{host, webPort - OffsetWeb}, "admin", "secret")
	if err := c.UnpairAll(context.Background()); err == nil {
		t.Fatal("status false should fail")
	}
}

func splitHostPort(t *testing.T, url string) (string, int32) {
	t.Helper()
	hp := url[len("http://"):]
	if len(url) > 8 && url[:8] == "https://" {
		hp = url[len("https://"):]
	}
	host, portStr, err := net.SplitHostPort(hp)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	return host, int32(port)
}
