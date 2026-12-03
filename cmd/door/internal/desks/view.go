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

package desks

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// Tones colour a state.
const (
	ToneOK      = "ok"
	ToneInfo    = "info"
	ToneWarn    = "warn"
	ToneDanger  = "danger"
	ToneNeutral = "neutral"
)

// Words of states the phase does not carry.
const (
	NotReadYet   = "Not read yet"
	ClassMissing = "Class missing"
	// Its RuntimeClass does not exist; the status does not name it.
	RuntimeMissing = "Runtime missing"
	// The namespace's quota has no room: it starts once there is.
	WaitingForRoom = "Waiting for room"
	NotReady       = "Not ready"
	restartNote    = "restart requested"
	InSession      = "In session"
	NoSession      = "No session"
)

// State is how a desktop, claim or pool stands, in DeskuBe's words.
type State struct {
	Label   string
	Tone    string
	Note    string
	Message string
}

// Claim is the caller's claim a row acts on.
type Claim struct {
	Name     string
	UID      types.UID
	Phase    vdiv1alpha1.VdiClaimPhase
	Running  bool
	Position int32
	Message  string
	// DesktopName is the desktop the claim holds, as its status says.
	DesktopName string
	// ReleaseAt is when its pool deletes it, its desktop and its home,
	// zero while nothing would.
	ReleaseAt time.Time
}

// Step states.
const (
	StepDone   = "done"
	StepNow    = "now"
	StepTodo   = "todo"
	StepFailed = "failed"
)

// Step is one step of a start, as the claim's and the desktop's status
// say it. Since and Until are zero where no status dates them: the door
// shows no time it made up.
type Step struct {
	Label string
	State string
	Note  string
	Since time.Time
	Until time.Time
}

// Row is one desktop of the caller's, or one claim of theirs that holds
// none yet. Each carries the acts it offers now.
type Row struct {
	Namespace  string
	Name       string
	UID        types.UID
	Pool       string
	Assignment vdiv1alpha1.PoolAssignment
	Claim      *Claim
	State      State
	Session    string
	Hint       string

	Start    bool
	Stop     bool
	Restart  bool
	GiveBack bool
	// Open is the row's one Open: it plays a Ready desktop, and starts
	// any other first. Never without a bridge: it would only say so.
	Open bool
	// Ready plays at once: running, and its phase Ready.
	Ready bool
	// Line is a pool's claim that waits for a seat: Leave the line
	// deletes it, and nothing else goes.
	Line bool
	// Problem is what the person sends an admin when it cannot start:
	// the object's own status, in its words.
	Problem string
	// Clipboard offers copy and paste in the player.
	Clipboard bool

	// StopAt is when the idle stop acts, zero while it would not. On a
	// Shared pool it gives the desktop back: IdleGivesBack.
	StopAt        time.Time
	IdleGivesBack bool
	// SessionSince is when its session began; FreeSince when it last had
	// one, or got Ready, while it has none.
	SessionSince time.Time
	FreeSince    time.Time
	// Steps are how its start stands.
	Steps []Step
}

// Offer is a pool the caller may use.
type Offer struct {
	Namespace  string
	Name       string
	Assignment vdiv1alpha1.PoolAssignment
	State      State
	Closed     bool
	// Claimable needs use on the pool and create on claims: the button
	// never leads to a refusal RBAC would give.
	Claimable bool
	Hint      string
	// Counted is a pool the caller may get: Free, the seats a claim may
	// take now, shows only then. use is no get.
	Counted bool
	Free    int32
}

// View is what the door shows a person.
type View struct {
	User   string
	Rows   []Row
	Offers []Offer
}

