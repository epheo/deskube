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
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// The apiserver's words, as its quota admission writes them.
func TestQuotaRefusalIn(t *testing.T) {
	for name, c := range map[string]struct {
		message string
		reason  string
		kinds   []string
	}{
		"a GPU": {
			`pods "design-ann-7d9f-x2" is forbidden: exceeded quota: tenant-gpu, requested: requests.nvidia.com/gpu.shared=1, ` +
				`used: requests.nvidia.com/gpu.shared=1, limited: requests.nvidia.com/gpu.shared=1`,
			reasonQuotaExceeded, []string{"GPU"},
		},
		"a GPU quota of none": {
			`pods "design-ann-7d9f-x2" is forbidden: exceeded quota: tenant-gpu, requested: requests.nvidia.com/gpu.shared=1, ` +
				`used: requests.nvidia.com/gpu.shared=0, limited: requests.nvidia.com/gpu.shared=0`,
			reasonQuotaUnmet, []string{"GPU"},
		},
		"node ports a tenant has none of": {
			`services "quiet" is forbidden: exceeded quota: tenant, requested: services.nodeports=7, ` +
				`used: services.nodeports=0, limited: services.nodeports=0`,
			reasonQuotaUnmet, []string{"node ports"},
		},
		"fewer node ports than a window, load balancers full": {
			`services "quiet" is forbidden: exceeded quota: tenant, requested: services.loadbalancers=1,services.nodeports=7, ` +
				`used: services.loadbalancers=2,services.nodeports=0, limited: services.loadbalancers=2,services.nodeports=6`,
			reasonQuotaUnmet, []string{"node ports"},
		},
		"services full": {
			`services "quiet-bridge" is forbidden: exceeded quota: tenant, requested: services=1, used: services=10, limited: services=10`,
			reasonQuotaExceeded, []string{"services"},
		},
		"CPU and memory, requests and limits alike": {
			`pods "a" is forbidden: exceeded quota: compute, requested: limits.memory=8Gi,requests.cpu=2,requests.memory=4Gi, ` +
				`used: limits.memory=30Gi,requests.cpu=7,requests.memory=20Gi, limited: limits.memory=32Gi,requests.cpu=8,requests.memory=24Gi`,
			reasonQuotaExceeded, []string{"memory", "CPU"},
		},
		"a storage class's name stays out": {
			`persistentvolumeclaims "a-home" is forbidden: exceeded quota: disks, requested: ` +
				`fast-ssd.storageclass.storage.k8s.io/requests.storage=20Gi, used: fast-ssd.storageclass.storage.k8s.io/requests.storage=90Gi, ` +
				`limited: fast-ssd.storageclass.storage.k8s.io/requests.storage=100Gi`,
			reasonQuotaExceeded, []string{"storage"},
		},
		"desktops": {
			`vdiinstances.vdi.desku.be "design-" is forbidden: exceeded quota: seats, requested: count/vdiinstances.vdi.desku.be=1, ` +
				`used: count/vdiinstances.vdi.desku.be=5, limited: count/vdiinstances.vdi.desku.be=5`,
			reasonQuotaExceeded, []string{"desktops"},
		},
		"a limit the pod leaves unset": {
			`pods "a" is forbidden: failed quota: compute: must specify limits.cpu for: bridge,desktop`,
			reasonQuotaUnmet, []string{"limits.cpu"},
		},
		"no quota's": {`pods "a" is forbidden: unable to validate against any security context constraint`, "", nil},
	} {
		q := quotaRefusalIn(c.message)
		if c.reason == "" {
			if q != nil {
				t.Errorf("%s: read as a quota's refusal: %+v", name, q)
			}
			continue
		}
		if q == nil || q.reason != c.reason || !slices.Equal(q.kinds, c.kinds) {
			t.Errorf("%s: got %+v, want %s %v", name, q, c.reason, c.kinds)
			continue
		}
		for _, said := range []string{q.desktopMessage("design"), q.claimMessage("design")} {
			expectNoQuotaDetail(t, said)
		}
	}
}

// A limit below what one desktop asks never frees: an admin acts.
func TestQuotaTooSmallSaysWhoActs(t *testing.T) {
	ports := quotaRefusalIn(`services "a" is forbidden: exceeded quota: t, requested: services.nodeports=7, ` +
		`used: services.nodeports=0, limited: services.nodeports=0`)
	if got, want := ports.desktopMessage("design"),
		"The quota of namespace design is too small for this desktop's node ports: an admin changes its class or the quota."; got != want {
		t.Errorf("desktop: %q, want %q", got, want)
	}
	if got, want := ports.claimMessage("design"),
		"The quota of namespace design is too small for a desktop's node ports: an admin changes the pool's class or the quota."; got != want {
		t.Errorf("claim: %q, want %q", got, want)
	}
	seats := quotaRefusalIn(`vdiinstances.vdi.desku.be "design-" is forbidden: exceeded quota: seats, ` +
		`requested: count/vdiinstances.vdi.desku.be=1, used: count/vdiinstances.vdi.desku.be=0, limited: count/vdiinstances.vdi.desku.be=0`)
	if got, want := seats.claimMessage("design"), "The quota of namespace design allows no desktop: an admin raises it."; got != want {
		t.Errorf("seats: %q, want %q", got, want)
	}
}

