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
	"encoding/json"
	"net/netip"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// The desktop's Services select no pod. The instance label is no proof:
// whoever may create pods in the namespace may set it, and a pod a
// Service selected would take a share of the desktop's clients, a
// door's sessions among them. The manager writes their endpoints, from
// the desktop's own pod alone.
//
// endpointsManager marks the slices it writes: the endpointslice
// controller neither adopts nor prunes another's.
const endpointsManager = "deskube.desku.be"

// OpenShift's RestrictedEndpointsAdmission refuses an address in the pod
// network to whoever lacks create on endpointslices/restricted, which it
// keeps from tenants. The manager holds it only to write each desktop's
// own pod into that desktop's own Services.
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices/restricted,verbs=create
// To tell the desktop's own pod: one a ReplicaSet of its Deployment controls.
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch

// ownedPod is a pod a ReplicaSet of the desktop's Deployment controls.
type ownedPod struct {
	pod *corev1.Pod
	rs  *appsv1.ReplicaSet
}

// ownPods lists the desktop's own pods, and its Deployment. The label
// only finds them: the controller references are the proof, by uid.
// A Deployment the desktop does not control yet serves nothing: a label
// says it is a former desktop's, and anyone who may write Deployments
// can set one. The pass that takes it writes its template, then serves.
func (r *VdiInstanceReconciler) ownPods(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (*appsv1.Deployment, []ownedPod, error) {
	dep := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{Name: vdi.Name, Namespace: vdi.Namespace}, dep)
	if apierrors.IsNotFound(err) || (err == nil && !metav1.IsControlledBy(dep, vdi)) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	pods := &corev1.PodList{}
	err = r.List(ctx, pods, client.InNamespace(vdi.Namespace), client.MatchingLabels{labelInstance: vdi.Name})
	if err != nil {
		return nil, nil, err
	}
	var owned []ownedPod
	for i := range pods.Items {
		pod := &pods.Items[i]
		ref := metav1.GetControllerOf(pod)
		if ref == nil || ref.Kind != "ReplicaSet" || ref.APIVersion != appsv1.SchemeGroupVersion.String() {
			continue
		}
		rs := &appsv1.ReplicaSet{}
		err := r.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: pod.Namespace}, rs)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if rs.UID == ref.UID && metav1.IsControlledBy(rs, dep) {
			owned = append(owned, ownedPod{pod: pod, rs: rs})
		}
	}
	return dep, owned, nil
}

// servingPod is the desktop's own pod while it may take clients: Ready,
// not terminating, of the ReplicaSet that runs its Deployment's template.
// A ReplicaSet the Deployment adopted runs what its maker chose.
func (r *VdiInstanceReconciler) servingPod(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) (*corev1.Pod, error) {
	dep, owned, err := r.ownPods(ctx, vdi)
	if err != nil {
		return nil, err
	}
	for _, o := range owned {
		if o.pod.DeletionTimestamp.IsZero() && podIsReady(o.pod) && runsTemplate(o.rs, dep) {
			return o.pod, nil
		}
	}
	return nil, nil
}

func runsTemplate(rs *appsv1.ReplicaSet, dep *appsv1.Deployment) bool {
	template := rs.Spec.Template.DeepCopy()
	delete(template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	return equality.Semantic.DeepEqual(*template, dep.Spec.Template)
}

func podIsReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// ensureEndpoints writes the endpoints of the desktop's Services, from
// its serving pod or none, and returns that pod. Once before any step
// that may end the pass: a pod gone leaves its address to whatever pod
// the network gives it next. Once after the Deployment: one a former
// desktop left serves from the pass that takes it. A Service not taken
// yet keeps the slices it has.
func (r *VdiInstanceReconciler) ensureEndpoints(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (*corev1.Pod, error) {
	pod, err := r.servingPod(ctx, vdi)
	if err != nil {
		return nil, err
	}
	own := false
	if pod != nil {
		if own, err = r.ownNetwork(ctx, vdi.Namespace); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{vdi.Name, bridgeServiceName(vdi)} {
		svc := &corev1.Service{}
		err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: vdi.Namespace}, svc)
		if apierrors.IsNotFound(err) || (err == nil && !metav1.IsControlledBy(svc, vdi)) {
			slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: vdi.Namespace}}
			if err := r.deleteOwned(ctx, vdi, slice); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := r.writeSlice(ctx, vdi, svc, pod, own); err != nil {
			return nil, err
		}
		// The endpointslice controller writes its own while the selector
		// stays: the pass that drops it wakes the desktop again.
		if svc.Spec.Selector == nil {
			if err := r.dropForeignSlices(ctx, vdi, svc); err != nil {
				return nil, err
			}
		}
	}
	return pod, nil
}

