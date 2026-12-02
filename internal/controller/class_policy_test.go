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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

var (
	classPolicyFile        = filepath.Join("..", "..", "config", "policy", "vdiclass_use.yaml")
	classPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "vdiclass_use_binding.yaml")
	classUserRoleFile      = filepath.Join("..", "..", "config", "rbac", "vdiclass_user_role.yaml")
	classEditorRoleFile    = filepath.Join("..", "..", "config", "rbac", "vdiclass_editor_role.yaml")

	// The spec fields a desktop or a class sets without being asked
	// anything beyond what RBAC asks of its writer: the pod's SCC and the
	// namespace's quota hold them. Every other field decides isolation,
	// and the policy asks create on classes for it.
	classFree = map[string]bool{
		"image": true, "imagePullPolicy": true, "imagePullSecrets": true, "resources": true,
		"home": true, "idleTimeout": true, "expose": true, "stream": true,
		// Asked by the policy's use check, and by the owner grants policy.
		"className": true, "owner": true,
		// The owner fields policy keeps it to admins; claims hold it for owners.
		"running": true,
	}
	policySpecField = regexp.MustCompile(`object\.spec\.\?(\w+)`)
	// A check in the object's namespace, of the class it names.
	classUseCheck = regexp.MustCompile(
		`authorizer\.group\('([^']*)'\)\.resource\('([^']*)'\)\.namespace\(request\.namespace\)\s*\.name\(variables\.className\)\.check\('(\w+)'\)`)
)

func installClassPolicy(namespaces ...string) {
	installPolicy(classPolicyFile, classPolicyBindingFile, namespaces...)
}

func classPolicy(t *testing.T) *admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(classPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	return policy
}

// A field a class or a desktop gains decides isolation until listed free:
// this fails until the policy asks for it, or classFree names it.
func TestClassPolicyNamesEveryIsolationField(t *testing.T) {
	policy := classPolicy(t)
	isolation := map[string]bool{}
	for _, v := range policy.Spec.Variables {
		if v.Name != "sandboxes" && v.Name != "placed" {
			continue
		}
		for _, m := range policySpecField.FindAllStringSubmatch(v.Expression, -1) {
			isolation[m[1]] = true
		}
		// Whole: a field Placement gains is asked with the rest.
		if v.Name == "placed" && (!strings.Contains(v.Expression, "object.spec.?placement != oldObject.spec.?placement") ||
			strings.Contains(v.Expression, ".?placement.?")) {
			t.Errorf("placed does not compare spec.placement whole: %q", v.Expression)
		}
	}
	for _, spec := range []reflect.Type{reflect.TypeFor[vdiv1alpha1.VdiClassSpec](), reflect.TypeFor[vdiv1alpha1.VdiInstanceSpec]()} {
		for i := range spec.NumField() {
			name, _, _ := strings.Cut(spec.Field(i).Tag.Get("json"), ",")
			switch {
			case isolation[name] && classFree[name]:
				t.Errorf("%s.%s is free, yet the policy asks for it", spec.Name(), name)
			case !isolation[name] && !classFree[name]:
				t.Errorf("%s.%s is neither asked for by the policy nor listed free", spec.Name(), name)
			}
		}
	}
	if !isolation["nestedSandboxes"] || !isolation["placement"] {
		t.Errorf("the policy asks for %v, want nestedSandboxes and placement", isolation)
	}
}

// What the policy asks is what the shipped roles grant: use on a class
// by the user role, create on classes by the editor role.
func TestClassPolicyAsksWhatTheRolesGrant(t *testing.T) {
	policy := classPolicy(t)
	var used, created []string
	for _, v := range policy.Spec.Validations {
		for _, m := range classUseCheck.FindAllStringSubmatch(v.Expression, -1) {
			used = append(used, m[1]+"/"+m[2]+"/"+m[3])
		}
	}
	for _, v := range policy.Spec.Variables {
		for _, m := range doorPolicyRead.FindAllStringSubmatch(v.Expression, -1) {
			created = append(created, m[1]+"/"+m[2]+"/"+m[3])
		}
	}
	grants := func(file string) []string {
		role := &rbacv1.ClusterRole{}
		if err := readManifest(file, role); err != nil {
			t.Fatal(err)
		}
		var granted []string
		for _, rule := range role.Rules {
			if len(rule.ResourceNames)+len(rule.NonResourceURLs) > 0 {
				t.Errorf("%s names resources: %+v", file, rule)
			}
			for _, g := range rule.APIGroups {
				for _, r := range rule.Resources {
					for _, v := range rule.Verbs {
						granted = append(granted, g+"/"+r+"/"+v)
					}
				}
			}
		}
		return granted
	}
	if want := grants(classUserRoleFile); !slices.Equal(used, want) {
		t.Errorf("the policy asks %v of the class named; the user role grants %v", used, want)
	}
	if editor := grants(classEditorRoleFile); len(created) != 1 || !slices.Contains(editor, created[0]) {
		t.Errorf("the policy asks %v cluster wide; the editor role grants %v", created, editor)
	}
}