// DesktopState is the desktop's phase, verbatim, unless its class or
// its runtime is missing. A restart asked for is said beside it, never
// in its place.
func DesktopState(v *vdiv1alpha1.VdiInstance) State {
	s := State{}
	if a := v.Annotations[annotationRestart]; a != "" && a != v.Status.Restart {
		s.Note = restartNote
	}
	ready := meta.FindStatusCondition(v.Status.Conditions, "Ready")
	if ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason == "ClassNotFound" {
		s.Label, s.Tone = ClassMissing, ToneDanger
		s.Message = "Its class does not exist: an admin makes it."
		return s
	}
	if ready != nil && ready.Status == metav1.ConditionFalse && ready.Reason == "RuntimeClassNotFound" {
		s.Label, s.Tone = RuntimeMissing, ToneDanger
		s.Message = "Its runtime does not exist: it starts once an admin makes it."
		return s
	}
	if c := meta.FindStatusCondition(v.Status.Conditions, "PodReady"); c != nil && c.Status == metav1.ConditionFalse &&
		c.Reason == quotaExceeded {
		s.Label, s.Tone, s.Message = WaitingForRoom, ToneWarn, c.Message
		return s
	}
	s.Label = string(v.Status.Phase)
	switch v.Status.Phase {
	case "":
		s.Label, s.Tone = NotReadYet, ToneNeutral
	case vdiv1alpha1.PhaseReady:
		s.Tone = ToneOK
	case vdiv1alpha1.PhaseStopped:
		s.Tone = ToneNeutral
	case vdiv1alpha1.PhaseFailed:
		s.Tone = ToneDanger
		for _, c := range v.Status.Conditions {
			if c.Status == metav1.ConditionFalse && c.Message != "" {
				s.Message = c.Message
				break
			}
		}
	default:
		s.Tone = ToneInfo
	}
	return s
}

// RestartHeld is why a desktop is not restarted now, empty when it may
// be: a missing class or runtime rolls out no restart, and a restart
// never starts a stopped desktop.
func RestartHeld(v *vdiv1alpha1.VdiInstance) string {
	switch DesktopState(v).Label {
	case ClassMissing:
		return "Its class does not exist: no restart goes in until it does."
	case RuntimeMissing:
		return "Its runtime does not exist: no restart goes in until it does."
	}
	if v.Status.Phase == vdiv1alpha1.PhaseReady || v.Status.Phase == vdiv1alpha1.PhaseStarting {
		return ""
	}
	return "Only a starting or ready desktop restarts."
}

func sessionOf(v *vdiv1alpha1.VdiInstance) string {
	if v.Status.Phase != vdiv1alpha1.PhaseReady {
		return ""
	}
	switch v.Status.SessionState {
	case "busy":
		return InSession
	case "free":
		return NoSession
	}
	return ""
}

func claimOf(c *vdiv1alpha1.VdiClaim) *Claim {
	out := &Claim{
		Name: c.Name, UID: c.UID, Phase: c.Status.Phase, Running: c.Spec.Running == nil || *c.Spec.Running,
		Position: c.Status.Position, Message: c.Status.Message, DesktopName: c.Status.DesktopName,
	}
	if c.Status.ReleaseAt != nil {
		out.ReleaseAt = c.Status.ReleaseAt.Time
	}
	return out
}

// Read is the caller's view: their claims and desktops, each after a
// get by name as them, and the pools they may use.
func (d *Desks) Read(ctx context.Context, c Caller) (*View, error) {
	token, cl, err := d.as(ctx, c)
	if err != nil {
		return nil, err
	}
	user := c.Username()
	all, err := d.claimsOf(ctx, user)
	if err != nil {
		return nil, err
	}
	var claims []vdiv1alpha1.VdiClaim
	for i := range all {
		ok, err := d.shown(ctx, token, cl, "get", "vdiclaims", all[i].Namespace, all[i].Name)
		if err != nil {
			return nil, err
		}
		if ok {
			claims = append(claims, all[i])
		}
	}
	desktops, err := d.desktopsOf(ctx, user)
	if err != nil {
		return nil, err
	}
	view := &View{User: user}
	used := map[types.UID]bool{}
	for i := range desktops {
		row, err := d.desktopRow(ctx, token, cl, &desktops[i], claims, used)
		if err != nil {
			return nil, err
		}
		if row != nil {
			view.Rows = append(view.Rows, *row)
		}
	}
	for i := range claims {
		if !used[claims[i].UID] {
			view.Rows = append(view.Rows, claimRow(&claims[i]))
		}
	}
	view.Offers, err = d.offers(ctx, token, cl, all)
	if err != nil {
		return nil, err
	}
	return view, nil
}

