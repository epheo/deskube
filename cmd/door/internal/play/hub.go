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

package play

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// Bridge reaches the web bridge beside a desktop: where it listens, and
// its pairing with the desktop's Sunshine, which the door asks for from
// its own pod. The operator runs the bridge.
type Bridge interface {
	// Target is the bridge's base URL, or ErrNoBridge. The browser
	// reaches it under /play/<capability>/: its page must use relative
	// URLs.
	Target(ctx context.Context, v *vdiv1alpha1.VdiInstance) (*url.URL, error)
	// Paired reports whether the bridge's client is paired.
	Paired(ctx context.Context, v *vdiv1alpha1.VdiInstance) (bool, error)
	// BeginPairing asks the bridge to pair, and returns the PIN Sunshine
	// waits for; the pairing completes once the operator approves it.
	BeginPairing(ctx context.Context, v *vdiv1alpha1.VdiInstance) (string, error)
	// Entry is the bridge's page that plays the desktop, relative to
	// Target, once paired.
	Entry(ctx context.Context, v *vdiv1alpha1.VdiInstance) (string, error)
	// CloseApp closes the app Sunshine runs, ending every stream of the
	// desktop: the next stream launches it again.
	CloseApp(ctx context.Context, v *vdiv1alpha1.VdiInstance) error
}

// ErrNoBridge is a desktop with no web bridge to play through.
var ErrNoBridge = errors.New("browser play is not set up for this desktop")

// ErrBridgeAway is a bridge that does not answer, for now.
var ErrBridgeAway = errors.New("the desktop's bridge does not answer yet")

func bridgeErr(key types.NamespacedName, err error) error {
	if errors.Is(err, ErrNoBridge) {
		return err
	}
	log.Printf("door: bridge of %s: %v", key, err)
	return ErrBridgeAway
}

// NoBridge is the door without bridges: nothing opens.
type NoBridge struct{}

// Target says there is none.
func (NoBridge) Target(context.Context, *vdiv1alpha1.VdiInstance) (*url.URL, error) {
	return nil, ErrNoBridge
}

// Paired says there is none.
func (NoBridge) Paired(context.Context, *vdiv1alpha1.VdiInstance) (bool, error) {
	return false, ErrNoBridge
}

// BeginPairing says there is none.
func (NoBridge) BeginPairing(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "", ErrNoBridge
}

// Entry says there is none.
func (NoBridge) Entry(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "", ErrNoBridge
}

// CloseApp says there is none.
func (NoBridge) CloseApp(context.Context, *vdiv1alpha1.VdiInstance) error {
	return ErrNoBridge
}

// Desktops is what the hub reads of a person's desktops.
type Desktops interface {
	// Desktop is the caller's desktop after the get as them.
	Desktop(ctx context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error)
	// DesktopNow is Desktop, never on a cached right.
	DesktopNow(ctx context.Context, c desks.Caller, ns, name string) (*vdiv1alpha1.VdiInstance, error)
	RequestPairing(ctx context.Context, c desks.Caller, ns, name, pin string) (string, error)
	Cached(ctx context.Context, ns, name string) (*vdiv1alpha1.VdiInstance, bool)
}

// Grant states.
const (
	StatePairing = "pairing"
	StateReady   = "ready"
	StateEnded   = "ended"
)

// Why a stream ended, as the player says it.
const (
	whyLapsed    = "The link to this desktop ran out. Open it again."
	whyDenied    = "You may no longer use this desktop."
	whyMoved     = "This desktop is no longer yours."
	whyDeleted   = "This desktop was deleted."
	whyUnchecked = "The door could not check your access to this desktop. Open it again."
	whyLeft      = "You left the desktop."
	whyPairSlow  = "Pairing with the desktop took too long. Open it again."
	whyPairStart = "The desktop's player does not answer yet. Open it again."
	whyCrowded   = "You opened too many desktops at once: this one closed."
	// WhyUnserved ends the links of a namespace the door no longer serves.
	WhyUnserved = "This door no longer serves this desktop."
)