var _ = Describe("Class use policy", Ordered, func() {
	const (
		ns   = "vdi-class-use"
		kata = "cu-kata"
		gpu  = "cu-gpu"
	)
	group := vdiv1alpha1.GroupVersion.Group
	writes := rbacv1.PolicyRule{
		APIGroups: []string{group}, Resources: []string{"vdiinstances", "vdipools"},
		Verbs: []string{"get", "create", "update", "patch"},
	}
	useOf := func(classes ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{"vdiclasses"}, ResourceNames: classes, Verbs: []string{"use"}}
	}
	subject := func(name string) []rbacv1.Subject {
		return []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}}
	}
	// writer edits pools and desktops in ns with these rules too.
	writer := func(name string, rules ...rbacv1.PolicyRule) client.Client {
		GinkgoHelper()
		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: append(rules, writes)}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Subjects: subject(name),
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		})).To(Succeed())
		return userClient(name)
	}
	// shipped binds a role from config/rbac to name, in ns or, with no
	// namespace, cluster wide.
	shipped := func(file, name, namespace string) {
		GinkgoHelper()
		role := &rbacv1.ClusterRole{}
		Expect(readManifest(file, role)).To(Succeed())
		role.Name = "shipped-" + name
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, role)
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name}
		if namespace != "" {
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: namespace}, Subjects: subject(name), RoleRef: ref,
			})).To(Succeed())
			return
		}
		binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name}, Subjects: subject(name), RoleRef: ref}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, binding)
	}
	pool := func(name, class string) *vdiv1alpha1.VdiPool {
		return &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: class, Seats: 1},
		}
	}
	desk := func(name, class string) *vdiv1alpha1.VdiInstance {
		return &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{ClassName: class},
		}
	}
	sandboxed := func(vdi *vdiv1alpha1.VdiInstance) *vdiv1alpha1.VdiInstance {
		vdi.Spec.NestedSandboxes = ptr.To(true)
		return vdi
	}
	placed := func(vdi *vdiv1alpha1.VdiInstance) *vdiv1alpha1.VdiInstance {
		vdi.Spec.Placement = &vdiv1alpha1.Placement{NodeSelector: map[string]string{"gpu": "true"}}
		return vdi
	}
	patch := func(c client.Client, obj client.Object, body map[string]any) error {
		data, err := json.Marshal(body)
		Expect(err).NotTo(HaveOccurred())
		return c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, data))
	}
	spec := func(fields map[string]any) map[string]any { return map[string]any{"spec": fields} }
	byPolicy := func(message string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring(message)),
		)
	}
	notUse := func(class string) OmegaMatcher {
		return byPolicy("you may not use VdiClass " + class + " in namespace " + ns)
	}
	var plain, kataWriter, everyClass, localCreator, classAdmin, manager client.Client

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		for _, name := range []string{kata, gpu} {
			c := &vdiv1alpha1.VdiClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: vdiv1alpha1.VdiClassSpec{Image: testImage}}
			Expect(k8sClient.Create(ctx, c)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, c)
		}
		installClassPolicy(ns)
		installPoolFieldsPolicy(ns)

		plain = writer("cu-plain")
		kataWriter = writer("cu-kata-writer", useOf(kata))
		everyClass = writer("cu-every-class")
		shipped(classUserRoleFile, "cu-every-class", ns)
		// create on classes, in the namespace alone: no class is made so.
		localCreator = writer("cu-local-creator", useOf(kata),
			rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{"vdiclasses"}, Verbs: []string{"create"}})
		classAdmin = writer("cu-class-admin", useOf(kata))
		shipped(classEditorRoleFile, "cu-class-admin", "")
		manager = managerClient("cu-manager")

		// The policy takes effect a moment after it is made.
		Eventually(func() error {
			return plain.Create(ctx, pool("probe", gpu), client.DryRunAll)
		}, "20s", "200ms").Should(notUse(gpu))
	})

	It("asks use on the class named, by name, in the namespace", func() {
		Expect(plain.Create(ctx, pool("plain", kata))).To(notUse(kata))
		Expect(plain.Create(ctx, desk("plain", kata))).To(notUse(kata))
		// No class, nothing to use.
		Expect(plain.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "plain-image", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage},
		})).To(Succeed())

		Expect(kataWriter.Create(ctx, pool("kata", kata))).To(Succeed())
		Expect(kataWriter.Create(ctx, desk("kata", kata))).To(Succeed())
		Expect(kataWriter.Create(ctx, pool("gpu", gpu))).To(notUse(gpu))
		Expect(kataWriter.Create(ctx, desk("gpu", gpu))).To(notUse(gpu))

		// The shipped role, bound in the namespace: every class there.
		Expect(everyClass.Create(ctx, pool("every-gpu", gpu))).To(Succeed())
		Expect(everyClass.Create(ctx, desk("every-gpu", gpu))).To(Succeed())
	})

	It("asks again only when the class changes", func() {
		Expect(k8sClient.Create(ctx, pool("admin-gpu", gpu))).To(Succeed())
		Expect(k8sClient.Create(ctx, desk("admin-gpu", gpu))).To(Succeed())
		// What an admin made keeps running, and its writers edit the rest.
		Expect(patch(kataWriter, pool("admin-gpu", ""), spec(map[string]any{"seats": 2}))).To(Succeed())
		Expect(patch(kataWriter, desk("admin-gpu", ""), spec(map[string]any{"image": testImage}))).To(Succeed())
		// A class they may use replaces it; one they may not, never.
		Expect(patch(kataWriter, desk("admin-gpu", ""), spec(map[string]any{"className": kata}))).To(Succeed())
		Expect(patch(kataWriter, desk("admin-gpu", ""), spec(map[string]any{"className": gpu}))).To(notUse(gpu))
		Expect(patch(kataWriter, pool("kata", ""), spec(map[string]any{"className": gpu}))).To(notUse(gpu))
	})

	It("asks what writing a class takes, cluster wide, of isolation on the desktop", func() {
		sandboxes := byPolicy("only who may create VdiClasses may set spec.nestedSandboxes on a desktop")
		placement := byPolicy("only who may create VdiClasses may set spec.placement on a desktop")
		Expect(kataWriter.Create(ctx, sandboxed(desk("sandboxed", kata)))).To(sandboxes)
		Expect(kataWriter.Create(ctx, placed(desk("placed", kata)))).To(placement)
		Expect(kataWriter.Create(ctx, sandboxed(desk("sandboxed", kata)), client.DryRunAll)).To(sandboxes)
		Expect(localCreator.Create(ctx, sandboxed(desk("sandboxed", kata)))).To(sandboxes)
		Expect(localCreator.Create(ctx, placed(desk("placed", kata)))).To(placement)
		Expect(classAdmin.Create(ctx, sandboxed(desk("sandboxed", kata)))).To(Succeed())
		Expect(classAdmin.Create(ctx, placed(desk("placed", kata)))).To(Succeed())

		// Kept, tightened or removed, nothing is asked; changed, it is.
		Expect(patch(kataWriter, desk("sandboxed", ""), spec(map[string]any{"image": testImage}))).To(Succeed())
		Expect(patch(kataWriter, desk("placed", ""), spec(map[string]any{"image": testImage}))).To(Succeed())
		Expect(patch(kataWriter, desk("placed", ""), spec(map[string]any{
			"placement": map[string]any{"nodeSelector": map[string]any{"gpu": "other"}},
		}))).To(placement)
		Expect(patch(kataWriter, desk("placed", ""), spec(map[string]any{"placement": nil}))).To(Succeed())
		Expect(patch(kataWriter, desk("sandboxed", ""), spec(map[string]any{"nestedSandboxes": false}))).To(Succeed())
		Expect(patch(kataWriter, desk("sandboxed", ""), spec(map[string]any{"nestedSandboxes": true}))).To(sandboxes)
	})

	It("lets the manager write a pool's desktops, and nobody else pass for it", func() {
		pooled := func(name string) *vdiv1alpha1.VdiInstance {
			vdi := placed(sandboxed(desk(name, gpu)))
			vdi.Labels = map[string]string{labelPool: "design"}
			vdi.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiPool", Name: "design",
				UID: "0b2f8a4e-6f0b-4a53-9e0c-0d3a6b7c8d9e", Controller: ptr.To(true),
			}}
			return vdi
		}
		Expect(manager.Create(ctx, pooled("design-1"))).To(Succeed())
		Expect(patch(manager, desk("design-1", ""), spec(map[string]any{"className": kata}))).To(Succeed())
		// The pool fields policy refuses the pool's marks to whoever else.
		Expect(kataWriter.Create(ctx, pooled("design-2"))).To(byPolicy("only the pool's manager"))
	})
})
