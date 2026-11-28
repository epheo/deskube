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
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

var (
	subjectsPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdipool_subjects.yaml")
	subjectsPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdipool_subjects_binding.yaml")
	deletionPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdipool_deletion.yaml")
	deletionPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdipool_deletion_binding.yaml")

	subjectsClaims     = "authorizer.group('vdi.desku.be').resource('vdiclaims').namespace(request.namespace)"
	subjectsClaimsVerb = regexp.MustCompile(`^variables\.unchanged \|\| variables\.claims\.check\('(\w+)'\)\.allowed\(\)$`)
)

func installPoolDeletionPolicy() {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	Expect(readManifest(deletionPolicyFile, policy)).To(Succeed())
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, policy)
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	Expect(readManifest(deletionPolicyBindingFile, binding)).To(Succeed())
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, binding)
}

// A policy left out of the kustomization is proven by the specs, which
// install it from its file, and missing on every cluster.
func TestPolicyKustomizationDeploysEveryPolicy(t *testing.T) {
	dir := filepath.Join("..", "..", "config", "policy")
	var kustomization struct {
		Resources []string `json:"resources"`
	}
	if err := readManifest(filepath.Join(dir, "kustomization.yaml"), &kustomization); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		name := filepath.Base(file)
		if name != "kustomization.yaml" && !slices.Contains(kustomization.Resources, name) {
			t.Errorf("config/policy/kustomization.yaml does not deploy %s", name)
		}
	}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(deletionPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("the deletion policy's failurePolicy is %v, want Fail", fp)
	}
}