// Bounds per person and per pass: one person's links, streams or
// re-checks cannot crowd out everyone else's.
const (
	maxGrantsPerUser  = 8
	maxStreamsPerUser = 4
	rechecksAtOnce    = 16
)

// sessionHash names a session in a link: the link lands in proxies'
// access logs, and the session id keys the door's memory.
func sessionHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Config sets a hub up.
type Config struct {
	Key      []byte
	Store    *auth.Store
	Desktops Desktops
	Bridge   Bridge
	// Clipboard is none when nil: no copy and paste.
	Clipboard Clipboard
	// TTL is how long a link holds without the player page asking to
	// keep it.
	TTL time.Duration
	// Ceiling bounds a link however long it is kept.
	Ceiling time.Duration
	// Recheck is how often a link's person is asked again whether they
	// may get the desktop.
	Recheck time.Duration
	// PairTimeout bounds a pairing.
	PairTimeout time.Duration
}

// Hub holds the live links and the streams they carry.
type Hub struct {
	cfg Config
	now func() time.Time

	mu      sync.Mutex
	grants  map[string]*grant
	pairing map[types.NamespacedName]*refLock
}

// refLock is a lock its users count, so the map holding it shrinks.
type refLock struct {
	sync.Mutex
	users int
}

type grant struct {
	cap   Capability
	token string
	// entry is the bridge's page, once paired.
	entry string
	sess  *auth.Session
	// ctx ends with the grant: every request and stream it carries runs
	// under it.
	ctx    context.Context
	cancel context.CancelFunc

	state    string
	reason   string
	deadline time.Time
	lastOK   time.Time
	endedAt  time.Time
	opened   time.Time
	streams  int
	// sockets counts its WebSockets: one at a time, so a link copied out
	// of the page cannot open a second stream beside its person's.
	sockets int
}

func (g *grant) key() types.NamespacedName {
	return types.NamespacedName{Namespace: g.cap.Namespace, Name: g.cap.Desktop}
}

// NewHub builds a hub and ends the links of each session that ends.
func NewHub(cfg Config) *Hub {
	h := &Hub{cfg: cfg, now: time.Now, grants: map[string]*grant{}, pairing: map[types.NamespacedName]*refLock{}}
	cfg.Store.OnEnd(func(s *auth.Session, why auth.Reason) {
		h.endWhere(func(g *grant) bool { return g.sess == s }, sessionWords(why))
	})
	return h
}

func sessionWords(why auth.Reason) string {
	if why == auth.SignedOut {
		return "You signed out."
	}
	return why.Words()
}

// Status is what the player page shows of a link.
type Status struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Src is the frame's address, once ready.
	Src        string    `json:"src,omitempty"`
	Desktop    string    `json:"desktop"`
	Namespace  string    `json:"namespace"`
	Streams    int       `json:"streams"`
	SignInEnds time.Time `json:"signInEnds"`
	// Age is how long ago the link opened, in seconds: how long its
	// pairing has taken so far.
	Age int64 `json:"age"`
}

// ErrNoGrant is a link id of no live link of the caller's.
var ErrNoGrant = errors.New("no such desktop link of yours")

