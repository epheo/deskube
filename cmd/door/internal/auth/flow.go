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
	"crypto/hmac"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// Flow is an authorization code flow: OpenShift's OAuth server, whose
// access token the apiserver takes, or an OIDC issuer the apiserver
// trusts, whose ID token it takes. Only how the token is had differs:
// both ride a SelfSubjectReview and the same session.
type Flow struct {
	// Key names the flow in its URLs.
	Key string
	// Label is the sign-in button.
	Label string

	conf     oauth2.Config
	idToken  bool
	client   *http.Client
	discover func(ctx context.Context) (oauth2.Endpoint, string, error)

	mu       sync.Mutex
	endpoint *oauth2.Endpoint
	// revocation is the issuer's RFC 7009 endpoint, empty when it names
	// none, as OpenShift's OAuth server does not.
	revocation string
}

// FlowConfig is the client the door is registered as.
type FlowConfig struct {
	ClientID     string
	ClientSecret string
	// RedirectURL is the door's public URL and /auth/callback, as
	// registered.
	RedirectURL string
	Scopes      []string
	Label       string
	// CAFile trusts the endpoints' signer when it is not in the system
	// pool, as for OpenShift's oauth route.
	CAFile string
}

// metaDocument is the part of RFC 8414 and OIDC discovery the door reads.
type metaDocument struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	RevocationEndpoint    string `json:"revocation_endpoint"`
}

// Fetch reads a well-known document: the apiserver serves OpenShift's.
type Fetch func(ctx context.Context) ([]byte, error)

// NewOAuth is the code flow of the OAuth server the apiserver names in
// /.well-known/oauth-authorization-server, read through fetch.
func NewOAuth(cfg FlowConfig, fetch Fetch) (*Flow, error) {
	client, err := httpClient(cfg.CAFile)
	if err != nil {
		return nil, err
	}
	// osin takes no client without client authentication: a public
	// OAuthClient presents its empty secret, as oc does.
	f := &Flow{Key: "oauth", Label: cfg.Label, client: client, conf: oauthConfig(cfg, oauth2.AuthStyleInHeader)}
	// A narrower token would see narrower rules: the page would hide
	// what its person holds, and acts the apiserver lets them do fail.
	if !contains(f.conf.Scopes, "user:full") {
		f.conf.Scopes = append(f.conf.Scopes, "user:full")
	}
	f.discover = func(ctx context.Context) (oauth2.Endpoint, string, error) {
		raw, err := fetch(ctx)
		if err != nil {
			return oauth2.Endpoint{}, "", err
		}
		return endpointOf(raw, "")
	}
	return f, nil
}

// NewOIDC is the code flow of issuer, whose ID token the apiserver
// trusts: its AuthenticationConfiguration checks the audience is this
// client.
func NewOIDC(issuer string, cfg FlowConfig) (*Flow, error) {
	client, err := httpClient(cfg.CAFile)
	if err != nil {
		return nil, err
	}
	// A public client sends client_id alone, RFC 6749 2.3.1: an issuer
	// may refuse an empty secret.
	conf := oauthConfig(cfg, oauth2.AuthStyleInParams)
	if !contains(conf.Scopes, "openid") {
		conf.Scopes = append([]string{"openid"}, conf.Scopes...)
	}
	f := &Flow{Key: "oidc", Label: cfg.Label, client: client, conf: conf, idToken: true}
	f.discover = func(ctx context.Context) (oauth2.Endpoint, string, error) {
		u := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return oauth2.Endpoint{}, "", err
		}
		resp, err := client.Do(req)
		if err != nil {
			return oauth2.Endpoint{}, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return oauth2.Endpoint{}, "", fmt.Errorf("oidc discovery answered %s", resp.Status)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return oauth2.Endpoint{}, "", err
		}
		// The apiserver matches iss exactly: a mismatch would fail every
		// sign-in after the redirect.
		return endpointOf(raw, issuer)
	}
	return f, nil
}

func oauthConfig(cfg FlowConfig, public oauth2.AuthStyle) oauth2.Config {
	// Never autodetected: a failed attempt retried in the other style
	// presents a single-use code or refresh token twice.
	style := oauth2.AuthStyleInHeader
	if cfg.ClientSecret == "" {
		style = public
	}
	return oauth2.Config{
		ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, RedirectURL: cfg.RedirectURL,
		Scopes: cfg.Scopes, Endpoint: oauth2.Endpoint{AuthStyle: style},
	}
}

