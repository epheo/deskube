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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/relay"
	"github.com/epheo/deskube/internal/sunshine"
)

func TestAllocateNodePortBase(t *testing.T) {
	held := heldPorts{}
	var bases []int32
	for {
		b, err := allocateNodePortBase(held)
		if err != nil {
			break
		}
		if !nodePortBaseValid(b) {
			t.Fatalf("base %d leaves the NodePort range", b)
		}
		for _, prev := range bases {
			if b-prev < sunshine.OffsetRTSP-sunshine.OffsetHTTPS {
				t.Fatalf("bases %d and %d overlap", prev, b)
			}
		}
		bases = append(bases, b)
		held.holdWindow(b, "VdiInstance ns/d")
	}
	if len(bases) != 86 {
		t.Fatalf("expected 86 windows in the NodePort range, got %d", len(bases))
	}
	if bases[0] != 30016 {
		t.Fatalf("first base %d, want 30016", bases[0])
	}
}

func TestAllocateSkipsHeldPorts(t *testing.T) {
	for _, tc := range []struct {
		held int32
		want int32
	}{
		{30011, 30048}, // https of the first window
		{30017, 30048}, // web, held even when the desktop does not publish it
		{30037, 30048}, // rtsp
		{30020, 30016}, // between the window's ports, not one of them
		{30043, 30016}, // the next window's https
	} {
		b, err := allocateNodePortBase(heldPorts{tc.held: "Service ns/s"})
		if err != nil || b != tc.want {
			t.Errorf("port %d held: got %d, %v; want %d", tc.held, b, err, tc.want)
		}
	}
}

func TestOffGridWindowConflict(t *testing.T) {
	held := heldPorts{}
	held.holdWindow(30016, "VdiInstance ns/alice")
	held.hold(30026, "Service ns/late")
	// Base 30026 is off the grid; its http port is alice's control port.
	port, holder, taken := held.conflict(30026)
	if !taken || port != 30026 || holder != "VdiInstance ns/alice" {
		t.Fatalf("got %d %q %v", port, holder, taken)
	}
	if _, _, taken := held.conflict(30048); taken {
		t.Fatal("30048 shares no port with 30016")
	}
}

func TestSunshineDial(t *testing.T) {
	vdi := &vdiv1alpha1.VdiInstance{Status: vdiv1alpha1.VdiInstanceStatus{BasePort: 30016}}
	relayed := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "d-0", Namespace: "ns"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName}, {Name: relay.Container}}},
		Status:     corev1.PodStatus{PodIP: "10.128.0.7"},
	}
	older := relayed.DeepCopy()
	withoutRelay(older)
	r := &VdiInstanceReconciler{Relay: fakeRelay{}}
	if d, err := r.sunshineDial(vdi, relayed); err != nil || d != (relayTarget{"ns", "d-0"}) {
		t.Errorf("relayed: got %v, %v", d, err)
	}
	if d, err := r.sunshineDial(vdi, older); err != nil || d != (sunshine.Host{Addr: "10.128.0.7", Base: 30016}) {
		t.Errorf("no relay: got %v, %v", d, err)
	}
	if d, err := (&VdiInstanceReconciler{}).sunshineDial(vdi, relayed); err != nil || d != (noRelay{}) {
		t.Errorf("no dialer: got %v, %v", d, err)
	}
	unaddressed := older.DeepCopy()
	unaddressed.Status.PodIP = ""
	for _, p := range []*corev1.Pod{nil, unaddressed} {
		if d, err := r.sunshineDial(vdi, p); err == nil {
			t.Errorf("pod %v: got %v, want an error", p, d)
		}
	}
	if d, err := r.sunshineDial(&vdiv1alpha1.VdiInstance{}, older); err == nil {
		t.Errorf("no base: got %v, want an error", d)
	}
}

func TestServicePorts(t *testing.T) {
	ports := servicePorts(31989, true, true)
	want := map[string]int32{"https": 31984, "http": 31989, "web": 31990, "video": 31998, "control": 31999, "audio": 32000, "rtsp": 32010}
	if len(ports) != len(want) {
		t.Fatalf("got %d ports, want %d", len(ports), len(want))
	}
	for _, p := range servicePorts(31989, true, false) {
		if p.Name == "web" {
			t.Error("web port published without the web UI")
		}
	}
	for _, p := range ports {
		if want[p.Name] != p.Port || p.NodePort != p.Port || p.TargetPort.IntVal != p.Port {
			t.Errorf("port %s: %+v", p.Name, p)
		}
		udp := p.Name == "video" || p.Name == "control" || p.Name == "audio"
		if udp != (p.Protocol == "UDP") {
			t.Errorf("port %s protocol %s", p.Name, p.Protocol)
		}
	}
	for _, p := range servicePorts(47989, false, true) {
		if p.NodePort != 0 {
			t.Errorf("load balancer port %s should not pin a node port", p.Name)
		}
	}
}
