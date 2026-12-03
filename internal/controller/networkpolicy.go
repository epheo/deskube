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

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// The manager's pod label in config/manager/manager.yaml. kustomize
// prefixes the namespace, not labels; TestManagerPodMatchesDesktopPolicies
// holds the two together.
const (
	managerPodLabel = "control-plane"
	managerPodValue = "controller-manager"
)

// ensureNetworkPolicy closes the desktop pod to the rest of the cluster,
// and to every client while those its owner did not pair are unpaired.
// The doors that serve its namespace reach its web bridge, in this one
// policy: the closed one admits them nowhere. Egress stays open: a
// desktop browses the internet.
func (r *VdiInstanceReconciler) ensureNetworkPolicy(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, mark string,
) error {
	base := vdi.Status.BasePort
	if unpairing(vdi, mark) {
		return r.writeNetworkPolicy(ctx, vdi, closedPolicy(vdi.Name, base, r.ProbeExternal, r.ManagerNamespace))
	}
	var doors []networkingv1.NetworkPolicyPeer
	if browserPlay(settings) {
		var err error
		if doors, err = r.doorPeers(ctx, vdi.Namespace); err != nil {
			return err
		}
	}
	// No Moonlight client may reach it: its stream ports take no source.
	if settings.Expose.Type == vdiv1alpha1.ExposeNone {
		spec := closedPolicy(vdi.Name, base, r.ProbeExternal, r.ManagerNamespace)
		spec.Ingress = append(spec.Ingress, doorRules(doors, clipboardOn(settings))...)
		return r.writeNetworkPolicy(ctx, vdi, spec)
	}
	return r.writeNetworkPolicy(ctx, vdi,
		desktopPolicy(vdi.Name, base, r.webOpen(settings), r.ManagerNamespace, doors, clipboardOn(settings)))
}

func (r *VdiInstanceReconciler) writeNetworkPolicy(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, spec networkingv1.NetworkPolicySpec,
) error {
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: vdi.Name, Namespace: vdi.Namespace}}
	_, err := r.createOrUpdate(ctx, policy, func() error {
		labelManaged(policy, vdi.Name)
		policy.Spec = spec
		return controllerutil.SetControllerReference(vdi, policy, r.Scheme)
	})
	return err
}

// closedPolicy admits no client: the manager alone, on the two ports it
// reads serverinfo and the admin API on. A manager outside the cluster,
// --probe-external, arrives through the client address from node
// addresses: for it the two stay open to any source, in development
// only.
func closedPolicy(
	instance string, base int32, probeExternal bool, managerNamespace string,
) networkingv1.NetworkPolicySpec {
	rule := networkingv1.NetworkPolicyIngressRule{Ports: []networkingv1.NetworkPolicyPort{
		{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(base + sunshine.OffsetHTTP))},
		{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(base + sunshine.OffsetWeb))},
	}}
	if !probeExternal {
		rule.From = managerPeers(managerNamespace)
	}
	spec := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{labelInstance: instance}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress:     []networkingv1.NetworkPolicyIngressRule{rule},
	}
	// No window yet, a pod of a desktop this one replaced may still run
	// on the old one: nothing gets in.
	if base == 0 {
		spec.Ingress = nil
	}
	return spec
}

func managerPeers(managerNamespace string) []networkingv1.NetworkPolicyPeer {
	return []networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{corev1.LabelMetadataName: managerNamespace},
		},
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{managerPodLabel: managerPodValue}},
	}}
}

// desktopPolicy admits Moonlight's ports from any source: NodePort and
// load balancer traffic arrives SNATed from node addresses. The web port
// takes the manager's pods alone unless it is open. The bridge port,
// and the clipboard's while on, take the doors' pods alone, and nothing
// else of theirs: the bridge believes its user header from any caller,
// and the clipboard agent asks nobody who calls.
func desktopPolicy(
	instance string, base int32, webOpen bool, managerNamespace string, doors []networkingv1.NetworkPolicyPeer,
	clipboard bool,
) networkingv1.NetworkPolicySpec {
	open := make([]networkingv1.NetworkPolicyPort, 0, len(sunshine.Ports))
	var web []networkingv1.NetworkPolicyPort
	for _, p := range sunshine.Ports {
		port := networkingv1.NetworkPolicyPort{
			Protocol: ptr.To(corev1.Protocol(p.Protocol)),
			Port:     ptr.To(intstr.FromInt32(base + p.Offset)),
		}
		if p.Offset == sunshine.OffsetWeb && !webOpen {
			web = append(web, port)
			continue
		}
		open = append(open, port)
	}
	spec := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{labelInstance: instance}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress:     []networkingv1.NetworkPolicyIngressRule{{Ports: open}},
	}
	if web != nil {
		spec.Ingress = append(spec.Ingress,
			networkingv1.NetworkPolicyIngressRule{Ports: web, From: managerPeers(managerNamespace)})
	}
	spec.Ingress = append(spec.Ingress, doorRules(doors, clipboard)...)
	return spec
}

// doorRules admit the doors to the bridge port, and the clipboard's while on.
func doorRules(doors []networkingv1.NetworkPolicyPeer, clipboard bool) []networkingv1.NetworkPolicyIngressRule {
	// No peer is not no From: that would admit every source.
	if len(doors) == 0 {
		return nil
	}
	ports := []networkingv1.NetworkPolicyPort{
		{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(vdiv1alpha1.BridgePort))},
	}
	if clipboard {
		ports = append(ports, networkingv1.NetworkPolicyPort{
			Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(vdiv1alpha1.ClipboardPort)),
		})
	}
	return []networkingv1.NetworkPolicyIngressRule{{Ports: ports, From: doors}}
}