func (d *Desks) desktopRow(
	ctx context.Context, token string, cl client.Client, v *vdiv1alpha1.VdiInstance,
	claims []vdiv1alpha1.VdiClaim, used map[types.UID]bool,
) (*Row, error) {
	var acting *vdiv1alpha1.VdiClaim
	pool := pooledBy(v)
	for i := range claims {
		c := &claims[i]
		if c.Namespace != v.Namespace || used[c.UID] {
			continue
		}
		if pool != "" && holds(c, v) {
			acting = c
			break
		}
		// The operator serves the owner's oldest claim and refuses the
		// others: claims are sorted oldest first.
		if pool == "" && c.Spec.DesktopName == v.Name && (acting == nil || acting.Status.Phase == vdiv1alpha1.ClaimRefused) {
			acting = c
		}
	}
	// A pool's desktop shows through the claim that holds it: a person
	// dropped from the pool, who may no longer get the claim, sees neither.
	if pool != "" && acting == nil {
		return nil, nil
	}
	ok, err := d.shown(ctx, token, cl, "get", "vdiinstances", v.Namespace, v.Name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	if acting != nil {
		used[acting.UID] = true
	}
	row := &Row{
		Namespace: v.Namespace, Name: v.Name, UID: v.UID, Pool: pool,
		State: DesktopState(v), Session: sessionOf(v),
	}
	if acting != nil {
		row.Claim = claimOf(acting)
	}
	row.Restart = RestartHeld(v) == ""
	running := v.Spec.Running == nil || *v.Spec.Running
	switch {
	case pool != "":
		if p := d.poolOf(ctx, v.Namespace, pool); p != nil {
			row.Assignment = assignmentOf(p)
		}
		running = row.Claim.Running
		row.Start, row.Stop, row.GiveBack = !running, running, true
	case !running:
		row.Hint = "An admin turned it off: an admin turns it on."
	case row.Claim != nil && row.Claim.Phase != vdiv1alpha1.ClaimRefused:
		running = row.Claim.Running
		row.Start, row.Stop = !running, running
	default:
		running = v.Status.IdleStopped == nil
		if row.Claim != nil {
			row.Hint = row.Claim.Message
		}
		row.Start, row.Stop = !running, running
	}
	playable(row, v, running)
	row.Steps = stepsOf(v, acting, pool != "", running)
	if row.Hint == "" {
		row.Hint = hintOf(v, row.State, running)
	}
	return row, nil
}

// playable says how row plays: Open, at once or once started, or what
// to send an admin; and when, from its desktop's status, it stops.
func playable(row *Row, v *vdiv1alpha1.VdiInstance, running bool) {
	row.Ready = running && v.Status.Phase == vdiv1alpha1.PhaseReady
	failed := row.State.Tone == ToneDanger
	// No bridge, no browser play: Open would only say so.
	row.Open = v.Status.Bridge != "" && !failed && (running || row.Start)
	row.Clipboard = row.Ready && v.Status.Bridge != "" && v.Status.Clipboard
	if failed {
		row.Problem = problemOf(v)
	}
	if !row.Ready {
		return
	}
	if v.Status.StopAt != nil {
		row.StopAt = v.Status.StopAt.Time
		row.IdleGivesBack = row.Assignment == vdiv1alpha1.AssignmentShared
	}
	switch {
	case v.Status.SessionState == sessionBusy && v.Status.SessionSince != nil:
		row.SessionSince = v.Status.SessionSince.Time
	case v.Status.SessionState == sessionFree && v.Status.LastActive != nil:
		row.FreeSince = v.Status.LastActive.Time
	}
}

// Sunshine's session states, as the manager writes them.
const (
	sessionBusy = "busy"
	sessionFree = "free"
)

// The manager's reason for a desktop or a claim its namespace's quota
// has no room for. Its message names the kinds of resource alone.
const quotaExceeded = "QuotaExceeded"

// problemOf is what a desktop that cannot start says of itself: the
// condition that is False and says why.
func problemOf(v *vdiv1alpha1.VdiInstance) string {
	head := "Desktop " + v.Namespace + "/" + v.Name
	for _, t := range []string{"PodReady", "Ready"} {
		if c := meta.FindStatusCondition(v.Status.Conditions, t); c != nil && c.Status == metav1.ConditionFalse &&
			c.Message != "" {
			return head + ", " + c.Reason + ": " + c.Message
		}
	}
	for _, c := range v.Status.Conditions {
		if c.Status == metav1.ConditionFalse && c.Message != "" {
			return head + ", " + c.Reason + ": " + c.Message
		}
	}
	return head + ", phase " + string(v.Status.Phase) + "."
}

// seatOf is a pool's claim's seat as a step, and whether it holds one.
func seatOf(v *vdiv1alpha1.VdiInstance, c *vdiv1alpha1.VdiClaim) (Step, bool) {
	seat := Step{Label: "A seat for you", State: StepNow, Since: c.CreationTimestamp.Time}
	switch {
	case c.Status.Phase == vdiv1alpha1.ClaimRefused:
		seat.State, seat.Note = StepFailed, c.Status.Message
	case c.Status.Reason == quotaExceeded && c.Status.DesktopName == "":
		seat.Note = "waiting for room in the quota"
	case c.Status.DesktopName != "" && v != nil:
		seat.State = StepDone
		// lastUsed dates the seat only on a claim never started or
		// stopped since: on a later one it dates that.
		if c.Generation == 1 && c.Status.ObservedGeneration == 1 && c.Status.LastUsed != nil {
			seat.Until = c.Status.LastUsed.Time
		} else {
			seat.Since = time.Time{}
		}
		return seat, true
	case c.Status.Position > 0:
		seat.Note = Ordinal(c.Status.Position) + " in line"
	}
	return seat, false
}

// stepsOf is a start as status says it: the claim's seat, the desktop's
// phase until its pod is ready, then until it is Ready. Connecting the
// browser is the player's, once it opens.
func stepsOf(v *vdiv1alpha1.VdiInstance, c *vdiv1alpha1.VdiClaim, pooled, running bool) []Step {
	var out []Step
	seated := !pooled
	if pooled && c != nil {
		var seat Step
		seat, seated = seatOf(v, c)
		out = append(out, seat)
	}
	start := Step{Label: "Starting the desktop", State: StepTodo}
	ready := Step{Label: "Ready to stream", State: StepTodo}
	connect := Step{Label: "Connecting this browser", State: StepTodo}
	if !seated || v == nil {
		return append(out, start, ready, connect)
	}
	switch {
	case !pooled && c != nil && c.Generation == 1 && (c.Spec.Running == nil || *c.Spec.Running):
		// A claim made to start it, never changed since.
		start.Since = c.CreationTimestamp.Time
	case pooled && c != nil && c.Status.ObservedGeneration == c.Generation && c.Status.LastUsed != nil:
		// When it got its desktop, or was last started.
		start.Since = c.Status.LastUsed.Time
	}
	podReady := meta.FindStatusCondition(v.Status.Conditions, "PodReady")
	isReady := meta.FindStatusCondition(v.Status.Conditions, "Ready")
	state := DesktopState(v)
	switch {
	case state.Tone == ToneDanger:
		start.State, start.Note = StepFailed, state.Label
	case !running:
		start.Note = string(vdiv1alpha1.PhaseStopped)
	case podReady != nil && podReady.Status == metav1.ConditionTrue:
		start.State, start.Until = StepDone, podReady.LastTransitionTime.Time
		ready.State, ready.Since = StepNow, podReady.LastTransitionTime.Time
		if v.Status.Phase == vdiv1alpha1.PhaseReady {
			ready.State = StepDone
			if isReady != nil && isReady.Status == metav1.ConditionTrue {
				ready.Until = isReady.LastTransitionTime.Time
			}
		}
	default:
		start.State, start.Note = StepNow, state.Label
	}
	// A pod ready before this start began is a former one's.
	if !start.Until.IsZero() && start.Until.Before(start.Since) {
		start.Since, start.Until = time.Time{}, time.Time{}
	}
	return append(out, start, ready, connect)
}

// Ordinal is n as a place in line: 1st, 2nd, 3rd, 4th, 11th, 21st.
func Ordinal(n int32) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("%d%s", n, suffix)
}

