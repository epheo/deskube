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
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/types"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// A start's page, and the fragment its script reads again.
const (
	startingPath = "/desktops/starting"
	stepsPath    = "/desktops/steps"
)

// open is a row's one Open: it takes a seat on an offer, starts what is
// stopped, and plays what is Ready. Whatever is not Ready yet goes to
// its start, which plays it once it is.
func (s *Server) open(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx := r.Context()
	ns, name, pool := r.PostFormValue("ns"), r.PostFormValue("name"), r.PostFormValue("pool")
	claim := r.PostFormValue("claim")
	uid, claimUID := types.UID(r.PostFormValue("uid")), types.UID(r.PostFormValue("claimuid"))
	if name == "" && claim == "" {
		if pool == "" {
			s.fail(w, r, sess, desks.ErrNotYours)
			return
		}
		made, err := s.cfg.Desks.Claim(ctx, sess, ns, pool)
		var held desks.ErrHeld
		if errors.As(err, &held) {
			// A second Open of the same offer, a double click say: the
			// first one's claim is the person's start.
			if v, rerr := s.cfg.Desks.Read(ctx, sess); rerr == nil {
				for _, row := range v.Rows {
					if row.Namespace == ns && row.Pool == pool && row.Claim != nil {
						http.Redirect(w, r, startingURL(row), http.StatusSeeOther)
						return
					}
				}
			}
		}
		if err != nil {
			s.fail(w, r, sess, err)
			return
		}
		to := url.Values{"ns": {ns}, "claim": {made}}
		http.Redirect(w, r, startingPath+"?"+to.Encode(), http.StatusSeeOther)
		return
	}
	v, err := s.cfg.Desks.Read(ctx, sess)
	if err != nil {
		s.fail(w, r, sess, err)
		return
	}
	row := pick(v, ns, name, claim)
	switch {
	case row == nil:
		err = desks.ErrNotYours
	case uid != "" && row.UID != uid, claimUID != "" && (row.Claim == nil || row.Claim.UID != claimUID):
		err = desks.ErrChanged
	case row.Ready:
		var id string
		if id, err = s.cfg.Hub.Open(ctx, sess, ns, row.Name); err == nil {
			http.Redirect(w, r, "/player/"+id, http.StatusSeeOther)
			return
		}
	case row.Start && row.Claim != nil && row.Claim.Phase != vdiv1alpha1.ClaimRefused:
		err = s.cfg.Desks.SetRunning(ctx, sess, ns, row.Claim.Name, row.Claim.UID, true)
	case row.Start:
		err = s.cfg.Desks.SetDesktopRunning(ctx, sess, ns, row.Name, row.UID, true)
	}
	if err != nil {
		s.fail(w, r, sess, err)
		return
	}
	to := startingURL(*row)
	if to == "" {
		to = "/"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// pick is the person's row the query names: by its claim when it names
// one, a pool's desktop having no name before its seat, else by name.
func pick(v *desks.View, ns, name, claim string) *desks.Row {
	if ns == "" || name == "" && claim == "" {
		return nil
	}
	for i := range v.Rows {
		row := &v.Rows[i]
		if row.Namespace != ns {
			continue
		}
		if claim != "" && row.Claim != nil && row.Claim.Name == claim || claim == "" && row.Name == name {
			return row
		}
	}
	return nil
}

type startingPage struct {
	frame
	Card    card
	Heading string
	// Steps is where the script reads the steps again.
	Steps string
	List  []stepView
	// Play opens the desktop: the script follows it as soon as it shows.
	Play bool
}

type stepView struct {
	desks.Step
	Took string
}

// startOf is the start the query names, among the person's own rows:
// not theirs, absent, or in a namespace not served, one answer.
func (s *Server) startOf(w http.ResponseWriter, r *http.Request, sess *auth.Session) (startingPage, bool) {
	v, err := s.cfg.Desks.Read(r.Context(), sess)
	if err != nil {
		s.fail(w, r, sess, err)
		return startingPage{}, false
	}
	q := r.URL.Query()
	row := pick(v, q.Get("ns"), q.Get("name"), q.Get("claim"))
	if row == nil {
		s.fail(w, r, sess, desks.ErrNotYours)
		return startingPage{}, false
	}
	one := &desks.View{User: v.User, Rows: []desks.Row{*row}}
	c := s.cards(one, s.manyNamespaces(v), false).Cards[0]
	p := startingPage{frame: s.frame(sess), Card: c, Steps: stepsPath + "?" + r.URL.RawQuery}
	p.Play = row.Ready && row.Open
	switch {
	case row.Problem != "":
		p.Heading = c.Title + " cannot start"
	case row.Line:
		p.Heading = "In line for pool " + row.Pool
	case row.Ready:
		p.Heading = c.Title + " is ready"
	default:
		p.Heading = "Starting " + c.Title
	}
	now := time.Now()
	for _, st := range row.Steps {
		p.List = append(p.List, stepView{Step: st, Took: took(st, now)})
	}
	return p, true
}

// starting is a start, step by step, as status says it; and once it
// is Ready, the desktop playing.
func (s *Server) starting(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if p, ok := s.startOf(w, r, sess); ok {
		s.render(w, http.StatusOK, "starting.html", p)
	}
}

func (s *Server) steps(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if p, ok := s.startOf(w, r, sess); ok {
		s.render(w, http.StatusOK, "steps", p)
	}
}

// took is how long a step took, or has taken so far: empty where no
// status dates it.
func took(st desks.Step, now time.Time) string {
	if st.Since.IsZero() {
		return ""
	}
	end := now
	switch st.State {
	case desks.StepDone:
		if st.Until.IsZero() {
			return ""
		}
		end = st.Until
	case desks.StepNow:
	default:
		return ""
	}
	d := end.Sub(st.Since)
	switch {
	case d < 0:
		return ""
	case d < 2*time.Minute:
		return strconv.Itoa(int(d/time.Second)) + " s"
	case d < 2*time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	}
	return strconv.Itoa(int(d/time.Hour)) + " h"
}

// clock is a time as the page says it before its script puts it in the
// browser's zone.
func clock(t time.Time) string {
	t = t.UTC()
	if y, m, d := time.Now().UTC().Date(); t.Year() == y && t.Month() == m && t.Day() == d {
		return t.Format("15:04 UTC")
	}
	return t.Format("2 Jan 15:04 UTC")
}

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }
