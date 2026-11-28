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
	"regexp"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

var (
	ownerGrantsPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdiinstance_owner_grants.yaml")
	ownerGrantsPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdiinstance_owner_grants_binding.yaml")

	ownerGrantsChecks = regexp.MustCompile(
		`^!variables\.(grants|grantsClaims) \|\| variables\.(desktop|secret|claims|pairings)\.check\('(\w+)'\)\.allowed\(\)$`)
)

func installOwnerGrantsPolicy(namespaces ...string) {
	installPolicy(ownerGrantsPolicyFile, ownerGrantsPolicyBindingFile, namespaces...)
}

// The policy asks of whoever names an owner every verb the manager then
// grants them. A verb added to the owner Role, or to the claim user
// role, and not to the policy would be one granted for people who do
// not hold it.
func TestOwnerGrantsPolicyAsksWhatTheOwnerIsGranted(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(ownerGrantsPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	vdi := &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: "desk"}}
	variables := map[string]string{}
	for _, v := range policy.Spec.Variables {
		variables[v.Name] = v.Expression
	}
	for name, want := range map[string]string{
		"desktop": "authorizer.group('vdi.desku.be').resource('vdiinstances') " +
			".namespace(request.namespace).name(object.metadata.name)",
		"secret": "authorizer.group('').resource('secrets') " +
			".namespace(request.namespace).name(object.metadata.name + '" +
			strings.TrimPrefix(adminSecretName(vdi), vdi.Name) + "')",
		"claims":   "authorizer.group('vdi.desku.be').resource('vdiclaims').namespace(request.namespace)",
		"pairings": "authorizer.group('vdi.desku.be').resource('vdipairings').namespace(request.namespace)",
	} {
		if got := strings.TrimSpace(variables[name]); got != want {
			t.Errorf("variables.%s is %q, want %q", name, got, want)
		}
	}
	asked := map[string][]string{}
	for _, v := range policy.Spec.Validations {
		m := ownerGrantsChecks.FindStringSubmatch(v.Expression)
		if m == nil {
			continue
		}
		// The claim verbs go with the claims binding, the rest with the Role.
		if (m[2] == "claims") != (m[1] == "grantsClaims") {
			t.Errorf("%q asks %s when variables.%s", v.Expression, m[2], m[1])
		}
		asked[m[2]] = append(asked[m[2]], m[3])
	}

	granted := map[string][]string{}
	for _, rule := range ownerRules(vdi, true) {
		switch {
		case slices.Equal(rule.Resources, []string{"vdiinstances"}) && slices.Equal(rule.ResourceNames, []string{vdi.Name}):
			granted["desktop"] = append(granted["desktop"], rule.Verbs...)
		case slices.Equal(rule.Resources, []string{"secrets"}) &&
			slices.Equal(rule.ResourceNames, []string{adminSecretName(vdi)}):
			granted["secret"] = append(granted["secret"], rule.Verbs...)
		case slices.Equal(rule.Resources, []string{"vdipairings"}) && len(rule.ResourceNames) == 0:
			granted["pairings"] = append(granted["pairings"], rule.Verbs...)
		default:
			t.Errorf("the owner Role has a rule the policy does not ask for: %+v", rule)
		}
	}
	role := &rbacv1.ClusterRole{}
	if err := readManifest(claimUserRoleFile, role); err != nil {
		t.Fatal(err)
	}
	for _, rule := range role.Rules {
		granted["claims"] = append(granted["claims"], rule.Verbs...)
	}
	for _, on := range []string{"desktop", "secret", "claims", "pairings"} {
		slices.Sort(asked[on])
		slices.Sort(granted[on])
		if !slices.Equal(asked[on], granted[on]) {
			t.Errorf("the policy asks for %v on the %s, the owner is granted %v", asked[on], on, granted[on])
		}
	}
}