// Open makes a link to the caller's desktop ns/name, and pairs the
// desktop's bridge first when it is not.
func (h *Hub) Open(ctx context.Context, s *auth.Session, ns, name string) (string, error) {
	v, err := h.cfg.Desktops.Desktop(ctx, s, ns, name)
	if err != nil {
		return "", err
	}
	if v.Status.Phase != vdiv1alpha1.PhaseReady {
		return "", desks.ErrHeld{Why: "Only a Ready desktop opens."}
	}
	key := types.NamespacedName{Namespace: ns, Name: name}
	if _, err := h.cfg.Bridge.Target(ctx, v); err != nil {
		return "", bridgeErr(key, err)
	}
	paired, err := h.cfg.Bridge.Paired(ctx, v)
	if err != nil {
		return "", bridgeErr(key, err)
	}
	var entry string
	if paired {
		if entry, err = h.cfg.Bridge.Entry(ctx, v); err != nil {
			return "", bridgeErr(key, err)
		}
	}
	now := h.now()
	c := Capability{
		ID: randomID(), Session: sessionHash(s.ID), User: s.User, Namespace: ns, Desktop: name, UID: v.UID,
		Expiry: now.Add(h.cfg.Ceiling).Unix(),
	}
	gctx, cancel := context.WithCancel(context.Background())
	g := &grant{
		cap: c, token: Sign(h.cfg.Key, c), entry: entry, sess: s, ctx: gctx, cancel: cancel,
		state: StateReady, deadline: now.Add(h.cfg.TTL), lastOK: now, opened: now,
	}
	if !paired {
		g.state = StatePairing
	}
	h.mu.Lock()
	h.grants[c.ID] = g
	h.crowdLocked(s.User)
	h.mu.Unlock()
	if !paired {
		go h.pair(g, v)
	}
	return c.ID, nil
}

func (h *Hub) pair(g *grant, v *vdiv1alpha1.VdiInstance) {
	ctx, cancel := context.WithTimeout(g.ctx, h.cfg.PairTimeout)
	defer cancel()
	// One pairing per desktop at a time: a newer request supersedes an
	// older one, which would fail.
	h.mu.Lock()
	lock := h.pairing[g.key()]
	if lock == nil {
		lock = &refLock{}
		h.pairing[g.key()] = lock
	}
	lock.users++
	h.mu.Unlock()
	lock.Lock()
	defer func() {
		lock.Unlock()
		h.mu.Lock()
		if lock.users--; lock.users == 0 {
			delete(h.pairing, g.key())
		}
		h.mu.Unlock()
	}()

	if ok, err := h.cfg.Bridge.Paired(ctx, v); err == nil && ok {
		h.ready(ctx, g, v)
		return
	}
	pin, err := h.cfg.Bridge.BeginPairing(ctx, v)
	if err != nil {
		log.Printf("door: begin pairing %s: %v", g.key(), err)
		h.end(g, whyPairStart)
		return
	}
	request, err := h.cfg.Desktops.RequestPairing(ctx, g.sess, g.cap.Namespace, g.cap.Desktop, pin)
	if err != nil {
		h.end(g, "Pairing was refused: "+err.Error())
		return
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				h.end(g, whyPairSlow)
			}
			return
		case <-tick.C:
		}
		if ok, err := h.cfg.Bridge.Paired(ctx, v); err == nil && ok {
			h.ready(ctx, g, v)
			return
		}
		cur, ok := h.cfg.Desktops.Cached(ctx, g.cap.Namespace, g.cap.Desktop)
		if ok && cur.Status.Pairing != nil && cur.Status.Pairing.Request == request &&
			cur.Status.Pairing.Phase == vdiv1alpha1.PairingFailed {
			h.end(g, "Pairing failed: "+cur.Status.Pairing.Message)
			return
		}
	}
}

