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

package play

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// slice is the bridge Service's EndpointSlice as the manager writes it.
func slice(v *vdiv1alpha1.VdiInstance, addresses ...string) *discoveryv1.EndpointSlice {
	s := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: v.Status.Bridge, Namespace: v.Namespace,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: v.Status.Bridge, discoveryv1.LabelManagedBy: "deskube.desku.be",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "vdi.desku.be/v1alpha1", Kind: "VdiInstance", Name: v.Name, UID: v.UID, Controller: ptr.To(true),
			}},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{{
			Name: ptr.To("bridge"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(vdiv1alpha1.BridgePort),
		}},
	}
	for _, a := range addresses {
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{
			Addresses: []string{a}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		})
	}
	return s
}

// The door dials the address the manager wrote, from the desktop's own
// pod, never a name the Service's editor could repoint.
func TestBridgeAddressFromTheDesktopsSlice(t *testing.T) {
	v := &vdiv1alpha1.VdiInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "design", Name: "design-alice", UID: "desk-uid"},
		Status:     vdiv1alpha1.VdiInstanceStatus{Bridge: "design-alice-bridge"},
	}
	good := slice(v, "10.128.0.7")
	if addr, err := Address(good, v); err != nil || addr != "10.128.0.7:8090" {
		t.Fatalf("Address = %q, %v", addr, err)
	}
	six := slice(v, "fd00::7")
	six.AddressType = discoveryv1.AddressTypeIPv6
	if addr, err := Address(six, v); err != nil || addr != "[fd00::7]:8090" {
		t.Fatalf("an IPv6 endpoint: %q, %v", addr, err)
	}
	for name, mutate := range map[string]func(*discoveryv1.EndpointSlice){
		"another desktop's": func(s *discoveryv1.EndpointSlice) { s.OwnerReferences[0].UID = "other" },
		"no controller":     func(s *discoveryv1.EndpointSlice) { s.OwnerReferences[0].Controller = nil },
		"not the manager's": func(s *discoveryv1.EndpointSlice) {
			s.Labels[discoveryv1.LabelManagedBy] = "endpointslice-controller.k8s.io"
		},
		"of another Service": func(s *discoveryv1.EndpointSlice) { s.Labels[discoveryv1.LabelServiceName] = "x" },
		"no ready endpoint": func(s *discoveryv1.EndpointSlice) {
			s.Endpoints[0].Conditions.Ready = ptr.To(false)
		},
		"no endpoint": func(s *discoveryv1.EndpointSlice) { s.Endpoints = nil },
		"of FQDNs":    func(s *discoveryv1.EndpointSlice) { s.AddressType = discoveryv1.AddressTypeFQDN },
		"of another port": func(s *discoveryv1.EndpointSlice) {
			s.Ports[0].Port = ptr.To[int32](8080)
		},
		"of UDP": func(s *discoveryv1.EndpointSlice) { s.Ports[0].Protocol = ptr.To(corev1.ProtocolUDP) },
	} {
		s := good.DeepCopy()
		mutate(s)
		if addr, err := Address(s, v); err == nil {
			t.Errorf("%s slice: dialled %s", name, addr)
		}
	}

	b := &Bridges{Slices: func(_ context.Context, ns, name string) (*discoveryv1.EndpointSlice, bool) {
		if ns == good.Namespace && name == good.Name {
			return good, true
		}
		return nil, false
	}}
	u, err := b.Target(context.Background(), v)
	if err != nil || u.String() != "http://10.128.0.7:8090/play" {
		t.Fatalf("Target = %v, %v", u, err)
	}
	gone := v.DeepCopy()
	gone.Status.Bridge = "no-such"
	if _, err := b.Target(context.Background(), gone); err == nil || errors.Is(err, ErrNoBridge) {
		t.Fatalf("a bridge with no slice: %v; want no endpoint, not no bridge", err)
	}
}
