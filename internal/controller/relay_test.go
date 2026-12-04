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
	"io"
	"path/filepath"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/relay"
	"github.com/epheo/deskube/internal/sunshine"
)

var (
	relayExecPolicyFile  = filepath.Join("..", "..", "config", "policy", "relay_exec.yaml")
	relayExecBindingFile = filepath.Join("..", "..", "config", "policy", "relay_exec_binding.yaml")
)

// managerUsername is the manager's account as config/default renders it.
func managerUsername(t interface{ Fatal(...any) }) string {
	var kustomization struct {
		Namespace  string `json:"namespace"`
		NamePrefix string `json:"namePrefix"`
	}
	if err := readManifest(filepath.Join("..", "..", "config", "default", "kustomization.yaml"), &kustomization); err != nil {
		t.Fatal(err)
	}
	account := &corev1.ServiceAccount{}
	if err := readManifest(filepath.Join("..", "..", "config", "rbac", "service_account.yaml"), account); err != nil {
		t.Fatal(err)
	}
	return "system:serviceaccount:" + kustomization.Namespace + ":" + kustomization.NamePrefix + account.Name
}

// quoted is an argv as CEL writes a list of strings.
func quoted(argv []string) string { return "['" + strings.Join(argv, "', '") + "']" }

func TestRelayExecPolicyNamesTheManager(t *testing.T) {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := readManifest(relayExecPolicyFile, policy); err != nil {
		t.Fatal(err)
	}
	if fp := policy.Spec.FailurePolicy; fp == nil || *fp != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", fp)
	}
	rules := policy.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || len(rules[0].Operations) != 1 || rules[0].Operations[0] != admissionregistrationv1.Connect ||
		len(rules[0].Resources) != 1 || rules[0].Resources[0] != "pods/exec" {
		t.Errorf("matches %+v, want CONNECT on pods/exec alone", rules)
	}
	want := "request.userInfo.username == '" + managerUsername(t) + "'"
	if c := policy.Spec.MatchConditions; len(c) != 1 || c[0].Expression != want {
		t.Errorf("match conditions %+v, want %s", c, want)
	}
	if len(policy.Spec.Validations) != 1 {
		t.Fatalf("%d validations, want one", len(policy.Spec.Validations))
	}
	rule := policy.Spec.Validations[0].Expression
	argvs := quoted(relay.Command(sunshine.PortHTTP)) + ", " + quoted(relay.Command(sunshine.PortWeb))
	for _, part := range []string{"'" + relay.Container + "'", "[" + argvs + "]", "!object.?tty.orValue(false)"} {
		if !strings.Contains(rule, part) {
			t.Errorf("the validation lacks %s: %s", part, rule)
		}
	}
}

func TestRelayContainer(t *testing.T) {
	for _, vm := range []bool{false, true} {
		vdi := &vdiv1alpha1.VdiInstance{Status: vdiv1alpha1.VdiInstanceStatus{BasePort: 47989}}
		if vm {
			vdi.Status.Isolation = vdiv1alpha1.IsolationVM
		}
		pod := &corev1.PodSpec{}
		// No browser, no bridge: the relay still runs.
		settings := &vdiv1alpha1.VdiClassSpec{Image: "i"}
		settings.Expose.Browser = ptr.To(false)
		fillPodSpec(vdi, settings, pod, nil, nil, DefaultBridgeImage, "relay@sha256:1", desktopUID)
		if len(pod.Containers) != 2 || pod.Containers[1].Name != relay.Container {
			t.Fatalf("vm %v: containers %v", vm, pod.Containers)
		}
		c := pod.Containers[1]
		if c.Image != "relay@sha256:1" || strings.Join(c.Command, " ") != relay.Binary+" "+relay.Wait {
			t.Errorf("vm %v: %s runs %v", vm, c.Image, c.Command)
		}
		if len(c.Env) != 1 || c.Env[0] != (corev1.EnvVar{Name: "DESKUBE_PORT", Value: "47989"}) {
			t.Errorf("vm %v: env %v", vm, c.Env)
		}
		sc := c.SecurityContext
		if !ptr.Deref(sc.RunAsNonRoot, false) || ptr.Deref(sc.AllowPrivilegeEscalation, true) ||
			!ptr.Deref(sc.ReadOnlyRootFilesystem, false) || len(sc.Capabilities.Drop) != 1 ||
			sc.Capabilities.Drop[0] != "ALL" || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Errorf("vm %v: not restricted: %+v", vm, sc)
		}
		want := resource.MustParse("16Mi")
		if vm {
			want = resource.MustParse("32Mi")
		}
		if got := c.Resources.Requests[corev1.ResourceMemory]; got.Cmp(want) != 0 || c.Resources.Limits.Cpu().IsZero() {
			t.Errorf("vm %v: requests %v, limits %v", vm, c.Resources.Requests, c.Resources.Limits)
		}
	}
}

