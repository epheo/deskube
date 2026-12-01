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

package desks_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

// eventually retries check until it passes or 30 seconds go by.
func eventually(t *testing.T, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type door struct {
	desks *desks.Desks
	store *auth.Store
}

func newDoor(t *testing.T) *door {
	t.Helper()
	return newDoorTTL(t, 200*time.Millisecond)
}

// newDoorTTL is a door that keeps each right it was told for ttl.
func newDoorTTL(t *testing.T, ttl time.Duration) *door {
	t.Helper()
	d, err := desks.New(doorCfg, scheme, []string{pools, declared}, ttl)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = d.Start(ctx) }()
	if !d.WaitForSync(ctx) {
		t.Fatal("the door's cache did not sync with the door's own rights")
	}
	keys, err := auth.NewKeys(auth.RandomSecret())
	if err != nil {
		t.Fatal(err)
	}
	return &door{desks: d, store: auth.NewStore(keys, auth.NewSelfSubjectReviews(doorCfg, 100, 100), time.Hour)}
}

// signIn reviews token as the door does: the token asks who it is.
func (d *door) signIn(t *testing.T, token string) *auth.Session {
	t.Helper()
	g := auth.PastedGrant(token)
	user, err := auth.NewSelfSubjectReviews(doorCfg, 100, 100).Review(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	return d.store.Start(user, auth.MethodToken, g)
}

func (d *door) view(t *testing.T, s *auth.Session) *desks.View {
	t.Helper()
	v, err := d.desks.Read(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func pool(name string, subjects ...string) *vdiv1alpha1.VdiPool {
	p := &vdiv1alpha1.VdiPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pools},
		Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: "door-desktop", Seats: 3},
	}
	for _, s := range subjects {
		p.Spec.Subjects = append(p.Spec.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: s})
	}
	return p
}

func offer(v *desks.View, name string) *desks.Offer {
	for i := range v.Offers {
		if v.Offers[i].Name == name {
			return &v.Offers[i]
		}
	}
	return nil
}

func rowOf(v *desks.View, pool string) *desks.Row {
	for i := range v.Rows {
		if v.Rows[i].Pool == pool {
			return &v.Rows[i]
		}
	}
	return nil
}

// scene is TestDoor's people and what they made, step after step.
type scene struct {
	d                      *door
	alice, bob, carol, dan *auth.Session
	claim                  *vdiv1alpha1.VdiClaim
	aliceDesk              *vdiv1alpha1.VdiInstance
}

func TestDoor(t *testing.T) {
	ctx := context.Background()
	d := newDoor(t)
	s := &scene{d: d, alice: d.signIn(t, "t-alice"), bob: d.signIn(t, "t-bob"),
		carol: d.signIn(t, "t-carol"), dan: d.signIn(t, "t-dan")}

	for _, p := range []*vdiv1alpha1.VdiPool{pool("design", "alice", "bob"), pool("render", "carol"), pool("lab")} {
		if err := admin.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// dan holds use on lab, not the claim verbs.
	if err := admin.Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "lab-use", Namespace: pools},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdipools"}, ResourceNames: []string{"lab"}, Verbs: []string{"use"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "lab-use", Namespace: pools},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "dan"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "lab-use"},
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("a pool is offered to who may use it and create claims", s.offers)
	t.Run("alice's claim passes admission, in her name", s.claims)
	t.Run("another person's claim and desktop never show", s.othersHidden)
	t.Run("Stop and Start write alice's claim as her", s.stopStart)
	s.aliceDesk = declaredDesktop(t, "alice-desk", "alice")
	t.Run("Restart patches alice's desktop as its owner", s.restart)
	t.Run("a desktop with no bridge offers no Open", s.noBridge)
	t.Run("Stop of a declared desktop is a claim of the owner's", s.declaredStop)
	t.Run("a person dropped from the pool sees their desktop no more", s.dropped)
	t.Run("Give back deletes alice's claim as her", s.giveBack)
	t.Run("an owner change cuts a held stream at once", func(t *testing.T) {
		ownerChangeCuts(t, d, s.alice, s.aliceDesk)
	})
}

