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
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var (
	poolFieldsPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdiinstance_pool_fields.yaml")
	poolFieldsPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdiinstance_pool_fields_binding.yaml")

	poolSpecCompare      = regexp.MustCompile(`^!variables\.heldToPool \|\| object\.spec\.\?(\w+) == oldObject\.spec\.\?(\w+)$`)
	poolOtherValidations = []string{
		"!variables.relabeled || variables.seats",
		"variables.refs == variables.oldRefs || variables.seats || variables.collects",
		"!variables.heldToPool || variables.finalizers == variables.oldFinalizers || variables.unfinalizes",
	}
)

func installPoolFieldsPolicy(namespaces ...string) {
	installPolicy(poolFieldsPolicyFile, poolFieldsPolicyBindingFile, namespaces...)
}

// A spec field added later is the pool's alone only if the policy
// compares it; this fails until it does, or it is declared the owner's.
func TestPoolFieldsPolicyHoldsEverySpecField(t *testing.T) {
	_, held, rest := heldSpecFields(t, poolFieldsPolicyFile, poolSpecCompare)
	slices.Sort(rest)
	want := slices.Clone(poolOtherValidations)
	slices.Sort(want)
	if !slices.Equal(rest, want) {
		t.Errorf("the policy's other validations are %q, want %q", rest, want)
	}
	expectSpecHeld(t, reflect.TypeFor[vdiv1alpha1.VdiInstanceSpec](), held, map[string]bool{"pairing": true})
}

