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
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// The manager binds the door's account to the reader role config/rbac
// ships, by the name config/default gives it. RBAC lets it bind a role
// whose every rule it holds, so it needs no bind, and it holds nothing
// on clusterrolebindings: the door has no right cluster wide.
func TestDoorRoleNames(t *testing.T) {
	var deployed struct {
		NamePrefix string `json:"namePrefix"`
	}
	if err := readManifest(filepath.Join("..", "..", "config", "default", "kustomization.yaml"), &deployed); err != nil {
		t.Fatal(err)
	}
	manager := &rbacv1.ClusterRole{}
	if err := readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), manager); err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := readManifest(filepath.Join("..", "..", "config", "rbac", "door_reader_role.yaml"), role); err != nil {
		t.Fatal(err)
	}
	if got := deployed.NamePrefix + role.Name; got != DefaultDoorReaderRole {
		t.Errorf("config/default deploys the door's reader role as %q, the manager binds %q", got, DefaultDoorReaderRole)
	}
	holds := func(group, resource, verb string) bool {
		for _, rule := range manager.Rules {
			if slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, resource) &&
				slices.Contains(rule.Verbs, verb) && len(rule.ResourceNames) == 0 {
				return true
			}
		}
		return false
	}
	for _, rule := range role.Rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				for _, verb := range rule.Verbs {
					if !holds(group, resource, verb) {
						t.Errorf("the manager may not bind the reader role: it holds no %s on %s", verb, resource)
					}
				}
			}
		}
	}
	for _, rule := range manager.Rules {
		if slices.Contains(rule.Resources, "clusterrolebindings") {
			t.Errorf("the manager holds %v on clusterrolebindings, which no door needs", rule.Verbs)
		}
		if slices.Contains(rule.Resources, "clusterroles") && slices.Contains(rule.ResourceNames, DefaultDoorReaderRole) {
			t.Errorf("the manager holds %v on the reader role, which binding it does not need", rule.Verbs)
		}
	}
}