// writeSlice names the pod as the Service's one endpoint, or none. Its
// ports are the Service's, by name, as kube-proxy matches them.
func (r *VdiInstanceReconciler) writeSlice(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, svc *corev1.Service, pod *corev1.Pod, ownNetwork bool,
) error {
	family := discoveryv1.AddressTypeIPv4
	if len(svc.Spec.IPFamilies) > 0 && svc.Spec.IPFamilies[0] == corev1.IPv6Protocol {
		family = discoveryv1.AddressTypeIPv6
	}
	endpoints := []discoveryv1.Endpoint{}
	if ip := podAddress(pod, family, ownNetwork); ip != "" {
		endpoint := discoveryv1.Endpoint{
			Addresses: []string{ip},
			Conditions: discoveryv1.EndpointConditions{
				Ready: ptr.To(true), Serving: ptr.To(true), Terminating: ptr.To(false),
			},
			TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID},
		}
		if pod.Spec.NodeName != "" {
			endpoint.NodeName = ptr.To(pod.Spec.NodeName)
		}
		endpoints = append(endpoints, endpoint)
	}
	ports := make([]discoveryv1.EndpointPort, 0, len(svc.Spec.Ports))
	for _, p := range svc.Spec.Ports {
		ports = append(ports, discoveryv1.EndpointPort{
			Name: ptr.To(p.Name), Protocol: ptr.To(p.Protocol), Port: ptr.To(p.TargetPort.IntVal),
		})
	}
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: svc.Name, Namespace: svc.Namespace}}
	_, err := r.createOrUpdate(ctx, slice, func() error {
		labelManaged(slice, vdi.Name)
		slice.Labels[discoveryv1.LabelServiceName] = svc.Name
		slice.Labels[discoveryv1.LabelManagedBy] = endpointsManager
		// Immutable.
		if slice.UID == "" {
			slice.AddressType = family
		}
		slice.Endpoints, slice.Ports = endpoints, ports
		return controllerutil.SetControllerReference(vdi, slice, r.Scheme)
	})
	return err
}

// podAddress is the pod's address of the family, empty for no pod: on
// its primary network, which carries its traffic.
func podAddress(pod *corev1.Pod, family discoveryv1.AddressType, ownNetwork bool) string {
	if pod == nil {
		return ""
	}
	var ips []string
	if ownNetwork {
		ips = primaryIPs(pod)
	}
	if len(ips) == 0 {
		ips = []string{pod.Status.PodIP}
		for _, ip := range pod.Status.PodIPs {
			ips = append(ips, ip.IP)
		}
	}
	for _, ip := range ips {
		addr, err := netip.ParseAddr(ip)
		if err == nil && addr.Is6() == (family == discoveryv1.AddressTypeIPv6) {
			return addr.String()
		}
	}
	return ""
}

// ovnPodNetworks is OVN-Kubernetes' record of a pod's addresses, one per
// network. On a namespace's own primary network, status.podIP is a
// default-network address only the kubelet reaches.
const ovnPodNetworks = "k8s.ovn.org/pod-networks"

