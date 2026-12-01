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

// Package web is the door's pages: server-rendered templates and a
// little script, served under one origin with the player's links.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static
var staticFiles embed.FS

// Desks is what the pages read and write for a person.
type Desks interface {
	Read(ctx context.Context, c desks.Caller) (*desks.View, error)
	Claim(ctx context.Context, c desks.Caller, ns, pool string) (string, error)
	SetRunning(ctx context.Context, c desks.Caller, ns, claim string, uid types.UID, running bool) error
	SetDesktopRunning(ctx context.Context, c desks.Caller, ns, name string, uid types.UID, running bool) error
	Restart(ctx context.Context, c desks.Caller, ns, name string, uid types.UID) error
	GiveBack(ctx context.Context, c desks.Caller, ns, claim string, uid types.UID) error
	LeaveLine(ctx context.Context, c desks.Caller, ns, claim string, uid types.UID) error
}

// Config is what the pages need.
type Config struct {
	Title string
	Keys  *auth.Keys
	Store *auth.Store
	// Reviewer says who a flow's token is; PasteReviewer a pasted one's,
	// on a budget of its own.
	Reviewer      auth.Reviewer
	PasteReviewer auth.Reviewer
	Desks         Desks
	Hub           *play.Hub
	Flows         []*auth.Flow
	// Paste offers signing in with a pasted token, for admins and tests.
	Paste bool
	// PublicURL is the door's address as browsers use it; empty takes
	// the request's own.
	PublicURL *url.URL
}

// Server serves the door.
type Server struct {
	cfg  Config
	tmpl *template.Template
	mux  *http.ServeMux
	play http.Handler
}

// unreachable is what a failure the person cannot act on says.
const unreachable = "The door could not reach the cluster. Try again in a moment."

// keyWhy is where a script's answer says what went wrong.
const keyWhy = "why"

const keySignIn = "signIn"

// csrfHeader carries the CSRF token of a script's call.
const csrfHeader = "X-Door-CSRF"

// warnBefore is how long before a sign-in ends the pages ask for a new one.
const warnBefore = 15 * time.Minute

// New builds the door's handler.
func New(cfg Config) (*Server, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"lower": strings.ToLower,
		"clock": clock,
		"iso":   iso,
	}).ParseFS(templateFiles, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, tmpl: tmpl, mux: http.NewServeMux()}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, err
	}
	m := s.mux
	m.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	// Past the mux: its path cleaning answers a redirect of its own,
	// without /play's headers, and the hub refuses dot segments itself.
	s.play = cfg.Hub.Handler(s.origin)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	m.HandleFunc("GET "+manifestPath, s.manifest)

	m.HandleFunc("GET /{$}", s.page(s.desktops))
	m.HandleFunc("GET /desktops/list", s.page(s.desktopList))
	m.HandleFunc("GET /desktops/confirm", s.page(s.confirm))
	m.HandleFunc("GET "+startingPath, s.page(s.starting))
	m.HandleFunc("GET "+stepsPath, s.page(s.steps))
	m.HandleFunc("GET /desktops/{ns}/{name}", s.page(s.desktop))
	m.HandleFunc("POST /desktops/{act}", s.form(s.act))
	m.HandleFunc("GET /player/{id}", s.page(s.player))
	m.HandleFunc("POST /api/play/{id}/{verb}", s.api(s.playAPI))
	m.HandleFunc("POST "+clipboardPrefix+"{ns}/{name}/{verb}", s.api(s.clipboardAPI))
	m.HandleFunc("POST /signout", s.form(s.signOut))

	m.HandleFunc("GET /signin", s.signIn)
	m.HandleFunc("POST /auth/token", s.paste)
	m.HandleFunc("GET /auth/{flow}/start", s.startFlow)
	m.HandleFunc("GET /auth/callback", s.callback)
	return s, nil
}