// expectNoQuotaDetail fails on a status message that names a quota, a
// quantity, or a storage class.
func expectNoQuotaDetail(t interface {
	Helper()
	Errorf(string, ...any)
}, said string) {
	t.Helper()
	for _, secret := range []string{"tenant-gpu", "compute", "disks", "seats", "tight", "fast-ssd", "=", "Gi"} {
		if strings.Contains(said, secret) {
			t.Errorf("%q names %q", said, secret)
		}
	}
	for _, digit := range "0123456789" {
		if strings.ContainsRune(said, digit) {
			t.Errorf("%q names a number", said)
		}
	}
}

func TestQuotaRetrySpacing(t *testing.T) {
	q := &quotaRetry{}
	got := make([]time.Duration, 0, 5)
	for range 5 {
		got = append(got, q.next("a"))
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 2 * time.Minute, 2 * time.Minute}
	if !slices.Equal(got, want) {
		t.Errorf("retries %v, want %v", got, want)
	}
	q.done("a")
	if d := q.next("a"); d != 30*time.Second {
		t.Errorf("after done, %v, want 30s", d)
	}
}

var _ = Describe("Quota refusals", Ordered, func() {
	const (
		ns    = "vdi-quota"
		class = "quota-desktop"
	)
	var r *VdiInstanceReconciler
	key := func(name string) types.NamespacedName { return types.NamespacedName{Name: name, Namespace: ns} }
	get := func(name string, obj client.Object) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, key(name), obj)).To(Succeed())
	}
	// quota sets hard as both spec and status, and used, none when nil:
	// envtest runs no quota controller, and admission reads the status.
	quota := func(name string, hard, used corev1.ResourceList) {
		GinkgoHelper()
		q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		err := k8sClient.Get(ctx, key(name), q)
		if err != nil {
			q.Spec.Hard = hard
			Expect(k8sClient.Create(ctx, q)).To(Succeed())
		} else {
			q.Spec.Hard = hard
			Expect(k8sClient.Update(ctx, q)).To(Succeed())
		}
		q.Status.Hard, q.Status.Used = hard, corev1.ResourceList{}
		for res := range hard {
			q.Status.Used[res] = used[res]
		}
		Expect(k8sClient.Status().Update(ctx, q)).To(Succeed())
	}
	podReady := func(name string) *metav1.Condition {
		GinkgoHelper()
		vdi := &vdiv1alpha1.VdiInstance{}
		get(name, vdi)
		c := meta.FindStatusCondition(vdi.Status.Conditions, ConditionPodReady)
		Expect(c).NotTo(BeNil())
		return c
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		c := &vdiv1alpha1.VdiClass{
			ObjectMeta: metav1.ObjectMeta{Name: class},
			Spec: vdiv1alpha1.VdiClassSpec{
				Image:  testImage,
				Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
			},
		}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, c)
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system", quota: &quotaRetry{},
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return nil, errors.New("connection refused")
			},
		}
	})

	It("says plainly that the home has no room, and clears once there is", func() {
		// The home asks 20Gi: it fits the quota, not what is left of it.
		quota("tight", corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("20Gi")},
			corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("1Gi")})
		vdi := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "homeless", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{ClassName: class, Owner: "ann"},
		}
		Expect(k8sClient.Create(ctx, vdi)).To(Succeed())
		var result ctrl.Result
		Eventually(func() string {
			var err error
			result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key("homeless")})
			Expect(err).NotTo(HaveOccurred())
			return podReady("homeless").Reason
		}, "10s", "200ms").Should(Equal(reasonQuotaExceeded))
		Expect(result.RequeueAfter).To(BeNumerically(">=", 30*time.Second))
		said := podReady("homeless").Message
		Expect(said).To(Equal("The quota of namespace " + ns + " has no room for this desktop's storage. " +
			"It starts once there is: when another desktop stops, or an admin raises the quota."))
		expectNoQuotaDetail(GinkgoT(), said)
		get("homeless", vdi)
		Expect(vdi.Status.Phase).To(Equal(vdiv1alpha1.PhaseProvisioning))
		Expect(meta.FindStatusCondition(vdi.Status.Conditions, ConditionReady).Reason).To(Equal(reasonQuotaExceeded))

		quota("tight", corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("100Gi")}, nil)
		Eventually(func() string {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("homeless")})
			Expect(err).NotTo(HaveOccurred())
			return podReady("homeless").Reason
		}, "10s", "200ms").ShouldNot(Equal(reasonQuotaExceeded))
		Expect(k8sClient.Get(ctx, key(homeClaimName(vdi)), &corev1.PersistentVolumeClaim{})).To(Succeed())
	})

	It("forgets a desktop deleted while it waited", func() {
		quota("tight", corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("20Gi")},
			corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("1Gi")})
		DeferCleanup(quota, "tight", corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("100Gi")},
			corev1.ResourceList(nil))
		vdi := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "brief", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{ClassName: class, Owner: "cy"},
		}
		Expect(k8sClient.Create(ctx, vdi)).To(Succeed())
		retry := desktopRetry(key("brief"))
		waiting := func() bool {
			r.quota.mu.Lock()
			defer r.quota.mu.Unlock()
			_, ok := r.quota.tries[retry]
			return ok
		}
		Eventually(func() bool {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("brief")})
			Expect(err).NotTo(HaveOccurred())
			return waiting()
		}, "10s", "200ms").Should(BeTrue())
		Expect(k8sClient.Delete(ctx, vdi)).To(Succeed())
		Eventually(func() bool {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("brief")})
			Expect(err).NotTo(HaveOccurred())
			return waiting()
		}, "10s", "200ms").Should(BeFalse())
	})

	It("reads the pod's refusal from its Deployment, and lets it go once the pod is made", func() {
		dep := &appsv1.Deployment{}
		get("homeless", dep)
		dep.Status.Conditions = []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate",
			Message: `pods "homeless-7d9f-x2" is forbidden: exceeded quota: tenant-gpu, requested: requests.nvidia.com/gpu.shared=1, ` +
				`used: requests.nvidia.com/gpu.shared=1, limited: requests.nvidia.com/gpu.shared=1`,
		}}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("homeless")})
		Expect(err).NotTo(HaveOccurred())
		c := podReady("homeless")
		Expect(c.Reason).To(Equal(reasonQuotaExceeded))
		Expect(c.Message).To(ContainSubstring("no room for this desktop's GPU"))
		expectNoQuotaDetail(GinkgoT(), c.Message)

		get("homeless", dep)
		dep.Status.Conditions = nil
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key("homeless")})
		Expect(err).NotTo(HaveOccurred())
		Expect(podReady("homeless").Reason).NotTo(Equal(reasonQuotaExceeded))
	})

	It("tells a claim no desktop could be made for, and binds it once there is room", func() {
		// Admission counts from the quota's status: one seat, taken.
		quota("seats", corev1.ResourceList{"count/vdiinstances.vdi.desku.be": resource.MustParse("1")},
			corev1.ResourceList{"count/vdiinstances.vdi.desku.be": resource.MustParse("1")})
		pool := &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: "design", Namespace: ns},
			Spec:       vdiv1alpha1.VdiPoolSpec{ClassName: class, Seats: 3},
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		claim := &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "bea", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "design", User: "bea", Running: ptr.To(true)},
		}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
		Eventually(func() string {
			_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key("design")})
			Expect(err).NotTo(HaveOccurred())
			get("bea", claim)
			return claim.Status.Reason
		}, "10s", "200ms").Should(Equal(reasonQuotaExceeded))
		Expect(claim.Status.Phase).To(Equal(vdiv1alpha1.ClaimWaiting))
		Expect(claim.Status.DesktopName).To(BeEmpty())
		Expect(claim.Status.Message).To(Equal("The quota of namespace " + ns + " has no room for another desktop. " +
			"You get one once there is: when another is given back, or an admin raises the quota."))
		expectNoQuotaDetail(GinkgoT(), claim.Status.Message)

		quota("seats", corev1.ResourceList{"count/vdiinstances.vdi.desku.be": resource.MustParse("5")}, nil)
		Eventually(func() vdiv1alpha1.VdiClaimPhase {
			_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key("design")})
			Expect(err).NotTo(HaveOccurred())
			get("bea", claim)
			return claim.Status.Phase
		}, "10s", "200ms").Should(Equal(vdiv1alpha1.ClaimBound))
		Expect(claim.Status.Reason).To(BeEmpty())
		Expect(claim.Status.DesktopName).NotTo(BeEmpty())

		// Its desktop's pod refused: the claim says what the desktop says.
		desktop := &vdiv1alpha1.VdiInstance{}
		get(claim.Status.DesktopName, desktop)
		meta.SetStatusCondition(&desktop.Status.Conditions, metav1.Condition{
			Type: ConditionPodReady, Status: metav1.ConditionFalse, Reason: reasonQuotaExceeded,
			Message: "The quota of namespace " + ns + " has no room for this desktop's GPU.",
		})
		Expect(k8sClient.Status().Update(ctx, desktop)).To(Succeed())
		Eventually(func() string {
			_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key("design")})
			Expect(err).NotTo(HaveOccurred())
			get("bea", claim)
			return claim.Status.Message
		}, "10s", "200ms").Should(ContainSubstring("this desktop's GPU"))
		Expect(claim.Status.Reason).To(Equal(reasonQuotaExceeded))
		Expect(claim.Status.Phase).To(Equal(vdiv1alpha1.ClaimBound))
	})
})