// ovnOwnNetwork labels a namespace whose pods' primary network is its
// own. OVN-Kubernetes admits it at the namespace's creation alone, and
// tenants write no namespace: unlike the pod's annotation, no tenant
// sets it.
const ovnOwnNetwork = "k8s.ovn.org/primary-user-defined-network"

// ownNetwork says whether the namespace's pods are on its own network.
func (r *VdiInstanceReconciler) ownNetwork(ctx context.Context, namespace string) (bool, error) {
	ns := &metav1.PartialObjectMetadata{}
	ns.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	if err := r.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return false, err
	}
	_, own := ns.GetLabels()[ovnOwnNetwork]
	return own, nil
}

// primaryIPs are the addresses of the pod's one primary network, none
// without the annotation: status.podIPs then. Whoever may patch the pod
// may write it, and doors carry sessions to them: read only where the
// namespace is on its own network, where status.podIPs never answers.
// There, the cluster's admission must keep it to OVN-Kubernetes.
func primaryIPs(pod *corev1.Pod) []string {
	raw, ok := pod.Annotations[ovnPodNetworks]
	if !ok {
		return nil
	}
	var networks map[string]struct {
		IPAddresses []string `json:"ip_addresses"`
		Role        string   `json:"role"`
	}
	if json.Unmarshal([]byte(raw), &networks) != nil {
		return nil
	}
	var ips []string
	primaries := 0
	for _, n := range networks {
		if n.Role != "primary" {
			continue
		}
		primaries++
		for _, cidr := range n.IPAddresses {
			if prefix, err := netip.ParsePrefix(cidr); err == nil {
				ips = append(ips, prefix.Addr().String())
			}
		}
	}
	if primaries != 1 {
		return nil
	}
	return ips
}

// dropForeignSlices deletes the slices of the Service another wrote: the
// endpointslice controller's, kept from the selector an older manager
// set, and any the cache sees, as it does those carrying the Service's
// labels. kube-proxy reads every slice that names the Service.
func (r *VdiInstanceReconciler) dropForeignSlices(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, svc *corev1.Service,
) error {
	list := &discoveryv1.EndpointSliceList{}
	named := client.MatchingLabels{discoveryv1.LabelServiceName: svc.Name}
	if err := r.List(ctx, list, client.InNamespace(svc.Namespace), named); err != nil {
		return err
	}
	for i := range list.Items {
		slice := &list.Items[i]
		if metav1.IsControlledBy(slice, vdi) && slice.Labels[discoveryv1.LabelManagedBy] == endpointsManager {
			continue
		}
		logf.FromContext(ctx).Info("deleting an EndpointSlice the manager did not write", "service", svc.Name,
			"slice", slice.Name, "managedBy", slice.Labels[discoveryv1.LabelManagedBy])
		err := r.Delete(ctx, slice, client.Preconditions{UID: ptr.To(slice.UID)})
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// desktopOfLabeled names the desktop a pod or slice event concerns, by
// its instance label: a wake-up, no proof. The pass checks.
func desktopOfLabeled(_ context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[labelInstance]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name, Namespace: obj.GetNamespace()}}}
}

// podMoves passes the pod updates that move a desktop's endpoints: its
// readiness, its addresses, its end, its controller.
var podMoves = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	old, isPod := e.ObjectOld.(*corev1.Pod)
	cur, isPodToo := e.ObjectNew.(*corev1.Pod)
	if !isPod || !isPodToo {
		return true
	}
	return podIsReady(old) != podIsReady(cur) || old.Status.PodIP != cur.Status.PodIP ||
		!equality.Semantic.DeepEqual(old.Status.PodIPs, cur.Status.PodIPs) ||
		old.Annotations[ovnPodNetworks] != cur.Annotations[ovnPodNetworks] ||
		!old.DeletionTimestamp.Equal(cur.DeletionTimestamp) ||
		!equality.Semantic.DeepEqual(metav1.GetControllerOf(old), metav1.GetControllerOf(cur))
}}
