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
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Method is how a session signed in.
type Method string

// Sign-in methods.
const (
	MethodToken Method = "token"
	MethodOAuth Method = "oauth"
	MethodOIDC  Method = "oidc"
)

// Reason is why a session ended, or why a request has none.
type Reason string

// Reasons.
const (
	SignedOut Reason = "signed-out"
	Expired   Reason = "expired"
	Rejected  Reason = "rejected"
	Replaced  Reason = "replaced"
	// Crowded is the oldest of too many sessions of one person.
	Crowded Reason = "crowded"
	// Unknown is a cookie whose session this process never held: the
	// door restarted since.
	Unknown Reason = "restarted"
)

// Words is what the sign-in page says of r.
func (r Reason) Words() string {
	switch r {
	case SignedOut:
		return "You signed out."
	case Expired:
		return "Your sign-in ended. Sign in again."
	case Rejected:
		return "The cluster no longer accepts your sign-in. Sign in again."
	case Replaced:
		return "Someone else signed in with this browser."
	case Crowded:
		return "You signed in too many times elsewhere, and this sign-in was the oldest. Sign in again."
	case Unknown:
		return "The door restarted, which ends every sign-in. Sign in again."
	}
	return ""
}

// ErrEnded is a session that ended: sign-out, expiry, or a token the
// cluster no longer accepts.
var ErrEnded = errors.New("the session ended")

// ErrGrantEnded is a renewal the issuer refused for good.
var ErrGrantEnded = errors.New("the issuer ended the grant")

// Grant is what a sign-in yields: the bearer the apiserver accepts, and
// how to renew it.
type Grant struct {
	Token string
	// Expiry is the token's, zero when the door cannot know it.
	Expiry  time.Time
	Refresh string
	// Renew trades Refresh for the next grant; nil when nothing renews.
	// Failing, it may still return the Refresh the issuer rotated to.
	Renew func(ctx context.Context, refresh string) (Grant, error)
	// Revoke asks the issuer to revoke the grant; nil when it cannot.
	Revoke func(ctx context.Context, g Grant) error
}

func (g Grant) renews() bool { return g.Renew != nil && g.Refresh != "" }

// Session is one sign-in. Every call the door makes for its person
// presents its token: the cluster's RBAC and admission decide.
type Session struct {
	// ID keys the session in memory; the cookie seals it. Never logged.
	ID     string
	User   string
	Issued time.Time

	store *Store
	mu    sync.Mutex
	// renewing serialises renewals: an issuer may take a refresh token once.
	renewing sync.Mutex
	method   Method
	grant    Grant
	// cookieSum is the hash of the nonce the cookie seals, new at each
	// sign-in: a cookie from another sign-in opens no session.
	cookieSum [32]byte
	nonce     string
	expiry    time.Time
	renewAt   time.Time
	// signIns counts the session's sign-ins: a renewal begun before the
	// last one renews a grant the session no longer holds.
	signIns uint64
	timer     *time.Timer
	done      chan struct{}
	reason    Reason
}

// Username is who the cluster says the session is.
func (s *Session) Username() string { return s.User }

// Method is how the session signed in last.
func (s *Session) Method() Method {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.method
}

// Expiry is when the session ends unless its person signs in again.
func (s *Session) Expiry() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.expiry
}

// Done is closed when the session ends.
func (s *Session) Done() <-chan struct{} { return s.done }