func hintOf(v *vdiv1alpha1.VdiInstance, s State, running bool) string {
	switch {
	case s.Message != "":
		return s.Message
	case v.Status.Phase == vdiv1alpha1.PhaseStopped || !running:
		return "Your files are kept. Open apps were closed."
	case v.Status.Phase == vdiv1alpha1.PhaseReady:
		return ""
	}
	return "It opens once Ready."
}

func claimRow(c *vdiv1alpha1.VdiClaim) Row {
	name := c.Status.DesktopName
	if name == "" {
		name = c.Spec.DesktopName
	}
	row := Row{Namespace: c.Namespace, Name: name, Pool: c.Spec.PoolName, Claim: claimOf(c), Hint: c.Status.Message}
	switch c.Status.Phase {
	case vdiv1alpha1.ClaimWaiting:
		row.State = State{Label: string(c.Status.Phase), Tone: ToneWarn}
		row.Line = c.Spec.PoolName != "" && c.Status.DesktopName == ""
		switch {
		case c.Status.Reason == quotaExceeded:
			row.State.Label = WaitingForRoom
		case row.Line && c.Status.Position > 0:
			row.State.Label = Ordinal(c.Status.Position) + " in line"
			row.Hint = "Every seat is taken. When one frees up, it starts for you."
		}
	case vdiv1alpha1.ClaimRefused:
		row.State = State{Label: string(c.Status.Phase), Tone: ToneDanger}
		row.Problem = "Claim " + c.Namespace + "/" + c.Name + ", Refused: " + c.Status.Message
	default:
		row.State = State{Label: NotReadYet, Tone: ToneNeutral}
		if row.Hint == "" {
			row.Hint = "Its desktop is on its way."
		}
		// Its desktop is yet to come: Open waits for it.
		row.Open = c.Spec.PoolName != ""
	}
	// On a declared desktop's claim a give back frees nothing.
	row.GiveBack = c.Spec.PoolName != ""
	row.Steps = stepsOf(nil, c, c.Spec.PoolName != "", true)
	return row
}

