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
	"cmp"
	"hash/fnv"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"k8s.io/apimachinery/pkg/types"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// card is a row as the page lays it out, its forms' fields in hand.
type card struct {
	desks.Row
	Title string
	Sub   string
	tile
	Fields map[string]string
	// ConfirmRestart and ConfirmGiveBack open the page that says what
	// the act ends or deletes.
	ConfirmRestart  string
	ConfirmGiveBack string
	// Starting is the row's start: its steps, or what to send an admin.
	Starting string
	// Window names the row's own window, one per desktop.
	Window string
	// Soon is an idle stop soonBefore away or less.
	Soon bool
}

type offerCard struct {
	desks.Offer
	Sub string
	tile
	Body string
}

// tile is what every tile draws: a monogram, a pill, what the filter
// matches, and lines of what happens when.
type tile struct {
	Mono     string
	MonoTone string
	Find     string
	Pill     desks.State
	Lines    []line
}

// line is a tile's sentence, a time in it when At is set: the page
// shows it in the browser's own zone.
type line struct {
	Tone  string
	Text  string
	At    time.Time
	After string
}

// soonBefore is how long before an idle stop its tile warns.
const soonBefore = 5 * time.Minute

type desktopsPage struct {
	frame
	Heading string
	// List is where the page's script reads the list again.
	List   string
	Said   string
	Cards  []card
	Offers []offerCard
	Empty  bool
	// One is a single desktop's page, at its own address.
	One bool
	// Gone is what One's list says once nothing of it is the person's.
	Gone string
}

// fieldBack, on a single desktop's forms, brings an act back to that
// desktop's page.
const (
	fieldBack   = "back"
	backDesktop = "desktop"
)

// desktopPath is a desktop's own address on the door. Escaped: whatever
// a form put in ns and name stays two segments of the door's.
func desktopPath(ns, name string) string {
	return "/desktops/" + url.PathEscape(ns) + "/" + url.PathEscape(name)
}

func (s *Server) cards(v *desks.View, manyNS, one bool) desktopsPage {
	p := desktopsPage{One: one}
	now := time.Now()
	for _, row := range v.Rows {
		c := card{Row: row, Title: row.Name, Fields: map[string]string{"ns": row.Namespace}}
		if one {
			c.Fields[fieldBack] = backDesktop
		}
		switch {
		case row.Pool != "":
			c.Sub = poolWords(row.Pool, row.Assignment)
		default:
			c.Sub = "Declared for you"
		}
		if c.Title == "" {
			c.Title = "A desktop of " + row.Pool
		}
		if manyNS {
			c.Sub += ", in " + row.Namespace
		}
		c.tile = tileOf(cmp.Or(row.Name, row.Pool), row.Pool, row.State)
		if row.Problem != "" {
			c.Pill, c.MonoTone = desks.State{Label: "Cannot start", Tone: desks.ToneDanger}, desks.ToneDanger
		}
		c.Lines, c.Soon = linesOf(row, now)
		c.Starting = startingURL(row)
		c.Window = windowName(row)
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
		// In line, Leave the line is its give back.
		if row.GiveBack && !row.Line {
			q.Set("act", actGiveBack)
			c.ConfirmGiveBack = "/desktops/confirm?" + q.Encode()
		}
		p.Cards = append(p.Cards, c)
	}
	for _, o := range v.Offers {
		oc := offerCard{Offer: o, Sub: poolWords(o.Name, o.Assignment)}
		if manyNS {
			oc.Sub += ", in " + o.Namespace
		}
		oc.tile = tileOf(o.Name, o.Name, o.State)
		oc.Body = offerWords(o)
		switch {
		case o.Closed:
			oc.Pill = desks.State{Label: "Closed", Tone: desks.ToneNeutral}
		// The count is the pool's status: only its readers see it.
		case o.Counted && o.State.Label == string(vdiv1alpha1.PhaseReady) && o.Free > 0:
			oc.Pill = desks.State{Label: seats(o.Free) + " free", Tone: desks.ToneInfo}
		case o.Counted && o.State.Label == string(vdiv1alpha1.PhaseReady):
			oc.Pill = desks.State{Label: "No seat free", Tone: desks.ToneWarn}
			oc.Body = "Every seat is taken: Open puts you in line, and it starts for you when one frees up."
		}
		p.Offers = append(p.Offers, oc)
	}
	p.Empty = len(p.Cards) == 0 && len(p.Offers) == 0
	return p
}

