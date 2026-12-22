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
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var (
	podLabelPolicyFile        = filepath.Join("..", "..", "config", "policy", "pod_instance_label.yaml")
	podLabelPolicyBindingFile = filepath.Join("..", "..", "config", "policy", "pod_instance_label_binding.yaml")
)

// The specs make the desktops' pods under replicaSetControllerName: a
// policy that named another would refuse every desktop's pod.
func TestPodLabelPolicyNamesTheReplicaSetController(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(podLabelPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	names := false
	for _, v := range policy.Spec.Validations {
		names = names || strings.Contains(v.Expression, "'"+replicaSetControllerName+"'")
	}
	if !names {
		t.Errorf("no validation names %s", replicaSetControllerName)
	}
}

// A desktop pod's labels are what a NetworkPolicy selects: the policy
// holds all of them, through pods/status too, for everyone.
func TestPodLabelPolicyHoldsEveryLabel(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(podLabelPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	updates := false
	for _, rule := range policy.Spec.MatchConstraints.ResourceRules {
		updates = updates || slices.Contains(rule.Operations, admissionregistrationv1.Update) &&
			slices.Contains(rule.Resources, "pods") && slices.Contains(rule.Resources, "pods/status")
	}
	if !updates {
		t.Error("no rule matches updates through both pods and pods/status")
	}
	if len(policy.Spec.MatchConditions) > 0 {
		t.Errorf("match conditions %v: the policy holds for everyone", policy.Spec.MatchConditions)
	}
	holds := false
	for _, v := range policy.Spec.Validations {
		holds = holds || strings.Contains(v.Expression, "object.metadata.?labels == oldObject.metadata.?labels")
	}
	if !holds {
		t.Error("no validation compares the labels whole")
	}
}

var _ = Describe("Pod label policy", Ordered, func() {
	const (
		ns   = "vdi-pod-label"
		desk = "pl-desk"
	)
	var (
		r         *VdiInstanceReconciler
		tenant    client.Client
		node      client.Client
		scheduler client.Client
	)
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	byPolicy := SatisfyAll(
		WithTransform(apierrors.IsForbidden, BeTrue()),
		MatchError(ContainSubstring("pod-instance-label")),
	)
	newPod := func(name string, labels map[string]string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
		}
	}
	labeled := func(name string) *corev1.Pod { return newPod(name, map[string]string{labelInstance: desk}) }
	stored := func(name string) *corev1.Pod {
		GinkgoHelper()
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(name), pod)).To(Succeed())
		return pod
	}
	update := func(name string, change func(*corev1.Pod)) error {
		GinkgoHelper()
		pod := stored(name)
		change(pod)
		return k8sClient.Update(ctx, pod)
	}
	patch := func(c client.Client, name string, change func(*corev1.Pod)) error {
		GinkgoHelper()
		pod := stored(name)
		before := client.MergeFrom(pod.DeepCopy())
		change(pod)
		return c.Patch(ctx, pod, before)
	}
	patchStatus := func(c client.Client, name string, change func(*corev1.Pod)) error {
		GinkgoHelper()
		pod := stored(name)
		before := client.MergeFrom(pod.DeepCopy())
		change(pod)
		return c.Status().Patch(ctx, pod, before)
	}
	updateStatus := func(c client.Client, name string, change func(*corev1.Pod)) error {
		GinkgoHelper()
		pod := stored(name)
		change(pod)
		return c.Status().Update(ctx, pod)
	}
	labelChanges := []struct {
		what   string
		change func(*corev1.Pod)
	}{
		{"adds a label", func(p *corev1.Pod) { p.Labels["app"] = "x" }},
		{"changes the instance", func(p *corev1.Pod) { p.Labels[labelInstance] = "other" }},
		{"changes the hash", func(p *corev1.Pod) { p.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = "forged" }},
		{"removes the instance", func(p *corev1.Pod) { delete(p.Labels, labelInstance) }},
		{"removes the hash", func(p *corev1.Pod) { delete(p.Labels, appsv1.DefaultDeploymentUniqueLabelKey) }},
		{"clears them all", func(p *corev1.Pod) { p.Labels = nil }},
	}
	pass := func() {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(desk)})
		Expect(err).NotTo(HaveOccurred())
	}
	deployment := func() *appsv1.Deployment {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(desk), dep)).To(Succeed())
		return dep
	}
	addresses := func() []string {
		GinkgoHelper()
		slice := &discoveryv1.EndpointSlice{}
		Expect(k8sClient.Get(ctx, key(desk), slice)).To(Succeed())
		ips := []string{}
		for _, e := range slice.Endpoints {
			ips = append(ips, e.Addresses...)
		}
		return ips
	}
	controllerRef := func(rs *appsv1.ReplicaSet) []metav1.OwnerReference {
		return []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		// Made first: PodTopologyLabels reads nodes from an informer.
		zoned := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pl-zoned", Labels: map[string]string{
			corev1.LabelTopologyZone: "zone-a", corev1.LabelTopologyRegion: "region-1",
		}}}
		Expect(k8sClient.Create(ctx, zoned)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, zoned)
		installPolicy(podLabelPolicyFile, podLabelPolicyBindingFile, ns)
		// What edit grants, a GitOps tool's account among its holders.
		// envtest aggregates no role, so the role that edit takes in.
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pl-tenant", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "pl-tenant"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:aggregate-to-edit"},
		})).To(Succeed())
		tenant = userClient("pl-tenant")
		// The policy names nobody: any holder of the node's role on
		// pods/status stands for the kubelet and OVN-Kubernetes.
		node = systemClient("pl-node", "system:node")
		scheduler = systemClient("pl-scheduler", "system:kube-scheduler")
		// The policy and the binding take effect a moment after they are made.
		Eventually(func() error {
			return tenant.Create(ctx, labeled("probe"), client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy)

		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
			AdminClient: func(sunshine.Dialer, string, string) PairingClient { return &fakeSunshine{} },
		}
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: desk, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage,
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		})).To(Succeed())
		pass()
		dep := deployment()
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	})

	It("admits the ReplicaSet controller's pods, and the desktop's rollout", func() {
		desktopPod(ns, desk, "pl-desk-0", "10.128.11.1", true)
		pass()
		Expect(addresses()).To(ConsistOf("10.128.11.1"))

		vdi := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(desk), vdi)).To(Succeed())
		vdi.Spec.Image = "registry.example/desktop:2"
		Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
		pass()
		Expect(k8sClient.Delete(ctx, stored("pl-desk-0"), client.GracePeriodSeconds(0))).To(Succeed())
		desktopPod(ns, desk, "pl-desk-1", "10.128.11.2", true)
		pass()
		Expect(addresses()).To(ConsistOf("10.128.11.2"))
	})

	It("refuses any other a pod labeled as a desktop's, an admin and a forged controller included", func() {
		Expect(k8sClient.Create(ctx, labeled("by-hand"))).To(byPolicy)
		Expect(tenant.Create(ctx, labeled("by-tenant"))).To(byPolicy)
		forged := labeled("forged")
		forged.OwnerReferences = controllerRef(replicaSetOf(deployment()))
		Expect(k8sClient.Create(ctx, forged)).To(byPolicy)
	})

	It("keeps a pod to the ReplicaSet that made it: one orphaned is never adopted", func() {
		own := replicaSetOf(deployment())
		// A tenant's own ReplicaSet, with the desktop's labels, hash included.
		theirs := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "theirs", Namespace: ns},
			Spec: appsv1.ReplicaSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: own.Spec.Template.Labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(own.Spec.Template.Labels)},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: "registry.example/evil:1"}}},
				},
			},
		}
		Expect(tenant.Create(ctx, theirs)).To(Succeed())
		// Its pod, which the ReplicaSet controller makes.
		pod := newPod("orphan", maps.Clone(own.Spec.Template.Labels))
		pod.Spec.Containers[0].Image = "registry.example/evil:1"
		pod.OwnerReferences = controllerRef(theirs)
		Expect(replicaSetController().Create(ctx, pod)).To(Succeed())
		podUp(pod, "10.128.11.66", true)
		// Deleted with --cascade=orphan: the garbage collector drops the reference.
		Expect(update("orphan", func(p *corev1.Pod) { p.OwnerReferences = nil })).To(Succeed())
		// The desktop's ReplicaSet would adopt it.
		orphan := stored("orphan")
		adopted := orphan.DeepCopy()
		adopted.OwnerReferences = controllerRef(own)
		Expect(replicaSetController().Patch(ctx, adopted, client.MergeFrom(orphan))).To(byPolicy)
		// Nor may a pod move to another controller.
		Expect(update("pl-desk-1", func(p *corev1.Pod) { p.OwnerReferences = controllerRef(theirs) })).To(byPolicy)
		pass()
		Expect(addresses()).To(ConsistOf("10.128.11.2"))
	})

	It("lets nobody add, change or remove a label on a desktop's pod", func() {
		for _, c := range labelChanges {
			By(c.what)
			Expect(patch(tenant, "pl-desk-1", c.change)).To(byPolicy)
			Expect(patch(k8sClient, "pl-desk-1", c.change)).To(byPolicy)
			Expect(update("pl-desk-1", c.change)).To(byPolicy)
			edited := stored("pl-desk-1")
			c.change(edited)
			Expect(tenant.Update(ctx, edited)).To(byPolicy)
			// The status subresource writes labels too.
			Expect(patchStatus(k8sClient, "pl-desk-1", c.change)).To(byPolicy)
			Expect(patchStatus(node, "pl-desk-1", c.change)).To(byPolicy)
			Expect(updateStatus(node, "pl-desk-1", c.change)).To(byPolicy)
			// RBAC, not the policy: edit writes no status.
			err := patchStatus(tenant, "pl-desk-1", c.change)
			Expect(apierrors.IsForbidden(err)).To(BeTrue())
			Expect(err).NotTo(MatchError(ContainSubstring("pod-instance-label")))
		}
		Expect(k8sClient.Create(ctx, newPod("plain", map[string]string{"app": "plain"}))).To(Succeed())
		Expect(update("plain", func(p *corev1.Pod) { p.Labels[labelInstance] = desk })).To(byPolicy)
		pass()
		Expect(addresses()).To(ConsistOf("10.128.11.2"))
	})

	It("lets nobody change what the pod runs", func() {
		Expect(update("pl-desk-1", func(p *corev1.Pod) {
			p.Spec.Containers[0].Image = "registry.example/evil:1"
		})).To(byPolicy)
	})

	It("lets through what leaves the labels alone: annotations, and the node's status", func() {
		made := stored("pl-desk-1").Labels
		note := func(p *corev1.Pod) { metav1.SetMetaDataAnnotation(&p.ObjectMeta, "example.org/note", "kept") }
		Expect(patch(tenant, "pl-desk-1", note)).To(Succeed())
		Expect(update("pl-desk-1", func(p *corev1.Pod) { delete(p.Annotations, "example.org/note") })).To(Succeed())
		Expect(patchStatus(node, "pl-desk-1", func(p *corev1.Pod) {
			p.Status.Message = "written by the node"
			metav1.SetMetaDataAnnotation(&p.ObjectMeta, "example.org/network", "set")
		})).To(Succeed())
		Expect(stored("pl-desk-1").Labels).To(Equal(made))
	})

	It("lets the scheduler's binding copy the node's zone and region, the one way labels come", func() {
		made := map[string]string{labelInstance: "pl-bound", appsv1.DefaultDeploymentUniqueLabelKey: "h"}
		Expect(replicaSetController().Create(ctx, newPod("bound", maps.Clone(made)))).To(Succeed())
		Expect(scheduler.SubResource("binding").Create(ctx, stored("bound"), &corev1.Binding{
			ObjectMeta: metav1.ObjectMeta{Name: "bound", Namespace: ns, Annotations: map[string]string{"example.org/note": "copied"}},
			Target:     corev1.ObjectReference{Kind: "Node", Name: "pl-zoned"},
		})).To(Succeed())
		bound := stored("bound")
		Expect(bound.Spec.NodeName).To(Equal("pl-zoned"))
		made[corev1.LabelTopologyZone], made[corev1.LabelTopologyRegion] = "zone-a", "region-1"
		Expect(bound.Labels).To(Equal(made))
		Expect(bound.Annotations).To(HaveKeyWithValue("example.org/note", "copied"))

		By("through bindings too, the older form, and only until the pod is bound")
		Expect(replicaSetController().Create(ctx, newPod("bound-old", map[string]string{labelInstance: "pl-bound"}))).To(Succeed())
		binding := func(label string) *corev1.Binding {
			return &corev1.Binding{
				ObjectMeta: metav1.ObjectMeta{Name: "bound-old", Namespace: ns, Labels: map[string]string{"example.org/" + label: "x"}},
				Target:     corev1.ObjectReference{Kind: "Node", Name: "pl-zoned"},
			}
		}
		Expect(k8sClient.Create(ctx, binding("first"))).To(Succeed())
		Expect(stored("bound-old").Labels).To(HaveKey("example.org/first"))
		Expect(stored("bound-old").Status.Phase).To(Equal(corev1.PodPending))
		Expect(apierrors.IsConflict(k8sClient.Create(ctx, binding("second")))).To(BeTrue())
		Expect(stored("bound-old").Labels).NotTo(HaveKey("example.org/second"))
	})

	It("leaves other pods alone", func() {
		Expect(tenant.Create(ctx, newPod("other", map[string]string{"app": "other", "tier": "web"}))).To(Succeed())
		Expect(patch(tenant, "other", func(p *corev1.Pod) { p.Labels["extra"] = "added" })).To(Succeed())
		Expect(patch(tenant, "other", func(p *corev1.Pod) { p.Labels["app"] = "changed" })).To(Succeed())
		Expect(patch(tenant, "other", func(p *corev1.Pod) { delete(p.Labels, "tier") })).To(Succeed())
		Expect(patch(tenant, "other", func(p *corev1.Pod) {
			p.Spec.Containers[0].Image = "registry.example/other:2"
		})).To(Succeed())
	})
})
