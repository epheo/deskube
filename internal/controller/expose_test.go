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
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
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

func TestResolveNoneKeepsTheWebUIOff(t *testing.T) {
	vdi := &vdiv1alpha1.VdiInstance{Spec: vdiv1alpha1.VdiInstanceSpec{ClassName: "c"}}
	vdi.Spec.Expose.WebUI = ptr.To(true)
	class := &vdiv1alpha1.VdiClass{Spec: vdiv1alpha1.VdiClassSpec{
		Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeNone, WebUI: ptr.To(true)},
	}}
	if got := resolve(vdi, class).Expose.WebUI; ptr.Deref(got, false) {
		t.Errorf("webUI %v under None, want off", *got)
	}
	class.Spec.Expose.Type = vdiv1alpha1.ExposeNodePort
	if got := resolve(vdi, class).Expose.WebUI; !ptr.Deref(got, false) {
		t.Error("webUI off under NodePort, want on")
	}
}

func TestReportNetworkUnderNone(t *testing.T) {
	r := &VdiInstanceReconciler{}
	for name, c := range map[string]struct {
		browser *bool
		wayIn   bool
		reason  string
	}{
		"the door's browser": {nil, true, reasonDoorOnly},
		"no browser":         {ptr.To(false), false, reasonNoWayIn},
	} {
		vdi := &vdiv1alpha1.VdiInstance{Status: vdiv1alpha1.VdiInstanceStatus{
			Address: "192.0.2.1:30016", WebUI: "https://192.0.2.1:30017", BasePort: 30016,
		}}
		settings := &vdiv1alpha1.VdiClassSpec{
			Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeNone, Browser: c.browser},
		}
		reached, wayIn := r.reportNetwork(context.Background(), vdi, settings, &corev1.Service{}, nil)
		if !reached || wayIn != c.wayIn {
			t.Errorf("%s: reached %v, way in %v, want true, %v", name, reached, wayIn, c.wayIn)
		}
		if vdi.Status.Address != "" || vdi.Status.WebUI != "" {
			t.Errorf("%s: address %q, web UI %q left from NodePort", name, vdi.Status.Address, vdi.Status.WebUI)
		}
		cond := meta.FindStatusCondition(vdi.Status.Conditions, ConditionNetworkReady)
		if cond == nil || cond.Reason != c.reason || (cond.Status == metav1.ConditionTrue) != c.wayIn {
			t.Errorf("%s: NetworkReady %+v, want %s", name, cond, c.reason)
		}
	}
}

