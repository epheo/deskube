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
	"errors"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

func TestFirstGroup(t *testing.T) {
	for groups, want := range map[string]int64{
		"1000680000/10000":                  1000680000,
		"1000680000-1000689999":             1000680000,
		"1000680000/10000,1000700000/10000": 1000680000,
		"1000680000-1000689999, 5000/10":    1000680000,
		" 1000680000/10000 ":                1000680000,
		"5000/1":                            5000,
		"0/1":                               0,
		"4294967295/1":                      4294967295,
		"7-7":                               7,
	} {
		got, err := firstGroup(groups)
		if err != nil || got != want {
			t.Errorf("firstGroup(%q) = %d, %v; want %d", groups, got, err, want)
		}
	}
	for _, groups := range []string{
		"",
		"abc",
		"1000680000",
		"1000680000/",
		"/10000",
		"1000680000-",
		"1000680000/0",
		"1000680000-1000",
		"1000680000/10000,",
		"1000680000/10000,abc",
		"1000680000/10000;1000700000/10000",
		"1000/10/5",
		"1000-2000-3000",
		"-5/10",
		"+5/10",
		"0x10/10",
		"4294967296/1",
		"4294967295/2",
		"1000 680000/10000",
	} {
		if got, err := firstGroup(groups); err == nil {
			t.Errorf("firstGroup(%q) = %d, want an error", groups, got)
		}
	}
}

// As OpenShift's SCC admission takes them: supplemental groups first, the
// uid range without them, and one present but empty fails.
func TestNamespaceGroups(t *testing.T) {
	for _, c := range []struct {
		annotations map[string]string
		key, groups string
		found       bool
	}{
		{nil, "", "", false},
		{map[string]string{"openshift.io/sa.scc.mcs": "s0:c1,c0"}, "", "", false},
		{map[string]string{annotationUIDRange: "1000690000/10000"}, annotationUIDRange, "1000690000/10000", true},
		{
			map[string]string{annotationUIDRange: "1000690000/10000", annotationSupplementalGroups: "1000700000/10000"},
			annotationSupplementalGroups, "1000700000/10000", true,
		},
		{
			map[string]string{annotationUIDRange: "1000690000/10000", annotationSupplementalGroups: ""},
			annotationSupplementalGroups, "", true,
		},
	} {
		key, groups, found := namespaceGroups(c.annotations)
		if key != c.key || groups != c.groups || found != c.found {
			t.Errorf("namespaceGroups(%v) = %q, %q, %v", c.annotations, key, groups, found)
		}
	}
}

func TestGroupsMoved(t *testing.T) {
	ns := func(annotations, labels map[string]string) *metav1.PartialObjectMetadata {
		return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
			Name: "team", Annotations: annotations, Labels: labels,
		}}
	}
	groups := map[string]string{annotationSupplementalGroups: "1000680000/10000"}
	for _, c := range []struct {
		name     string
		old, cur *metav1.PartialObjectMetadata
		want     bool
	}{
		{"unchanged", ns(groups, nil), ns(groups, map[string]string{"team": "a"}), false},
		{"another annotation", ns(groups, nil), ns(map[string]string{
			annotationSupplementalGroups: "1000680000/10000", "openshift.io/description": "x",
		}, nil), false},
		{"groups set", ns(nil, nil), ns(groups, nil), true},
		{"groups moved", ns(groups, nil), ns(map[string]string{annotationSupplementalGroups: "1000700000/10000"}, nil), true},
		{"groups removed", ns(groups, nil), ns(nil, nil), true},
		{"uid range alone", ns(nil, nil), ns(map[string]string{annotationUIDRange: "1000690000/10000"}, nil), true},
	} {
		if got := groupsMoved.Update(event.UpdateEvent{ObjectOld: c.old, ObjectNew: c.cur}); got != c.want {
			t.Errorf("%s: groupsMoved = %v, want %v", c.name, got, c.want)
		}
	}
	if groupsMoved.Create(event.CreateEvent{Object: ns(groups, nil)}) {
		t.Error("a namespace's creation wakes desktops: none are in it yet, and each wakes at start")
	}
}

