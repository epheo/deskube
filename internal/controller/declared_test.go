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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// A desktop declared one by one, in git: its owner starts and stops it
// on a claim, and nothing writes the spec git declares.
// The reconciler acts with the rights config/rbac gives the manager,
// people with what it binds them to, under the policies.
var _ = Describe("Declared desktops", Ordered, func() {
	const ns = "vdi-declared"
	var (
		r        *VdiInstanceReconciler
		probe    *sunshine.ServerInfo
		ada, ben client.Client
		dora     client.Client
	)

	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	pass := func(name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	declare := func(name, owner string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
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
		Expect(k8sClient.Create(ctx, vdi)).To(Succeed())
		pass(name)
		return vdi
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d
	}
	replicas := func(name string) int32 {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		return *dep.Spec.Replicas
	}
	onDesk := func(name, desk, user string) *vdiv1alpha1.VdiClaim {
		return &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{DesktopName: desk, User: user},
		}
	}
	status := func(name string) vdiv1alpha1.VdiClaimStatus {
		GinkgoHelper()
		c := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key(name), c)).To(Succeed())
		return c.Status
	}
	bound := func(desk string, generation int64) vdiv1alpha1.VdiClaimStatus {
		return vdiv1alpha1.VdiClaimStatus{Phase: vdiv1alpha1.ClaimBound, DesktopName: desk, ObservedGeneration: generation}
	}
	refused := func(message string) vdiv1alpha1.VdiClaimStatus {
		return vdiv1alpha1.VdiClaimStatus{Phase: vdiv1alpha1.ClaimRefused, ObservedGeneration: 1, Message: message}
	}
	running := func(c client.Client, name string, value bool) {
		GinkgoHelper()
		data, err := json.Marshal(map[string]any{"spec": map[string]any{"running": value}})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Patch(ctx, onDesk(name, "", ""), client.RawPatch(types.MergePatchType, data))).To(Succeed())
	}
	// envtest runs no kubelet and no deployment controller: the test plays both.
	scaled := func(name string, ready int32) {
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
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.128.0.11"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		scaled(name, 1)
		probe = &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}
		pass(name)
		Expect(desktop(name).Status.Phase).To(Equal(vdiv1alpha1.PhaseReady))
	}
	stopPod := func(name string) {
		GinkgoHelper()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: ns}}
		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		scaled(name, 0)
		pass(name)
	}
	idleFor := func(name string, d time.Duration) {
		GinkgoHelper()
		vdi := desktop(name)
		vdi.Status.LastActive = &metav1.Time{Time: time.Now().Add(-d)}
		Expect(k8sClient.Status().Update(ctx, vdi)).To(Succeed())
	}
	byPolicy := func(message string) OmegaMatcher {
		return SatisfyAll(
			WithTransform(apierrors.IsForbidden, BeTrue()),
			MatchError(ContainSubstring("ValidatingAdmissionPolicy")),
			MatchError(ContainSubstring(message)),
		)
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		installClaimPolicy(ns)
		installClaimUserRole()
		installOwnerGrantsPolicy(ns)
		installPoolFieldsPolicy(ns)
		installPolicy(policyFile, policyBindingFile, ns)
		// An admin of claims, as config/rbac ships one.
		editor := &rbacv1.ClusterRole{}
		Expect(readManifest(claimEditorRoleFile, editor)).To(Succeed())
		editor.Name = "declared-claim-editor"
		Expect(k8sClient.Create(ctx, editor)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, editor)
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "claim-admins", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "declared-dora"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: editor.Name},
		})).To(Succeed())

		manager := managerClient("declared-manager")
		r = &VdiInstanceReconciler{
			Client: manager, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			AdminClient: func(string, int32, string, string) PairingClient { return &fakeSunshine{} },
			Probe: func(context.Context, string, int32) (*sunshine.ServerInfo, error) {
				if probe == nil {
					return nil, errors.New("connection refused")
				}
				return probe, nil
			},
		}
		ada, ben, dora = userClient("declared-ada"), userClient("declared-ben"), userClient("declared-dora")
		// RBAC takes effect a moment after it is created.
		Eventually(func() error {
			return manager.List(ctx, &vdiv1alpha1.VdiClaimList{}, client.InNamespace(ns))
		}, "20s", "200ms").Should(Succeed())
		declare("ada-desk", "declared-ada")
		declare("ben-desk", "declared-ben")
	})

	It("gives its owner the claim verbs, to claim it", func() {
		vdi := desktop("ada-desk")
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, key("ada-desk-owner-claim"), binding)).To(Succeed())
		// The shipped role, which the manager may bind and whose create and
		// update it does not hold.
		Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: DefaultClaimUserRole}))
		Expect(binding.Subjects).To(Equal([]rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "declared-ada"}}))
		Expect(metav1.IsControlledBy(binding, vdi)).To(BeTrue())
		Expect(binding.Labels).To(HaveKeyWithValue(labelManagedBy, managedBy))

		Eventually(func() error {
			return ada.Create(ctx, onDesk("ada", "ada-desk", "declared-ada"))
		}, "20s", "200ms").Should(Succeed())
		pass("ada-desk")
		Expect(status("ada")).To(Equal(bound("ada-desk", 1)))
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
	})

	It("stops and starts on its owner's claim, and leaves the spec as declared", func() {
		before := desktop("ada-desk")
		running(ada, "ada", false)
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(BeZero())
		d := desktop("ada-desk")
		Expect(d.Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))
		Expect(*d.Spec.Running).To(BeTrue())
		Expect(d.Generation).To(Equal(before.Generation))
		Expect(status("ada")).To(Equal(bound("ada-desk", 2)))

		running(ada, "ada", true)
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
		Expect(desktop("ada-desk").Generation).To(Equal(before.Generation))

		// Git turns it off over any claim.
		d = desktop("ada-desk")
		d.Spec.Running = ptr.To(false)
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(BeZero())
		d = desktop("ada-desk")
		d.Spec.Running = ptr.To(true)
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
	})

	It("counts the claim of its owner alone", func() {
		// ben holds the claim verbs, for his own desktop.
		Eventually(func() error {
			return ben.Create(ctx, onDesk("ben-on-ada", "ada-desk", "declared-ben"), client.DryRunAll)
		}, "20s", "200ms").Should(byPolicy("only the owner of VdiInstance ada-desk may claim it"))
		Expect(ben.Create(ctx, onDesk("ben-for-ada", "ada-desk", "declared-ada"))).
			To(byPolicy("spec.user must be your own username"))

		// Made by an admin of claims, the policy lets it through: it
		// cannot read the desktop. The manager refuses it, and it stops nothing.
		stop := onDesk("ben-on-ada", "ada-desk", "declared-ben")
		stop.Spec.Running = ptr.To(false)
		Expect(dora.Create(ctx, stop)).To(Succeed())
		// A second claim of the owner's own.
		again := onDesk("ada-again", "ada-desk", "declared-ada")
		again.Spec.Running = ptr.To(false)
		Expect(ada.Create(ctx, again)).To(Succeed())
		pass("ada-desk")
		Expect(status("ben-on-ada")).To(Equal(refused("only the owner of VdiInstance ada-desk may claim it")))
		Expect(status("ada-again")).To(Equal(refused("declared-ada already has claim ada on VdiInstance ada-desk")))
		Expect(status("ada")).To(Equal(bound("ada-desk", 3)))
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
		Expect(ada.Delete(ctx, again)).To(Succeed())
		Expect(dora.Delete(ctx, stop)).To(Succeed())
	})

	It("follows its owner: a claim made before is no longer theirs", func() {
		Expect(ben.Create(ctx, onDesk("ben", "ben-desk", "declared-ben"))).To(Succeed())
		running(ben, "ben", false)
		pass("ben-desk")
		Expect(replicas("ben-desk")).To(BeZero())

		d := desktop("ben-desk")
		d.Spec.Owner = "declared-cy"
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("ben-desk")
		refusal := refused("only the owner of VdiInstance ben-desk may claim it")
		refusal.ObservedGeneration = 2
		Expect(status("ben")).To(Equal(refusal))
		// The claim verbs go to its new owner. It stays stopped, as the
		// claim that held it left it, until a claim of theirs starts it.
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, key("ben-desk-owner-claim"), binding)).To(Succeed())
		Expect(binding.Subjects).To(ConsistOf(HaveField("Name", "declared-cy")))
		Expect(replicas("ben-desk")).To(BeZero())
		Expect(dora.Create(ctx, onDesk("cy", "ben-desk", "declared-cy"))).To(Succeed())
		pass("ben-desk")
		Expect(replicas("ben-desk")).To(Equal(int32(1)))
		Expect(dora.Delete(ctx, onDesk("cy", "", ""))).To(Succeed())
		// With the desktop its user lost the claim verbs: an admin deletes
		// the claim, as a pool's for a subject removed.
		Eventually(func() error {
			return ben.Delete(ctx, onDesk("ben", "", ""), client.DryRunAll)
		}, "20s", "200ms").Should(WithTransform(apierrors.IsForbidden, BeTrue()))
		Expect(dora.Delete(ctx, onDesk("ben", "", ""))).To(Succeed())

		// No owner: no claim verbs, and no claim counts.
		d = desktop("ben-desk")
		d.Spec.Owner = ""
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("ben-desk")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("ben-desk-owner-claim"), &rbacv1.RoleBinding{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("ben-desk-owner"), &rbacv1.Role{}))).To(BeTrue())
	})

	It("takes its grants from a former owner at once, whatever ends the pass", func() {
		moving := &vdiv1alpha1.VdiClass{
			ObjectMeta: metav1.ObjectMeta{Name: "declared-moving"},
			Spec: vdiv1alpha1.VdiClassSpec{
				Image:  testImage,
				Expose: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
			},
		}
		Expect(k8sClient.Create(ctx, moving)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, moving)
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "moving-desk", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{ClassName: moving.Name, Owner: "declared-ada"},
		})).To(Succeed())
		pass("moving-desk")
		subjects := func(name string) []rbacv1.Subject {
			GinkgoHelper()
			b := &rbacv1.RoleBinding{}
			err := k8sClient.Get(ctx, key(name), b)
			if apierrors.IsNotFound(err) {
				return nil
			}
			Expect(err).NotTo(HaveOccurred())
			return b.Subjects
		}
		Expect(subjects("moving-desk-owner")).To(ConsistOf(HaveField("Name", "declared-ada")))
		Expect(subjects("moving-desk-owner-claim")).To(ConsistOf(HaveField("Name", "declared-ada")))
		d := desktop("moving-desk")
		d.Status.Pairing = &vdiv1alpha1.PairingStatus{
			Request: "ada-laptop", ClientName: "laptop", Phase: vdiv1alpha1.PairingPaired,
			Message: "paired as laptop", RequestedAt: &metav1.Time{Time: time.Now()},
		}
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())

		// The pass stops at the missing class, before the owner's RBAC.
		d = desktop("moving-desk")
		d.Spec.Owner, d.Spec.ClassName = "declared-ben", "declared-gone"
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("moving-desk")
		Expect(desktop("moving-desk").Status.Conditions).To(ContainElement(HaveField("Reason", "ClassNotFound")))
		// ada's pairing, and the name she gave her client, are not ben's to read.
		Expect(desktop("moving-desk").Status.Pairing).To(BeNil())
		Expect(subjects("moving-desk-owner")).To(BeEmpty())
		Expect(subjects("moving-desk-owner-claim")).To(BeEmpty())
		Eventually(func() error {
			return ada.Get(ctx, key("moving-desk"), &vdiv1alpha1.VdiInstance{})
		}, "20s", "200ms").Should(WithTransform(apierrors.IsForbidden, BeTrue()))

		d = desktop("moving-desk")
		d.Spec.ClassName = moving.Name
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("moving-desk")
		Expect(subjects("moving-desk-owner")).To(ConsistOf(HaveField("Name", "declared-ben")))
		Expect(subjects("moving-desk-owner-claim")).To(ConsistOf(HaveField("Name", "declared-ben")))
	})

	It("refuses a claim on a pool's desktop: the pool's claim starts and stops it", func() {
		pooled := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: "design-ada", Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiPool", Name: "design",
					UID: "0b2f8a4e-6f0b-4a53-9e0c-0d3a6b7c8d9e", Controller: ptr.To(true),
				}},
			},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: "declared-ada",
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}},
			},
		}
		Expect(k8sClient.Create(ctx, pooled)).To(Succeed())
		pass("design-ada")
		// Its owner gets the claim verbs with the pool, not here.
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("design-ada-owner-claim"), &rbacv1.RoleBinding{}))).To(BeTrue())

		stop := onDesk("ada-design", "design-ada", "declared-ada")
		stop.Spec.Running = ptr.To(false)
		Expect(dora.Create(ctx, stop)).To(Succeed())
		pass("design-ada")
		Expect(status("ada-design")).To(Equal(refused("VdiInstance design-ada is a desktop of pool design: claim one there")))
		Expect(replicas("design-ada")).To(Equal(int32(1)))
		Expect(dora.Delete(ctx, stop)).To(Succeed())
	})

	It("says when its spec.running powers it off, which only an admin turns on", func() {
		// As the idle stop, or its owner, left it before claims.
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "old-desk", Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: "declared-ada", Running: ptr.To(false),
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}},
			},
		})).To(Succeed())
		pass("old-desk")
		Eventually(func() error {
			return ada.Create(ctx, onDesk("ada-old", "old-desk", "declared-ada"))
		}, "20s", "200ms").Should(Succeed())
		pass("old-desk")
		Expect(replicas("old-desk")).To(BeZero())
		powered := bound("old-desk", 1)
		powered.Message = "VdiInstance old-desk is powered off by its spec.running: an admin turns it on"
		Expect(status("ada-old")).To(Equal(powered))
		// Its owner may not: the policy holds spec.running.
		on := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"running":true}}`))
		Eventually(func() error {
			return ada.Patch(ctx, desktop("old-desk"), on)
		}, "20s", "200ms").Should(byPolicy("only an admin may change spec.running"))

		Expect(k8sClient.Patch(ctx, desktop("old-desk"), on)).To(Succeed())
		pass("old-desk")
		Expect(replicas("old-desk")).To(Equal(int32(1)))
		Expect(status("ada-old")).To(Equal(bound("old-desk", 1)))
	})

	It("keeps a claim on a desktop yet to come waiting, and binds it once it comes", func() {
		Expect(dora.Create(ctx, onDesk("ada-later", "later-desk", "declared-ada"))).To(Succeed())
		Expect(desktopOfClaim(ctx, onDesk("ada-later", "later-desk", "declared-ada"))).
			To(ConsistOf(ctrl.Request{NamespacedName: key("later-desk")}))
		pass("later-desk")
		Expect(status("ada-later")).To(Equal(vdiv1alpha1.VdiClaimStatus{
			Phase: vdiv1alpha1.ClaimWaiting, Message: "VdiInstance later-desk does not exist",
		}))
		declare("later-desk", "declared-ada")
		Expect(status("ada-later")).To(Equal(bound("later-desk", 1)))

		// A claim on a desktop wakes no pool, and a pool's no desktop.
		Expect(poolOfClaim(ctx, onDesk("ada-later", "later-desk", "declared-ada"))).To(BeEmpty())
		Expect(desktopOfClaim(ctx, &vdiv1alpha1.VdiClaim{Spec: vdiv1alpha1.VdiClaimSpec{PoolName: "design"}})).To(BeEmpty())
	})

	It("stays stopped once its stopped claim is deleted, and runs as declared once a running one is", func() {
		running(ada, "ada", false)
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(BeZero())
		Expect(ada.Delete(ctx, onDesk("ada", "", ""))).To(Succeed())
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(BeZero())
		Expect(desktop("ada-desk").Status.IdleStopped).NotTo(BeNil())
		Expect(*desktop("ada-desk").Spec.Running).To(BeTrue())

		// Its owner's claim starts it again.
		Expect(ada.Create(ctx, onDesk("ada", "ada-desk", "declared-ada"))).To(Succeed())
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
		Expect(desktop("ada-desk").Status.IdleStopped).To(BeNil())
		Expect(ada.Delete(ctx, onDesk("ada", "", ""))).To(Succeed())
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
	})

	It("stops an idle desktop no claim holds in its status, and its owner's claim wakes it", func() {
		d := desktop("ada-desk")
		d.Spec.IdleTimeout = &metav1.Duration{Duration: time.Minute}
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		startPod("ada-desk")
		declared := desktop("ada-desk")

		idleFor("ada-desk", 2*time.Minute)
		pass("ada-desk")
		d = desktop("ada-desk")
		Expect(d.Status.IdleStopped.Time).To(BeTemporally("~", time.Now(), 10*time.Second))
		Expect(d.Status.Phase).To(Equal(vdiv1alpha1.PhaseStopping))
		// Nothing for Argo CD's self-heal to put back.
		Expect(d.Spec).To(Equal(declared.Spec))
		Expect(d.Generation).To(Equal(declared.Generation))
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(BeZero())
		stopPod("ada-desk")
		Expect(desktop("ada-desk").Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))
		// It stays off, pass after pass.
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(BeZero())

		Expect(ada.Create(ctx, onDesk("ada", "ada-desk", "declared-ada"))).To(Succeed())
		pass("ada-desk")
		Expect(desktop("ada-desk").Status.IdleStopped).To(BeNil())
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
		Expect(status("ada")).To(Equal(bound("ada-desk", 1)))
	})

	It("keeps an idle stop through every change to its spec but an off a pass sees", func() {
		declare("pin-desk", "declared-ada")
		d := desktop("pin-desk")
		d.Spec.IdleTimeout = &metav1.Duration{Duration: time.Minute}
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		Eventually(func() error {
			return ada.Create(ctx, pairingRequest("ada-laptop", ns, "pin-desk", "declared-ada", "4693"))
		}, "20s", "200ms").Should(Succeed())
		startPod("pin-desk")
		// Idle for two minutes, and the request waited ten.
		d = desktop("pin-desk")
		Expect(d.Status.Pairing.Request).To(Equal("ada-laptop"))
		d.Status.LastActive = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
		d.Status.Pairing.RequestedAt = &metav1.Time{Time: time.Now().Add(-11 * time.Minute)}
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		pass("pin-desk")
		d = desktop("pin-desk")
		Expect(d.Status.IdleStopped).NotTo(BeNil())
		Expect(d.Status.Pairing.Phase).To(Equal(vdiv1alpha1.PairingFailed))
		err := k8sClient.Get(ctx, key("ada-laptop"), &vdiv1alpha1.VdiPairing{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		// Its own deletion of the request started nothing.
		pass("pin-desk")
		Expect(replicas("pin-desk")).To(BeZero())
		stopPod("pin-desk")
		Expect(replicas("pin-desk")).To(BeZero())

		// One commit bumping the image of every desktop starts none.
		d = desktop("pin-desk")
		d.Spec.Image = "registry.example/desktop:2"
		Expect(k8sClient.Update(ctx, d)).To(Succeed())
		pass("pin-desk")
		Expect(replicas("pin-desk")).To(BeZero())
		// Nor its owner's request.
		Expect(ada.Create(ctx, pairingRequest("ada-phone", ns, "pin-desk", "declared-ada", "1357"))).To(Succeed())
		pass("pin-desk")
		Expect(replicas("pin-desk")).To(BeZero())

		power := func(on bool) {
			GinkgoHelper()
			d := desktop("pin-desk")
			d.Spec.Running = ptr.To(on)
			Expect(k8sClient.Update(ctx, d)).To(Succeed())
		}
		// Off and on synced as two writes no pass sees apart: it takes two syncs.
		power(false)
		power(true)
		pass("pin-desk")
		Expect(replicas("pin-desk")).To(BeZero())
		// Off, a pass, then on.
		power(false)
		pass("pin-desk")
		power(true)
		pass("pin-desk")
		Expect(replicas("pin-desk")).To(Equal(int32(1)))
		Expect(desktop("pin-desk").Status.IdleStopped).To(BeNil())
	})

	It("stops an idle desktop on its owner's claim, not on the desktop", func() {
		startPod("ada-desk")
		declared := desktop("ada-desk")
		idleFor("ada-desk", 2*time.Minute)
		pass("ada-desk")
		c := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key("ada"), c)).To(Succeed())
		Expect(*c.Spec.Running).To(BeFalse())
		d := desktop("ada-desk")
		Expect(d.Spec).To(Equal(declared.Spec))
		Expect(d.Status.IdleStopped).To(BeNil())
		Expect(d.Status.Phase).To(Equal(vdiv1alpha1.PhaseStopping))
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(BeZero())
		stopPod("ada-desk")

		// Its owner starts it again where it was stopped.
		running(ada, "ada", true)
		pass("ada-desk")
		Expect(replicas("ada-desk")).To(Equal(int32(1)))
		Expect(desktop("ada-desk").Generation).To(Equal(declared.Generation))
	})
})
