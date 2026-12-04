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
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// The manager binds the door's account to the reader role config/rbac
// ships, by the name config/default gives it. RBAC lets it bind a role
// whose every rule it holds, so it needs no bind. The same holds for the
// Role on the door's served Secret. Nothing on clusterrolebindings, and
// no write on clusterroles: a binding there, of the nested container
// SCC's role it may bind say, would reach every namespace at once.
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
	for _, rule := range DoorServedRules("door") {
		for _, verb := range rule.Verbs {
			if !holds(rule.APIGroups[0], rule.Resources[0], verb) {
				t.Errorf("the manager may not grant a door %s on its served Secret: it holds none", verb)
			}
		}
	}
	for _, rule := range manager.Rules {
		if slices.Contains(rule.Resources, "clusterrolebindings") {
			t.Errorf("the manager holds %v on clusterrolebindings, which no door needs", rule.Verbs)
		}
		if slices.Contains(rule.Resources, "clusterroles") &&
			slices.ContainsFunc(rule.Verbs, func(v string) bool { return v != "bind" && v != verbGet }) {
			t.Errorf("the manager holds %v on clusterroles, which no door needs", rule.Verbs)
		}
		if slices.Contains(rule.Resources, "clusterroles") && slices.Contains(rule.ResourceNames, DefaultDoorReaderRole) {
			t.Errorf("the manager holds %v on the reader role, which binding it does not need", rule.Verbs)
		}
		if slices.Contains(rule.Resources, "vdidoors") && slices.Contains(rule.Verbs, verbGet) {
			t.Errorf("the manager holds get on vdidoors: it reads them from its cache, and grants no door one")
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
	// mayNamed asks the API server whether the door's account may act, on
	// object by name when one is given.
	mayNamed := func(name, verb, group, resource, ns, object string) func() bool {
		return func() bool {
			review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
				User:   "system:serviceaccount:" + home + ":" + name,
				Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + home},
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb: verb, Group: group, Resource: resource, Namespace: ns, Name: object,
				},
			}}
			Expect(k8sClient.Create(ctx, review)).To(Succeed())
			return review.Status.Allowed
		}
	}
	may := func(name, verb, group, resource, ns string) func() bool {
		return mayNamed(name, verb, group, resource, ns, "")
	}
	servedBy := func(name string) func(g Gomega) []string {
		return func(g Gomega) []string {
			door := &vdiv1alpha1.VdiDoor{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, door)).To(Succeed())
			return door.Status.Namespaces
		}
	}
	// servedIn is what the door reads: its served Secret.
	servedIn := func(name string) func(g Gomega) []string {
		return func(g Gomega) []string {
			s := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: DoorServed(name)}, s)).To(Succeed())
			var out []string
			for _, ns := range strings.Split(string(s.Data[DoorServedKey]), "\n") {
				if ns != "" {
					out = append(out, ns)
				}
			}
			return out
		}
	}
	binding := func(door, ns string) error {
		return k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "deskube-door-" + door}, &rbacv1.RoleBinding{})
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
				"--served-from="+home+"/studio-served", "--public-url=https://desks.example.org",
				"--title=Studio", "--paste-token=false", "--oauth-client-id=door",
				"--oauth-client-secret-file=/run/door/oauth/secret", "--secret-file=/run/door/session/secret",
			))
			for _, arg := range c.Args {
				Expect(arg).NotTo(HavePrefix("--namespaces"), "a namespace in the arguments rolls the door out")
			}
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
			Expect(got.Status.Namespaces).To(Equal([]string{"door-served-a", "door-served-b"}))

			By("its served Secret names what it serves, and its account reads that Secret alone")
			Expect(servedIn("studio")(Default)).To(Equal([]string{"door-served-a", "door-served-b"}))
			mirror := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: "studio-served"}, mirror)).To(Succeed())
			Expect(metav1.IsControlledBy(mirror, got)).To(BeTrue())
			role := &rbacv1.Role{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: "deskube-door-studio.served"}, role)).To(Succeed())
			Expect(role.Rules).To(Equal(DoorServedRules("studio")))
			Expect(metav1.IsControlledBy(role, got)).To(BeTrue())
			Eventually(mayNamed("studio", "get", "", "secrets", home, "studio-served")).Should(BeTrue())
			Expect(mayNamed("studio", "watch", "", "secrets", home, "studio-served")()).To(BeTrue())
			Expect(mayNamed("studio", "get", "", "secrets", home, "studio-session")()).To(BeFalse())
			Expect(may("studio", "list", "", "secrets", home)()).To(BeFalse())
			Expect(mayNamed("studio", "update", "", "secrets", home, "studio-served")()).To(BeFalse())
			Expect(mayNamed("studio", "get", "", "secrets", served[0], "studio-served")()).To(BeFalse())
			Expect(mayNamed("studio", "get", "vdi.desku.be", "vdidoors", "", "studio")()).To(BeFalse())
			Expect(may("studio", "list", "", "namespaces", "")()).To(BeFalse())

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
			generation := deployment(Default, "studio").Generation
			door.Spec.Namespaces = served[:1]
			Expect(k8sClient.Patch(ctx, door, client.MergeFrom(before))).To(Succeed())
			Eventually(servedBy("studio"), "10s").Should(Equal(served[:1]))
			Expect(servedIn("studio")(Default)).To(Equal(served[:1]))
			Eventually(func() bool { return apierrors.IsNotFound(binding("studio", served[1])) }, "10s").Should(BeTrue())
			Expect(binding("studio", served[0])).To(Succeed())
			Expect(deployment(Default, "studio").Generation).To(Equal(generation), "the door rolled out")
		})

		It("puts back its served Secret and its Role, changed or deleted", func() {
			key := client.ObjectKey{Namespace: home, Name: "studio-served"}
			mirror := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, key, mirror)).To(Succeed())
			before := mirror.DeepCopy()
			mirror.Data[DoorServedKey] = []byte("kube-system")
			Expect(k8sClient.Patch(ctx, mirror, client.MergeFrom(before))).To(Succeed())
			Eventually(servedIn("studio"), "10s").Should(Equal(served[:1]))
			Expect(k8sClient.Delete(ctx, mirror)).To(Succeed())
			Eventually(servedIn("studio"), "10s").Should(Equal(served[:1]))

			role := &rbacv1.Role{}
			roleKey := client.ObjectKey{Namespace: home, Name: "deskube-door-studio.served"}
			Expect(k8sClient.Get(ctx, roleKey, role)).To(Succeed())
			before2 := role.DeepCopy()
			role.Rules[0].Verbs = append(role.Rules[0].Verbs, "list")
			Expect(k8sClient.Patch(ctx, role, client.MergeFrom(before2))).To(Succeed())
			Eventually(func(g Gomega) []rbacv1.PolicyRule {
				got := &rbacv1.Role{}
				g.Expect(k8sClient.Get(ctx, roleKey, got)).To(Succeed())
				return got.Rules
			}, "10s").Should(Equal(DoorServedRules("studio")))
		})

		It("skips a namespace whose admin holds the binding's name, and serves it once free, with no roll out", func() {
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "deskube-door-wedged", Namespace: served[0]},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "someone"}},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: "wedged"},
				Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: home, Namespaces: served},
			})).To(Succeed())
			Eventually(func(g Gomega) []string {
				return deployment(g, "wedged").Spec.Template.Spec.Containers[0].Args
			}, "10s").Should(ContainElement("--served-from=" + home + "/wedged-served"))
			// Unbound is not served: the door would read where it may not.
			Eventually(servedBy("wedged"), "10s").Should(Equal([]string{served[1]}))
			Expect(servedIn("wedged")(Default)).To(Equal([]string{served[1]}))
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
			Expect(servedBy("wedged")(Default)).To(Equal(slices.Sorted(slices.Values(served))))
			Expect(servedIn("wedged")(Default)).To(Equal(slices.Sorted(slices.Values(served))))
			Expect(deployment(Default, "wedged").Generation).To(Equal(generation))
		})

		It("serves a namespace once labeled, stops at once unlabeled, and rolls nothing out", func() {
			const tenant = "door-tenant"
			label := map[string]string{"desks.example.org/door": "tenants"}
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenant}})).To(Succeed())
			setLabels := func(ns string, l map[string]string) {
				GinkgoHelper()
				Eventually(func() error {
					got := &corev1.Namespace{}
					if err := k8sClient.Get(ctx, client.ObjectKey{Name: ns}, got); err != nil {
						return err
					}
					got.Labels = map[string]string{corev1.LabelMetadataName: ns}
					maps.Copy(got.Labels, l)
					return k8sClient.Update(ctx, got)
				}).Should(Succeed())
			}
			desktopsOf(tenant)
			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-desk", Namespace: tenant},
				Spec: vdiv1alpha1.VdiInstanceSpec{
					Image: testImage, Owner: "t-alice",
					Expose: vdiv1alpha1.ExposeSpec{
						ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer},
						Host:            "desk.example.org",
					},
				},
			})).To(Succeed())
			peers := func(g Gomega) []string {
				p := &networkingv1.NetworkPolicy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: tenant, Name: "tenant-desk"}, p)).To(Succeed())
				var out []string
				for _, rule := range p.Spec.Ingress {
					for _, peer := range rule.From {
						if door := peer.PodSelector.MatchLabels[vdiv1alpha1.DoorLabel]; door != "" {
							out = append(out, peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName]+"/"+door)
						}
					}
				}
				return out
			}
			Eventually(peers, "10s").Should(BeEmpty())

			Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: "tenants"},
				Spec: vdiv1alpha1.VdiDoorSpec{
					Namespace: home, NamespaceSelector: &metav1.LabelSelector{MatchLabels: label},
				},
			})).To(Succeed())
			Eventually(reason("tenants"), "10s").Should(Equal("Starting"))
			generation := deployment(Default, "tenants").Generation
			Expect(servedBy("tenants")(Default)).To(BeEmpty())

			// Served is either where it is said: the Secret the door reads,
			// the status the desktops' policies follow.
			servedNow := func() bool {
				s := &corev1.Secret{}
				if k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: DoorServed("tenants")}, s) == nil &&
					slices.Contains(strings.Split(string(s.Data[DoorServedKey]), "\n"), tenant) {
					return true
				}
				door := &vdiv1alpha1.VdiDoor{}
				return k8sClient.Get(ctx, client.ObjectKey{Name: "tenants"}, door) == nil &&
					slices.Contains(door.Status.Namespaces, tenant)
			}
			boundNow := func() bool { return binding("tenants", tenant) == nil }

			for _, pass := range []string{"labeled", "labeled again"} {
				By(pass + ": bound, then served, then admitted")
				// Read in this order, a served namespace then seen unbound
				// was served first: never a false alarm.
				misordered := watchOrder(func() bool { return servedNow() && !boundNow() })
				setLabels(tenant, label)
				Eventually(servedBy("tenants"), "10s").Should(Equal([]string{tenant}))
				Expect(servedIn("tenants")(Default)).To(Equal([]string{tenant}))
				Expect(binding("tenants", tenant)).To(Succeed())
				Expect(misordered()).To(BeZero(), "served before bound")
				Expect(may("tenants", "list", "vdi.desku.be", "vdiinstances", tenant)()).To(BeTrue())
				Eventually(peers, "10s").Should(ConsistOf(home + "/tenants"))

				By("unlabeled: out of the status, then unbound, and closed")
				misordered = watchOrder(func() bool { return !boundNow() && servedNow() })
				setLabels(tenant, nil)
				Eventually(servedBy("tenants"), "10s").Should(BeEmpty())
				Expect(servedIn("tenants")(Default)).To(BeEmpty())
				Expect(binding("tenants", tenant)).To(Succeed(), "unbound in the pass that dropped it: the door may not have read it yet")
				Eventually(func() bool { return apierrors.IsNotFound(binding("tenants", tenant)) }, "10s").Should(BeTrue())
				Expect(misordered()).To(BeZero(), "unbound while served")
				Expect(may("tenants", "list", "vdi.desku.be", "vdiinstances", tenant)()).To(BeFalse())
				Eventually(peers, "10s").Should(BeEmpty())
			}

			By("its own binding stays through every unbind: it reads the Secret by it")
			own := func(g Gomega) types.UID {
				b := &rbacv1.RoleBinding{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: home, Name: "deskube-door-tenants.served"}, b)).To(Succeed())
				return b.UID
			}
			uid := own(Default)
			Consistently(own, "2s").Should(Equal(uid))

			By("never the namespace it runs in, labeled or not")
			setLabels(home, label)
			DeferCleanup(func() { setLabels(home, nil) })
			Consistently(servedBy("tenants"), "2s").ShouldNot(ContainElement(home))

			By("a selector that does not parse serves what it served, and says why")
			setLabels(tenant, label)
			Eventually(servedIn("tenants"), "10s").Should(Equal([]string{tenant}))
			edit := func(sel map[string]string) {
				GinkgoHelper()
				door := &vdiv1alpha1.VdiDoor{}
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "tenants"}, door)).To(Succeed())
				before := door.DeepCopy()
				door.Spec.NamespaceSelector.MatchLabels = sel
				Expect(k8sClient.Patch(ctx, door, client.MergeFrom(before))).To(Succeed())
			}
			servedReason := func(g Gomega) string {
				door := &vdiv1alpha1.VdiDoor{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "tenants"}, door)).To(Succeed())
				c := meta.FindStatusCondition(door.Status.Conditions, "NamespacesServed")
				g.Expect(c).NotTo(BeNil())
				return c.Reason
			}
			// The schema admits any value; a label value takes no space.
			edit(map[string]string{"desks.example.org/door": "not a value"})
			Eventually(servedReason, "10s").Should(Equal("SelectorInvalid"))
			Consistently(servedIn("tenants"), "2s").Should(Equal([]string{tenant}))
			Expect(servedBy("tenants")(Default)).To(Equal([]string{tenant}))
			Expect(binding("tenants", tenant)).To(Succeed())
			Eventually(peers, "10s").Should(ConsistOf(home + "/tenants"))
			edit(label)
			Eventually(servedReason, "10s").Should(Equal("Bound"))

			d := deployment(Default, "tenants")
			Expect(d.Generation).To(Equal(generation), "the door rolled out")
			Expect(d.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--served-from=" + home + "/tenants-served"))
		})

		It("serves a new namespace whose binding of its own has another role only once bound again", func() {
			const rebound = "door-rebound"
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: rebound}})).To(Succeed())
			door := &vdiv1alpha1.VdiDoor{
				ObjectMeta: metav1.ObjectMeta{Name: "rebound"},
				Spec:       vdiv1alpha1.VdiDoorSpec{Namespace: home, Namespaces: served[:1]},
			}
			Expect(k8sClient.Create(ctx, door)).To(Succeed())
			Eventually(servedIn("rebound"), "10s").Should(Equal(served[:1]))
			// The door's, as an older manager could have left it: another
			// role. A finalizer holds it while deleted, so the pass after
			// its deletion still finds it.
			old := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "deskube-door-rebound", Namespace: rebound, Finalizers: []string{"test.desku.be/hold"},
					Labels: map[string]string{vdiv1alpha1.DoorLabel: "rebound", labelManagedBy: managedBy},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiDoor", Name: door.Name, UID: door.UID,
						Controller: ptr.To(true),
					}},
				},
				Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "rebound", Namespace: home}},
				RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			}
			Expect(k8sClient.Create(ctx, old)).To(Succeed())
			before := door.DeepCopy()
			door.Spec.Namespaces = []string{served[0], rebound}
			Expect(k8sClient.Patch(ctx, door, client.MergeFrom(before))).To(Succeed())
			Eventually(func(g Gomega) bool {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(Succeed())
				return old.DeletionTimestamp.IsZero()
			}, "10s").Should(BeFalse())
			Consistently(servedIn("rebound"), "2s").ShouldNot(ContainElement(rebound), "served with no reader binding")

			before2 := old.DeepCopy()
			old.Finalizers = nil
			Expect(k8sClient.Patch(ctx, old, client.MergeFrom(before2))).To(Succeed())
			Eventually(servedIn("rebound"), "10s").Should(ContainElement(rebound))
			b := &rbacv1.RoleBinding{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), b)).To(Succeed())
			Expect(b.RoleRef.Name).To(Equal(DefaultDoorReaderRole))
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
})

// watchOrder polls violated until the returned func is called, which
// says how many times it held.
func watchOrder(violated func() bool) func() int {
	var seen atomic.Int32
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if violated() {
				seen.Add(1)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return func() int {
		close(stop)
		<-done
		return int(seen.Load())
	}
}

// desktopsOf runs the desktops' controller on ns until the spec ends:
// their policies follow the doors.
func desktopsOf(ns string) {
	GinkgoHelper()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     scheme.Scheme,
		Cache:      cache.Options{ByObject: CacheByObject(), DefaultNamespaces: map[string]cache.Config{ns: {}}},
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	Expect(err).NotTo(HaveOccurred())
	r := &VdiInstanceReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
		ManagerNamespace: "deskube-system",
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
}
