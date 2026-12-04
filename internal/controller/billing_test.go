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
	"reflect"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var _ = Describe("What billing reads", Ordered, func() {
	const ns = "vdi-billing"
	var r *VdiInstanceReconciler
	key := types.NamespacedName{Name: "metered", Namespace: ns}
	status := func() vdiv1alpha1.VdiInstanceStatus {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		vdi := &vdiv1alpha1.VdiInstance{}
		Expect(k8sClient.Get(ctx, key, vdi)).To(Succeed())
		return vdi.Status
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		r = &VdiInstanceReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, ManagerNamespace: "deskube-system",
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return nil, errors.New("connection refused")
			},
		}
	})

	AfterAll(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
		}))).To(Succeed())
	})

	It("says the home's size, as asked, then as bound", func() {
		vdi := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: "ann", Home: vdiv1alpha1.HomeSpec{Size: resource.MustParse("5Gi")},
				// No node port window: other specs count on the first ones,
				// and envtest collects no garbage, its Service included.
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}},
			},
		}
		Expect(k8sClient.Create(ctx, vdi)).To(Succeed())
		st := status()
		Expect(st.HomeSize).NotTo(BeNil())
		Expect(st.HomeSize.String()).To(Equal("5Gi"))
		// No pod yet: nothing runs.
		Expect(st.RunningSince).To(BeNil())

		// Storage rounds the request up.
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: homeClaimName(&vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name},
		}), Namespace: ns}, pvc)).To(Succeed())
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("6Gi")}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
		Eventually(func() string { return status().HomeSize.String() }, "10s", "200ms").Should(Equal("6Gi"))
	})

	It("says when its pod was scheduled, and nothing once it has none", func() {
		scheduled := metav1.NewTime(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))
		pod := desktopPod(ns, key.Name, key.Name+"-0", "10.128.0.9", false, func(p *corev1.Pod) {
			p.Spec.NodeName = "node-billing"
		})
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: scheduled,
		})
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		Eventually(func() *metav1.Time { return status().RunningSince }, "10s", "200ms").ShouldNot(BeNil())
		Expect(status().RunningSince.Time.Equal(scheduled.Time)).To(BeTrue())

		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		Eventually(func() *metav1.Time { return status().RunningSince }, "10s", "200ms").Should(BeNil())
		// The home is billed stopped as running.
		Expect(status().HomeSize.String()).To(Equal("6Gi"))
	})
})

// Each path the kube-state-metrics sample reads names a field of
// VdiInstance: a field renamed would leave billing an empty series, and
// no error.
func TestBillingSampleReadsFieldsThatExist(t *testing.T) {
	var sample struct {
		Spec struct {
			Resources []struct {
				GroupVersionKind struct {
					Group, Version, Kind string
				} `json:"groupVersionKind"`
				Metrics []struct {
					Name string `json:"name"`
					Each struct {
						Info *struct {
							LabelsFromPath map[string][]string `json:"labelsFromPath"`
						} `json:"info"`
						StateSet *struct {
							Path []string `json:"path"`
						} `json:"stateSet"`
						Gauge *struct {
							Path []string `json:"path"`
						} `json:"gauge"`
					} `json:"each"`
				} `json:"metrics"`
			} `json:"resources"`
		} `json:"spec"`
	}
	if err := readManifest(filepath.Join("..", "..", "config", "samples", "kube-state-metrics", "vdiinstance-billing.yaml"), &sample); err != nil {
		t.Fatal(err)
	}
	if len(sample.Spec.Resources) != 1 {
		t.Fatalf("%d resources, want VdiInstance alone", len(sample.Spec.Resources))
	}
	gvk := sample.Spec.Resources[0].GroupVersionKind
	if gvk.Group != vdiv1alpha1.GroupVersion.Group || gvk.Version != vdiv1alpha1.GroupVersion.Version || gvk.Kind != "VdiInstance" {
		t.Errorf("the sample reads %+v", gvk)
	}
	var paths [][]string
	for _, m := range sample.Spec.Resources[0].Metrics {
		switch e := m.Each; {
		case e.Info != nil:
			for _, p := range e.Info.LabelsFromPath {
				paths = append(paths, p)
			}
		case e.StateSet != nil:
			paths = append(paths, e.StateSet.Path)
		case e.Gauge != nil:
			paths = append(paths, e.Gauge.Path)
		default:
			t.Errorf("metric %s reads nothing this test knows", m.Name)
		}
	}
	for _, p := range paths {
		if len(p) == 3 && p[0] == "metadata" && p[1] == "labels" {
			continue
		}
		typ := reflect.TypeFor[vdiv1alpha1.VdiInstance]()
		for _, step := range p {
			field, ok := jsonField(typ, step)
			if !ok {
				t.Errorf("the sample reads %v: %s has no field %s", p, typ.Name(), step)
				break
			}
			typ = field
			for typ.Kind() == reflect.Pointer {
				typ = typ.Elem()
			}
		}
	}
}

// jsonField is the type of typ's field named name in JSON, inline
// structs included.
func jsonField(typ reflect.Type, name string) (reflect.Type, bool) {
	if typ.Kind() != reflect.Struct {
		return nil, false
	}
	for i := range typ.NumField() {
		f := typ.Field(i)
		tag, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == name {
			return f.Type, true
		}
		if tag == "" && (f.Anonymous || strings.Contains(opts, "inline")) {
			if t, ok := jsonField(f.Type, name); ok {
				return t, true
			}
		}
	}
	return nil, false
}