var _ = Describe("Doors", Ordered, func() {
	const (
		home  = "door-home"
		image = "registry.example/deskube-door@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	served := []string{"door-served-b", "door-served-a"}

	ready := func(g Gomega, name string) *metav1.Condition {
		door := &vdiv1alpha1.VdiDoor{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, door)).To(Succeed())
		cond := meta.FindStatusCondition(door.Status.Conditions, "Ready")
		g.Expect(cond).NotTo(BeNil())
		return cond
	}
	reason := func(name string) func(g Gomega) string {
		return func(g Gomega) string { return ready(g, name).Reason }
	}
	// may asks the API server whether the door's account may act.
	may := func(name, verb, group, resource, ns string) func() bool {
		return func() bool {
			review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   "system:serviceaccount:" + home + ":" + name,
				Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + home},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb: verb, Group: group, Resource: resource, Namespace: ns,
				},
			}}
			Expect(k8sClient.Create(ctx, review)).To(Succeed())
			return review.Status.Allowed
		}
	}
	deployment := func(g Gomega, name string) *appsv1.Deployment {
		d := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: name}, d)).To(Succeed())
		return d
	}

	BeforeAll(func() {
		for _, ns := range append([]string{home}, served...) {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}
		role := &rbacv1.ClusterRole{}
		Expect(readManifest(filepath.Join("..", "..", "config", "rbac", "door_reader_role.yaml"), role)).To(Succeed())
		role.Name = DefaultDoorReaderRole
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(k8sClient.Delete, ctx, role)
	})

	// The manager runs with config/rbac's rights, its cache included: it
	// reads doors from there, and may not get one.
	Context("as the manager runs them", Ordered, func() {
		BeforeAll(func() {
			managerClient("door-manager")
			u, err := testEnv.AddUser(envtest.User{Name: "door-manager"}, nil)
			Expect(err).NotTo(HaveOccurred())
			mgr, err := ctrl.NewManager(u.Config(), ctrl.Options{
				Scheme:     scheme.Scheme,
				Cache:      cache.Options{ByObject: CacheByObject()},
				Metrics:    metricsserver.Options{BindAddress: "0"},
				Controller: config.Controller{SkipNameValidation: ptr.To(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect((&DoorReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(), Image: image}).
				SetupWithManager(mgr)).To(Succeed())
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

		It("runs a door in its namespace, labeled with its name, as its own account", func() {
			door := &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: "studio"},
				Spec: vdiv1alpha1.VdiDoorSpec{
					Namespace: home, Namespaces: served, PublicURL: "https://desks.example.org", Title: "Studio",
					PasteToken: ptr.To(false),
					OAuth: &vdiv1alpha1.DoorOAuth{DoorClient: vdiv1alpha1.DoorClient{
						ClientID: "door",
						ClientSecret: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "oauth"}, Key: "secret",
						},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, door)).To(Succeed())
			Eventually(reason("studio"), "10s").Should(Equal("Starting"))

			d := deployment(Default, "studio")
			Expect(d.Spec.Template.Labels).To(HaveKeyWithValue(vdiv1alpha1.DoorLabel, "studio"))
			Expect(d.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
			Expect(*d.Spec.Replicas).To(Equal(int32(1)))
			pod := d.Spec.Template.Spec
			Expect(pod.ServiceAccountName).To(Equal("studio"))
			Expect(pod.Containers).To(HaveLen(1))
			c := pod.Containers[0]
			Expect(c.Image).To(Equal(image))
			Expect(c.Args).To(ContainElements(
				"--namespaces=door-served-a,door-served-b", "--public-url=https://desks.example.org",
				"--title=Studio", "--paste-token=false", "--oauth-client-id=door",
				"--oauth-client-secret-file=/run/door/oauth/secret", "--secret-file=/run/door/session/secret",
			))
			Expect(*c.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
			Expect(*c.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
			Expect(c.Resources.Limits).NotTo(HaveKey(corev1.ResourceCPU))
			volumes := make([]string, 0, len(pod.Volumes))
			for _, v := range pod.Volumes {
				volumes = append(volumes, v.Secret.SecretName)
			}
			Expect(volumes).To(ConsistOf("studio-session", "oauth"))

			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: "studio-session"}, secret)).To(Succeed())
			Expect(secret.Data["secret"]).To(HaveLen(64))
			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: "studio"}, svc)).To(Succeed())
			Expect(svc.Spec.Selector).To(Equal(map[string]string{vdiv1alpha1.DoorLabel: "studio"}))
			Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
			got := &vdiv1alpha1.VdiDoor{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "studio"}, got)).To(Succeed())
			Expect(got.Status.Service).To(Equal("studio"))

			By("its account reads the namespaces it serves, and nothing more")
			Eventually(may("studio", "list", "vdi.desku.be", "vdiclaims", served[0])).Should(BeTrue())
			Expect(may("studio", "create", "authentication.k8s.io", "tokenreviews", "")()).To(BeFalse())
			Expect(may("studio", "watch", "vdi.desku.be", "vdiinstances", served[1])()).To(BeTrue())
			Expect(may("studio", "create", "vdi.desku.be", "vdiclaims", served[0])()).To(BeFalse())
			Expect(may("studio", "get", "vdi.desku.be", "vdiinstances", served[0])()).To(BeFalse())
			Expect(may("studio", "list", "vdi.desku.be", "vdiclaims", home)()).To(BeFalse())
			Expect(may("studio", "create", "authorization.k8s.io", "subjectaccessreviews", "")()).To(BeFalse())

			By("ready once its pod is, and rolled out once")
			d.Status.ObservedGeneration, d.Status.Replicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = d.Generation, 1, 1, 1
			Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
			Eventually(reason("studio"), "10s").Should(Equal("Available"))
			Expect(deployment(Default, "studio").Generation).To(Equal(int64(1)))
			again := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), again)).To(Succeed())
			Expect(again.Data).To(Equal(secret.Data), "a new key signs everyone out")
		})

		It("takes its binding away from a namespace it no longer serves", func() {
			door := &vdiv1alpha1.VdiDoor{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "studio"}, door)).To(Succeed())
			before := door.DeepCopy()
			door.Spec.Namespaces = served[:1]
			Expect(k8sClient.Patch(ctx, door, client.MergeFrom(before))).To(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: served[1], Name: "deskube-door-studio"},
					&rbacv1.RoleBinding{})
				return apierrors.IsNotFound(err)
			}, "10s").Should(BeTrue())
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: served[0], Name: "deskube-door-studio"},
				&rbacv1.RoleBinding{})).To(Succeed())
			Eventually(func(g Gomega) []string {
				return deployment(g, "studio").Spec.Template.Spec.Containers[0].Args
			}, "10s").Should(ContainElement("--namespaces=" + served[0]))
		})

		It("skips a namespace whose admin holds the binding's name, and keeps its arguments", func() {
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "deskube-door-wedged", Namespace: served[0]},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "someone"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: "wedged"},
				Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: home, Namespaces: served},
			})).To(Succeed())
			all := "--namespaces=" + strings.Join(slices.Sorted(slices.Values(served)), ",")
			Eventually(func(g Gomega) []string {
				return deployment(g, "wedged").Spec.Template.Spec.Containers[0].Args
			}, "10s").Should(ContainElement(all))
			servedReason := func(g Gomega) string {
				door := &vdiv1alpha1.VdiDoor{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "wedged"}, door)).To(Succeed())
				c := meta.FindStatusCondition(door.Status.Conditions, "NamespacesServed")
				g.Expect(c).NotTo(BeNil())
				return c.Reason + ": " + c.Message
			}
			Eventually(servedReason, "10s").Should(And(HavePrefix("NameTaken"), ContainSubstring(served[0])))
			Expect(reason("wedged")(Default)).To(Equal("Starting"))
			theirs := &rbacv1.RoleBinding{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: served[0], Name: "deskube-door-wedged"}, theirs)).To(Succeed())
			Expect(theirs.Subjects[0].Name).To(Equal("someone"))

			// The name given back: bound, and the door not rolled out.
			generation := deployment(Default, "wedged").Generation
			Expect(k8sClient.Delete(ctx, theirs)).To(Succeed())
			// The manager retries a skipped namespace each minute; a change
			// to a child of the door brings that pass now.
			Eventually(func() error {
				svc := &corev1.Service{}
				if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: "wedged"}, svc); err != nil {
					return err
				}
				before := svc.DeepCopy()
				svc.Labels["test.desku.be/nudge"] = "1"
				return k8sClient.Patch(ctx, svc, client.MergeFrom(before))
			}).Should(Succeed())
			Eventually(servedReason, "10s").Should(HavePrefix("Bound"))
			mine := &rbacv1.RoleBinding{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: served[0], Name: "deskube-door-wedged"}, mine)).To(Succeed())
			Expect(mine.Subjects[0].Name).To(Equal("wedged"))
			Expect(deployment(Default, "wedged").Generation).To(Equal(generation))
			Expect(deployment(Default, "wedged").Spec.Template.Spec.Containers[0].Args).To(ContainElement(all))
		})

		It("takes no object of its name it did not make", func() {
			admins := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "taken", Namespace: home},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "admins"}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "admins"}},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "app", Image: "registry.example/app:1"}},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, admins)).To(Succeed())
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: "taken"},
				Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: home, Namespaces: served[:1]},
			})).To(Succeed())
			Eventually(reason("taken"), "10s").Should(Equal("NameTaken"))
			got := deployment(Default, "taken")
			Expect(got.Spec.Template.Labels).NotTo(HaveKey(vdiv1alpha1.DoorLabel))
			Expect(got.OwnerReferences).To(BeEmpty())
		})

		// This envtest serves no Route API, as plain Kubernetes: see
		// TestDoorRoute for one that does.
		It("says routes are unavailable where none are served, runs the door, and asks no more", func() {
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: "unrouted"},
				Spec: vdiv1alpha1.VdiDoorSpec{
					Namespace: home, Namespaces: served[:1], PublicURL: "https://desks.example.org",
					Route: &vdiv1alpha1.DoorRoute{},
				},
			})).To(Succeed())
			routed := func(g Gomega) *metav1.Condition {
				door := &vdiv1alpha1.VdiDoor{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "unrouted"}, door)).To(Succeed())
				return meta.FindStatusCondition(door.Status.Conditions, condRouted)
			}
			Eventually(func(g Gomega) string {
				c := routed(g)
				g.Expect(c).NotTo(BeNil())
				return string(c.Status) + " " + c.Reason
			}, "10s").Should(Equal("False RoutesUnavailable"))
			Expect(reason("unrouted")(Default)).To(Equal("Starting"))

			By("a pass ends with no error and no requeue: nothing loops")
			direct := &DoorReconciler{Client: k8sClient, Scheme: scheme.Scheme, Image: image}
			res, err := direct.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "unrouted"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))

			By("the field removed, the condition goes")
			door := &vdiv1alpha1.VdiDoor{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "unrouted"}, door)).To(Succeed())
			before := door.DeepCopy()
			door.Spec.Route = nil
			Expect(k8sClient.Patch(ctx, door, client.MergeFrom(before))).To(Succeed())
			Eventually(routed, "10s").Should(BeNil())
		})
	})

	It("runs no door without an image, and says so", func() {
		dark := &DoorReconciler{Client: k8sClient, Scheme: scheme.Scheme}
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiDoor{
			ObjectMeta: metav1.ObjectMeta{Name: "dark"},
			Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: home, Namespaces: served[:1]},
		})).To(Succeed())
		_, err := dark.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "dark"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(reason("dark")(Default)).To(Equal("NoImage"))
		err = k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: "dark"}, &appsv1.Deployment{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("needs publicURL for a sign-in flow", func() {
		door := &vdiv1alpha1.VdiDoor{
			ObjectMeta: metav1.ObjectMeta{Name: "nowhere"},
			Spec: vdiv1alpha1.VdiDoorSpec{
				Namespace: home, Namespaces: served[:1],
				OIDC: &vdiv1alpha1.DoorOIDC{
					Issuer: "https://id.example.org", DoorClient: vdiv1alpha1.DoorClient{ClientID: "door"},
				},
			},
		}
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, door, client.DryRunAll))).To(BeTrue())
		door.Spec.PublicURL = "https://desks.example.org"
		Expect(k8sClient.Create(ctx, door, client.DryRunAll)).To(Succeed())
	})

	It("needs publicURL, with no port, for a Route", func() {
		door := &vdiv1alpha1.VdiDoor{
			ObjectMeta: metav1.ObjectMeta{Name: "routeless"},
			Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: home, Namespaces: served[:1], Route: &vdiv1alpha1.DoorRoute{}},
		}
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, door, client.DryRunAll))).To(BeTrue())
		door.Spec.PublicURL = "https://desks.example.org:8443"
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, door, client.DryRunAll))).To(BeTrue())
		door.Spec.PublicURL = "https://desks.example.org/"
		Expect(k8sClient.Create(ctx, door, client.DryRunAll)).To(Succeed())
	})
})
