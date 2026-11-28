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
	"encoding/json"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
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
)

var (
	claimPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdiclaim_entitlement.yaml")
	claimPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdiclaim_entitlement_binding.yaml")
	claimEditorRoleFile    = filepath.Join("..", "..", "config", "rbac", "vdiclaim_editor_role.yaml")
	claimUserRoleFile      = filepath.Join("..", "..", "config", "rbac", "vdiclaim_user_role.yaml")
)

// installClaimUserRole ships the ClusterRole pools bind their subjects
// to, under the name config/default gives it.
func installClaimUserRole() {
	role := &rbacv1.ClusterRole{}
	Expect(readManifest(claimUserRoleFile, role)).To(Succeed())
	role.Name = DefaultClaimUserRole
	Expect(k8sClient.Create(ctx, role)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, role)
}

func installClaimPolicy() {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	Expect(readManifest(claimPolicyFile, policy)).To(Succeed())
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, policy)
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	Expect(readManifest(claimPolicyBindingFile, binding)).To(Succeed())
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, binding)
}

var _ = Describe("Claim policy", Ordered, func() {
	const ns = "vdi-claim-policy"
	var alice, bob, nina, mallory, oscar, dana, manager client.Client

	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	claim := func(name, pool, user string) *vdiv1alpha1.VdiClaim {
		return &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: pool, User: user},
		}
	}
	patch := func(c client.Client, name string, body map[string]any) error {
		data, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		return c.Patch(ctx, claim(name, "", ""), client.RawPatch(types.MergePatchType, data))
	}
	running := func(value bool) map[string]any { return map[string]any{"spec": map[string]any{"running": value}} }
	stored := func(name string) *vdiv1alpha1.VdiClaim {
		GinkgoHelper()
		c := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key(name), c)).To(Succeed())
		return c
	}
	byPolicy := func(message string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring(message)),
		)
	}
	byRBAC := func(verb string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring(`cannot `+verb+` resource "vdiclaims"`)),
		)
	}
	bind := func(name string, role rbacv1.RoleRef, user string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			RoleRef:    role,
		})).To(Succeed())
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		installClaimPolicy()
		installClaimUserRole()

		// The entitlement is the one the reconciler hands out. The pools'
		// class does not exist: these specs need no desktop.
		r := &VdiInstanceReconciler{Client: k8sClient, Scheme: scheme.Scheme}
		for pool, subjects := range map[string][]rbacv1.Subject{
			"design": {
				{Kind: rbacv1.UserKind, Name: "alice"}, {Kind: rbacv1.UserKind, Name: "bob"},
				{Kind: rbacv1.GroupKind, Name: "interns"},
			},
			"render": {{Kind: rbacv1.UserKind, Name: "mallory"}},
		} {
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiPool{
				ObjectMeta: metav1.ObjectMeta{Name: pool, Namespace: ns},
				Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: "claim-policy-none", Seats: 5, Subjects: subjects},
			})).To(Succeed())
			_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key(pool)})
			Expect(err).NotTo(HaveOccurred())
		}

		// An admin here is whoever holds the shipped claim editor role.
		editor := &rbacv1.ClusterRole{}
		Expect(readManifest(claimEditorRoleFile, editor)).To(Succeed())
		Expect(k8sClient.Create(ctx, editor)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editor)
		bind("claim-admins", rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: editor.Name}, "dana")
		alice, bob, mallory, oscar = userClient("alice"), userClient("bob"), userClient("mallory"), userClient("oscar")
		nina = userClient("nina", "interns")
		dana = userClient("dana")
		manager = managerClient("claim-policy-manager")

		// RBAC and the policy take effect a moment after they are created.
		Eventually(func() error {
			return alice.Create(ctx, claim("probe", "design", "bob"), client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy("spec.user must be your own username"))
		Eventually(func() error {
			return manager.List(ctx, &vdiv1alpha1.VdiClaimList{}, client.InNamespace(ns))
		}, "20s", "200ms").Should(Succeed())
	})

	It("lets a pool's subjects claim in their own name", func() {
		Expect(alice.Create(ctx, claim("alice", "design", "alice"))).To(Succeed())
		Expect(bob.Create(ctx, claim("bob", "design", "bob"))).To(Succeed())
		// Through her group.
		Expect(nina.Create(ctx, claim("nina", "design", "nina"))).To(Succeed())
		Expect(*stored("alice").Spec.Running).To(BeTrue())
	})

	It("refuses a claim in another person's name", func() {
		Expect(alice.Create(ctx, claim("for-bob", "design", "bob"))).To(byPolicy("spec.user must be your own username"))
		Expect(alice.Create(ctx, claim("for-nobody", "design", "someone"))).To(byPolicy("spec.user must be your own username"))
	})

	It("refuses a pool the person is not entitled to", func() {
		// Entitled to render, mallory holds the claim verbs in the
		// namespace: RBAC lets the request through, the policy does not.
		Expect(mallory.Create(ctx, claim("mallory", "render", "mallory"))).To(Succeed())
		Expect(mallory.Create(ctx, claim("mallory-design", "design", "mallory"))).To(byPolicy("you may not use VdiPool design"))
		Expect(mallory.Create(ctx, claim("mallory-none", "no-such-pool", "mallory"))).To(byPolicy("you may not use VdiPool no-such-pool"))
		// Entitled to no pool, oscar does not get that far.
		Expect(oscar.Create(ctx, claim("oscar", "design", "oscar"))).To(byRBAC("create"))
	})

	It("lets a person change running on their own claim, and nothing else", func() {
		Expect(patch(alice, "alice", running(false))).To(Succeed())
		c := stored("alice")
		Expect(*c.Spec.Running).To(BeFalse())
		// A full update passes as long as only running moves.
		c.Spec.Running = ptr.To(true)
		Expect(alice.Update(ctx, c)).To(Succeed())
		Expect(*stored("alice").Spec.Running).To(BeTrue())

		finalizer := map[string]any{"metadata": map[string]any{"finalizers": []string{"example.com/keep"}}}
		Expect(patch(alice, "alice", finalizer)).To(byPolicy("metadata.finalizers"))
		// The API refuses these two from anyone.
		err := patch(alice, "alice", map[string]any{"spec": map[string]any{"user": "bob"}})
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring("user is immutable")))
		err = patch(alice, "alice", map[string]any{"spec": map[string]any{"poolName": "render"}})
		Expect(err).To(MatchError(ContainSubstring("poolName is immutable")))
		Expect(stored("alice").Finalizers).To(BeEmpty())
	})

	It("keeps a person off another's claim", func() {
		Expect(patch(bob, "alice", running(false))).To(byPolicy("spec.user must be your own username"))
		Expect(patch(mallory, "alice", running(false))).To(byPolicy("spec.user must be your own username"))
		Expect(*stored("alice").Spec.Running).To(BeTrue())

		Expect(bob.Delete(ctx, claim("alice", "", ""))).To(byPolicy("only its user may delete a claim"))
		Expect(mallory.Delete(ctx, claim("alice", "", ""))).To(byPolicy("only its user may delete a claim"))
		// The pool's Role grants no delete of all claims at once.
		Expect(bob.DeleteAllOf(ctx, &vdiv1alpha1.VdiClaim{}, client.InNamespace(ns))).To(byRBAC("deletecollection"))
		stored("alice")
	})

	It("lets a person give their desktop back, entitled or no longer", func() {
		Expect(bob.Delete(ctx, claim("bob", "", ""))).To(Succeed())
		// No longer a subject of the pool, mallory still holds the verbs
		// through render: stop and start need the pool, giving back does not.
		Expect(k8sClient.Create(ctx, claim("mallory-design", "design", "mallory"))).To(Succeed())
		Expect(patch(mallory, "mallory-design", running(false))).To(byPolicy("you may not use VdiPool design"))
		Expect(mallory.Delete(ctx, claim("mallory-design", "", ""))).To(Succeed())
	})

	It("lets whoever holds assign on the pool act for anyone", func() {
		// erin is no subject of the pool: the assigner vouches for her.
		Expect(dana.Create(ctx, claim("erin", "design", "erin"))).To(Succeed())
		Expect(patch(dana, "alice", running(false))).To(Succeed())
		Expect(*stored("alice").Spec.Running).To(BeFalse())
		Expect(dana.Delete(ctx, claim("erin", "", ""))).To(Succeed())
	})

	It("lets a desktop's owner claim it, and nobody else in their own name", func() {
		// As an admin declares it, with the owner Role the reconciler hands out.
		desk := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "alice-desk", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: "alice"},
		}
		Expect(k8sClient.Create(ctx, desk)).To(Succeed())
		settings := resolve(desk, nil)
		r := &VdiInstanceReconciler{Client: k8sClient, Scheme: scheme.Scheme}
		Expect(r.ensureOwnerRBAC(ctx, desk, &settings)).To(Succeed())
		onDesk := func(name, user string) *vdiv1alpha1.VdiClaim {
			return &vdiv1alpha1.VdiClaim{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec:       vdiv1alpha1.VdiClaimSpec{DesktopName: "alice-desk", User: user},
			}
		}

		// RBAC takes effect a moment after it is created.
		Eventually(func() error { return alice.Create(ctx, onDesk("alice-desk", "alice")) }, "20s", "200ms").Should(Succeed())
		// mallory holds the claim verbs, through render, and no right on the desktop.
		Expect(mallory.Create(ctx, onDesk("mallory-desk", "mallory"))).
			To(byPolicy("only the owner of VdiInstance alice-desk may claim it"))
		Expect(mallory.Create(ctx, onDesk("for-alice", "alice"))).To(byPolicy("spec.user must be your own username"))
		Expect(patch(mallory, "alice-desk", running(false))).To(byPolicy("spec.user must be your own username"))
		Expect(mallory.Delete(ctx, onDesk("alice-desk", ""))).To(byPolicy("only its user may delete a claim"))

		// Its owner starts and stops it, and changes nothing else.
		Expect(patch(alice, "alice-desk", running(false))).To(Succeed())
		Expect(*stored("alice-desk").Spec.Running).To(BeFalse())
		spec := func(fields map[string]any) map[string]any { return map[string]any{"spec": fields} }
		Expect(patch(alice, "alice-desk", spec(map[string]any{"desktopName": "bob-desk"}))).
			To(MatchError(ContainSubstring("desktopName is immutable")))
		Expect(patch(alice, "alice-desk", spec(map[string]any{"desktopName": nil, "poolName": "design"}))).
			To(MatchError(ContainSubstring("a claim cannot move between a pool and a desktop")))
		Expect(patch(alice, "alice-desk", spec(map[string]any{"poolName": "design"}))).
			To(MatchError(ContainSubstring("a claim names one of poolName and desktopName")))

		// Whoever may assign every pool of the namespace acts for anyone
		// here too. The manager stops a desktop's claim as a pool's, and
		// makes none.
		Expect(dana.Create(ctx, onDesk("for-erin", "erin"))).To(Succeed())
		Expect(patch(manager, "alice-desk", running(true))).To(Succeed())
		Expect(manager.Create(ctx, onDesk("by-manager", "alice"))).To(byRBAC("create"))
		Expect(dana.Delete(ctx, onDesk("for-erin", ""))).To(Succeed())
		Expect(alice.Delete(ctx, onDesk("alice-desk", ""))).To(Succeed())
	})

	It("lets whoever edits pools use them, as far as the claim verbs they hold", func() {
		// The shipped pool editor role carries use: whoever sets a pool's
		// subjects must hold it. This is all else it brings.
		editors := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "vdipool_editor_role.yaml"), editors)).To(Succeed())
		Expect(k8sClient.Create(ctx, editors)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editors)
		ref := func(name string) rbacv1.RoleRef {
			return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
		}
		bind("pool-editor-alone", ref(editors.Name), "pool-editor-alone")
		bind("pool-admins", ref(editors.Name), "pool-admin")
		bind("pool-admins-claims", ref(DefaultClaimUserRole), "pool-admin")
		alone, admin := userClient("pool-editor-alone"), userClient("pool-admin")

		// With the claim verbs: a desktop of their own, from any pool there.
		Eventually(func() error {
			return admin.Create(ctx, claim("pool-admin", "render", "pool-admin"))
		}, "20s", "200ms").Should(Succeed())
		// Not in another's name: that takes assign.
		Expect(admin.Create(ctx, claim("for-zoe", "design", "zoe"))).To(byPolicy("spec.user must be your own username"))
		// Another's claim they stop and delete, as before the role carried
		// use: they may delete the pool it is on.
		Expect(k8sClient.Create(ctx, claim("zoe", "design", "zoe"))).To(Succeed())
		Expect(patch(admin, "zoe", running(false))).To(Succeed())
		Expect(admin.Delete(ctx, claim("zoe", "", ""))).To(Succeed())
		Expect(admin.Delete(ctx, claim("pool-admin", "", ""))).To(Succeed())

		// Without the claim verbs use brings nothing: no claim to make, read or change.
		Expect(alone.Create(ctx, claim("pool-editor-alone", "design", "pool-editor-alone"))).To(byRBAC("create"))
		Expect(patch(alone, "alice", running(false))).To(byRBAC("patch"))
		Expect(apierrors.IsForbidden(alone.Get(ctx, key("alice"), &vdiv1alpha1.VdiClaim{}))).To(BeTrue())
	})

	It("leaves the manager free to stop a claim and to delete it", func() {
		Expect(patch(manager, "alice", running(true))).To(Succeed())
		Expect(patch(manager, "alice", running(false))).To(Succeed())
		Expect(*stored("alice").Spec.Running).To(BeFalse())
		// It makes none, for all the policy would let it: it binds people
		// to the claim verbs without holding create itself.
		Expect(manager.Create(ctx, claim("by-manager", "design", "alice"))).To(byRBAC("create"))
		Expect(manager.Update(ctx, stored("alice"))).To(byRBAC("update"))
		Expect(manager.Delete(ctx, claim("alice", "", ""))).To(Succeed())
	})

	// The API server's own roles for the two: neither holds a verb of
	// DeskuBe's, both may delete any pool.
	It("leaves the garbage collector its finalizer on a claim", func() {
		collector := systemClient("claim-collector", "system:controller:generic-garbage-collector")
		foreground := map[string]any{"metadata": map[string]any{"finalizers": []string{metav1.FinalizerDeleteDependents}}}
		Eventually(func() error { return patch(collector, "nina", foreground) }, "20s", "200ms").Should(Succeed())
		// Left there, a claim deleted in the foreground never goes.
		Expect(patch(collector, "nina", map[string]any{"metadata": map[string]any{"finalizers": nil}})).To(Succeed())
		Expect(stored("nina").Finalizers).To(BeEmpty())
		// On a desktop's claim too: it may delete the desktop.
		onDesk := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "alice-on-desk", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{DesktopName: "alice-desk", User: "alice"},
		}
		Expect(k8sClient.Create(ctx, onDesk)).To(Succeed())
		Expect(patch(collector, "alice-on-desk", foreground)).To(Succeed())
		Expect(patch(collector, "alice-on-desk", map[string]any{"metadata": map[string]any{"finalizers": nil}})).To(Succeed())
		// It makes no claim.
		Expect(collector.Create(ctx, claim("collected", "design", "nina"))).To(byRBAC("create"))
	})

	It("lets the namespace controller empty a namespace of claims", func() {
		sweeper := systemClient("claim-sweeper", "system:controller:namespace-controller")
		Eventually(func() error { return sweeper.Delete(ctx, claim("nina", "", "")) }, "20s", "200ms").Should(Succeed())
		Expect(k8sClient.Create(ctx, claim("erin", "design", "erin"))).To(Succeed())
		// alice-on-desk names a desktop, not a pool.
		Expect(sweeper.DeleteAllOf(ctx, &vdiv1alpha1.VdiClaim{}, client.InNamespace(ns))).To(Succeed())
		claims := &vdiv1alpha1.VdiClaimList{}
		Expect(k8sClient.List(ctx, claims, client.InNamespace(ns))).To(Succeed())
		Expect(claims.Items).To(BeEmpty())
	})
})
