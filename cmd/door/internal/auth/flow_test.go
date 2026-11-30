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
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

const redirectURI = "https://door/auth/callback"

// osinVerifier is osin's pkceMatcher.
var osinVerifier = regexp.MustCompile("^[a-zA-Z0-9~._-]{43,128}$")

// tokenIssuer plays an issuer's token and revocation endpoints. With
// osin set it reads the client as OpenShift's oauth-server does: osin's
// getClientAuth and getClient, AllowClientSecretInParams and
// ErrorStatusCode 400 as its defaults.go sets them, and the secret
// compared as its clientWrapper does. Else it takes a public client as
// RFC 6749 2.3.1 has it: client_id alone, no client authentication.
type tokenIssuer struct {
	*httptest.Server
	osin bool
	// secret is the client's, empty for a public one.
	secret string

	mu      sync.Mutex
	codes   map[string]authorization
	refresh map[string]bool
	issued  int
	// sent is how each request presented the client.
	sent []string
}

type authorization struct{ challenge, nonce string }

func newTokenIssuer(t *testing.T, osin bool, secret string) *tokenIssuer {
	i := &tokenIssuer{osin: osin, secret: secret, codes: map[string]authorization{}, refresh: map[string]bool{}}
	i.Server = httptest.NewServer(http.HandlerFunc(i.serve))
	t.Cleanup(i.Close)
	return i
}

// discovery names a revocation endpoint, which OpenShift's does not:
// one that did would take the client as its token endpoint does.
func (i *tokenIssuer) discovery() []byte {
	raw, _ := json.Marshal(map[string]string{
		"issuer": i.URL, "authorization_endpoint": i.URL + "/authorize",
		"token_endpoint": i.URL + "/token", "revocation_endpoint": i.URL + "/revoke",
	})
	return raw
}

func (i *tokenIssuer) fetch(context.Context) ([]byte, error) { return i.discovery(), nil }

func (i *tokenIssuer) authorize(code, challenge, nonce string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.codes[code] = authorization{challenge: challenge, nonce: nonce}
}

func (i *tokenIssuer) presented() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.sent...)
}

func (i *tokenIssuer) record(how string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.sent = append(i.sent, how)
}

func refuse(w http.ResponseWriter, status int, id string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": id})
}

