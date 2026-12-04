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
	"errors"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var _ = Describe("Desktop classes", Ordered, func() {
	const ns = "vdi-class"
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	// Pinned high, below the pairing and cache specs: others count on the first windows.
	desktop := func(name string, base int32, spec vdiv1alpha1.VdiInstanceSpec) {
		spec.Expose.BasePort = base
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
		})).To(Succeed())
	}
	class := func(name string, spec vdiv1alpha1.VdiClassSpec) {
		c := &vdiv1alpha1.VdiClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, c))).To(Succeed()) })
	}
	pod := func(g Gomega, name string) corev1.PodSpec {
		dep := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		return dep.Spec.Template.Spec
	}
	container := func(g Gomega, name string) corev1.Container { return pod(g, name).Containers[0] }
	gpuNodes := &vdiv1alpha1.Placement{
		NodeSelector: map[string]string{"gpu": "yes"},
		Tolerations:  []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a", "b"}}},
			}}},
		}},
		PriorityClassName: "desktops",
		RuntimeClassName:  ptr.To("gpu"),
	}
	env := func(c corev1.Container) map[string]string {
		vars := map[string]string{}
		for _, e := range c.Env {
			vars[e.Name] = e.Value
		}
		return vars
	}
	webPublished := func(g Gomega, name string) bool {
		svc := &corev1.Service{}
		g.Expect(k8sClient.Get(ctx, key(name), svc)).To(Succeed())
		for _, p := range svc.Spec.Ports {
			if p.Name == "web" {
				return true
			}
		}
		return false
	}
	webOpenToAll := func(g Gomega, name string) bool {
		vdi := &vdiv1alpha1.VdiInstance{}
		g.Expect(k8sClient.Get(ctx, key(name), vdi)).To(Succeed())
		policy := &networkingv1.NetworkPolicy{}
		g.Expect(k8sClient.Get(ctx, key(name), policy)).To(Succeed())
		for _, rule := range policy.Spec.Ingress {
			for _, p := range rule.Ports {
				if len(rule.From) == 0 && p.Port.IntVal == vdi.Status.BasePort+sunshine.OffsetWeb {
					return true
				}
			}
		}
		return false
	}
	home := func(g Gomega, name string) corev1.PersistentVolumeClaimSpec {
		pvc := &corev1.PersistentVolumeClaim{}
		g.Expect(k8sClient.Get(ctx, key(name+"-home"), pvc)).To(Succeed())
		return pvc.Spec
	}
	version := func(name string) string {
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		return dep.ResourceVersion
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		// A running manager, so the class watch and its index are the ones in use.
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: scheme.Scheme,
			// The desktops of other specs are theirs to reconcile.
			Cache:   cache.Options{ByObject: CacheByObject(), DefaultNamespaces: map[string]cache.Config{ns: {}}},
			Metrics: metricsserver.Options{BindAddress: "0"},
		})
		Expect(err).NotTo(HaveOccurred())
		r := &VdiInstanceReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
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

		// gpuNodes names it: a desktop waits for a RuntimeClass that does not exist.
		gpu := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Handler: "nvidia"}
		Expect(k8sClient.Create(ctx, gpu)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, gpu))).To(Succeed()) })
		class("office", vdiv1alpha1.VdiClassSpec{
			Image: "registry.example/office:1",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("2Gi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
			},
			Home:      vdiv1alpha1.HomeSpec{Size: resource.MustParse("10Gi"), StorageClassName: ptr.To("classy")},
			Expose:    vdiv1alpha1.ClassExposeSpec{WebUI: ptr.To(true)},
			Stream:    vdiv1alpha1.StreamSpec{KeyboardLayout: "de"},
			Placement: gpuNodes,
		})
	})

	It("refuses an instance with neither image nor className, and a class without an image", func() {
		err := k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "nothing", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{Owner: "alice"},
		}, client.DryRunAll)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring("needs image or className")))

		bare := &unstructured.Unstructured{}
		bare.SetGroupVersionKind(vdiv1alpha1.GroupVersion.WithKind("VdiInstance"))
		bare.SetName("bare")
		bare.SetNamespace(ns)
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, bare, client.DryRunAll))).To(BeTrue())

		err = k8sClient.Create(ctx, &vdiv1alpha1.VdiClass{ObjectMeta: metav1.ObjectMeta{Name: "imageless"}}, client.DryRunAll)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
	})

	It("accepts the samples", func() {
		samples := filepath.Join("..", "..", "config", "samples")
		sampleClass := &vdiv1alpha1.VdiClass{}
		Expect(readManifest(filepath.Join(samples, "vdi_v1alpha1_vdiclass.yaml"), sampleClass)).To(Succeed())
		Expect(k8sClient.Create(ctx, sampleClass, client.DryRunAll)).To(Succeed())
		sample := &vdiv1alpha1.VdiInstance{}
		Expect(readManifest(filepath.Join(samples, "vdi_v1alpha1_vdiinstance.yaml"), sample)).To(Succeed())
		Expect(sample.Spec.ClassName).To(Equal(sampleClass.Name))
		sample.Namespace = ns
		Expect(k8sClient.Create(ctx, sample, client.DryRunAll)).To(Succeed())
	})

	It("gives an instance that names only a class the class's settings", func() {
		desktop("office-a", 32672, vdiv1alpha1.VdiInstanceSpec{ClassName: "office"})
		desktop("office-b", 32640, vdiv1alpha1.VdiInstanceSpec{ClassName: "office"})
		for _, name := range []string{"office-a", "office-b"} {
			Eventually(func(g Gomega) {
				c := container(g, name)
				g.Expect(c.Image).To(Equal("registry.example/office:1"))
				g.Expect(c.Resources.Requests.Cpu().String()).To(Equal("1"))
				g.Expect(c.Resources.Requests.Memory().String()).To(Equal("2Gi"))
				g.Expect(c.Resources.Limits.Memory().String()).To(Equal("2Gi"))
				g.Expect(env(c)).To(HaveKeyWithValue("DESKUBE_KEYBOARD_LAYOUT", "de"))
				g.Expect(env(c)).To(HaveKeyWithValue("DESKUBE_WEB_UI_ALLOWED", "wan"))
				g.Expect(webPublished(g, name)).To(BeTrue())
				g.Expect(webOpenToAll(g, name)).To(BeTrue())
				pvc := home(g, name)
				g.Expect(pvc.Resources.Requests.Storage().String()).To(Equal("10Gi"))
				g.Expect(pvc.StorageClassName).To(HaveValue(Equal("classy")))
				p := pod(g, name)
				g.Expect(p.NodeSelector).To(Equal(gpuNodes.NodeSelector))
				g.Expect(p.Tolerations).To(Equal(gpuNodes.Tolerations))
				g.Expect(p.Affinity).To(Equal(gpuNodes.Affinity))
				g.Expect(p.PriorityClassName).To(Equal("desktops"))
				g.Expect(p.RuntimeClassName).To(HaveValue(Equal("gpu")))
			}, "10s", "100ms").Should(Succeed(), name)
		}
		vdi := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key("office-a"), vdi)).To(Succeed())
		Expect(vdi.Spec.Image).To(BeEmpty())
	})

	It("exposes a desktop the way its class says", func() {
		class("remote", vdiv1alpha1.VdiClassSpec{
			Image:  "registry.example/remote:1",
			Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
		})
		desktop("remote-a", 0, vdiv1alpha1.VdiInstanceSpec{ClassName: "remote"})
		Eventually(func(g Gomega) {
			svc := &corev1.Service{}
			g.Expect(k8sClient.Get(ctx, key("remote-a"), svc)).To(Succeed())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
			g.Expect(svc.Spec.AllocateLoadBalancerNodePorts).To(HaveValue(BeFalse()))
			vdi := &vdiv1alpha1.VdiInstance{}
			g.Expect(k8sClient.Get(ctx, key("remote-a"), vdi)).To(Succeed())
			g.Expect(vdi.Status.BasePort).To(Equal(int32(ownAddressBasePort)))
		}, "10s", "100ms").Should(Succeed())
	})

	It("lets a field the instance sets win over the class's", func() {
		desktop("own", 32608, vdiv1alpha1.VdiInstanceSpec{
			ClassName: "office",
			Image:     "registry.example/own:1",
			// Taken whole: no memory from the class.
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")},
			},
			// Merged by field: the storage class stays the class's.
			Home:   vdiv1alpha1.HomeSpec{Size: resource.MustParse("5Gi")},
			Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{WebUI: ptr.To(false)}},
			Stream: vdiv1alpha1.StreamSpec{KeyboardLayout: "fr"},
			// Whole by field: no gpu key, the class's tolerations.
			Placement: &vdiv1alpha1.Placement{NodeSelector: map[string]string{"zone": "a"}},
		})
		Eventually(func(g Gomega) {
			c := container(g, "own")
			g.Expect(c.Image).To(Equal("registry.example/own:1"))
			g.Expect(c.Resources.Requests).To(HaveLen(1))
			g.Expect(c.Resources.Requests.Cpu().String()).To(Equal("3"))
			g.Expect(c.Resources.Limits).To(BeEmpty())
			g.Expect(env(c)).To(HaveKeyWithValue("DESKUBE_KEYBOARD_LAYOUT", "fr"))
			g.Expect(env(c)).To(HaveKeyWithValue("DESKUBE_WEB_UI_ALLOWED", "lan"))
			g.Expect(webPublished(g, "own")).To(BeFalse())
			g.Expect(webOpenToAll(g, "own")).To(BeFalse())
			pvc := home(g, "own")
			g.Expect(pvc.Resources.Requests.Storage().String()).To(Equal("5Gi"))
			g.Expect(pvc.StorageClassName).To(HaveValue(Equal("classy")))
			p := pod(g, "own")
			g.Expect(p.NodeSelector).To(Equal(map[string]string{"zone": "a"}))
			g.Expect(p.Tolerations).To(Equal(gpuNodes.Tolerations))
			g.Expect(p.PriorityClassName).To(Equal("desktops"))
		}, "10s", "100ms").Should(Succeed())
	})

	It("reports the web UI its class publishes, and none when the instance turns it off", func() {
		// A host of its own: these specs may run before any node exists.
		desktop("office-web", 32384, vdiv1alpha1.VdiInstanceSpec{
			ClassName: "office", Expose: vdiv1alpha1.ExposeSpec{Host: "web.example.org"},
		})
		desktop("office-dark", 32352, vdiv1alpha1.VdiInstanceSpec{
			ClassName: "office", Expose: vdiv1alpha1.ExposeSpec{
				Host: "dark.example.org", ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{WebUI: ptr.To(false)},
			},
		})
		Eventually(func(g Gomega) {
			vdi := &vdiv1alpha1.VdiInstance{}
			g.Expect(k8sClient.Get(ctx, key("office-web"), vdi)).To(Succeed())
			g.Expect(vdi.Status.WebUI).To(Equal("https://web.example.org:32385"))
			g.Expect(k8sClient.Get(ctx, key("office-dark"), vdi)).To(Succeed())
			g.Expect(vdi.Status.Address).To(Equal("dark.example.org:32352"))
			g.Expect(vdi.Status.WebUI).To(BeEmpty())
		}, "10s", "100ms").Should(Succeed())
	})

	It("keeps a desktop whose class is missing from starting, and starts it once the class exists", func() {
		desktop("waiting", 32576, vdiv1alpha1.VdiInstanceSpec{ClassName: "later"})
		vdi := &vdiv1alpha1.VdiInstance{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key("waiting"), vdi)).To(Succeed())
			g.Expect(vdi.Status.Phase).To(Equal(vdiv1alpha1.PhaseProvisioning))
			ready := meta.FindStatusCondition(vdi.Status.Conditions, ConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal("ClassNotFound"))
			g.Expect(ready.Message).To(ContainSubstring("later"))
		}, "10s", "100ms").Should(Succeed())
		Expect(vdi.Status.BasePort).To(BeZero())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("waiting"), &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("waiting"), &corev1.Service{}))).To(BeTrue())

		// Nothing requeues a desktop without its class: the class watch wakes it.
		class("later", vdiv1alpha1.VdiClassSpec{Image: "registry.example/later:1"})
		Eventually(func(g Gomega) {
			g.Expect(container(g, "waiting").Image).To(Equal("registry.example/later:1"))
		}, "10s", "100ms").Should(Succeed())
		Expect(k8sClient.Get(ctx, key("waiting"), vdi)).To(Succeed())
		Expect(vdi.Status.BasePort).To(Equal(int32(32576)))
	})

	It("carries a class change to every desktop that takes it, and to no other", func() {
		desktop("plain", 32544, vdiv1alpha1.VdiInstanceSpec{Image: testImage})
		Eventually(func(g Gomega) { g.Expect(container(g, "plain").Image).To(Equal(testImage)) }, "10s", "100ms").Should(Succeed())
		plain := pod(Default, "plain")
		Expect(plain.NodeSelector).To(BeNil())
		Expect(plain.Tolerations).To(BeNil())
		Expect(plain.Affinity).To(BeNil())
		Expect(plain.PriorityClassName).To(BeEmpty())
		Expect(plain.RuntimeClassName).To(BeNil())
		untouched := map[string]string{}
		for _, name := range []string{"own", "waiting", "plain"} {
			untouched[name] = version(name)
		}

		office := &vdiv1alpha1.VdiClass{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "office"}, office)).To(Succeed())
		office.Spec.Image = "registry.example/office:2"
		Expect(k8sClient.Update(ctx, office)).To(Succeed())

		for _, name := range []string{"office-a", "office-b"} {
			Eventually(func(g Gomega) {
				g.Expect(container(g, name).Image).To(Equal("registry.example/office:2"))
			}, "10s", "100ms").Should(Succeed(), name)
		}
		Consistently(func(g Gomega) {
			for name, rv := range untouched {
				dep := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
				g.Expect(dep.ResourceVersion).To(Equal(rv), name)
			}
		}, "2s", "200ms").Should(Succeed())
	})

	It("wakes a pool for its claims, its class and its desktops", func() {
		claimStatus := func() vdiv1alpha1.VdiClaimStatus {
			c := &vdiv1alpha1.VdiClaim{}
			Expect(k8sClient.Get(ctx, key("wired"), c)).To(Succeed())
			return c.Status
		}
		pool := &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: "wired", Namespace: ns},
			Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: "wired", Seats: 1},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		claim := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "wired", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "wired", User: "wendy"},
		}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
		Eventually(claimStatus, "10s", "100ms").Should(HaveField("Message", "VdiClass wired does not exist"))

		// No node port window: other specs count on the first ones.
		class("wired", vdiv1alpha1.VdiClassSpec{
			Image: testImage, Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
		})
		Eventually(claimStatus, "10s", "100ms").Should(HaveField("DesktopName", "wired-wendy"))
		// The instance controller takes the pool's desktop as any other.
		Eventually(func() error {
			return k8sClient.Get(ctx, key("wired-wendy-home"), &corev1.PersistentVolumeClaim{})
		}, "10s", "100ms").Should(Succeed())

		// Deleted by hand, the desktop is made again: the claim still asks.
		desktop := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key("wired-wendy"), desktop)).To(Succeed())
		Expect(k8sClient.Delete(ctx, desktop)).To(Succeed())
		Eventually(func(g Gomega) {
			again := &vdiv1alpha1.VdiInstance{}
			g.Expect(k8sClient.Get(ctx, key("wired-wendy"), again)).To(Succeed())
			g.Expect(again.UID).NotTo(Equal(desktop.UID))
		}, "10s", "100ms").Should(Succeed())

		// Given back, it is deleted in the foreground. envtest runs no
		// garbage collector: the test takes its finalizer off.
		Expect(k8sClient.Delete(ctx, claim)).To(Succeed())
		Eventually(func(g Gomega) {
			leaving := &vdiv1alpha1.VdiInstance{}
			g.Expect(k8sClient.Get(ctx, key("wired-wendy"), leaving)).To(Succeed())
			g.Expect(leaving.Finalizers).To(ConsistOf(metav1.FinalizerDeleteDependents))
			leaving.Finalizers = nil
			g.Expect(k8sClient.Update(ctx, leaving)).To(Succeed())
		}, "10s", "100ms").Should(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key("wired-wendy"), &vdiv1alpha1.VdiInstance{}))
		}, "10s", "100ms").Should(BeTrue())

		claim = &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "wired", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "wired", User: "wendy"},
		}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
		Eventually(claimStatus, "10s", "100ms").Should(HaveField("Phase", vdiv1alpha1.ClaimBound))
		// No deletion policy here: the claim still holds its desktop.
		Expect(k8sClient.Delete(ctx, pool)).To(Succeed())
		// The claim stays while its desktop does. envtest runs no garbage
		// collector: the test plays it.
		Eventually(claimStatus, "10s", "100ms").Should(HaveField("Message", "VdiPool wired does not exist"))
		Expect(k8sClient.Get(ctx, key("wired-wendy"), desktop)).To(Succeed())
		Expect(metav1.IsControlledBy(desktop, pool)).To(BeTrue())
		Expect(k8sClient.Delete(ctx, desktop)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key("wired"), &vdiv1alpha1.VdiClaim{}))
		}, "10s", "100ms").Should(BeTrue())
	})

	It("needs patch on classes for the finalizer, not update", func() {
		role := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), role)).To(Succeed())
		role.Name = "class-check-manager"
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, role)
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: role.Name}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		}
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, binding)
		user, err := testEnv.AddUser(envtest.User{Name: role.Name}, nil)
		Expect(err).NotTo(HaveOccurred())
		manager, err := client.New(user.Config(), client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		// Its own finalizer would be the class controller's to remove.
		const other = "example.com/check"
		class("rbac-check", vdiv1alpha1.VdiClassSpec{Image: testImage})
		c := &vdiv1alpha1.VdiClass{}
		Eventually(func(g Gomega) {
			g.Expect(manager.Get(ctx, client.ObjectKey{Name: "rbac-check"}, c)).To(Succeed())
			patch := client.MergeFromWithOptions(c.DeepCopy(), client.MergeFromWithOptimisticLock{})
			controllerutil.AddFinalizer(c, other)
			g.Expect(manager.Patch(ctx, c, patch)).To(Succeed())
		}, "10s", "100ms").Should(Succeed())
		Expect(apierrors.IsForbidden(manager.Update(ctx, c))).To(BeTrue())
		patch := client.MergeFromWithOptions(c.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.RemoveFinalizer(c, other)
		Expect(manager.Patch(ctx, c, patch)).To(Succeed())
	})

	It("keeps a class while a desktop names it", func() {
		classKey := func(name string) client.ObjectKey { return client.ObjectKey{Name: name} }
		class("left", vdiv1alpha1.VdiClassSpec{Image: "registry.example/left:1"})
		class("emptied", vdiv1alpha1.VdiClassSpec{Image: "registry.example/emptied:1"})
		desktop("leaves", 32512, vdiv1alpha1.VdiInstanceSpec{ClassName: "left"})
		desktop("goes", 32480, vdiv1alpha1.VdiInstanceSpec{ClassName: "emptied"})
		for _, name := range []string{"left", "emptied"} {
			c := &vdiv1alpha1.VdiClass{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, classKey(name), c)).To(Succeed())
				g.Expect(c.Finalizers).To(ContainElement(classInUse))
			}, "10s", "100ms").Should(Succeed(), name)
			Expect(k8sClient.Delete(ctx, c)).To(Succeed())
		}
		Consistently(func(g Gomega) {
			for _, name := range []string{"left", "emptied"} {
				c := &vdiv1alpha1.VdiClass{}
				g.Expect(k8sClient.Get(ctx, classKey(name), c)).To(Succeed(), name)
				g.Expect(c.DeletionTimestamp).NotTo(BeNil(), name)
			}
		}, "1s", "100ms").Should(Succeed())

		leaves := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key("leaves"), leaves)).To(Succeed())
		leaves.Spec.ClassName = "office"
		Expect(k8sClient.Update(ctx, leaves)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, classKey("left"), &vdiv1alpha1.VdiClass{}))
		}, "10s", "100ms").Should(BeTrue())

		goes := &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: "goes", Namespace: ns}}
		Expect(k8sClient.Delete(ctx, goes)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, classKey("emptied"), &vdiv1alpha1.VdiClass{}))
		}, "10s", "100ms").Should(BeTrue())
	})
})