func TestPodAddressOnThePrimaryNetwork(t *testing.T) {
	const projectNetwork = `{"default":{"ip_addresses":["10.128.1.156/23"],"role":"infrastructure-locked"},` +
		`"p/net":{"ip_addresses":["10.100.0.3/16","fd00::3/64"],"role":"primary"}}`
	cases := []struct {
		name, annotation string
		own              bool
		v4, v6           string
	}{
		{"a project's own network", projectNetwork, true, "10.100.0.3", "fd00::3"},
		// Whoever may patch the pod wrote it.
		{"the same, on the default network", projectNetwork, false, "10.128.0.7", "fd01::7"},
		{"the default network", `{"default":{"ip_addresses":["10.128.0.7/23"],"role":"primary"}}`, false, "10.128.0.7", "fd01::7"},
		{"no annotation", "", true, "10.128.0.7", "fd01::7"},
		{"not JSON", "{", true, "10.128.0.7", "fd01::7"},
		{"two primaries", `{"a":{"ip_addresses":["10.1.0.1/16"],"role":"primary"},` +
			`"b":{"ip_addresses":["10.2.0.1/16"],"role":"primary"}}`, true, "10.128.0.7", "fd01::7"},
	}
	for _, c := range cases {
		pod := &corev1.Pod{Status: corev1.PodStatus{
			PodIP: "10.128.0.7", PodIPs: []corev1.PodIP{{IP: "10.128.0.7"}, {IP: "fd01::7"}},
		}}
		if c.annotation != "" {
			pod.Annotations = map[string]string{ovnPodNetworks: c.annotation}
		}
		if got := podAddress(pod, discoveryv1.AddressTypeIPv4, c.own); got != c.v4 {
			t.Errorf("%s: IPv4 %q, want %q", c.name, got, c.v4)
		}
		if got := podAddress(pod, discoveryv1.AddressTypeIPv6, c.own); got != c.v6 {
			t.Errorf("%s: IPv6 %q, want %q", c.name, got, c.v6)
		}
	}
}

var _ = Describe("Endpoints on a namespace's own network", func() {
	It("name the pod's address there, and only where the namespace says so", func() {
		const (
			own   = "vdi-endpoints-own"
			plain = "vdi-endpoints-plain"
		)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: own, Labels: map[string]string{ovnOwnNetwork: ""},
		}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: plain}})).To(Succeed())
		r := &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, Relay: fakeRelay{},
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
			AdminClient: func(sunshine.Dialer, string, string) PairingClient { return &fakeSunshine{} },
		}
		networks := func(namespace string) func(*corev1.Pod) {
			return func(p *corev1.Pod) {
				p.Annotations = map[string]string{ovnPodNetworks: `{"default":{"ip_addresses":["10.128.1.9/23"],` +
					`"role":"infrastructure-locked"},"` + namespace + `/net":{"ip_addresses":["10.100.0.9/16"],"role":"primary"}}`}
			}
		}
		for ns, want := range map[string]string{own: "10.100.0.9", plain: "10.128.1.9"} {
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "o-desk", Namespace: ns},
				Spec: vdiv1alpha1.VdiInstanceSpec{
					Image:  testImage,
					Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeNone}},
				},
			})).To(Succeed())
			request := ctrl.Request{NamespacedName: client.ObjectKey{Name: "o-desk", Namespace: ns}}
			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			desktopPod(ns, "o-desk", "o-desk-0", "10.128.1.9", true, networks(ns))
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			slice := &discoveryv1.EndpointSlice{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "o-desk-bridge", Namespace: ns}, slice)).To(Succeed())
			Expect(slice.Endpoints).To(HaveExactElements(HaveField("Addresses", ConsistOf(want))), ns)
		}
	})
})