func poolWords(pool string, a vdiv1alpha1.PoolAssignment) string {
	if a == "" {
		return "Pool " + pool
	}
	return "Pool " + pool + ", " + string(a)
}

func seats(n int32) string {
	if n == 1 {
		return "1 seat"
	}
	return strconv.Itoa(int(n)) + " seats"
}

func offerWords(o desks.Offer) string {
	switch {
	case o.Hint != "":
		return o.Hint
	case o.Assignment == vdiv1alpha1.AssignmentShared:
		return "Open takes any free desktop for you and starts it. It is deleted with its files when you leave."
	}
	return "Open takes a desktop for you and starts it. It stays yours, with its files, until you give it back."
}

// monoTones color monograms: a name picks one, the same each time.
var monoTones = []string{"m0", "m1", "m2", "m3"}

func tileOf(title, pool string, st desks.State) tile {
	t := tile{Pill: st, Find: strings.ToLower(title + " " + pool)}
	var letters []rune
	for _, r := range title {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			letters = append(letters, r)
		}
		if len(letters) == 2 {
			break
		}
	}
	if len(letters) > 0 {
		letters[0] = unicode.ToUpper(letters[0])
	}
	t.Mono = string(letters)
	h := fnv.New32a()
	_, _ = h.Write([]byte(title))
	t.MonoTone = monoTones[h.Sum32()%uint32(len(monoTones))]
	return t
}

// linesOf says what the row does next and when: its session, its idle
// stop, its pool's release. Each time is its own object's status.
func linesOf(row desks.Row, now time.Time) ([]line, bool) {
	var out []line
	switch {
	case !row.SessionSince.IsZero():
		out = append(out, line{Text: "In session since ", At: row.SessionSince, After: "."})
	case !row.FreeSince.IsZero():
		out = append(out, line{Text: "No session since ", At: row.FreeSince, After: "."})
	case row.Hint != "":
		out = append(out, line{Text: row.Hint})
	}
	soon := false
	if at := row.StopAt; !at.IsZero() {
		left := at.Sub(now)
		soon = left <= soonBefore
		l := line{Tone: desks.ToneInfo, At: at}
		if soon {
			l.Tone = desks.ToneWarn
		}
		switch {
		case left <= 0 && row.IdleGivesBack:
			l = line{Tone: desks.ToneWarn, Text: "Going back to its pool now, nobody in it: its files are deleted."}
		case left <= 0:
			l = line{Tone: desks.ToneWarn, Text: "Stopping now, nobody in it. Its files stay."}
		case soon && row.IdleGivesBack:
			l.Text, l.After = "Goes back to its pool at ", ", "+minutes(left)+", and its files are deleted. Open keeps it."
		case soon:
			l.Text, l.After = "Stops at ", ", "+minutes(left)+". Open keeps it running. Its files stay."
		case row.IdleGivesBack:
			l.Text, l.After = "Goes back to its pool at ", " if nobody opens it, and its files are deleted."
		default:
			l.Text, l.After = "Stops at ", " if nobody opens it. Its files stay."
		}
		out = append(out, l)
	}
	if row.Claim != nil && !row.Claim.ReleaseAt.IsZero() {
		at := row.Claim.ReleaseAt
		l := line{Tone: desks.ToneWarn, Text: "Given back at ", At: at,
			After: ": the desktop and its files are deleted. Open it before then to keep it."}
		if !at.After(now) {
			l = line{Tone: desks.ToneWarn, Text: "Given back now, nobody in it: the desktop and its files are deleted."}
		}
		out = append(out, l)
	}
	return out, soon
}

// startingURL is the row's start page: by its claim on a pool, whose
// desktop may have no name yet, else by its desktop.
func startingURL(row desks.Row) string {
	q := url.Values{"ns": {row.Namespace}}
	switch {
	case row.Pool != "" && row.Claim != nil:
		q.Set("claim", row.Claim.Name)
	case row.Name != "":
		q.Set("name", row.Name)
	default:
		return ""
	}
	return startingPath + "?" + q.Encode()
}

// windowName is the row's own window: Open in its own window reuses it.
func windowName(row desks.Row) string {
	key := row.Name
	if row.Pool != "" && row.Claim != nil {
		key = row.Claim.Name
	}
	return "desk-" + row.Namespace + "-" + key
}

