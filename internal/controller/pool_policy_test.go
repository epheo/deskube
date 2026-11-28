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

var _ = Describe("Pool subjects policy", Ordered, func() {
	const ns = "vdi-pool-policy"
	var editor, binder client.Client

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
	byPolicy := SatisfyAll(
		WithTransform(apierrors.IsForbidden, BeTrue()),
		MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
		MatchError(ContainSubstring("only who may create RoleBindings in the namespace may set or change spec.subjects")),
	)

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		policies := filepath.Join("..", "..", "config", "policy")
		policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		Expect(readManifest(filepath.Join(policies, "vdipool_subjects.yaml"), policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, policy)
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		Expect(readManifest(filepath.Join(policies, "vdipool_subjects_binding.yaml"), binding)).To(Succeed())
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, binding)

		// Both hold the shipped pool editor role. Only the second may
		// make a RoleBinding in the namespace.
		role := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "vdipool_editor_role.yaml"), role)).To(Succeed())
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, role)
		Expect(k8sClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "binders", Namespace: ns},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{rbacv1.GroupName}, Resources: []string{"rolebindings"}, Verbs: []string{"create"},
			}},
		})).To(Succeed())
		bind := func(name string, ref rbacv1.RoleRef, users ...string) {
			b := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, RoleRef: ref}
			for _, user := range users {
				b.Subjects = append(b.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user})
			}
			Expect(k8sClient.Create(ctx, b)).To(Succeed())
		}
		bind("pool-editors", rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name}, "pool-editor", "pool-binder")
		bind("binders", rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "binders"}, "pool-binder")
		editor, binder = userClient("pool-editor"), userClient("pool-binder")

		// RBAC and the policy take effect a moment after they are created.
		Eventually(func() error {
			return editor.Create(ctx, pool("probe", alice), client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy)
		Eventually(func() error {
			return binder.Create(ctx, pool("probe", alice), client.DryRunAll)
		}, "20s", "200ms").Should(Succeed())
	})

	It("leaves a pool that names nobody to whoever may edit pools", func() {
		Expect(editor.Create(ctx, pool("plain", nil))).To(Succeed())
		Expect(change(editor, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Seats, spec.Warm = 5, 1 })).To(Succeed())
	})

	It("refuses the subjects to whoever may not create a RoleBinding", func() {
		// The manager would bind them for the editor, who may bind nobody.
		Expect(editor.Create(ctx, pool("mine", alice))).To(byPolicy)
		Expect(editor.Create(ctx, pool("open-house", everyone))).To(byPolicy)
		Expect(change(editor, "plain", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = alice })).To(byPolicy)
		Expect(subjects("plain")).To(BeEmpty())
	})

	It("lets whoever may create a RoleBinding set and change them", func() {
		Expect(binder.Create(ctx, pool("design", alice))).To(Succeed())
		Expect(change(binder, "design", func(spec *vdiv1alpha1.VdiPoolSpec) {
			spec.Subjects = append(spec.Subjects, rbacv1.Subject{Kind: rbacv1.UserKind, Name: "bob"})
		})).To(Succeed())
		Expect(subjects("design")).To(HaveLen(2))
	})

	It("holds a list already set, and nothing else of its pool", func() {
		Expect(change(editor, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Seats = 9 })).To(Succeed())
		Expect(change(editor, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = everyone })).To(byPolicy)
		Expect(change(editor, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = spec.Subjects[:1] })).To(byPolicy)
		Expect(change(editor, "design", func(spec *vdiv1alpha1.VdiPoolSpec) { spec.Subjects = nil })).To(byPolicy)
		Expect(subjects("design")).To(HaveLen(2))
	})
})