var _ = Describe("Relay exec policy", Ordered, func() {
	const (
		ns  = "vdi-relay-dial"
		pod = "desk-0"
	)
	var manager *rest.Config
	byPolicy := SatisfyAll(
		WithTransform(apierrors.IsForbidden, BeTrue()),
		MatchError(ContainSubstring("relay-exec")),
	)
	// envtest runs no kubelet: an exec admission lets through ends at the
	// pod having no node.
	pastAdmission := MatchError(ContainSubstring("does not have a host assigned"))
	exec := func(config *rest.Config, opts corev1.PodExecOptions) error {
		GinkgoHelper()
		clientset, err := kubernetes.NewForConfig(config)
		Expect(err).NotTo(HaveOccurred())
		opts.Stdout = true
		return clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).
			SubResource("exec").VersionedParams(&opts, scheme.ParameterCodec).Do(ctx).Error()
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		installPolicy(relayExecPolicyFile, relayExecBindingFile, ns)
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: pod, Namespace: ns},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: containerName, Image: testImage}, {Name: relay.Container, Image: DefaultDoorImage},
			}},
		})).To(Succeed())
		// The manager's role, as config/rbac generates it from the marker.
		role := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), role)).To(Succeed())
		role.ObjectMeta = metav1.ObjectMeta{Name: "relay-exec-manager"}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, role)
		name := managerUsername(GinkgoT())
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "relay-exec-manager"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, binding)
		user, err := testEnv.AddUser(envtest.User{Name: name}, nil)
		Expect(err).NotTo(HaveOccurred())
		manager = user.Config()
		// RBAC and the policy take effect a moment after they are created.
		Eventually(func() error {
			return exec(manager, corev1.PodExecOptions{Container: containerName, Command: relay.Command(sunshine.PortHTTP)})
		}, "20s", "200ms").Should(byPolicy)
	})

	It("lets the manager's dialer through, to either port", func() {
		dialer, err := relay.NewDialer(manager)
		Expect(err).NotTo(HaveOccurred())
		for _, port := range []string{sunshine.PortHTTP, sunshine.PortWeb} {
			conn, err := dialer.For(ns, pod).DialSunshine(ctx, port)
			Expect(err).NotTo(HaveOccurred())
			_, err = io.ReadAll(conn)
			Expect(conn.Close()).To(Succeed())
			Expect(err).To(pastAdmission, port)
			Expect(err).NotTo(MatchError(ContainSubstring("relay-exec")), port)
		}
	})

	It("refuses the manager any other container, command or a terminal", func() {
		relayHTTP := relay.Command(sunshine.PortHTTP)
		Expect(exec(manager, corev1.PodExecOptions{Container: relay.Container, Command: relayHTTP})).To(pastAdmission)
		for name, opts := range map[string]corev1.PodExecOptions{
			"the desktop's container": {Container: containerName, Command: relayHTTP},
			"the pod's first":         {Command: relayHTTP},
			"a shell":                 {Container: relay.Container, Command: []string{"/bin/sh", "-c", "id"}},
			"the container's process": {Container: relay.Container, Command: []string{relay.Binary, relay.Wait}},
			"another port":            {Container: relay.Container, Command: []string{relay.Binary, "https"}},
			"a number":                {Container: relay.Container, Command: []string{relay.Binary, "47989"}},
			"one more argument":       {Container: relay.Container, Command: append(relayHTTP, "web")},
			"a terminal":              {Container: relay.Container, Command: relayHTTP, TTY: true},
		} {
			Expect(exec(manager, opts)).To(byPolicy, name)
		}
	})

	It("leaves everyone else's exec to RBAC", func() {
		Expect(exec(cfg, corev1.PodExecOptions{Container: containerName, Command: []string{"/bin/sh"}, TTY: true})).
			To(pastAdmission)
	})
})