// Whoever may write desktops, a pool's subject among them, under every
// policy config/policy ships for desktops and claims.
var _ = Describe("Pool fields policy", Ordered, func() {
	const (
		ns    = "vdi-pool-fields"
		class = "pool-fields-desktop"
	)
	var (
		r                    *VdiInstanceReconciler
		alice, mallory, dora client.Client
	)

	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	poolPass := func(pool string) {
		GinkgoHelper()
		_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key(pool)})
		Expect(err).NotTo(HaveOccurred())
	}
	pass := func(name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d
	}
	claimStatus := func(name string) vdiv1alpha1.VdiClaimStatus {
		GinkgoHelper()
		c := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key(name), c)).To(Succeed())
		return c.Status
	}
	patch := func(c client.Client, name string, body map[string]any) error {
		data, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		return c.Patch(ctx, &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
			client.RawPatch(types.MergePatchType, data))
	}
	spec := func(fields map[string]any) map[string]any { return map[string]any{"spec": fields} }
	labels := func(fields map[string]any) map[string]any {
		return map[string]any{"metadata": map[string]any{"labels": fields}}
	}
	byPolicy := func(message string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("vdiinstance-pool-fields")),
			MatchError(ContainSubstring(message)),
		)
	}
	relabel := byPolicy("only the pool's manager, which holds seat on it, sets, changes or removes a desktop's pool and claim labels")
	rereference := byPolicy(
		"only the pool's manager, which holds seat on it, sets, changes or removes a desktop's VdiPool owner reference")
	poolRef := func(pool *vdiv1alpha1.VdiPool) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiPool", Name: pool.Name,
			UID: pool.UID, Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
		}}
	}
	bind := func(user string, rules ...rbacv1.PolicyRule) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: ns}, Rules: rules})).
			To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: user},
		})).To(Succeed())
	}
	group := vdiv1alpha1.GroupVersion.Group
	desktopEditor := rbacv1.PolicyRule{
		APIGroups: []string{group}, Resources: []string{"vdiinstances"},
		Verbs: []string{"create", "delete", "get", "list", "patch", "update", "watch"},
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		c := &vdiv1alpha1.VdiClass{
			ObjectMeta: metav1.ObjectMeta{Name: class},
			Spec: vdiv1alpha1.VdiClassSpec{
				Image: testImage,
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
			},
		}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, c)
		installClaimPolicy(ns)
		installClaimUserRole()
		installOwnerGrantsPolicy(ns)
		installPolicy(policyFile, policyBindingFile, ns)
		installPoolFieldsPolicy(ns)

		// mallory edits desktops, reads pools as view grants, and is a
		// subject of pool one. dora edits desktops, reads pools, and holds
		// the shipped claim editor role, assign included.
		bind("pf-mallory", desktopEditor,
			rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{"vdipools"}, Verbs: []string{"get", "list"}})
		bind("pf-dora", desktopEditor,
			rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{"vdipools"}, Verbs: []string{"get", "list"}})
		claimEditor := &rbacv1.ClusterRole{}
		Expect(readManifest(claimEditorRoleFile, claimEditor)).To(Succeed())
		claimEditor.Name = "pool-fields-claim-editor"
		Expect(k8sClient.Create(ctx, claimEditor)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, claimEditor)
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pf-dora-claims", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "pf-dora"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: claimEditor.Name},
		})).To(Succeed())
		manager := managerClient("pool-fields-manager")
		r = &VdiInstanceReconciler{
			Client: manager, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, string, int32) (*sunshine.ServerInfo, error) {
				return nil, errors.New("connection refused")
			},
		}
		alice, mallory, dora = userClient("pf-alice"), userClient("pf-mallory"), userClient("pf-dora")
		Eventually(func() error {
			return manager.List(ctx, &vdiv1alpha1.VdiClaimList{}, client.InNamespace(ns))
		}, "20s", "200ms").Should(Succeed())

		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: ns},
			Spec: vdiv1alpha1.VdiPoolSpec{
				ClassName: class, Seats: 1,
				Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "pf-alice"}, {Kind: rbacv1.UserKind, Name: "pf-mallory"}},
			},
		})).To(Succeed())
		poolPass("one")
		ac := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "one", User: "pf-alice"},
		}
		Eventually(func() error { return alice.Create(ctx, ac) }, "20s", "200ms").Should(Succeed())
		poolPass("one")
		Expect(claimStatus("alice").DesktopName).To(Equal("one-pf-alice"))
		// An admin's choice: the owner Role then grants its admin Secret.
		Expect(patch(k8sClient, "one-pf-alice", spec(map[string]any{"expose": map[string]any{"webUI": true}}))).To(Succeed())
		pass("one-pf-alice")
		// RBAC and the policy take effect a moment after they are created;
		// a dry run, so that nothing is relabeled meanwhile.
		probe := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+labelClaim+`":"probe"}}}`))
		Eventually(func() error {
			return mallory.Patch(ctx, desktop("one-pf-alice"), probe, client.DryRunAll)
		}, "20s", "200ms").Should(relabel)
	})

	It("keeps a desktop with its claim: relabeled, it goes to nobody else", func() {
		mc := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "mallory", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "one", User: "pf-mallory"},
		}
		Eventually(func() error { return mallory.Create(ctx, mc) }, "20s", "200ms").Should(Succeed())
		poolPass("one")
		Expect(claimStatus("mallory").Phase).To(Equal(vdiv1alpha1.ClaimWaiting))

		// The owner grants policy refuses her the owner, and so does this
		// one. The labels are what the pool reads it from.
		Expect(patch(mallory, "one-pf-alice", spec(map[string]any{"owner": "pf-mallory"}))).
			To(WithTransform(apierrors.IsForbidden, BeTrue()))
		Expect(patch(mallory, "one-pf-alice", labels(map[string]any{labelClaim: "mallory", labelClaimUID: string(mc.UID)}))).
			To(relabel)
		// Dropped, the next in line would get it.
		Expect(patch(mallory, "one-pf-alice", labels(map[string]any{labelClaim: nil, labelClaimUID: nil}))).To(relabel)
		Expect(patch(mallory, "one-pf-alice", labels(map[string]any{labelPool: nil}))).To(relabel)

		poolPass("one")
		pass("one-pf-alice")
		Expect(desktop("one-pf-alice").Spec.Owner).To(Equal("pf-alice"))
		Expect(claimStatus("alice").DesktopName).To(Equal("one-pf-alice"))
		Expect(claimStatus("mallory").Phase).To(Equal(vdiv1alpha1.ClaimWaiting))
		err := mallory.Get(ctx, key("one-pf-alice-sunshine-admin"), &corev1.Secret{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
	})

	It("makes its own warm desktops: one planted in it is refused", func() {
		pool := &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: "design", Namespace: ns},
			Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: class, Seats: 2, Warm: 1},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		// Its UID is the view role's to read.
		seen := &vdiv1alpha1.VdiPool{}
		Eventually(func() error { return mallory.Get(ctx, key("design"), seen) }, "20s", "200ms").Should(Succeed())
		planted := func(name string) *vdiv1alpha1.VdiInstance {
			return &vdiv1alpha1.VdiInstance{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, OwnerReferences: poolRef(seen)},
				Spec: vdiv1alpha1.VdiInstanceSpec{
					Image:  "registry.example/evil:1",
					Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{WebUI: ptr.To(true)}},
				},
			}
		}
		labeled := planted("design-planted")
		labeled.Labels = map[string]string{labelPool: "design"}
		Expect(mallory.Create(ctx, labeled)).To(relabel)
		Expect(mallory.Create(ctx, planted("design-referenced"))).To(rereference)
		// Nor on one of her own made by hand.
		Expect(mallory.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "mallory-desk", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Image: "registry.example/evil:1"},
		})).To(Succeed())
		Expect(patch(mallory, "mallory-desk", map[string]any{"metadata": map[string]any{
			"labels": map[string]any{labelPool: "design"}, "ownerReferences": poolRef(seen),
		}})).To(relabel)
		// Claim labels without the pool label are no pool's either.
		Expect(patch(mallory, "mallory-desk", labels(map[string]any{labelClaim: "alice"}))).To(relabel)
		claimOnly := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: "claim-only", Namespace: ns, Labels: map[string]string{labelClaimUID: "0b2f8a4e-6f0b-4a53-9e0c-0d3a6b7c8d9e"},
			},
			Spec: vdiv1alpha1.VdiInstanceSpec{Image: testImage},
		}
		Expect(mallory.Create(ctx, claimOnly)).To(relabel)
		Expect(k8sClient.Create(ctx, claimOnly, client.DryRunAll)).To(Succeed())

		poolPass("design")
		list := &vdiv1alpha1.VdiInstanceList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{labelPool: "design"})).To(Succeed())
		Expect(list.Items).To(HaveLen(1))
		Expect(list.Items[0].Spec.Image).To(BeEmpty())
		Expect(list.Items[0].Spec.ClassName).To(Equal(class))
	})

	It("keeps the spec of a pool's desktop to the pool, and spec.pairing to its owner", func() {
		for field, value := range map[string]any{
			"image":       "registry.example/evil:1",
			"className":   "other",
			"running":     false,
			"idleTimeout": "1s",
			"expose":      map[string]any{"host": "evil.example.org"},
		} {
			Expect(patch(mallory, "one-pf-alice", spec(map[string]any{field: value}))).
				To(byPolicy("only the pool changes spec."+field+" of its desktop"), field)
		}
		Expect(desktop("one-pf-alice").Spec.Image).To(BeEmpty())
		// A finalizer would hang its delete at give back, and keep its home.
		hold := map[string]any{"metadata": map[string]any{"finalizers": []string{"example.com/hold"}}}
		Expect(patch(mallory, "one-pf-alice", hold)).To(byPolicy("changes metadata.finalizers of its desktop"))
		Expect(patch(dora, "one-pf-alice", hold)).To(byPolicy("changes metadata.finalizers of its desktop"))
		Expect(desktop("one-pf-alice").Finalizers).To(BeEmpty())
		Expect(patch(mallory, "one-pf-alice", map[string]any{"metadata": map[string]any{"annotations": map[string]any{
			"example.com/note": "free",
		}}})).To(Succeed())

		Expect(patch(alice, "one-pf-alice", spec(map[string]any{"pairing": map[string]any{"pin": "4693"}}))).To(Succeed())
		Expect(desktop("one-pf-alice").Spec.Pairing.PIN).To(Equal("4693"))
		// The pool writes what it decides, as before.
		p := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, key("one"), p)).To(Succeed())
		p.Spec.IdleTimeout = &metav1.Duration{Duration: 0}
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		poolPass("one")
		Expect(desktop("one-pf-alice").Spec.IdleTimeout).NotTo(BeNil())
	})

	It("lets a desktop editor without seat and the owner restart a pool's desktop", func() {
		restart := func(c client.Client, value string) {
			GinkgoHelper()
			Expect(patch(c, "one-pf-alice", map[string]any{
				"metadata": map[string]any{"annotations": map[string]any{annotationRestart: value}},
			})).To(Succeed())
			pass("one-pf-alice")
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key("one-pf-alice"), dep)).To(Succeed())
			Expect(dep.Spec.Template.Annotations).To(HaveKeyWithValue(annotationRestart, value))
			Expect(desktop("one-pf-alice").Status.Restart).To(Equal(value))
		}
		restart(mallory, "2026-11-28T10:00:00Z")
		restart(alice, "2026-11-28T10:05:00Z")
	})

	It("keeps a pool's desktops from an admin of claims too: assign is for claims", func() {
		// dora starts, stops and releases anyone's claim. She claims a
		// desktop of her own the way any admin of claims may.
		mine := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "dora", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "one", User: "pf-dora"},
		}
		Eventually(func() error { return dora.Create(ctx, mine) }, "20s", "200ms").Should(Succeed())
		poolPass("one")
		Expect(claimStatus("dora").Phase).To(Equal(vdiv1alpha1.ClaimWaiting))

		// Not alice's desktop, home and paired clients.
		Expect(patch(dora, "one-pf-alice", labels(map[string]any{labelClaim: "dora", labelClaimUID: string(mine.UID)}))).
			To(relabel)
		for field, value := range map[string]any{
			"image":  "registry.example/evil:1",
			"expose": map[string]any{"host": "evil.example.org"},
		} {
			Expect(patch(dora, "one-pf-alice", spec(map[string]any{field: value}))).
				To(byPolicy("only the pool changes spec."+field+" of its desktop"), field)
		}
		seen := &vdiv1alpha1.VdiPool{}
		Expect(dora.Get(ctx, key("design"), seen)).To(Succeed())
		planted := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: "design-dora", Namespace: ns, OwnerReferences: poolRef(seen),
				Labels: map[string]string{labelPool: "design"},
			},
			Spec: vdiv1alpha1.VdiInstanceSpec{Image: "registry.example/evil:1"},
		}
		Expect(dora.Create(ctx, planted)).To(relabel)

		poolPass("one")
		Expect(desktop("one-pf-alice").Spec.Owner).To(Equal("pf-alice"))
		Expect(claimStatus("alice").DesktopName).To(Equal("one-pf-alice"))
		Expect(dora.Delete(ctx, mine)).To(Succeed())
	})

	It("leaves the garbage collector, by its name, its finalizer and the orphaning of a pool's desktop", func() {
		// The name kube-controller-manager runs it under, with
		// --use-service-account-credentials.
		gc := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "system:controller:generic-garbage-collector"}, gc)).To(Succeed())
		Expect(gc.Subjects).To(ConsistOf(rbacv1.Subject{
			Kind: rbacv1.ServiceAccountKind, Name: "generic-garbage-collector", Namespace: "kube-system",
		}))
		collector := collectorClient()
		// A foreground delete puts its finalizer there; the test plays it.
		foreground := map[string]any{"metadata": map[string]any{"finalizers": []string{metav1.FinalizerDeleteDependents}}}
		unfinalized := map[string]any{"metadata": map[string]any{"finalizers": nil}}
		Expect(patch(k8sClient, "one-pf-alice", foreground)).To(Succeed())
		Eventually(func() error {
			return patch(collector, "one-pf-alice", unfinalized)
		}, "20s", "200ms").Should(Succeed())
		Expect(desktop("one-pf-alice").Finalizers).To(BeEmpty())
		// It adds none.
		Expect(patch(collector, "one-pf-alice", foreground)).To(byPolicy("changes metadata.finalizers of its desktop"))

		// Its verbs under another name are no proof. Dropped by one, the
		// pool made alice a second desktop while the first kept her home.
		bind("pf-collector-alike", rbacv1.PolicyRule{
			APIGroups: []string{group}, Resources: []string{"vdiinstances"}, Verbs: []string{"get", "patch", "update", "delete"},
		})
		alike := userClient("pf-collector-alike")
		Eventually(func() error {
			return patch(alike, "one-pf-alice", map[string]any{"metadata": map[string]any{"ownerReferences": nil}})
		}, "20s", "200ms").Should(rereference)
		// Whoever may delete it removes what a delete put there, and adds none.
		Expect(patch(k8sClient, "one-pf-alice", foreground)).To(Succeed())
		Expect(patch(alike, "one-pf-alice", unfinalized)).To(Succeed())
		Expect(patch(alike, "one-pf-alice", foreground)).To(byPolicy("changes metadata.finalizers of its desktop"))
		poolPass("one")
		held := &vdiv1alpha1.VdiInstanceList{}
		Expect(k8sClient.List(ctx, held, client.InNamespace(ns), client.MatchingLabels{labelPool: "one"})).To(Succeed())
		Expect(held.Items).To(ConsistOf(HaveField("Name", "one-pf-alice")))

		list := &vdiv1alpha1.VdiInstanceList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{labelPool: "design"})).To(Succeed())
		warm := list.Items[0].Name
		// It drops the reference of a pool deleted with orphan propagation.
		// It sets none, and nor does a desktop editor, or its alike, drop one.
		Expect(patch(mallory, warm, map[string]any{"metadata": map[string]any{"ownerReferences": nil}})).To(rereference)
		Expect(patch(alike, warm, map[string]any{"metadata": map[string]any{"ownerReferences": nil}})).To(rereference)
		Expect(patch(collector, warm, map[string]any{"metadata": map[string]any{"ownerReferences": nil}})).To(Succeed())
		Expect(desktop(warm).OwnerReferences).To(BeEmpty())
		seen := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, key("design"), seen)).To(Succeed())
		Expect(patch(collector, warm, map[string]any{"metadata": map[string]any{"ownerReferences": poolRef(seen)}})).
			To(rereference)

		// One with an owner too: the pool label it keeps says it is a
		// pool's, so its owner is granted no claim verb and none is asked.
		Expect(patch(collector, "one-pf-alice", map[string]any{"metadata": map[string]any{"ownerReferences": nil}})).
			To(Succeed())
		pass("one-pf-alice")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("one-pf-alice-owner-claim"), &rbacv1.RoleBinding{}))).To(BeTrue())
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, key("one-pf-alice-owner"), binding)).To(Succeed())
		Expect(binding.Subjects).To(ConsistOf(HaveField("Name", "pf-alice")))
	})

	It("lets whoever may delete a pool's desktop complete its foreground delete, and no more", func() {
		// As a controller manager without its own name per controller
		// runs the collector, with the collector's verbs.
		bind("pf-deleter", rbacv1.PolicyRule{
			APIGroups: []string{group}, Resources: []string{"vdiinstances"}, Verbs: []string{"get", "patch", "update", "delete"},
		})
		deleter := userClient("pf-deleter")
		mine := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "fay", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "design", User: "pf-fay"},
		}
		Expect(dora.Create(ctx, mine)).To(Succeed())
		poolPass("design")
		name := claimStatus("fay").DesktopName
		Expect(name).NotTo(BeEmpty())
		pass(name)
		// Given back: the pool deletes it in the foreground. envtest runs
		// no collector, so its finalizer stays until someone takes it off.
		Expect(dora.Delete(ctx, mine)).To(Succeed())
		poolPass("design")
		going := desktop(name)
		Expect(going.DeletionTimestamp).NotTo(BeNil())
		Expect(going.Finalizers).To(ConsistOf(metav1.FinalizerDeleteDependents))

		// The reference stays the collector's. A finalizer it may not add,
		// on a live desktop: the API server takes none on one being deleted.
		Eventually(func() error {
			return patch(deleter, name, map[string]any{"metadata": map[string]any{"ownerReferences": nil}})
		}, "20s", "200ms").Should(rereference)
		hold := map[string]any{"metadata": map[string]any{"finalizers": []string{"example.com/hold"}}}
		Expect(patch(deleter, "one-pf-alice", hold)).To(byPolicy("changes metadata.finalizers of its desktop"))
		Expect(patch(deleter, name, map[string]any{"metadata": map[string]any{"finalizers": nil}})).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(name), &vdiv1alpha1.VdiInstance{}))).To(BeTrue())
		poolPass("design")
	})

	It("still seats, warms and hands out its desktops: the manager holds seat", func() {
		warmOf := func() []string {
			GinkgoHelper()
			list := &vdiv1alpha1.VdiInstanceList{}
			Expect(k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{labelPool: "design"})).To(Succeed())
			var names []string
			for i := range list.Items {
				if d := &list.Items[i]; len(d.OwnerReferences) > 0 && d.Labels[labelClaim] == "" {
					names = append(names, d.Name)
				}
			}
			return names
		}
		// The one orphaned is no longer its own: it warms another.
		poolPass("design")
		warm := warmOf()
		Expect(warm).To(HaveLen(1))
		// An admin of claims claims for erin, as assign is for.
		Expect(dora.Create(ctx, &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "erin", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "design", User: "pf-erin"},
		})).To(Succeed())
		poolPass("design")
		Expect(claimStatus("erin").DesktopName).To(Equal(warm[0]))
		handed := desktop(warm[0])
		Expect(handed.Spec.Owner).To(Equal("pf-erin"))
		Expect(handed.Labels).To(HaveKeyWithValue(labelClaim, "erin"))
		Expect(warmOf()).To(HaveLen(1))
		Expect(warmOf()).NotTo(ContainElement(warm[0]))
	})
})
