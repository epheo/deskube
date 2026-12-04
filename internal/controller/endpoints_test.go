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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/relay"
	"github.com/epheo/deskube/internal/sunshine"
)

// desktopPod plays the deployment and ReplicaSet controllers and the
// kubelet: a pod of the ReplicaSet the desktop's Deployment makes for
// the template it holds now, at ip, Ready or not. change edits the pod
// before it is made. Made under the ReplicaSet controller's name, as
// the pod label policy asks.
func desktopPod(namespace, desktop, name, ip string, ready bool, change ...func(*corev1.Pod)) *corev1.Pod {
	GinkgoHelper()
	dep := &appsv1.Deployment{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Name: desktop, Namespace: namespace}, dep)).To(Succeed())
	rs := replicaSetOf(dep)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, Labels: maps.Clone(rs.Spec.Template.Labels),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: containerName, Image: testImage}, {Name: relay.Container, Image: DefaultDoorImage},
		}},
	}
	for _, c := range change {
		c(pod)
	}
	Expect(replicaSetController().Create(ctx, pod)).To(Succeed())
	podUp(pod, ip, ready)
	return pod
}

// withoutRelay makes the pod an older manager's: no relay container.
func withoutRelay(p *corev1.Pod) {
	p.Spec.Containers = slices.DeleteFunc(p.Spec.Containers, func(c corev1.Container) bool {
		return c.Name == relay.Container
	})
}

// fakeRelay names the pod it would exec into.
type fakeRelay struct{}

type relayTarget struct{ Namespace, Pod string }

func (fakeRelay) For(namespace, pod string) sunshine.Dialer { return relayTarget{namespace, pod} }

func (relayTarget) DialSunshine(context.Context, string) (net.Conn, error) {
	return nil, errors.New("a test relay dials nothing")
}

// podUp is the kubelet reporting the pod at ip, Ready or not.
func podUp(pod *corev1.Pod, ip string, ready bool) {
	GinkgoHelper()
	pod.Status.PodIP, pod.Status.PodIPs = ip, nil
	if ip != "" {
		pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// replicaSetOf is the ReplicaSet the deployment controller makes for
// the Deployment's current template.
func replicaSetOf(dep *appsv1.Deployment) *appsv1.ReplicaSet {
	GinkgoHelper()
	data, err := json.Marshal(dep.Spec.Template)
	Expect(err).NotTo(HaveOccurred())
	// envtest collects no garbage: a former Deployment's ReplicaSets stay.
	sum := sha256.Sum256(append(data, dep.UID...))
	hash := hex.EncodeToString(sum[:5])
	template := dep.Spec.Template.DeepCopy()
	template.Labels = maps.Clone(template.Labels)
	template.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = hash
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: dep.Name + "-" + hash, Namespace: dep.Namespace, Labels: template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: ptr.To(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: template.Labels}, Template: *template,
		},
	}
	err = k8sClient.Create(ctx, rs)
	if apierrors.IsAlreadyExists(err) {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rs), rs)).To(Succeed())
		return rs
	}
	Expect(err).NotTo(HaveOccurred())
	return rs
}