// ServeHTTP refuses any request a foreign page sent, then serves it.
// /play is the frame's, whose origin is opaque: it checks its own.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, play.Prefix):
		s.play.ServeHTTP(w, r)
		return
	case strings.HasPrefix(r.URL.Path, "/static/"):
		w.Header().Set("X-Content-Type-Options", "nosniff")
	default:
		pageHeaders(w.Header())
		if !s.sameOrigin(r) {
			http.Error(w, "This request came from another site.", http.StatusForbidden)
			return
		}
		// A page or a form answers within this; a stream lives under /play.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(requestTime))
		_ = rc.SetWriteDeadline(time.Now().Add(requestTime))
		if r.Method == http.MethodPost && !s.readForm(w, r) {
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

// maxBody bounds a form: a token is a few KiB, the rest a few bytes.
// requestTime bounds a request off /play, its body included.
const (
	maxBody     = 16 << 10
	requestTime = 30 * time.Second
)

// readForm parses a post's form, once its browser showed a cookie of
// the door's: nobody else's post costs a parse. Bounded, and never
// multipart, which would spool to disk.
func (s *Server) readForm(w http.ResponseWriter, r *http.Request) bool {
	if !auth.HasCookie(r) {
		http.Error(w, "Sign in from the door's own page.", http.StatusForbidden)
		return false
	}
	if strings.HasPrefix(r.URL.Path, clipboardPrefix) {
		// Text, not a form: bounded as the clipboard is, and never parsed.
		r.Body = http.MaxBytesReader(w, r.Body, play.MaxClipboard)
		return true
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); strings.HasPrefix(mt, "multipart/") {
		http.Error(w, "The door takes no multipart form.", http.StatusUnsupportedMediaType)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "That form is too large.", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "That form could not be read.", http.StatusBadRequest)
		}
		return false
	}
	return true
}

// origin is the door's origin as r's browser sees it.
func (s *Server) origin(r *http.Request) string {
	if s.cfg.PublicURL != nil {
		return Origin(s.cfg.PublicURL.Scheme, s.cfg.PublicURL.Host)
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return Origin(scheme, r.Host)
}

// Origin is scheme and host as a browser serialises them in Origin:
// lower case, with no default port. https://Desks.example.org:443 is
// https://desks.example.org there, and would never match as written.
func Origin(scheme, host string) string {
	scheme, host = strings.ToLower(scheme), strings.ToLower(host)
	if h, port, err := net.SplitHostPort(host); err == nil &&
		(scheme == "https" && port == "443" || scheme == "http" && port == "80") {
		host = h
		if strings.Contains(h, ":") {
			host = "[" + h + "]"
		}
	}
	return scheme + "://" + host
}

// sameOrigin refuses an Origin of null or of another site, on every
// route; and a write that names none: browsers name it on every POST.
// Never null: the player's sandboxed frame sends it.
func (s *Server) sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	}
	return o == s.origin(r)
}

// pageHeaders keep the door's own pages out of any frame, and their
// scripts to the door's own files.
func pageHeaders(h http.Header) {
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; "+
		"connect-src 'self'; frame-src 'self'; manifest-src 'self'; form-action 'self'; base-uri 'none'; "+
		"frame-ancestors 'none'")
	// same-origin, not no-referrer: under no-referrer a browser sends
	// Origin null on the pages' own form posts, which the door refuses.
	// The door's URLs carry no secret; /play's, which do, say no-referrer.
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
}

// handler is a route that needs a session.
type handler func(w http.ResponseWriter, r *http.Request, sess *auth.Session)

// page serves a session's page, or sends the browser to sign in and
// says why.
func (s *Server) page(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, why := s.cfg.Store.FromRequest(r)
		if sess == nil {
			s.toSignIn(w, r, why)
			return
		}
		h(w, r, sess)
	}
}

// form is a session's form post, its CSRF token checked.
func (s *Server) form(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, why := s.cfg.Store.FromRequest(r)
		if sess == nil {
			s.toSignIn(w, r, why)
			return
		}
		if !s.cfg.Store.CheckCSRF(sess, r.PostFormValue("csrf")) {
			http.Error(w, "This form is out of date. Reload the page.", http.StatusForbidden)
			return
		}
		h(w, r, sess)
	}
}

// api is a script's call: JSON out, CSRF token in a header.
func (s *Server) api(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, why := s.cfg.Store.FromRequest(r)
		if sess == nil {
			words := why.Words()
			if words == "" {
				words = "You are not signed in."
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{keySignIn: signInURL(why, ""), keyWhy: words})
			return
		}
		if !s.cfg.Store.CheckCSRF(sess, r.Header.Get(csrfHeader)) {
			writeJSON(w, http.StatusForbidden, map[string]string{keyWhy: "This page is out of date. Reload it."})
			return
		}
		h(w, r, sess)
	}
}