// Ended says why the session ended, empty while it lives.
func (s *Session) Ended() Reason {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// Token is the bearer to present for the session's person, renewed
// first when due. A renewal that fails for now keeps the current token
// while it lasts.
func (s *Session) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.reason != "" {
		s.mu.Unlock()
		return "", ErrEnded
	}
	due := s.grant.renews() && !s.store.now().Before(s.renewAt)
	s.mu.Unlock()
	if due {
		s.renew(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reason != "" {
		return "", ErrEnded
	}
	return s.grant.Token, nil
}

func (s *Session) renew(ctx context.Context) {
	s.renewing.Lock()
	defer s.renewing.Unlock()
	s.mu.Lock()
	g, began := s.grant, s.signIns
	due := g.renews() && !s.store.now().Before(s.renewAt) && s.reason == ""
	s.mu.Unlock()
	if !due {
		return
	}
	// Detached: a renewal the issuer completes and the caller abandons
	// would leave the session with a spent refresh token.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	next, err := g.Renew(rctx, g.Refresh)
	s.mu.Lock()
	signedInSince := s.signIns != began
	if !signedInSince && next.Refresh != "" && next.Refresh != g.Refresh && !errors.Is(err, ErrGrantEnded) {
		// Kept at once: an issuer that rotates its refresh tokens took
		// the old one back, and a review that fails below must not lose
		// the new one.
		s.grant.Refresh = next.Refresh
	}
	s.mu.Unlock()
	if signedInSince {
		// A new sign-in came while this renewed the grant before it: its
		// fresh grant stands, whatever this renewal says.
		return
	}
	if err == nil {
		// A renewal must name the same person: the cache of rights and
		// every check before it were for them.
		var user string
		user, err = s.store.reviewer.Review(rctx, next.Token)
		if err == nil && user != s.User {
			log.Printf("door: a renewal named another user; the session ends")
			s.store.End(s, Rejected)
			return
		}
	}
	switch {
	case errors.Is(err, ErrGrantEnded), errors.Is(err, ErrRejected):
		s.store.End(s, Expired)
		return
	case err != nil:
		log.Printf("door: renewing a session's token: %v", err)
		s.mu.Lock()
		s.renewAt = s.store.now().Add(time.Minute)
		s.mu.Unlock()
		return
	}
	if next.Renew == nil {
		next.Renew = g.Renew
	}
	if next.Revoke == nil {
		next.Revoke = g.Revoke
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signIns != began {
		return
	}
	if next.Refresh == "" {
		next.Refresh = s.grant.Refresh
	}
	s.grant = next
	s.renewAt = renewAt(s.store.now(), next.Expiry)
}

// Revoke asks the issuer to revoke the session's grant, where it can:
// on sign-out, so the token the door held dies with the session.
func (s *Session) Revoke(ctx context.Context) {
	s.mu.Lock()
	g := s.grant
	s.mu.Unlock()
	if g.Revoke == nil {
		return
	}
	if err := g.Revoke(ctx, g); err != nil {
		log.Printf("door: revoking a signed-out session's token: %v", err)
	}
}

// renewAt is three quarters into a token's life, so a renewal that
// cannot run has the last quarter to succeed in.
func renewAt(now, expiry time.Time) time.Time {
	if expiry.IsZero() {
		return now.Add(time.Hour)
	}
	return now.Add(expiry.Sub(now) * 3 / 4)
}

// Reviewer says who a token is.
type Reviewer interface {
	Review(ctx context.Context, token string) (string, error)
}

// Store holds the live sessions, in memory only: a restart ends them
// all, so a signed-out cookie never works again.
type Store struct {
	keys     *Keys
	reviewer Reviewer
	maxAge   time.Duration
	now      func() time.Time

	mu    sync.Mutex
	live  map[string]*Session
	ended map[string]tombstone
	hooks []func(*Session, Reason)
}

type tombstone struct {
	reason Reason
	at     time.Time
}

// tombstoneFor is how long the sign-in page can still say why a
// session ended; maxTombstones bounds what a sign-in loop can grow.
const (
	tombstoneFor  = time.Hour
	maxTombstones = 10_000
)

// NewStore keeps sessions for at most maxAge.
func NewStore(keys *Keys, reviewer Reviewer, maxAge time.Duration) *Store {
	return &Store{
		keys: keys, reviewer: reviewer, maxAge: maxAge, now: time.Now,
		live: map[string]*Session{}, ended: map[string]tombstone{},
	}
}

// OnEnd runs fn after each session ends.
func (st *Store) OnEnd(fn func(*Session, Reason)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.hooks = append(st.hooks, fn)
}

// Get returns the live session id names, nil when none.
func (st *Store) Get(id string) *Session {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.live[id]
}

// expiryOf is when a grant's session ends: at most maxAge, and with
// the token when nothing renews it.
func (st *Store) expiryOf(issued time.Time, g Grant) time.Time {
	end := issued.Add(st.maxAge)
	if !g.renews() && !g.Expiry.IsZero() && g.Expiry.Before(end) {
		end = g.Expiry
	}
	return end
}

// Start opens a session for user, whom the cluster named for g.Token.
func (st *Store) Start(user string, method Method, g Grant) *Session {
	now := st.now()
	s := &Session{
		ID: randomString(32), User: user, Issued: now,
		store: st, method: method, grant: g, done: make(chan struct{}),
	}
	s.nonce = randomString(32)
	s.cookieSum = sha256.Sum256([]byte(s.nonce))
	s.expiry = st.expiryOf(now, g)
	s.renewAt = renewAt(now, g.Expiry)
	st.mu.Lock()
	st.live[s.ID] = s
	var mine []*Session
	for _, o := range st.live {
		if o.User == user {
			mine = append(mine, o)
		}
	}
	st.mu.Unlock()
	// Under the lock End reads it with: a session that ends at once
	// would read it unset.
	s.mu.Lock()
	s.timer = time.AfterFunc(s.expiry.Sub(now), func() { st.End(s, Expired) })
	s.mu.Unlock()
	// A sign-in loop of one person cannot fill the door's memory.
	if len(mine) > maxSessionsPerUser {
		slices.SortFunc(mine, func(a, b *Session) int { return a.Issued.Compare(b.Issued) })
		for _, o := range mine[:len(mine)-maxSessionsPerUser] {
			st.End(o, Crowded)
		}
	}
	return s
}

// maxSessionsPerUser bounds one person's sessions, a browser each.
const maxSessionsPerUser = 10

// Extend carries a new sign-in of the same person into s: its streams
// and links hold on.
func (st *Store) Extend(s *Session, method Method, g Grant) bool {
	now := st.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reason != "" {
		return false
	}
	s.method, s.grant = method, g
	s.signIns++
	s.nonce = randomString(32)
	s.cookieSum = sha256.Sum256([]byte(s.nonce))
	s.expiry = st.expiryOf(now, g)
	s.renewAt = renewAt(now, g.Expiry)
	s.timer.Reset(s.expiry.Sub(now))
	return true
}

// End ends s for why, once.
func (st *Store) End(s *Session, why Reason) {
	st.mu.Lock()
	if st.live[s.ID] != s {
		st.mu.Unlock()
		return
	}
	delete(st.live, s.ID)
	now := st.now()
	if len(st.ended) >= maxTombstones {
		for id, t := range st.ended {
			if now.Sub(t.at) > tombstoneFor || len(st.ended) >= maxTombstones {
				delete(st.ended, id)
			}
		}
	}
	st.ended[s.ID] = tombstone{reason: why, at: now}
	hooks := append([]func(*Session, Reason){}, st.hooks...)
	st.mu.Unlock()

	s.mu.Lock()
	s.reason = why
	if s.timer != nil {
		s.timer.Stop()
	}
	close(s.done)
	s.mu.Unlock()
	for _, h := range hooks {
		h(s, why)
	}
}

// cookieName needs Secure and Path=/, and no Domain: no other host
// under the same site can set or shadow it.
const cookieName = "__Host-deskube-door"

const sessionPurpose = "session"

// SetCookie hands the browser s: its id and the nonce of its last
// sign-in, sealed. Not the token: an ID token heavy with groups passes
// a cookie's 4096 bytes, and a cookie taken would be a live bearer.
// The token stays in the door's memory, as the session does.
func (st *Store) SetCookie(w http.ResponseWriter, s *Session) {
	s.mu.Lock()
	nonce := s.nonce
	s.mu.Unlock()
	plain := make([]byte, 0, 96)
	plain = append(plain, s.ID...)
	plain = append(plain, 0)
	plain = binary.BigEndian.AppendUint64(plain, uint64(s.Issued.UnixNano()))
	plain = append(plain, nonce...)
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: st.keys.seal(sessionPurpose, plain), Path: "/",
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

// ClearCookie removes the session cookie.
func ClearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

// FromRequest returns the live session r's cookie names. Without one it
// says why: empty when the browser never signed in.
func (st *Store) FromRequest(r *http.Request) (*Session, Reason) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil, ""
	}
	plain, ok := st.keys.open(sessionPurpose, c.Value)
	if !ok {
		return nil, ""
	}
	id, rest, ok := cutByte(plain)
	if !ok || len(rest) < 8 {
		return nil, ""
	}
	nonce := rest[8:]
	st.mu.Lock()
	s := st.live[string(id)]
	t, wasEnded := st.ended[string(id)]
	st.mu.Unlock()
	if s == nil {
		if wasEnded {
			return nil, t.reason
		}
		return nil, Unknown
	}
	sum := sha256.Sum256(nonce)
	s.mu.Lock()
	match := hmac.Equal(sum[:], s.cookieSum[:])
	s.mu.Unlock()
	if !match {
		return nil, ""
	}
	return s, ""
}

func cutByte(b []byte) ([]byte, []byte, bool) {
	for i, c := range b {
		if c == 0 {
			return b[:i], b[i+1:], true
		}
	}
	return nil, nil, false
}

// HasCookie reports whether r carries a session or sign-in form cookie
// of the door's, before anything is opened or parsed.
func HasCookie(r *http.Request) bool {
	for _, name := range []string{cookieName, preCookie} {
		if _, err := r.Cookie(name); err == nil {
			return true
		}
	}
	return false
}

// CSRF is the token every form and API call of s carries.
func (st *Store) CSRF(s *Session) string { return st.keys.mac("csrf", s.ID) }

// CheckCSRF reports whether v is s's CSRF token.
func (st *Store) CheckCSRF(s *Session, v string) bool {
	return v != "" && hmac.Equal([]byte(v), []byte(st.CSRF(s)))
}

// preCookie carries the CSRF token of a browser not signed in yet: the
// sign-in form has no session to bind its token to.
const preCookie = "__Host-deskube-door-pre"

// PreCSRF returns the CSRF token of a browser not signed in, setting
// its cookie when it has none.
func (st *Store) PreCSRF(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(preCookie); err == nil && len(c.Value) >= 32 {
		return st.keys.mac("pre", c.Value)
	}
	v := randomString(32)
	http.SetCookie(w, &http.Cookie{
		Name: preCookie, Value: v, Path: "/",
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
	return st.keys.mac("pre", v)
}

// CheckPreCSRF reports whether v is the CSRF token of r's browser.
func (st *Store) CheckPreCSRF(r *http.Request, v string) bool {
	c, err := r.Cookie(preCookie)
	if err != nil || len(c.Value) < 32 || v == "" {
		return false
	}
	return hmac.Equal([]byte(v), []byte(st.keys.mac("pre", c.Value)))
}