func (h *Hub) ready(ctx context.Context, g *grant, v *vdiv1alpha1.VdiInstance) {
	entry, err := h.cfg.Bridge.Entry(ctx, v)
	if err != nil {
		log.Printf("door: the bridge of %s: %v", g.key(), err)
		h.end(g, whyPairStart)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if g.state == StatePairing {
		g.state, g.entry = StateReady, entry
	}
}

// end ends g for why, cutting every stream it carries.
func (h *Hub) end(g *grant, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.endLocked(g, why)
}

func (h *Hub) endLocked(g *grant, why string) {
	if g.state == StateEnded {
		return
	}
	g.state, g.reason, g.endedAt = StateEnded, why, h.now()
	g.cancel()
}

func (h *Hub) endWhere(match func(*grant) bool, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, g := range h.grants {
		if match(g) {
			h.endLocked(g, why)
		}
	}
}

func (h *Hub) status(g *grant) Status {
	st := Status{
		State: g.state, Reason: g.reason, Desktop: g.cap.Desktop, Namespace: g.cap.Namespace,
		Streams: g.streams, SignInEnds: g.sess.Expiry(), Age: int64(h.now().Sub(g.opened) / time.Second),
	}
	if g.state == StateReady {
		st.Src = Prefix + g.token + "/" + g.entry
	}
	return st
}

func (h *Hub) mine(s *auth.Session, id string) (*grant, error) {
	g := h.grants[id]
	if g == nil || g.sess != s {
		return nil, ErrNoGrant
	}
	return g, nil
}

// crowdLocked ends a person's oldest live links past their bound.
func (h *Hub) crowdLocked(user string) {
	var live []*grant
	for _, g := range h.grants {
		if g.state != StateEnded && g.cap.User == user {
			live = append(live, g)
		}
	}
	if len(live) <= maxGrantsPerUser {
		return
	}
	slices.SortFunc(live, func(a, b *grant) int { return a.opened.Compare(b.opened) })
	for _, g := range live[:len(live)-maxGrantsPerUser] {
		h.endLocked(g, whyCrowded)
	}
}

// socket counts a WebSocket on g, refusing a second on one link, and
// more than a person's bound in all.
func (h *Hub) socket(g *grant) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if g.sockets > 0 {
		return http.StatusConflict, false
	}
	n := 0
	for _, o := range h.grants {
		if o.cap.User == g.cap.User {
			n += o.sockets
		}
	}
	if n >= maxStreamsPerUser {
		return http.StatusTooManyRequests, false
	}
	g.sockets++
	return 0, true
}

func (h *Hub) unsocket(g *grant) {
	h.mu.Lock()
	g.sockets--
	h.mu.Unlock()
}

// Status is the caller's link id as it stands.
func (h *Hub) Status(s *auth.Session, id string) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, err := h.mine(s, id)
	if err != nil {
		return Status{}, err
	}
	return h.status(g), nil
}

// Keep holds the caller's link id for another TTL: the player page asks
// while it is open, so a link nobody plays lapses.
func (h *Hub) Keep(s *auth.Session, id string) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, err := h.mine(s, id)
	if err != nil {
		return Status{}, err
	}
	if g.state != StateEnded {
		g.deadline = h.now().Add(h.cfg.TTL)
	}
	return h.status(g), nil
}

// closeTime bounds a close of the app: the player waits on it to start
// its stream.
const closeTime = 10 * time.Second

// Resize closes the app of the caller's link id's desktop, before the
// player starts a stream at its window's size. Sunshine runs the
// desktop's resize, a prep command, when it launches the app, never
// when a stream resumes it: without the close, a new stream keeps the
// size the app was launched at.
//
// The app's programs run detached, or it has none: they stay, and the
// desktop's windows with them. Other streams of the desktop end.
func (h *Hub) Resize(ctx context.Context, s *auth.Session, id string) (Status, error) {
	h.mu.Lock()
	g, err := h.mine(s, id)
	if err != nil {
		h.mu.Unlock()
		return Status{}, err
	}
	if g.state != StateReady {
		st := h.status(g)
		h.mu.Unlock()
		return st, nil
	}
	key, uid := g.key(), g.cap.UID
	h.mu.Unlock()
	v, err := h.cfg.Desktops.Desktop(ctx, s, key.Namespace, key.Name)
	if err != nil {
		return Status{}, err
	}
	if v.UID != uid {
		h.end(g, whyDeleted)
		return h.Status(s, id)
	}
	cctx, cancel := context.WithTimeout(ctx, closeTime)
	defer cancel()
	if err := h.cfg.Bridge.CloseApp(cctx, v); err != nil {
		return Status{}, bridgeErr(key, err)
	}
	return h.Status(s, id)
}

// Leave ends the caller's link id.
func (h *Hub) Leave(s *auth.Session, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, err := h.mine(s, id)
	if err != nil {
		return err
	}
	h.endLocked(g, whyLeft)
	return nil
}