// view is the person's list, or with at their desktop at alone. The
// whole list is read whatever at names, then filtered: a desktop not
// theirs, absent, or in a namespace not served costs and answers alike.
func (s *Server) view(
	w http.ResponseWriter, r *http.Request, sess *auth.Session, at *types.NamespacedName,
) (desktopsPage, bool) {
	v, err := s.cfg.Desks.Read(r.Context(), sess)
	if err != nil {
		s.fail(w, r, sess, err)
		return desktopsPage{}, false
	}
	manyNS := s.manyNamespaces(v)
	if at != nil {
		v = only(v, *at)
	}
	p := s.cards(v, manyNS, at != nil)
	p.frame = s.frame(sess)
	p.Heading, p.List = "Your desktops", "/desktops/list"
	if at != nil {
		p.List = "/desktops/list?" + url.Values{"ns": {at.Namespace}, "name": {at.Name}}.Encode()
		p.Gone = desks.ErrNotYours.Error()
		if len(p.Cards) > 0 {
			p.Heading = p.Cards[0].Title
		}
	}
	return p, true
}

// only is the rows of v for the desktop at: its own, and a claim of the
// person's that names it.
func only(v *desks.View, at types.NamespacedName) *desks.View {
	out := &desks.View{User: v.User}
	if at.Namespace == "" || at.Name == "" {
		return out
	}
	for _, row := range v.Rows {
		if row.Namespace == at.Namespace && row.Name == at.Name {
			out.Rows = append(out.Rows, row)
		}
	}
	return out
}

// listOf is the desktop a list's query names, nil for the whole list.
func listOf(q url.Values) *types.NamespacedName {
	if !q.Has("ns") && !q.Has("name") {
		return nil
	}
	return &types.NamespacedName{Namespace: q.Get("ns"), Name: q.Get("name")}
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
	actStart:    "Start requested.",
	actStop:     "Stop requested.",
	actRestart:  "Restart requested.",
	actGiveBack: "Given back.",
	actLeave:    "You left the line.",
}

// Acts, as their routes and confirm pages name them.
const (
	actStart    = "start"
	actStop     = "stop"
	actRestart  = "restart"
	actGiveBack = "giveback"
	actLeave    = "leave"
	actOpen     = "open"
	verbGive    = "Give back"
)

func (s *Server) desktops(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	p, ok := s.view(w, r, sess, nil)
	if !ok {
		return
	}
	p.Said = saids[r.URL.Query().Get("said")]
	s.render(w, http.StatusOK, "desktops.html", p)
}

// desktop is one desktop of the person's at an address that stays, for
// a link handed out. Not theirs, absent, or in a namespace not served:
// one answer, so the address tells nothing RBAC would not let them list.
func (s *Server) desktop(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	p, ok := s.view(w, r, sess, &types.NamespacedName{Namespace: r.PathValue("ns"), Name: r.PathValue("name")})
	if !ok {
		return
	}
	if len(p.Cards) == 0 {
		s.fail(w, r, sess, desks.ErrNotYours)
		return
	}
	p.Said = saids[r.URL.Query().Get("said")]
	s.render(w, http.StatusOK, "desktops.html", p)
}

func (s *Server) desktopList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	p, ok := s.view(w, r, sess, listOf(r.URL.Query()))
	if !ok {
		return
	}
	s.render(w, http.StatusOK, "list", p)
}

type confirmPage struct {
	frame
	// Back is where Cancel goes.
	Back    string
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
	p, ok := s.view(w, r, sess, nil)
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
	cp := confirmPage{frame: p.frame, Back: "/", Act: act, Fields: c.Fields}
	if q.Get(fieldBack) == backDesktop && c.Name != "" {
		cp.Back = desktopPath(c.Namespace, c.Name)
		c.Fields[fieldBack] = backDesktop
	}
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
// desktops; open goes to the player, or to the start first.
func (s *Server) act(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx := r.Context()
	ns, name := r.PostFormValue("ns"), r.PostFormValue("name")
	uid := types.UID(r.PostFormValue("uid"))
	claim, claimUID := r.PostFormValue("claim"), types.UID(r.PostFormValue("claimuid"))
	var err error
	switch act := r.PathValue("act"); act {
	case actLeave:
		err = s.cfg.Desks.LeaveLine(ctx, sess, ns, claim, claimUID)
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
		s.open(w, r, sess)
		return
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, r, sess, err)
		return
	}
	to := "/"
	// A give back leaves no desktop to come back to.
	if act := r.PathValue("act"); r.PostFormValue(fieldBack) == backDesktop && name != "" &&
		(act == actStart || act == actStop || act == actRestart) {
		to = desktopPath(ns, name)
	}
	http.Redirect(w, r, to+"?"+url.Values{"said": {r.PathValue("act")}}.Encode(), http.StatusSeeOther)
}
