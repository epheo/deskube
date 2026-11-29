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
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

func TestPersonalName(t *testing.T) {
	long := strings.Repeat("p", 40)
	for _, tc := range []struct{ pool, user, want string }{
		{"design", "alice", "design-alice"},
		{"design", "alice-2", "design-alice-2"},
		// What the label cannot spell costs a hash: Alice is not alice.
		{"design", "Alice", "design-alice-3bc51062"},
		{"design", "alice@example.com", "design-alice-example-com-ff8d9819"},
		{"design", "system:serviceaccount:ci:bot", "design-system-serviceaccount-ci-bot-a642a5a7"},
		{"design", "-alice", "design-alice-69940822"},
		{"design", "@@", "design-3330e5ba"},
		{long, "alice@example.com", long + "-alice-example-ff8d9819"},
		{long, "abcdefghijklmnopqrstuvwxyz", long + "-abcdefghijklm-71c480df"},
	} {
		got := personalName(tc.pool, tc.user)
		if got != tc.want {
			t.Errorf("personalName(%q, %q) = %q, want %q", tc.pool, tc.user, got, tc.want)
		}
		if len(got) > desktopNameMax {
			t.Errorf("personalName(%q, %q) is %d characters long", tc.pool, tc.user, len(got))
		}
	}
}

// kustomize prefixes the ClusterRole's name and leaves the one in the
// manager's rule alone. A manager that may not bind the role it is told
// only shows on a cluster, as pools that entitle nobody.
func TestClaimUserRole(t *testing.T) {
	read := func(into any, path ...string) {
		t.Helper()
		if err := readManifest(filepath.Join(append([]string{"..", "..", "config"}, path...)...), into); err != nil {
			t.Fatal(err)
		}
	}
	var deployed struct {
		NamePrefix string `json:"namePrefix"`
	}
	read(&deployed, "default", "kustomization.yaml")
	shipped := &rbacv1.ClusterRole{}
	read(shipped, "rbac", "vdiclaim_user_role.yaml")
	if got := deployed.NamePrefix + shipped.Name; got != DefaultClaimUserRole {
		t.Errorf("config/default deploys the claim user role as %q, the manager binds %q", got, DefaultClaimUserRole)
	}
	var rbac struct {
		Resources []string `json:"resources"`
	}
	read(&rbac, "rbac", "kustomization.yaml")
	if !slices.Contains(rbac.Resources, "vdiclaim_user_role.yaml") {
		t.Error("config/rbac does not deploy the claim user role")
	}

	manager := &rbacv1.ClusterRole{}
	read(manager, "rbac", "role.yaml")
	binds := false
	for _, rule := range manager.Rules {
		if slices.Contains(rule.Resources, "clusterroles") && slices.Contains(rule.Verbs, "bind") &&
			slices.Contains(rule.ResourceNames, DefaultClaimUserRole) {
			binds = true
		}
		if !slices.Contains(rule.Resources, "vdiclaims") {
			continue
		}
		// What it binds people to is not what it holds.
		for _, verb := range []string{"create", "update", "deletecollection", "*"} {
			if slices.Contains(rule.Verbs, verb) {
				t.Errorf("the manager holds %s on claims, which nothing it does needs", verb)
			}
		}
	}
	if !binds {
		t.Errorf("the manager may not bind %s", DefaultClaimUserRole)
	}
}

func TestSeatClaims(t *testing.T) {
	pool := &vdiv1alpha1.VdiPool{
		ObjectMeta: metav1.ObjectMeta{Name: "p", UID: "pool"},
		Spec:       vdiv1alpha1.VdiPoolSpec{Seats: 2},
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	claim := func(name, user string, age time.Duration) *vdiv1alpha1.VdiClaim {
		return &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), CreationTimestamp: metav1.NewTime(start.Add(-age))},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "p", User: user},
		}
	}
	desktop := func(name, claim string, phase vdiv1alpha1.VdiInstancePhase) vdiv1alpha1.VdiInstance {
		d := vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{labelPool: "p"}},
			Status:     vdiv1alpha1.VdiInstanceStatus{Phase: phase},
		}
		if claim != "" {
			d.Labels[labelClaimUID] = claim
		}
		d.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiPool", Name: "p", UID: "pool", Controller: ptr.To(true),
		}}
		return d
	}
	phases := func(s *seating) map[string]string {
		out := map[string]string{}
		for _, st := range s.seats {
			out[st.claim.Name] = string(st.phase)
			if st.position > 0 {
				out[st.claim.Name] += " " + strconv.Itoa(int(st.position))
			}
			if st.desktop != nil {
				out[st.claim.Name] += " " + st.desktop.Name
			}
		}
		return out
	}
	sorted := func(claims ...*vdiv1alpha1.VdiClaim) []*vdiv1alpha1.VdiClaim {
		slices.SortFunc(claims, func(a, b *vdiv1alpha1.VdiClaim) int { return older(a, b) })
		return claims
	}
	expect := func(what string, got, want map[string]string) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s: got %v, want %v", what, got, want)
			return
		}
		for name, phase := range want {
			if got[name] != phase {
				t.Errorf("%s: got %v, want %v", what, got, want)
				return
			}
		}
	}

	// The oldest first whatever its name, then by name within one second.
	s := seatClaims(pool, true, sorted(
		claim("a", "ann", time.Second), claim("z", "zoe", time.Hour), claim("c", "cal", time.Minute), claim("b", "bea", time.Minute),
	), nil)
	expect("order", phases(s), map[string]string{"z": "Bound", "b": "Bound", "c": "Waiting 1", "a": "Waiting 2"})
	if !s.changes {
		t.Error("making desktops is a change to read past the cache for")
	}

	// A claim made in the second of the one that holds the desktop sorts
	// first by name, and still does not take the person's seat.
	s = seatClaims(pool, true, sorted(claim("a", "ann", time.Minute), claim("b", "ann", time.Minute)),
		[]vdiv1alpha1.VdiInstance{desktop("p-ann", "b", vdiv1alpha1.PhaseReady)})
	expect("holder", phases(s), map[string]string{"a": "Refused", "b": "Bound p-ann"})
	if s.changes {
		t.Error("nothing to change, yet the pass would read past the cache")
	}

	// Two holders for one person, as a race could leave: the older claim
	// keeps its desktop, the other's goes and frees its seat.
	s = seatClaims(pool, true, sorted(claim("a", "ann", time.Hour), claim("b", "ann", time.Minute), claim("c", "cal", time.Second)),
		[]vdiv1alpha1.VdiInstance{desktop("p-ann", "a", vdiv1alpha1.PhaseReady), desktop("p-ann-2", "b", vdiv1alpha1.PhaseReady)})
	expect("two holders", phases(s), map[string]string{"a": "Bound p-ann", "b": "Refused", "c": "Waiting 1"})
	if len(s.remove) != 1 || s.remove[0].Name != "p-ann-2" {
		t.Errorf("two holders: removes %d desktops, want p-ann-2 alone", len(s.remove))
	}

	// A desktop to delete keeps its seat this pass: made at once, the
	// next person's pod would run beside the old one.
	s = seatClaims(pool, true, sorted(claim("a", "ann", time.Hour), claim("b", "bea", time.Minute)),
		[]vdiv1alpha1.VdiInstance{desktop("p-ann", "a", vdiv1alpha1.PhaseReady), desktop("p-old", "gone", vdiv1alpha1.PhaseReady)})
	expect("given back", phases(s), map[string]string{"a": "Bound p-ann", "b": "Waiting 1"})
	if len(s.remove) != 1 || s.leaving != 1 || !s.changes {
		t.Errorf("given back: removes %d, leaving %d, changes %v; want one desktop removed and counted", len(s.remove), s.leaving, s.changes)
	}
	// Being deleted, it still does.
	going := desktop("p-old", "gone", vdiv1alpha1.PhaseReady)
	going.DeletionTimestamp = ptr.To(metav1.NewTime(start))
	s = seatClaims(pool, true, sorted(claim("a", "ann", time.Hour), claim("b", "bea", time.Minute)),
		[]vdiv1alpha1.VdiInstance{desktop("p-ann", "a", vdiv1alpha1.PhaseReady), going})
	expect("going", phases(s), map[string]string{"a": "Bound p-ann", "b": "Waiting 1"})
	if len(s.remove) != 0 || s.leaving != 1 || s.changes {
		t.Errorf("going: removes %d, leaving %d, changes %v; want nothing to do but wait", len(s.remove), s.leaving, s.changes)
	}

	// A ready warm desktop goes before an older one still starting.
	warm := &vdiv1alpha1.VdiPool{ObjectMeta: pool.ObjectMeta, Spec: vdiv1alpha1.VdiPoolSpec{Seats: 3, Warm: 2}}
	s = seatClaims(warm, true, sorted(claim("a", "ann", time.Minute)), []vdiv1alpha1.VdiInstance{
		desktop("p-1", "", vdiv1alpha1.PhaseStarting), desktop("p-2", "", vdiv1alpha1.PhaseReady),
	})
	expect("warm", phases(s), map[string]string{"a": "Bound p-2"})
	if len(s.warm) != 1 || s.warm[0].Name != "p-1" || s.makeWarm != 1 || len(s.remove) != 0 {
		t.Errorf("warm: kept %d, makes %d, removes %d; want p-1 kept and one made", len(s.warm), s.makeWarm, len(s.remove))
	}

	// Warm desktops never take the pool above its seats, and go first
	// when seats are lowered.
	warm.Spec.Seats = 1
	s = seatClaims(warm, true, sorted(claim("a", "ann", time.Minute), claim("b", "bea", time.Second)), []vdiv1alpha1.VdiInstance{
		desktop("p-ann", "a", vdiv1alpha1.PhaseReady), desktop("p-1", "", vdiv1alpha1.PhaseReady),
		// Its claim is gone.
		desktop("p-old", "gone", vdiv1alpha1.PhaseReady),
	})
	expect("lowered", phases(s), map[string]string{"a": "Bound p-ann", "b": "Waiting 1"})
	if len(s.warm) != 0 || s.makeWarm != 0 || len(s.remove) != 2 {
		t.Errorf("lowered: kept %d warm, makes %d, removes %d; want the warm and the orphan removed", len(s.warm), s.makeWarm, len(s.remove))
	}

	// Closed, with seats and a warm desktop to spare: the holder keeps
	// theirs, the next one waits, and the warm one goes.
	closed := &vdiv1alpha1.VdiPool{ObjectMeta: pool.ObjectMeta, Spec: vdiv1alpha1.VdiPoolSpec{Seats: 3, Warm: 1, Closed: true}}
	s = seatClaims(closed, true, sorted(claim("a", "ann", time.Minute), claim("b", "bea", time.Second)), []vdiv1alpha1.VdiInstance{
		desktop("p-ann", "a", vdiv1alpha1.PhaseReady), desktop("p-1", "", vdiv1alpha1.PhaseReady),
	})
	expect("closed", phases(s), map[string]string{"a": "Bound p-ann", "b": "Waiting 1"})
	if s.seats[1].message != "pool p is closed" {
		t.Errorf("closed: the waiting claim says %q", s.seats[1].message)
	}
	if len(s.warm) != 0 || s.makeWarm != 0 || len(s.remove) != 1 || s.remove[0].Name != "p-1" {
		t.Errorf("closed: kept %d warm, makes %d, removes %d; want the warm one removed", len(s.warm), s.makeWarm, len(s.remove))
	}
}

