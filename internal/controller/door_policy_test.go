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
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// The policy cannot ask where the manager runs: it names the namespace
// config/default gives it, and must name that one.
func TestDoorPolicyNamesTheManagersNamespace(t *testing.T) {
	var deployed struct {
		Namespace string `json:"namespace"`
	}
	if err := readManifest(filepath.Join("..", "..", "config", "default", "kustomization.yaml"), &deployed); err != nil {
		t.Fatal(err)
	}
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(doorPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	named := ""
	for _, v := range policy.Spec.Variables {
		if v.Name == "managerNamespace" {
			named = v.Expression
		}
	}
	if named != "'"+deployed.Namespace+"'" {
		t.Errorf("the policy names %s, config/default runs the manager in %s", named, deployed.Namespace)
	}
}

var _ = Describe("Door policy", Ordered, func() {
	const home = "door-policy-home"
	var author client.Client

	door := func(name string, spec vdiv1alpha1.VdiDoorSpec) *vdiv1alpha1.VdiDoor {
		spec.Namespace = home
		// Selected: what is asked cluster wide.
		if spec.Namespaces == nil && spec.NamespaceSelector == nil {
			spec.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"desks": "on"}}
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
		// Annotating the door's pods by hand takes making them.
		got.Spec.Title = ""
		got.Spec.PodAnnotations = map[string]string{"k8s.v1.cni.cncf.io/networks": "transit"}
		refused(labeler.Patch(ctx, got, client.MergeFrom(before)), "only who may create Deployments in "+home)
	})
})

