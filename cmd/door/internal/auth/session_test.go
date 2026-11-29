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
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

type names map[string]string

func (n names) Review(_ context.Context, token string) (string, error) {
	if u, ok := n[token]; ok {
		return u, nil
	}
	return "", ErrRejected
}

func testStore(t *testing.T, maxAge time.Duration) (*Store, *Keys) {
	t.Helper()
	keys, err := NewKeys([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return NewStore(keys, names{"t-alice": "alice", "t-bob": "bob"}, maxAge), keys
}

// withCookie is a request carrying the cookie rec set.
func withCookie(rec *httptest.ResponseRecorder) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		r.AddCookie(c)
	}
	return r
}

func TestSessionCookie(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	s := st.Start("alice", MethodToken, Grant{Token: "t-alice"})
	rec := httptest.NewRecorder()
	st.SetCookie(rec, s)
	c := rec.Result().Cookies()[0]
	if c.Name != "__Host-deskube-door" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode ||
		c.Path != "/" || c.Domain != "" {
		t.Fatalf("cookie %+v: want __Host-, HttpOnly, Secure, SameSite=Strict, Path=/, no Domain", c)
	}
	if strings.Contains(c.Value, "t-alice") || strings.Contains(c.Value, base64.RawURLEncoding.EncodeToString([]byte("t-alice"))) {
		t.Fatal("the cookie shows its token")
	}
	got, why := st.FromRequest(withCookie(rec))
	if got != s || why != "" {
		t.Fatalf("FromRequest = %v, %q; want the session", got, why)
	}
}

func TestTamperedCookieOpensNothing(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	s := st.Start("alice", MethodToken, Grant{Token: "t-alice"})
	rec := httptest.NewRecorder()
	st.SetCookie(rec, s)
	c := rec.Result().Cookies()[0]
	raw := []byte(c.Value)
	raw[len(raw)-3] ^= 1
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: c.Name, Value: string(raw)})
	if got, _ := st.FromRequest(r); got != nil {
		t.Fatal("a tampered cookie opened a session")
	}
}

// A cookie sealed for one token opens no session another sign-in of
// the same person carried on: each sign-in seals a nonce of its own.
func TestCookieOfAnotherSignIn(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	s := st.Start("alice", MethodToken, Grant{Token: "t-alice"})
	rec := httptest.NewRecorder()
	st.SetCookie(rec, s)
	if !st.Extend(s, MethodToken, Grant{Token: "t-alice-2"}) {
		t.Fatal("Extend refused a live session")
	}
	if got, _ := st.FromRequest(withCookie(rec)); got != nil {
		t.Fatal("the cookie of an earlier sign-in opened the session")
	}
}

func TestSignOutEndsTheSession(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	var ended []Reason
	st.OnEnd(func(_ *Session, why Reason) { ended = append(ended, why) })
	s := st.Start("alice", MethodToken, Grant{Token: "t-alice"})
	rec := httptest.NewRecorder()
	st.SetCookie(rec, s)
	st.End(s, SignedOut)
	st.End(s, Expired)
	select {
	case <-s.Done():
	default:
		t.Fatal("Done is open after sign-out")
	}
	if got, why := st.FromRequest(withCookie(rec)); got != nil || why != SignedOut {
		t.Fatalf("after sign-out FromRequest = %v, %q; want none, signed-out", got, why)
	}
	if len(ended) != 1 || ended[0] != SignedOut {
		t.Fatalf("hooks ran %v; want once, signed-out", ended)
	}
	if _, err := s.Token(context.Background()); err == nil {
		t.Fatal("an ended session still gives its token")
	}
}

// Sessions live in memory: a door started again opens none, so a
// signed-out cookie never works again.
func TestRestartEndsEverySession(t *testing.T) {
	st, keys := testStore(t, time.Hour)
	s := st.Start("alice", MethodToken, Grant{Token: "t-alice"})
	rec := httptest.NewRecorder()
	st.SetCookie(rec, s)
	again := NewStore(keys, names{}, time.Hour)
	if got, why := again.FromRequest(withCookie(rec)); got != nil || why != Unknown {
		t.Fatalf("after a restart FromRequest = %v, %q; want none, restarted", got, why)
	}
}