// The policy asks of whoever writes a pool's subjects every verb the
// subjects are bound to. A verb added to the role and not to the policy
// would be one a pool grants for people who do not hold it.
func TestSubjectsPolicyAsksWhatTheClaimUserRoleGrants(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(subjectsPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	claims := ""
	for _, v := range policy.Spec.Variables {
		if v.Name == "claims" {
			claims = v.Expression
		}
	}
	if claims != subjectsClaims {
		t.Errorf("variables.claims is %q, want %q", claims, subjectsClaims)
	}
	var asked []string
	for _, v := range policy.Spec.Validations {
		if m := subjectsClaimsVerb.FindStringSubmatch(v.Expression); m != nil {
			asked = append(asked, m[1])
		}
	}

	role := &rbacv1.ClusterRole{}
	if err := readManifest(claimUserRoleFile, role); err != nil {
		t.Fatal(err)
	}
	var granted []string
	for _, rule := range role.Rules {
		// Another resource, or a name, is more than the policy's one
		// check per verb on claims can vouch for.
		if !slices.Equal(rule.APIGroups, []string{vdiv1alpha1.GroupVersion.Group}) ||
			!slices.Equal(rule.Resources, []string{"vdiclaims"}) || len(rule.ResourceNames)+len(rule.NonResourceURLs) > 0 {
			t.Errorf("the claim user role has a rule the policy does not ask for: %+v", rule)
		}
		granted = append(granted, rule.Verbs...)
	}
	slices.Sort(asked)
	slices.Sort(granted)
	if !slices.Equal(asked, granted) {
		t.Errorf("the policy asks for %v on claims, the claim user role grants %v", asked, granted)
	}
}

var _ = Describe("Pool subjects policy", Ordered, func() {
	const ns = "vdi-pool-policy"
	var editor, binder, admin, writer, user, claimer, granter client.Client

	alice := []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "alice"}}
	everyone := []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: "system:authenticated"}}
	pool := func(name string, subjects []rbacv1.Subject) *vdiv1alpha1.VdiPool {
		return &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: "pool-policy-none", Seats: 1, Subjects: subjects},
		}
	}
	// change writes a pool as c, after change edited its spec.
	change := func(c client.Client, name string, change func(*vdiv1alpha1.VdiPoolSpec)) error {
		GinkgoHelper()
		p := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: ns}, p)).To(Succeed())
		change(&p.Spec)
		return c.Update(ctx, p)
	}
	subjects := func(name string) []rbacv1.Subject {
		GinkgoHelper()
		p := &vdiv1alpha1.VdiPool{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: ns}, p)).To(Succeed())
		return p.Spec.Subjects
	}
	byPolicy := func(message string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring(message)),
		)
	}
	needsBinding := byPolicy("only who may create RoleBindings in the namespace may set or change spec.subjects")
	needsUse := byPolicy("spec.subjects grants use on the pool, only who holds it may set or change the list")
	needsClaims := byPolicy("spec.subjects grants create on claims, only who holds it may set or change the list")

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		Expect(readManifest(subjectsPolicyFile, policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, policy)
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		Expect(readManifest(subjectsPolicyBindingFile, binding)).To(Succeed())
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, binding)
		installClaimUserRole()
		editors := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "vdipool_editor_role.yaml"), editors)).To(Succeed())
		Expect(k8sClient.Create(ctx, editors)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editors)

		role := func(name string, rule rbacv1.PolicyRule) rbacv1.RoleRef {
			Expect(k8sClient.Create(ctx, &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: []rbacv1.PolicyRule{rule},
			})).To(Succeed())
			return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}
		}
		clusterRole := func(name string) rbacv1.RoleRef {
			return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
		}
		bind := func(ref rbacv1.RoleRef, users ...string) {
			b := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ns}, RoleRef: ref}
			for _, name := range users {
				b.Subjects = append(b.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name})
			}
			Expect(k8sClient.Create(ctx, b)).To(Succeed())
		}
		group := vdiv1alpha1.GroupVersion.Group
		// What a namespace admin holds that matters here.
		binders := role("binders", rbacv1.PolicyRule{
			APIGroups: []string{rbacv1.GroupName}, Resources: []string{"rolebindings"}, Verbs: []string{"create"},
		})
		// The shipped roles alone, as files: the pool editor, then with
		// create on rolebindings, then with the claim user role too.
		bind(clusterRole(editors.Name), "pool-editor", "pool-binder", "pool-admin")
		bind(clusterRole(DefaultClaimUserRole), "pool-admin", "pool-claimer", "pool-granter")
		// The others write pools through a role of their own, without the
		// use the editor role carries: what each holds of what a pool
		// grants is what the specs turn on.
		bind(role("writers", rbacv1.PolicyRule{
			APIGroups: []string{group}, Resources: []string{"vdipools"}, Verbs: []string{"create", "get", "update"},
		}), "pool-writer", "pool-user", "pool-claimer", "pool-granter")
		bind(binders, "pool-binder", "pool-admin", "pool-writer", "pool-user", "pool-claimer", "pool-granter")
		bind(role("users-of-all", rbacv1.PolicyRule{
			APIGroups: []string{group}, Resources: []string{"vdipools"}, Verbs: []string{"use"},
		}), "pool-user")
		// On the one pool, by name.
		bind(role("users-of-design", rbacv1.PolicyRule{
			APIGroups: []string{group}, Resources: []string{"vdipools"}, ResourceNames: []string{"design"}, Verbs: []string{"use"},
		}), "pool-granter")
		editor, binder, admin = userClient("pool-editor"), userClient("pool-binder"), userClient("pool-admin")
		writer, user = userClient("pool-writer"), userClient("pool-user")
		claimer, granter = userClient("pool-claimer"), userClient("pool-granter")

		// RBAC and the policy take effect a moment after they are created.
		Eventually(func() error {
			return editor.Create(ctx, pool("design", alice), client.DryRunAll)
		}, "20s", "200ms").Should(needsBinding)
		Eventually(func() error {
			return granter.Create(ctx, pool("design", alice), client.DryRunAll)
		}, "20s", "200ms").Should(Succeed())
	})

	It("leaves a pool that names nobody to whoever may edit pools", func() {
		Expect(editor.Create(ctx, pool("plain", nil))).To(Succeed())
		Expect(change(editor, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Seats, spec.Warm = 5, 1 })).To(Succeed())
	})

	It("refuses the subjects to whoever may not create a RoleBinding", func() {
		// The manager would bind them for the editor, who may bind nobody.
		Expect(editor.Create(ctx, pool("mine", alice))).To(needsBinding)
		Expect(change(editor, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = alice })).To(needsBinding)
		Expect(subjects("plain")).To(BeEmpty())
	})

	It("refuses them to whoever does not hold what the subjects are granted", func() {
		// A namespace admin who can write pools: RoleBindings are theirs to
		// make, and nothing of what a pool grants. RBAC would refuse them
		// the bindings the manager makes.
		Expect(writer.Create(ctx, pool("mine", everyone))).To(needsUse)
		Expect(change(writer, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = everyone })).To(needsUse)
		// Half of it is not enough either.
		Expect(user.Create(ctx, pool("mine", alice))).To(needsClaims)
		Expect(claimer.Create(ctx, pool("mine", alice))).To(needsUse)
		// The pool editor role carries use, not the claim verbs.
		Expect(binder.Create(ctx, pool("mine", alice))).To(needsClaims)
		// use is asked on this pool, by name: the granter holds it on design alone.
		Expect(granter.Create(ctx, pool("mine", alice))).To(needsUse)
		Expect(change(granter, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = alice })).To(needsUse)
		Expect(subjects("plain")).To(BeEmpty())
	})

	It("lets whoever holds what is granted set and change them", func() {
		Expect(granter.Create(ctx, pool("design", alice))).To(Succeed())
		Expect(change(granter, "design", func(spec *vdiv1alpha1.VdiPoolSpec) {
			spec.Subjects = append(spec.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, Name: "bob"})
		})).To(Succeed())
		Expect(subjects("design")).To(HaveLen(2))
	})

	It("lets an admin set them with the shipped roles and create on rolebindings", func() {
		// The pool editor role, the claim user role, and nothing made for
		// the occasion. On a pool that does not exist yet, use by name
		// could not have been granted ahead.
		Expect(admin.Create(ctx, pool("studio", alice))).To(Succeed())
		Expect(subjects("studio")).To(HaveLen(1))
		// And on one that exists.
		Expect(change(admin, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = everyone })).To(Succeed())
		Expect(subjects("plain")).To(Equal(everyone))
		Expect(change(admin, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = nil })).To(Succeed())
	})

	It("holds a list already set, and nothing else of its pool", func() {
		Expect(change(editor, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Seats = 9 })).To(Succeed())
		Expect(change(writer, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Seats = 8 })).To(Succeed())
		Expect(change(editor, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = everyone })).To(needsBinding)
		Expect(change(writer, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = everyone })).To(needsUse)
		Expect(change(writer, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = spec.Subjects[:1] })).To(needsUse)
		Expect(change(writer, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = nil })).To(needsUse)
		Expect(subjects("design")).To(HaveLen(2))
	})
})
