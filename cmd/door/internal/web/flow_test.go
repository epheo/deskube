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
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

// issuer plays an OIDC issuer: discovery, and a token endpoint that
// answers any code with an ID token carrying nonce.
type issuer struct {
	*httptest.Server
	mu    sync.Mutex
	nonce string
}

func (i *issuer) idToken() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	claims, _ := json.Marshal(map[string]any{"nonce": i.nonce, "exp": time.Now().Add(time.Hour).Unix(), "sub": "alice"})
	return "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s"
}

func newIssuer(t *testing.T) *issuer {
	i := &issuer{}
	i.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": i.URL, "authorization_endpoint": i.URL + "/authorize", "token_endpoint": i.URL + "/token",
			})
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "a", "token_type": "Bearer", "expires_in": 3600, "id_token": i.idToken(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(i.Close)
	return i
}

type anyIDToken struct{}

func (anyIDToken) Review(_ context.Context, token string) (string, error) {
	if token == "t-alice" || strings.HasPrefix(token, "h.") {
		return "alice", nil
	}
	return "", auth.ErrRejected
}

// A sign-in from the player's popup comes back cross-site, without the
// session cookie: it still carries into the session its stream holds.
func TestFlowCarriesIntoTheSession(t *testing.T) {
	iss := newIssuer(t)
	keys, _ := auth.NewKeys(auth.RandomSecret())
	store := auth.NewStore(keys, anyIDToken{}, time.Hour)
	flow, err := auth.NewOIDC(iss.URL, auth.FlowConfig{ClientID: "door", RedirectURL: "https://door/auth/callback", Label: "Sign in"})
	if err != nil {
		t.Fatal(err)
	}
	hub := play.NewHub(play.Config{Key: keys.Capability, Store: store, Desktops: noDesktops{}, Bridge: play.NoBridge{},
		TTL: time.Minute, Ceiling: time.Hour, Recheck: time.Minute, PairTimeout: time.Minute})
	s, err := New(Config{Title: "Studio", Keys: keys, Store: store, Reviewer: anyIDToken{}, Desks: &fakeDesks{},
		Hub: hub, Flows: []*auth.Flow{flow}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	r := &rig{srv: srv, store: store}

	sess := store.Start("alice", auth.MethodToken, auth.Grant{Token: "t-alice", Expiry: time.Now().Add(time.Minute)})
	rec := httptest.NewRecorder()
	store.SetCookie(rec, sess, "t-alice")
	session := rec.Result().Cookies()[0]

	res, _ := r.do(t, http.MethodGet, "/auth/oidc/start?popup=1", "", nil, session)
	loc, _ := url.Parse(res.Header.Get("Location"))
	if res.StatusCode != http.StatusFound || !strings.HasPrefix(loc.String(), iss.URL+"/authorize") {
		t.Fatalf("start answered %s to %s", res.Status, loc)
	}
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" {
		t.Fatalf("no PKCE or nonce: %v", q)
	}
	state := res.Cookies()

	res, _ = r.do(t, http.MethodGet, "/auth/callback?state=other&code=c", "", nil, state...)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a callback of another state answered %s", res.Status)
	}
	iss.mu.Lock()
	iss.nonce = "replayed"
	iss.mu.Unlock()
	res, _ = r.do(t, http.MethodGet, "/auth/callback?state="+q.Get("state")+"&code=c", "", nil, state...)
	if res.StatusCode != http.StatusBadGateway {
		t.Errorf("an ID token of another nonce answered %s", res.Status)
	}

	res, _ = r.do(t, http.MethodGet, "/auth/oidc/start?popup=1", "", nil, session)
	loc, _ = url.Parse(res.Header.Get("Location"))
	q, state = loc.Query(), res.Cookies()
	iss.mu.Lock()
	iss.nonce = q.Get("nonce")
	iss.mu.Unlock()
	res, body := r.do(t, http.MethodGet, "/auth/callback?state="+q.Get("state")+"&code=c", "", nil, state...)
	if res.StatusCode != http.StatusOK || !strings.Contains(body, `data-popup="true"`) {
		t.Fatalf("callback answered %s %s", res.Status, body)
	}
	if sess.Ended() != "" || time.Until(sess.Expiry()) < 30*time.Minute {
		t.Fatalf("the sign-in did not carry into the session: ended %q, expiry %s", sess.Ended(), sess.Expiry())
	}
	for _, c := range res.Cookies() {
		if c.Name == "__Host-deskube-door" {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.AddCookie(c)
			if got, _ := store.FromRequest(req); got != sess {
				t.Fatal("the new cookie opens another session")
			}
			return
		}
	}
	t.Fatal("no session cookie")
}