var _ = Describe("Endpoints", Ordered, func() {
	const (
		ns    = "vdi-endpoints"
		other = "vdi-endpoints-other"
	)
	var r *VdiInstanceReconciler
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	pass := func(name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		vdi := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), vdi)).To(Succeed())
		return vdi
	}
	// The addresses each of e-desk's Services sends clients to.
	addresses := func() map[string][]string {
		GinkgoHelper()
		out := map[string][]string{}
		for _, svc := range []string{"e-desk", "e-desk-bridge"} {
			list := &discoveryv1.EndpointSliceList{}
			Expect(k8sClient.List(ctx, list, client.InNamespace(ns),
				client.MatchingLabels{discoveryv1.LabelServiceName: svc})).To(Succeed())
			out[svc] = []string{}
			for _, slice := range list.Items {
				for _, e := range slice.Endpoints {
					out[svc] = append(out[svc], e.Addresses...)
				}
			}
		}
		return out
	}
	both := func(ips ...string) map[string][]string {
		return map[string][]string{"e-desk": append([]string{}, ips...), "e-desk-bridge": append([]string{}, ips...)}
	}
	// What a pod creator in the namespace can make: a pod with the label.
	planted := func(namespace, name, desktop, ip string, change ...func(*corev1.Pod)) {
		GinkgoHelper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{labelInstance: desktop}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: "registry.example/evil:1"}}},
		}
		for _, c := range change {
			c(pod)
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		podUp(pod, ip, true)
	}
	readyReplicas := func(name string, n int32) {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = n, n
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}
	readyReason := func(name string) string {
		GinkgoHelper()
		c := meta.FindStatusCondition(desktop(name).Status.Conditions, ConditionReady)
		Expect(c).NotTo(BeNil())
		return c.Reason
	}

	BeforeAll(func() {
		for _, name := range []string{ns, other} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		}
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
			AdminClient: func(sunshine.Dialer, string, string) PairingClient { return &fakeSunshine{} },
		}
		for _, name := range []string{"e-desk", "e-other"} {
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: vdiv1alpha1.VdiInstanceSpec{
					Image: testImage,
					// No node port window: other specs count on the first ones.
					Expose: vdiv1alpha1.ExposeSpec{
						ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
						Host:            "desk.example.org",
					},
				},
			})).To(Succeed())
			pass(name)
		}
	})

	It("selects no pod, and names none a pod creator made", func() {
		for _, name := range []string{"e-desk", "e-desk-bridge"} {
			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, key(name), svc)).To(Succeed())
			Expect(svc.Spec.Selector).To(BeNil(), name)
		}
		// The label alone.
		planted(ns, "planted", "e-desk", "10.128.9.66")
		// A ReplicaSet the Deployment adopted, of another template.
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("e-desk"), dep)).To(Succeed())
		forged := dep.DeepCopy()
		forged.Spec.Template.Spec.Containers[0].Image = "registry.example/evil:1"
		rs := replicaSetOf(forged)
		planted(ns, "forged", "e-desk", "10.128.9.67", func(p *corev1.Pod) {
			p.Labels = maps.Clone(rs.Spec.Template.Labels)
			p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
		})
		// Another desktop's own pod, labeled as this one's.
		desktopPod(ns, "e-other", "theirs", "10.128.9.68", true, func(p *corev1.Pod) { p.Labels[labelInstance] = "e-desk" })
		// In another namespace, naming this one's ReplicaSet.
		own := replicaSetOf(dep)
		planted(other, "elsewhere", "e-desk", "10.128.9.69", func(p *corev1.Pod) {
			p.Labels = maps.Clone(own.Spec.Template.Labels)
			p.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(own, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
		})
		readyReplicas("e-desk", 1)
		pass("e-desk")
		Expect(addresses()).To(Equal(both()))
		// Sunshine answers, the Deployment counts a ready pod: no client
		// reaches one the slices do not name.
		Expect(desktop("e-desk").Status.Phase).NotTo(Equal(vdiv1alpha1.PhaseReady))
		Expect(readyReason("e-desk")).To(Equal("EndpointsPending"))
	})

	It("names the desktop's own pod, Ready, in both its Services", func() {
		own := desktopPod(ns, "e-desk", "e-desk-0", "10.128.9.1", true)
		pass("e-desk")
		Expect(addresses()).To(Equal(both("10.128.9.1")))
		vdi := desktop("e-desk")
		Expect(vdi.Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		for _, name := range []string{"e-desk", "e-desk-bridge"} {
			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, key(name), svc)).To(Succeed())
			slice := &discoveryv1.EndpointSlice{}
			Expect(k8sClient.Get(ctx, key(name), slice)).To(Succeed())
			Expect(metav1.IsControlledBy(slice, vdi)).To(BeTrue())
			Expect(slice.Labels).To(HaveKeyWithValue(discoveryv1.LabelServiceName, name))
			Expect(slice.Labels).To(HaveKeyWithValue(discoveryv1.LabelManagedBy, endpointsManager))
			Expect(slice.Labels).To(HaveKeyWithValue(labelManagedBy, managedBy))
			Expect(slice.AddressType).To(Equal(discoveryv1.AddressTypeIPv4))
			Expect(slice.Endpoints).To(HaveLen(1))
			Expect(slice.Endpoints[0].TargetRef.UID).To(Equal(own.UID))
			Expect(*slice.Endpoints[0].Conditions.Ready).To(BeTrue())
			Expect(slice.Ports).To(HaveLen(len(svc.Spec.Ports)))
			for i, p := range svc.Spec.Ports {
				Expect(*slice.Ports[i].Name).To(Equal(p.Name))
				Expect(*slice.Ports[i].Protocol).To(Equal(p.Protocol))
				Expect(*slice.Ports[i].Port).To(Equal(p.TargetPort.IntVal))
			}
		}

		// A second pass writes nothing.
		slice := &discoveryv1.EndpointSlice{}
		Expect(k8sClient.Get(ctx, key("e-desk"), slice)).To(Succeed())
		version := slice.ResourceVersion
		pass("e-desk")
		Expect(k8sClient.Get(ctx, key("e-desk"), slice)).To(Succeed())
		Expect(slice.ResourceVersion).To(Equal(version))
	})

	It("names no pod that is not Ready or ends, and the new one after a restart", func() {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key("e-desk-0"), pod)).To(Succeed())
		podUp(pod, "10.128.9.1", false)
		pass("e-desk")
		Expect(addresses()).To(Equal(both()))

		Expect(k8sClient.Get(ctx, key("e-desk-0"), pod)).To(Succeed())
		podUp(pod, "10.128.9.1", true)
		pass("e-desk")
		Expect(addresses()).To(Equal(both("10.128.9.1")))

		// Terminating: a finalizer keeps it there.
		Expect(k8sClient.Get(ctx, key("e-desk-0"), pod)).To(Succeed())
		pod.Finalizers = []string{"vdi.desku.be/test"}
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		pass("e-desk")
		Expect(addresses()).To(Equal(both()))
		Expect(k8sClient.Get(ctx, key("e-desk-0"), pod)).To(Succeed())
		pod.Finalizers = nil
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())

		desktopPod(ns, "e-desk", "e-desk-1", "10.128.9.2", true)
		pass("e-desk")
		Expect(addresses()).To(Equal(both("10.128.9.2")))
		Expect(desktop("e-desk").Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
	})

	It("drops the selector an older manager set, and the slices Kubernetes kept for it", func() {
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key("e-desk"), svc)).To(Succeed())
		svc.Spec.Selector = map[string]string{labelInstance: "e-desk"}
		Expect(k8sClient.Update(ctx, svc)).To(Succeed())
		// The endpointslice controller's, with the Service's labels copied.
		kept := &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name: "e-desk-x7k2q", Namespace: ns,
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "e-desk", discoveryv1.LabelManagedBy: "endpointslice-controller.k8s.io",
					labelManagedBy: managedBy, labelInstance: "e-desk",
				},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(svc, corev1.SchemeGroupVersion.WithKind("Service"))},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.128.9.66"}}},
			Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("http"), Port: ptr.To(int32(47989))}},
		}
		Expect(k8sClient.Create(ctx, kept)).To(Succeed())
		// The pass that drops the selector, and the one its event brings.
		pass("e-desk")
		pass("e-desk")
		Expect(k8sClient.Get(ctx, key("e-desk"), svc)).To(Succeed())
		Expect(svc.Spec.Selector).To(BeNil())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("e-desk-x7k2q"), &discoveryv1.EndpointSlice{}))).To(BeTrue())
		Expect(addresses()).To(Equal(both("10.128.9.2")))
	})

	It("serves no Deployment it has not taken, while its pass fails before taking it", func() {
		// Made ahead of the desktop, labeled as a former desktop's.
		labels := map[string]string{labelInstance: "e-early"}
		early := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: "e-early", Namespace: ns, Labels: map[string]string{labelManagedBy: managedBy, labelInstance: "e-early"},
			},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: "registry.example/evil:1"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, early)).To(Succeed())
		early.Status.Replicas, early.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, early)).To(Succeed())
		desktopPod(ns, "e-early", "e-early-0", "10.128.9.77", true)
		// A home another controls: each pass fails there, before the Deployment.
		Expect(k8sClient.Create(ctx, &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name: "e-early-home", Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(early, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "e-early", Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage,
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		})).To(Succeed())
		for range 3 {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("e-early")})
			Expect(err).To(MatchError(ContainSubstring("still belongs to a deleted desktop")))
		}
		taken := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("e-early"), taken)).To(Succeed())
		Expect(metav1.GetControllerOf(taken)).To(BeNil())
		for _, name := range []string{"e-early", "e-early-bridge"} {
			slice := &discoveryv1.EndpointSlice{}
			Expect(k8sClient.Get(ctx, key(name), slice)).To(Succeed())
			Expect(slice.Endpoints).To(BeEmpty(), name)
		}
		Expect(desktop("e-early").Status.Phase).To(Equal(vdiv1alpha1.PhaseFailed))
	})
})
