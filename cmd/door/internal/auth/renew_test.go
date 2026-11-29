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

package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// blip says alice for her tokens, and fails for now while down.
type blip struct {
	mu   sync.Mutex
	down bool
}

func (b *blip) Review(_ context.Context, token string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.down {
		return "", ErrThrottled
	}
	if strings.HasPrefix(token, "t-") {
		return "alice", nil
	}
	return "", ErrRejected
}

// An issuer that rotates its refresh tokens takes the old one back: a
// review, or a token response, that fails after it answered must not
// lose the new one.
func TestRenewalKeepsTheRotatedRefresh(t *testing.T) {
	keys, _ := NewKeys([]byte(strings.Repeat("k", 32)))
	reviews := &blip{down: true}
	st := NewStore(keys, reviews, time.Hour)
	var mu sync.Mutex
	var used []string
	n := 0
	renew := func(_ context.Context, refresh string) (Grant, error) {
		mu.Lock()
		defer mu.Unlock()
		used = append(used, refresh)
		n++
		if n == 2 {
			return Grant{Refresh: "r-3"}, errors.New("no id_token in the token response")
		}
		return Grant{Token: "t-" + refresh, Refresh: "r-" + string(rune('1'+n)), Expiry: time.Now().Add(time.Hour)}, nil
	}
	s := st.Start("alice", MethodOIDC, Grant{Token: "t-0", Refresh: "r-1", Renew: renew, Expiry: time.Now()})
	later := func(d time.Duration) { st.now = func() time.Time { return time.Now().Add(d) } }

	if tok, err := s.Token(context.Background()); err != nil || tok != "t-0" {
		t.Fatalf("a renewal whose review failed changed the token: %q, %v", tok, err)
	}
	later(2 * time.Minute)
	_, _ = s.Token(context.Background())
	reviews.mu.Lock()
	reviews.down = false
	reviews.mu.Unlock()
	later(4 * time.Minute)
	if tok, err := s.Token(context.Background()); err != nil || tok != "t-r-3" {
		t.Fatalf("token %q, %v; want the renewal's", tok, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"r-1", "r-2", "r-3"}; strings.Join(used, ",") != strings.Join(want, ",") {
		t.Fatalf("renewed with %v; want each rotated refresh token once, %v", used, want)
	}
}

func TestSignOutRevokesAtTheIssuer(t *testing.T) {
	var mu sync.Mutex
	var revoked []string
	iss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": "http://" + r.Host, "authorization_endpoint": "http://" + r.Host + "/authorize",
				"token_endpoint": "http://" + r.Host + "/token", "revocation_endpoint": "http://" + r.Host + "/revoke",
			})
		case "/token":
			claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "a", "token_type": "Bearer", "refresh_token": "r-next",
				"id_token": "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s",
			})
		case "/revoke":
			_ = r.ParseForm()
			user, secret, _ := r.BasicAuth()
			mu.Lock()
			revoked = append(revoked, r.PostForm.Get("token")+" "+r.PostForm.Get("token_type_hint")+" "+user+":"+secret)
			mu.Unlock()
		}
	}))
	t.Cleanup(iss.Close)
	f, err := NewOIDC(iss.URL, FlowConfig{ClientID: "door", ClientSecret: "s3cret", RedirectURL: "https://door/auth/callback"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.renew(context.Background(), "r-first")
	if err != nil || g.Revoke == nil {
		t.Fatalf("renew = %+v, %v; want a grant that revokes", g, err)
	}
	keys, _ := NewKeys([]byte(strings.Repeat("k", 32)))
	st := NewStore(keys, names{}, time.Hour)
	s := st.Start("alice", MethodOIDC, g)
	st.End(s, SignedOut)
	s.Revoke(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(revoked) != 1 || revoked[0] != "r-next refresh_token door:s3cret" {
		t.Fatalf("revoked %v; want the session's refresh token, as the door's client", revoked)
	}
}