func TestSessionExpires(t *testing.T) {
	st, _ := testStore(t, 50*time.Millisecond)
	s := st.Start("alice", MethodToken, Grant{Token: "t-alice"})
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the session outlived its max age")
	}
	if s.Ended() != Expired {
		t.Fatalf("ended %q; want expired", s.Ended())
	}
}

// A token that says when it ends ends its session then.
func TestPastedJWTEndsWithIt(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":` +
		strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10) + `}`))
	g := PastedGrant("e30." + payload + ".sig")
	st, _ := testStore(t, time.Hour)
	s := st.Start("alice", MethodToken, g)
	if left := time.Until(s.Expiry()); left > 2*time.Minute {
		t.Fatalf("session ends in %s; want with its token, in a minute", left)
	}
}

// Signing in again carries on the session, so its streams hold.
func TestExtendKeepsTheSession(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	s := st.Start("alice", MethodToken, Grant{Token: "t-alice", Expiry: time.Now().Add(time.Minute)})
	if !st.Extend(s, MethodToken, Grant{Token: "t-alice-2"}) {
		t.Fatal("Extend refused a live session")
	}
	if time.Until(s.Expiry()) < 30*time.Minute {
		t.Fatalf("the new sign-in did not move the expiry: %s", s.Expiry())
	}
	rec := httptest.NewRecorder()
	st.SetCookie(rec, s)
	if got, _ := st.FromRequest(withCookie(rec)); got != s {
		t.Fatal("the new cookie opens another session")
	}
	if tok, _ := s.Token(context.Background()); tok != "t-alice-2" {
		t.Fatalf("token %q; want the new one", tok)
	}
}

func TestCSRFIsPerSession(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	a := st.Start("alice", MethodToken, Grant{Token: "t-alice"})
	b := st.Start("bob", MethodToken, Grant{Token: "t-bob"})
	if !st.CheckCSRF(a, st.CSRF(a)) {
		t.Fatal("a session's own token is refused")
	}
	if st.CheckCSRF(a, st.CSRF(b)) || st.CheckCSRF(a, "") {
		t.Fatal("another session's token, or none, passed")
	}
}

func TestPreCSRF(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	rec := httptest.NewRecorder()
	v := st.PreCSRF(rec, httptest.NewRequest(http.MethodGet, "/signin", nil))
	r := withCookie(rec)
	if !st.CheckPreCSRF(r, v) {
		t.Fatal("the sign-in form's own token is refused")
	}
	if st.CheckPreCSRF(httptest.NewRequest(http.MethodPost, "/", nil), v) || st.CheckPreCSRF(r, v+"x") {
		t.Fatal("a token without its cookie, or another, passed")
	}
}

func TestRenewalNamesTheSamePerson(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	renew := func(_ context.Context, _ string) (Grant, error) {
		return Grant{Token: "t-bob", Expiry: time.Now().Add(time.Hour)}, nil
	}
	s := st.Start("alice", MethodOIDC, Grant{Token: "t-alice", Refresh: "r", Renew: renew, Expiry: time.Now()})
	if _, err := s.Token(context.Background()); err == nil {
		t.Fatal("a renewal that names bob kept alice's session")
	}
	if s.Ended() != Rejected {
		t.Fatalf("ended %q; want rejected", s.Ended())
	}
}

func TestSafeReturn(t *testing.T) {
	for in, want := range map[string]string{
		"/player/x":            "/player/x",
		"/player/x?a=1#b":      "/player/x?a=1#b",
		"":                     "/",
		"player":               "/",
		"https://evil.example": "/",
		"//evil.example":       "/",
		"/\\evil.example":      "/",
		// A browser drops tab, CR and LF: each is //evil.example to it.
		"/\t/evil.example":   "/",
		"/\r/evil.example":   "/",
		"/\n/evil.example":   "/",
		"\t//evil.example":   "/",
		"/\t\\evil.example":  "/",
		"/a\r\nb":            "/ab",
		"/a\x00b":            "/",
		"/a\x1fb":            "/",
		"/a\x7fb":            "/",
		"/a\\b":              "/",
		"/%09/evil.example":  "/%09/evil.example",
		"/:@evil.example":    "/:@evil.example",
		"/x/http://evil.com": "/x/http://evil.com",
	} {
		if got := SafeReturn(in); got != want {
			t.Errorf("SafeReturn(%q) = %q; want %q", in, got, want)
		}
	}
}
