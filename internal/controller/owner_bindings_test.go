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
	"path/filepath"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var instanceUserRoleFile = filepath.Join("..", "..", "config", "rbac", "vdiinstance_user_role.yaml")

// The role a group is bound to grants what an owner is bound to, on
// every desktop: a verb more, or list on desktops, would be one no
// owner holds; one less, an act the door offers and RBAC refuses.
func TestInstanceUserRole(t *testing.T) {
	role, claims := &rbacv1.ClusterRole{}, &rbacv1.ClusterRole{}
	if err := readManifest(instanceUserRoleFile, role); err != nil {
		t.Fatal(err)
	}
	if err := readManifest(claimUserRoleFile, claims); err != nil {
		t.Fatal(err)
	}
	want := claims.Rules
	// No admin Secret: a group would read every desktop's.
	for _, rule := range ownerRules(&vdiv1alpha1.VdiInstance{}, false) {
		rule.ResourceNames = nil
		want = append(want, rule)
	}
	byResource := func(rules []rbacv1.PolicyRule) map[string]rbacv1.PolicyRule {
		out := map[string]rbacv1.PolicyRule{}
		for _, r := range rules {
			slices.Sort(r.Verbs)
			out[r.Resources[0]] = r
		}
		return out
	}
	if got, want := byResource(role.Rules), byResource(want); !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("the role grants %+v, an owner %+v", got, want)
	}
}

