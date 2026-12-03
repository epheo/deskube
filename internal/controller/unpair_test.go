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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// deleteWithOrphans deletes a desktop as --cascade=orphan does. envtest
// runs no garbage collector: the test orphans the children, and drops
// the finalizers.
func deleteWithOrphans(namespace, name string) {
	GinkgoHelper()
	key := types.NamespacedName{Name: name, Namespace: namespace}
	vdi := &vdiv1alpha1.VdiInstance{}
	Expect(k8sClient.Get(ctx, key, vdi)).To(Succeed())
	Expect(k8sClient.Delete(ctx, vdi, client.PropagationPolicy(metav1.DeletePropagationOrphan))).To(Succeed())
	for _, list := range []client.ObjectList{
		&appsv1.DeploymentList{}, &corev1.PersistentVolumeClaimList{}, &corev1.ServiceList{},
		&corev1.SecretList{}, &networkingv1.NetworkPolicyList{}, &rbacv1.RoleList{}, &rbacv1.RoleBindingList{},
		&discoveryv1.EndpointSliceList{},
	} {
		Expect(k8sClient.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{labelInstance: name})).
			To(Succeed())
		items, err := meta.ExtractList(list)
		Expect(err).NotTo(HaveOccurred())
		for _, item := range items {
			obj := item.(client.Object)
			obj.SetOwnerReferences(nil)
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
		}
	}
	Expect(k8sClient.Get(ctx, key, vdi)).To(Succeed())
	vdi.Finalizers = nil
	Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key, &vdiv1alpha1.VdiInstance{}))
	}, "10s", "100ms").Should(BeTrue())
}

// deleteLeft plays an admin who deletes the home and the Deployment a
// desktop deleted with orphans left. envtest runs no garbage collector
// and no PVC protection controller: the test takes the pod and the
// finalizers.
func deleteLeft(namespace, name string) {
	GinkgoHelper()
	home := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Name: name + "-home", Namespace: namespace}
	Expect(k8sClient.Get(ctx, key, home)).To(Succeed())
	Expect(k8sClient.Delete(ctx, home)).To(Succeed())
	Eventually(func() error {
		err := k8sClient.Get(ctx, key, home)
		if err == nil && len(home.Finalizers) > 0 {
			home.Finalizers = nil
			err = k8sClient.Update(ctx, home)
		}
		if err == nil {
			return errors.New("still there")
		}
		return client.IgnoreNotFound(err)
	}, "10s", "100ms").Should(Succeed())
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dep))).To(Succeed())
	Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(namespace),
		client.MatchingLabels{labelInstance: name}, client.GracePeriodSeconds(0))).To(Succeed())
}