// rejected ends a session whose token the cluster refuses, and answers
// a script's call with where to sign in again.
func (s *Server) rejected(w http.ResponseWriter, sess *auth.Session) {
	s.cfg.Store.End(sess, auth.Rejected)
	auth.ClearCookie(w)
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		keySignIn: signInURL(auth.Rejected, ""), keyWhy: auth.Rejected.Words(),
	})
}

func signInURL(why auth.Reason, ret string) string {
	q := url.Values{}
	if why != "" {
		q.Set("why", string(why))
	}
	if ret != "" && ret != "/" {
		q.Set("return", ret)
	}
	if len(q) == 0 {
		return "/signin"
	}
	return "/signin?" + q.Encode()
}

func (s *Server) toSignIn(w http.ResponseWriter, r *http.Request, why auth.Reason) {
	if r.URL.Path == "/desktops/list" || r.URL.Path == stepsPath {
		// The list's script reloads the page: a fragment is no page. A
		// single desktop's list comes back to that desktop's page, a
		// start's steps to the start.
		ret := ""
		if at := listOf(r.URL.Query()); at != nil {
			ret = desktopPath(at.Namespace, at.Name)
		}
		if r.URL.Path == stepsPath {
			ret = startingPath + "?" + r.URL.RawQuery
		}
		w.Header().Set("X-Door-Sign-In", signInURL(why, ret))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	ret := ""
	if r.Method == http.MethodGet {
		ret = r.URL.RequestURI()
	}
	http.Redirect(w, r, signInURL(why, ret), http.StatusSeeOther)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) render(w http.ResponseWriter, code int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("door: render %s: %v", name, err)
	}
}

// frame is what every page's layout reads.
type frame struct {
	Title      string
	User       string
	CSRF       string
	SignInEnds string
	Popup      bool
}

func (s *Server) frame(sess *auth.Session) frame {
	f := frame{Title: s.cfg.Title}
	if sess != nil {
		f.User, f.CSRF = sess.User, s.cfg.Store.CSRF(sess)
		if left := time.Until(sess.Expiry()); left < warnBefore {
			f.SignInEnds = minutes(left)
		}
	}
	return f
}

func minutes(d time.Duration) string {
	if m := int(d.Round(time.Minute) / time.Minute); m > 1 {
		return "in " + strconv.Itoa(m) + " minutes"
	}
	return "in a minute"
}

// problem is a page that says what went wrong and where to go next.
type problem struct {
	frame
	Message string
}

// fail answers a failed act in words, ending the session the cluster
// no longer accepts.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, sess *auth.Session, err error) {
	var held desks.ErrHeld
	var refusal desks.Refusal
	code, msg := http.StatusInternalServerError, unreachable
	switch {
	case errors.Is(err, desks.ErrUnauthorized):
		s.cfg.Store.End(sess, auth.Rejected)
		auth.ClearCookie(w)
		http.Redirect(w, r, signInURL(auth.Rejected, ""), http.StatusSeeOther)
		return
	case errors.Is(err, desks.ErrNotYours), errors.Is(err, play.ErrNoGrant):
		code, msg = http.StatusNotFound, err.Error()
	case errors.Is(err, desks.ErrChanged):
		code, msg = http.StatusConflict, "It changed since this page was read. Look again."
	case errors.As(err, &held):
		code, msg = http.StatusConflict, held.Why
	case errors.As(err, &refusal):
		code, msg = http.StatusForbidden, "The cluster refused it: "+refusal.Message
	case errors.Is(err, play.ErrNoBridge):
		code, msg = http.StatusConflict, "Browser play is not set up for this desktop."
	case errors.Is(err, play.ErrBridgeAway):
		code, msg = http.StatusBadGateway, "The desktop's player does not answer yet. Try again in a moment."
	default:
		log.Printf("door: %s %s: %v", r.Method, r.URL.Path, err)
	}
	s.render(w, code, "problem.html", problem{frame: s.frame(sess), Message: msg})
}