// DesktopChanged ends the links to a desktop the cache sees deleted,
// made again, or owned by another: at once, not at the next re-check.
func (h *Hub) DesktopChanged(key types.NamespacedName, v *vdiv1alpha1.VdiInstance) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, g := range h.grants {
		if g.state == StateEnded || g.key() != key {
			continue
		}
		switch {
		case v == nil || v.UID != g.cap.UID || !v.DeletionTimestamp.IsZero():
			h.endLocked(g, whyDeleted)
		case v.Spec.Owner != g.cap.User:
			h.endLocked(g, whyMoved)
		}
	}
}

// NamespaceGone ends every link to a desktop of ns, which the door no
// longer serves: at once, not at the next re-check.
func (h *Hub) NamespaceGone(ns string) {
	h.endWhere(func(g *grant) bool { return g.cap.Namespace == ns }, WhyUnserved)
}

// keepEnded is how long an ended link still tells the player why.
const keepEnded = 10 * time.Minute

// Run re-checks every live link each Recheck until ctx ends.
// Lapses and ceilings are swept each second, apart from the re-checks:
// a slow apiserver delays no lapse.
func (h *Hub) Run(ctx context.Context) {
	sweep := time.NewTicker(time.Second)
	defer sweep.Stop()
	go func() {
		tick := time.NewTicker(h.cfg.Recheck)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				h.Recheck(ctx)
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			h.Sweep()
		}
	}
}

// Sweep ends the links that lapsed or reached their ceiling, and drops
// those ended long enough ago.
func (h *Hub) Sweep() { h.sweep() }

// sweep is Sweep, and the links left live.
func (h *Hub) sweep() []*grant {
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	var live []*grant
	for id, g := range h.grants {
		switch {
		case g.state == StateEnded:
			if now.Sub(g.endedAt) > keepEnded {
				delete(h.grants, id)
			}
		case !now.Before(g.deadline) || !now.Before(time.Unix(g.cap.Expiry, 0)):
			h.endLocked(g, whyLapsed)
		default:
			live = append(live, g)
		}
	}
	return live
}

// Recheck asks again, as each link's person, whether they may get its
// desktop, rechecksAtOnce at a time, and ends the links that no longer
// hold.
func (h *Hub) Recheck(ctx context.Context) {
	now := h.now()
	sem := make(chan struct{}, rechecksAtOnce)
	var wg sync.WaitGroup
	for _, g := range h.sweep() {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			h.recheck(ctx, g, now)
		}()
	}
	wg.Wait()
}

func (h *Hub) recheck(ctx context.Context, g *grant, now time.Time) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Now, not cached: a stream ends within one Recheck of a lost right.
	v, err := h.cfg.Desktops.DesktopNow(cctx, g.sess, g.cap.Namespace, g.cap.Desktop)
	switch {
	case errors.Is(err, desks.ErrUnauthorized):
		h.cfg.Store.End(g.sess, auth.Rejected)
	case errors.Is(err, desks.ErrNotYours):
		h.end(g, whyDenied)
	case err != nil:
		// An apiserver blip is no proof the person lost the desktop; two
		// periods without an answer are no proof they kept it.
		log.Printf("door: re-check of a link to %s: %v", g.key(), err)
		h.mu.Lock()
		if now.Sub(g.lastOK) > 2*h.cfg.Recheck {
			h.endLocked(g, whyUnchecked)
		}
		h.mu.Unlock()
	case v.UID != g.cap.UID:
		h.end(g, whyDeleted)
	default:
		h.mu.Lock()
		g.lastOK = now
		h.mu.Unlock()
	}
}

// admit is the live, ready grant token names.
func (h *Hub) admit(token string) (*grant, error) {
	c, err := Verify(h.cfg.Key, token, h.now())
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.grants[c.ID]
	if g == nil || g.state != StateReady || !hmac.Equal([]byte(g.token), []byte(token)) ||
		!h.now().Before(g.deadline) || g.sess.Ended() != "" || g.sess.User != c.User ||
		c.Session != sessionHash(g.sess.ID) {
		return nil, ErrBadCapability
	}
	return g, nil
}

func (h *Hub) track(g *grant, n int) {
	h.mu.Lock()
	g.streams += n
	h.mu.Unlock()
}
