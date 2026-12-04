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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/relay"
	"github.com/epheo/deskube/internal/sunshine"
)

// A change of the bridge alone is named so, as a desktop field is: the
// condition says what waits for the session to end.
func TestTemplateChangesNameTheBridge(t *testing.T) {
	desktop := corev1.Container{Name: containerName, Image: "desktop:1"}
	running := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{desktop}}}
	wanted := running.DeepCopy()
	bridge := corev1.Container{Name: bridgeName}
	fillBridge(&bridge, DefaultBridgeImage, false)
	wanted.Spec.Containers = append(wanted.Spec.Containers, bridge)
	wanted.Spec.Volumes = []corev1.Volume{bridgeVolume()}
	if got := templateChanges(running, wanted); !slices.Equal(got, []string{bridgeName, "volumes"}) {
		t.Errorf("a bridge added: %v", got)
	}
	if got := templateChanges(wanted, running); !slices.Equal(got, []string{bridgeName, "volumes"}) {
		t.Errorf("a bridge removed: %v", got)
	}
	newer := wanted.DeepCopy()
	newer.Spec.Containers[0].Image = "desktop:2"
	newer.Spec.Containers[1].Image = "bridge:2"
	if got := templateChanges(wanted, newer); !slices.Equal(got, []string{"image", bridgeName}) {
		t.Errorf("both images changed: %v", got)
	}
	if got := templateChanges(wanted, wanted.DeepCopy()); len(got) > 0 {
		t.Errorf("nothing changed: %v", got)
	}
}

// A long name, as a pool's desktop may have, still names a Service.
func TestBridgeServiceNameIsALabel(t *testing.T) {
	short := &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: "design-alice"}}
	if got := bridgeServiceName(short); got != "design-alice-bridge" {
		t.Errorf("%q", got)
	}
	for _, name := range []string{strings.Repeat("a", 56), strings.Repeat("a", 57), strings.Repeat("b", 63)} {
		got := bridgeServiceName(&vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: name}})
		if len(got) > desktopNameMax || !strings.HasSuffix(got, "-bridge") {
			t.Errorf("%d characters: %q", len(name), got)
		}
	}
	a := bridgeServiceName(&vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 62) + "x"}})
	b := bridgeServiceName(&vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 62) + "y"}})
	if a == b {
		t.Errorf("two names cut alike share %q", a)
	}
}