// managerClient acts with the rights config/rbac gives the manager, and
// no other: what a spec does through it, the manager may do on a cluster.
func managerClient(name string) client.Client {
	role := &rbacv1.ClusterRole{}
	Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), role)).To(Succeed())
	role.Name = name
	Expect(k8sClient.Create(ctx, role)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, role)
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
	}
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, binding)
	return userClient(name)
}

// The reconciler acts with the rights config/rbac gives the manager, and
// under the claim policy: every spec here also proves both let it work.
var _ = Describe("Desktop pools", Ordered, func() {
	const (
		ns    = "vdi-pool"
		class = "pool-desktop"
	)
	var (
		r      *VdiInstanceReconciler
		probe  *sunshine.ServerInfo
		probes int
	)
	free := &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}
	busy := &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_BUSY"}

	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	pass := func(pool string) reconcile.Result {
		GinkgoHelper()
		result, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key(pool)})
		Expect(err).NotTo(HaveOccurred())
		return result
	}
	instance := func(name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	makePool := func(name string, spec vdiv1alpha1.VdiPoolSpec) *vdiv1alpha1.VdiPool {
		GinkgoHelper()
		spec.ClassName = cmp.Or(spec.ClassName, class)
		pool := &vdiv1alpha1.VdiPool{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		pass(name)
		return pool
	}
	claim := func(name, pool, user string) *vdiv1alpha1.VdiClaim {
		GinkgoHelper()
		c := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: pool, User: user},
		}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		pass(pool)
		return c
	}
	getClaim := func(name string) *vdiv1alpha1.VdiClaim {
		GinkgoHelper()
		c := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key(name), c)).To(Succeed())
		return c
	}
	// Without its clock, which no two runs set alike.
	status := func(name string) vdiv1alpha1.VdiClaimStatus {
		GinkgoHelper()
		s := getClaim(name).Status
		s.LastUsed = nil
		return s
	}
	lastUsed := func(name string) time.Time {
		GinkgoHelper()
		used := getClaim(name).Status.LastUsed
		Expect(used).NotTo(BeNil())
		return used.Time
	}
	bound := func(desktop string) vdiv1alpha1.VdiClaimStatus {
		return vdiv1alpha1.VdiClaimStatus{Phase: vdiv1alpha1.ClaimBound, DesktopName: desktop, ObservedGeneration: 1}
	}
	gone := func(obj client.Object, name string) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key(name), obj))
	}
	// envtest runs no garbage collector: the test plays it, and takes its
	// finalizer off the desktops the pool deleted in the foreground.
	collect := func(pool string) {
		GinkgoHelper()
		list := &vdiv1alpha1.VdiInstanceList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{labelPool: pool})).To(Succeed())
		for i := range list.Items {
			if d := &list.Items[i]; !d.DeletionTimestamp.IsZero() {
				d.Finalizers = nil
				Expect(k8sClient.Update(ctx, d)).To(Succeed())
			}
		}
		pass(pool)
	}
	leave := func(name, pool string) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, getClaim(name))).To(Succeed())
		pass(pool)
		collect(pool)
	}
	setRunning := func(name, pool string, running bool) {
		GinkgoHelper()
		c := getClaim(name)
		c.Spec.Running = ptr.To(running)
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		pass(pool)
	}
	changePool := func(name string, change func(*vdiv1alpha1.VdiPoolSpec)) {
		GinkgoHelper()
		pool := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, key(name), pool)).To(Succeed())
		change(&pool.Spec)
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		pass(name)
	}
	poolStatus := func(name string) vdiv1alpha1.VdiPoolStatus {
		GinkgoHelper()
		pool := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, key(name), pool)).To(Succeed())
		return pool.Status
	}
	counts := func(name string) vdiv1alpha1.VdiPoolStatus {
		GinkgoHelper()
		s := poolStatus(name)
		s.Conditions, s.ObservedGeneration = nil, 0
		return s
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d
	}
	desktops := func(pool string) []vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		list := &vdiv1alpha1.VdiInstanceList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{labelPool: pool})).To(Succeed())
		return list.Items
	}
	warmOnes := func(pool string) []string {
		GinkgoHelper()
		var names []string
		for _, d := range desktops(pool) {
			if d.Labels[labelClaim] == "" && d.DeletionTimestamp.IsZero() {
				names = append(names, d.Name)
			}
		}
		return names
	}
	// envtest runs no kubelet, no deployment controller and no load
	// balancer: the test plays them, and an admin names the address.
	ready := func(name string) {
		GinkgoHelper()
		d := desktop(name)
		d.Spec.Expose.Host = "desk.example.org"
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		instance(name)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: ns, Labels: map[string]string{labelInstance: name}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.128.0.9"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		probe = free
		instance(name)
		Expect(desktop(name).Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
	}
	// What the instance controller would have reported a while ago.
	reported := func(name string, change func(*vdiv1alpha1.VdiInstanceStatus)) {
		GinkgoHelper()
		d := desktop(name)
		change(&d.Status)
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
	}
	ago := func(d time.Duration) *metav1.Time { return &metav1.Time{Time: time.Now().Add(-d)} }
	// Time passes: what the claim's clock would say that much later.
	usedAgo := func(name string, d time.Duration) {
		GinkgoHelper()
		c := getClaim(name)
		c.Status.LastUsed = ago(d)
		Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
	}
	about := func(d time.Duration) OmegaMatcher { return BeNumerically("~", d, time.Minute) }
	// What the instance controller would report of a desktop Ready, or
	// not, for that long.
	readyFor := func(name string, ready bool, d time.Duration) {
		GinkgoHelper()
		reported(name, func(s *vdiv1alpha1.VdiInstanceStatus) {
			cond := metav1.Condition{Type: ConditionReady, Status: metav1.ConditionFalse, Reason: "Aggregate", LastTransitionTime: *ago(d)}
			s.Phase = vdiv1alpha1.PhaseStarting
			if ready {
				cond.Status, s.Phase = metav1.ConditionTrue, vdiv1alpha1.PhaseReady
			}
			meta.RemoveStatusCondition(&s.Conditions, ConditionReady)
			s.Conditions = append(s.Conditions, cond)
		})
	}

	// racing is the reconciler, as the manager, with its calls hooked.
	racing := func(funcs interceptor.Funcs) *VdiInstanceReconciler {
		GinkgoHelper()
		u, err := testEnv.AddUser(envtest.User{Name: "pool-manager"}, nil)
		Expect(err).NotTo(HaveOccurred())
		config := u.Config()
		config.QPS, config.Burst = cfg.QPS, cfg.Burst
		c, err := client.NewWithWatch(config, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		raced := *r
		raced.Client = interceptor.NewClient(c, funcs)
		return &raced
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		c := &vdiv1alpha1.VdiClass{
			ObjectMeta: metav1.ObjectMeta{Name: class},
			Spec: vdiv1alpha1.VdiClassSpec{
				Image:       testImage,
				IdleTimeout: &metav1.Duration{Duration: time.Hour},
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
			},
		}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, c)

		// And the namespaces a spec deletes.
		spaces := make([]string, 0, 5)
		spaces = append(spaces, ns)
		for i := range 4 {
			spaces = append(spaces, "vdi-pool-end-"+strconv.Itoa(i))
		}
		installClaimPolicy(spaces...)
		installPoolDeletionPolicy(spaces...)
		installClaimUserRole()
		// The manager names the owner of every desktop it makes for a claim.
		installOwnerGrantsPolicy(spaces...)
		installPoolFieldsPolicy(spaces...)
		manager := managerClient("pool-manager")
		r = &VdiInstanceReconciler{
			Client: manager, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, string, int32) (*sunshine.ServerInfo, error) {
				probes++
				if probe == nil {
					return nil, errors.New("connection refused")
				}
				return probe, nil
			},
			// A warm desktop's first holder: Sunshine lists no client.
			AdminClient: func(string, int32, string, string) PairingClient { return &fakeSunshine{} },
		}
		// RBAC takes effect a moment after it is created.
		Eventually(func() error {
			return manager.List(ctx, &vdiv1alpha1.VdiClaimList{}, client.InNamespace(ns))
		}, "20s", "200ms").Should(Succeed())
		makePool("desk", vdiv1alpha1.VdiPoolSpec{
			Seats:       2,
			IdleTimeout: &metav1.Duration{Duration: time.Minute},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.UserKind, Name: "pool-alice"},
				{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "designers"},
			},
		})
		// So does the policy. From here on the manager works under it.
		alice := userClient("pool-alice")
		Eventually(func() error {
			return alice.Create(ctx, &vdiv1alpha1.VdiClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: ns},
				Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "desk", User: "someone-else"},
			}, client.DryRunAll)
		}, "20s", "200ms").Should(MatchError(ContainSubstring("spec.user must be your own username")))
	})

	It("refuses a pool or a claim it could not serve", func() {
		pool := func(name string, spec vdiv1alpha1.VdiPoolSpec) error {
			spec.ClassName = class
			return k8sClient.Create(ctx, &vdiv1alpha1.VdiPool{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
			}, client.DryRunAll)
		}
		Expect(pool("fine", vdiv1alpha1.VdiPoolSpec{Seats: 1, Warm: 1})).To(Succeed())
		Expect(apierrors.IsInvalid(pool("empty", vdiv1alpha1.VdiPoolSpec{}))).To(BeTrue())
		Expect(pool("warm", vdiv1alpha1.VdiPoolSpec{Seats: 1, Warm: 2})).To(MatchError(ContainSubstring("warm cannot exceed seats")))
		Expect(pool("shared", vdiv1alpha1.VdiPoolSpec{
			Seats: 1, Assignment: vdiv1alpha1.AssignmentShared, ReleaseAfter: &metav1.Duration{Duration: time.Hour},
		})).To(MatchError(ContainSubstring("releaseAfter needs assignment Personal")))
		Expect(pool("robots", vdiv1alpha1.VdiPoolSpec{
			Seats: 1, Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: ns}},
		})).To(MatchError(ContainSubstring("a subject is a User or a Group")))
		// A desktop's name starts with its pool's and names a Service.
		for _, name := range []string{"9lives", "team.a", strings.Repeat("p", 41)} {
			Expect(pool(name, vdiv1alpha1.VdiPoolSpec{Seats: 1})).To(MatchError(ContainSubstring("a pool's name starts its desktops' names")), name)
		}

		claim := func(name string, spec vdiv1alpha1.VdiClaimSpec) error {
			return k8sClient.Create(ctx, &vdiv1alpha1.VdiClaim{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
			}, client.DryRunAll)
		}
		Expect(apierrors.IsInvalid(claim("nobody", vdiv1alpha1.VdiClaimSpec{PoolName: "desk"}))).To(BeTrue())
		Expect(claim("nowhere", vdiv1alpha1.VdiClaimSpec{User: "pool-alice"})).
			To(MatchError(ContainSubstring("a claim names one of poolName and desktopName")))
		Expect(claim("both", vdiv1alpha1.VdiClaimSpec{PoolName: "desk", DesktopName: "desk-alice", User: "pool-alice"})).
			To(MatchError(ContainSubstring("a claim names one of poolName and desktopName")))
		Expect(claim("declared", vdiv1alpha1.VdiClaimSpec{DesktopName: "alice-desk", User: "pool-alice"})).To(Succeed())
		Expect(claim(strings.Repeat("c", 64), vdiv1alpha1.VdiClaimSpec{PoolName: "desk", User: "pool-alice"})).
			To(MatchError(ContainSubstring("63 characters at most")))
	})

	It("accepts the samples", func() {
		samples := filepath.Join("..", "..", "config", "samples")
		pool := &vdiv1alpha1.VdiPool{}
		Expect(readManifest(filepath.Join(samples, "vdi_v1alpha1_vdipool.yaml"), pool)).To(Succeed())
		pool.Namespace = ns
		Expect(k8sClient.Create(ctx, pool, client.DryRunAll)).To(Succeed())
		sampleClass := &vdiv1alpha1.VdiClass{}
		Expect(readManifest(filepath.Join(samples, "vdi_v1alpha1_vdiclass.yaml"), sampleClass)).To(Succeed())
		Expect(pool.Spec.ClassName).To(Equal(sampleClass.Name))
		sample := &vdiv1alpha1.VdiClaim{}
		Expect(readManifest(filepath.Join(samples, "vdi_v1alpha1_vdiclaim.yaml"), sample)).To(Succeed())
		Expect(sample.Spec.PoolName).To(Equal(pool.Name))
		sample.Namespace = ns
		Expect(k8sClient.Create(ctx, sample, client.DryRunAll)).To(Succeed())

		desk := &vdiv1alpha1.VdiInstance{}
		Expect(readManifest(filepath.Join(samples, "vdi_v1alpha1_vdiinstance.yaml"), desk)).To(Succeed())
		onDesk := &vdiv1alpha1.VdiClaim{}
		Expect(readManifest(filepath.Join(samples, "vdi_v1alpha1_vdiclaim_desktop.yaml"), onDesk)).To(Succeed())
		Expect(onDesk.Spec.DesktopName).To(Equal(desk.Name))
		Expect(onDesk.Spec.User).To(Equal(desk.Spec.Owner))
		onDesk.Namespace = ns
		Expect(k8sClient.Create(ctx, onDesk, client.DryRunAll)).To(Succeed())
	})

	It("entitles the pool's subjects to the pool and to claims", func() {
		pool := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, key("desk"), pool)).To(Succeed())
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, key("desk-users"), role)).To(Succeed())
		// use on this pool and nothing else: all the manager holds to grant.
		Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{
			{APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdipools"}, ResourceNames: []string{"desk"}, Verbs: []string{"use"}},
		}))
		users, claims := &rbacv1.RoleBinding{}, &rbacv1.RoleBinding{}
		bindings := func() {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, key("desk-users"), users)).To(Succeed())
			Expect(k8sClient.Get(ctx, key("desk-claims"), claims)).To(Succeed())
		}
		bindings()
		Expect(users.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "desk-users"}))
		// The claim verbs come from the shipped role, which the manager
		// may bind and whose create and update it does not hold.
		Expect(claims.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: DefaultClaimUserRole}))
		for _, binding := range []*rbacv1.RoleBinding{users, claims} {
			Expect(binding.Subjects).To(Equal([]rbacv1.Subject{
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "pool-alice"},
				{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "designers"},
			}))
		}
		for _, obj := range []client.Object{role, users, claims} {
			Expect(metav1.IsControlledBy(obj, pool)).To(BeTrue())
			// Without the label the manager's cache would not hold them.
			Expect(obj.GetLabels()).To(HaveKeyWithValue(labelManagedBy, managedBy))
		}

		changePool("desk", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = spec.Subjects[:1] })
		bindings()
		Expect(users.Subjects).To(HaveLen(1))
		Expect(claims.Subjects).To(HaveLen(1))
		before := []string{users.ResourceVersion, claims.ResourceVersion}
		pass("desk")
		bindings()
		Expect([]string{users.ResourceVersion, claims.ResourceVersion}).To(Equal(before))

		// Emptied, the list takes with it what it made.
		subjects := pool.Spec.Subjects[:1]
		changePool("desk", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = nil })
		Expect(gone(&rbacv1.Role{}, "desk-users")).To(BeTrue())
		Expect(gone(&rbacv1.RoleBinding{}, "desk-users")).To(BeTrue())
		Expect(gone(&rbacv1.RoleBinding{}, "desk-claims")).To(BeTrue())
		changePool("desk", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = subjects })
		bindings()

		// A binding keeps its role for life: told another role, a manager
		// that may bind it makes the binding again.
		elsewhere := *r
		elsewhere.Client, elsewhere.ClaimUserRole = k8sClient, "claim-users-elsewhere"
		for range 2 {
			_, err := elsewhere.reconcilePool(ctx, reconcile.Request{NamespacedName: key("desk")})
			Expect(err).NotTo(HaveOccurred())
		}
		bindings()
		Expect(claims.RoleRef.Name).To(Equal("claim-users-elsewhere"))
		pass("desk")
		pass("desk")
		bindings()
		Expect(claims.RoleRef.Name).To(Equal(DefaultClaimUserRole))
	})

	It("binds nobody for a pool that names nobody: its users are entitled elsewhere", func() {
		// A Role of that name the pool did not make is not its own to delete.
		theirs := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
			Name: "open-users", Namespace: ns, Labels: map[string]string{labelManagedBy: managedBy},
		}}
		Expect(k8sClient.Create(ctx, theirs)).To(Succeed())
		makePool("open", vdiv1alpha1.VdiPoolSpec{Seats: 1})
		Expect(gone(&rbacv1.RoleBinding{}, "open-users")).To(BeTrue())
		Expect(gone(&rbacv1.RoleBinding{}, "open-claims")).To(BeTrue())
		Expect(gone(&rbacv1.Role{}, "open-users")).To(BeFalse())
		Expect(k8sClient.Delete(ctx, theirs)).To(Succeed())

		// As a platform entitles its own users: use on the pool, and the
		// claim verbs of the shipped role.
		Expect(k8sClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "platform-open", Namespace: ns},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdipools"},
				ResourceNames: []string{"open"}, Verbs: []string{"use"},
			}},
		})).To(Succeed())
		for name, ref := range map[string]rbacv1.RoleRef{
			"platform-open":        {APIGroup: rbacv1.GroupName, Kind: "Role", Name: "platform-open"},
			"platform-open-claims": {APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: DefaultClaimUserRole},
		} {
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "pool-olga"}},
				RoleRef:    ref,
			})).To(Succeed())
		}
		olga := userClient("pool-olga")
		asked := func(pool string) *vdiv1alpha1.VdiClaim {
			return &vdiv1alpha1.VdiClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "olga-" + pool, Namespace: ns},
				Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: pool, User: "pool-olga"},
			}
		}
		Eventually(func() error { return olga.Create(ctx, asked("open")) }, "20s", "200ms").Should(Succeed())
		pass("open")
		Expect(status("olga-open")).To(Equal(bound("open-pool-olga")))
		Expect(gone(&rbacv1.Role{}, "open-users")).To(BeTrue())
		// The pool they were not given stays closed to them.
		Expect(olga.Create(ctx, asked("desk"))).To(MatchError(ContainSubstring("you may not use VdiPool desk")))
		Expect(olga.Delete(ctx, asked("open"))).To(Succeed())
		pass("open")
		collect("open")
	})

	It("shows every count from its first pass, 0 included", func() {
		makePool("tally", vdiv1alpha1.VdiPoolSpec{Seats: 1})
		// Typed, a count the API server does not have reads as 0.
		raw := &unstructured.Unstructured{}
		raw.SetGroupVersionKind(vdiv1alpha1.GroupVersion.WithKind("VdiPool"))
		Expect(k8sClient.Get(ctx, key("tally"), raw)).To(Succeed())
		status, _, err := unstructured.NestedMap(raw.Object, "status")
		Expect(err).NotTo(HaveOccurred())
		for _, count := range []string{"held", "warm", "waiting", "inSession", "ready", "stopped"} {
			Expect(status).To(HaveKeyWithValue(count, BeEquivalentTo(0)), count)
		}
		Expect(status).To(HaveKeyWithValue("free", BeEquivalentTo(1)))

		version := raw.GetResourceVersion()
		pass("tally")
		Expect(k8sClient.Get(ctx, key("tally"), raw)).To(Succeed())
		Expect(raw.GetResourceVersion()).To(Equal(version))
	})

	It("makes a desktop for a claim", func() {
		pool := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, key("desk"), pool)).To(Succeed())
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Free: 2}))

		c := claim("alice", "desk", "alice")
		Expect(status("alice")).To(Equal(bound("desk-alice")))
		d := desktop("desk-alice")
		Expect(metav1.IsControlledBy(d, pool)).To(BeTrue())
		Expect(d.Labels).To(Equal(map[string]string{
			labelManagedBy: managedBy, labelPool: "desk", labelClaim: "alice", labelClaimUID: string(c.UID),
		}))
		Expect(d.Spec.ClassName).To(Equal(class))
		Expect(d.Spec.Image).To(BeEmpty())
		Expect(d.Spec.Owner).To(Equal("alice"))
		Expect(*d.Spec.Running).To(BeTrue())
		Expect(d.Spec.IdleTimeout.Duration).To(Equal(time.Minute))
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Free: 1}))
		Expect(poolStatus("desk").ObservedGeneration).To(Equal(pool.Generation))
		Expect(meta.IsStatusConditionTrue(poolStatus("desk").Conditions, ConditionReady)).To(BeTrue())

		// Nothing changed: nothing is written.
		Expect(k8sClient.Get(ctx, key("desk"), pool)).To(Succeed())
		before, poolBefore := d.ResourceVersion, pool.ResourceVersion
		pass("desk")
		Expect(desktop("desk-alice").ResourceVersion).To(Equal(before))
		Expect(k8sClient.Get(ctx, key("desk"), pool)).To(Succeed())
		Expect(pool.ResourceVersion).To(Equal(poolBefore))

		// The instance controller gives the person their desktop, as any owner.
		instance("desk-alice")
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, key("desk-alice-owner"), binding)).To(Succeed())
		Expect(binding.Subjects[0].Name).To(Equal("alice"))
	})

	It("names a desktop after a username a DNS label cannot spell", func() {
		claim("corp", "desk", "Bob@Example.com")
		name := status("corp").DesktopName
		Expect(name).To(Equal(personalName("desk", "Bob@Example.com")))
		Expect(name).To(HavePrefix("desk-bob-example-com-"))
		Expect(desktop(name).Spec.Owner).To(Equal("Bob@Example.com"))
		leave("corp", "desk")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, name)).To(BeTrue())
	})

	It("leaves a desktop made by hand under the name alone", func() {
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "desk-zed", Namespace: ns, Labels: map[string]string{labelPool: "desk"}},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: "yan"},
		})).To(Succeed())
		pass("desk")
		// Its label is no proof: the pool neither counts nor deletes it.
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Free: 1}))

		claim("zed", "desk", "zed")
		name := status("zed").DesktopName
		Expect(name).To(HavePrefix("desk-"))
		Expect(name).NotTo(Equal("desk-zed"))
		Expect(desktop(name).Spec.Owner).To(Equal("zed"))
		byHand := desktop("desk-zed")
		Expect(byHand.Spec.Owner).To(Equal("yan"))
		Expect(byHand.OwnerReferences).To(BeEmpty())
		leave("zed", "desk")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, name)).To(BeTrue())
		Expect(k8sClient.Delete(ctx, byHand)).To(Succeed())
	})

	It("gives one person one desktop", func() {
		claim("alice-again", "desk", "alice")
		Expect(status("alice-again")).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimRefused, ObservedGeneration: 1,
			Message: "alice already has claim alice on pool desk",
		}))
		Expect(status("alice")).To(Equal(bound("desk-alice")))
		Expect(desktops("desk")).To(HaveLen(1))
		// A refused claim is not in the queue.
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Free: 1}))
		leave("alice-again", "desk")
		Expect(desktops("desk")).To(HaveLen(1))
	})

	It("keeps the claims of a full pool waiting in order", func() {
		makePool("queue", vdiv1alpha1.VdiPoolSpec{Seats: 1})
		// Names in the order made: creationTimestamp counts in seconds.
		claim("q1", "queue", "bob")
		claim("q2", "queue", "carol")
		claim("q3", "queue", "dave")
		waiting := func(position int32) vdiv1alpha1.VdiClaimStatus {
			return vdiv1alpha1.VdiClaimStatus{
				Phase: vdiv1alpha1.ClaimWaiting, Position: position, ObservedGeneration: 1,
				Message: "every seat of pool queue is taken",
			}
		}
		Expect(status("q1")).To(Equal(bound("queue-bob")))
		Expect(status("q2")).To(Equal(waiting(1)))
		Expect(status("q3")).To(Equal(waiting(2)))
		Expect(desktops("queue")).To(HaveLen(1))
		Expect(counts("queue")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Waiting: 2}))

		// A desktop given back keeps its seat until it is gone: made at
		// once, the next person's pod would run beside the old one for its
		// grace period, one more than the seats.
		Expect(k8sClient.Delete(ctx, getClaim("q1"))).To(Succeed())
		pass("queue")
		leaving := desktop("queue-bob")
		Expect(leaving.DeletionTimestamp).NotTo(BeNil())
		Expect(leaving.Finalizers).To(ConsistOf(metav1.FinalizerDeleteDependents))
		Expect(status("q2")).To(Equal(waiting(1)))
		Expect(desktops("queue")).To(HaveLen(1))
		Expect(counts("queue")).To(Equal(vdiv1alpha1.VdiPoolStatus{Waiting: 2}))
		pass("queue")
		Expect(status("q2")).To(Equal(waiting(1)))

		collect("queue")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, "queue-bob")).To(BeTrue())
		Expect(status("q2")).To(Equal(bound("queue-carol")))
		Expect(status("q3")).To(Equal(waiting(1)))
		Expect(counts("queue")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Waiting: 1}))
	})

	It("carries a claim's running to its desktop", func() {
		setRunning("alice", "desk", false)
		Expect(*desktop("desk-alice").Spec.Running).To(BeFalse())
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Stopped: 1, Free: 1}))
		// A stopped desktop keeps its seat: Seats count it.
		Expect(status("alice")).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimBound, DesktopName: "desk-alice", ObservedGeneration: 2,
		}))

		// Written on the desktop, a stop does not hold: the claim says.
		d := desktop("desk-alice")
		d.Spec.Running = ptr.To(true)
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("desk")
		Expect(*desktop("desk-alice").Spec.Running).To(BeFalse())

		setRunning("alice", "desk", true)
		Expect(*desktop("desk-alice").Spec.Running).To(BeTrue())
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Free: 1}))
	})

	It("follows the pool's class and idle timeout", func() {
		other := &vdiv1alpha1.VdiClass{ObjectMeta: metav1.ObjectMeta{Name: "pool-other"}, Spec: vdiv1alpha1.VdiClassSpec{Image: testImage}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, other)
		changePool("desk", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.ClassName, spec.IdleTimeout = "pool-other", nil })
		d := desktop("desk-alice")
		Expect(d.Spec.ClassName).To(Equal("pool-other"))
		// Unset on the pool, the class's timeout applies.
		Expect(d.Spec.IdleTimeout).To(BeNil())

		changePool("desk", func(spec *vdiv1alpha1.VdiPoolSpec) {
			spec.ClassName, spec.IdleTimeout = class, &metav1.Duration{Duration: time.Minute}
		})
		d = desktop("desk-alice")
		Expect(d.Spec.ClassName).To(Equal(class))
		Expect(d.Spec.IdleTimeout.Duration).To(Equal(time.Minute))
	})

	It("stops an idle Personal desktop on its claim, not on the desktop", func() {
		ready("desk-alice")
		// What an admin added by hand stays.
		pass("desk")
		Expect(desktop("desk-alice").Spec.Expose.Host).To(Equal("desk.example.org"))
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Ready: 1, Free: 1}))

		reported("desk-alice", func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(2 * time.Minute) })
		probe = busy
		instance("desk-alice")
		Expect(*getClaim("alice").Spec.Running).To(BeTrue())
		pass("desk")
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Ready: 1, InSession: 1, Free: 1}))

		reported("desk-alice", func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(2 * time.Minute) })
		probe = free
		instance("desk-alice")
		Expect(*getClaim("alice").Spec.Running).To(BeFalse())
		d := desktop("desk-alice")
		Expect(*d.Spec.Running).To(BeTrue())
		Expect(d.Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))

		pass("desk")
		Expect(*desktop("desk-alice").Spec.Running).To(BeFalse())
		instance("desk-alice")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("desk-alice"), dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(BeZero())
		// The person starts it again where it was stopped.
		setRunning("alice", "desk", true)
		Expect(*desktop("desk-alice").Spec.Running).To(BeTrue())
	})

	It("deletes the desktop and its home when its claim is deleted", func() {
		old := desktop("desk-alice")
		// Whatever a desktop is made of goes with it: garbage collection
		// follows the owner references.
		for _, list := range []client.ObjectList{
			&corev1.PersistentVolumeClaimList{}, &corev1.SecretList{}, &appsv1.DeploymentList{}, &corev1.ServiceList{},
			&networkingv1.NetworkPolicyList{}, &rbacv1.RoleList{}, &rbacv1.RoleBindingList{},
		} {
			Expect(k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{labelInstance: "desk-alice"})).To(Succeed())
			items, err := meta.ExtractList(list)
			Expect(err).NotTo(HaveOccurred())
			Expect(items).NotTo(BeEmpty(), "%T", list)
			for _, item := range items {
				Expect(metav1.IsControlledBy(item.(client.Object), old)).To(BeTrue(), "%T", list)
			}
		}

		// Deleted in the foreground, the desktop keeps its name and its
		// seat until its pod and its home are gone.
		Expect(k8sClient.Delete(ctx, getClaim("alice"))).To(Succeed())
		pass("desk")
		leaving := desktop("desk-alice")
		Expect(leaving.UID).To(Equal(old.UID))
		Expect(leaving.DeletionTimestamp).NotTo(BeNil())
		Expect(leaving.Finalizers).To(ConsistOf(metav1.FinalizerDeleteDependents))
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Free: 1}))

		collect("desk")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, "desk-alice")).To(BeTrue())
		Expect(counts("desk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Free: 2}))
	})

	It("gives an idle Shared desktop back, home and all", func() {
		makePool("kiosk", vdiv1alpha1.VdiPoolSpec{
			Seats: 1, Assignment: vdiv1alpha1.AssignmentShared, IdleTimeout: &metav1.Duration{Duration: time.Minute},
		})
		claim("erin", "kiosk", "erin")
		name := status("erin").DesktopName
		Expect(name).To(HavePrefix("kiosk-"))
		Expect(name).NotTo(Equal("kiosk-erin"))
		Expect(desktop(name).Spec.Owner).To(Equal("erin"))

		ready(name)
		reported(name, func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(2 * time.Minute) })
		instance(name)
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "erin")).To(BeTrue())
		Expect(*desktop(name).Spec.Running).To(BeTrue())

		pass("kiosk")
		collect("kiosk")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, name)).To(BeTrue())
		Expect(counts("kiosk")).To(Equal(vdiv1alpha1.VdiPoolStatus{Free: 1}))
	})

	It("keeps warm desktops ahead of claims, within its seats", func() {
		makePool("lab", vdiv1alpha1.VdiPoolSpec{Seats: 2, Warm: 1, IdleTimeout: &metav1.Duration{Duration: time.Minute}})
		Expect(counts("lab")).To(Equal(vdiv1alpha1.VdiPoolStatus{Warm: 1, Free: 1}))
		first := warmOnes("lab")
		Expect(first).To(HaveLen(1))
		warm := desktop(first[0])
		Expect(warm.Name).To(HavePrefix("lab-"))
		Expect(warm.Spec.Owner).To(BeEmpty())
		Expect(*warm.Spec.Running).To(BeTrue())
		Expect(warm.Labels).NotTo(HaveKey(labelClaimUID))
		pass("lab")
		Expect(desktops("lab")).To(HaveLen(1))

		// Nobody sits idle at a warm desktop: it stays up.
		ready(warm.Name)
		reported(warm.Name, func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(2 * time.Minute) })
		instance(warm.Name)
		warm = desktop(warm.Name)
		Expect(*warm.Spec.Running).To(BeTrue())
		Expect(warm.Status.LastActive).To(BeNil())
		pass("lab")
		Expect(counts("lab")).To(Equal(vdiv1alpha1.VdiPoolStatus{Warm: 1, Ready: 1, Free: 1}))

		// A claim takes the warm one, and the pool makes the next.
		c := claim("frank", "lab", "frank")
		Expect(status("frank")).To(Equal(bound(warm.Name)))
		taken := desktop(warm.Name)
		Expect(taken.UID).To(Equal(warm.UID))
		Expect(taken.Spec.Owner).To(Equal("frank"))
		Expect(taken.Labels).To(HaveKeyWithValue(labelClaim, "frank"))
		Expect(taken.Labels).To(HaveKeyWithValue(labelClaimUID, string(c.UID)))
		Expect(counts("lab")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Warm: 1, Ready: 1}))
		second := warmOnes("lab")
		Expect(second).To(HaveLen(1))
		Expect(second).NotTo(Equal(first))

		// The idle clock starts when the person gets the desktop.
		instance(warm.Name)
		Expect(desktop(warm.Name).Status.LastActive.Time).To(BeTemporally("~", time.Now(), 10*time.Second))
		Expect(*getClaim("frank").Spec.Running).To(BeTrue())

		// Warm desktops never take the pool above its seats.
		claim("gina", "lab", "gina")
		Expect(status("gina")).To(Equal(bound(second[0])))
		Expect(desktops("lab")).To(HaveLen(2))
		Expect(counts("lab")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 2, Ready: 1}))

		// A seat comes back: so does a warm desktop.
		leave("gina", "lab")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, second[0])).To(BeTrue())
		Expect(warmOnes("lab")).To(HaveLen(1))
		// Warm lowered: the spare goes.
		changePool("lab", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Warm = 0 })
		collect("lab")
		Expect(warmOnes("lab")).To(BeEmpty())
		Expect(counts("lab")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Ready: 1, Free: 1}))
	})

	It("deletes a Personal claim whose desktop saw no session for releaseAfter", func() {
		makePool("lease", vdiv1alpha1.VdiPoolSpec{Seats: 1, ReleaseAfter: &metav1.Duration{Duration: time.Hour}})
		claim("hana", "lease", "hana")
		Expect(lastUsed("hana")).To(BeTemporally("~", time.Now(), 10*time.Second))
		ready("lease-hana")

		// Nobody used the desktop yet: it counts from when the claim got
		// it, however long it was Ready before, warm.
		readyFor("lease-hana", true, 2*time.Hour)
		reported("lease-hana", func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(2 * time.Hour) })
		usedAgo("hana", 50*time.Minute)
		Expect(pass("lease").RequeueAfter).To(about(10 * time.Minute))

		// A session the desktop saw since counts, whatever the claim kept.
		usedAgo("hana", 2*time.Hour)
		reported("lease-hana", func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(10 * time.Minute) })
		Expect(pass("lease").RequeueAfter).To(about(50 * time.Minute))
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeFalse())

		// In a session, however long ago the status was written.
		reported("lease-hana", func(s *vdiv1alpha1.VdiInstanceStatus) {
			s.LastActive, s.SessionState = ago(2*time.Hour), sessionBusy
		})
		pass("lease")
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeFalse())

		// Free as of the last probe, a session since: Sunshine is asked again.
		reported("lease-hana", func(s *vdiv1alpha1.VdiInstanceStatus) { s.SessionState = sessionFree })
		probe = busy
		before := probes
		Expect(pass("lease").RequeueAfter).To(Equal(requeueReady))
		Expect(probes - before).To(Equal(1))
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeFalse())
		// No answer is no proof nobody watches.
		probe = nil
		pass("lease")
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeFalse())

		probe = free
		pass("lease")
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeTrue())
		pass("lease")
		collect("lease")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, "lease-hana")).To(BeTrue())
		Expect(counts("lease")).To(Equal(vdiv1alpha1.VdiPoolStatus{Free: 1}))
	})

	It("stops the clock of releaseAfter while a running desktop is not Ready", func() {
		claim("hana", "lease", "hana")
		// Its class's image is bad: the desktop never got Ready, and its
		// person could not use it. Their home does not go for that.
		readyFor("lease-hana", false, 3*time.Hour)
		usedAgo("hana", 2*time.Hour)
		Expect(pass("lease").RequeueAfter).To(BeZero())
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeFalse())
		// The seat stays held.
		Expect(counts("lease")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1}))

		// Ready at last, it counts from then, not from before it could be used.
		readyFor("lease-hana", true, 10*time.Minute)
		Expect(pass("lease").RequeueAfter).To(about(50 * time.Minute))

		// Its node lost, it stops counting again, however old its last session.
		reported("lease-hana", func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(3 * time.Hour) })
		readyFor("lease-hana", false, 2*time.Hour)
		Expect(pass("lease").RequeueAfter).To(BeZero())
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeFalse())

		// Stopped by its person, it counts from the stop: not from when it
		// lost Ready, which would take the claim and its home at once.
		setRunning("hana", "lease", false)
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeFalse())
		Expect(lastUsed("hana")).To(BeTemporally("~", time.Now(), 10*time.Second))
		Expect(pass("lease").RequeueAfter).To(about(time.Hour))

		// It goes releaseAfter after the stop. No pod, no Sunshine to ask.
		usedAgo("hana", 50*time.Minute)
		Expect(pass("lease").RequeueAfter).To(about(10 * time.Minute))
		usedAgo("hana", 2*time.Hour)
		before := probes
		pass("lease")
		Expect(probes).To(Equal(before))
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "hana")).To(BeTrue())
		pass("lease")
		collect("lease")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, "lease-hana")).To(BeTrue())
	})

	It("takes no desktop while it comes up", func() {
		claim("ines", "lease", "ines")
		setRunning("ines", "lease", false)
		usedAgo("ines", 2*time.Hour)
		// Started as its time is up: the clock starts again, then waits
		// for the desktop to be Ready.
		setRunning("ines", "lease", true)
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "ines")).To(BeFalse())
		Expect(lastUsed("ines")).To(BeTemporally("~", time.Now(), 10*time.Second))
		Expect(pass("lease").RequeueAfter).To(BeZero())

		ready("lease-ines")
		readyFor("lease-ines", true, 2*time.Hour)
		reported("lease-ines", func(s *vdiv1alpha1.VdiInstanceStatus) { s.LastActive = ago(50 * time.Minute) })
		usedAgo("ines", 2*time.Hour)
		Expect(pass("lease").RequeueAfter).To(about(10 * time.Minute))

		// Stopped on the desktop, by an admin's hand, it forgets its last
		// session and no stop on the claim dates it. The pool starts it
		// again, as the claim says, and does not take it meanwhile.
		d := desktop("lease-ines")
		d.Spec.Running = ptr.To(false)
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		instance("lease-ines")
		Expect(desktop("lease-ines").Status.LastActive).To(BeNil())
		Expect(pass("lease").RequeueAfter).To(BeZero())
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "ines")).To(BeFalse())
		Expect(*desktop("lease-ines").Spec.Running).To(BeTrue())
		leave("ines", "lease")
	})

	It("takes nobody's desktop when seats are lowered, and binds nothing until under them", func() {
		makePool("shrink", vdiv1alpha1.VdiPoolSpec{Seats: 2})
		claim("s1", "shrink", "ivan")
		claim("s2", "shrink", "judy")
		changePool("shrink", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Seats = 1 })
		claim("s3", "shrink", "kim")

		Expect(status("s1")).To(Equal(bound("shrink-ivan")))
		Expect(status("s2")).To(Equal(bound("shrink-judy")))
		Expect(status("s3").Phase).To(Equal(vdiv1alpha1.ClaimWaiting))
		Expect(desktops("shrink")).To(HaveLen(2))
		Expect(counts("shrink")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 2, Waiting: 1}))

		// One gone, the pool is at its seats, not under them.
		leave("s1", "shrink")
		Expect(status("s3")).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimWaiting, Position: 1, ObservedGeneration: 1,
			Message: "every seat of pool shrink is taken",
		}))
		Expect(desktops("shrink")).To(HaveLen(1))

		leave("s2", "shrink")
		Expect(status("s3")).To(Equal(bound("shrink-kim")))
		Expect(counts("shrink")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1}))
	})

	It("makes no desktop while its class does not exist", func() {
		makePool("late", vdiv1alpha1.VdiPoolSpec{ClassName: "pool-late", Seats: 1, Warm: 1})
		cond := meta.FindStatusCondition(poolStatus("late").Conditions, ConditionReady)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("ClassNotFound"))
		Expect(cond.Message).To(Equal("VdiClass pool-late does not exist"))
		Expect(desktops("late")).To(BeEmpty())

		claim("l1", "late", "lee")
		Expect(status("l1")).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimWaiting, Position: 1, ObservedGeneration: 1,
			Message: "VdiClass pool-late does not exist",
		}))
		Expect(desktops("late")).To(BeEmpty())

		late := &vdiv1alpha1.VdiClass{ObjectMeta: metav1.ObjectMeta{Name: "pool-late"}, Spec: vdiv1alpha1.VdiClassSpec{Image: testImage}}
		Expect(k8sClient.Create(ctx, late)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, late)
		// On a cluster the class watch brings this pass.
		Expect(r.poolsOfClass(ctx, late)).To(ConsistOf(reconcile.Request{NamespacedName: key("late")}))
		pass("late")
		Expect(status("l1")).To(Equal(bound("late-lee")))
		Expect(meta.IsStatusConditionTrue(poolStatus("late").Conditions, ConditionReady)).To(BeTrue())
	})

	It("gives no desktop to a new claim while closed, and keeps those it gave", func() {
		makePool("closing", vdiv1alpha1.VdiPoolSpec{Seats: 3, Warm: 1})
		claim("c1", "closing", "nora")
		nora := status("c1").DesktopName
		Expect(status("c1")).To(Equal(bound(nora)))
		warm := warmOnes("closing")
		Expect(warm).To(HaveLen(1))

		changePool("closing", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Closed = true })
		claim("c2", "closing", "omar")
		Expect(status("c2")).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimWaiting, Position: 1, ObservedGeneration: 1,
			Message: "pool closing is closed",
		}))
		// The warm one is not taken, nor kept: nobody may take it.
		collect("closing")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, warm[0])).To(BeTrue())
		Expect(warmOnes("closing")).To(BeEmpty())
		// Whoever holds a desktop keeps it, and starts and stops it.
		setRunning("c1", "closing", false)
		Expect(*desktop(nora).Spec.Running).To(BeFalse())
		Expect(status("c1").Phase).To(Equal(vdiv1alpha1.ClaimBound))
		Expect(counts("closing")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Stopped: 1, Free: 2, Waiting: 1}))

		// Open again, it serves its queue and warms again.
		changePool("closing", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Closed = false })
		Expect(status("c2")).To(Equal(bound("closing-omar")))
		Expect(warmOnes("closing")).To(HaveLen(1))
	})

	It("refuses to delete a pool while a claim holds a desktop of it", func() {
		pool := makePool("studio", vdiv1alpha1.VdiPoolSpec{Seats: 1})
		claim("st1", "studio", "mona")
		claim("st2", "studio", "nils")
		Expect(counts("studio")).To(Equal(vdiv1alpha1.VdiPoolStatus{Held: 1, Waiting: 1}))
		refused := SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring("VdiPool studio holds 1 desktop and its home: "+
				"set spec.closed, delete its VdiClaims, then the pool")),
		)
		// The policy takes effect a moment after it is created. Nobody is
		// exempt by a verb: this client is a cluster admin.
		Eventually(func() error { return k8sClient.Delete(ctx, pool, client.DryRunAll) }, "20s", "200ms").Should(refused)
		// Stopped, a desktop still holds its home.
		setRunning("st1", "studio", false)
		for _, propagation := range []metav1.DeletionPropagation{
			metav1.DeletePropagationBackground, metav1.DeletePropagationForeground, metav1.DeletePropagationOrphan,
		} {
			Expect(k8sClient.Delete(ctx, pool, client.PropagationPolicy(propagation))).To(refused, string(propagation))
		}
		Expect(desktop("studio-mona").DeletionTimestamp).To(BeNil())

		// Emptied for good: closed first, or the next in line takes the seat.
		changePool("studio", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Closed = true })
		Expect(k8sClient.Delete(ctx, getClaim("st1"))).To(Succeed())
		// Until a pass counts it given back.
		Expect(k8sClient.Delete(ctx, pool, client.DryRunAll)).To(refused)
		pass("studio")
		collect("studio")
		Expect(gone(&vdiv1alpha1.VdiInstance{}, "studio-mona")).To(BeTrue())
		// A waiting claim holds nothing.
		Expect(status("st2").Phase).To(Equal(vdiv1alpha1.ClaimWaiting))
		Expect(counts("studio")).To(Equal(vdiv1alpha1.VdiPoolStatus{Free: 1, Waiting: 1}))
		Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
		pass("studio")
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "st2")).To(BeTrue())
	})

	It("counts a claim held before it binds it: a delete in between is refused", func() {
		makePool("swift", vdiv1alpha1.VdiPoolSpec{Seats: 2, Warm: 1})
		warm := warmOnes("swift")
		Expect(warm).To(HaveLen(1))
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "sw1", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "swift", User: "pia"},
		})).To(Succeed())
		tried, refusal := false, error(nil)
		raced := racing(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				// The bind of the warm desktop, ready to dial the moment it is given.
				if obj.GetName() == warm[0] && !tried {
					tried = true
					refusal = k8sClient.Delete(ctx, &vdiv1alpha1.VdiPool{ObjectMeta: metav1.ObjectMeta{Name: "swift", Namespace: ns}})
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		_, err := raced.reconcilePool(ctx, reconcile.Request{NamespacedName: key("swift")})
		Expect(err).NotTo(HaveOccurred())
		Expect(tried).To(BeTrue())
		Expect(refusal).To(MatchError(ContainSubstring("VdiPool swift holds 1 desktop and its home")))
		Expect(status("sw1")).To(Equal(bound(warm[0])))
	})

	It("binds nothing when a delete came before the count", func() {
		for _, propagation := range []metav1.DeletionPropagation{
			metav1.DeletePropagationBackground, metav1.DeletePropagationForeground,
		} {
			name := "gone-" + strings.ToLower(string(propagation))
			pool := makePool(name, vdiv1alpha1.VdiPoolSpec{Seats: 1})
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiClaim{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: name, User: "quinn"},
			})).To(Succeed())
			tried := false
			raced := racing(interceptor.Funcs{
				SubResourcePatch: func(
					ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch,
					opts ...client.SubResourcePatchOption,
				) error {
					if _, ok := obj.(*vdiv1alpha1.VdiPool); ok && !tried {
						tried = true
						// Nothing is held yet: it passes.
						Expect(k8sClient.Delete(ctx, pool, client.PropagationPolicy(propagation))).To(Succeed())
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			result, err := raced.reconcilePool(ctx, reconcile.Request{NamespacedName: key(name)})
			Expect(err).NotTo(HaveOccurred())
			Expect(tried).To(BeTrue())
			Expect(result.RequeueAfter).To(Equal(time.Second))
			Expect(desktops(name)).To(BeEmpty(), name)
			Expect(getClaim(name).Status).To(BeZero(), name)

			if propagation == metav1.DeletePropagationForeground {
				// The pool waits for the garbage collector: the test plays it.
				going := &vdiv1alpha1.VdiPool{}
				Expect(k8sClient.Get(ctx, key(name), going)).To(Succeed())
				pass(name)
				Expect(desktops(name)).To(BeEmpty(), name)
				going.Finalizers = nil
				Expect(k8sClient.Update(ctx, going)).To(Succeed())
			}
			pass(name)
			Expect(status(name)).To(Equal(vdiv1alpha1.VdiClaimStatus{
				Phase: vdiv1alpha1.ClaimWaiting, Message: "VdiPool " + name + " does not exist",
			}))
		}
	})

	It("binds nothing on a cached count the pool no longer has", func() {
		makePool("stale", vdiv1alpha1.VdiPoolSpec{Seats: 1})
		claim("sa1", "stale", "rita")
		cached := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, key("stale"), cached)).To(Succeed())
		Expect(cached.Status.Held).To(Equal(int32(1)))
		leave("sa1", "stale")
		Expect(counts("stale").Held).To(BeZero())

		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "sa2", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "stale", User: "sam"},
		})).To(Succeed())
		// The count read is the one held before: a delete now would pass.
		raced := racing(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if p, ok := obj.(*vdiv1alpha1.VdiPool); ok && k == key("stale") {
					cached.DeepCopyInto(p)
					return nil
				}
				return c.Get(ctx, k, obj, opts...)
			},
		})
		result, err := raced.reconcilePool(ctx, reconcile.Request{NamespacedName: key("stale")})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(time.Second))
		Expect(desktops("stale")).To(BeEmpty())

		pass("stale")
		Expect(status("sa2")).To(Equal(bound("stale-sam")))
		Expect(counts("stale").Held).To(Equal(int32(1)))
	})

	It("keeps a claim whose desktop outlived its pool, until the desktop goes", func() {
		pool := makePool("relic", vdiv1alpha1.VdiPoolSpec{Seats: 1})
		claim("re1", "relic", "tess")
		// A path around the policy: a cluster admin writes the count, and
		// orphans the desktop.
		Expect(k8sClient.Get(ctx, key("relic"), pool)).To(Succeed())
		before := pool.DeepCopy()
		pool.Status.Held = 0
		Expect(k8sClient.Status().Patch(ctx, pool, client.MergeFrom(before))).To(Succeed())
		Expect(k8sClient.Delete(ctx, pool, client.PropagationPolicy(metav1.DeletePropagationOrphan))).To(Succeed())
		// The garbage collector orphans the desktop, then lets the pool go:
		// the test plays it.
		orphan := desktop("relic-tess")
		orphan.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, orphan)).To(Succeed())
		Expect(k8sClient.Get(ctx, key("relic"), pool)).To(Succeed())
		pool.Finalizers = nil
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())

		pass("relic")
		kept := bound("relic-tess")
		kept.Message = "VdiPool relic does not exist"
		Expect(status("re1")).To(Equal(kept))
		Expect(k8sClient.Delete(ctx, orphan)).To(Succeed())
		pass("relic")
		Expect(gone(&vdiv1alpha1.VdiClaim{}, "re1")).To(BeTrue())
	})

	It("lets a pool that holds warm desktops alone be deleted, and takes them with it", func() {
		pool := makePool("spare", vdiv1alpha1.VdiPoolSpec{Seats: 2, Warm: 2})
		Expect(counts("spare")).To(Equal(vdiv1alpha1.VdiPoolStatus{Warm: 2}))
		Expect(k8sClient.Get(ctx, key("spare"), pool)).To(Succeed())
		Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
		pass("spare")
		// Garbage collection deletes what the pool controls. envtest runs
		// none: the test plays it.
		owned := desktops("spare")
		Expect(owned).To(HaveLen(2))
		for i := range owned {
			Expect(metav1.IsControlledBy(&owned[i], pool)).To(BeTrue())
			Expect(k8sClient.Delete(ctx, &owned[i])).To(Succeed())
		}
	})

	It("lets a pool no pass has served be deleted", func() {
		fresh := &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: "fresh", Namespace: ns},
			Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: class, Seats: 1},
		}
		Expect(k8sClient.Create(ctx, fresh)).To(Succeed())
		Expect(poolStatus("fresh").Held).To(BeZero())
		Expect(k8sClient.Delete(ctx, fresh)).To(Succeed())
	})

	// envtest runs no namespace controller and no garbage collector: the
	// test plays both.
	It("empties a namespace being deleted, whatever order its objects go in", func() {
		sweeper := systemClient("pool-sweeper", "system:controller:namespace-controller")
		pools, claims, instances := &vdiv1alpha1.VdiPool{}, &vdiv1alpha1.VdiClaim{}, &vdiv1alpha1.VdiInstance{}
		for i, tc := range []struct {
			order   []client.Object
			manager bool
		}{
			{[]client.Object{pools, claims, instances}, true},
			{[]client.Object{claims, instances, pools}, true},
			{[]client.Object{instances, pools, claims}, true},
			// The manager gone, held is never counted again.
			{[]client.Object{claims, instances, pools}, false},
		} {
			space := "vdi-pool-end-" + strconv.Itoa(i)
			at := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: space} }
			passIn := func() error {
				_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: at("doomed")})
				return err
			}
			serve := func() {
				GinkgoHelper()
				if err := passIn(); tc.manager && err != nil {
					// What the pool would make again, the namespace refuses.
					Expect(apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause)).To(BeTrue(), err.Error())
				}
			}
			collectIn := func() {
				GinkgoHelper()
				list := &vdiv1alpha1.VdiInstanceList{}
				Expect(k8sClient.List(ctx, list, client.InNamespace(space))).To(Succeed())
				for i := range list.Items {
					d := &list.Items[i]
					switch owner := metav1.GetControllerOf(d); {
					case !d.DeletionTimestamp.IsZero():
						d.Finalizers = nil
						Expect(k8sClient.Update(ctx, d)).To(Succeed())
					case owner != nil && apierrors.IsNotFound(k8sClient.Get(ctx, at(owner.Name), &vdiv1alpha1.VdiPool{})):
						Expect(k8sClient.Delete(ctx, d)).To(Succeed())
					}
				}
			}

			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: space}})).To(Succeed())
			pool := &vdiv1alpha1.VdiPool{
				ObjectMeta: metav1.ObjectMeta{Name: "doomed", Namespace: space},
				Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: class, Seats: 3, Warm: 1},
			}
			Expect(k8sClient.Create(ctx, pool)).To(Succeed())
			Expect(passIn()).To(Succeed())
			for _, user := range []string{"una", "vic"} {
				Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiClaim{
					ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: space},
					Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "doomed", User: user},
				})).To(Succeed())
				Expect(passIn()).To(Succeed())
			}
			// RBAC takes effect a moment after it is created.
			Eventually(func() error { return sweeper.Delete(ctx, pool, client.DryRunAll) }, "20s", "200ms").
				Should(MatchError(ContainSubstring("holds 2 desktops")))

			Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: space}})).To(Succeed())
			// The policy reads the namespace from a cache.
			Eventually(func() error { return sweeper.Delete(ctx, pool, client.DryRunAll) }, "20s", "200ms").Should(Succeed())
			for _, kind := range tc.order {
				Expect(sweeper.DeleteAllOf(ctx, kind, client.InNamespace(space),
					client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed(), "%s: %T", space, kind)
				serve()
				collectIn()
				serve()
			}
			for _, list := range []client.ObjectList{
				&vdiv1alpha1.VdiPoolList{}, &vdiv1alpha1.VdiClaimList{}, &vdiv1alpha1.VdiInstanceList{},
			} {
				Expect(k8sClient.List(ctx, list, client.InNamespace(space))).To(Succeed())
				Expect(meta.ExtractList(list)).To(BeEmpty(), "%s: %T", space, list)
			}
		}
	})

	It("keeps a claim for a pool yet to come, and says why it waits", func() {
		c := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "early", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "to-come", User: "mona"},
		}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		Expect(poolOfClaim(ctx, c)).To(ConsistOf(reconcile.Request{NamespacedName: key("to-come")}))
		pass("to-come")
		Expect(status("early")).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimWaiting, Message: "VdiPool to-come does not exist",
		}))
		makePool("to-come", vdiv1alpha1.VdiPoolSpec{Seats: 1})
		Expect(status("early")).To(Equal(bound("to-come-mona")))
	})
})