// A platform that refuses RoleBindings to User subjects binds a group
// role in their place. Everyone here holds it on the whole namespace:
// spec.owner alone says whose a desktop is.
// The reconciler acts with the rights config/rbac gives the manager,
// people with what the group role grants, under the policies.
var _ = Describe("Desktops with no owner bindings", Ordered, func() {
	const (
		ns     = "vdi-group-bound"
		studio = "nob-studio"
		refuse = "nob-refuses-users"
	)
	var (
		r        *VdiInstanceReconciler
		amy, bea client.Client
		fake     *fakeSunshine
	)
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	reconciler := func() *VdiInstanceReconciler {
		return &VdiInstanceReconciler{
			Client: r.Client, Scheme: scheme.Scheme, AdminClient: r.AdminClient, Probe: r.Probe,
			ManagerNamespace: "deskube-system",
		}
	}
	pass := func(name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	declare := func(name, owner string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: owner,
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		})).To(Succeed())
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d
	}
	ready := func(name, ip string) {
		GinkgoHelper()
		desktopPod(ns, name, name+"-0", ip, true)
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		pass(name)
		Expect(desktop(name).Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
	}
	gone := func(name string) {
		GinkgoHelper()
		for _, obj := range []client.Object{&rbacv1.RoleBinding{}, &rbacv1.Role{}} {
			for _, suffix := range []string{"-owner", "-owner-claim"} {
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(name+suffix), obj))).To(BeTrue(), "%T %s", obj, name+suffix)
			}
		}
	}
	patch := func(c client.Client, name string, body map[string]any) error {
		data, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		return c.Patch(ctx, &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
			client.RawPatch(types.MergePatchType, data))
	}
	restart := map[string]any{"metadata": map[string]any{"annotations": map[string]any{annotationRestart: "now"}}}
	byPolicy := func(message string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring(message)),
		)
	}
	claim := func(name, desk, user string, running bool) *vdiv1alpha1.VdiClaim {
		return &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{DesktopName: desk, User: user, Running: ptr.To(running)},
		}
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		installClaimPolicy(ns)
		installClaimUserRole()
		installPoolFieldsPolicy(ns)
		installPairingPolicy(ns)
		installPolicy(policyFile, policyBindingFile, ns)
		role := &rbacv1.ClusterRole{}
		Expect(readManifest(instanceUserRoleFile, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, role)
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "studio", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: studio}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		})).To(Succeed())
		amy, bea = userClient("nob-amy", studio), userClient("nob-bea", studio)

		fake = &fakeSunshine{}
		manager := managerClient("nob-manager")
		r = &VdiInstanceReconciler{
			Client: manager, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			AdminClient: func(sunshine.Dialer, string, string) PairingClient { return fake },
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
		}
		Eventually(func() error {
			return manager.List(ctx, &vdiv1alpha1.VdiClaimList{}, client.InNamespace(ns))
		}, "20s", "200ms").Should(Succeed())
		// Bound as every install does, then moved to the platform's rule.
		for _, name := range []string{"moved-desk", "swept-desk", "classless-desk"} {
			declare(name, "nob-amy")
			pass(name)
			Expect(k8sClient.Get(ctx, key(name+"-owner"), &rbacv1.RoleBinding{})).To(Succeed())
			Expect(k8sClient.Get(ctx, key(name+"-owner-claim"), &rbacv1.RoleBinding{})).To(Succeed())
		}
		for _, obj := range []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "swept-desk-owner"}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "swept-desk-owner-claim"}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "swept-desk-owner"}},
		} {
			Expect(k8sClient.Get(ctx, key(obj.GetName()), obj)).To(Succeed())
			obj.SetLabels(nil)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
		}

		fail, deny := admissionregistrationv1.Fail, metav1.StatusReasonForbidden
		platform := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: refuse},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
				FailurePolicy: &fail,
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{"CREATE", "UPDATE"},
							Rule: admissionregistrationv1.Rule{
								APIGroups: []string{rbacv1.GroupName}, APIVersions: []string{"*"}, Resources: []string{"rolebindings"},
							},
						},
					}},
				},
				Validations: []admissionregistrationv1.Validation{{
					Expression: "object.subjects.all(s, s.kind != 'User')", Message: "no User subjects here", Reason: &deny,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, platform)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, platform)
		bound := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: refuse},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName: refuse, ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
				MatchResources: &admissionregistrationv1.MatchResources{NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{corev1.LabelMetadataName: ns},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, bound)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, bound)
		probe := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "someone"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
		}
		Eventually(func() error { return k8sClient.Create(ctx, probe.DeepCopy(), client.DryRunAll) }, "20s", "200ms").
			Should(byPolicy("no User subjects here"))
		// The desktops' own policies.
		Eventually(func() error { return patch(bea, "moved-desk", restart) }, "20s", "200ms").
			Should(byPolicy("only its owner"))
	})

	It("never gets a desktop Ready while it binds the owner", func() {
		declare("amy-desk", "nob-amy")
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("amy-desk")})
		Expect(err).To(MatchError(ContainSubstring("no User subjects here")))
		Expect(desktop("amy-desk").Status.Phase).To(Equal(vdiv1alpha1.PhaseProvisioning))
	})

	It("gets it Ready with no Role and no binding of its owner's", func() {
		r = reconciler()
		r.NoOwnerBindings = true
		pass("amy-desk")
		ready("amy-desk", "10.128.21.1")
		gone("amy-desk")
	})

	It("removes what it bound before, where the platform refuses to change it", func() {
		d := desktop("moved-desk")
		d.Status.Pairing = &vdiv1alpha1.PairingStatus{Request: "laptop-1", Phase: vdiv1alpha1.PairingPaired, ClientName: "laptop"}
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		pass("moved-desk")
		gone("moved-desk")
		Expect(desktop("moved-desk").Status.Pairing).NotTo(BeNil(), "the owner is the same: their pairing stays")

		By("on a pass a missing class ends, long before the owner's RBAC")
		data := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"className":"nob-gone"}}`))
		Expect(k8sClient.Patch(ctx, desktop("classless-desk"), data)).To(Succeed())
		pass("classless-desk")
		Expect(desktop("classless-desk").Status.Conditions).To(ContainElement(HaveField("Reason", "ClassNotFound")))
		for _, name := range []string{"classless-desk-owner", "classless-desk-owner-claim"} {
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(name), &rbacv1.RoleBinding{}))).To(BeTrue(), name)
		}
	})

	It("sweeps the owner's unlabeled bindings away, and labels the sandbox identity", func() {
		stuck := reconciler()
		Expect(stuck.sweepUnlabeled(ctx)).To(MatchError(ContainSubstring("no User subjects here")))
		sandbox := metav1.ObjectMeta{
			Name: "swept-desk-desktop", Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(desktop("swept-desk"), vdiv1alpha1.GroupVersion.WithKind("VdiInstance")),
			},
		}
		account := &corev1.ServiceAccount{ObjectMeta: sandbox}
		scc := &rbacv1.RoleBinding{
			ObjectMeta: sandbox,
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sandbox.Name, Namespace: ns}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: NestedSCCRole},
		}
		for _, obj := range []client.Object{account, scc} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}
		Expect(r.sweepUnlabeled(ctx)).To(Succeed())
		gone("swept-desk")
		for _, obj := range []client.Object{account, scc} {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed(), "%T", obj)
			Expect(obj.GetLabels()).To(HaveKeyWithValue(labelManagedBy, managedBy), "%T", obj)
		}
	})

	It("leaves the owner their restart, and refuses it to the rest of the group", func() {
		Expect(patch(amy, "amy-desk", restart)).To(Succeed())
		Expect(desktop("amy-desk").Annotations).To(HaveKeyWithValue(annotationRestart, "now"))
		stop := map[string]any{"metadata": map[string]any{"annotations": map[string]any{annotationRestart: "again"}}}
		Expect(patch(bea, "amy-desk", stop)).To(byPolicy("only its owner"))
		d := desktop("amy-desk")
		d.Annotations[annotationRestart] = "again"
		Expect(bea.Update(ctx, d)).To(byPolicy("only its owner"))
		Expect(desktop("amy-desk").Annotations).To(HaveKeyWithValue(annotationRestart, "now"))
		Expect(patch(amy, "amy-desk", map[string]any{"spec": map[string]any{"running": false}})).
			To(byPolicy("only an admin may change spec.running"))
		// Nor a desktop nobody owns, a pool's warm one say.
		declare("open-desk", "")
		Expect(patch(bea, "open-desk", restart)).To(byPolicy("only its owner"))
	})

	It("shows the group no list of desktops, and no admin password", func() {
		forbidden := WithTransform(apierrors.IsForbidden, BeTrue())
		Expect(bea.List(ctx, &vdiv1alpha1.VdiInstanceList{}, client.InNamespace(ns))).To(forbidden)
		Expect(bea.Get(ctx, key("amy-desk-sunshine-admin"), &corev1.Secret{})).To(forbidden)
		Expect(amy.Get(ctx, key("amy-desk-sunshine-admin"), &corev1.Secret{})).To(forbidden)
		Expect(bea.List(ctx, &vdiv1alpha1.VdiPairingList{}, client.InNamespace(ns))).To(forbidden)
	})

	It("counts no claim but the owner's, one made before the owner has any included", func() {
		declare("first-desk", "nob-amy")
		Expect(bea.Create(ctx, claim("bea-first", "first-desk", "nob-bea", false))).To(Succeed())
		pass("first-desk")
		got := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key("bea-first"), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(vdiv1alpha1.ClaimRefused))
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("first-desk"), dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(1)), "a stranger's claim stopped the desktop")
		Expect(desktop("first-desk").Status.IdleStopped).To(BeNil())

		Expect(amy.Create(ctx, claim("amy-first", "first-desk", "nob-amy", true))).To(Succeed())
		pass("first-desk")
		Expect(k8sClient.Get(ctx, key("amy-first"), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(vdiv1alpha1.ClaimBound))
	})

	It("counts the owner's claim alone: another's stops nothing, and learns no name", func() {
		Expect(amy.Create(ctx, claim("amy", "amy-desk", "nob-amy", true))).To(Succeed())
		pass("amy-desk")
		before := desktop("amy-desk")

		Expect(bea.Create(ctx, claim("bea-as-amy", "amy-desk", "nob-amy", false))).
			To(byPolicy("spec.user must be your own username"))
		// Hers in name: update on every desktop passes the policy.
		Expect(bea.Create(ctx, claim("bea", "amy-desk", "nob-bea", false))).To(Succeed())
		pass("amy-desk")
		got := &vdiv1alpha1.VdiClaim{}
		Expect(bea.Get(ctx, key("bea"), got)).To(Succeed())
		Expect(got.Status).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimRefused, ObservedGeneration: 1,
			Message: "only the owner of VdiInstance amy-desk may claim it",
		}))
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("amy-desk"), dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(1)))
		after := desktop("amy-desk")
		after.ResourceVersion, after.ManagedFields = before.ResourceVersion, before.ManagedFields
		Expect(after).To(Equal(before), "the refused claim moved the owner's desktop")

		Expect(bea.Delete(ctx, claim("amy", "", "", true))).To(byPolicy("only its user may delete a claim"))
		Expect(k8sClient.Get(ctx, key("amy"), got)).To(Succeed())
		got.Spec.Running = ptr.To(false)
		Expect(bea.Update(ctx, got)).To(byPolicy("spec.user must be your own username"))
	})

	It("pairs the owner's client alone, and asks Sunshine nothing for another's", func() {
		declare("pair-desk", "nob-amy")
		pass("pair-desk")
		ready("pair-desk", "10.128.21.2")
		fake.pending = []sunshine.PendingPairing{{ID: "1", Name: "tv"}}
		fake.goodPIN = "4693"
		Expect(bea.Create(ctx, pairingRequest("bea-1", ns, "pair-desk", "nob-amy", "4693"))).
			To(byPolicy("spec.user must be your own username"))
		admins := pairingRequest("bea-2", ns, "pair-desk", "nob-bea", "4693")
		admins.Spec.Admin = true
		Expect(bea.Create(ctx, admins)).To(byPolicy("spec.admin needs create"))
		Expect(bea.Create(ctx, pairingRequest("bea-3", ns, "pair-desk", "nob-bea", "4693"))).To(Succeed())
		pass("pair-desk")
		Expect(fake.pins).To(BeEmpty())
		Expect(desktop("pair-desk").Status.Pairing).To(BeNil())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("bea-3"), &vdiv1alpha1.VdiPairing{}))).To(BeTrue())

		Expect(amy.Create(ctx, pairingRequest("amy-1", ns, "pair-desk", "nob-amy", "4693"))).To(Succeed())
		pass("pair-desk")
		Expect(desktop("pair-desk").Status.Pairing).To(HaveField("Phase", vdiv1alpha1.PairingPaired))
	})
})