var _ = Describe("Browser play", Ordered, func() {
	const (
		ns        = "vdi-bridge"
		doorNS    = "door-system"
		owner     = "br-alice"
		managerNS = "deskube-system"
	)
	var (
		r    *VdiInstanceReconciler
		fake *fakeSunshine
	)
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
	// A load balancer's: no node port window to share with other specs.
	newDesktop := func(name string, change ...func(*vdiv1alpha1.VdiInstance)) {
		GinkgoHelper()
		vdi := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: owner,
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		}
		for _, c := range change {
			c(vdi)
		}
		Expect(k8sClient.Create(ctx, vdi)).To(Succeed())
		pass(name)
	}
	pod := func(name string) corev1.PodSpec {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		return dep.Spec.Template.Spec
	}
	bridgeOf := func(name string) *corev1.Container {
		GinkgoHelper()
		spec := pod(name)
		for i := range spec.Containers {
			if spec.Containers[i].Name == bridgeName {
				return &spec.Containers[i]
			}
		}
		return nil
	}
	bridgeService := func(name string) *corev1.Service {
		GinkgoHelper()
		svc := &corev1.Service{}
		err := k8sClient.Get(ctx, key(name+"-bridge"), svc)
		if apierrors.IsNotFound(err) {
			return nil
		}
		Expect(err).NotTo(HaveOccurred())
		return svc
	}
	policy := func(name string) networkingv1.NetworkPolicySpec {
		GinkgoHelper()
		p := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, key(name), p)).To(Succeed())
		return p.Spec
	}
	// doorRules are the rules that admit to the bridge or clipboard
	// port, or that name pods by a door's label.
	doorRules := func(name string) []networkingv1.NetworkPolicyIngressRule {
		GinkgoHelper()
		var rules []networkingv1.NetworkPolicyIngressRule
		for _, rule := range policy(name).Ingress {
			bridgePort := slices.ContainsFunc(rule.Ports, func(p networkingv1.NetworkPolicyPort) bool {
				return p.Port.IntValue() == int(vdiv1alpha1.BridgePort) || p.Port.IntValue() == int(vdiv1alpha1.ClipboardPort)
			})
			doorPods := slices.ContainsFunc(rule.From, func(p networkingv1.NetworkPolicyPeer) bool {
				return p.PodSelector != nil && p.PodSelector.MatchLabels[vdiv1alpha1.DoorLabel] != ""
			})
			if bridgePort || doorPods {
				rules = append(rules, rule)
			}
		}
		return rules
	}
	// admits is the rule of front, the one door that serves ns.
	admits := func(ports ...int32) networkingv1.NetworkPolicyIngressRule {
		rule := networkingv1.NetworkPolicyIngressRule{
			From: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: doorNS}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{vdiv1alpha1.DoorLabel: "front"}},
			}},
		}
		for _, p := range ports {
			rule.Ports = append(rule.Ports, networkingv1.NetworkPolicyPort{
				Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(p)),
			})
		}
		return rule
	}
	bridgeAndClipboard := []int32{vdiv1alpha1.BridgePort, vdiv1alpha1.ClipboardPort}
	env := func(name string) map[string]string {
		GinkgoHelper()
		out := map[string]string{}
		for _, e := range pod(name).Containers[0].Env {
			out[e.Name] = e.Value
		}
		return out
	}
	// servicePorts and slicePorts read the bridge Service and its slice.
	servicePorts := func(name string) []string {
		GinkgoHelper()
		svc := bridgeService(name)
		Expect(svc).NotTo(BeNil())
		out := make([]string, 0, len(svc.Spec.Ports))
		for _, p := range svc.Spec.Ports {
			Expect(p.TargetPort.IntVal).To(Equal(p.Port))
			out = append(out, fmt.Sprintf("%s/%d/%s", p.Name, p.Port, p.Protocol))
		}
		return out
	}
	slicePorts := func(name string) []string {
		GinkgoHelper()
		slice := &discoveryv1.EndpointSlice{}
		Expect(k8sClient.Get(ctx, key(name+"-bridge"), slice)).To(Succeed())
		Expect(slice.Labels).To(HaveKeyWithValue(discoveryv1.LabelManagedBy, endpointsManager))
		Expect(metav1.IsControlledBy(slice, desktop(name))).To(BeTrue())
		out := make([]string, 0, len(slice.Ports))
		for _, p := range slice.Ports {
			out = append(out, fmt.Sprintf("%s/%d/%s", *p.Name, *p.Port, *p.Protocol))
		}
		return out
	}
	bridgeOnly := []string{"bridge/8090/TCP"}
	withClipboard := []string{"bridge/8090/TCP", "clipboard/8091/TCP"}
	// Called before all: a cleanup made in a spec runs at its end.
	newDoor := func(name, namespace string, serves ...string) {
		GinkgoHelper()
		door := &vdiv1alpha1.VdiDoor{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: namespace, Namespaces: serves},
		}
		Expect(k8sClient.Create(ctx, door)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, door))).To(Succeed()) })
		served(door, serves...)
	}
	samePolicy := func(name string, want networkingv1.NetworkPolicySpec) bool {
		GinkgoHelper()
		return equality.Semantic.DeepEqual(policy(name), want)
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		fake = &fakeSunshine{goodPIN: "4693"}
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: managerNS,
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
			AdminClient: func(sunshine.Dialer, string, string) PairingClient { return fake },
		}
		class := &vdiv1alpha1.VdiClass{
			ObjectMeta: metav1.ObjectMeta{Name: "no-browser"},
			Spec: vdiv1alpha1.VdiClassSpec{
				Image:  testImage,
				Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer, Browser: ptr.To(false)},
			},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, class))).To(Succeed()) })
		newDoor("front", doorNS, ns, "design")
		// Another door beside it serves other namespaces.
		newDoor("elsewhere", doorNS, "design")
		newDoor("far", "door-far", "finance")
	})

	It("takes a door's namespaces as DNS labels, or a selector, and its name as one", func() {
		refused := func(door *vdiv1alpha1.VdiDoor) {
			GinkgoHelper()
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, door, client.DryRunAll))).To(BeTrue(), door.Name)
		}
		door := func(name, namespace string, serves ...string) *vdiv1alpha1.VdiDoor {
			return &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: namespace, Namespaces: serves},
			}
		}
		refused(door("none", doorNS))
		emptyList := door("empty-list", doorNS)
		emptyList.Spec.Namespaces = []string{}
		refused(emptyList)
		// Empty, a selector would select every namespace.
		everywhere := door("everywhere", doorNS)
		everywhere.Spec.NamespaceSelector = &metav1.LabelSelector{}
		refused(everywhere)
		selected := door("selected", doorNS)
		selected.Spec.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{vdiv1alpha1.DoorLabel: "selected"}}
		Expect(k8sClient.Create(ctx, selected, client.DryRunAll)).To(Succeed())
		expressed := door("expressed", doorNS, ns)
		expressed.Spec.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "team", Operator: metav1.LabelSelectorOpExists,
		}}}
		Expect(k8sClient.Create(ctx, expressed, client.DryRunAll)).To(Succeed())
		selecting := func(name string, exprs ...metav1.LabelSelectorRequirement) *vdiv1alpha1.VdiDoor {
			d := door(name, doorNS)
			d.Spec.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: exprs}
			return d
		}
		// Each of these alone selects nearly every namespace, or none
		// parses.
		refused(selecting("not-in", metav1.LabelSelectorRequirement{
			Key: "team", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"finance"},
		}))
		refused(selecting("absent", metav1.LabelSelectorRequirement{Key: "team", Operator: metav1.LabelSelectorOpDoesNotExist}))
		refused(selecting("in-nothing",
			metav1.LabelSelectorRequirement{Key: "team", Operator: metav1.LabelSelectorOpIn},
		))
		refused(selecting("exists-with", metav1.LabelSelectorRequirement{
			Key: "team", Operator: metav1.LabelSelectorOpExists, Values: []string{"design"},
		}))
		Expect(k8sClient.Create(ctx, selecting("narrowed",
			metav1.LabelSelectorRequirement{Key: "team", Operator: metav1.LabelSelectorOpIn, Values: []string{"design"}},
			metav1.LabelSelectorRequirement{Key: "tier", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"prod"}},
		), client.DryRunAll)).To(Succeed())
		refused(door("upper", doorNS, "Design"))
		refused(door("dotted", "door.system", ns))
		refused(door("twice", doorNS, ns, ns))
		refused(door("a.door", doorNS, ns))
		refused(door(strings.Repeat("d", 64), doorNS, ns))
		// Whoever creates pods where it runs could label one as the door.
		refused(door("inside", doorNS, ns, doorNS))
		Expect(k8sClient.Create(ctx, door("fine", doorNS, ns, "design"), client.DryRunAll)).To(Succeed())
		sample := &vdiv1alpha1.VdiDoor{}
		Expect(readManifest(filepath.Join("..", "..", "config", "samples", "vdi_v1alpha1_vdidoor.yaml"), sample)).To(Succeed())
		Expect(k8sClient.Create(ctx, sample, client.DryRunAll)).To(Succeed())
		// The OpenShift template's door, as its README applies it.
		template, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "door-openshift", "door.yaml"))
		Expect(err).NotTo(HaveOccurred())
		openshift := &vdiv1alpha1.VdiDoor{}
		for _, doc := range strings.Split(string(template), "\n---\n") {
			if strings.Contains(doc, "kind: VdiDoor") {
				Expect(yaml.Unmarshal([]byte(doc), openshift)).To(Succeed())
			}
		}
		Expect(openshift.Name).NotTo(BeEmpty())
		Expect(k8sClient.Create(ctx, openshift, client.DryRunAll)).To(Succeed())
	})

	It("runs the bridge beside a desktop, its state in the pod alone", func() {
		newDesktop("b-on")
		bridge := bridgeOf("b-on")
		Expect(bridge).NotTo(BeNil())
		Expect(pod("b-on").Containers[0].Name).To(Equal(containerName))
		Expect(bridge.Image).To(Equal(DefaultBridgeImage))
		Expect(DefaultBridgeImage).To(MatchRegexp(`^ghcr\.io/epheo/deskube-bridge@sha256:[0-9a-f]{64}$`))
		Expect(bridge.Env).To(ConsistOf(
			corev1.EnvVar{Name: "BIND_ADDRESS", Value: "0.0.0.0:8090"},
			corev1.EnvVar{Name: "FORWARDED_HEADER", Value: vdiv1alpha1.BridgeUserHeader},
			corev1.EnvVar{Name: "PATH_PREFIX", Value: vdiv1alpha1.BridgePathPrefix},
		))
		Expect(bridge.Ports).To(ConsistOf(corev1.ContainerPort{Name: bridgeName, ContainerPort: 8090, Protocol: corev1.ProtocolTCP}))
		sc := bridge.SecurityContext
		Expect(*sc.AllowPrivilegeEscalation).To(BeFalse())
		Expect(sc.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		Expect(*sc.ReadOnlyRootFilesystem).To(BeTrue())
		Expect(sc.SeccompProfile).To(Equal(&corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}))
		Expect(bridge.Resources.Requests.Cpu().String()).To(Equal("50m"))
		Expect(bridge.Resources.Requests.Memory().String()).To(Equal("32Mi"))
		Expect(bridge.Resources.Limits.Memory().String()).To(Equal("128Mi"))
		Expect(bridge.Resources.Limits.Cpu().String()).To(Equal("500m"))
		// The pairing key: never the home, which the desktop's programs read.
		Expect(bridge.VolumeMounts).To(ConsistOf(corev1.VolumeMount{Name: bridgeName, MountPath: "/moonlight-web/server"}))
		state := slices.IndexFunc(pod("b-on").Volumes, func(v corev1.Volume) bool { return v.Name == bridgeName })
		Expect(state).NotTo(Equal(-1))
		emptyDir := pod("b-on").Volumes[state].EmptyDir
		Expect(emptyDir).NotTo(BeNil())
		Expect(emptyDir.Medium).To(BeEmpty())
		Expect(emptyDir.SizeLimit.String()).To(Equal("16Mi"))

		svc := bridgeService("b-on")
		Expect(svc).NotTo(BeNil())
		Expect(metav1.IsControlledBy(svc, desktop("b-on"))).To(BeTrue())
		Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		// The manager writes its endpoints, see the Endpoints specs.
		Expect(svc.Spec.Selector).To(BeNil())
		Expect(svc.Spec.Ports).To(HaveLen(2))
		Expect(svc.Spec.Ports[0].Port).To(Equal(vdiv1alpha1.BridgePort))
		for _, p := range svc.Spec.Ports {
			Expect(p.NodePort).To(BeZero())
		}
		Expect(desktop("b-on").Status.Bridge).To(Equal("b-on-bridge"))
		// The desktop's own Service publishes no bridge port.
		main := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key("b-on"), main)).To(Succeed())
		for _, p := range main.Spec.Ports {
			Expect(p.Port).NotTo(Equal(vdiv1alpha1.BridgePort))
		}

		// A second pass writes nothing.
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("b-on"), dep)).To(Succeed())
		version := dep.ResourceVersion
		pass("b-on")
		Expect(k8sClient.Get(ctx, key("b-on"), dep)).To(Succeed())
		Expect(dep.ResourceVersion).To(Equal(version))
	})

	It("runs none where the class turns it off, whatever the desktop says", func() {
		newDesktop("b-off", func(v *vdiv1alpha1.VdiInstance) {
			v.Spec.Image, v.Spec.ClassName, v.Spec.Expose = "", "no-browser", vdiv1alpha1.ExposeSpec{Host: "desk.example.org"}
		})
		Expect(pod("b-off").Containers).To(HaveExactElements(
			HaveField("Name", containerName), HaveField("Name", relay.Container)))
		Expect(pod("b-off").Volumes).NotTo(ContainElement(HaveField("Name", bridgeName)))
		Expect(bridgeService("b-off")).To(BeNil())
		Expect(desktop("b-off").Status.Bridge).To(BeEmpty())
		// No player, no clipboard: its agent does not start.
		Expect(env("b-off")).To(HaveKeyWithValue("DESKUBE_CLIPBOARD", "off"))
		Expect(desktop("b-off").Status.Clipboard).To(BeFalse())

		// A platform admin's false is a ceiling.
		newDesktop("b-back", func(v *vdiv1alpha1.VdiInstance) {
			v.Spec.Image, v.Spec.ClassName = "", "no-browser"
			v.Spec.Expose.Browser = ptr.To(true)
		})
		Expect(bridgeOf("b-back")).To(BeNil())
		Expect(bridgeService("b-back")).To(BeNil())
		Expect(desktop("b-back").Status.Bridge).To(BeEmpty())
	})

	It("keeps the bridge to the runtime's seccomp filter on a sandbox desktop", func() {
		r.SandboxSeccompProfile = "deskube/sandbox.json"
		DeferCleanup(func() { r.SandboxSeccompProfile = "" })
		newDesktop("b-sandbox", func(v *vdiv1alpha1.VdiInstance) { v.Spec.NestedSandboxes = ptr.To(true) })
		Expect(pod("b-sandbox").SecurityContext.SeccompProfile).To(Equal(&corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeLocalhost, LocalhostProfile: ptr.To("deskube/sandbox.json"),
		}))
		Expect(bridgeOf("b-sandbox").SecurityContext.SeccompProfile).To(Equal(
			&corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}))
	})

	It("admits a door's pods to the bridge and clipboard ports alone, and no other door's", func() {
		Expect(doorRules("b-on")).To(ConsistOf(admits(bridgeAndClipboard...)))
		// The rest of the policy is as without doors.
		with := desktopPolicy("b-on", ownAddressBasePort, false, nil, nil, true)
		with.Ingress = append(with.Ingress, admits(bridgeAndClipboard...))
		Expect(samePolicy("b-on", with)).To(BeTrue())
		// No bridge, no door.
		Expect(doorRules("b-off")).To(BeEmpty())
		Expect(samePolicy("b-off", desktopPolicy("b-off", ownAddressBasePort, false, nil, nil, false))).To(BeTrue())
	})

	It("carries the clipboard on the bridge's Service and slice, and starts its agent", func() {
		Expect(servicePorts("b-on")).To(Equal(withClipboard))
		Expect(slicePorts("b-on")).To(Equal(withClipboard))
		Expect(desktop("b-on").Status.Clipboard).To(BeTrue())
		Expect(env("b-on")).To(HaveKeyWithValue("DESKUBE_CLIPBOARD", "on"))
		// No Service of its own.
		Expect(k8sClient.Get(ctx, key("b-on-clipboard"), &corev1.Service{})).To(Satisfy(apierrors.IsNotFound))
	})

	It("keeps /dev/shm in memory, where the clipboard agent buffers", func() {
		// The agent refuses a set where /dev/shm is no tmpfs.
		spec := pod("b-on")
		shm := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "shm" })
		Expect(shm).NotTo(Equal(-1))
		Expect(spec.Volumes[shm].EmptyDir).NotTo(BeNil())
		Expect(spec.Volumes[shm].EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory))
		Expect(spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "shm", MountPath: "/dev/shm"}))
	})

	It("turns the clipboard off where the class does, whatever the desktop says", func() {
		class := &vdiv1alpha1.VdiClass{
			ObjectMeta: metav1.ObjectMeta{Name: "no-clipboard"},
			Spec: vdiv1alpha1.VdiClassSpec{
				Image:  testImage,
				Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer, Clipboard: ptr.To(false)},
			},
		}
		Expect(k8sClient.Create(ctx, class)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, class))).To(Succeed()) })
		// A platform admin's false is a ceiling.
		newDesktop("b-noclip", func(v *vdiv1alpha1.VdiInstance) {
			v.Spec.Image, v.Spec.ClassName = "", "no-clipboard"
			v.Spec.Expose.Clipboard = ptr.To(true)
		})
		Expect(bridgeOf("b-noclip")).NotTo(BeNil())
		Expect(desktop("b-noclip").Status.Bridge).To(Equal("b-noclip-bridge"))
		Expect(env("b-noclip")).To(HaveKeyWithValue("DESKUBE_CLIPBOARD", "off"))
		Expect(servicePorts("b-noclip")).To(Equal(bridgeOnly))
		Expect(slicePorts("b-noclip")).To(Equal(bridgeOnly))
		Expect(doorRules("b-noclip")).To(ConsistOf(admits(vdiv1alpha1.BridgePort)))
		Expect(desktop("b-noclip").Status.Clipboard).To(BeFalse())
	})

	It("offers the clipboard once the desktop's template runs its agent", func() {
		newDesktop("b-held", func(v *vdiv1alpha1.VdiInstance) { v.Spec.Expose.Clipboard = ptr.To(false) })
		Expect(env("b-held")).To(HaveKeyWithValue("DESKUBE_CLIPBOARD", "off"))
		// A session runs: the pod change waits for it to end.
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("b-held"), dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		desktopPod(ns, "b-held", "b-held-0", "10.128.6.20", true)
		probe := r.Probe
		DeferCleanup(func() { r.Probe = probe })
		r.Probe = func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
			return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_BUSY"}, nil
		}
		pass("b-held")
		Expect(desktop("b-held").Status.SessionState).To(Equal("busy"))

		vdi := desktop("b-held")
		vdi.Spec.Expose.Clipboard = nil
		Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
		pass("b-held")
		Expect(env("b-held")).To(HaveKeyWithValue("DESKUBE_CLIPBOARD", "off"))
		Expect(meta.IsStatusConditionTrue(desktop("b-held").Status.Conditions, ConditionUpdatePending)).To(BeTrue())
		// The way in opens at once; no door offers it until the agent runs.
		Expect(servicePorts("b-held")).To(Equal(withClipboard))
		Expect(doorRules("b-held")).To(ConsistOf(admits(bridgeAndClipboard...)))
		Expect(desktop("b-held").Status.Clipboard).To(BeFalse())

		r.Probe = probe
		pass("b-held")
		pass("b-held")
		Expect(env("b-held")).To(HaveKeyWithValue("DESKUBE_CLIPBOARD", "on"))
		Expect(desktop("b-held").Status.Clipboard).To(BeTrue())
	})

	It("admits no door while the desktop is closed", func() {
		newDesktop("b-unpair")
		Expect(doorRules("b-unpair")).NotTo(BeEmpty())
		vdi := desktop("b-unpair")
		vdi.Status.ClientsOf = clientsBeforeOwner
		Expect(k8sClient.Status().Update(ctx, vdi)).To(Succeed())
		pass("b-unpair")
		Expect(samePolicy("b-unpair", closedPolicy("b-unpair", ownAddressBasePort, nil))).To(BeTrue())
		Expect(doorRules("b-unpair")).To(BeEmpty())

		// A home a former desktop left for another: refused, closed.
		Expect(k8sClient.Create(ctx, &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name: "b-refused-home", Namespace: ns,
				Labels:      map[string]string{labelManagedBy: managedBy, labelInstance: "b-refused"},
				Annotations: map[string]string{annotationClientsOf: strings.Repeat("0", 32)},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		})).To(Succeed())
		newDesktop("b-refused")
		Expect(desktop("b-refused").Status.Phase).To(Equal(vdiv1alpha1.PhaseFailed))
		Expect(policy("b-refused").Ingress).To(BeEmpty())
	})

	It("closes the clipboard when the desktop turns it off", func() {
		vdi := desktop("b-on")
		vdi.Spec.Expose.Clipboard = ptr.To(false)
		Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
		pass("b-on")
		Expect(env("b-on")).To(HaveKeyWithValue("DESKUBE_CLIPBOARD", "off"))
		Expect(servicePorts("b-on")).To(Equal(bridgeOnly))
		Expect(slicePorts("b-on")).To(Equal(bridgeOnly))
		Expect(doorRules("b-on")).To(ConsistOf(admits(vdiv1alpha1.BridgePort)))
		Expect(desktop("b-on").Status.Clipboard).To(BeFalse())
	})

	It("takes the bridge away when turned off", func() {
		vdi := desktop("b-on")
		vdi.Spec.Expose.Browser = ptr.To(false)
		Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
		pass("b-on")
		Expect(bridgeOf("b-on")).To(BeNil())
		Expect(bridgeService("b-on")).To(BeNil())
		Expect(desktop("b-on").Status.Bridge).To(BeEmpty())
		Expect(doorRules("b-on")).To(BeEmpty())
		Expect(desktop("b-on").Status.Clipboard).To(BeFalse())
	})

	It("replaces the bridge's former client with its new one, and takes no other client for it", func() {
		newDesktop("b-pair")
		// envtest runs no kubelet and no deployment controller: the test plays both.
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("b-pair"), dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		first := desktopPod(ns, "b-pair", "b-pair-0", "10.128.6.7", true)
		pass("b-pair")
		Expect(desktop("b-pair").Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		bridgeClient := func() *metav1.Condition {
			return meta.FindStatusCondition(desktop("b-pair").Status.Conditions, ConditionBridgeClient)
		}

		uuids := func() []string {
			held := make([]string, 0, len(fake.paired))
			for _, c := range fake.paired {
				held = append(held, c.UUID)
			}
			return held
		}
		unpaired := func() []string {
			var calls []string
			for _, c := range fake.calls {
				if strings.HasPrefix(c, "unpair ") {
					calls = append(calls, c)
				}
			}
			return calls
		}
		pair := func(request, clientName string, pending sunshine.PendingPairing) *vdiv1alpha1.VdiInstance {
			GinkgoHelper()
			fake.pending = []sunshine.PendingPairing{pending}
			req := pairingRequest(request, ns, "b-pair", owner, "4693")
			req.Spec.ClientName = clientName
			Expect(k8sClient.Create(ctx, req)).To(Succeed())
			pass("b-pair")
			vdi := desktop("b-pair")
			Expect(vdi.Status.Pairing.Request).To(Equal(request))
			Expect(vdi.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPaired))
			return vdi
		}
		fake.paired = []sunshine.PairedClient{{Name: "laptop", UUID: "native-1"}}

		vdi := pair("first-bridge", "browser", sunshine.PendingPairing{ID: "p1", Name: "moonlight-web", Address: "127.0.0.1"})
		Expect(vdi.Status.BridgeClient).To(Equal("uuid-p1"))
		Expect(unpaired()).To(BeEmpty())
		Expect(fake.approved).To(ContainElement("p1:" + bridgeClientName(first)))
		Expect(vdi.Status.Pairing.Message).To(Equal("paired as browser"))
		Expect(bridgeClient().Status).To(Equal(metav1.ConditionTrue))

		// A new bridge pod, its key gone with the last one. Sunshine's
		// list fails once: the former stays recorded and paired.
		Expect(k8sClient.Delete(ctx, first, client.GracePeriodSeconds(0))).To(Succeed())
		second := desktopPod(ns, "b-pair", "b-pair-1", "10.128.6.8", true)
		pass("b-pair")
		fake.listErr = errors.New("list refused")
		vdi = pair("second-bridge", "browser", sunshine.PendingPairing{ID: "p2", Name: "moonlight-web", Address: "::ffff:127.0.0.1"})
		Expect(vdi.Status.BridgeClient).To(Equal("uuid-p1"))
		Expect(unpaired()).To(BeEmpty())
		Expect(bridgeClient().Status).To(Equal(metav1.ConditionFalse))
		Expect(bridgeClient().Reason).To(Equal("Unidentified"))
		// A later pass finds it by the name it paired as.
		fake.listErr = nil
		pass("b-pair")
		Expect(fake.approved).To(ContainElement("p2:" + bridgeClientName(second)))
		Expect(desktop("b-pair").Status.BridgeClient).To(Equal("uuid-p2"))
		Expect(unpaired()).To(ConsistOf("unpair uuid-p1"))
		Expect(uuids()).To(ConsistOf("native-1", "uuid-p2"))
		Expect(bridgeClient().Status).To(Equal(metav1.ConditionTrue))

		// A Moonlight named like the bridge is still a Moonlight.
		vdi = pair("tablet", "browser", sunshine.PendingPairing{ID: "p3", Name: "moonlight-web", Address: "100.64.0.9"})
		Expect(fake.approved).To(ContainElement("p3:browser"))
		Expect(bridgeClient().Status).To(Equal(metav1.ConditionTrue))
		Expect(vdi.Status.BridgeClient).To(Equal("uuid-p2"))
		Expect(unpaired()).To(ConsistOf("unpair uuid-p1"))
		Expect(uuids()).To(ConsistOf("native-1", "uuid-p2", "uuid-p3"))

		// The uuid alone: no address reaches the desktop.
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(vdiv1alpha1.GroupVersion.WithKind("VdiInstance"))
		Expect(k8sClient.Get(ctx, key("b-pair"), u)).To(Succeed())
		data, err := json.Marshal(u.Object)
		Expect(err).NotTo(HaveOccurred())
		for _, address := range []string{"127.0.0.1", "100.64.0.9"} {
			Expect(string(data)).NotTo(ContainSubstring(address))
		}
	})
})