// The CRD's cap on spec.namespaces, read from the CRD itself.
func doorNamespacesCap(t *testing.T) int {
	t.Helper()
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties map[string]struct {
							Properties map[string]struct {
								MaxItems *int `json:"maxItems"`
							} `json:"properties"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := readManifest(filepath.Join("..", "..", "config", "crd", "bases", "vdi.desku.be_vdidoors.yaml"), &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("%d versions, want 1", len(crd.Spec.Versions))
	}
	most := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["namespaces"].MaxItems
	if most == nil {
		t.Fatal("spec.namespaces has no maxItems")
	}
	return *most
}

var (
	// A check in a namespace the door lists, by its place in the list.
	doorPolicyListed = regexp.MustCompile(
		`authorizer\.group\('([^']*)'\)\.resource\('([^']*)'\)\.namespace\(variables\.served\[(\d+)\]\)\s*(\.name\(variables\.readerRole\))?\s*\.check\('(\w+)'\)`)
	doorPolicyChecks = regexp.MustCompile(`\.check\(`)
)

// A door that lists its namespaces asks, in each place the CRD allows,
// what binding the reader role and letting its pods in take there; and
// whichever branch runs fits CEL's cost budget.
func TestDoorPolicyAsksInEachNamespaceListed(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(doorPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	capped := doorNamespacesCap(t)
	for _, v := range policy.Spec.Variables {
		if v.Name == "readerRole" && v.Expression != "'"+DefaultDoorReaderRole+"'" {
			t.Errorf("the policy names the reader role %s, the manager binds %s", v.Expression, DefaultDoorReaderRole)
		}
	}
	want := []string{
		"networking.k8s.io/networkpolicies/create",
		"rbac.authorization.k8s.io/clusterroles/bind",
		"rbac.authorization.k8s.io/rolebindings/create",
	}
	asked := map[int][]string{}
	guarded := false
	// An authorizer check costs 350000; an expression may spend 1000000,
	// a policy 10000000.
	const check, perExpression, perPolicy = 350000, 1000000, 10000000
	listed, selected := 0, 0
	for _, v := range policy.Spec.Validations {
		n := len(doorPolicyChecks.FindAllString(v.Expression, -1))
		if n*check > perExpression {
			t.Errorf("%d checks in one expression: %q", n, v.Expression)
		}
		if !strings.HasPrefix(v.Expression, "!variables.wide ||") {
			listed += n
		}
		if !strings.HasPrefix(v.Expression, "variables.wide ||") {
			selected += n
		}
		if v.Expression == fmt.Sprintf("variables.wide || variables.served.size() <= %d", capped) {
			guarded = true
		}
		for _, m := range doorPolicyListed.FindAllStringSubmatch(v.Expression, -1) {
			i, _ := strconv.Atoi(m[3])
			if !strings.HasPrefix(v.Expression, fmt.Sprintf("variables.wide || variables.served.size() <= %d ||", i)) {
				t.Errorf("a check of place %d runs where the list is shorter: %q", i, v.Expression)
			}
			if (m[2] == "clusterroles") != (m[4] != "") {
				t.Errorf("place %d: only the bind check names the reader role: %q", i, v.Expression)
			}
			asked[i] = append(asked[i], m[1]+"/"+m[2]+"/"+m[5])
		}
	}
	if !guarded {
		t.Errorf("the policy does not refuse a list past %d", capped)
	}
	for i := range capped {
		slices.Sort(asked[i])
		if !slices.Equal(asked[i], want) {
			t.Errorf("place %d asks %v, want %v", i, asked[i], want)
		}
	}
	if len(asked) != capped {
		t.Errorf("the policy asks in %d places, the CRD allows %d", len(asked), capped)
	}
	if listed*check > perPolicy || selected*check > perPolicy {
		t.Errorf("%d checks for a list, %d for a selector: over the budget of %d", listed, selected, perPolicy/check)
	}
}

var _ = Describe("Door policy, namespaces listed", Ordered, func() {
	const home = "door-list-home"
	served := []string{"door-list-a", "door-list-b", "door-list-c", "door-list-d", "door-list-e", "door-list-f"}
	var lister client.Client

	door := func(name string, namespaces ...string) *vdiv1alpha1.VdiDoor {
		return &vdiv1alpha1.VdiDoor{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: home, Namespaces: namespaces},
		}
	}
	dry := func(d *vdiv1alpha1.VdiDoor) error { return lister.Create(ctx, d, client.DryRunAll) }
	grant := func(ns string, rules ...rbacv1.PolicyRule) {
		GinkgoHelper()
		name := "door-lister-" + strconv.Itoa(len(rules))
		Expect(k8sClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: rules})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "door-lister"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		})).To(Succeed())
	}
	bindings := rbacv1.PolicyRule{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"rolebindings"}, Verbs: []string{"create"}}
	bindReader := rbacv1.PolicyRule{
		APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"},
		ResourceNames: []string{DefaultDoorReaderRole}, Verbs: []string{"bind"},
	}
	policies := rbacv1.PolicyRule{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: []string{"create"}}

	BeforeAll(func() {
		for _, ns := range append([]string{home}, served...) {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}
		installPolicy(doorPolicyFile, doorPolicyBindingFile, home)
		editor := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "vdidoor_editor_role.yaml"), editor)).To(Succeed())
		editor.Name = "door-lister-editor"
		Expect(k8sClient.Create(ctx, editor)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editor)
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: editor.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "door-lister"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: editor.Name},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, binding)
		lister = userClient("door-lister")
		// What running a door in home takes, as for every door.
		grant(home, rbacv1.PolicyRule{
			APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"create"},
		}, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"serviceaccounts", "services", "secrets"}, Verbs: []string{"create"},
		}, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"client"}, Verbs: []string{"get"},
		}, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"ca"}, Verbs: []string{"get"},
		})
		grant(served[0], bindings, bindReader, policies)
		grant(served[1], bindings, bindReader)
		grant(served[2], bindings)
		for _, ns := range served[3:] {
			grant(ns, bindings, bindReader, policies)
		}
		// The policy takes effect a moment after it is made.
		Eventually(func() error { return dry(door("probe", served[2])) }, "10s").
			Should(MatchError(ContainSubstring("ValidatingAdmissionPolicy")))
	})

	It("asks in each namespace listed, nothing cluster wide", func() {
		Eventually(func() error { return dry(door("one", served[0])) }, "10s").Should(Succeed())
		Expect(dry(door("two", served[0], served[1]))).To(MatchError(ContainSubstring(
			"only who may create NetworkPolicies in " + served[1] + " may have a door serve it")))
		Expect(dry(door("three", served[0], served[2]))).To(MatchError(ContainSubstring(
			"only who may create RoleBindings in " + served[2] + " and bind " + DefaultDoorReaderRole + " there")))
		grant(served[1], policies)
		Eventually(func() error { return dry(door("two", served[0], served[1])) }, "10s").Should(Succeed())

		// A selector asks cluster wide, a list beside it included.
		selected := door("selected", served[0])
		selected.Spec.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"desks": "on"}}
		Expect(dry(selected)).To(MatchError(ContainSubstring("only who may create RoleBindings in every namespace")))
	})

	It("fits CEL's cost budget with six namespaces and every name the spec may give", func() {
		grant(served[2], bindReader, policies)
		signIn := vdiv1alpha1.DoorClient{
			ClientID:     "door",
			ClientSecret: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "client"}, Key: "secret"},
			CA:           &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "ca"}, Key: "ca.crt"},
		}
		full := door("full", served...)
		full.Spec.PublicURL = "https://desks.example.org"
		full.Spec.OAuth = &vdiv1alpha1.DoorOAuth{DoorClient: signIn}
		full.Spec.OIDC = &vdiv1alpha1.DoorOIDC{DoorClient: signIn, Issuer: "https://id.example.org"}
		Eventually(func() error { return dry(full) }, "10s").Should(Succeed())
	})

	It("asks get on a shared client secret beside the manager, and fits the budget with it", func() {
		signIn := vdiv1alpha1.DoorClient{
			ClientID: "door",
			CA:       &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "ca"}, Key: "ca.crt"},
		}
		full := door("shared", served...)
		full.Spec.PublicURL = "https://desks.example.org"
		full.Spec.OIDC = &vdiv1alpha1.DoorOIDC{
			DoorClient: signIn, Issuer: "https://id.example.org",
			SharedClientSecret: &vdiv1alpha1.SharedSecretKey{Name: "shared", Key: "secret"},
		}
		signIn.ClientSecret = &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "client"}, Key: "secret"}
		full.Spec.OAuth = &vdiv1alpha1.DoorOAuth{DoorClient: signIn}
		// A Secret of that name they may read in the door's own namespace is no proof.
		grant(home, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"shared"}, Verbs: []string{"get"},
		})
		Eventually(func() error {
			return lister.Get(ctx, client.ObjectKey{Namespace: home, Name: "shared"}, &corev1.Secret{})
		}, "10s").
			Should(WithTransform(apierrors.IsNotFound, BeTrue()))
		err := dry(full)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("only who may get Secret deskube-system/shared may name it")))

		manager := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "deskube-system"}}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, manager))).To(Succeed())
		grant(manager.Name, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"shared"}, Verbs: []string{"get"},
		})
		Eventually(func() error { return dry(full) }, "10s").Should(Succeed())
	})

	It("lists six namespaces at most", func() {
		err := k8sClient.Create(ctx, door("seven", "n1", "n2", "n3", "n4", "n5", "n6", "n7"), client.DryRunAll)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("must have at most 6 items")))
	})
})
