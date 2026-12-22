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
	"os"
	"path/filepath"
	"reflect"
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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

var (
	policyFile        = filepath.Join("..", "..", "config", "policy", "vdiinstance_owner_fields.yaml")
	policyBindingFile = filepath.Join("..", "..", "config", "policy", "vdiinstance_owner_fields_binding.yaml")
	editorRoleFile    = filepath.Join("..", "..", "config", "rbac", "vdiinstance_editor_role.yaml")

	// The spec fields an owner may change on their own desktop: none.
	// They pair with a VdiPairing, and start and stop on a claim.
	ownerMutable = map[string]bool{}
	// The spec field a person may change on their own claim.
	claimMutable = map[string]bool{"running": true}

	specCompare = regexp.MustCompile(`^object\.spec\.\?(\w+) == oldObject\.spec\.\?(\w+)$`)
	// The metadata a pool trusts on a desktop, and what would hold one
	// against deletion.
	ownerOtherValidations = []string{
		"variables.mine || variables.mayDelete || object == oldObject",
		"variables.mayDelete || object.metadata.?finalizers == oldObject.metadata.?finalizers",
		"object.metadata.?labels == oldObject.metadata.?labels",
		"variables.mayDelete || object.metadata.?ownerReferences == oldObject.metadata.?ownerReferences",
	}

	claimHeld              = "request.operation == 'UPDATE' && !variables.actsForAnyone"
	claimCompare           = regexp.MustCompile(`^!variables\.heldToRunning \|\| object\.spec\.\?(\w+) == oldObject\.spec\.\?(\w+)$`)
	claimFinalizersCompare = "!variables.heldToRunning || object.metadata.?finalizers == oldObject.metadata.?finalizers"
)

func readManifest(path string, into any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, into)
}

// userClient returns a client that acts as the named user.
func userClient(name string, groups ...string) client.Client {
	u, err := testEnv.AddUser(envtest.User{Name: name, Groups: groups}, nil)
	Expect(err).NotTo(HaveOccurred())
	config := u.Config()
	// client-go's default of 5 requests a second makes a pass take seconds.
	config.QPS, config.Burst = cfg.QPS, cfg.Burst
	// With watch: a spec asks whether RBAC lets the user watch.
	c, err := client.NewWithWatch(config, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	return c
}

// installPolicy binds a policy from config/policy to these namespaces
// alone: one another container deleted a moment ago may still be
// enforced, and would answer in place of this one.
func installPolicy(policyFile, bindingFile string, namespaces ...string) {
	GinkgoHelper()
	Expect(namespaces).NotTo(BeEmpty())
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	Expect(readManifest(policyFile, policy)).To(Succeed())
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, policy)
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	Expect(readManifest(bindingFile, binding)).To(Succeed())
	binding.Spec.MatchResources = &admissionregistrationv1.MatchResources{
		NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: namespaces,
		}}},
	}
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, binding)
}

// collectorClient acts as the garbage collector, under the name its
// bootstrap ClusterRoleBinding gives it: the policies name it.
func collectorClient() client.Client {
	return userClient("system:serviceaccount:kube-system:generic-garbage-collector")
}

// The name the pod label policy lets make a desktop's pods.
const replicaSetControllerName = "system:serviceaccount:kube-system:replicaset-controller"

var replicaSetControllerClient client.Client

// replicaSetController acts as the ReplicaSet controller, under the name
// its bootstrap ClusterRoleBinding gives it. envtest runs none: the specs
// make the desktops' pods so.
func replicaSetController() client.Client {
	if replicaSetControllerClient == nil {
		replicaSetControllerClient = userClient(replicaSetControllerName)
	}
	return replicaSetControllerClient
}

// systemClient acts with one of the API server's bootstrap ClusterRoles.
func systemClient(name, role string) client.Client {
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
	}
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())
	DeferCleanup(k8sClient.Delete, ctx, binding)
	return userClient(name)
}