func (i *tokenIssuer) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		_, _ = w.Write(i.discovery())
		return
	case "/token", "/revoke":
	default:
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		refuse(w, http.StatusBadRequest, "invalid_request")
		return
	}
	client := i.publicClient
	if i.osin {
		client = i.osinClient
	}
	if !client(w, r) || r.URL.Path == "/revoke" {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		code := r.PostForm.Get("code")
		a, ok := i.codes[code]
		delete(i.codes, code)
		verifier := r.PostForm.Get("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		switch {
		case !ok:
			refuse(w, http.StatusBadRequest, "invalid_grant")
		case r.PostForm.Get("redirect_uri") != redirectURI, !osinVerifier.MatchString(verifier):
			refuse(w, http.StatusBadRequest, "invalid_request")
		case base64.RawURLEncoding.EncodeToString(sum[:]) != a.challenge:
			refuse(w, http.StatusBadRequest, "invalid_grant")
		default:
			i.grant(w, a.nonce)
		}
	case "refresh_token":
		refresh := r.PostForm.Get("refresh_token")
		if !i.refresh[refresh] {
			refuse(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		delete(i.refresh, refresh)
		i.grant(w, "")
	default:
		refuse(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

func (i *tokenIssuer) grant(w http.ResponseWriter, nonce string) {
	i.issued++
	refresh := fmt.Sprintf("r-%d", i.issued)
	i.refresh[refresh] = true
	claims, _ := json.Marshal(map[string]any{"nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": fmt.Sprintf("a-%d", i.issued), "token_type": "Bearer", "expires_in": 3600,
		"refresh_token": refresh, "id_token": "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s",
	})
}

// osinClient is osin's getClientAuth, params allowed, then getClient.
func (i *tokenIssuer) osinClient(w http.ResponseWriter, r *http.Request) bool {
	var id, secret, how string
	if _, has := r.Form["client_secret"]; has && r.FormValue("client_id") != "" {
		id, secret, how = r.FormValue("client_id"), r.FormValue("client_secret"), "param"
	} else {
		h := r.Header.Get("Authorization")
		if h == "" {
			i.record("none")
			refuse(w, http.StatusBadRequest, "invalid_request")
			return false
		}
		var err error
		if id, secret, err = osinBasic(h); err != nil {
			i.record("malformed")
			refuse(w, http.StatusBadRequest, "invalid_request")
			return false
		}
		how = "basic"
	}
	i.record(how + " " + id + ":" + secret)
	if id != "door" || subtle.ConstantTimeCompare([]byte(i.secret), []byte(secret)) != 1 {
		refuse(w, http.StatusBadRequest, "unauthorized_client")
		return false
	}
	return true
}

// osinBasic is osin's CheckBasicAuth.
func osinBasic(h string) (string, string, error) {
	s := strings.SplitN(h, " ", 2)
	if len(s) != 2 || s[0] != "Basic" {
		return "", "", errors.New("invalid authorization header")
	}
	b, err := base64.StdEncoding.DecodeString(s[1])
	if err != nil {
		return "", "", err
	}
	pair := strings.SplitN(string(b), ":", 2)
	if len(pair) != 2 {
		return "", "", errors.New("invalid authorization message")
	}
	id, err := url.QueryUnescape(pair[0])
	if err != nil {
		return "", "", err
	}
	secret, err := url.QueryUnescape(pair[1])
	return id, secret, err
}

func (i *tokenIssuer) publicClient(w http.ResponseWriter, r *http.Request) bool {
	_, field := r.PostForm["client_secret"]
	header := r.Header.Get("Authorization") != ""
	i.record(fmt.Sprintf("client_id=%s client_secret=%t authorization=%t", r.PostForm.Get("client_id"), field, header))
	if field || header || r.PostForm.Get("client_id") != "door" {
		refuse(w, http.StatusUnauthorized, "invalid_client")
		return false
	}
	return true
}

// signIn runs f's code flow at i, the state cookie carried back as a
// browser would.
func signIn(t *testing.T, i *tokenIssuer, f *Flow) (Grant, error) {
	t.Helper()
	keys, err := NewKeys([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := f.Start(rec, httptest.NewRequest(http.MethodGet, "/auth/"+f.Key+"/start", nil), keys, "/", false, ""); err != nil {
		t.Fatal(err)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("no PKCE in %s", loc)
	}
	i.authorize("c", q.Get("code_challenge"), q.Get("nonce"))
	back := httptest.NewRequest(http.MethodGet, "/auth/callback?code=c&state="+url.QueryEscape(q.Get("state")), nil)
	for _, c := range rec.Result().Cookies() {
		back.AddCookie(c)
	}
	cb, err := ReadCallback(httptest.NewRecorder(), back, keys)
	if err != nil {
		t.Fatal(err)
	}
	return f.Finish(context.Background(), back, cb)
}

// A public OAuthClient on OpenShift: osin answered client_id alone 400
// invalid_request, "Client authentication not sent", at every sign-in.
// oc's own public client presents an empty secret in Basic.
func TestOAuthPublicClientPresentsAnEmptySecret(t *testing.T) {
	i := newTokenIssuer(t, true, "")
	res, err := http.PostForm(i.URL+"/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {"c"}, "client_id": {"door"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var e struct{ Error string }
	_ = json.NewDecoder(res.Body).Decode(&e)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest || e.Error != "invalid_request" {
		t.Fatalf("client_id alone answered %s %q; osin answers 400 invalid_request", res.Status, e.Error)
	}

	f, err := NewOAuth(FlowConfig{ClientID: "door", RedirectURL: redirectURI}, i.fetch)
	if err != nil {
		t.Fatal(err)
	}
	g, err := signIn(t, i, f)
	if err != nil || g.Token != "a-1" {
		t.Fatalf("sign-in = %q, %v; want the access token", g.Token, err)
	}
	next, err := g.Renew(context.Background(), g.Refresh)
	if err != nil || next.Token != "a-2" {
		t.Fatalf("renewal = %q, %v; want the next access token", next.Token, err)
	}
	if next.Revoke == nil {
		t.Fatal("a grant of an issuer naming a revocation endpoint does not revoke")
	}
	if err := next.Revoke(context.Background(), next); err != nil {
		t.Fatalf("revocation: %v", err)
	}
	if got, want := i.presented(), []string{"none", "basic door:", "basic door:", "basic door:"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the client presented itself as %q; want an empty secret in Basic each time, %q", got, want)
	}
}

// A confidential OAuthClient keeps its secret in the Basic header, and
// a secret that does not match it signs nobody in.
func TestOAuthClientWithASecret(t *testing.T) {
	i := newTokenIssuer(t, true, "s3cret")
	signInAs := func(secret string) error {
		f, err := NewOAuth(FlowConfig{ClientID: "door", ClientSecret: secret, RedirectURL: redirectURI}, i.fetch)
		if err != nil {
			t.Fatal(err)
		}
		_, err = signIn(t, i, f)
		return err
	}
	if err := signInAs("s3cret"); err != nil {
		t.Fatalf("sign-in with the client's secret: %v", err)
	}
	for _, wrong := range []string{"other", ""} {
		var rerr *oauth2.RetrieveError
		if err := signInAs(wrong); !errors.As(err, &rerr) || rerr.ErrorCode != "unauthorized_client" {
			t.Fatalf("sign-in with secret %q: %v; want unauthorized_client", wrong, err)
		}
	}
	if got, want := i.presented(), []string{"basic door:s3cret", "basic door:other", "basic door:"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the client presented itself as %q; want %q", got, want)
	}
}

// An OIDC public client sends client_id alone, RFC 6749 2.3.1: a Basic
// header or a client_secret field is authentication it does not have.
func TestOIDCPublicClientSendsNoClientAuthentication(t *testing.T) {
	i := newTokenIssuer(t, false, "")
	f, err := NewOIDC(i.URL, FlowConfig{ClientID: "door", RedirectURL: redirectURI})
	if err != nil {
		t.Fatal(err)
	}
	g, err := signIn(t, i, f)
	if err != nil {
		t.Fatalf("sign-in: %v", err)
	}
	next, err := g.Renew(context.Background(), g.Refresh)
	if err != nil {
		t.Fatalf("renewal: %v", err)
	}
	if err := next.Revoke(context.Background(), next); err != nil {
		t.Fatalf("revocation: %v", err)
	}
	alone := "client_id=door client_secret=false authorization=false"
	if got := i.presented(); len(got) != 3 || got[0] != alone || got[1] != alone || got[2] != alone {
		t.Fatalf("the client presented itself as %q; want %q each time", got, alone)
	}
}