func (s *scene) offers(t *testing.T) {
	eventually(t, "alice's offers", func() error {
		v := s.d.view(t, s.alice)
		if o := offer(v, "design"); o == nil || !o.Claimable {
			return errors.New("design is not offered")
		}
		if offer(v, "render") != nil || offer(v, "lab") != nil {
			return errors.New("a pool alice may not use is shown")
		}
		return nil
	})
	eventually(t, "dan's offers", func() error {
		o := offer(s.d.view(t, s.dan), "lab")
		if o == nil || o.Claimable {
			return errors.New("lab is not shown unclaimable")
		}
		return nil
	})
	if v := s.d.view(t, s.carol); offer(v, "design") != nil {
		t.Error("carol is offered design")
	}
}

func (s *scene) claims(t *testing.T) {
	ctx := context.Background()
	if _, err := s.d.desks.Claim(ctx, s.alice, pools, "design"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "alice's desktop", func() error {
		r := rowOf(s.d.view(t, s.alice), "design")
		if r == nil || r.Name != "design-alice" || r.Claim == nil {
			return errors.New("no desktop of design shows")
		}
		return nil
	})
	list := &vdiv1alpha1.VdiClaimList{}
	if err := admin.List(ctx, list, client.InNamespace(pools)); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Spec.User != "alice" {
		t.Fatalf("claims %v", list.Items)
	}
	s.claim = &list.Items[0]
	// The policy is live: alice cannot claim in bob's name.
	forged := &vdiv1alpha1.VdiClaim{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "design-", Namespace: pools},
		Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "design", User: "bob"},
	}
	as, _ := client.New(asToken("t-alice"), client.Options{Scheme: scheme})
	if err := as.Create(ctx, forged); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "ValidatingAdmissionPolicy") {
		t.Fatalf("a claim in bob's name: %v", err)
	}
	// The door's own identity writes nothing.
	self, _ := client.New(doorCfg, client.Options{Scheme: scheme})
	if err := self.Create(ctx, forged); !apierrors.IsForbidden(err) {
		t.Fatalf("the door's ServiceAccount created a claim: %v", err)
	}
}

func (s *scene) othersHidden(t *testing.T) {
	ctx := context.Background()
	if v := s.d.view(t, s.bob); len(v.Rows) != 0 {
		t.Fatalf("bob sees %v", v.Rows)
	}
	// bob may list every claim of the namespace; the door shows him none.
	as, _ := client.New(asToken("t-bob"), client.Options{Scheme: scheme})
	if err := as.List(ctx, &vdiv1alpha1.VdiClaimList{}, client.InNamespace(pools)); err != nil {
		t.Fatalf("bob cannot list claims, so this proves nothing: %v", err)
	}
	for name, err := range map[string]error{
		"stop":      s.d.desks.SetRunning(ctx, s.bob, pools, s.claim.Name, s.claim.UID, false),
		"give back": s.d.desks.GiveBack(ctx, s.bob, pools, s.claim.Name, s.claim.UID),
		"restart":   s.d.desks.Restart(ctx, s.bob, pools, "design-alice", ""),
	} {
		if !errors.Is(err, desks.ErrNotYours) {
			t.Errorf("bob's %s of alice's desktop: %v", name, err)
		}
	}
}

func (s *scene) stopStart(t *testing.T) {
	ctx := context.Background()
	for _, running := range []bool{false, true} {
		if err := s.d.desks.SetRunning(ctx, s.alice, pools, s.claim.Name, s.claim.UID, running); err != nil {
			t.Fatal(err)
		}
		got := &vdiv1alpha1.VdiClaim{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(s.claim), got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Spec.Running, ptr.To(running)) {
			t.Fatalf("running %v; want %v", got.Spec.Running, running)
		}
		eventually(t, "the row's acts", func() error {
			if r := rowOf(s.d.view(t, s.alice), "design"); r == nil || r.Start == running || r.Stop != running {
				return errors.New("the row offers the act just done")
			}
			return nil
		})
	}
	err := s.d.desks.SetRunning(ctx, s.alice, pools, s.claim.Name, "another-uid", false)
	if !errors.Is(err, desks.ErrNotYours) {
		t.Errorf("a claim of another uid: %v", err)
	}
}

