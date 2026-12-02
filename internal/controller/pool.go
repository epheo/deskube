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

package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

const (
	labelPool  = "vdi.desku.be/pool"
	labelClaim = "vdi.desku.be/claim"
	// The name alone would hand a desktop to a new claim made under the
	// name of a deleted one.
	labelClaimUID = "vdi.desku.be/claim-uid"

	// A desktop's name is its pod's hostname and a label value.
	desktopNameMax = 63

	// DefaultClaimUserRole is config/rbac/vdiclaim_user_role.yaml as
	// config/default deploys it. kustomize prefixes a resource's own
	// name, not a name inside a rule, so the manager's bind rule below
	// spells it whole. TestClaimUserRole holds the file, the prefix, the
	// rule and this name together.
	DefaultClaimUserRole = "deskube-vdiclaim-user-role"
)

var errOtherRole = errors.New("the binding refers to another role")

// A pool's users get the claim verbs from a shipped ClusterRole. The
// manager holds bind on that one name, and so none of create and update
// on claims, which it never uses.
// use on pools it does hold only to grant it: use on one pool takes a
// Role that names the pool, and RBAC lets the manager write into a Role
// only what it holds.
// assign is how config/policy tells it from a person: it stops and
// releases desktops for them.
// seat is how config/policy tells it from everyone else: only who holds
// it writes the labels, owner reference and spec of a pool's desktop.
// No shipped role grants it, and only that policy reads it, so it
// gives nothing else.
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdipools,verbs=get;list;watch;use;assign;seat
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdipools/status,verbs=patch
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdipools/finalizers,verbs=update
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdiclaims,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdiclaims/status,verbs=patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,resourceNames=deskube-vdiclaim-user-role,verbs=bind

