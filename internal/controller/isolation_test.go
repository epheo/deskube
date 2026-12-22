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
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

func vmResources(cpuLimit, memoryRequest, memoryLimit string) corev1.ResourceRequirements {
	res := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
	if cpuLimit != "" {
		res.Limits[corev1.ResourceCPU] = resource.MustParse(cpuLimit)
	}
	if memoryRequest != "" {
		res.Requests[corev1.ResourceMemory] = resource.MustParse(memoryRequest)
	}
	if memoryLimit != "" {
		res.Limits[corev1.ResourceMemory] = resource.MustParse(memoryLimit)
	}
	return res
}

// Each setting a VM cannot honour is named, with what an admin does.
func TestVMRefusal(t *testing.T) {
	gpu := vmResources("2", "", "4Gi")
	gpu.Limits["nvidia.com/gpu"] = resource.MustParse("1")
	for _, tc := range []struct {
		name     string
		settings vdiv1alpha1.VdiClassSpec
		pooled   bool
		want     []string
	}{
		{"limits alone", vdiv1alpha1.VdiClassSpec{Resources: vmResources("2", "", "4Gi")}, false, nil},
		{"request at the limit", vdiv1alpha1.VdiClassSpec{Resources: vmResources("2", "4Gi", "4Gi")}, false, nil},
		{"no cpu limit", vdiv1alpha1.VdiClassSpec{Resources: vmResources("", "4Gi", "4Gi")}, false,
			[]string{"sets resources.limits cpu and memory on the desktop or its class"}},
		{"no memory limit", vdiv1alpha1.VdiClassSpec{Resources: vmResources("2", "", "")}, false,
			[]string{"resources.limits cpu and memory"}},
		{"request below the limit", vdiv1alpha1.VdiClassSpec{Resources: vmResources("2", "2Gi", "4Gi")}, true,
			[]string{"sets the memory request to the limit on its class"}},
		{"sandboxes", vdiv1alpha1.VdiClassSpec{
			NestedSandboxes: ptr.To(true), Resources: vmResources("2", "", "4Gi"),
		}, false, []string{"unsets nestedSandboxes"}},
		{"a GPU", vdiv1alpha1.VdiClassSpec{Resources: gpu}, false, []string{"removes nvidia.com/gpu from resources"}},
	} {
		got := vmRefusal(&tc.settings, tc.pooled)
		if len(tc.want) == 0 && got != "" {
			t.Errorf("%s: refused, %q", tc.name, got)
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q, want %q in it", tc.name, got, w)
			}
		}
	}
}

