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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var _ = Describe("Restart requests", Ordered, func() {
	const (
		ns     = "vdi-restart"
		first  = "2026-11-28T10:00:00Z"
		second = "2026-11-28T10:05:00Z"
	)
	var (
		r     *VdiInstanceReconciler
		probe *sunshine.ServerInfo
	)

	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	pass := func(name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	desktop := func(name string) *vdiv1alpha1.VdiInstance {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
		return d
	}
	deployment := func(name string) *appsv1.Deployment {
		GinkgoHelper()
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key(name), dep)).To(Succeed())
		return dep
	}
	stamp := func(name string) string { return deployment(name).Spec.Template.Annotations[annotationRestart] }
	image := func(name string) string { return deployment(name).Spec.Template.Spec.Containers[0].Image }
	pending := func(name string) metav1.ConditionStatus {
		GinkgoHelper()
		cond := meta.FindStatusCondition(desktop(name).Status.Conditions, ConditionUpdatePending)
		Expect(cond).NotTo(BeNil())
		return cond.Status
	}
	// As oc annotate writes it; nil removes it.
	request := func(name string, value any) {
		GinkgoHelper()
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{annotationRestart: value}}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Patch(ctx, &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
			client.RawPatch(types.MergePatchType, body))).To(Succeed())
	}
	declare := func(name string, running bool) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Running: ptr.To(running),
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{
					ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
					Host:            "desk.example.org",
				},
			},
		})).To(Succeed())
		pass(name)
	}
	// envtest runs no kubelet and no deployment controller: the test plays
	// both. The manager learns the session state from the probe, a pass later.
	inSession := func(name string) {
		GinkgoHelper()
		declare(name, true)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: ns, Labels: map[string]string{labelInstance: name}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.PodIP = "10.128.0.21"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		dep := deployment(name)
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		probe = &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_BUSY"}
		pass(name)
		Expect(desktop(name).Status.SessionState).To(Equal(sessionBusy))
	}
	heldImage := func(name string) {
		GinkgoHelper()
		vdi := desktop(name)
		vdi.Spec.Image = "registry.example/desktop:2"
		Expect(k8sClient.Update(ctx, vdi)).To(Succeed())
		pass(name)
		Expect(image(name)).To(Equal(testImage))
		Expect(pending(name)).To(Equal(metav1.ConditionTrue))
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, string, int32) (*sunshine.ServerInfo, error) {
				if probe == nil {
					return nil, errors.New("connection refused")
				}
				return probe, nil
			},
		}
	})

	It("rolls a request out at once, in a session", func() {
		inSession("rs-session")
		request("rs-session", first)
		pass("rs-session")
		Expect(stamp("rs-session")).To(Equal(first))
		Expect(*deployment("rs-session").Spec.Replicas).To(Equal(int32(1)))
		Expect(desktop("rs-session").Status.Restart).To(Equal(first))
	})

	It("takes a change held for the session with it", func() {
		inSession("rs-held")
		heldImage("rs-held")
		request("rs-held", first)
		pass("rs-held")
		Expect(stamp("rs-held")).To(Equal(first))
		Expect(image("rs-held")).To(Equal("registry.example/desktop:2"))
		Expect(pending("rs-held")).To(Equal(metav1.ConditionFalse))
	})

	It("rolls the same value out once", func() {
		inSession("rs-twice")
		request("rs-twice", first)
		pass("rs-twice")
		before := deployment("rs-twice").ResourceVersion
		// As a sync that keeps it, or applies it again.
		request("rs-twice", first)
		pass("rs-twice")
		Expect(deployment("rs-twice").ResourceVersion).To(Equal(before))
		// Spent: a later change waits for the session, as any does.
		heldImage("rs-twice")
		Expect(deployment("rs-twice").ResourceVersion).To(Equal(before))
		Expect(desktop("rs-twice").Status.Restart).To(Equal(first))
	})

	It("restarts nothing when the request is removed", func() {
		inSession("rs-removed")
		request("rs-removed", first)
		pass("rs-removed")
		before := deployment("rs-removed").ResourceVersion
		// As a sync with Replace=true drops it.
		request("rs-removed", nil)
		pass("rs-removed")
		Expect(pending("rs-removed")).To(Equal(metav1.ConditionFalse))
		// Nor once the session ends.
		probe = &sunshine.ServerInfo{StatusCode: 200, State: "SUNSHINE_SERVER_FREE"}
		pass("rs-removed")
		pass("rs-removed")
		Expect(deployment("rs-removed").ResourceVersion).To(Equal(before))
		Expect(stamp("rs-removed")).To(Equal(first))
		Expect(desktop("rs-removed").Status.Restart).To(Equal(first))
		// A new request still goes in.
		request("rs-removed", second)
		pass("rs-removed")
		Expect(stamp("rs-removed")).To(Equal(second))
	})

	It("leaves a stopped desktop stopped", func() {
		declare("rs-stopped", false)
		request("rs-stopped", first)
		pass("rs-stopped")
		Expect(stamp("rs-stopped")).To(Equal(first))
		Expect(*deployment("rs-stopped").Spec.Replicas).To(BeZero())
		vdi := desktop("rs-stopped")
		Expect(vdi.Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))
		Expect(vdi.Status.Restart).To(Equal(first))

		// As the idle stop leaves one no claim holds.
		declare("rs-idle", true)
		vdi = desktop("rs-idle")
		vdi.Status.IdleStopped = ptr.To(metav1.Now())
		Expect(k8sClient.Status().Update(ctx, vdi)).To(Succeed())
		pass("rs-idle")
		Expect(*deployment("rs-idle").Spec.Replicas).To(BeZero())
		request("rs-idle", first)
		pass("rs-idle")
		Expect(stamp("rs-idle")).To(Equal(first))
		Expect(*deployment("rs-idle").Spec.Replicas).To(BeZero())
		Expect(desktop("rs-idle").Status.Phase).To(Equal(vdiv1alpha1.PhaseStopped))
	})

	It("rolls out no value longer than 64 bytes", func() {
		declare("rs-long", true)
		request("rs-long", first)
		pass("rs-long")
		before := deployment("rs-long").ResourceVersion
		request("rs-long", strings.Repeat("x", 65))
		pass("rs-long")
		Expect(deployment("rs-long").ResourceVersion).To(Equal(before))
		Expect(stamp("rs-long")).To(Equal(first))
		Expect(desktop("rs-long").Status.Restart).To(Equal(first))
		request("rs-long", strings.Repeat("x", 64))
		pass("rs-long")
		Expect(stamp("rs-long")).To(Equal(strings.Repeat("x", 64)))
		Expect(desktop("rs-long").Status.Restart).To(Equal(strings.Repeat("x", 64)))
	})

	It("refuses a request carrying the uid of a desktop since made again", func() {
		// No pass: the API server alone answers.
		made := func() *vdiv1alpha1.VdiInstance {
			GinkgoHelper()
			vdi := &vdiv1alpha1.VdiInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "rs-uid", Namespace: ns},
				Spec:       vdiv1alpha1.VdiInstanceSpec{Image: testImage},
			}
			Expect(k8sClient.Create(ctx, vdi)).To(Succeed())
			return vdi
		}
		old := made()
		Expect(k8sClient.Delete(ctx, old)).To(Succeed())
		made()
		withUID := func(uid types.UID) error {
			body, err := json.Marshal(map[string]any{"metadata": map[string]any{
				"uid": uid, "annotations": map[string]any{annotationRestart: first},
			}})
			Expect(err).NotTo(HaveOccurred())
			return k8sClient.Patch(ctx, &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: "rs-uid", Namespace: ns}},
				client.RawPatch(types.MergePatchType, body))
		}
		// 422: metadata.uid is immutable.
		Expect(withUID(old.UID)).To(WithTransform(apierrors.IsInvalid, BeTrue()))
		Expect(desktop("rs-uid").Annotations).NotTo(HaveKey(annotationRestart))
		Expect(withUID(desktop("rs-uid").UID)).To(Succeed())
		Expect(desktop("rs-uid").Annotations).To(HaveKeyWithValue(annotationRestart, first))
	})
})