func assignmentOf(p *vdiv1alpha1.VdiPool) vdiv1alpha1.PoolAssignment {
	if p.Spec.Assignment == "" {
		return vdiv1alpha1.AssignmentPersonal
	}
	return p.Spec.Assignment
}

func (d *Desks) poolOf(ctx context.Context, ns, name string) *vdiv1alpha1.VdiPool {
	p := &vdiv1alpha1.VdiPool{}
	if ok, _ := d.cached(ctx, ns, name, p); !ok {
		return nil
	}
	return p
}

// PoolState reads a pool's Ready condition. Closed is a choice, said
// apart.
func PoolState(p *vdiv1alpha1.VdiPool) State {
	ready := meta.FindStatusCondition(p.Status.Conditions, "Ready")
	switch {
	case ready == nil || ready.Status == metav1.ConditionUnknown:
		return State{Label: NotReadYet, Tone: ToneNeutral}
	case ready.Status == metav1.ConditionFalse && ready.Reason == "ClassNotFound":
		return State{Label: ClassMissing, Tone: ToneDanger}
	case ready.Status == metav1.ConditionFalse:
		return State{Label: NotReady, Tone: ToneWarn}
	}
	return State{Label: string(vdiv1alpha1.PhaseReady), Tone: ToneOK}
}

// offers are the pools the caller may use and holds no claim on. Of a
// pool they show only what a claim needs: they hold use on it, not get.
func (d *Desks) offers(
	ctx context.Context, token string, cl client.Client, claims []vdiv1alpha1.VdiClaim,
) ([]Offer, error) {
	held := map[types.NamespacedName]bool{}
	for _, c := range claims {
		if c.Spec.PoolName != "" {
			held[types.NamespacedName{Namespace: c.Namespace, Name: c.Spec.PoolName}] = true
		}
	}
	var out []Offer
	for _, nc := range d.synced() {
		ns := nc.ns
		pools := &vdiv1alpha1.VdiPoolList{}
		if err := nc.List(ctx, pools, client.InNamespace(ns)); err != nil {
			return nil, err
		}
		var mayClaim *bool
		for i := range pools.Items {
			p := &pools.Items[i]
			if held[types.NamespacedName{Namespace: ns, Name: p.Name}] || !p.DeletionTimestamp.IsZero() {
				continue
			}
			use, err := d.shown(ctx, token, cl, "use", "vdipools", ns, p.Name)
			if err != nil {
				return nil, err
			}
			if !use {
				continue
			}
			if mayClaim == nil {
				ok, err := d.shown(ctx, token, cl, "create", "vdiclaims", ns, "")
				if err != nil {
					return nil, err
				}
				mayClaim = &ok
			}
			o := Offer{Namespace: ns, Name: p.Name, Assignment: assignmentOf(p), State: PoolState(p), Closed: p.Spec.Closed}
			// A count is the pool's status: shown to its readers alone.
			counted, err := d.shown(ctx, token, cl, "get", "vdipools", ns, p.Name)
			if err != nil {
				return nil, err
			}
			if counted {
				// A claim takes a warm desktop first, else a free seat.
				o.Counted, o.Free = true, p.Status.Free+p.Status.Warm
			}
			switch {
			case o.Closed:
				o.Hint = "Closed: it gives no new desktop."
			case !*mayClaim:
				o.Hint = "You may use this pool, but not claim here: an admin grants it."
			default:
				o.Claimable = true
			}
			out = append(out, o)
		}
	}
	return out, nil
}