func (s *scene) restart(t *testing.T) {
	ctx := context.Background()
	eventually(t, "alice's declared desktop", func() error {
		for _, r := range s.d.view(t, s.alice).Rows {
			if r.Name == "alice-desk" && r.Restart && r.Open && r.Stop && !r.GiveBack {
				return nil
			}
		}
		return errors.New("not shown, or not with Restart, Open and Stop, and no Give back")
	})
	if err := s.d.desks.Restart(ctx, s.alice, declared, "alice-desk", s.aliceDesk.UID); err != nil {
		t.Fatal(err)
	}
	got := &vdiv1alpha1.VdiInstance{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(s.aliceDesk), got); err != nil {
		t.Fatal(err)
	}
	if got.Annotations["vdi.desku.be/restart"] == "" {
		t.Fatal("no restart requested")
	}
	if err := s.d.desks.Restart(ctx, s.bob, declared, "alice-desk", s.aliceDesk.UID); !errors.Is(err, desks.ErrNotYours) {
		t.Errorf("bob restarted it: %v", err)
	}
}

func (s *scene) noBridge(t *testing.T) {
	ctx := context.Background()
	open := func(want bool) func() error {
		return func() error {
			for _, r := range s.d.view(t, s.alice).Rows {
				if r.Name == "alice-desk" && r.Open == want {
					return nil
				}
			}
			return fmt.Errorf("Open is not %v", want)
		}
	}
	for _, bridge := range []string{"", "alice-desk-bridge"} {
		v := &vdiv1alpha1.VdiInstance{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(s.aliceDesk), v); err != nil {
			t.Fatal(err)
		}
		v.Status.Bridge = bridge
		if err := admin.Status().Update(ctx, v); err != nil {
			t.Fatal(err)
		}
		eventually(t, "Open follows status.bridge", open(bridge != ""))
	}
}

func (s *scene) declaredStop(t *testing.T) {
	ctx := context.Background()
	if err := s.d.desks.SetDesktopRunning(ctx, s.alice, declared, "alice-desk", s.aliceDesk.UID, false); err != nil {
		t.Fatal(err)
	}
	list := &vdiv1alpha1.VdiClaimList{}
	if err := admin.List(ctx, list, client.InNamespace(declared)); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Spec.DesktopName != "alice-desk" || list.Items[0].Spec.User != "alice" ||
		ptr.Deref(list.Items[0].Spec.Running, true) {
		t.Fatalf("claims %v", list.Items)
	}
	if err := s.d.desks.GiveBack(ctx, s.alice, declared, list.Items[0].Name, list.Items[0].UID); err == nil {
		t.Fatal("a claim on a declared desktop was given back")
	}
}

func (s *scene) dropped(t *testing.T) {
	ctx := context.Background()
	if _, err := s.d.desks.Claim(ctx, s.bob, pools, "design"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob's desktop", func() error {
		if rowOf(s.d.view(t, s.bob), "design") == nil {
			return errors.New("bob's claim does not show")
		}
		return nil
	})
	p := &vdiv1alpha1.VdiPool{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: pools, Name: "design"}, p); err != nil {
		t.Fatal(err)
	}
	before := p.DeepCopy()
	p.Spec.Subjects = p.Spec.Subjects[:1]
	if err := admin.Patch(ctx, p, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob's view", func() error {
		if v := s.d.view(t, s.bob); len(v.Rows) != 0 || offer(v, "design") != nil {
			return errors.New("bob still sees design")
		}
		return nil
	})
}

func (s *scene) giveBack(t *testing.T) {
	ctx := context.Background()
	if err := s.d.desks.GiveBack(ctx, s.alice, pools, s.claim.Name, s.claim.UID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the claim gone", func() error {
		err := admin.Get(ctx, client.ObjectKeyFromObject(s.claim), &vdiv1alpha1.VdiClaim{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return errors.New("still there")
	})
}

// declaredDesktop is a Ready desktop for owner where no operator runs,
// with what the operator would grant its owner.
func declaredDesktop(t *testing.T, name, owner string) *vdiv1alpha1.VdiInstance {
	t.Helper()
	ctx := context.Background()
	v := &vdiv1alpha1.VdiInstance{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: declared},
		Spec:       vdiv1alpha1.VdiInstanceSpec{Image: "registry.example/desktop:1", Owner: owner},
	}
	if err := admin.Create(ctx, v); err != nil {
		t.Fatal(err)
	}
	v.Status.Phase, v.Status.Bridge = vdiv1alpha1.PhaseReady, name+"-bridge"
	if err := admin.Status().Update(ctx, v); err != nil {
		t.Fatal(err)
	}
	subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: owner}}
	if err := client.IgnoreAlreadyExists(admin.Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-owner", Namespace: declared},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdiinstances"}, ResourceNames: []string{name},
				Verbs: []string{"get", "update", "patch"}},
			{APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdipairings"}, Verbs: []string{"create"}},
		},
	})); err != nil {
		t.Fatal(err)
	}
	for binding, role := range map[string]rbacv1.RoleRef{
		name + "-owner":       {APIGroup: rbacv1.GroupName, Kind: "Role", Name: name + "-owner"},
		name + "-owner-claim": {APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "deskube-vdiclaim-user-role"},
	} {
		if err := client.IgnoreAlreadyExists(admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: binding, Namespace: declared}, Subjects: subjects, RoleRef: role,
		})); err != nil {
			t.Fatal(err)
		}
	}
	return v
}