func endpointOf(raw []byte, issuer string) (oauth2.Endpoint, string, error) {
	var m metaDocument
	if err := json.Unmarshal(raw, &m); err != nil {
		return oauth2.Endpoint{}, "", fmt.Errorf("discovery: %w", err)
	}
	if issuer != "" && m.Issuer != issuer {
		return oauth2.Endpoint{}, "", fmt.Errorf("the issuer names itself %q, configured %q", m.Issuer, issuer)
	}
	if m.AuthorizationEndpoint == "" || m.TokenEndpoint == "" {
		return oauth2.Endpoint{}, "", errors.New("discovery names no endpoints")
	}
	return oauth2.Endpoint{AuthURL: m.AuthorizationEndpoint, TokenURL: m.TokenEndpoint}, m.RevocationEndpoint, nil
}

func httpClient(caFile string) (*http.Client, error) {
	if caFile == "" {
		return &http.Client{Timeout: 15 * time.Second}, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no certificate", caFile)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport, Timeout: 15 * time.Second}, nil
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// config is the flow's client with its endpoints, discovered once.
func (f *Flow) config(ctx context.Context) (*oauth2.Config, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.endpoint == nil {
		ep, revocation, err := f.discover(ctx)
		if err != nil {
			return nil, err
		}
		ep.AuthStyle = f.conf.Endpoint.AuthStyle
		f.endpoint, f.revocation = &ep, revocation
	}
	conf := f.conf
	conf.Endpoint = *f.endpoint
	return &conf, nil
}

// statePrefix starts each sign-in's cookie, named by its state: tabs
// signing in at once keep their own.
const statePrefix = "__Host-deskube-door-state-"

// Start is the redirect to the issuer. ret is the page the callback
// lands on; popup, a window that closes once signed in. session is the
// browser's session, if any: the callback comes back cross-site,
// without the SameSite=Strict cookie, and carries the new sign-in into
// it through the state.
func (f *Flow) Start(w http.ResponseWriter, r *http.Request, keys *Keys, ret string, popup bool, session string) error {
	conf, err := f.config(r.Context())
	if err != nil {
		return err
	}
	state, nonce, verifier := randomString(24), randomString(24), oauth2.GenerateVerifier()
	p := "0"
	if popup {
		p = "1"
	}
	value := strings.Join([]string{f.Key, state, verifier, nonce, p, session, SafeReturn(ret)}, "\n")
	http.SetCookie(w, &http.Cookie{
		Name: statePrefix + state, Value: keys.seal("state", []byte(value)), Path: "/",
		// Lax: it rides the issuer's top-level redirect back.
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: 300,
	})
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier)}
	if f.idToken {
		opts = append(opts, oauth2.SetAuthURLParam("nonce", nonce))
	}
	http.Redirect(w, r, conf.AuthCodeURL(state, opts...), http.StatusFound)
	return nil
}

// Callback is a sign-in back from its issuer, before the flow it
// belongs to is known.
type Callback struct {
	Flow     string
	state    string
	verifier string
	nonce    string
	Popup    bool
	// Session is the session the sign-in started from.
	Session string
	Return  string
}

