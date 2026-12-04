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
	"strings"
	"time"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var _ = Describe("Watching desktops", Ordered, func() {
	const (
		ns    = "vdi-watch"
		class = "watch-gpu"
		// What Sunshine's log carries and no status or log line may.
		address, clientName = "203.0.113.77", "alice-laptop"
	)
	sessionLog := "[2026-11-28 11:00:00.500]: Info: Executing [Desktop] for " + clientName + " at " + address + "\n" +
		"[2026-11-28 11:00:01.000]: Info: [wayland] Resolution: 1920x1080\n" +
		"[2026-11-28 11:00:01.500]: Info: New streaming session started [active sessions: 1]\n" +
		"[2026-11-28 11:00:01.700]: Info: Creating encoder [libx264]\n" +
		"[2026-11-28 11:00:01.800]: Info: Streaming bitrate is 6988000\n" +
		"[2026-11-28 11:00:02.000]: Info: " + address + ": Ping Timeout\n"
	var (
		r     *VdiInstanceReconciler
		fake  *fakeSunshine
		probe *sunshine.ServerInfo
	)
	free := &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}
	busy := &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_BUSY"}

	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	instance := func(name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	pass := func(pool string) {
		GinkgoHelper()
		_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key(pool)})
		Expect(err).NotTo(HaveOccurred())
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d
	}
	getClaim := func(name string) *vdiv1alpha1.VdiClaim {
		GinkgoHelper()
		c := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key(name), c)).To(Succeed())
		return c
	}
	// envtest runs no kubelet and no deployment controller: the test plays both.
	ready := func(name string) {
		GinkgoHelper()
		instance(name)
		desktopPod(ns, name, name+"-0", "10.128.0.11", true)
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		probe = free
		instance(name)
		Expect(desktop(name).Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		c := &vdiv1alpha1.VdiClass{
			ObjectMeta: metav1.ObjectMeta{Name: class},
			Spec: vdiv1alpha1.VdiClassSpec{
				Image: testImage,
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"), "nvidia.com/gpu.shared": resource.MustParse("1"),
				}},
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
			},
		}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, c)
		fake = &fakeSunshine{log: sessionLog}
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				if probe == nil {
					return nil, errors.New("connection refused")
				}
				return probe, nil
			},
			AdminClient: func(sunshine.Dialer, string, string) PairingClient { return fake },
		}
	})

	It("reports the GPU resources its class or its own resources request", func() {
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "desk", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{ClassName: class, Expose: vdiv1alpha1.ExposeSpec{Host: "desk.example.org"}},
		})).To(Succeed())
		instance("desk")
		Expect(desktop("desk").Status.GPU).To(Equal(corev1.ResourceList{"nvidia.com/gpu.shared": resource.MustParse("1")}))

		set := func(res corev1.ResourceRequirements) {
			d := desktop("desk")
			d.Spec.Resources = res
			Expect(k8sClient.Update(ctx, d)).To(Succeed())
			instance("desk")
		}
		set(corev1.ResourceRequirements{
			Limits:   corev1.ResourceList{"amd.com/gpu": resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")},
			Requests: corev1.ResourceList{"amd.com/gpu": resource.MustParse("2")},
		})
		Expect(desktop("desk").Status.GPU).To(Equal(corev1.ResourceList{"amd.com/gpu": resource.MustParse("2")}))
		set(corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}})
		Expect(desktop("desk").Status.GPU).To(BeNil())
	})

	It("stamps a session and reads its stream once, and drops both when it ends", func() {
		ready("desk")
		d := desktop("desk")
		Expect(d.Status.SessionSince).To(BeNil())
		Expect(d.Status.Stream).To(BeNil())

		var logs strings.Builder
		logged := logf.IntoContext(ctx, funcr.New(func(prefix, args string) {
			logs.WriteString(prefix + " " + args + "\n")
		}, funcr.Options{Verbosity: 9}))
		probe = busy
		_, err := r.Reconcile(logged, ctrl.Request{NamespacedName: key("desk")})
		Expect(err).NotTo(HaveOccurred())
		d = desktop("desk")
		Expect(d.Status.SessionSince.Time).To(BeTemporally("~", time.Now(), 10*time.Second))
		Expect(d.Status.Stream).To(Equal(&vdiv1alpha1.StreamStatus{
			Encoder: "libx264", Bitrate: 6988000, Width: 1920, Height: 1080,
		}))
		since := d.Status.SessionSince
		instance("desk")
		Expect(desktop("desk").Status.SessionSince).To(Equal(since))
		Expect(fake.streamReads).To(Equal(1))

		status, err := json.Marshal(desktop("desk").Status)
		Expect(err).NotTo(HaveOccurred())
		for _, leaked := range []string{address, clientName} {
			Expect(string(status)).NotTo(ContainSubstring(leaked))
			Expect(logs.String()).NotTo(ContainSubstring(leaked))
		}

		probe = free
		instance("desk")
		d = desktop("desk")
		Expect(d.Status.SessionSince).To(BeNil())
		Expect(d.Status.Stream).To(BeNil())
	})

	It("says when a claim will be released, as its release reads it", func() {
		pool := &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: "lab", Namespace: ns},
			Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: class, Seats: 2, ReleaseAfter: &metav1.Duration{Duration: time.Hour}},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "kim", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "lab", User: "kim"},
		})).To(Succeed())
		pass("lab")
		// Wanted running and not Ready yet: nothing releases it.
		Expect(getClaim("kim").Status.ReleaseAt).To(BeNil())

		d := desktop("lab-kim")
		d.Spec.Expose.Host = "lab.example.org"
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		ready("lab-kim")
		pass("lab")
		c := getClaim("kim")
		Expect(c.Status.ReleaseAt).NotTo(BeNil())
		at, counting := releaseAt(c, c.Status.LastUsed, desktop("lab-kim"), time.Hour)
		Expect(counting).To(BeTrue())
		Expect(c.Status.ReleaseAt.Time).To(BeTemporally("==", at))
		Expect(at).To(BeTemporally("~", time.Now().Add(time.Hour), time.Minute))

		// A session holds the clock.
		probe = busy
		instance("lab-kim")
		pass("lab")
		Expect(getClaim("kim").Status.ReleaseAt).To(BeNil())

		probe = free
		instance("lab-kim")
		pass("lab")
		Expect(getClaim("kim").Status.ReleaseAt).NotTo(BeNil())
		Expect(k8sClient.Get(ctx, key("lab"), pool)).To(Succeed())
		pool.Spec.ReleaseAfter = nil
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		pass("lab")
		Expect(getClaim("kim").Status.ReleaseAt).To(BeNil())
	})
})
