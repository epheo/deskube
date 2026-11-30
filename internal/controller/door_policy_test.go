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
	doorPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdidoor_author.yaml")
	doorPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdidoor_author_binding.yaml")
	// A cluster wide check, no namespace: authorizer.group(g).resource(r).check(v).
	doorPolicyRead = regexp.MustCompile(`authorizer\.group\('([^']*)'\)\.resource\('([^']*)'\)\.check\('(\w+)'\)`)
)

// The policy asks of whoever names a door's served namespaces every rule
// the reader role grants there, cluster wide.
func TestDoorPolicyAsksWhatTheReaderRoleGrants(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(doorPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	var asked []string
	for _, v := range policy.Spec.Validations {
		for _, m := range doorPolicyRead.FindAllStringSubmatch(v.Expression, -1) {
			asked = append(asked, m[1]+"/"+m[2]+"/"+m[3])
		}
	}
	role := &rbacv1.ClusterRole{}
	if err := readManifest(filepath.Join("..", "..", "config", "rbac", "door_reader_role.yaml"), role); err != nil {
		t.Fatal(err)
	}
	// The bindings, and the peer the desktops' policies grant the door's
	// pods: neither is a rule of the role.
	granted := []string{"rbac.authorization.k8s.io/rolebindings/create", "networking.k8s.io/networkpolicies/create"}
	for _, rule := range role.Rules {
		if len(rule.ResourceNames)+len(rule.NonResourceURLs) > 0 {
			t.Errorf("the reader role has a rule the policy does not ask for: %+v", rule)
		}
		for _, g := range rule.APIGroups {
			for _, r := range rule.Resources {
				for _, v := range rule.Verbs {
					granted = append(granted, g+"/"+r+"/"+v)
				}
			}
		}
	}
	slices.Sort(asked)
	slices.Sort(granted)
	if !slices.Equal(asked, granted) {
		t.Errorf("the policy asks cluster wide %v; the bindings grant %v", asked, granted)
	}
}

var _ = Describe("Door policy", Ordered, func() {
	const home = "door-policy-home"
	var author client.Client

	door := func(name string, spec vdiv1alpha1.VdiDoorSpec) *vdiv1alpha1.VdiDoor {
		spec.Namespace = home
		if spec.Namespaces == nil {
			spec.Namespaces = []string{"door-policy-served"}
		}
		return &vdiv1alpha1.VdiDoor{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
	}
	refused := func(err error, message string) {
		GinkgoHelper()
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("ValidatingAdmissionPolicy")))
		Expect(err).To(MatchError(ContainSubstring(message)))
	}
	grant := func(name string, ns string, rules ...rbacv1.PolicyRule) {
		GinkgoHelper()
		subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "door-author"}}
		if ns == "" {
			role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}
			Expect(k8sClient.Create(ctx, role)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, role)
			binding := &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name}, Subjects: subjects,
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, binding)
			return
		}
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: rules}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Subjects: subjects,
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		})).To(Succeed())
	}
	oauth := func(secret string) *vdiv1alpha1.DoorOAuth {
		return &vdiv1alpha1.DoorOAuth{DoorClient: vdiv1alpha1.DoorClient{
			ClientID: "door",
			ClientSecret: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "secret",
			},
		}}
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: home}})).To(Succeed())
		installPolicy(doorPolicyFile, doorPolicyBindingFile, home)
		editor := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "vdidoor_editor_role.yaml"), editor)).To(Succeed())
		editor.Name = "door-policy-editor"
		Expect(k8sClient.Create(ctx, editor)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editor)
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "door-policy-editor"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "door-author"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: editor.Name},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, binding)
		author = userClient("door-author")
		// The policy takes effect a moment after it is made.
		Eventually(func() error {
			return author.Create(ctx, door("probe", vdiv1alpha1.VdiDoorSpec{}), client.DryRunAll)
		}, "10s").Should(MatchError(ContainSubstring("ValidatingAdmissionPolicy")))
	})

	It("asks what running a door by hand would take", func() {
		dry := func(d *vdiv1alpha1.VdiDoor) error { return author.Create(ctx, d, client.DryRunAll) }
		// The editor role alone: the manager would write into home for them.
		refused(dry(door("plain", vdiv1alpha1.VdiDoorSpec{})), "only who may create Deployments in "+home)

		grant("door-policy-home", home, rbacv1.PolicyRule{
			APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"create"},
		}, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"serviceaccounts", "services", "secrets"}, Verbs: []string{"create"},
		}, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"mine"}, Verbs: []string{"get"},
		})
		Eventually(func() error { return dry(door("plain", vdiv1alpha1.VdiDoorSpec{})) }, "10s").
			Should(MatchError(ContainSubstring("only who may create RoleBindings in every namespace")))

		grant("door-policy-bindings", "", rbacv1.PolicyRule{
			APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"rolebindings"}, Verbs: []string{"create"},
		})
		// The label trick: pods of home reach every bridge served.
		Eventually(func() error { return dry(door("plain", vdiv1alpha1.VdiDoorSpec{})) }, "10s").
			Should(MatchError(ContainSubstring("only who may create NetworkPolicies in every namespace")))

		grant("door-policy-everywhere", "", rbacv1.PolicyRule{
			APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: []string{"create"},
		}, rbacv1.PolicyRule{
			APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdipools", "vdiclaims"}, Verbs: []string{"list", "watch"},
		})
		Eventually(func() error { return dry(door("plain", vdiv1alpha1.VdiDoorSpec{})) }, "10s").
			Should(MatchError(ContainSubstring("a door reads every desktop it serves")))

		grant("door-policy-desktops", "", rbacv1.PolicyRule{
			APIGroups: []string{"vdi.desku.be"}, Resources: []string{"vdiinstances"}, Verbs: []string{"list", "watch"},
		})
		Eventually(func() error { return dry(door("plain", vdiv1alpha1.VdiDoorSpec{})) }, "10s").
			Should(MatchError(ContainSubstring("a door reads the endpoints of what it serves")))

		grant("door-policy-slices", "", rbacv1.PolicyRule{
			APIGroups: []string{"discovery.k8s.io"}, Resources: []string{"endpointslices"}, Verbs: []string{"list", "watch"},
		})
		Eventually(func() error { return dry(door("plain", vdiv1alpha1.VdiDoorSpec{})) }, "10s").Should(Succeed())

		By("a client secret they may not read stays theirs to keep")
		withOAuth := door("oauth", vdiv1alpha1.VdiDoorSpec{PublicURL: "https://desks.example.org", OAuth: oauth("theirs")})
		refused(dry(withOAuth), "only who may get Secret "+home+"/theirs may name it")
		withOAuth.Spec.OAuth = oauth("mine")
		Expect(dry(withOAuth)).To(Succeed())

		By("a Route asks what making it by hand takes, in spec.namespace")
		routed := door("routed", vdiv1alpha1.VdiDoorSpec{PublicURL: "https://desks.example.org", Route: &vdiv1alpha1.DoorRoute{}})
		refused(dry(routed), "only who may create Routes in "+home)
		grant("door-policy-routes", home, rbacv1.PolicyRule{
			APIGroups: []string{"route.openshift.io"}, Resources: []string{"routes"}, Verbs: []string{"create"},
		})
		Eventually(func() error { return dry(routed) }, "10s").
			Should(MatchError(ContainSubstring("only who may set a Route host in " + home)))
		grant("door-policy-hosts", home, rbacv1.PolicyRule{
			APIGroups: []string{"route.openshift.io"}, Resources: []string{"routes/custom-host"}, Verbs: []string{"create"},
		})
		Eventually(func() error { return dry(routed) }, "10s").Should(Succeed())
	})

	It("lets a change of anything but the spec through", func() {
		d := door("kept", vdiv1alpha1.VdiDoorSpec{})
		Expect(k8sClient.Create(ctx, d)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, d)
		// Someone who may write doors and nothing else, as the garbage
		// collector taking its finalizer off holds nothing else.
		labeler := userClient("door-labeler")
		editor := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "door-policy-labeler"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "door-labeler"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "door-policy-editor"},
		}
		Expect(k8sClient.Create(ctx, editor)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editor)
		Eventually(func() error {
			got := &vdiv1alpha1.VdiDoor{}
			if err := labeler.Get(ctx, client.ObjectKeyFromObject(d), got); err != nil {
				return err
			}
			before := got.DeepCopy()
			got.Labels = map[string]string{"team": "studio"}
			return labeler.Patch(ctx, got, client.MergeFrom(before))
		}, "10s").Should(Succeed())
		got := &vdiv1alpha1.VdiDoor{}
		Expect(labeler.Get(ctx, client.ObjectKeyFromObject(d), got)).To(Succeed())
		before := got.DeepCopy()
		got.Spec.Title = "Studio"
		refused(labeler.Patch(ctx, got, client.MergeFrom(before)), "only who may create Deployments in "+home)
	})
})
