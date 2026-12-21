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
	"path/filepath"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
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
	podNetworksPolicyFile  = filepath.Join("..", "..", "config", "policy", "pod_networks_annotation.yaml")
	podNetworksBindingFile = filepath.Join("..", "..", "config", "policy", "pod_networks_annotation_binding.yaml")
)

// OVN-Kubernetes writes the annotation through pods/status: a policy
// matching it, or naming whom it lets through, would refuse OVN.
func TestPodNetworksPolicyLeavesStatusToOVN(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(podNetworksPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	for _, rule := range policy.Spec.MatchConstraints.ResourceRules {
		if !slices.Equal(rule.Resources, []string{"pods"}) {
			t.Errorf("matches %v, want pods alone", rule.Resources)
		}
	}
	if len(policy.Spec.MatchConditions) > 0 {
		t.Errorf("match conditions %v: the policy holds for everyone", policy.Spec.MatchConditions)
	}
}

var _ = Describe("Pod networks policy", Ordered, func() {
	const (
		ns   = "vdi-pod-networks"
		desk = "pn-desk"
		pod  = "pn-desk-0"
	)
	var (
		r      *VdiInstanceReconciler
		tenant client.Client
		ovn    client.Client
	)
	networks := func(namespace, ip string) string {
		return `{"default":{"ip_addresses":["10.128.1.9/23"],"role":"infrastructure-locked"},"` +
			namespace + `/net":{"ip_addresses":["` + ip + `/16"],"role":"primary"}}`
	}
	ours := networks(ns, "10.100.0.9")
	// Another namespace's desktop, which doors serving both reach.
	theirs := networks("vdi-other", "10.100.7.7")
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	byPolicy := SatisfyAll(
		WithTransform(apierrors.IsForbidden, BeTrue()),
		MatchError(ContainSubstring("pod-networks-annotation")),
	)
	newPod := func(name string, labels map[string]string, annotations map[string]string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels, Annotations: annotations},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
		}
	}
	stored := func(name string) *corev1.Pod {
		GinkgoHelper()
		p := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(name), p)).To(Succeed())
		return p
	}
	// annotated is the stored pod with its pod-networks set, none for "".
	annotated := func(name, value string) (*corev1.Pod, client.Patch) {
		GinkgoHelper()
		p := stored(name)
		patch := client.MergeFrom(p.DeepCopy())
		if value == "" {
			delete(p.Annotations, ovnPodNetworks)
		} else {
			metav1.SetMetaDataAnnotation(&p.ObjectMeta, ovnPodNetworks, value)
		}
		return p, patch
	}
	setNetworks := func(c client.Client, name, value string) error {
		p, patch := annotated(name, value)
		return c.Patch(ctx, p, patch)
	}
	setNetworksStatus := func(c client.Client, name, value string) error {
		p, patch := annotated(name, value)
		return c.Status().Patch(ctx, p, patch)
	}
	pass := func() {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(desk)})
		Expect(err).NotTo(HaveOccurred())
	}
	addresses := func() []string {
		GinkgoHelper()
		slice := &discoveryv1.EndpointSlice{}
		Expect(k8sClient.Get(ctx, key(desk+"-bridge"), slice)).To(Succeed())
		ips := []string{}
		for _, e := range slice.Endpoints {
			ips = append(ips, e.Addresses...)
		}
		return ips
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: ns, Labels: map[string]string{ovnOwnNetwork: ""},
		}})).To(Succeed())
		installPolicy(podNetworksPolicyFile, podNetworksBindingFile, ns)
		// envtest aggregates no role, so the role that edit takes in.
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pn-tenant", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "pn-tenant"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:aggregate-to-edit"},
		})).To(Succeed())
		tenant = userClient("pn-tenant")
		// The policy names nobody: any holder of the node's role on
		// pods/status stands for OVN-Kubernetes.
		ovn = systemClient("pn-ovn-node", "system:node")
		// The policy and the binding take effect a moment after they are made.
		Eventually(func() error {
			return tenant.Create(ctx, newPod("probe", map[string]string{labelInstance: desk},
				map[string]string{ovnPodNetworks: theirs}), client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy)

		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system", Relay: fakeRelay{},
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
			AdminClient: func(sunshine.Dialer, string, string) PairingClient { return &fakeSunshine{} },
		}
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: desk, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image:  testImage,
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeNone}},
			},
		})).To(Succeed())
		pass()
		desktopPod(ns, desk, pod, "10.128.1.9", true)
	})

	It("refuses the annotation on a desktop's pod from anyone but a status writer", func() {
		Expect(setNetworks(tenant, pod, theirs)).To(byPolicy)
		Expect(setNetworks(k8sClient, pod, theirs)).To(byPolicy)
		Expect(setNetworksStatus(ovn, pod, ours)).To(Succeed())
		pass()
		Expect(addresses()).To(ConsistOf("10.100.0.9"))
	})

	It("keeps OVN-Kubernetes' annotation from changes and removal", func() {
		Expect(setNetworks(tenant, pod, theirs)).To(byPolicy)
		Expect(setNetworks(tenant, pod, "")).To(byPolicy)
		Expect(setNetworks(k8sClient, pod, theirs)).To(byPolicy)
		// RBAC, not the policy: edit writes no status.
		err := setNetworksStatus(tenant, pod, theirs)
		Expect(apierrors.IsForbidden(err)).To(BeTrue())
		Expect(err).NotTo(MatchError(ContainSubstring("pod-networks-annotation")))
		// The rest of the pod stays editable.
		p := stored(pod)
		patch := client.MergeFrom(p.DeepCopy())
		metav1.SetMetaDataAnnotation(&p.ObjectMeta, "example.org/note", "kept")
		Expect(tenant.Patch(ctx, p, patch)).To(Succeed())
		pass()
		Expect(addresses()).To(ConsistOf("10.100.0.9"))
	})

	It("refuses a desktop's pod made with it, or given the label with it", func() {
		labels := map[string]string{labelInstance: desk}
		annotations := map[string]string{ovnPodNetworks: theirs}
		Expect(replicaSetController().Create(ctx, newPod("made-with", labels, annotations))).To(byPolicy)
		Expect(tenant.Create(ctx, newPod("tenant-made", labels, annotations))).To(byPolicy)

		Expect(tenant.Create(ctx, newPod("relabeled", map[string]string{"app": "plain"}, annotations))).To(Succeed())
		p := stored("relabeled")
		patch := client.MergeFrom(p.DeepCopy())
		p.Labels[labelInstance] = desk
		Expect(tenant.Patch(ctx, p, patch)).To(byPolicy)
	})

	It("leaves other pods alone", func() {
		Expect(tenant.Create(ctx, newPod("other", map[string]string{"app": "other"},
			map[string]string{ovnPodNetworks: ours}))).To(Succeed())
		Expect(setNetworks(tenant, "other", theirs)).To(Succeed())
		Expect(setNetworks(tenant, "other", "")).To(Succeed())
	})
})