// echo plays a bridge: its WebSocket echoes.
func echo(t *testing.T) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u
}

type bridge struct{ target *url.URL }

func (b bridge) Target(context.Context, *vdiv1alpha1.VdiInstance) (*url.URL, error) {
	return b.target, nil
}
func (bridge) Paired(context.Context, *vdiv1alpha1.VdiInstance) (bool, error) { return true, nil }
func (bridge) BeginPairing(context.Context, *vdiv1alpha1.VdiInstance) (string, error) {
	return "", errors.New("paired already")
}
func (bridge) Entry(context.Context, *vdiv1alpha1.VdiInstance) (string, error) { return "", nil }
func (bridge) CloseApp(context.Context, *vdiv1alpha1.VdiInstance) error        { return nil }

// ownerChangeCuts holds streams to alice's desktops and takes each
// from her as the cache can see it: deleted while a finalizer holds it,
// an update; deleted outright; made again for bob. Each stream is cut
// by the cache's event, with no re-check running.
func ownerChangeCuts(t *testing.T, d *door, alice *auth.Session, v *vdiv1alpha1.VdiInstance) {
	ctx := context.Background()
	keys, _ := auth.NewKeys(auth.RandomSecret())
	hub := play.NewHub(play.Config{
		Key: keys.Capability, Store: d.store, Desktops: d.desks, Bridge: bridge{target: echo(t)},
		TTL: time.Hour, Ceiling: time.Hour, Recheck: time.Hour, PairTimeout: time.Minute,
	})
	if err := d.desks.OnDesktop(hub.DesktopChanged); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(hub.Handler(func(r *http.Request) string { return "http://" + r.Host }))
	t.Cleanup(srv.Close)

	stream := func(name string) (string, io.Reader) {
		t.Helper()
		id, err := hub.Open(ctx, alice, declared, name)
		if err != nil {
			t.Fatal(err)
		}
		st, _ := hub.Status(alice, id)
		u, _ := url.Parse(srv.URL)
		conn, err := net.Dial("tcp", u.Host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		_, _ = io.WriteString(conn, "GET "+st.Src+"ws HTTP/1.1\r\nHost: "+u.Host+"\r\nUpgrade: websocket\r\n"+
			"Connection: Upgrade\r\nOrigin: null\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZQ==\r\n\r\n")
		br := bufio.NewReader(conn)
		res, err := http.ReadResponse(br, nil)
		if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("upgrade: %v %v", res, err)
		}
		return id, br
	}
	cut := func(what, id string, r io.Reader) {
		t.Helper()
		_, err := io.ReadAll(r)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("%s: the stream outlived it", what)
		}
		if st, _ := hub.Status(alice, id); st.State != play.StateEnded {
			t.Fatalf("%s: link %s", what, st.State)
		}
	}

	held := declaredDesktop(t, "alice-held", "alice")
	before := held.DeepCopy()
	held.Finalizers = []string{"test.desku.be/hold"}
	if err := admin.Patch(ctx, held, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	id, r := stream(held.Name)
	if err := admin.Delete(ctx, held); err != nil {
		t.Fatal(err)
	}
	cut("deleted, held by a finalizer", id, r)
	before = held.DeepCopy()
	held.Finalizers = nil
	if err := admin.Patch(ctx, held, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}

	id, r = stream(v.Name)
	if err := admin.Delete(ctx, v); err != nil {
		t.Fatal(err)
	}
	cut("deleted", id, r)
	declaredDesktop(t, v.Name, "bob")
	eventually(t, "the desktop made again for bob", func() error {
		if _, err := hub.Open(ctx, alice, declared, v.Name); !errors.Is(err, desks.ErrNotYours) {
			return fmt.Errorf("alice opens bob's desktop: %v", err)
		}
		return nil
	})
}