var _ = Describe("Desktops with no address", Ordered, func() {
	const (
		// Its quota allows no node port and no load balancer.
		closed = "vdi-none"
		open   = "vdi-expose"
	)
	key := func(ns, name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	desktop := func(ns, name string, base int32, t vdiv1alpha1.ExposeType) {
		GinkgoHelper()
		spec := vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: "ann"}
		spec.Expose.BasePort, spec.Expose.Type = base, t
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
		})).To(Succeed())
	}
	setType := func(name string, t vdiv1alpha1.ExposeType, base int32) {
		GinkgoHelper()
		Eventually(func() error {
			vdi := &vdiv1alpha1.VdiInstance{}
			if err := k8sClient.Get(ctx, key(open, name), vdi); err != nil {
				return err
			}
			vdi.Spec.Expose.Type, vdi.Spec.Expose.BasePort = t, base
			return k8sClient.Update(ctx, vdi)
		}, "5s", "100ms").Should(Succeed())
	}
	status := func(g Gomega, ns, name string) vdiv1alpha1.VdiInstanceStatus {
		vdi := &vdiv1alpha1.VdiInstance{}
		g.Expect(k8sClient.Get(ctx, key(ns, name), vdi)).To(Succeed())
		return vdi.Status
	}
	network := func(g Gomega, ns, name string) *metav1.Condition {
		st := status(g, ns, name)
		c := meta.FindStatusCondition(st.Conditions, ConditionNetworkReady)
		g.Expect(c).NotTo(BeNil())
		return c
	}
	service := func(ns, name string) error {
		return k8sClient.Get(ctx, key(ns, name), &corev1.Service{})
	}

	BeforeAll(func() {
		for _, ns := range []string{closed, open} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}
		// Admission counts from the status: envtest runs no quota controller.
		hard := corev1.ResourceList{
			corev1.ResourceServicesNodePorts: resource.MustParse("0"), corev1.ResourceServicesLoadBalancers: resource.MustParse("0"),
		}
		q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "tenant", Namespace: closed}}
		q.Spec.Hard = hard
		Expect(k8sClient.Create(ctx, q)).To(Succeed())
		q.Status.Hard, q.Status.Used = hard, corev1.ResourceList{
			corev1.ResourceServicesNodePorts: resource.MustParse("0"), corev1.ResourceServicesLoadBalancers: resource.MustParse("0"),
		}
		Expect(k8sClient.Status().Update(ctx, q)).To(Succeed())

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: scheme.Scheme,
			Cache: cache.Options{ByObject: CacheByObject(), DefaultNamespaces: map[string]cache.Config{
				closed: {}, open: {},
			}},
			Metrics: metricsserver.Options{BindAddress: "0"},
			// The class specs start one too.
			Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		r := &VdiInstanceReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
			ManagerNamespace: "deskube-system", quota: &quotaRetry{},
			Probe: func(context.Context, string, int32) (*sunshine.ServerInfo, error) {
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

	It("runs under a quota of no node ports, with no Service and its stream ports closed", func() {
		desktop(closed, "quiet", 0, vdiv1alpha1.ExposeNone)
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key(closed, "quiet"), &appsv1.Deployment{})).To(Succeed())
			g.Expect(k8sClient.Get(ctx, key(closed, "quiet-bridge"), &corev1.Service{})).To(Succeed())
			st := status(g, closed, "quiet")
			g.Expect(st.BasePort).To(Equal(int32(ownAddressBasePort)))
			g.Expect(st.Address).To(BeEmpty())
			g.Expect(network(g, closed, "quiet").Reason).To(Equal(reasonDoorOnly))
			policy := &networkingv1.NetworkPolicy{}
			g.Expect(k8sClient.Get(ctx, key(closed, "quiet"), policy)).To(Succeed())
			// No door serves the namespace here: the manager alone gets in.
			g.Expect(equality.Semantic.DeepEqual(policy.Spec,
				closedPolicy("quiet", ownAddressBasePort, false, "deskube-system"))).To(BeTrue(), "%+v", policy.Spec)
		}, "10s", "100ms").Should(Succeed())
		Expect(apierrors.IsNotFound(service(closed, "quiet"))).To(BeTrue())
	})

	It("tells a NodePort desktop the quota is too small for its node ports", func() {
		desktop(closed, "native", 31328, vdiv1alpha1.ExposeNodePort)
		Eventually(func(g Gomega) {
			c := network(g, closed, "native")
			g.Expect(c.Reason).To(Equal(reasonQuotaUnmet))
			g.Expect(c.Message).To(Equal("The quota of namespace " + closed +
				" is too small for this desktop's node ports: an admin changes its class or the quota."))
			g.Expect(status(g, closed, "native").Phase).To(Equal(vdiv1alpha1.PhaseFailed))
		}, "10s", "100ms").Should(Succeed())
	})

	It("gives up its Service and window under None, and takes them again after", func() {
		desktop(open, "mover", 31360, vdiv1alpha1.ExposeNodePort)
		Eventually(func(g Gomega) {
			g.Expect(service(open, "mover")).To(Succeed())
			g.Expect(status(g, open, "mover").BasePort).To(Equal(int32(31360)))
		}, "10s", "100ms").Should(Succeed())

		setType("mover", vdiv1alpha1.ExposeNone, 31360)
		Eventually(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(service(open, "mover"))).To(BeTrue())
			g.Expect(network(g, open, "mover").Reason).To(Equal(reasonDoorOnly))
			g.Expect(status(g, open, "mover").Address).To(BeEmpty())
		}, "10s", "100ms").Should(Succeed())
		// Its window is free: another desktop pinned to it takes it.
		desktop(open, "taker", 31360, vdiv1alpha1.ExposeNodePort)
		Eventually(func(g Gomega) {
			g.Expect(service(open, "taker")).To(Succeed())
			g.Expect(network(g, open, "taker").Reason).NotTo(Equal("PortConflict"))
		}, "10s", "100ms").Should(Succeed())

		setType("mover", vdiv1alpha1.ExposeNodePort, 31392)
		Eventually(func(g Gomega) {
			svc := &corev1.Service{}
			g.Expect(k8sClient.Get(ctx, key(open, "mover"), svc)).To(Succeed())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeNodePort))
		}, "10s", "100ms").Should(Succeed())
	})

	It("moves a LoadBalancer desktop to NodePort on a node window", func() {
		// 40000 has no node port: under NodePort it cannot stay.
		desktop(open, "balanced", 40000, vdiv1alpha1.ExposeLoadBalancer)
		Eventually(func(g Gomega) {
			g.Expect(status(g, open, "balanced").BasePort).To(Equal(int32(40000)))
		}, "10s", "100ms").Should(Succeed())

		setType("balanced", vdiv1alpha1.ExposeNodePort, 31424)
		Eventually(func(g Gomega) {
			g.Expect(status(g, open, "balanced").BasePort).To(Equal(int32(31424)))
			svc := &corev1.Service{}
			g.Expect(k8sClient.Get(ctx, key(open, "balanced"), svc)).To(Succeed())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeNodePort))
			g.Expect(svc.Spec.Ports[0].NodePort).To(BeNumerically(">=", 31424-5))
		}, "10s", "100ms").Should(Succeed())
	})
})
