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
	NotReady     = "Not ready"
	restartNote  = "restart requested"
	InSession    = "In session"
	NoSession    = "No session"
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
	Open     bool
	// Clipboard offers copy and paste in the player.
	Clipboard bool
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
}

// View is what the door shows a person.
type View struct {
	User   string
	Rows   []Row
	Offers []Offer
}

// DesktopState is the desktop's phase, verbatim, unless its class is
// missing. A restart asked for is said beside it, never in its place.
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
// be: a missing class rolls out no restart, and a restart never starts
// a stopped desktop.
func RestartHeld(v *vdiv1alpha1.VdiInstance) string {
	if DesktopState(v).Label == ClassMissing {
		return "Its class does not exist: no restart goes in until it does."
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
	return &Claim{
		Name: c.Name, UID: c.UID, Phase: c.Status.Phase, Running: c.Spec.Running == nil || *c.Spec.Running,
		Position: c.Status.Position, Message: c.Status.Message, DesktopName: c.Status.DesktopName,
	}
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
	// No bridge, no browser play: Open would only say so.
	row.Open = running && v.Status.Phase == vdiv1alpha1.PhaseReady && v.Status.Bridge != ""
	row.Clipboard = row.Open && v.Status.Clipboard
	if row.Hint == "" {
		row.Hint = hintOf(v, row.State, running)
	}
	return row, nil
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
		if c.Status.Position > 0 {
			row.Hint = fmt.Sprintf("Number %d in line for a seat.", c.Status.Position)
		}
	case vdiv1alpha1.ClaimRefused:
		row.State = State{Label: string(c.Status.Phase), Tone: ToneDanger}
	default:
		row.State = State{Label: NotReadYet, Tone: ToneNeutral}
		if row.Hint == "" {
			row.Hint = "Its desktop is on its way."
		}
	}
	// On a declared desktop's claim a give back frees nothing.
	row.GiveBack = c.Spec.PoolName != ""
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
	for _, ns := range d.namespaces {
		if !d.Synced(ns) {
			continue
		}
		pools := &vdiv1alpha1.VdiPoolList{}
		if err := d.caches[ns].List(ctx, pools, client.InNamespace(ns)); err != nil {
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