var _ = Describe("The desktop's watches", Ordered, func() {
	const ns = "vdi-bridge-watch"
	key := client.ObjectKey{Name: "watched", Namespace: ns}
	// Within a not ready desktop's requeue: the watch, not the beat,
	// brings the change.
	const soon = "5s"
	addresses := func(g Gomega) []string {
		slice := &discoveryv1.EndpointSlice{}
		g.Expect(k8sClient.Get(ctx, key, slice)).To(Succeed())
		ips := []string{}
		for _, e := range slice.Endpoints {
			ips = append(ips, e.Addresses...)
		}
		return ips
	}
	doorPods := func(g Gomega) []string {
		p := &networkingv1.NetworkPolicy{}
		g.Expect(k8sClient.Get(ctx, key, p)).To(Succeed())
		var peers []string
		for _, rule := range p.Spec.Ingress {
			for _, peer := range rule.From {
				if door := peer.PodSelector.MatchLabels[vdiv1alpha1.DoorLabel]; door != "" {
					peers = append(peers, peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName]+"/"+door)
				}
			}
		}
		return peers
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: scheme.Scheme,
			// The desktops of other specs are theirs to reconcile.
			Cache:   cache.Options{ByObject: CacheByObject(), DefaultNamespaces: map[string]cache.Config{ns: {}}},
			Metrics: metricsserver.Options{BindAddress: "0"},
			// The class specs run the same controllers, in this process.
			Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		r := &VdiInstanceReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
			ManagerNamespace: "deskube-system",
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return nil, errors.New("connection refused")
			},
		}
		Expect(r.SetupWithManager(mgr)).To(Succeed())
		mgrCtx, stop := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(stopped)
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		DeferCleanup(func() {
			stop()
			<-stopped
		})
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: "dw-alice",
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		})).To(Succeed())
		Eventually(doorPods, "10s").Should(BeEmpty())
	})

	It("follows a door made, moved, narrowed and deleted, its policy and its links", func() {
		links := func(g Gomega) []string {
			v := &vdiv1alpha1.VdiInstance{}
			g.Expect(k8sClient.Get(ctx, key, v)).To(Succeed())
			return v.Status.Links
		}
		link := func(urls ...string) []string {
			out := make([]string, 0, len(urls))
			for _, u := range urls {
				out = append(out, u+"/desktops/"+ns+"/"+key.Name)
			}
			return out
		}
		door := &vdiv1alpha1.VdiDoor{
			ObjectMeta: metav1.ObjectMeta{Name: "watching"},
			Spec: vdiv1alpha1.VdiDoorSpec{
				Namespace: "door-a", Namespaces: []string{ns}, PublicURL: "https://desks.example.org/",
			},
		}
		Expect(k8sClient.Create(ctx, door)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, door))).To(Succeed()) })
		// Named is not served: the door controller says served, once bound.
		Consistently(doorPods, "1s").Should(BeEmpty())
		Expect(links(Default)).To(BeEmpty())
		served(door, ns)
		Eventually(doorPods, soon).Should(ConsistOf("door-a/watching"))
		Eventually(links, soon).Should(Equal(link("https://desks.example.org")))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(door), door)).To(Succeed())
		door.Spec.Namespace = "door-b"
		door.Spec.PublicURL = "https://studio.example.org"
		Expect(k8sClient.Update(ctx, door)).To(Succeed())
		Eventually(doorPods, soon).Should(ConsistOf("door-b/watching"))
		Eventually(links, soon).Should(Equal(link("https://studio.example.org")))

		// The namespace it no longer serves hears of it too: a status
		// write, no new generation.
		served(door, "design")
		Eventually(doorPods, soon).Should(BeEmpty())
		Eventually(links, soon).Should(BeEmpty())

		served(door, "design", ns)
		Eventually(doorPods, soon).Should(ConsistOf("door-b/watching"))
		Eventually(links, soon).Should(Equal(link("https://studio.example.org")))

		By("two doors at one address: one link, the status still written; a third, sorted")
		// The twin first, and seen: every status write after it carries a
		// repeat unless the manager writes each link once.
		pods := make([]string, 1, 3)
		pods[0] = "door-b/watching"
		for _, d := range []struct{ name, url string }{
			{"twin", "https://studio.example.org/"}, {"aside", "https://aside.example.org"},
		} {
			other := &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: d.name},
				Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: "door-c", Namespaces: []string{ns}, PublicURL: d.url},
			}
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, other))).To(Succeed()) })
			served(other, ns)
			pods = append(pods, "door-c/"+d.name)
			Eventually(doorPods, soon).Should(ConsistOf(pods))
		}
		Eventually(links, soon).Should(Equal(link("https://aside.example.org", "https://studio.example.org")))
		for _, name := range []string{"twin", "aside"} {
			Expect(k8sClient.Delete(ctx, &vdiv1alpha1.VdiDoor{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		}
		Eventually(links, soon).Should(Equal(link("https://studio.example.org")))

		Expect(k8sClient.Delete(ctx, door)).To(Succeed())
		Eventually(doorPods, soon).Should(BeEmpty())
		Eventually(links, soon).Should(BeEmpty())
	})

	It("moves the endpoints with its own pod's readiness and restart", func() {
		Eventually(addresses, soon).Should(BeEmpty())
		pod := desktopPod(ns, key.Name, "watched-0", "10.128.7.1", false)
		Consistently(addresses, "1s").Should(BeEmpty())
		podUp(pod, "10.128.7.1", true)
		Eventually(addresses, soon).Should(ConsistOf("10.128.7.1"))

		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		Eventually(addresses, soon).Should(BeEmpty())
		desktopPod(ns, key.Name, "watched-1", "10.128.7.2", true)
		Eventually(addresses, soon).Should(ConsistOf("10.128.7.2"))
	})
})

// served writes what the door controller would: the namespaces a door
// serves, in its status, which the desktops' policies follow.
func served(door *vdiv1alpha1.VdiDoor, namespaces ...string) {
	GinkgoHelper()
	Eventually(func() error {
		got := &vdiv1alpha1.VdiDoor{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(door), got); err != nil {
			return err
		}
		got.Status.Namespaces = namespaces
		return k8sClient.Status().Update(ctx, got)
	}).Should(Succeed())
}
