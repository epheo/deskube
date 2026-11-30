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
	"net/http"
	"net/url"

	"k8s.io/apimachinery/pkg/types"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// card is a row as the page lays it out, its forms' fields in hand.
type card struct {
	desks.Row
	Title  string
	Sub    string
	Fields map[string]string
	// ConfirmRestart and ConfirmGiveBack open the page that says what
	// the act ends or deletes.
	ConfirmRestart  string
	ConfirmGiveBack string
}

type offerCard struct {
	desks.Offer
	Sub string
}

type desktopsPage struct {
	frame
	Said   string
	Cards  []card
	Offers []offerCard
	Empty  bool
}

func assignmentWords(a vdiv1alpha1.PoolAssignment) string {
	if a == vdiv1alpha1.AssignmentShared {
		return "Shared: any free desktop, deleted with its files when you leave."
	}
	return "Personal: the desktop and its files stay yours until you give it back."
}

func (s *Server) cards(v *desks.View, manyNS bool) desktopsPage {
	p := desktopsPage{}
	for _, row := range v.Rows {
		c := card{Row: row, Title: row.Name, Fields: map[string]string{"ns": row.Namespace}}
		switch {
		case row.Pool != "":
			c.Sub = "Pool " + row.Pool + ". " + assignmentWords(row.Assignment)
		default:
			c.Sub = "Declared for you."
		}
		if c.Title == "" {
			c.Title = "A desktop of " + row.Pool
		}
		if manyNS {
			c.Sub += " In " + row.Namespace + "."
		}
		if row.Name != "" {
			c.Fields["name"] = row.Name
		}
		if row.UID != "" {
			c.Fields["uid"] = string(row.UID)
		}
		if row.Claim != nil {
			c.Fields["claim"], c.Fields["claimuid"] = row.Claim.Name, string(row.Claim.UID)
		}
		q := url.Values{}
		for k, v := range c.Fields {
			q.Set(k, v)
		}
		if row.Restart {
			q.Set("act", actRestart)
			c.ConfirmRestart = "/desktops/confirm?" + q.Encode()
		}
		if row.GiveBack {
			q.Set("act", actGiveBack)
			c.ConfirmGiveBack = "/desktops/confirm?" + q.Encode()
		}
		p.Cards = append(p.Cards, c)
	}
	for _, o := range v.Offers {
		oc := offerCard{Offer: o, Sub: assignmentWords(o.Assignment)}
		if manyNS {
			oc.Sub += " In " + o.Namespace + "."
		}
		p.Offers = append(p.Offers, oc)
	}
	p.Empty = len(p.Cards) == 0 && len(p.Offers) == 0
	return p
}

func (s *Server) view(w http.ResponseWriter, r *http.Request, sess *auth.Session) (desktopsPage, bool) {
	v, err := s.cfg.Desks.Read(r.Context(), sess)
	if err != nil {
		s.fail(w, r, sess, err)
		return desktopsPage{}, false
	}
	p := s.cards(v, s.manyNamespaces(v))
	p.frame = s.frame(sess)
	return p, true
}

func (s *Server) manyNamespaces(v *desks.View) bool {
	seen := map[string]bool{}
	for _, r := range v.Rows {
		seen[r.Namespace] = true
	}
	for _, o := range v.Offers {
		seen[o.Namespace] = true
	}
	return len(seen) > 1
}

// saids are what the page says after an act: fixed words, and no name
// a link could choose.
var saids = map[string]string{
	actClaim:    "You asked a pool for a desktop.",
	actStart:    "Start requested.",
	actStop:     "Stop requested.",
	actRestart:  "Restart requested.",
	actGiveBack: "Given back.",
}

// Acts, as their routes and confirm pages name them.
const (
	actClaim    = "claim"
	actStart    = "start"
	actStop     = "stop"
	actRestart  = "restart"
	actGiveBack = "giveback"
	actOpen     = "open"
	verbGive    = "Give back"
)

func (s *Server) desktops(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	p, ok := s.view(w, r, sess)
	if !ok {
		return
	}
	p.Said = saids[r.URL.Query().Get("said")]
	s.render(w, http.StatusOK, "desktops.html", p)
}