// A token says who it is with no right of the door's: the review goes
// with the token alone, and one the cluster refuses answers 401.
// The door reads the slices the manager writes, with its own rights,
// and no other: a slice of another manager never reaches its cache.
// A namespace the door may not read yet, its binding's name held by
// another, holds the others up no more: the door serves them, and reads
// that one once it may.
func TestDoorServesWhatItMayRead(t *testing.T) {
	ctx := context.Background()
	unread := "door-unread"
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: unread}}); err != nil {
		t.Fatal(err)
	}
	d, err := desks.New(doorCfg, scheme, []string{pools, unread}, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = d.Start(cctx) }()
	d.Settle(cctx, 3*time.Second)
	if !d.Synced(pools) || d.Synced(unread) {
		t.Fatalf("synced: %s %v, %s %v; want true, false", pools, d.Synced(pools), unread, d.Synced(unread))
	}
	keys, _ := auth.NewKeys(auth.RandomSecret())
	dd := &door{desks: d, store: auth.NewStore(keys, auth.NewSelfSubjectReviews(doorCfg, 100, 100), time.Hour)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = dd.view(t, dd.signIn(t, "t-alice"))
		_, _ = d.Slice(ctx, unread, "any-bridge")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a read waits on the namespace the door may not read")
	}

	if err := admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "door-reader", Namespace: unread},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: doorUser}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "deskube-door-reader-role"},
	}); err != nil {
		t.Fatal(err)
	}
	// The reflector's backoff grows to 30s at most.
	deadline := time.Now().Add(90 * time.Second)
	for !d.Synced(unread) {
		if time.Now().After(deadline) {
			t.Fatal("bound, the namespace is still not read")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestDoorReadsTheManagersSlices(t *testing.T) {
	ctx := context.Background()
	d := newDoor(t)
	mk := func(name, manager string) {
		t.Helper()
		s := &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: declared, Labels: map[string]string{
				discoveryv1.LabelServiceName: name, discoveryv1.LabelManagedBy: manager,
			}},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.128.0.9"}}},
		}
		if err := admin.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, s) })
	}
	mk("ours-bridge", "deskube.desku.be")
	mk("theirs-bridge", "endpointslice-controller.k8s.io")
	eventually(t, "the manager's slice", func() error {
		if _, ok := d.desks.Slice(ctx, declared, "ours-bridge"); !ok {
			return errors.New("not in the door's cache")
		}
		return nil
	})
	if _, ok := d.desks.Slice(ctx, declared, "theirs-bridge"); ok {
		t.Error("another manager's slice is in the door's cache")
	}
}

func TestSelfSubjectReview(t *testing.T) {
	r := auth.NewSelfSubjectReviews(apiCfg, 100, 100)
	if user, err := r.Review(context.Background(), "t-alice"); err != nil || user != "alice" {
		t.Fatalf("Review(alice's token) = %q, %v", user, err)
	}
	for _, token := range []string{"t-nobody", ""} {
		if user, err := r.Review(context.Background(), token); !errors.Is(err, auth.ErrRejected) {
			t.Errorf("Review(%q) = %q, %v; want rejected", token, user, err)
		}
	}
}

// The door's ServiceAccount reads. Nothing else: who a token is the
// token asks, and every write is its person's.
func TestDoorRoles(t *testing.T) {
	want := map[string][]rbacv1.PolicyRule{
		"door_reader_role.yaml": {{
			APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdiclaims", "vdiinstances", "vdipools"},
			Verbs: []string{"list", "watch"},
		}, {
			APIGroups: []string{"discovery.k8s.io"}, Resources: []string{"endpointslices"},
			Verbs: []string{"list", "watch"},
		}},
	}
	for file, rules := range want {
		role := &rbacv1.ClusterRole{}
		if err := readManifest(filepath.Join(root, "config", "rbac", file), role); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(role.Rules, rules) {
			t.Errorf("%s grants %v; want %v", file, role.Rules, rules)
		}
		for label := range role.Labels {
			if strings.HasPrefix(label, "rbac.authorization.k8s.io/aggregate-to-") {
				t.Errorf("%s is aggregated by %s", file, label)
			}
		}
	}
}