// The policy asks no claim verb for a pool's desktop because the manager
// binds none there: both must read the same desktops as a pool's.
func TestPooledByReadsTheLabelAndAnyVersionOfTheGroup(t *testing.T) {
	ref := func(apiVersion string) *vdiv1alpha1.VdiInstance {
		return &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
			APIVersion: apiVersion, Kind: "VdiPool", Name: "design", Controller: ptr.To(true),
		}}}}
	}
	for apiVersion, want := range map[string]string{
		vdiv1alpha1.GroupVersion.String(): "design",
		"vdi.desku.be/v9":                 "design",
		"vdi.desku.be.example.com/v1":     "",
		"example.com/v1":                  "",
	} {
		if got := pooledBy(ref(apiVersion)); got != want {
			t.Errorf("pooledBy, owner reference %s: %q, want %q", apiVersion, got, want)
		}
	}
	// Orphaned with its pool.
	labeled := &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelPool: "design"}}}
	if got := pooledBy(labeled); got != "design" {
		t.Errorf("pooledBy, pool label alone: %q, want design", got)
	}
}

var _ = Describe("Owner grants policy", Ordered, func() {
	const ns = "vdi-owner-grants"
	group := vdiv1alpha1.GroupVersion.Group
	// One rule per right the policy asks of whoever names an owner.
	rights := map[string]rbacv1.PolicyRule{
		"rolebindings": {APIGroups: []string{rbacv1.GroupName}, Resources: []string{"rolebindings"}, Verbs: []string{"create"}},
		"secret":       {APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
		"pairings":     {APIGroups: []string{group}, Resources: []string{"vdipairings"}, Verbs: []string{"create"}},
	}
	for _, verb := range []string{"get", "update", "patch"} {
		rights[verb] = rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{"vdiinstances"}, Verbs: []string{verb}}
	}
	claimVerbs := []string{"create", "delete", "get", "list", "patch", "update", "watch"}
	for _, verb := range claimVerbs {
		rights["claims "+verb] = rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{"vdiclaims"}, Verbs: []string{verb}}
	}
	writers := map[string]client.Client{}
	var manager client.Client

	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	desk := func(name, owner string) *vdiv1alpha1.VdiInstance {
		return &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: owner},
		}
	}
	pooled := func(vdi *vdiv1alpha1.VdiInstance) *vdiv1alpha1.VdiInstance {
		vdi.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiPool", Name: "design",
			UID: "0b2f8a4e-6f0b-4a53-9e0c-0d3a6b7c8d9e", Controller: ptr.To(true),
		}}
		return vdi
	}
	patch := func(c client.Client, name string, body map[string]any, opts ...client.PatchOption) error {
		data, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		return c.Patch(ctx, desk(name, ""), client.RawPatch(types.MergePatchType, data), opts...)
	}
	owner := func(name string) map[string]any { return map[string]any{"spec": map[string]any{"owner": name}} }
	stored := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		vdi := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), vdi)).To(Succeed())
		return vdi
	}
	byPolicy := func(message string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring(message)),
		)
	}
	// writer holds create on desktops, to make them, and every right but those it lacks.
	writer := func(name string, lacks ...string) client.Client {
		GinkgoHelper()
		rules := []rbacv1.PolicyRule{{APIGroups: []string{group}, Resources: []string{"vdiinstances"}, Verbs: []string{"create"}}}
		for right, rule := range rights {
			if !slices.Contains(lacks, right) {
				rules = append(rules, rule)
			}
		}
		Expect(k8sClient.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: rules})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		})).To(Succeed())
		return userClient(name)
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		installOwnerGrantsPolicy(ns)
		for right := range rights {
			writers[right] = writer("lacks-"+strings.ReplaceAll(right, " ", "-"), right)
		}
		claimRights := make([]string, 0, len(claimVerbs))
		for _, verb := range claimVerbs {
			claimRights = append(claimRights, "claims "+verb)
		}
		writers["all claims"] = writer("lacks-claims", claimRights...)
		// What the shipped editor role carries, and no more.
		var notEditor []string
		for right := range rights {
			if right != "get" && right != "update" && right != "patch" {
				notEditor = append(notEditor, right)
			}
		}
		writers["editor"] = writer("desktop-editor", notEditor...)
		writers["nothing"] = writer("lacks-nothing")
		manager = managerClient("owner-grants-manager")

		Expect(k8sClient.Create(ctx, desk("shared", ""))).To(Succeed())
		// RBAC and the policy take effect a moment after they are created.
		// A dry run: an owner set before the policy would stay, and ask nothing again.
		Eventually(func() error {
			return patch(writers["rolebindings"], "shared", owner("ann"), client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy("only who may create RoleBindings in the namespace may set or change spec.owner"))
		Eventually(func() error {
			return patch(writers["nothing"], "shared", map[string]any{"spec": map[string]any{"image": testImage}})
		}, "20s", "200ms").Should(Succeed())
	})

	It("refuses the owner to whoever lacks one right of what it grants", func() {
		for right, message := range map[string]string{
			"get":      "spec.owner grants get on the desktop, only who holds it may set or change the owner",
			"update":   "spec.owner grants update on the desktop, only who holds it may set or change the owner",
			"secret":   "spec.owner grants get on the desktop's admin Secret, only who holds it may set or change the owner",
			"pairings": "spec.owner grants create on pairing requests, only who holds it may set or change the owner",
		} {
			Expect(patch(writers[right], "shared", owner("ann"))).To(byPolicy(message), right)
		}
		// Without patch, as an update.
		vdi := stored("shared")
		vdi.Spec.Owner = "ann"
		Expect(writers["patch"].Update(ctx, vdi)).
			To(byPolicy("spec.owner grants patch on the desktop, only who holds it may set or change the owner"))
		for _, verb := range claimVerbs {
			Expect(patch(writers["claims "+verb], "shared", owner("ann"))).
				To(byPolicy("spec.owner of a desktop no pool controls grants "+verb+" on claims"), verb)
		}
		Expect(stored("shared").Spec.Owner).To(BeEmpty())
	})

	It("lets whoever holds it all set, change and remove the owner", func() {
		Expect(patch(writers["nothing"], "shared", owner("ann"))).To(Succeed())
		Expect(patch(writers["nothing"], "shared", owner("bea"))).To(Succeed())
		// The rest of a desktop whose owner stays takes no more than RBAC asks.
		Expect(patch(writers["editor"], "shared", map[string]any{"spec": map[string]any{"image": "registry.example/desktop:2"}})).
			To(Succeed())
		// Emptied, it grants nothing.
		Expect(patch(writers["editor"], "shared", owner(""))).To(Succeed())
		Expect(stored("shared").Spec.Owner).To(BeEmpty())
		Expect(patch(writers["editor"], "shared", owner("ann"))).To(byPolicy("only who may create RoleBindings"))

		// On create too.
		Expect(writers["editor"].Create(ctx, desk("made", "ann"))).To(byPolicy("only who may create RoleBindings"))
		Expect(writers["claims create"].Create(ctx, desk("made", "ann"))).To(byPolicy("grants create on claims"))
		Expect(writers["nothing"].Create(ctx, desk("made", "ann"))).To(Succeed())
		Expect(writers["editor"].Create(ctx, desk("ownerless", ""))).To(Succeed())
	})

	It("asks no claim verb for a pool's desktop, where none is granted", func() {
		lacks := writers["all claims"]
		Expect(lacks.Create(ctx, pooled(desk("design-ann", "ann")))).To(Succeed())
		Expect(patch(lacks, "design-ann", owner("bea"))).To(Succeed())
		// Out of its pool, the desktop's owner would get them.
		Expect(patch(lacks, "design-ann", map[string]any{"metadata": map[string]any{"ownerReferences": nil}})).
			To(byPolicy("spec.owner of a desktop no pool controls grants create on claims"))
		Expect(stored("design-ann").OwnerReferences).To(HaveLen(1))
		Expect(patch(writers["nothing"], "design-ann", map[string]any{"metadata": map[string]any{"ownerReferences": nil}})).
			To(Succeed())
		// Everything else is asked there as anywhere.
		Expect(writers["secret"].Create(ctx, pooled(desk("design-bea", "bea")))).To(byPolicy("admin Secret"))
	})

	It("lets the manager name the owner of a pool's desktop, and of no other", func() {
		Expect(k8sClient.Create(ctx, pooled(desk("design-cy", "")))).To(Succeed())
		// As when a claim takes a warm desktop.
		Eventually(func() error { return patch(manager, "design-cy", owner("cy")) }, "20s", "200ms").Should(Succeed())
		Expect(stored("design-cy").Spec.Owner).To(Equal("cy"))
		Expect(manager.Create(ctx, pooled(desk("design-dee", "dee")))).To(Succeed())
		// It holds bind on the claim user role, not the claim verbs.
		Expect(patch(manager, "shared", owner("cy"))).To(byPolicy("grants create on claims"))
		Expect(manager.Create(ctx, desk("declared-dee", "dee"))).To(byPolicy("grants create on claims"))
	})
})