// heldSpecFields sorts a policy's validations: the spec fields kept as
// they were, by shape's two captures, and the expressions left over.
func heldSpecFields(t *testing.T, file string, shape *regexp.Regexp) (
	policy *admissionregistrationv1.ValidatingAdmissionPolicy, held map[string]bool, rest []string,
) {
	t.Helper()
	policy = &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(file, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	held = map[string]bool{}
	for _, v := range policy.Spec.Validations {
		if m := shape.FindStringSubmatch(v.Expression); m != nil && m[1] == m[2] {
			held[m[1]] = true
		} else {
			rest = append(rest, v.Expression)
		}
	}
	return policy, held, rest
}

// expectSpecHeld fails unless every field of spec is either held by the
// policy or declared mutable, and never both.
func expectSpecHeld(t *testing.T, spec reflect.Type, held, mutable map[string]bool) {
	t.Helper()
	fields := map[string]bool{}
	for i := range spec.NumField() {
		name, _, _ := strings.Cut(spec.Field(i).Tag.Get("json"), ",")
		if name == "" || name == "-" {
			t.Fatalf("field %s has no JSON name of its own", spec.Field(i).Name)
		}
		fields[name] = true
		switch {
		case mutable[name] && held[name]:
			t.Errorf("spec.%s is mutable, yet the policy holds it", name)
		case !mutable[name] && !held[name]:
			t.Errorf("spec.%s is neither mutable nor compared by the policy", name)
		}
	}
	for name := range held {
		if !fields[name] {
			t.Errorf("the policy compares spec.%s, which %s lacks", name, spec.Name())
		}
	}
	for name := range mutable {
		if !fields[name] {
			t.Errorf("spec.%s is mutable, but %s lacks it", name, spec.Name())
		}
	}
}

// A spec field added later stays out of the owners' reach only if the
// policy compares it; this fails until it does, or it is declared mutable.
func TestOwnerPolicyCoversEverySpecField(t *testing.T) {
	_, compared, rest := heldSpecFields(t, policyFile, specCompare)
	for _, expression := range rest {
		if !slices.Contains(ownerOtherValidations, expression) {
			t.Errorf("validation %q has a shape this test cannot vouch for", expression)
		}
	}
	for _, expression := range ownerOtherValidations {
		if !slices.Contains(rest, expression) {
			t.Errorf("the policy lacks %q", expression)
		}
	}
	expectSpecHeld(t, reflect.TypeFor[vdiv1alpha1.VdiInstanceSpec](), compared, ownerMutable)
}

// The same for claims: a person changes running on their own, no more.
// The specs with real users vouch for the policy's other validations.
func TestClaimPolicyCoversEverySpecField(t *testing.T) {
	policy, compared, rest := heldSpecFields(t, claimPolicyFile, claimCompare)
	held := ""
	for _, v := range policy.Spec.Variables {
		if v.Name == "heldToRunning" {
			held = v.Expression
		}
	}
	if held != claimHeld {
		t.Errorf("heldToRunning is %q, want %q", held, claimHeld)
	}
	if !slices.Contains(rest, claimFinalizersCompare) {
		t.Error("the policy does not hold metadata.finalizers")
	}
	expectSpecHeld(t, reflect.TypeFor[vdiv1alpha1.VdiClaimSpec](), compared, claimMutable)
}

var _ = Describe("Owner policy", Ordered, func() {
	const ns = "vdi-policy-test"
	var owner, admin client.Client

	create := func(obj client.Object) {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed()) })
	}
	mergePatch := func(body map[string]any) client.Patch {
		data, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		return client.RawPatch(types.MergePatchType, data)
	}
	desk := func(name string) *vdiv1alpha1.VdiInstance {
		return &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	}
	patch := func(c client.Client, name string, body map[string]any) error {
		return c.Patch(ctx, desk(name), mergePatch(body))
	}
	spec := func(fields map[string]any) map[string]any { return map[string]any{"spec": fields} }
	byPolicy := func(field string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring("only an admin may change "+field)),
		)
	}
	stored := func(name string) *vdiv1alpha1.VdiInstance {
		vdi := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, vdi)).To(Succeed())
		return vdi
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

		installPolicy(policyFile, policyBindingFile, ns)

		// An admin here is whoever holds the shipped editor role.
		editor := &rbacv1.ClusterRole{}
		Expect(readManifest(editorRoleFile, editor)).To(Succeed())
		create(editor)
		create(&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "desktop-admins", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "dana"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: editor.Name},
		})

		// The owner Role is the one the reconciler hands out.
		r := &VdiInstanceReconciler{Client: k8sClient, Scheme: scheme.Scheme}
		for _, o := range []string{"alice", "bob"} {
			vdi := &vdiv1alpha1.VdiInstance{
				ObjectMeta: metav1.ObjectMeta{Name: o + "-desk", Namespace: ns},
				Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: o},
			}
			Expect(k8sClient.Create(ctx, vdi)).To(Succeed())
			settings := resolve(vdi, nil)
			Expect(r.ensureOwnerRBAC(ctx, vdi, &settings, true)).To(Succeed())
		}
		owner, admin = userClient("alice"), userClient("dana")

		// A policy takes effect a moment after it is created.
		Eventually(func() error {
			image := mergePatch(spec(map[string]any{"image": "evil.example/x:1"}))
			return owner.Patch(ctx, desk("alice-desk"), image, client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy("spec.image"))
	})

	It("leaves the start and stop of every desktop to a claim", func() {
		// Written here, a stop is put back by Argo CD's self-heal, after
		// the pod and its session went.
		Expect(patch(owner, "alice-desk", spec(map[string]any{"running": false}))).To(byPolicy("spec.running"))
		vdi := stored("alice-desk")
		Expect(*vdi.Spec.Running).To(BeTrue())
		vdi.Spec.Running = ptr.To(false)
		Expect(owner.Update(ctx, vdi)).To(byPolicy("spec.running"))
		Expect(*stored("alice-desk").Spec.Running).To(BeTrue())
		// It is the power admins declare.
		Expect(patch(admin, "alice-desk", spec(map[string]any{"running": false}))).To(Succeed())
		Expect(patch(admin, "alice-desk", spec(map[string]any{"running": true}))).To(Succeed())
	})

	It("keeps every other field and the finalizers to admins", func() {
		Expect(patch(owner, "alice-desk", spec(map[string]any{"image": "evil.example/x:1"}))).To(byPolicy("spec.image"))
		Expect(patch(owner, "alice-desk", spec(map[string]any{"nestedSandboxes": true}))).To(byPolicy("spec.nestedSandboxes"))
		// Refused to anyone, before any policy.
		Expect(patch(owner, "alice-desk", spec(map[string]any{"owner": "mallory"}))).
			To(MatchError(ContainSubstring("spec.owner is set once")))
		// A class carries an image and sandboxes of its own.
		Expect(patch(owner, "alice-desk", spec(map[string]any{"className": "steam"}))).To(byPolicy("spec.className"))
		// Placement could move a desktop onto nodes kept for others, or preempt their pods.
		gpu := spec(map[string]any{"placement": map[string]any{"nodeSelector": map[string]any{"gpu": "yes"}}})
		Expect(patch(owner, "alice-desk", gpu)).To(byPolicy("spec.placement"))
		// Publishing the web UI would also hand the owner its admin password.
		webUI := spec(map[string]any{"expose": map[string]any{"webUI": true}})
		Expect(patch(owner, "alice-desk", webUI)).To(byPolicy("spec.expose"))
		finalizer := map[string]any{"metadata": map[string]any{"finalizers": []string{"example.com/keep"}}}
		Expect(patch(owner, "alice-desk", finalizer)).To(byPolicy("metadata.finalizers"))
		// A pool reads its desktops and who holds each from these two.
		pool := map[string]any{"metadata": map[string]any{"labels": map[string]any{"vdi.desku.be/pool": "design"}}}
		Expect(patch(owner, "alice-desk", pool)).To(byPolicy("metadata.labels"))
		pooled := map[string]any{"metadata": map[string]any{"ownerReferences": []map[string]any{{
			"apiVersion": vdiv1alpha1.GroupVersion.String(), "kind": "VdiPool", "name": "design",
			"uid": "0b2f8a4e-6f0b-4a53-9e0c-0d3a6b7c8d9e", "controller": true,
		}}}}
		Expect(patch(owner, "alice-desk", pooled)).To(byPolicy("metadata.ownerReferences"))

		vdi := stored("alice-desk")
		Expect(vdi.Spec.Image).To(Equal(testImage))
		Expect(vdi.Spec.ClassName).To(BeEmpty())
		Expect(vdi.Spec.Placement).To(BeNil())
		Expect(vdi.Spec.NestedSandboxes).To(BeNil())
		Expect(vdi.Spec.Expose.WebUI).To(BeNil())
		Expect(vdi.Finalizers).To(BeEmpty())
		Expect(vdi.Labels).To(BeEmpty())
		Expect(vdi.OwnerReferences).To(BeEmpty())
	})

	It("leaves the start and stop of a pool's desktop to its claim too", func() {
		// As a pool makes one for alice.
		pooled := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: "alice-pooled", Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiPool", Name: "design",
					UID: "0b2f8a4e-6f0b-4a53-9e0c-0d3a6b7c8d9e", Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
				}},
			},
			Spec: vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: "alice"},
		}
		Expect(k8sClient.Create(ctx, pooled)).To(Succeed())
		settings := resolve(pooled, nil)
		r := &VdiInstanceReconciler{Client: k8sClient, Scheme: scheme.Scheme}
		Expect(r.ensureOwnerRBAC(ctx, pooled, &settings, true)).To(Succeed())

		// The pool would put running back, after the pod and its session went.
		Eventually(func() error {
			return patch(owner, "alice-pooled", spec(map[string]any{"running": false}))
		}, "20s", "200ms").Should(byPolicy("spec.running"))
		vdi := stored("alice-pooled")
		Expect(*vdi.Spec.Running).To(BeTrue())
		vdi.Spec.Running = nil
		Expect(owner.Update(ctx, vdi)).To(Succeed())
		vdi.Spec.Running = ptr.To(false)
		Expect(owner.Update(ctx, vdi)).To(byPolicy("spec.running"))

		// The pool writes it, as whoever may create desktops.
		Expect(patch(admin, "alice-pooled", spec(map[string]any{"running": false}))).To(Succeed())
	})

	It("leaves the garbage collector its finalizer and the owner references", func() {
		// The API server's own role for it: delete and update on
		// everything, create on nothing. To the policy it is no admin.
		collector := systemClient("policy-collector", "system:controller:generic-garbage-collector")
		foreground := map[string]any{"metadata": map[string]any{"finalizers": []string{metav1.FinalizerDeleteDependents}}}
		Eventually(func() error { return patch(collector, "bob-desk", foreground) }, "20s", "200ms").Should(Succeed())
		// Left there, a desktop deleted in the foreground never goes.
		Expect(patch(collector, "bob-desk", map[string]any{"metadata": map[string]any{"finalizers": nil}})).To(Succeed())
		Expect(stored("bob-desk").Finalizers).To(BeEmpty())

		pool := map[string]any{"metadata": map[string]any{"ownerReferences": []map[string]any{{
			"apiVersion": "v1", "kind": "ConfigMap", "name": "owner", "uid": "0b2f8a4e-6f0b-4a53-9e0c-0d3a6b7c8d9e",
		}}}}
		Expect(patch(collector, "bob-desk", pool)).To(Succeed())
		// As when a pool is deleted and its desktops are orphaned.
		Expect(patch(collector, "bob-desk", map[string]any{"metadata": map[string]any{"ownerReferences": nil}})).To(Succeed())
		Expect(stored("bob-desk").OwnerReferences).To(BeEmpty())

		Expect(patch(collector, "bob-desk", spec(map[string]any{"image": "evil.example/x:1"}))).To(byPolicy("spec.image"))
		labels := map[string]any{"metadata": map[string]any{"labels": map[string]any{"vdi.desku.be/pool": "design"}}}
		Expect(patch(collector, "bob-desk", labels)).To(byPolicy("metadata.labels"))
	})

	It("keeps an owner off another owner's desktop", func() {
		err := patch(owner, "bob-desk", spec(map[string]any{"running": false}))
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring(`cannot patch resource "vdiinstances"`)))
		err = owner.Get(ctx, types.NamespacedName{Name: "bob-desk-sunshine-admin", Namespace: ns}, &corev1.Secret{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
		Expect(*stored("bob-desk").Spec.Running).To(BeTrue())
	})

	It("keeps whoever holds update on every desktop off those they do not own", func() {
		// Update and patch with no name, as a platform binds a group, or
		// the API server's storage migration holds them; neither creates.
		everyDesktop := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "every-desktop", Namespace: ns},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{vdiv1alpha1.GroupVersion.Group}, Resources: []string{"vdiinstances"},
				Verbs: []string{"get", "update", "patch"},
			}},
		}
		create(everyDesktop)
		create(&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "every-desktop", Namespace: ns},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "erin"},
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "bob"},
			},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: everyDesktop.Name},
		})
		erin, bob := userClient("erin"), userClient("bob")
		restart := map[string]any{"metadata": map[string]any{"annotations": map[string]any{annotationRestart: "now"}}}
		refused := SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("only its owner, or who may create or delete desktops, writes a desktop")),
		)
		Eventually(func() error { return patch(erin, "alice-desk", restart) }, "20s", "200ms").Should(refused)
		Expect(patch(bob, "alice-desk", restart)).To(refused)
		vdi := stored("alice-desk")
		vdi.Annotations = map[string]string{"example.org/note": "x"}
		Expect(erin.Update(ctx, vdi)).To(refused)
		Expect(stored("alice-desk").Annotations).To(BeEmpty())
		Expect(patch(bob, "bob-desk", restart)).To(Succeed())
		Expect(patch(admin, "bob-desk", map[string]any{"metadata": map[string]any{"annotations": nil}})).To(Succeed())

		// As storage migration writes: nothing changed, server side apply or not.
		Expect(patch(erin, "alice-desk", map[string]any{})).To(Succeed())
		Expect(erin.Update(ctx, stored("alice-desk"))).To(Succeed())
		same := stored("alice-desk")
		apply := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{
			"name": same.Name, "namespace": ns, "uid": string(same.UID), "resourceVersion": same.ResourceVersion,
		}}}
		apply.SetGroupVersionKind(vdiv1alpha1.GroupVersion.WithKind("VdiInstance"))
		Expect(erin.Apply(ctx, client.ApplyConfigurationFromUnstructured(apply), client.FieldOwner("migrator"))).To(Succeed())
		Expect(stored("alice-desk").ResourceVersion).To(Equal(same.ResourceVersion))
	})

	It("lets an owner read their own desktop by name, and list or watch none", func() {
		forbidden := WithTransform(apierrors.IsForbidden, BeTrue())
		Expect(owner.Get(ctx, types.NamespacedName{Name: "alice-desk", Namespace: ns}, &vdiv1alpha1.VdiInstance{})).To(Succeed())
		Expect(owner.List(ctx, &vdiv1alpha1.VdiInstanceList{}, client.InNamespace(ns))).To(forbidden)
		_, err := owner.(client.WithWatch).Watch(ctx, &vdiv1alpha1.VdiInstanceList{}, client.InNamespace(ns))
		Expect(err).To(forbidden)
		// Not even their own: a watch by name asks for watch on it.
		_, err = owner.(client.WithWatch).Watch(ctx, &vdiv1alpha1.VdiInstanceList{}, client.InNamespace(ns),
			client.MatchingFields{"metadata.name": "alice-desk"})
		Expect(err).To(forbidden)

		Expect(owner.Get(ctx, types.NamespacedName{Name: "bob-desk", Namespace: ns}, &vdiv1alpha1.VdiInstance{})).To(forbidden)
		// Nor a pool's desktop, made for another of its users.
		bob := userClient("bob")
		Expect(bob.Get(ctx, types.NamespacedName{Name: "alice-pooled", Namespace: ns}, &vdiv1alpha1.VdiInstance{})).To(forbidden)
	})

	It("leaves admins free to change anything", func() {
		Expect(patch(admin, "alice-desk", spec(map[string]any{"image": "registry.example/desktop:2", "nestedSandboxes": true}))).To(Succeed())
		vdi := stored("alice-desk")
		Expect(vdi.Spec.Image).To(Equal("registry.example/desktop:2"))
		Expect(*vdi.Spec.NestedSandboxes).To(BeTrue())
	})
})
