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
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/epheo/deskube/cmd/door/internal/auth"
)

type signInPage struct {
	frame
	Why     string
	Flows   []flowLink
	Paste   bool
	PreCSRF string
	Return  string
}

type flowLink struct {
	Label string
	Href  string
}

// signIn offers every way the door is set up to sign in. A popup is a
// player page's new sign-in: it closes once done, and the stream holds.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	why := auth.Reason(q.Get("why")).Words()
	s.renderSignIn(w, r, http.StatusOK, why, auth.SafeReturn(q.Get("return")), q.Get("popup") == "1")
}

func (s *Server) renderSignIn(w http.ResponseWriter, r *http.Request, code int, why, ret string, popup bool) {
	sess, _ := s.cfg.Store.FromRequest(r)
	p := signInPage{frame: s.frame(sess), Why: why, Paste: s.cfg.Paste, PreCSRF: s.cfg.Store.PreCSRF(w, r), Return: ret}
	p.Popup = popup
	p.CSRF = ""
	for _, f := range s.cfg.Flows {
		q := url.Values{"return": {ret}}
		if popup {
			q.Set("popup", "1")
		}
		p.Flows = append(p.Flows, flowLink{Label: f.Label, Href: "/auth/" + f.Key + "/start?" + q.Encode()})
	}
	s.render(w, code, "signin.html", p)
}

// paste signs in with a token someone pasted: oc whoami -t.
func (s *Server) paste(w http.ResponseWriter, r *http.Request) {
	ret, popup := auth.SafeReturn(r.PostFormValue("return")), r.PostFormValue("popup") == "true"
	if !s.cfg.Paste {
		http.NotFound(w, r)
		return
	}
	if !s.cfg.Store.CheckPreCSRF(r, r.PostFormValue("csrf")) {
		s.renderSignIn(w, r, http.StatusForbidden, "This form is out of date. Try again.", ret, popup)
		return
	}
	token := strings.TrimSpace(r.PostFormValue("token"))
	prior, _ := s.cfg.Store.FromRequest(r)
	reviewer := s.cfg.PasteReviewer
	if reviewer == nil {
		reviewer = s.cfg.Reviewer
	}
	s.signedIn(w, r, reviewer, auth.MethodToken, auth.PastedGrant(token), ret, popup, prior)
}

func (s *Server) flow(key string) *auth.Flow {
	for _, f := range s.cfg.Flows {
		if f.Key == key {
			return f
		}
	}
	return nil
}

func (s *Server) startFlow(w http.ResponseWriter, r *http.Request) {
	f := s.flow(r.PathValue("flow"))
	if f == nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	popup := q.Get("popup") == "1"
	sid := ""
	if sess, _ := s.cfg.Store.FromRequest(r); sess != nil {
		sid = sess.ID
	}
	if err := f.Start(w, r, s.cfg.Keys, q.Get("return"), popup, sid); err != nil {
		log.Printf("door: %s sign-in start: %v", f.Key, err)
		s.renderSignIn(w, r, http.StatusBadGateway, "The sign-in service did not answer. Try again in a moment.",
			auth.SafeReturn(q.Get("return")), popup)
	}
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	cb, err := auth.ReadCallback(w, r, s.cfg.Keys)
	if err != nil {
		log.Printf("door: sign-in callback: %v", err)
		s.renderSignIn(w, r, http.StatusBadRequest, "That sign-in did not finish. Try again.", "/", false)
		return
	}
	f := s.flow(cb.Flow)
	if f == nil {
		s.renderSignIn(w, r, http.StatusBadRequest, "That sign-in did not finish. Try again.", cb.Return, cb.Popup)
		return
	}
	g, err := f.Finish(r.Context(), r, cb)
	if err != nil {
		// The detail can name endpoints: logged, not shown.
		log.Printf("door: %s sign-in: %v", f.Key, err)
		s.renderSignIn(w, r, http.StatusBadGateway, "That sign-in did not finish. Try again.", cb.Return, cb.Popup)
		return
	}
	method := auth.MethodOAuth
	if f.Key == "oidc" {
		method = auth.MethodOIDC
	}
	var prior *auth.Session
	if cb.Session != "" {
		prior = s.cfg.Store.Get(cb.Session)
	}
	s.signedIn(w, r, s.cfg.Reviewer, method, g, cb.Return, cb.Popup, prior)
}

type continuePage struct {
	frame
	To string
}

// signedIn opens a session for whoever the cluster says g's token is.
// A new sign-in of the same person carries into their prior session, so
// a stream they hold goes on.
func (s *Server) signedIn(
	w http.ResponseWriter, r *http.Request, reviewer auth.Reviewer, method auth.Method, g auth.Grant,
	ret string, popup bool, prior *auth.Session,
) {
	user, err := reviewer.Review(r.Context(), g.Token)
	if err != nil {
		why := "The door could not reach the cluster. Try again in a moment."
		code := http.StatusBadGateway
		switch {
		case errors.Is(err, auth.ErrRejected):
			why, code = "The cluster does not accept this sign-in.", http.StatusUnauthorized
		case errors.Is(err, auth.ErrThrottled):
			why, code = err.Error(), http.StatusTooManyRequests
		default:
			log.Printf("door: sign-in: %v", err)
		}
		s.renderSignIn(w, r, code, why, ret, popup)
		return
	}
	sess := prior
	switch {
	case sess != nil && sess.User == user && s.cfg.Store.Extend(sess, method, g):
	default:
		if sess != nil {
			s.cfg.Store.End(sess, auth.Replaced)
		}
		sess = s.cfg.Store.Start(user, method, g)
	}
	s.cfg.Store.SetCookie(w, sess, g.Token)
	log.Printf("door: %s signed in", user)
	// A page, not a redirect: the issuer's cross-site redirect would
	// carry no SameSite=Strict cookie to the next one.
	p := continuePage{frame: s.frame(sess), To: ret}
	p.Popup = popup
	s.render(w, http.StatusOK, "continue.html", p)
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	s.cfg.Store.End(sess, auth.SignedOut)
	// The issuer revokes what it can, after the answer: a slow issuer
	// must not hold a sign-out up.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sess.Revoke(ctx)
	}()
	auth.ClearCookie(w)
	http.Redirect(w, r, signInURL(auth.SignedOut, ""), http.StatusSeeOther)
}