// ReadCallback opens the state cookie of r's sign-in and clears it.
func ReadCallback(w http.ResponseWriter, r *http.Request, keys *Keys) (*Callback, error) {
	state := r.URL.Query().Get("state")
	if state == "" {
		return nil, errors.New("no state")
	}
	c, err := r.Cookie(statePrefix + state)
	if err != nil {
		return nil, errors.New("no sign-in under way in this browser")
	}
	http.SetCookie(w, &http.Cookie{
		Name: c.Name, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	raw, ok := keys.open("state", c.Value)
	parts := strings.Split(string(raw), "\n")
	if !ok || len(parts) != 7 || !hmac.Equal([]byte(parts[1]), []byte(state)) {
		return nil, errors.New("the sign-in state does not match")
	}
	return &Callback{
		Flow: parts[0], state: parts[1], verifier: parts[2], nonce: parts[3],
		Popup: parts[4] == "1", Session: parts[5], Return: SafeReturn(parts[6]),
	}, nil
}

// Finish trades the callback's code for the person's grant.
func (f *Flow) Finish(ctx context.Context, r *http.Request, cb *Callback) (Grant, error) {
	if e := r.URL.Query().Get("error"); e != "" {
		return Grant{}, fmt.Errorf("the issuer answered %s", e)
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		return Grant{}, errors.New("no code")
	}
	conf, err := f.config(ctx)
	if err != nil {
		return Grant{}, err
	}
	tok, err := conf.Exchange(context.WithValue(ctx, oauth2.HTTPClient, f.client), code,
		oauth2.VerifierOption(cb.verifier))
	if err != nil {
		return Grant{}, err
	}
	g, err := f.grantOf(tok)
	if err != nil {
		return Grant{}, err
	}
	if f.idToken {
		c, _ := readJWT(g.Token)
		if !hmac.Equal([]byte(c.Nonce), []byte(cb.nonce)) {
			return Grant{}, errors.New("the ID token's nonce does not match")
		}
	}
	return g, nil
}

func (f *Flow) grantOf(tok *oauth2.Token) (Grant, error) {
	g := Grant{Token: tok.AccessToken, Expiry: tok.Expiry, Refresh: tok.RefreshToken}
	if f.idToken {
		id, _ := tok.Extra("id_token").(string)
		if id == "" {
			return Grant{}, errors.New("no id_token in the token response")
		}
		c, _ := readJWT(id)
		g.Token, g.Expiry = id, time.Unix(c.Exp, 0)
	}
	if g.Token == "" {
		return Grant{}, errors.New("no token in the token response")
	}
	if g.Refresh != "" {
		g.Renew = f.renew
	}
	f.mu.Lock()
	if f.revocation != "" {
		g.Revoke = f.revoke
	}
	f.mu.Unlock()
	return g, nil
}

// revoke asks the issuer to revoke g's refresh token, RFC 7009, or its
// access token when it has none: an ID token cannot be revoked.
func (f *Flow) revoke(ctx context.Context, g Grant) error {
	token, hint := g.Refresh, "refresh_token"
	if token == "" && !f.idToken {
		token, hint = g.Token, "access_token"
	}
	f.mu.Lock()
	endpoint := f.revocation
	f.mu.Unlock()
	if token == "" || endpoint == "" {
		return nil
	}
	form := url.Values{"token": {token}, "token_type_hint": {hint}}
	basic := f.conf.Endpoint.AuthStyle == oauth2.AuthStyleInHeader
	if !basic {
		form.Set("client_id", f.conf.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basic {
		req.SetBasicAuth(url.QueryEscape(f.conf.ClientID), url.QueryEscape(f.conf.ClientSecret))
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("revocation answered %s", resp.Status)
	}
	return nil
}

func (f *Flow) renew(ctx context.Context, refresh string) (Grant, error) {
	conf, err := f.config(ctx)
	if err != nil {
		return Grant{}, err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, f.client)
	tok, err := conf.TokenSource(ctx, &oauth2.Token{RefreshToken: refresh}).Token()
	if err != nil {
		var rerr *oauth2.RetrieveError
		if errors.As(err, &rerr) && (rerr.ErrorCode == "invalid_grant" || rerr.ErrorCode == "invalid_client" ||
			rerr.ErrorCode == "unauthorized_client") {
			return Grant{}, fmt.Errorf("%w: %s", ErrGrantEnded, rerr.ErrorCode)
		}
		return Grant{}, err
	}
	g, err := f.grantOf(tok)
	if err != nil {
		// The issuer may have rotated the refresh token, and taken the
		// old one back: the session keeps the new one to retry with.
		return Grant{Refresh: tok.RefreshToken}, err
	}
	return g, nil
}

// SafeReturn keeps a return path on the door: a path, never a scheme
// or another host. A browser's URL parser drops tab, CR and LF before
// it reads a URL, so they go first: /<tab>/evil.example is
// //evil.example to it. Backslash reads as slash, and other control
// bytes are refused.
func SafeReturn(p string) string {
	p = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, p)
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "/"
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "/"
	}
	return p
}
