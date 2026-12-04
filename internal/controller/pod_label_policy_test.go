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

var _ = Describe("Pod label policy", Ordered, func() {
	const (
		ns   = "vdi-pod-label"
		desk = "pl-desk"
	)
	var (
		r      *VdiInstanceReconciler
		tenant client.Client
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
		installPolicy(podLabelPolicyFile, podLabelPolicyBindingFile, ns)
		// What edit grants, a GitOps tool's account among its holders.
		// envtest aggregates no role, so the role that edit takes in.
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pl-tenant", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "pl-tenant"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:aggregate-to-edit"},
		})).To(Succeed())
		tenant = userClient("pl-tenant")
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

	It("lets nobody add, change or remove the label, nor change what the pod runs", func() {
		Expect(k8sClient.Create(ctx, newPod("plain", map[string]string{"app": "plain"}))).To(Succeed())
		Expect(update("plain", func(p *corev1.Pod) { p.Labels[labelInstance] = desk })).To(byPolicy)
		Expect(update("pl-desk-1", func(p *corev1.Pod) { p.Labels[labelInstance] = "other" })).To(byPolicy)
		Expect(update("pl-desk-1", func(p *corev1.Pod) { delete(p.Labels, labelInstance) })).To(byPolicy)
		Expect(update("pl-desk-1", func(p *corev1.Pod) {
			p.Spec.Containers[0].Image = "registry.example/evil:1"
		})).To(byPolicy)
		// The status subresource writes labels too.
		pod := stored("pl-desk-1")
		pod.Labels[labelInstance] = "other"
		Expect(k8sClient.Status().Update(ctx, pod)).To(byPolicy)
		// The rest stays free: the kubelet writes the status, annotations
		// and other labels are anyone's.
		Expect(update("pl-desk-1", func(p *corev1.Pod) { p.Labels["app"] = "moved" })).To(Succeed())
		pod = stored("pl-desk-1")
		pod.Status.PodIP = "10.128.11.2"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	})

	It("leaves other pods alone", func() {
		Expect(tenant.Create(ctx, newPod("other", map[string]string{"app": "other"}))).To(Succeed())
		other := stored("other")
		other.Spec.Containers[0].Image = "registry.example/other:2"
		Expect(tenant.Update(ctx, other)).To(Succeed())
	})
})