// An owner is set once, and a home a desktop deleted with orphans left
// goes to its own owner alone: a first owner, on a desktop someone
// paired clients on by hand, is the one way to clients its owner did
// not pair.
var _ = Describe("Unpairing clients its owner did not pair", Ordered, func() {
	const (
		ns        = "vdi-unpair"
		managerNS = "deskube-system"
	)
	var (
		r    *VdiInstanceReconciler
		fake *fakeSunshine
		// The desktop each unpair step reads the NetworkPolicy of.
		watched string
		// What Sunshine's serverinfo says of the session.
		busy  bool
		rolls = map[string]int{}
	)

	key := func(name string) types.NamespacedName { return types.NamespacedName{Name: name, Namespace: ns} }
	pass := func(name string) ctrl.Result {
		GinkgoHelper()
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
		return result
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d
	}
	set := func(name string, change func(*vdiv1alpha1.VdiInstance)) {
		GinkgoHelper()
		d := desktop(name)
		change(d)
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
	}
	policy := func(name string) networkingv1.NetworkPolicySpec {
		GinkgoHelper()
		p := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, key(name), p)).To(Succeed())
		return p.Spec
	}
	closed := func(name string) bool {
		GinkgoHelper()
		return equality.Semantic.DeepEqual(policy(name), closedPolicy(name, loadBalancerBasePort, false, managerNS))
	}
	opened := func(name string) bool {
		GinkgoHelper()
		return equality.Semantic.DeepEqual(policy(name), desktopPolicy(name, loadBalancerBasePort, false, managerNS, nil, true))
	}
	unpairCondition := func(name string) *metav1.Condition {
		GinkgoHelper()
		return meta.FindStatusCondition(desktop(name).Status.Conditions, ConditionUnpairPending)
	}
	// envtest runs no kubelet and no deployment controller: the test plays both.
	scale := func(name string, ready int32) {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		dep.Status.Replicas, dep.Status.ReadyReplicas = ready, ready
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		pods := &corev1.PodList{}
		Expect(k8sClient.List(ctx, pods, client.InNamespace(ns), client.MatchingLabels{labelInstance: name})).To(Succeed())
		for i := range pods.Items {
			podUp(&pods.Items[i], pods.Items[i].Status.PodIP, ready > 0)
		}
	}
	startPod := func(name string) {
		GinkgoHelper()
		desktopPod(ns, name, name+"-0", "10.128.6.9", true, func(p *corev1.Pod) { p.Spec.NodeName = "node-u" })
		scale(name, 1)
	}
	stopPod := func(name string) {
		GinkgoHelper()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: ns}}
		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		scale(name, 0)
	}
	newDesktop := func(name, owner string, more ...func(*vdiv1alpha1.VdiInstance)) *vdiv1alpha1.VdiInstance {
		vdi := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: owner,
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		}
		for _, change := range more {
			change(vdi)
		}
		return vdi
	}
	ready := func(name, owner string, more ...func(*vdiv1alpha1.VdiInstance)) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, newDesktop(name, owner, more...))).To(Succeed())
		pass(name)
		startPod(name)
		pass(name)
		Expect(desktop(name).Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
	}
	// adopt makes the desktop again for owner, on the home it leaves
	// deleted with orphans. Its pod runs on.
	adopt := func(name, owner string, more ...func(*vdiv1alpha1.VdiInstance)) {
		GinkgoHelper()
		deleteWithOrphans(ns, name)
		Expect(k8sClient.Create(ctx, newDesktop(name, owner, more...))).To(Succeed())
	}
	home := func(name string) *corev1.PersistentVolumeClaim {
		GinkgoHelper()
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, key(name+"-home"), pvc)).To(Succeed())
		return pvc
	}
	// refused says the desktop is closed, and says why, naming no person.
	refusedHome := func(name string) {
		GinkgoHelper()
		d := desktop(name)
		Expect(d.Status.Phase).To(Equal(vdiv1alpha1.PhaseFailed))
		c := meta.FindStatusCondition(d.Status.Conditions, ConditionPodReady)
		Expect(c.Reason).To(Equal(reasonHomeRefused))
		Expect(c.Message).To(ContainSubstring("delete it, and Deployment " + name))
		Expect(policy(name).Ingress).To(BeEmpty())
		Expect(metav1.GetControllerOf(home(name))).To(BeNil())
	}
	// pairedByHand plays an admin who paired a tablet through the web UI.
	pairedByHand := func() {
		fake.paired = []sunshine.PairedClient{{Name: "admin-tablet", UUID: "t1"}}
	}
	// adminPaired plays an admin who pairs a tablet with a desktop that
	// has no owner, through a VdiPairing.
	adminPaired := func(name string) {
		GinkgoHelper()
		waiting := fake.pending
		fake.pending = []sunshine.PendingPairing{{ID: "t1", Name: "admin-tablet", Address: "100.64.0.8"}}
		Expect(k8sClient.Create(ctx, adminRequest(name+"-tablet", ns, name, "ua-root", "4693"))).To(Succeed())
		pass(name)
		fake.pending = waiting
		Expect(desktop(name).Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPaired))
		Expect(fake.paired).To(ConsistOf(HaveField("UUID", "uuid-t1")))
		// Stored before the approval: a first owner's pass lists the clients.
		Expect(unpairCondition(name).Reason).To(Equal("NoFormerClients"))
		Expect(desktop(name).Status.ClientsOf).To(BeEmpty())
	}
	adminSecret := func(name string) *corev1.Secret {
		GinkgoHelper()
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, key(name+"-sunshine-admin"), secret)).To(Succeed())
		return secret
	}
	// As a crash leaves the Secret: a pending password beside the current.
	pendingLeft := func(name, password string) {
		GinkgoHelper()
		secret := adminSecret(name)
		secret.Data[adminPendingKey] = []byte(password)
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
	}
	refused := func(password string) {
		GinkgoHelper()
		_, err := fake.as(password).PairedClients(ctx)
		Expect(errors.Is(err, sunshine.ErrUnauthorized)).To(BeTrue(), "Sunshine takes %q", password)
	}
	deployment := func(name string) *appsv1.Deployment {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		return dep
	}
	// newPod plays the Deployment's Recreate on a new template: the old
	// pod goes, a new one starts, not ready yet, from the template.
	newPod := func(name string) {
		GinkgoHelper()
		pods := &corev1.PodList{}
		Expect(k8sClient.List(ctx, pods, client.InNamespace(ns), client.MatchingLabels{labelInstance: name})).To(Succeed())
		for i := range pods.Items {
			Expect(k8sClient.Delete(ctx, &pods.Items[i], client.GracePeriodSeconds(0))).To(Succeed())
		}
		scale(name, 0)
		rolls[name]++
		desktopPod(ns, name, fmt.Sprintf("%s-r%d", name, rolls[name]), "10.128.6.10", false, func(p *corev1.Pod) {
			p.Annotations = deployment(name).Spec.Template.Annotations
			p.Spec.NodeName = "node-u"
		})
	}
	// rollPod brings the new pod up: it mounts the Secret afresh, so its
	// Sunshine takes the current password.
	rollPod := func(name string) {
		GinkgoHelper()
		newPod(name)
		scale(name, 1)
		if fake.password != "" {
			fake.password = string(adminSecret(name).Data[adminPasswordKey])
		}
	}
	// finish runs the unpair's restart to its end: the stamp, the new
	// pod, its check.
	finish := func(name string) {
		GinkgoHelper()
		Expect(unpairCondition(name).Reason).To(Equal(reasonRestarting))
		pass(name)
		rollPod(name)
		pass(name)
		Expect(unpairCondition(name).Status).To(Equal(metav1.ConditionFalse))
	}
	// holds says Sunshine holds owner's clients: by mark, as the status
	// names nobody.
	holds := func(name, owner string) bool {
		GinkgoHelper()
		return desktop(name).Status.ClientsOf == clientsMark(adminSecret(name).Data[clientsKeyKey], owner)
	}
	// expectNameless looks through the whole desktop and its home,
	// managed fields included.
	expectNameless := func(name, person string) {
		GinkgoHelper()
		for _, obj := range []struct {
			kind, name string
		}{{"VdiInstance", name}, {"PersistentVolumeClaim", name + "-home"}} {
			u := &unstructured.Unstructured{}
			if obj.kind == "VdiInstance" {
				u.SetGroupVersionKind(vdiv1alpha1.GroupVersion.WithKind(obj.kind))
			} else {
				u.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(obj.kind))
			}
			Expect(k8sClient.Get(ctx, key(obj.name), u)).To(Succeed())
			data, err := json.Marshal(u.Object)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).NotTo(ContainSubstring(person), obj.kind)
		}
	}
	pair := func(name, owner string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, pairingRequest(owner+"-laptop", ns, name, owner, "4693"))).To(Succeed())
		pass(name)
		Expect(desktop(name).Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPaired))
		Expect(fake.paired).NotTo(BeEmpty())
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: managerNS,
			Probe: func(context.Context, string, int32) (*sunshine.ServerInfo, error) {
				if busy {
					return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_BUSY"}, nil
				}
				return &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}, nil
			},
			AdminClient: func(_ string, _ int32, _, password string) PairingClient { return fake.as(password) },
		}
	})
	BeforeEach(func() {
		fake = &fakeSunshine{goodPIN: "4693", pending: []sunshine.PendingPairing{{ID: "abc", Name: "laptop", Address: "100.64.0.9"}}}
		// Each step sees whether the desktop is closed to clients then.
		fake.onCall = func(step string) string {
			if p := (&networkingv1.NetworkPolicy{}); k8sClient.Get(ctx, key(watched), p) == nil &&
				equality.Semantic.DeepEqual(p.Spec, closedPolicy(watched, loadBalancerBasePort, false, managerNS)) {
				return step + ":closed"
			}
			return step + ":open"
		}
	})

	It("takes a first owner, and refuses a cluster admin any change of it after", func() {
		watched = "once"
		ready("once", "")
		set("once", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-ida" })
		pass("once")
		Expect(holds("once", "ua-ida")).To(BeTrue())
		Expect(opened("once")).To(BeTrue())
		Expect(desktop("once").Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, key("once-owner"), binding)).To(Succeed())
		Expect(binding.Subjects).To(ConsistOf(HaveField("Name", "ua-ida")))

		setOnce := SatisfyAll(
			WithTransform(apierrors.IsInvalid, BeTrue()),
			MatchError(ContainSubstring("spec.owner is set once")),
		)
		// Another, then none: left out of the update.
		for _, owner := range []string{"ua-jon", ""} {
			d := desktop("once")
			d.Spec.Owner = owner
			Expect(k8sClient.Update(ctx, d)).To(setOnce, owner)
		}
		emptied := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"owner":""}}`))
		Expect(k8sClient.Patch(ctx, desktop("once"), emptied)).To(setOnce)
		Expect(desktop("once").Spec.Owner).To(Equal("ua-ida"))

		// Stored as "", it has no owner yet.
		blank := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": vdiv1alpha1.GroupVersion.String(), "kind": "VdiInstance",
			"metadata": map[string]any{"name": "once-blank", "namespace": ns},
			"spec":     map[string]any{"image": testImage, "owner": ""},
		}}
		Expect(k8sClient.Create(ctx, blank)).To(Succeed())
		first := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"owner":"ua-kai"}}`))
		Expect(k8sClient.Patch(ctx, blank, first)).To(Succeed())
	})

	It("closes to clients, closes the app, unpairs, checks, changes the password, and only then reopens", func() {
		watched = "handover"
		ready("handover", "")
		old := string(adminSecret("handover").Data[adminPasswordKey])
		fake.password = old
		pairedByHand()
		generation := deployment("handover").Generation

		set("handover", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-bob" })
		fake.calls = nil
		Expect(pass("handover").RequeueAfter).To(BeNumerically("<=", time.Second))
		Expect(fake.calls).To(Equal([]string{"list:open", "close:closed", "unpair:closed", "list:closed", "password:closed"}))
		Expect(fake.paired).To(BeEmpty())
		secret := adminSecret("handover")
		now := string(secret.Data[adminPasswordKey])
		Expect(now).NotTo(Equal(old))
		Expect(secret.Data).NotTo(HaveKey(adminPendingKey))
		Expect(fake.password).To(Equal(now))
		refused(old)
		// Programs the tablet started still run: closed until the new pod.
		Expect(holds("handover", "ua-bob")).To(BeFalse())
		Expect(unpairCondition("handover").Reason).To(Equal(reasonRestarting))
		Expect(closed("handover")).To(BeTrue())

		// Restarted, session or not.
		busy = true
		pass("handover")
		busy = false
		Expect(deployment("handover").Generation).To(Equal(generation + 1))
		Expect(closed("handover")).To(BeTrue())
		rollPod("handover")
		fake.calls = nil
		pass("handover")
		Expect(fake.calls).To(Equal([]string{"list:closed"}))
		Expect(holds("handover", "ua-bob")).To(BeTrue())
		Expect(unpairCondition("handover").Status).To(Equal(metav1.ConditionFalse))
		Expect(opened("handover")).To(BeTrue())

		fake.calls = nil
		pass("handover")
		Expect(fake.calls).To(BeEmpty())
		Expect(desktop("handover").Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		// Once per unpair.
		Expect(deployment("handover").Generation).To(Equal(generation + 1))
	})

	It("keeps the new owner's request waiting, and the desktop closed, while the unpair fails", func() {
		watched = "retry"
		ready("retry", "")
		pairedByHand()
		set("retry", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-dee" })
		fake.unpairErr = errors.New(`POST https://10.128.6.9:47990/api/clients/unpair-all: connection reset`)
		fake.approved = nil
		Expect(k8sClient.Create(ctx, pairingRequest("dee-laptop", ns, "retry", "ua-dee", "4693"))).To(Succeed())

		for range 2 {
			result := pass("retry")
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(closed("retry")).To(BeTrue())
			d := desktop("retry")
			Expect(holds("retry", "ua-dee")).To(BeFalse())
			c := unpairCondition("retry")
			Expect(c.Status).To(Equal(metav1.ConditionTrue))
			Expect(c.Reason).To(Equal("AdminAPIFailed"))
			Expect(c.Message).NotTo(ContainSubstring("10.128.6.9"))
			Expect(d.Status.Pairing.Request).To(Equal("dee-laptop"))
			Expect(d.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPending))
			Expect(d.Status.Pairing.Message).To(Equal("waiting for every paired client to be removed"))
			Expect(fake.approved).To(BeEmpty())
		}
		// The list came at the first pass's end: Ready went on the next.
		Expect(desktop("retry").Status.Phase).NotTo(Equal(vdiv1alpha1.PhaseReady))

		// Unpaired, but Sunshine still lists a client: closed still.
		fake.unpairErr, fake.keep = nil, true
		pass("retry")
		Expect(closed("retry")).To(BeTrue())
		Expect(unpairCondition("retry").Reason).To(Equal("ClientsRemain"))
		Expect(holds("retry", "ua-dee")).To(BeFalse())

		fake.keep = false
		pass("retry")
		finish("retry")
		Expect(opened("retry")).To(BeTrue())
		Expect(holds("retry", "ua-dee")).To(BeTrue())
		pass("retry")
		Expect(fake.approved).To(ConsistOf("abc:moonlight"))
		Expect(desktop("retry").Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPaired))
	})

	It("binds a warm desktop to its first holder with no unpair and no restart", func() {
		watched = "warm"
		ready("warm", "")
		Expect(desktop("warm").Status.ClientsOf).To(BeEmpty())
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("warm"), dep)).To(Succeed())
		template := dep.Spec.Template.DeepCopy()

		set("warm", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-erin" })
		fake.calls = nil
		pass("warm")
		// Listed open, none found: no stream ends, nothing closes.
		Expect(fake.calls).To(Equal([]string{"list:open"}))
		d := desktop("warm")
		Expect(holds("warm", "ua-erin")).To(BeTrue())
		Expect(d.Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		Expect(opened("warm")).To(BeTrue())
		Expect(k8sClient.Get(ctx, key("warm"), dep)).To(Succeed())
		Expect(equality.Semantic.DeepEqual(&dep.Spec.Template, template)).To(BeTrue())
	})

	It("keeps a stopped desktop closed until it runs and the unpair is done", func() {
		watched = "parked"
		ready("parked", "")
		pairedByHand()
		set("parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(false) })
		pass("parked")
		stopPod("parked")
		pass("parked")
		Expect(desktop("parked").Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))

		set("parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-gus" })
		fake.calls = nil
		for range 2 {
			Expect(pass("parked").RequeueAfter).To(BeZero())
			Expect(closed("parked")).To(BeTrue())
			Expect(unpairCondition("parked").Reason).To(Equal("SunshineNotRunning"))
		}
		Expect(fake.calls).To(BeEmpty())

		set("parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(true) })
		pass("parked")
		// Its new pod starts closed.
		Expect(closed("parked")).To(BeTrue())
		startPod("parked")
		pass("parked")
		Expect(fake.calls).To(Equal([]string{"list:closed", "close:closed", "unpair:closed", "list:closed", "password:closed"}))
		finish("parked")
		Expect(opened("parked")).To(BeTrue())
		Expect(holds("parked", "ua-gus")).To(BeTrue())
	})

	It("unpairs, for a first owner, the clients an admin paired on a desktop with no owner", func() {
		watched = "bench"
		ready("bench", "")
		old := string(adminSecret("bench").Data[adminPasswordKey])
		fake.password = old
		adminPaired("bench")
		// An admin's request still waiting when the owner comes.
		waiting := fake.pending
		fake.pending = nil
		Expect(k8sClient.Create(ctx, adminRequest("bench-late", ns, "bench", "ua-root", "4693"))).To(Succeed())
		pass("bench")
		Expect(desktop("bench").Status.Pairing.Request).To(Equal("bench-late"))
		fake.pending = waiting

		set("bench", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-ola" })
		Expect(k8sClient.Create(ctx, pairingRequest("ola-laptop", ns, "bench", "ua-ola", "4693"))).To(Succeed())
		fake.calls, fake.approved = nil, nil
		pass("bench")
		Expect(fake.calls).To(Equal([]string{"list:open", "close:closed", "unpair:closed", "list:closed", "password:closed"}))
		Expect(fake.paired).To(BeEmpty())
		refused(old)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("bench-late"), &vdiv1alpha1.VdiPairing{}))).To(BeTrue())
		d := desktop("bench")
		Expect(d.Status.Pairing.Request).To(Equal("ola-laptop"))
		Expect(d.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPending))
		Expect(fake.approved).To(BeEmpty())
		Expect(closed("bench")).To(BeTrue())

		finish("bench")
		Expect(opened("bench")).To(BeTrue())
		Expect(holds("bench", "ua-ola")).To(BeTrue())
		pass("bench")
		Expect(fake.approved).To(ConsistOf("abc:moonlight"))
		Expect(desktop("bench").Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingPaired))
	})

	It("keeps a stopped desktop an admin paired closed, from its first owner on, until it runs and is unpaired", func() {
		watched = "bench-parked"
		ready("bench-parked", "")
		adminPaired("bench-parked")
		set("bench-parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(false) })
		pass("bench-parked")
		stopPod("bench-parked")
		pass("bench-parked")
		Expect(desktop("bench-parked").Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))

		set("bench-parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-pia" })
		fake.calls = nil
		for range 2 {
			pass("bench-parked")
			Expect(closed("bench-parked")).To(BeTrue())
			Expect(unpairCondition("bench-parked").Status).To(Equal(metav1.ConditionTrue))
			Expect(desktop("bench-parked").Status.ClientsOf).To(BeEmpty())
		}
		Expect(fake.calls).To(BeEmpty())

		set("bench-parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(true) })
		pass("bench-parked")
		Expect(closed("bench-parked")).To(BeTrue())
		startPod("bench-parked")
		pass("bench-parked")
		Expect(fake.calls).To(Equal([]string{"list:closed", "close:closed", "unpair:closed", "list:closed", "password:closed"}))
		Expect(fake.paired).To(BeEmpty())
		finish("bench-parked")
		Expect(opened("bench-parked")).To(BeTrue())
		Expect(holds("bench-parked", "ua-pia")).To(BeTrue())
	})

	It("reuses a pending password Sunshine never got, after a crash", func() {
		watched = "crash-before"
		ready("crash-before", "")
		old := string(adminSecret("crash-before").Data[adminPasswordKey])
		fake.password = old
		pairedByHand()
		set("crash-before", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-ola" })
		// Unpaired, the pending password stored, and Sunshine never gets it.
		fake.changeErr = errors.New("connection reset")
		pass("crash-before")
		Expect(fake.paired).To(BeEmpty())
		secret := adminSecret("crash-before")
		Expect(string(secret.Data[adminPasswordKey])).To(Equal(old))
		pending := string(secret.Data[adminPendingKey])
		Expect(pending).NotTo(BeEmpty())
		Expect(fake.password).To(Equal(old))
		Expect(closed("crash-before")).To(BeTrue())

		// None to list now: the path still runs to its end.
		fake.changeErr = nil
		pass("crash-before")
		secret = adminSecret("crash-before")
		Expect(string(secret.Data[adminPasswordKey])).To(Equal(pending))
		Expect(secret.Data).NotTo(HaveKey(adminPendingKey))
		Expect(fake.password).To(Equal(pending))
		refused(old)
		Expect(holds("crash-before", "ua-ola")).To(BeFalse())
		finish("crash-before")
		Expect(holds("crash-before", "ua-ola")).To(BeTrue())
		Expect(opened("crash-before")).To(BeTrue())
	})

	It("takes up a pending password Sunshine got before the Secret did, mid unpair", func() {
		watched = "crash-after"
		ready("crash-after", "")
		old := string(adminSecret("crash-after").Data[adminPasswordKey])
		pairedByHand()
		pendingLeft("crash-after", "sunshine-has-it")
		fake.password = "sunshine-has-it"
		set("crash-after", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-quinn" })
		pass("crash-after")
		secret := adminSecret("crash-after")
		Expect(secret.Data).NotTo(HaveKey(adminPendingKey))
		// Taken up, then changed again: the unpair goes on with it.
		Expect(string(secret.Data[adminPasswordKey])).To(Equal(fake.password))
		refused(old)
		refused("sunshine-has-it")
		finish("crash-after")
		Expect(holds("crash-after", "ua-quinn")).To(BeTrue())
		Expect(opened("crash-after")).To(BeTrue())
	})

	It("settles a pending password on a pass with no unpair", func() {
		watched = "settled"
		ready("settled", "ua-rex")
		old := string(adminSecret("settled").Data[adminPasswordKey])
		// Sunshine got it, the Secret did not: taken up.
		pendingLeft("settled", "sunshine-has-it")
		fake.password = "sunshine-has-it"
		fake.calls = nil
		pass("settled")
		secret := adminSecret("settled")
		Expect(string(secret.Data[adminPasswordKey])).To(Equal("sunshine-has-it"))
		Expect(secret.Data).NotTo(HaveKey(adminPendingKey))
		Expect(fake.calls).NotTo(ContainElement(HavePrefix("unpair")))

		// Sunshine never got it, and no unpair wants it: dropped.
		pendingLeft("settled", "never-sent")
		pass("settled")
		secret = adminSecret("settled")
		Expect(string(secret.Data[adminPasswordKey])).To(Equal("sunshine-has-it"))
		Expect(secret.Data).NotTo(HaveKey(adminPendingKey))
		Expect(fake.password).To(Equal("sunshine-has-it"))
		refused(old)
	})

	It("keeps a stopped desktop given its first owner closed until it runs and its clients are listed", func() {
		watched = "first-parked"
		ready("first-parked", "")
		set("first-parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(false) })
		pass("first-parked")
		stopPod("first-parked")
		pass("first-parked")
		Expect(desktop("first-parked").Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))

		set("first-parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-tess" })
		fake.calls = nil
		for range 2 {
			pass("first-parked")
			Expect(closed("first-parked")).To(BeTrue())
			Expect(desktop("first-parked").Status.ClientsOf).To(BeEmpty())
		}
		Expect(fake.calls).To(BeEmpty())

		set("first-parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(true) })
		pass("first-parked")
		Expect(closed("first-parked")).To(BeTrue())
		startPod("first-parked")
		pass("first-parked")
		// None there: no app to close, no password to change.
		Expect(fake.calls).To(Equal([]string{"list:closed"}))
		Expect(holds("first-parked", "ua-tess")).To(BeTrue())
		Expect(opened("first-parked")).To(BeTrue())
	})

	It("closes at once a first owner's desktop Sunshine does not answer, on a pass that ends early", func() {
		watched = "first-classless"
		ready("first-classless", "")
		stopPod("first-classless")
		pass("first-classless")
		set("first-classless", func(d *vdiv1alpha1.VdiInstance) {
			d.Spec.Owner, d.Spec.ClassName = "ua-uma", "unpair-missing"
		})
		pass("first-classless")
		Expect(meta.FindStatusCondition(desktop("first-classless").Status.Conditions, ConditionReady).Reason).
			To(Equal("ClassNotFound"))
		Expect(closed("first-classless")).To(BeTrue())
		Expect(desktop("first-classless").Status.ClientsOf).To(BeEmpty())
	})

	It("lets the owner read the admin Secret only once the unpair is done", func() {
		watched = "granted"
		ready("granted", "", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Expose.WebUI = ptr.To(true) })
		fake.password = string(adminSecret("granted").Data[adminPasswordKey])
		pairedByHand()
		fake.unpairErr = errors.New("unpair refused")
		set("granted", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-wes" })
		pass("granted")
		pass("granted")
		wes := userClient("ua-wes")
		// The desktop is theirs to read, its password not yet.
		Eventually(func() error {
			return wes.Get(ctx, key("granted"), &vdiv1alpha1.VdiInstance{})
		}, "20s", "200ms").Should(Succeed())
		Expect(wes.Get(ctx, key("granted-sunshine-admin"), &corev1.Secret{})).
			To(WithTransform(apierrors.IsForbidden, BeTrue()))

		fake.unpairErr = nil
		pass("granted")
		finish("granted")
		Expect(holds("granted", "ua-wes")).To(BeTrue())
		pass("granted")
		read := &corev1.Secret{}
		Eventually(func() error {
			return wes.Get(ctx, key("granted-sunshine-admin"), read)
		}, "20s", "200ms").Should(Succeed())
		Expect(string(read.Data[adminPasswordKey])).To(Equal(fake.password))
	})

	It("opens only once the restarted pod is Ready, and its Sunshine takes the new password", func() {
		watched = "gate"
		ready("gate", "")
		pairedByHand()
		set("gate", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-amy" })
		pass("gate")
		pass("gate")
		// Stamped, the old pod still up: closed.
		Expect(deployment("gate").Spec.Template.Annotations).To(HaveKey(annotationUnpaired))
		Expect(closed("gate")).To(BeTrue())

		newPod("gate")
		pass("gate")
		Expect(closed("gate")).To(BeTrue())

		// Ready, and its Sunshine on another password.
		scale("gate", 1)
		current := string(adminSecret("gate").Data[adminPasswordKey])
		fake.password = "stale"
		pass("gate")
		Expect(closed("gate")).To(BeTrue())
		Expect(unpairCondition("gate").Message).To(ContainSubstring("refuses the new admin password"))
		Expect(holds("gate", "ua-amy")).To(BeFalse())

		fake.password = current
		pass("gate")
		Expect(opened("gate")).To(BeTrue())
		Expect(holds("gate", "ua-amy")).To(BeTrue())
	})

	It("cannot be locked out by a container restart between the password change and the new pod", func() {
		watched = "lockout"
		ready("lockout", "")
		old := string(adminSecret("lockout").Data[adminPasswordKey])
		fake.password = old
		pairedByHand()
		set("lockout", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-cal" })
		pass("lockout")
		Expect(fake.password).NotTo(Equal(old))
		// The old pod's container restarts on the password it started with.
		fake.password = old
		finish("lockout")
		Expect(fake.password).To(Equal(string(adminSecret("lockout").Data[adminPasswordKey])))
		Expect(holds("lockout", "ua-cal")).To(BeTrue())
		pass("lockout")
		// The manager reaches Sunshine: the owner pairs.
		pair("lockout", "ua-cal")
	})

	It("unpairs, rotates and restarts a desktop whose admin Secret was deleted, then opens", func() {
		watched = "remade"
		ready("remade", "ua-fen")
		pair("remade", "ua-fen")
		pass("remade")
		fake.password = string(adminSecret("remade").Data[adminPasswordKey])
		generation := deployment("remade").Generation
		Expect(k8sClient.Delete(ctx, adminSecret("remade"))).To(Succeed())

		// A new password and key: whose clients Sunshine holds is unknown,
		// and it refuses the new password.
		fake.calls = nil
		pass("remade")
		Expect(closed("remade")).To(BeTrue())
		Expect(fake.calls).To(BeEmpty())
		Expect(unpairCondition("remade").Reason).To(Equal(reasonLoginRestart))
		pass("remade")
		Expect(deployment("remade").Generation).To(Equal(generation + 1))

		// The pod restarted for it still refuses: no second restart.
		newPod("remade")
		scale("remade", 1)
		pass("remade")
		Expect(closed("remade")).To(BeTrue())
		Expect(unpairCondition("remade").Reason).To(Equal(reasonAdminAPIFailed))
		Expect(deployment("remade").Generation).To(Equal(generation + 1))

		// It takes the current one: the unpair starts over on it.
		fake.password = string(adminSecret("remade").Data[adminPasswordKey])
		fake.calls = nil
		pass("remade")
		Expect(fake.calls).To(Equal([]string{"close:closed", "unpair:closed", "list:closed", "password:closed"}))
		Expect(fake.paired).To(BeEmpty())
		finish("remade")
		Expect(deployment("remade").Generation).To(Equal(generation + 2))
		Expect(fake.password).To(Equal(string(adminSecret("remade").Data[adminPasswordKey])))
		Expect(holds("remade", "ua-fen")).To(BeTrue())
		Expect(opened("remade")).To(BeTrue())
	})

	It("refuses a home a desktop deleted with orphans left for another owner, until an admin deletes it", func() {
		watched = "orph"
		ready("orph", "ua-ann")
		pair("orph", "ua-ann")
		pass("orph")
		Expect(home("orph").Annotations[annotationClientsOf]).NotTo(Or(BeEmpty(), ContainSubstring("ua-ann")))
		former := adminSecret("orph").Data

		adopt("orph", "ua-ben")
		left := home("orph").ResourceVersion
		dep, secret := deployment("orph").ResourceVersion, adminSecret("orph").ResourceVersion
		fake.calls = nil
		for range 2 {
			Expect(pass("orph").RequeueAfter).To(BeNumerically(">", 0))
			refusedHome("orph")
		}
		// Nothing of ann's desktop taken, nothing asked of its Sunshine.
		Expect(home("orph").ResourceVersion).To(Equal(left))
		Expect(deployment("orph").ResourceVersion).To(Equal(dep))
		Expect(adminSecret("orph").ResourceVersion).To(Equal(secret))
		Expect(fake.calls).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("orph-owner"), &rbacv1.RoleBinding{}))).To(BeTrue())
		expectNameless("orph", "ua-ann")

		uid := home("orph").UID
		deleteLeft(ns, "orph")
		pass("orph")
		startPod("orph")
		fake.calls = nil
		pass("orph")
		// A fresh home, theirs at once.
		Expect(home("orph").UID).NotTo(Equal(uid))
		Expect(fake.calls).To(BeEmpty())
		Expect(holds("orph", "ua-ben")).To(BeTrue())
		Expect(opened("orph")).To(BeTrue())
		Expect(desktop("orph").Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		// ann may have read the password and the key: neither stays.
		now := adminSecret("orph").Data
		Expect(now[adminPasswordKey]).NotTo(Equal(former[adminPasswordKey]))
		Expect(now[clientsKeyKey]).NotTo(Equal(former[clientsKeyKey]))
	})

	It("stops the former desktop when a refusal cannot close its policy, and says when it can do neither", func() {
		watched = "halt"
		ready("halt", "ua-hal")
		adopt("halt", "ua-ian")
		// The API server refuses the policy, and then the Deployment too.
		refuse := map[string]bool{"policy": true}
		failing := func(obj client.Object) error {
			if obj.GetName() != "halt" {
				return nil
			}
			switch obj.(type) {
			case *networkingv1.NetworkPolicy:
				if refuse["policy"] {
					return errors.New("policy write refused")
				}
			case *appsv1.Deployment:
				if refuse["deployment"] {
					return errors.New("deployment write refused")
				}
			}
			return nil
		}
		plain := r.Client
		watching, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		r.Client = interceptor.NewClient(watching, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := failing(obj); err != nil {
					return err
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if err := failing(obj); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := failing(obj); err != nil {
					return err
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		DeferCleanup(func() { r.Client = plain })
		reason := func() *metav1.Condition {
			return meta.FindStatusCondition(desktop("halt").Status.Conditions, ConditionPodReady)
		}

		pass("halt")
		Expect(reason().Reason).To(Equal(reasonHomeRefused))
		Expect(reason().Message).To(HaveSuffix("the former desktop is stopped: its policy could not be closed"))
		left := deployment("halt")
		Expect(left.Spec.Replicas).To(Equal(ptr.To(int32(0))))
		Expect(metav1.GetControllerOf(left)).To(BeNil())

		left.Spec.Replicas = ptr.To(int32(1))
		Expect(k8sClient.Update(ctx, left)).To(Succeed())
		refuse["deployment"] = true
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key("halt")})
		Expect(err).To(HaveOccurred())
		Expect(reason().Message).To(ContainSubstring("may still take clients"))

		refuse["policy"], refuse["deployment"] = false, false
		pass("halt")
		refusedHome("halt")
		Expect(reason().Message).NotTo(ContainSubstring("former desktop is stopped"))
		Expect(deployment("halt").Spec.Replicas).To(Equal(ptr.To(int32(1))))
	})

	It("takes back a home its own owner left, with no unpair and no restart", func() {
		watched = "own"
		ready("own", "ua-cy")
		pair("own", "ua-cy")
		pass("own")
		uid := home("own").UID
		dep := deployment("own")

		adopt("own", "ua-cy")
		fake.calls = nil
		pass("own")
		Expect(fake.calls).To(BeEmpty())
		Expect(fake.paired).NotTo(BeEmpty())
		Expect(holds("own", "ua-cy")).To(BeTrue())
		Expect(opened("own")).To(BeTrue())
		Expect(desktop("own").Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
		taken := home("own")
		Expect(taken.UID).To(Equal(uid))
		Expect(metav1.IsControlledBy(taken, desktop("own"))).To(BeTrue())
		Expect(deployment("own").Generation).To(Equal(dep.Generation))
	})

	It("gives a desktop made again before its former one's children are collected a new admin password", func() {
		watched = "reborn"
		ready("reborn", "ua-gil")
		former := adminSecret("reborn").Data
		// In the background, as by default: envtest runs no garbage
		// collector, so the children stay under the former desktop.
		Expect(k8sClient.Delete(ctx, desktop("reborn"))).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key("reborn"), &vdiv1alpha1.VdiInstance{}))
		}, "10s", "100ms").Should(BeTrue())
		Expect(k8sClient.Create(ctx, newDesktop("reborn", "ua-hana"))).To(Succeed())
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("reborn")})
		Expect(err).To(MatchError(ContainSubstring("still belongs to a deleted desktop")))
		now := adminSecret("reborn")
		Expect(metav1.IsControlledBy(now, desktop("reborn"))).To(BeTrue())
		Expect(now.Data[adminPasswordKey]).NotTo(Equal(former[adminPasswordKey]))
		Expect(now.Data[clientsKeyKey]).NotTo(Equal(former[clientsKeyKey]))
	})

	It("refuses a marked home whose key is gone", func() {
		watched = "keyless"
		ready("keyless", "ua-dov")
		pass("keyless")
		deleteWithOrphans(ns, "keyless")
		Expect(k8sClient.Delete(ctx, adminSecret("keyless"))).To(Succeed())
		Expect(k8sClient.Create(ctx, newDesktop("keyless", "ua-dov"))).To(Succeed())
		pass("keyless")
		refusedHome("keyless")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("keyless-sunshine-admin"), &corev1.Secret{}))).To(BeTrue())
	})

	It("refuses a marked home to a desktop with no owner", func() {
		watched = "ownerless"
		ready("ownerless", "ua-eli")
		pass("ownerless")
		adopt("ownerless", "")
		pass("ownerless")
		refusedHome("ownerless")
	})

	It("refuses a home a former desktop left with no mark", func() {
		watched = "unrecorded"
		ready("unrecorded", "")
		// A desktop with no owner records none.
		Expect(home("unrecorded").Annotations).NotTo(HaveKey(annotationClientsOf))
		adopt("unrecorded", "ua-cid")
		fake.calls = nil
		pass("unrecorded")
		refusedHome("unrecorded")
		Expect(fake.calls).To(BeEmpty())
	})

	It("keeps a home a desktop took before marks, its clients listed first", func() {
		watched = "upgraded"
		ready("upgraded", "ua-dot")
		// As before marks: the home taken with no controller, no mark,
		// and no clientsOf.
		pvc := home("upgraded")
		pvc.OwnerReferences = nil
		delete(pvc.Annotations, annotationClientsOf)
		Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
		d := desktop("upgraded")
		d.Status.ClientsOf = ""
		meta.RemoveStatusCondition(&d.Status.Conditions, ConditionUnpairPending)
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		uid := pvc.UID

		fake.calls = nil
		pass("upgraded")
		Expect(fake.calls).To(Equal([]string{"list:closed"}))
		Expect(holds("upgraded", "ua-dot")).To(BeTrue())
		Expect(home("upgraded").UID).To(Equal(uid))
		Expect(metav1.IsControlledBy(home("upgraded"), desktop("upgraded"))).To(BeTrue())
	})

	It("keeps a home refused once whoever may patch volumes strips its mark", func() {
		watched = "stripped"
		ready("stripped", "ua-amy")
		pair("stripped", "ua-amy")
		pass("stripped")
		adopt("stripped", "ua-bo")
		pass("stripped")
		refusedHome("stripped")

		pvc := home("stripped")
		delete(pvc.Annotations, annotationClientsOf)
		Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
		left, secret := pvc.ResourceVersion, adminSecret("stripped").ResourceVersion
		fake.calls = nil
		for range 2 {
			pass("stripped")
			refusedHome("stripped")
		}
		Expect(home("stripped").ResourceVersion).To(Equal(left))
		Expect(adminSecret("stripped").ResourceVersion).To(Equal(secret))
		Expect(fake.calls).To(BeEmpty())
	})

})