var _ = Describe("VM desktops", Ordered, func() {
	const ns = "vdi-isolation"
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	runtimeClass := func(name string, labels map[string]string) *nodev1.RuntimeClass {
		rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Handler: "kata"}
		Expect(k8sClient.Create(ctx, rc)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, rc))).To(Succeed()) })
		return rc
	}
	desktop := func(name string, base int32, spec vdiv1alpha1.VdiInstanceSpec) {
		spec.Expose.BasePort = base
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
		})).To(Succeed())
	}
	status := func(g Gomega, name string) vdiv1alpha1.VdiInstanceStatus {
		vdi := &vdiv1alpha1.VdiInstance{}
		g.Expect(k8sClient.Get(ctx, key(name), vdi)).To(Succeed())
		return vdi.Status
	}
	condition := func(g Gomega, name, conditionType string) metav1.Condition {
		c := meta.FindStatusCondition(status(g, name).Conditions, conditionType)
		g.Expect(c).NotTo(BeNil(), conditionType)
		return *c
	}
	deployment := func(g Gomega, name string) *appsv1.Deployment {
		dep := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		return dep
	}
	vmLabel := map[string]string{vdiv1alpha1.IsolationLabel: vdiv1alpha1.IsolationVM}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		// A running manager: the RuntimeClass watch and its indexes are what wake a desktop.
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  scheme.Scheme,
			Cache:   cache.Options{ByObject: CacheByObject(), DefaultNamespaces: map[string]cache.Config{ns: {}}},
			Metrics: metricsserver.Options{BindAddress: "0"},
			// The class specs start one too.
			Controller: config.Controller{SkipNameValidation: ptr.To(true)},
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
	})

	It("takes its tier from its class's RuntimeClass label, set later too", func() {
		rc := runtimeClass("vm-kata", nil)
		c := &vdiv1alpha1.VdiClass{ObjectMeta: metav1.ObjectMeta{Name: "vm-office"}, Spec: vdiv1alpha1.VdiClassSpec{
			Image:     testImage,
			Resources: vmResources("2", "4Gi", "4Gi"),
			Placement: &vdiv1alpha1.Placement{RuntimeClassName: ptr.To("vm-kata")},
		}}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, c))).To(Succeed()) })
		// Stopped: nothing but the RuntimeClass watch wakes it.
		desktop("tiered", 31200, vdiv1alpha1.VdiInstanceSpec{ClassName: "vm-office", Running: ptr.To(false)})

		// Unlabeled, kata or not, it is a container runtime to DeskuBe.
		Eventually(func(g Gomega) {
			g.Expect(status(g, "tiered").Isolation).To(Equal(vdiv1alpha1.IsolationContainer))
			seccomp := condition(g, "tiered", ConditionSeccompFiltered)
			g.Expect(seccomp.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(seccomp.Reason).To(Equal(seccompRuntimeDefault))
			bridge := podContainer(&deployment(g, "tiered").Spec.Template.Spec, bridgeName)
			g.Expect(bridge.Resources.Requests.Memory().String()).To(Equal("32Mi"))
		}, "10s", "100ms").Should(Succeed())

		rc.Labels = vmLabel
		Expect(k8sClient.Update(ctx, rc)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(status(g, "tiered").Isolation).To(Equal(vdiv1alpha1.IsolationVM))
			seccomp := condition(g, "tiered", ConditionSeccompFiltered)
			g.Expect(seccomp.Status).To(Equal(metav1.ConditionUnknown))
			g.Expect(seccomp.Reason).To(Equal(seccompVMBoundary))
			pod := deployment(g, "tiered").Spec.Template.Spec
			g.Expect(pod.RuntimeClassName).To(HaveValue(Equal("vm-kata")))
			g.Expect(pod.HostUsers).To(BeNil())
			g.Expect(pod.ServiceAccountName).To(BeEmpty())
			g.Expect(pod.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
			desk, bridge := podContainer(&pod, containerName), podContainer(&pod, bridgeName)
			g.Expect(desk.SecurityContext.ProcMount).To(BeNil())
			// The pod's memory request is its limit, the bridge's included.
			g.Expect(bridge.Resources.Requests.Memory().Cmp(*bridge.Resources.Limits.Memory())).To(BeZero())
		}, "10s", "100ms").Should(Succeed())
	})

	It("waits for a missing RuntimeClass, without naming it, and starts once it exists", func() {
		desktop("unplaced", 31232, vdiv1alpha1.VdiInstanceSpec{
			Image: testImage, Placement: &vdiv1alpha1.Placement{RuntimeClassName: ptr.To("vm-later")},
		})
		Eventually(func(g Gomega) {
			g.Expect(status(g, "unplaced").Phase).To(Equal(vdiv1alpha1.PhaseProvisioning))
			ready := condition(g, "unplaced", ConditionPodReady)
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(reasonRuntimeClassNotFound))
			g.Expect(ready.Message).NotTo(ContainSubstring("vm-later"))
			g.Expect(condition(g, "unplaced", ConditionReady).Reason).To(Equal(reasonRuntimeClassNotFound))
		}, "10s", "100ms").Should(Succeed())
		Expect(status(Default, "unplaced").BasePort).To(BeZero())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("unplaced"), &appsv1.Deployment{}))).To(BeTrue())

		// Nothing requeues it: the RuntimeClass watch wakes it.
		runtimeClass("vm-later", nil)
		Eventually(func(g Gomega) {
			g.Expect(deployment(g, "unplaced").Spec.Template.Spec.RuntimeClassName).To(HaveValue(Equal("vm-later")))
			g.Expect(status(g, "unplaced").Isolation).To(Equal(vdiv1alpha1.IsolationContainer))
		}, "10s", "100ms").Should(Succeed())
	})

	It("refuses what a VM cannot honour, and leaves the pod as it is until stopped", func() {
		runtimeClass("vm-strict", vmLabel)
		place := &vdiv1alpha1.Placement{RuntimeClassName: ptr.To("vm-strict")}
		desktop("sandboxed", 31264, vdiv1alpha1.VdiInstanceSpec{
			Image: testImage, Placement: place, NestedSandboxes: ptr.To(true), Resources: vmResources("2", "", "4Gi"),
		})
		Eventually(func(g Gomega) {
			g.Expect(status(g, "sandboxed").Phase).To(Equal(vdiv1alpha1.PhaseFailed))
			g.Expect(status(g, "sandboxed").Isolation).To(Equal(vdiv1alpha1.IsolationVM))
			ready := condition(g, "sandboxed", ConditionPodReady)
			g.Expect(ready.Reason).To(Equal(reasonVMSettingsRefused))
			g.Expect(ready.Message).To(ContainSubstring("nestedSandboxes"))
		}, "10s", "100ms").Should(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("sandboxed"), &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("sandboxed-sandbox"), &corev1.ServiceAccount{}))).To(BeTrue())

		desktop("sized", 31296, vdiv1alpha1.VdiInstanceSpec{
			Image: testImage, Placement: place, Resources: vmResources("2", "", "4Gi"),
		})
		var before *appsv1.Deployment
		Eventually(func(g Gomega) {
			g.Expect(status(g, "sized").Isolation).To(Equal(vdiv1alpha1.IsolationVM))
			before = deployment(g, "sized")
			g.Expect(*before.Spec.Replicas).To(Equal(int32(1)))
		}, "10s", "100ms").Should(Succeed())

		// The manager writes its status meanwhile: a conflict is read again.
		change := func(edit func(*vdiv1alpha1.VdiInstanceSpec)) {
			GinkgoHelper()
			Eventually(func() error {
				vdi := &vdiv1alpha1.VdiInstance{}
				if err := k8sClient.Get(ctx, key("sized"), vdi); err != nil {
					return err
				}
				edit(&vdi.Spec)
				return k8sClient.Update(ctx, vdi)
			}, "10s", "100ms").Should(Succeed())
		}
		change(func(spec *vdiv1alpha1.VdiInstanceSpec) { spec.Resources = vmResources("", "2Gi", "4Gi") })
		Eventually(func(g Gomega) {
			g.Expect(status(g, "sized").Phase).To(Equal(vdiv1alpha1.PhaseFailed))
			ready := condition(g, "sized", ConditionPodReady)
			g.Expect(ready.Reason).To(Equal(reasonVMSettingsRefused))
			g.Expect(ready.Message).To(ContainSubstring("limits cpu and memory"))
		}, "10s", "100ms").Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(deployment(g, "sized").ResourceVersion).To(Equal(before.ResourceVersion))
		}, "1s", "100ms").Should(Succeed())

		change(func(spec *vdiv1alpha1.VdiInstanceSpec) { spec.Running = ptr.To(false) })
		Eventually(func(g Gomega) {
			g.Expect(*deployment(g, "sized").Spec.Replicas).To(BeZero())
			g.Expect(podContainer(&deployment(g, "sized").Spec.Template.Spec, containerName).Resources).
				To(Equal(before.Spec.Template.Spec.Containers[0].Resources))
		}, "10s", "100ms").Should(Succeed())
	})
})