func (s *Server) desktopList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	p, ok := s.view(w, r, sess)
	if !ok {
		return
	}
	s.render(w, http.StatusOK, "list", p)
}

type confirmPage struct {
	frame
	Act     string
	Verb    string
	Heading string
	Lines   []consequence
	Fields  map[string]string
}

type consequence struct {
	Tone string
	Text string
}

// confirm says what a restart ends, or a give back deletes, before it
// runs.
func (s *Server) confirm(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	p, ok := s.view(w, r, sess)
	if !ok {
		return
	}
	q := r.URL.Query()
	act := q.Get("act")
	var c *card
	for i := range p.Cards {
		k := &p.Cards[i]
		if k.Namespace == q.Get("ns") && k.Fields["uid"] == q.Get("uid") && k.Fields["claimuid"] == q.Get("claimuid") {
			c = k
		}
	}
	// Only these two have a confirm, and give back only with a claim:
	// any other act read a nil claim below.
	ok = c != nil && (act == actRestart && c.Restart || act == actGiveBack && c.GiveBack && c.Claim != nil)
	if !ok {
		s.fail(w, r, sess, desks.ErrNotYours)
		return
	}
	cp := confirmPage{frame: p.frame, Act: act, Fields: c.Fields}
	session := consequence{Tone: desks.ToneWarn, Text: "Your session, if one is open, ends."}
	switch {
	case act == actRestart:
		cp.Verb, cp.Heading = "Restart", "Restart "+c.Title+"?"
		cp.Lines = []consequence{
			session, {Tone: desks.ToneInfo, Text: "A new pod starts. The home, and the files in it, stay."},
		}
	// What the claim holds, as the manager wrote it: a desktop the page
	// does not show is deleted all the same.
	case c.Claim.DesktopName == "":
		cp.Verb, cp.Heading = verbGive, "Give back your claim on pool "+c.Pool+"?"
		cp.Lines = []consequence{{Tone: desks.ToneInfo, Text: "It holds no desktop: nothing is deleted."}}
	case c.Assignment == vdiv1alpha1.AssignmentShared:
		cp.Verb, cp.Heading = verbGive, verbGive+" "+c.Title+"?"
		cp.Lines = []consequence{
			{Tone: desks.ToneDanger, Text: c.Title + " and its home are deleted: nothing in it is kept."}, session,
		}
	default:
		cp.Verb, cp.Heading = verbGive, verbGive+" "+c.Title+"?"
		cp.Lines = []consequence{
			{Tone: desks.ToneDanger, Text: c.Title + " and its home, your files, are deleted for good."}, session,
		}
	}
	s.render(w, http.StatusOK, "confirm.html", cp)
}

// act runs one of a person's acts, as them, and goes back to their
// desktops; open goes to the player.
func (s *Server) act(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx := r.Context()
	ns, name := r.PostFormValue("ns"), r.PostFormValue("name")
	uid := types.UID(r.PostFormValue("uid"))
	claim, claimUID := r.PostFormValue("claim"), types.UID(r.PostFormValue("claimuid"))
	var err error
	switch act := r.PathValue("act"); act {
	case actClaim:
		err = s.cfg.Desks.Claim(ctx, sess, ns, r.PostFormValue("pool"))
	case actStart, actStop:
		running := act == actStart
		if claim != "" {
			err = s.cfg.Desks.SetRunning(ctx, sess, ns, claim, claimUID, running)
		} else {
			err = s.cfg.Desks.SetDesktopRunning(ctx, sess, ns, name, uid, running)
		}
	case actRestart:
		err = s.cfg.Desks.Restart(ctx, sess, ns, name, uid)
	case actGiveBack:
		err = s.cfg.Desks.GiveBack(ctx, sess, ns, claim, claimUID)
	case actOpen:
		var id string
		if id, err = s.cfg.Hub.Open(ctx, sess, ns, name); err == nil {
			http.Redirect(w, r, "/player/"+id, http.StatusSeeOther)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, r, sess, err)
		return
	}
	http.Redirect(w, r, "/?"+url.Values{"said": {r.PathValue("act")}}.Encode(), http.StatusSeeOther)
}