func TestKeepNamespaceGroups(t *testing.T) {
	in := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name:   "team",
		Labels: map[string]string{"team": "a"},
		Annotations: map[string]string{
			annotationSupplementalGroups: "1000680000/10000", annotationUIDRange: "1000680000/10000",
			"openshift.io/description": "x",
		},
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
	}}
	out, err := keepNamespaceGroups(in)
	if err != nil {
		t.Fatal(err)
	}
	got := out.(*metav1.PartialObjectMetadata)
	if len(got.Annotations) != 2 || got.Annotations[annotationSupplementalGroups] != "1000680000/10000" ||
		got.Annotations[annotationUIDRange] != "1000680000/10000" {
		t.Errorf("annotations kept: %v", got.Annotations)
	}
	if got.ManagedFields != nil || got.Name != "team" {
		t.Errorf("kept managed fields, or lost the name: %+v", got.ObjectMeta)
	}
	if len(got.Labels) != 1 || got.Labels["team"] != "a" {
		t.Errorf("labels kept: %v", got.Labels)
	}
}

var _ = Describe("A desktop's fsGroup", Ordered, func() {
	const (
		// As OpenShift allocates a project.
		scc = "vdi-group-scc"
		// As OpenShift's default namespace or a plain Kubernetes one.
		plain   = "vdi-group-plain"
		uidOnly = "vdi-group-uid"
		bad     = "vdi-group-bad"
		moved   = "vdi-group-moved"
		stopped = "vdi-group-stop"
	)
	var (
		r     *VdiInstanceReconciler
		probe *sunshine.ServerInfo
	)

	key := func(ns, name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	pass := func(ns, name string) error {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(ns, name)})
		return err
	}
	desktop := func(ns, name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(ns, name), d)).To(Succeed())
		return d
	}
	deployment := func(ns, name string) *appsv1.Deployment {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(ns, name), dep)).To(Succeed())
		return dep
	}
	podSecurity := func(ns, name string) *corev1.PodSecurityContext {
		GinkgoHelper()
		return deployment(ns, name).Spec.Template.Spec.SecurityContext
	}
	// No node port window: other specs count on the first ones.
	declare := func(ns, name string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage,
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		})).To(Succeed())
	}
	namespace := func(name string, annotations map[string]string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
		})).To(Succeed())
	}
	annotate := func(name, groups string) {
		GinkgoHelper()
		ns := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, ns)).To(Succeed())
		ns.Annotations[annotationSupplementalGroups] = groups
		Expect(k8sClient.Update(ctx, ns)).To(Succeed())
	}
	groupsCondition := func(ns, name string) {
		GinkgoHelper()
		vdi := desktop(ns, name)
		cond := meta.FindStatusCondition(vdi.Status.Conditions, ConditionPodReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonNamespaceGroups))
		Expect(cond.Message).To(ContainSubstring(annotationSupplementalGroups))
		Expect(cond.Message).To(ContainSubstring("namespace " + ns))
		Expect(meta.IsStatusConditionTrue(vdi.Status.Conditions, ConditionReady)).To(BeFalse())
	}

	BeforeAll(func() {
		groups := func(s string) map[string]string {
			return map[string]string{annotationSupplementalGroups: s, annotationUIDRange: s}
		}
		namespace(scc, groups("1000680000/10000"))
		namespace(plain, nil)
		namespace(uidOnly, map[string]string{annotationUIDRange: "1000690000/10000"})
		namespace(bad, map[string]string{annotationSupplementalGroups: "1000700000/ten", annotationUIDRange: "1000700000/10000"})
		namespace(moved, groups("1000710000/10000"))
		namespace(stopped, groups("1000730000/10000"))
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				if probe == nil {
					return nil, errors.New("connection refused")
				}
				return probe, nil
			},
		}
	})

	It("is the first of the namespace's groups, the one restricted-v2 assigns", func() {
		declare(scc, "g-scc")
		Expect(pass(scc, "g-scc")).To(Succeed())
		psc := podSecurity(scc, "g-scc")
		Expect(psc.FSGroup).To(Equal(ptr.To(int64(1000680000))))
		Expect(psc.FSGroupChangePolicy).To(Equal(ptr.To(corev1.FSGroupChangeOnRootMismatch)))
		// The SCC's own UID: one set here would be refused.
		Expect(psc.RunAsUser).To(BeNil())
		Expect(psc.RunAsGroup).To(BeNil())
		Expect(*psc.RunAsNonRoot).To(BeTrue())

		before := deployment(scc, "g-scc").ResourceVersion
		Expect(pass(scc, "g-scc")).To(Succeed())
		Expect(deployment(scc, "g-scc").ResourceVersion).To(Equal(before))
	})

	It("is the image's group where the namespace has none", func() {
		declare(plain, "g-plain")
		Expect(pass(plain, "g-plain")).To(Succeed())
		psc := podSecurity(plain, "g-plain")
		Expect(psc.FSGroup).To(Equal(ptr.To(desktopUID)))
		Expect(psc.FSGroupChangePolicy).To(Equal(ptr.To(corev1.FSGroupChangeOnRootMismatch)))
		Expect(psc.RunAsUser).To(BeNil())
		Expect(psc.RunAsGroup).To(BeNil())
	})

	It("is the first of the uid range where the namespace has no supplemental groups", func() {
		declare(uidOnly, "g-uid")
		Expect(pass(uidOnly, "g-uid")).To(Succeed())
		Expect(podSecurity(uidOnly, "g-uid").FSGroup).To(Equal(ptr.To(int64(1000690000))))
	})

	It("stays 1000 on a sandbox desktop, whatever the namespace", func() {
		// The Security Profiles Operator another spec installs would hold the pod.
		r.SandboxSeccompProfile = "profiles/sandbox.json"
		DeferCleanup(func() { r.SandboxSeccompProfile = "" })
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "g-sandbox", Namespace: bad},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, NestedSandboxes: ptr.To(true),
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		})).To(Succeed())
		Expect(pass(bad, "g-sandbox")).To(Succeed())
		psc := podSecurity(bad, "g-sandbox")
		Expect(psc.RunAsUser).To(Equal(ptr.To(desktopUID)))
		Expect(psc.RunAsGroup).To(Equal(ptr.To(desktopUID)))
		Expect(psc.FSGroup).To(Equal(ptr.To(desktopUID)))
		Expect(psc.FSGroupChangePolicy).To(Equal(ptr.To(corev1.FSGroupChangeOnRootMismatch)))
	})

	It("makes no pod in a namespace whose groups do not parse, and says why", func() {
		declare(bad, "g-bad")
		err := pass(bad, "g-bad")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`"1000700000/ten"`))
		groupsCondition(bad, "g-bad")
		Expect(desktop(bad, "g-bad").Status.Phase).To(Equal(vdiv1alpha1.PhaseFailed))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(bad, "g-bad"), &appsv1.Deployment{}))).To(BeTrue())
	})

	It("leaves a running desktop's pod as it is while its namespace's groups do not parse", func() {
		declare(moved, "g-moved")
		Expect(pass(moved, "g-moved")).To(Succeed())
		Expect(podSecurity(moved, "g-moved").FSGroup).To(Equal(ptr.To(int64(1000710000))))
		before := deployment(moved, "g-moved").ResourceVersion

		annotate(moved, "1000710000/10000,")
		Expect(pass(moved, "g-moved")).NotTo(Succeed())
		groupsCondition(moved, "g-moved")
		Expect(deployment(moved, "g-moved").ResourceVersion).To(Equal(before))

		// A namespace's groups wake its desktops: the next pass takes the new group.
		Expect(r.desktopsOfNamespace(ctx, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: moved}})).
			To(ConsistOf(ctrl.Request{NamespacedName: key(moved, "g-moved")}))
		annotate(moved, "1000720000-1000729999")
		Expect(pass(moved, "g-moved")).To(Succeed())
		Expect(podSecurity(moved, "g-moved").FSGroup).To(Equal(ptr.To(int64(1000720000))))
		cond := meta.FindStatusCondition(desktop(moved, "g-moved").Status.Conditions, ConditionPodReady)
		Expect(cond.Reason).NotTo(Equal(reasonNamespaceGroups))
	})

	It("stops a desktop while its namespace's groups do not parse, and starts none", func() {
		declare(stopped, "g-stop")
		Expect(pass(stopped, "g-stop")).To(Succeed())
		running := deployment(stopped, "g-stop")
		Expect(*running.Spec.Replicas).To(Equal(int32(1)))
		annotate(stopped, "1000730000/")
		Expect(pass(stopped, "g-stop")).NotTo(Succeed())

		running = deployment(stopped, "g-stop")
		vdi := desktop(stopped, "g-stop")
		vdi.Spec.Running = ptr.To(false)
		Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
		Expect(pass(stopped, "g-stop")).NotTo(Succeed())
		groupsCondition(stopped, "g-stop")
		stop := deployment(stopped, "g-stop")
		Expect(*stop.Spec.Replicas).To(Equal(int32(0)))
		// The replicas alone: no template the namespace's groups cannot make.
		Expect(stop.Spec.Template).To(Equal(running.Spec.Template))
		Expect(stop.Labels).To(Equal(running.Labels))
		Expect(stop.OwnerReferences).To(Equal(running.OwnerReferences))
		before := stop.ResourceVersion
		Expect(pass(stopped, "g-stop")).NotTo(Succeed())
		Expect(deployment(stopped, "g-stop").ResourceVersion).To(Equal(before))

		vdi = desktop(stopped, "g-stop")
		vdi.Spec.Running = ptr.To(true)
		Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
		Expect(pass(stopped, "g-stop")).NotTo(Succeed())
		groupsCondition(stopped, "g-stop")
		Expect(deployment(stopped, "g-stop").ResourceVersion).To(Equal(before))

		annotate(stopped, "1000730000/10000")
		Expect(pass(stopped, "g-stop")).To(Succeed())
		Expect(*deployment(stopped, "g-stop").Spec.Replicas).To(Equal(int32(1)))
	})

	It("gives a desktop an older manager made the group once its session ends", func() {
		declare(scc, "g-old")
		Expect(pass(scc, "g-old")).To(Succeed())
		// The template an older manager wrote: the SCC alone gave a group.
		dep := deployment(scc, "g-old")
		dep.Spec.Template.Spec.SecurityContext.FSGroup = nil
		dep.Spec.Template.Spec.SecurityContext.FSGroupChangePolicy = nil
		Expect(k8sClient.Update(ctx, dep)).To(Succeed())
		desktopPod(scc, "g-old", "g-old-0", "10.128.0.31", true)
		dep = deployment(scc, "g-old")
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

		probe = &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_BUSY"}
		Expect(pass(scc, "g-old")).To(Succeed())
		Expect(podSecurity(scc, "g-old").FSGroup).To(BeNil())
		pending := meta.FindStatusCondition(desktop(scc, "g-old").Status.Conditions, ConditionUpdatePending)
		Expect(pending.Status).To(Equal(metav1.ConditionTrue))
		Expect(pending.Message).To(Equal("waiting for the session to end: securityContext"))

		// One pass sees the session end, the next changes the pod.
		probe = &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}
		Expect(pass(scc, "g-old")).To(Succeed())
		Expect(pass(scc, "g-old")).To(Succeed())
		psc := podSecurity(scc, "g-old")
		Expect(psc.FSGroup).To(Equal(ptr.To(int64(1000680000))))
		Expect(psc.FSGroupChangePolicy).To(Equal(ptr.To(corev1.FSGroupChangeOnRootMismatch)))
	})
})
