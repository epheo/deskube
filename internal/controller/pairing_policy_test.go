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
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

var (
	pairingPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdipairing_requester.yaml")
	pairingPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdipairing_requester_binding.yaml")
	pairingEditorRoleFile    = filepath.Join("..", "..", "config", "rbac", "vdipairing_editor_role.yaml")
)

func installPairingPolicy(namespaces ...string) {
	installPolicy(pairingPolicyFile, pairingPolicyBindingFile, namespaces...)
}

func pairingRequest(name, namespace, desktop, user, pin string) *vdiv1alpha1.VdiPairing {
	return &vdiv1alpha1.VdiPairing{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       vdiv1alpha1.VdiPairingSpec{DesktopName: desktop, User: user, PIN: pin},
	}
}

func adminRequest(name, namespace, desktop, user, pin string) *vdiv1alpha1.VdiPairing {
	p := pairingRequest(name, namespace, desktop, user, pin)
	p.Spec.Admin = true
	return p
}

var _ = Describe("Pairing requester policy", Ordered, func() {
	const ns = "vdi-pairing-policy"
	var bob, dana client.Client

	request := func(name, user string) *vdiv1alpha1.VdiPairing {
		return pairingRequest(name, ns, "pp-desk", user, "4693")
	}
	byPolicy := SatisfyAll(
		WithTransform(apierrors.IsForbidden, BeTrue()),
		MatchError(ContainSubstring("vdipairing-requester")),
		MatchError(ContainSubstring("spec.user must be your own username")),
	)
	bind := func(user, kind, role string) {
		GinkgoHelper()
		binding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: role},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		installPairingPolicy(ns)
		// What an owner Role grants on requests.
		Expect(k8sClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "requester", Namespace: ns},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdipairings"}, Verbs: []string{"create"},
			}},
		})).To(Succeed())
		bind("pp-bob", "Role", "requester")
		editor := &rbacv1.ClusterRole{}
		Expect(readManifest(pairingEditorRoleFile, editor)).To(Succeed())
		editor.Name = "pp-pairing-editor"
		Expect(k8sClient.Create(ctx, editor)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editor)
		bind("pp-dana", "ClusterRole", editor.Name)
		bob, dana = userClient("pp-bob"), userClient("pp-dana")

		// RBAC and the policy take effect a moment after they are created.
		Eventually(func() error {
			return bob.Create(ctx, request("first", "pp-alice"), client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy)
	})

	It("refuses a request in another's name, an admin's included", func() {
		Expect(bob.Create(ctx, request("for-alice", "pp-alice"))).To(byPolicy)
		Expect(dana.Create(ctx, request("help-desk", "pp-alice"))).To(byPolicy)
		Expect(k8sClient.Create(ctx, request("cluster-admin", "pp-alice"))).To(byPolicy)
		Expect(bob.Create(ctx, request("own", "pp-bob"))).To(Succeed())
	})

	It("asks an admin request for create on desktops and update on this one, of the requester or their groups", func() {
		desktops := func(verbs []string, names ...string) rbacv1.PolicyRule {
			return rbacv1.PolicyRule{
				APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdiinstances"},
				Verbs: verbs, ResourceNames: names,
			}
		}
		grant := func(name string, subject rbacv1.Subject, rules ...rbacv1.PolicyRule) {
			GinkgoHelper()
			rules = append(rules, rbacv1.PolicyRule{
				APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdipairings"}, Verbs: []string{"create"},
			})
			Expect(k8sClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: rules})).
				To(Succeed())
			subject.APIGroup = rbacv1.GroupName
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Subjects:   []rbacv1.Subject{subject},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
			})).To(Succeed())
		}
		// What a desktop deleted with orphans leaves its former owner, until
		// the first pass of one made again under its name revokes it.
		grant("pp-fay", rbacv1.Subject{Kind: rbacv1.UserKind, Name: "pp-fay"},
			desktops([]string{"get", "update", "patch"}, "pp-desk"))
		grant("pp-gil", rbacv1.Subject{Kind: rbacv1.UserKind, Name: "pp-gil"},
			desktops([]string{"create"}), desktops([]string{"update"}, "other-desk"))
		grant("pp-admins", rbacv1.Subject{Kind: rbacv1.GroupKind, Name: "pp-admins"},
			desktops([]string{"create", "update"}))
		fay, gil, hal := userClient("pp-fay"), userClient("pp-gil"), userClient("pp-hal", "pp-admins")
		admin := func(name, user string) *vdiv1alpha1.VdiPairing {
			return adminRequest(name, ns, "pp-desk", user, "4693")
		}
		Eventually(func() error {
			return hal.Create(ctx, admin("probe", "pp-hal"), client.DryRunAll)
		}, "20s", "200ms").Should(Succeed())

		notAdmin := SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("vdipairing-requester")),
			MatchError(ContainSubstring("spec.admin needs create on vdiinstances in the namespace, and update on VdiInstance pp-desk")),
		)
		Expect(bob.Create(ctx, admin("owner-only", "pp-bob"))).To(notAdmin)
		Expect(fay.Create(ctx, admin("former-owner", "pp-fay"))).To(notAdmin)
		Expect(gil.Create(ctx, admin("another-desk", "pp-gil"))).To(notAdmin)
		Expect(hal.Create(ctx, admin("for-alice", "pp-alice"))).To(byPolicy)
		Expect(hal.Create(ctx, admin("admin", "pp-hal"))).To(Succeed())
		Expect(fay.Create(ctx, request("plain", "pp-fay"))).To(Succeed())
	})

	It("keeps a request as it was made", func() {
		stored := &vdiv1alpha1.VdiPairing{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "own", Namespace: ns}, stored)).To(Succeed())
		Expect(stored.Spec.ClientName).To(Equal("moonlight"))
		stored.Spec.DesktopName = "other-desk"
		Expect(k8sClient.Update(ctx, stored)).To(SatisfyAll(
			WithTransform(apierrors.IsInvalid, BeTrue()),
			MatchError(ContainSubstring("a pairing request is immutable")),
		))
	})
})
