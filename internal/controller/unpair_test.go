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

// An owner is set once: Sunshine holds clients its owner did not pair
// in two cases alone. A first owner, on a desktop someone paired
// clients on by hand. A desktop made again for another owner, on the
// home one deleted with orphans left.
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
		return equality.Semantic.DeepEqual(policy(name), desktopPolicy(name, loadBalancerBasePort, false, managerNS))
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
	}
	startPod := func(name string) {
		GinkgoHelper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: ns, Labels: map[string]string{labelInstance: name}},
			Spec:       corev1.PodSpec{NodeName: "node-u", Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.128.6.9"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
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
	// pairedByHand plays an admin who paired a tablet through the web UI.
	pairedByHand := func() {
		fake.paired = []sunshine.PairedClient{{Name: "admin-tablet", UUID: "t1"}}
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
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("%s-r%d", name, rolls[name]), Namespace: ns,
				Labels: map[string]string{labelInstance: name}, Annotations: deployment(name).Spec.Template.Annotations,
			},
			Spec: corev1.PodSpec{NodeName: "node-u", Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.128.6.10"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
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

	It("closes to clients, closes the app, unpairs, checks, and only then reopens", func() {
		watched = "handover"
		ready("handover", "ua-alice")
		pair("handover", "ua-alice")
		Expect(holds("handover", "ua-alice")).To(BeTrue())
		Expect(opened("handover")).To(BeTrue())

		adopt("handover", "ua-bob")
		fake.calls = nil
		Expect(pass("handover").RequeueAfter).To(BeNumerically("<=", time.Second))
		Expect(fake.calls).To(Equal([]string{"close:closed", "unpair:closed", "list:closed", "password:closed"}))
		Expect(fake.paired).To(BeEmpty())
		// alice's programs still run: closed until the new pod.
		Expect(desktop("handover").Status.ClientsOf).NotTo(BeEmpty())
		Expect(holds("handover", "ua-bob")).To(BeFalse())
		Expect(unpairCondition("handover").Reason).To(Equal(reasonRestarting))
		Expect(closed("handover")).To(BeTrue())
		generation := deployment("handover").Generation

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
			Expect(d.Status.Pairing.Message).To(Equal("waiting for the former owner's clients to be removed"))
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
		ready("parked", "ua-fay")
		pair("parked", "ua-fay")
		set("parked", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(false) })
		pass("parked")
		stopPod("parked")
		pass("parked")
		Expect(desktop("parked").Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))

		adopt("parked", "ua-gus", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Running = ptr.To(false) })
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
		Expect(fake.calls).To(Equal([]string{"close:closed", "unpair:closed", "list:closed", "password:closed"}))
		finish("parked")
		Expect(opened("parked")).To(BeTrue())
		Expect(holds("parked", "ua-gus")).To(BeTrue())
	})

	It("changes the admin password a former owner could read, before reopening", func() {
		watched = "rotated"
		// The web UI published: the owner Role reads the admin Secret.
		webUI := func(d *vdiv1alpha1.VdiInstance) { d.Spec.Expose.WebUI = ptr.To(true) }
		ready("rotated", "ua-lou", webUI)
		old := string(adminSecret("rotated").Data[adminPasswordKey])
		fake.password = old
		lou := userClient("ua-lou")
		Eventually(func() error {
			return lou.Get(ctx, key("rotated-sunshine-admin"), &corev1.Secret{})
		}, "20s", "200ms").Should(Succeed())

		adopt("rotated", "ua-max", webUI)
		fake.calls = nil
		pass("rotated")
		Expect(fake.calls).To(Equal([]string{"close:closed", "unpair:closed", "list:closed", "password:closed"}))
		secret := adminSecret("rotated")
		now := string(secret.Data[adminPasswordKey])
		Expect(now).NotTo(Equal(old))
		Expect(secret.Data).NotTo(HaveKey(adminPendingKey))
		Expect(fake.password).To(Equal(now))
		refused(old)
		finish("rotated")
		Expect(holds("rotated", "ua-max")).To(BeTrue())
		// Revoked on the first pass, before the new password existed.
		Eventually(func() error {
			return lou.Get(ctx, key("rotated-sunshine-admin"), &corev1.Secret{})
		}, "20s", "200ms").Should(WithTransform(apierrors.IsForbidden, BeTrue()))
	})

	It("reuses a pending password Sunshine never got, after a crash", func() {
		watched = "crash-before"
		ready("crash-before", "ua-ned")
		old := string(adminSecret("crash-before").Data[adminPasswordKey])
		fake.password = old
		adopt("crash-before", "ua-ola")
		// The pending password is stored, and Sunshine never gets it.
		fake.changeErr = errors.New("connection reset")
		pass("crash-before")
		secret := adminSecret("crash-before")
		Expect(string(secret.Data[adminPasswordKey])).To(Equal(old))
		pending := string(secret.Data[adminPendingKey])
		Expect(pending).NotTo(BeEmpty())
		Expect(fake.password).To(Equal(old))
		Expect(closed("crash-before")).To(BeTrue())
		Expect(holds("crash-before", "ua-ned")).To(BeTrue())

		fake.changeErr = nil
		pass("crash-before")
		secret = adminSecret("crash-before")
		Expect(string(secret.Data[adminPasswordKey])).To(Equal(pending))
		Expect(secret.Data).NotTo(HaveKey(adminPendingKey))
		Expect(fake.password).To(Equal(pending))
		refused(old)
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

	It("unpairs the clients someone paired by hand before a warm desktop's first holder", func() {
		watched = "handed"
		ready("handed", "")
		pairedByHand()
		set("handed", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-sam" })
		fake.calls = nil
		pass("handed")
		Expect(fake.calls).To(Equal([]string{"list:open", "close:closed", "unpair:closed", "list:closed", "password:closed"}))
		Expect(fake.paired).To(BeEmpty())
		finish("handed")
		Expect(holds("handed", "ua-sam")).To(BeTrue())
		Expect(opened("handed")).To(BeTrue())
	})

	It("rotates and restarts a first owner's desktop whose retry lists no client", func() {
		watched = "first-retry"
		ready("first-retry", "")
		old := string(adminSecret("first-retry").Data[adminPasswordKey])
		fake.password = old
		pairedByHand()
		set("first-retry", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Owner = "ua-ike" })
		// Unpaired, then the password change fails.
		fake.changeErr = errors.New("connection reset")
		pass("first-retry")
		Expect(fake.paired).To(BeEmpty())
		Expect(unpairCondition("first-retry").Reason).To(Equal(reasonAdminAPIFailed))

		// None to list now: the path still runs to its end.
		fake.changeErr = nil
		fake.calls = nil
		pass("first-retry")
		Expect(fake.calls).To(ContainElements("close:closed", "unpair:closed", "password:closed"))
		Expect(string(adminSecret("first-retry").Data[adminPasswordKey])).NotTo(Equal(old))
		refused(old)
		Expect(closed("first-retry")).To(BeTrue())
		Expect(holds("first-retry", "ua-ike")).To(BeFalse())
		finish("first-retry")
		Expect(holds("first-retry", "ua-ike")).To(BeTrue())
		Expect(opened("first-retry")).To(BeTrue())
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

	It("lets the new owner read the admin Secret only once the unpair is done", func() {
		watched = "granted"
		webUI := func(d *vdiv1alpha1.VdiInstance) { d.Spec.Expose.WebUI = ptr.To(true) }
		ready("granted", "ua-vic", webUI)
		fake.password = string(adminSecret("granted").Data[adminPasswordKey])
		fake.unpairErr = errors.New("unpair refused")
		adopt("granted", "ua-wes", webUI)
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

	It("unpairs and rotates a home a desktop deleted with orphans leaves to another of its name", func() {
		watched = "orph"
		ready("orph", "ua-ann")
		pair("orph", "ua-ann")
		old := string(adminSecret("orph").Data[adminPasswordKey])
		fake.password = old
		home := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, key("orph-home"), home)).To(Succeed())
		record, uid := home.Annotations[annotationClientsOf], home.UID
		Expect(record).NotTo(BeEmpty())
		Expect(record).NotTo(ContainSubstring("ua-ann"))

		// Made again for ben; its first pass ends at a missing class.
		adopt("orph", "ua-ben", func(d *vdiv1alpha1.VdiInstance) { d.Spec.Image, d.Spec.ClassName = "", "unpair-missing" })
		pass("orph")
		// Ann's clients, unnamed; her pod admits nobody, her binding is gone.
		Expect(desktop("orph").Status.ClientsOf).To(Equal(record))
		Expect(policy("orph").Ingress).To(BeEmpty())
		err := k8sClient.Get(ctx, key("orph-owner"), &rbacv1.RoleBinding{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		set("orph", func(d *vdiv1alpha1.VdiInstance) { d.Spec.ClassName, d.Spec.Image = "", testImage })
		fake.calls = nil
		pass("orph")
		Expect(fake.calls).To(Equal([]string{"close:closed", "unpair:closed", "list:closed", "password:closed"}))
		finish("orph")
		Expect(holds("orph", "ua-ben")).To(BeTrue())
		Expect(fake.paired).To(BeEmpty())
		Expect(string(adminSecret("orph").Data[adminPasswordKey])).NotTo(Equal(old))
		refused(old)
		pass("orph")
		Expect(k8sClient.Get(ctx, key("orph-home"), home)).To(Succeed())
		Expect(home.UID).To(Equal(uid))
		Expect(home.Annotations[annotationClientsOf]).NotTo(Or(BeEmpty(), Equal(record)))
	})

	It("lists the clients of an adopted home no owner recorded before its owner takes it", func() {
		watched = "unrecorded"
		ready("unrecorded", "")
		// A home made by hand, or by a desktop with no owner: no record.
		home := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, key("unrecorded-home"), home)).To(Succeed())
		Expect(home.Annotations).NotTo(HaveKey(annotationClientsOf))

		adopt("unrecorded", "ua-cid")
		fake.calls = nil
		pass("unrecorded")
		Expect(fake.calls).To(Equal([]string{"list:closed"}))
		Expect(holds("unrecorded", "ua-cid")).To(BeTrue())
	})

	It("names no former owner on the desktop or its home, during the unpair or after", func() {
		watched = "nameless"
		webUI := func(d *vdiv1alpha1.VdiInstance) { d.Spec.Expose.WebUI = ptr.To(true) }
		ready("nameless", "ua-dora", webUI)
		pair("nameless", "ua-dora")
		pass("nameless")
		former := desktop("nameless").Status.ClientsOf
		formerKey := string(adminSecret("nameless").Data[clientsKeyKey])
		adopt("nameless", "ua-erik", webUI)
		fake.unpairErr = errors.New("unpair refused")
		pass("nameless")
		Expect(desktop("nameless").Status.ClientsOf).To(Equal(former))
		expectNameless("nameless", "ua-dora")
		fake.unpairErr = nil
		pass("nameless")
		expectNameless("nameless", "ua-dora")
		finish("nameless")
		pass("nameless")
		Expect(holds("nameless", "ua-erik")).To(BeTrue())
		expectNameless("nameless", "ua-dora")
		// A new key: the new owner, who reads it now, cannot test names
		// against the mark they saw during the unpair.
		key := adminSecret("nameless").Data[clientsKeyKey]
		Expect(string(key)).NotTo(Equal(formerKey))
		Expect(clientsMark(key, "ua-dora")).NotTo(Equal(former))
	})
})