// reconcilePool seats a pool's claims on its desktops. One pass serves
// every claim of the pool, in order, so two claims never race for a seat.
func (r *VdiInstanceReconciler) reconcilePool(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	pool := &vdiv1alpha1.VdiPool{}
	err := r.Get(ctx, req.NamespacedName, pool)
	if apierrors.IsNotFound(err) {
		r.quota.done(poolRetry(req.NamespacedName))
		return reconcile.Result{}, r.poolGone(ctx, req.NamespacedName)
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	// Its desktops carry owner references, garbage collection removes them.
	if !pool.DeletionTimestamp.IsZero() {
		r.quota.done(poolRetry(req.NamespacedName))
		return reconcile.Result{}, nil
	}
	result, err := r.servePool(ctx, pool)
	// NotFound: the pool, or a desktop, was deleted since the read.
	if isTransient(err) || apierrors.IsNotFound(err) {
		logf.FromContext(ctx).V(1).Info("retrying after a stale read", "cause", err.Error())
		return reconcile.Result{RequeueAfter: time.Second}, nil
	}
	return result, err
}

func (r *VdiInstanceReconciler) servePool(ctx context.Context, pool *vdiv1alpha1.VdiPool) (reconcile.Result, error) {
	if err := r.ensurePoolRBAC(ctx, pool); err != nil {
		return reconcile.Result{}, err
	}
	err := r.Get(ctx, client.ObjectKey{Name: pool.Spec.ClassName}, &vdiv1alpha1.VdiClass{})
	if client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}
	classFound := err == nil

	s, err := seatPool(ctx, r.Client, pool, classFound)
	if err == nil && s.changes {
		// Past the cache: on a stale read a desktop is handed out twice,
		// one too many is made, or a home is deleted under its claim.
		s, err = seatPool(ctx, r.reader(), pool, classFound)
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	if err := r.reportHeld(ctx, pool, s); err != nil {
		return reconcile.Result{}, err
	}
	if err := r.applySeating(ctx, pool, s); err != nil {
		return reconcile.Result{}, err
	}
	now := metav1.Now()
	for i := range s.seats {
		s.seats[i].used = lastUsed(&s.seats[i], now)
	}
	next, err := r.releaseUnused(ctx, pool, s)
	if err != nil {
		return reconcile.Result{}, err
	}
	for i := range s.seats {
		if err := r.reportSeat(ctx, &s.seats[i]); err != nil {
			return reconcile.Result{}, err
		}
	}
	if s.refused == nil {
		r.quota.done(poolRetry(client.ObjectKeyFromObject(pool)))
	} else if retry := r.quota.next(poolRetry(client.ObjectKeyFromObject(pool))); next == 0 || retry < next {
		next = retry
	}
	return reconcile.Result{RequeueAfter: next}, r.reportPool(ctx, pool, s, classFound)
}

// seat is where one claim stands after a pass.
type seat struct {
	claim *vdiv1alpha1.VdiClaim
	phase vdiv1alpha1.VdiClaimPhase
	// desktop is the one the claim holds or takes. Nil on a Bound seat:
	// one is to be made.
	desktop  *vdiv1alpha1.VdiInstance
	position int32
	reason   string
	message  string
	// used is the claim's status.lastUsed as this pass leaves it.
	used     *metav1.Time
	released bool
	// releaseAt is the claim's status.releaseAt as this pass leaves it.
	releaseAt *metav1.Time
}

// waitRoom leaves a claim waiting for the room a quota did not have.
func (st *seat) waitRoom(q *quotaRefusal, namespace string) {
	st.phase, st.desktop, st.reason, st.message = vdiv1alpha1.ClaimWaiting, nil, q.reason, q.claimMessage(namespace)
}

// seating is one pass's reading of a pool.
type seating struct {
	// refused is a quota's refusal of a desktop this pass made.
	refused *quotaRefusal
	// seats has one entry per live claim, in the pool's order.
	seats []seat
	// warm desktops are held by no claim; remove lists the ones over the
	// count and those whose claim is gone.
	warm, remove []*vdiv1alpha1.VdiInstance
	makeWarm     int
	// leaving desktops are being deleted, or about to be: their seat is
	// not free until their pod and their home are gone.
	leaving int
	// changes says the pass binds, makes or deletes a desktop.
	changes bool
	// binds counts the claims the pass gives a desktop to.
	binds int
}

func (s *seating) discard(d *vdiv1alpha1.VdiInstance) {
	s.remove = append(s.remove, d)
	s.leaving++
}

func (s *seating) count(phase vdiv1alpha1.VdiClaimPhase) int {
	n := 0
	for i := range s.seats {
		if s.seats[i].phase == phase {
			n++
		}
	}
	return n
}

func seatPool(
	ctx context.Context, reader client.Reader, pool *vdiv1alpha1.VdiPool, classFound bool,
) (*seating, error) {
	claims, err := claimsOf(ctx, reader, client.ObjectKeyFromObject(pool))
	if err != nil {
		return nil, err
	}
	desktops := &vdiv1alpha1.VdiInstanceList{}
	err = reader.List(ctx, desktops, client.InNamespace(pool.Namespace), client.MatchingLabels{labelPool: pool.Name})
	if err != nil {
		return nil, err
	}
	return seatClaims(pool, classFound, claims, desktops.Items), nil
}

// seatClaims decides who holds which desktop. A claim keeps the desktop
// it has. A new one takes a warm desktop, else a new one while the pool
// is under its seats, else it waits.
func seatClaims(
	pool *vdiv1alpha1.VdiPool, classFound bool, claims []*vdiv1alpha1.VdiClaim, desktops []vdiv1alpha1.VdiInstance,
) *seating {
	s := &seating{}
	live := make(map[types.UID]bool, len(claims))
	for _, c := range claims {
		live[c.UID] = true
	}
	slices.SortFunc(desktops, func(a, b vdiv1alpha1.VdiInstance) int { return older(&a, &b) })
	held := map[types.UID]*vdiv1alpha1.VdiInstance{}
	for i := range desktops {
		d := &desktops[i]
		uid := types.UID(d.Labels[labelClaimUID])
		switch {
		// A desktop made by hand may carry the label; it is not the pool's.
		case !metav1.IsControlledBy(d, pool):
		case !d.DeletionTimestamp.IsZero():
			s.leaving++
		case uid == "":
			s.warm = append(s.warm, d)
		case !live[uid] || held[uid] != nil:
			s.discard(d)
		default:
			held[uid] = d
		}
	}
	// A ready one saves the person the wait warm desktops are for.
	slices.SortStableFunc(s.warm, func(a, b *vdiv1alpha1.VdiInstance) int {
		return cmp.Compare(btoi(a.Status.Phase != vdiv1alpha1.PhaseReady), btoi(b.Status.Phase != vdiv1alpha1.PhaseReady))
	})

	// creationTimestamp counts in seconds: a claim made in the second of
	// an older one may sort before it. The one that holds a desktop wins.
	winner := map[string]*vdiv1alpha1.VdiClaim{}
	for _, c := range claims {
		if w := winner[c.Spec.User]; w == nil || (held[w.UID] == nil && held[c.UID] != nil) {
			winner[c.Spec.User] = c
		}
	}
	for _, c := range claims {
		// Left by a race, a second desktop of one person would keep its
		// seat for good: nothing else deletes it.
		if d := held[c.UID]; d != nil && winner[c.Spec.User] != c {
			s.discard(d)
			delete(held, c.UID)
		}
	}
	seats, people, makes, queue := int(pool.Spec.Seats), len(held), 0, int32(0)
	for _, c := range claims {
		st := seat{claim: c, phase: vdiv1alpha1.ClaimBound, desktop: held[c.UID]}
		switch w := winner[c.Spec.User]; {
		case w != c:
			st.phase = vdiv1alpha1.ClaimRefused
			st.message = c.Spec.User + " already has claim " + w.Name + " on pool " + pool.Name
		case st.desktop != nil:
		case pool.Spec.Closed:
			queue++
			st.phase, st.position = vdiv1alpha1.ClaimWaiting, queue
			st.message = "pool " + pool.Name + " is closed"
		case people < seats && len(s.warm) > 0:
			st.desktop, s.warm = s.warm[0], s.warm[1:]
			people++
			s.binds++
			s.changes = true
		case classFound && people+len(s.warm)+s.leaving < seats:
			people++
			makes++
			s.binds++
		default:
			queue++
			st.phase, st.position = vdiv1alpha1.ClaimWaiting, queue
			st.message = "every seat of pool " + pool.Name + " is taken"
			if !classFound && people+len(s.warm)+s.leaving < seats {
				st.message = "VdiClass " + pool.Spec.ClassName + " does not exist"
			}
		}
		s.seats = append(s.seats, st)
	}

	warm := int(pool.Spec.Warm)
	if pool.Spec.Closed {
		// Nobody may take one.
		warm = 0
	}
	keep := max(0, min(warm, seats-people-s.leaving))
	if len(s.warm) > keep {
		for _, d := range s.warm[keep:] {
			s.discard(d)
		}
		s.warm = s.warm[:keep]
	} else if classFound {
		s.makeWarm = keep - len(s.warm)
	}
	s.changes = s.changes || makes+s.makeWarm+len(s.remove) > 0
	return s
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// older is the order claims are served in. Names break the ties of a
// creationTimestamp that counts in seconds.
func older(a, b client.Object) int {
	return cmp.Or(
		a.GetCreationTimestamp().Compare(b.GetCreationTimestamp().Time),
		strings.Compare(a.GetName(), b.GetName()),
	)
}

// claimsOf lists the claims that name a pool, in the order they are
// served. A claim being deleted has given its desktop back already.
func claimsOf(ctx context.Context, reader client.Reader, pool client.ObjectKey) ([]*vdiv1alpha1.VdiClaim, error) {
	list := &vdiv1alpha1.VdiClaimList{}
	if err := reader.List(ctx, list, client.InNamespace(pool.Namespace)); err != nil {
		return nil, err
	}
	var claims []*vdiv1alpha1.VdiClaim
	for i := range list.Items {
		if c := &list.Items[i]; c.Spec.PoolName == pool.Name && c.DeletionTimestamp.IsZero() {
			claims = append(claims, c)
		}
	}
	slices.SortFunc(claims, func(a, b *vdiv1alpha1.VdiClaim) int { return older(a, b) })
	return claims, nil
}

func (r *VdiInstanceReconciler) applySeating(ctx context.Context, pool *vdiv1alpha1.VdiPool, s *seating) error {
	for _, d := range s.remove {
		logf.FromContext(ctx).Info("deleting a desktop no claim holds", "desktop", d.Name, "claim", d.Labels[labelClaim])
		// In the foreground: the desktop stays, and its seat with it, until
		// its pod and its home are gone. In the background it would be gone
		// at once, and the next person's pod would start beside the old one.
		err := r.Delete(ctx, d, client.Preconditions{UID: &d.UID},
			client.PropagationPolicy(metav1.DeletePropagationForeground))
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	for i := range s.seats {
		st := &s.seats[i]
		var err error
		switch {
		case st.phase != vdiv1alpha1.ClaimBound:
		case st.desktop == nil && s.refused != nil:
			// The next one would be refused too.
			st.waitRoom(s.refused, pool.Namespace)
		case st.desktop == nil:
			st.desktop, err = r.makeDesktop(ctx, pool, st.claim)
			if s.refused = asQuotaRefusal(err); s.refused != nil {
				err = nil
				st.waitRoom(s.refused, pool.Namespace)
			}
		default:
			err = r.syncDesktop(ctx, pool, st.desktop, st.claim)
		}
		if err != nil {
			return err
		}
	}
	for _, d := range s.warm {
		if err := r.syncDesktop(ctx, pool, d, nil); err != nil {
			return err
		}
	}
	for range s.makeWarm {
		if s.refused != nil {
			break
		}
		d, err := r.makeDesktop(ctx, pool, nil)
		if s.refused = asQuotaRefusal(err); s.refused != nil {
			break
		}
		if err != nil {
			return err
		}
		s.warm = append(s.warm, d)
	}
	if s.refused != nil {
		logf.FromContext(ctx).Info("a quota refused a desktop of the pool", "pool", pool.Name, "detail", s.refused.detail)
	}
	return nil
}

// fillDesktop sets what the pool decides on a desktop, for a claim or,
// with none, warm. The rest stays: its window, and what an admin added.
func (r *VdiInstanceReconciler) fillDesktop(
	pool *vdiv1alpha1.VdiPool, desktop *vdiv1alpha1.VdiInstance, claim *vdiv1alpha1.VdiClaim,
) error {
	labelManaged(desktop, "")
	desktop.Labels[labelPool] = pool.Name
	desktop.Spec.ClassName = pool.Spec.ClassName
	desktop.Spec.IdleTimeout = pool.Spec.IdleTimeout
	desktop.Spec.Running = ptr.To(true)
	if claim != nil {
		desktop.Labels[labelClaim] = claim.Name
		desktop.Labels[labelClaimUID] = string(claim.UID)
		desktop.Spec.Owner = claim.Spec.User
		desktop.Spec.Running = ptr.To(ptr.Deref(claim.Spec.Running, true))
	}
	return controllerutil.SetControllerReference(pool, desktop, r.Scheme)
}

func (r *VdiInstanceReconciler) syncDesktop(
	ctx context.Context, pool *vdiv1alpha1.VdiPool, desktop *vdiv1alpha1.VdiInstance, claim *vdiv1alpha1.VdiClaim,
) error {
	before := desktop.DeepCopy()
	if err := r.fillDesktop(pool, desktop, claim); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(before.ObjectMeta, desktop.ObjectMeta) &&
		equality.Semantic.DeepEqual(before.Spec, desktop.Spec) {
		return nil
	}
	// The lock keeps a desktop two passes read as warm from going to two claims.
	return r.Patch(ctx, desktop, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (r *VdiInstanceReconciler) makeDesktop(
	ctx context.Context, pool *vdiv1alpha1.VdiPool, claim *vdiv1alpha1.VdiClaim,
) (*vdiv1alpha1.VdiInstance, error) {
	generated := metav1.ObjectMeta{Namespace: pool.Namespace, GenerateName: pool.Name + "-"}
	desktop := &vdiv1alpha1.VdiInstance{ObjectMeta: generated}
	if claim != nil && pool.Spec.Assignment != vdiv1alpha1.AssignmentShared {
		desktop.GenerateName, desktop.Name = "", personalName(pool.Name, claim.Spec.User)
	}
	if err := r.fillDesktop(pool, desktop, claim); err != nil {
		return nil, err
	}
	err := r.Create(ctx, desktop)
	if apierrors.IsAlreadyExists(err) && desktop.Name != "" {
		// Another pool's desktop, or one made by hand, holds the name.
		desktop.ObjectMeta = generated
		if err := r.fillDesktop(pool, desktop, claim); err != nil {
			return nil, err
		}
		err = r.Create(ctx, desktop)
	}
	if err != nil {
		return nil, err
	}
	logf.FromContext(ctx).Info("made a desktop", "desktop", desktop.Name, "user", desktop.Spec.Owner)
	return desktop, nil
}

// personalName is <pool>-<user>, the user as a DNS label. A username the
// label does not spell whole ends in a hash of it, so two people never
// share a name.
func personalName(pool, user string) string {
	var b strings.Builder
	dash := false
	for _, c := range strings.ToLower(user) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(c)
			dash = false
			continue
		}
		dash = true
	}
	slug := b.String()
	room := desktopNameMax - len(pool) - 1
	if slug != user || len(slug) > room {
		sum := sha256.Sum256([]byte(user))
		hash := hex.EncodeToString(sum[:4])
		slug = strings.TrimSuffix(slug[:min(len(slug), room-len(hash)-1)], "-")
		slug = strings.TrimPrefix(slug+"-"+hash, "-")
	}
	return pool + "-" + slug
}

// lastUsed is where releaseAfter counts from once the desktop keeps no
// lastActive of its own. The clock starts when the claim gets its
// desktop, and again when the claim's generation moves: its user, or
// the idle stop, started or stopped it. It is stored with
// observedGeneration, in one patch, so a stamp is never lost: a pass
// that fails stamps again, later.
// A stop is dated here, not from when the desktop lost Ready: that may
// be days before its person stopped it.
func lastUsed(st *seat, now metav1.Time) *metav1.Time {
	if st.phase != vdiv1alpha1.ClaimBound || st.desktop == nil {
		return nil
	}
	seen := st.claim.Status
	if seen.LastUsed == nil || seen.DesktopName != st.desktop.Name || seen.ObservedGeneration != st.claim.Generation {
		return &now
	}
	return seen.LastUsed
}

// releaseUnused deletes the Personal claims whose desktop saw no session
// for releaseAfter, and returns when the next one is due.
func (r *VdiInstanceReconciler) releaseUnused(
	ctx context.Context, pool *vdiv1alpha1.VdiPool, s *seating,
) (time.Duration, error) {
	after := ptr.Deref(pool.Spec.ReleaseAfter, metav1.Duration{}).Duration
	if after <= 0 || pool.Spec.Assignment == vdiv1alpha1.AssignmentShared {
		return 0, nil
	}
	var next time.Duration
	for i := range s.seats {
		st := &s.seats[i]
		if st.used == nil {
			continue
		}
		at, counting := releaseAt(st.claim, st.used, st.desktop, after)
		left := time.Until(at)
		if counting {
			st.releaseAt = &metav1.Time{Time: at}
		}
		if counting && left <= 0 {
			var err error
			if st.released, err = r.release(ctx, st, after); err != nil {
				return 0, err
			}
			// Held by a session, or by a Sunshine that does not answer.
			left = requeueReady
		}
		if counting && !st.released && (next == 0 || left < next) {
			next = left
		}
	}
	return next, nil
}

// releaseAt says when a claim gives back a desktop nobody uses, for its
// status and its release alike.
// counting is false while the desktop has a session, and while the claim
// wants it running and it is not Ready: a bad image or a lost node is
// not its person's doing, and nobody loses a home for a desktop they
// could not use. The clock then starts again when the desktop gets
// Ready, which is what the transition of a True condition dates.
// Not Ready is read from the phase: the condition stays True for as
// long as the pod of a desktop that is stopping, which has dropped its
// lastActive already.
func releaseAt(
	claim *vdiv1alpha1.VdiClaim, used *metav1.Time, desktop *vdiv1alpha1.VdiInstance, after time.Duration,
) (at time.Time, counting bool) {
	if desktop.Status.SessionState == sessionBusy {
		return time.Time{}, false
	}
	since := used.Time
	if last := desktop.Status.LastActive; last != nil && last.After(since) {
		since = last.Time
	}
	if ptr.Deref(claim.Spec.Running, true) {
		if desktop.Status.Phase != vdiv1alpha1.PhaseReady {
			return time.Time{}, false
		}
		ready := meta.FindStatusCondition(desktop.Status.Conditions, ConditionReady)
		if ready != nil && ready.Status == metav1.ConditionTrue && ready.LastTransitionTime.After(since) {
			since = ready.LastTransitionTime.Time
		}
	}
	// Whole seconds, as the status stores it: the status names the very
	// time the release acts on, and an unchanged one is no write.
	return since.Add(after).Truncate(time.Second), true
}

// release deletes a claim, and with it a home: it decides on what the
// API server and Sunshine say now, not on what the cache held.
func (r *VdiInstanceReconciler) release(ctx context.Context, st *seat, after time.Duration) (bool, error) {
	claim := &vdiv1alpha1.VdiClaim{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(st.claim), claim); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	desktop := &vdiv1alpha1.VdiInstance{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(st.desktop), desktop); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	// Its user wrote the claim since the cache saw it: the next pass decides.
	if claim.UID != st.claim.UID || claim.Generation != st.claim.Generation {
		return false, nil
	}
	used := st.used
	if kept := claim.Status.LastUsed; kept != nil && kept.After(used.Time) {
		used = kept
	}
	if at, counting := releaseAt(claim, used, desktop, after); !counting || time.Until(at) > 0 {
		return false, nil
	}
	if desktop.Status.Phase == vdiv1alpha1.PhaseReady {
		if reason, _, err := r.sessionHold(ctx, desktop); err != nil || reason != "" {
			return false, err
		}
	}
	logf.FromContext(ctx).Info("no session for releaseAfter, deleting the claim",
		"claim", claim.Name, "desktop", desktop.Name, "releaseAfter", after, "lastUsed", used)
	// Not the claim its user starts while this runs.
	err := r.Delete(ctx, claim, client.Preconditions{UID: &claim.UID, ResourceVersion: &claim.ResourceVersion})
	return true, client.IgnoreNotFound(err)
}

func (r *VdiInstanceReconciler) reportSeat(ctx context.Context, st *seat) error {
	if st.released {
		return nil
	}
	want := vdiv1alpha1.VdiClaimStatus{
		Phase: st.phase, Position: st.position, Reason: st.reason, Message: st.message,
		ObservedGeneration: st.claim.Generation, LastUsed: st.used, ReleaseAt: st.releaseAt,
	}
	if st.desktop != nil {
		want.DesktopName = st.desktop.Name
		if reason, message := quotaOf(st.desktop); reason != "" {
			want.Reason, want.Message = reason, message
		}
	}
	return r.setClaimStatus(ctx, st.claim, want)
}

func (r *VdiInstanceReconciler) setClaimStatus(
	ctx context.Context, claim *vdiv1alpha1.VdiClaim, want vdiv1alpha1.VdiClaimStatus,
) error {
	if equality.Semantic.DeepEqual(claim.Status, want) {
		return nil
	}
	before := claim.DeepCopy()
	claim.Status = want
	return client.IgnoreNotFound(r.Status().Patch(ctx, claim, client.MergeFrom(before)))
}

// reportHeld writes status.held before a claim is bound: config/policy
// reads it to refuse deleting a pool that holds desktops. Written
// after, a delete that read the old count would pass, and the garbage
// collector take the desktop just given.
// The API server checks a delete against the pool as stored, in one
// compare and swap. The lock does the same for this write: a delete
// that came first fails it, and nothing is bound.
// Sent even when the count stands: the cache may hold a count the pool
// no longer has.
func (r *VdiInstanceReconciler) reportHeld(ctx context.Context, pool *vdiv1alpha1.VdiPool, s *seating) error {
	if s.binds == 0 {
		return nil
	}
	before := pool.DeepCopy()
	pool.Status.Held = int32(s.count(vdiv1alpha1.ClaimBound))
	return r.Status().Patch(ctx, pool, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (r *VdiInstanceReconciler) reportPool(
	ctx context.Context, pool *vdiv1alpha1.VdiPool, s *seating, classFound bool,
) error {
	before := pool.DeepCopy()
	status := &pool.Status
	*status = vdiv1alpha1.VdiPoolStatus{
		ObservedGeneration: pool.Generation,
		Held:               int32(s.count(vdiv1alpha1.ClaimBound)),
		Warm:               int32(len(s.warm)),
		Waiting:            int32(s.count(vdiv1alpha1.ClaimWaiting)),
		Conditions:         status.Conditions,
	}
	status.Free = max(0, pool.Spec.Seats-status.Held-status.Warm-int32(s.leaving))
	desktops := slices.Clone(s.warm)
	for i := range s.seats {
		if d := s.seats[i].desktop; d != nil {
			desktops = append(desktops, d)
			if !ptr.Deref(d.Spec.Running, true) {
				status.Stopped++
			}
		}
	}
	for _, d := range desktops {
		if d.Status.Phase == vdiv1alpha1.PhaseReady {
			status.Ready++
		}
		if d.Status.SessionState == sessionBusy {
			status.InSession++
		}
	}
	ready := metav1.Condition{
		Type: ConditionReady, Status: metav1.ConditionTrue, Reason: "ClassFound", ObservedGeneration: pool.Generation,
	}
	if !classFound {
		ready.Status, ready.Reason = metav1.ConditionFalse, "ClassNotFound"
		ready.Message = "VdiClass " + pool.Spec.ClassName + " does not exist"
	}
	meta.SetStatusCondition(&status.Conditions, ready)
	if equality.Semantic.DeepEqual(before.Status, pool.Status) {
		return nil
	}
	return r.Status().Patch(ctx, pool, client.MergeFrom(before))
}

// poolGone deletes the claims of a pool that no longer exists. Under
// config/policy those hold nothing, unless the namespace goes too.
// A claim no pool ever saw is kept and says why it waits: its pool may
// be yet to come.
// So is a claim whose desktop outlived the pool, orphaned or not yet
// collected: the claim is its person's record of the desktop. It goes
// once the desktop does.
func (r *VdiInstanceReconciler) poolGone(ctx context.Context, pool client.ObjectKey) error {
	claims, err := claimsOf(ctx, r.Client, pool)
	if err != nil || len(claims) == 0 {
		return err
	}
	// Past the cache: it may hold a claim before the pool the claim names.
	err = r.reader().Get(ctx, pool, &vdiv1alpha1.VdiPool{})
	if !apierrors.IsNotFound(err) {
		return err
	}
	gone := "VdiPool " + pool.Name + " does not exist"
	for _, claim := range claims {
		outlived, err := r.outlived(ctx, claim)
		if err != nil {
			return err
		}
		switch {
		case claim.Status.ObservedGeneration == 0:
			err = r.setClaimStatus(ctx, claim, vdiv1alpha1.VdiClaimStatus{Phase: vdiv1alpha1.ClaimWaiting, Message: gone})
		case outlived:
			kept := claim.Status
			kept.Message, kept.ReleaseAt = gone, nil
			err = r.setClaimStatus(ctx, claim, kept)
		default:
			logf.FromContext(ctx).Info("the pool is gone, deleting its claim", "claim", claim.Name)
			err = client.IgnoreNotFound(r.Delete(ctx, claim, client.Preconditions{UID: &claim.UID}))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// outlived says the desktop a claim's status names is there, and not
// being deleted. Past the cache: one that missed the desktop would cost
// its person the claim.
func (r *VdiInstanceReconciler) outlived(ctx context.Context, claim *vdiv1alpha1.VdiClaim) (bool, error) {
	if claim.Status.DesktopName == "" {
		return false, nil
	}
	desktop := &vdiv1alpha1.VdiInstance{}
	err := r.reader().Get(ctx, client.ObjectKey{Name: claim.Status.DesktopName, Namespace: claim.Namespace}, desktop)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return desktop.DeletionTimestamp.IsZero(), nil
}

// ensurePoolRBAC entitles the pool's subjects: use on this pool, through
// a Role that names it, and the claim verbs, through the shipped
// ClusterRole. RBAC cannot keep a person to their own claims, nor a
// claim to the pools its maker may use: config/policy does both.
func (r *VdiInstanceReconciler) ensurePoolRBAC(ctx context.Context, pool *vdiv1alpha1.VdiPool) error {
	users := metav1.ObjectMeta{Name: pool.Name + "-users", Namespace: pool.Namespace}
	claims := metav1.ObjectMeta{Name: pool.Name + "-claims", Namespace: pool.Namespace}
	role := &rbacv1.Role{ObjectMeta: users}
	if len(pool.Spec.Subjects) == 0 {
		// Its users are entitled elsewhere, by a platform for one. A
		// binding of nobody would still say DeskuBe decides who they are.
		return r.deleteOwned(ctx, pool,
			&rbacv1.RoleBinding{ObjectMeta: claims}, &rbacv1.RoleBinding{ObjectMeta: users}, role)
	}
	if _, err := r.createOrUpdate(ctx, role, func() error {
		labelManaged(role, "")
		role.Labels[labelPool] = pool.Name
		role.Rules = []rbacv1.PolicyRule{{
			APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdipools"},
			ResourceNames: []string{pool.Name}, Verbs: []string{"use"},
		}}
		return controllerutil.SetControllerReference(pool, role, r.Scheme)
	}); err != nil {
		return err
	}
	if err := r.bindSubjects(ctx, pool, users, "Role", role.Name); err != nil {
		return err
	}
	return r.bindSubjects(ctx, pool, claims, "ClusterRole", r.claimUserRole())
}

func (r *VdiInstanceReconciler) claimUserRole() string {
	return cmp.Or(r.ClaimUserRole, DefaultClaimUserRole)
}

func (r *VdiInstanceReconciler) bindSubjects(
	ctx context.Context, pool *vdiv1alpha1.VdiPool, named metav1.ObjectMeta, kind, role string,
) error {
	ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: role}
	binding := &rbacv1.RoleBinding{ObjectMeta: named}
	_, err := r.createOrUpdate(ctx, binding, func() error {
		if binding.UID != "" && binding.RoleRef != ref {
			return errOtherRole
		}
		labelManaged(binding, "")
		binding.Labels[labelPool] = pool.Name
		binding.Subjects = nil
		for _, s := range pool.Spec.Subjects {
			// The group the API server would default, spelled out: an
			// unchanged pool then writes nothing.
			binding.Subjects = append(binding.Subjects, rbacv1.Subject{Kind: s.Kind, APIGroup: rbacv1.GroupName, Name: s.Name})
		}
		binding.RoleRef = ref
		return controllerutil.SetControllerReference(pool, binding, r.Scheme)
	})
	if errors.Is(err, errOtherRole) {
		// A binding keeps its role for life. Made for the role the manager
		// was told before, it is deleted, and made again on the pass its
		// deletion brings.
		return r.deleteOwned(ctx, pool, binding)
	}
	return err
}

// poolOf names the pool that made a desktop, empty for one made by hand.
// Any version of the group, as config/policy reads it.
func poolOf(vdi *vdiv1alpha1.VdiInstance) string {
	ref := metav1.GetControllerOf(vdi)
	if ref == nil || ref.Kind != "VdiPool" || !strings.HasPrefix(ref.APIVersion, vdiv1alpha1.GroupVersion.Group+"/") {
		return ""
	}
	return ref.Name
}

// pooledBy names the pool a desktop counts as its, by its controller
// reference or by its pool label alone: only the manager, which holds
// seat on the pool, writes either. The owner grants policy asks no claim verb for such a
// desktop because the manager binds none there: the two must read the
// same desktops so. One orphaned with its pool keeps the label, and the
// garbage collector that orphans it is asked no claim verb.
func pooledBy(vdi *vdiv1alpha1.VdiInstance) string {
	return cmp.Or(poolOf(vdi), vdi.Labels[labelPool])
}

// holder returns the claim that holds a pool's desktop, nil when none
// does. The claim's status, which only the manager writes, must name
// the desktop: a label alone is no proof.
func (r *VdiInstanceReconciler) holder(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (*vdiv1alpha1.VdiClaim, error) {
	pool, name := poolOf(vdi), vdi.Labels[labelClaim]
	if pool == "" || name == "" {
		return nil, nil
	}
	claim := &vdiv1alpha1.VdiClaim{}
	err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: vdi.Namespace}, claim)
	if err != nil || !claim.DeletionTimestamp.IsZero() ||
		claim.Status.DesktopName != vdi.Name || claim.Spec.PoolName != pool {
		return nil, client.IgnoreNotFound(err)
	}
	return claim, nil
}

// idleClaim writes an idle stop where the person writes their own start
// and stop: on the claim. A Shared desktop goes back to the pool instead.
func (r *VdiInstanceReconciler) idleClaim(ctx context.Context, vdi *vdiv1alpha1.VdiInstance, idle time.Duration) error {
	claim, err := r.holder(ctx, vdi)
	if err != nil || claim == nil {
		return err
	}
	log := logf.FromContext(ctx).WithValues("claim", claim.Name, "idleTimeout", idle)
	pool := &vdiv1alpha1.VdiPool{}
	if err := r.Get(ctx, client.ObjectKey{Name: claim.Spec.PoolName, Namespace: vdi.Namespace}, pool); err != nil {
		return client.IgnoreNotFound(err)
	}
	if pool.Spec.Assignment == vdiv1alpha1.AssignmentShared {
		log.Info("idle timeout reached, giving the desktop back")
		return client.IgnoreNotFound(r.Delete(ctx, claim, client.Preconditions{UID: &claim.UID}))
	}
	if !ptr.Deref(claim.Spec.Running, true) {
		return nil
	}
	log.Info("idle timeout reached, stopping the claim")
	return r.stopClaim(ctx, claim)
}

func (r *VdiInstanceReconciler) stopClaim(ctx context.Context, claim *vdiv1alpha1.VdiClaim) error {
	stopped := client.MergeFrom(claim.DeepCopy())
	claim.Spec.Running = ptr.To(false)
	return r.Patch(ctx, claim, stopped)
}

// poolOfClaim names the pool a claim event concerns. A desktop's claim
// names none: served as a pool named "", it would pass for the claim of
// a pool that is gone, and be deleted.
func poolOfClaim(_ context.Context, obj client.Object) []reconcile.Request {
	claim := obj.(*vdiv1alpha1.VdiClaim)
	if claim.Spec.PoolName == "" {
		return nil
	}
	pool := types.NamespacedName{Name: claim.Spec.PoolName, Namespace: claim.Namespace}
	return []reconcile.Request{{NamespacedName: pool}}
}

// poolsOfClass names the pools that wait for a class or follow it.
func (r *VdiInstanceReconciler) poolsOfClass(ctx context.Context, class client.Object) []reconcile.Request {
	pools := &vdiv1alpha1.VdiPoolList{}
	if err := r.List(ctx, pools); err != nil {
		logf.FromContext(ctx).Error(err, "cannot list the pools of a class", "class", class.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range pools.Items {
		if pools.Items[i].Spec.ClassName == class.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pools.Items[i])})
		}
	}
	return requests
}
