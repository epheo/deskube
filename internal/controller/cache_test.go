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
	"net/http"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

var _ = Describe("The manager's cache", Ordered, func() {
	const ns = "vdi-cache"
	var (
		informers cache.Cache
		cached    client.Client
		r         *VdiInstanceReconciler
	)
	key := func(name string) client.ObjectKey { return client.ObjectKey{Name: name, Namespace: ns} }
	fresh := func(obj client.Object) client.Object { return obj.DeepCopyObject().(client.Object) }
	// What a desktop with an owner and nested sandboxes is made of.
	children := func() []client.Object {
		meta := func(suffix string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: "erin" + suffix, Namespace: ns} }
		return []client.Object{
			&corev1.Secret{ObjectMeta: meta("-sunshine-admin")},
			&corev1.PersistentVolumeClaim{ObjectMeta: meta("-home")},
			&corev1.ServiceAccount{ObjectMeta: meta("-desktop")},
			&rbacv1.RoleBinding{ObjectMeta: meta("-desktop")},
			&appsv1.Deployment{ObjectMeta: meta("")},
			&corev1.Service{ObjectMeta: meta("")},
			&networkingv1.NetworkPolicy{ObjectMeta: meta("")},
			&rbacv1.Role{ObjectMeta: meta("-owner")},
			&rbacv1.RoleBinding{ObjectMeta: meta("-owner")},
		}
	}

	BeforeAll(func() {
		cacheCtx, stop := context.WithCancel(ctx)
		DeferCleanup(stop)
		var err error
		informers, err = cache.New(cfg, cache.Options{Scheme: scheme.Scheme, ByObject: CacheByObject()})
		Expect(err).NotTo(HaveOccurred())
		Expect(indexFields(cacheCtx, informers)).To(Succeed())
		go func() {
			defer GinkgoRecover()
			Expect(informers.Start(cacheCtx)).To(Succeed())
		}()
		cached, err = client.New(cfg, client.Options{Scheme: scheme.Scheme, Cache: &client.CacheOptions{Reader: informers}})
		Expect(err).NotTo(HaveOccurred())
		r = &VdiInstanceReconciler{
			Client: cached, APIReader: k8sClient, Scheme: scheme.Scheme,
			SandboxSeccompProfile: "profiles/sandbox.json",
			Probe: func(context.Context, sunshine.Dialer) (*sunshine.ServerInfo, error) {
				return nil, errors.New("connection refused")
			},
		}

		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		// envtest runs no service account controller.
		Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
			ObjectMeta:       metav1.ObjectMeta{Name: "default", Namespace: ns},
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry"}},
		})).To(Succeed())
		// Another spec may have made it first; whoever makes it removes it.
		scc := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: NestedSCCRole}}
		if err := k8sClient.Create(ctx, scc); err == nil {
			DeferCleanup(k8sClient.Delete, ctx, scc)
		} else {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
		}
	})

	It("holds what DeskuBe made, desktop pods and nodes, nothing else", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "theirs", Namespace: ns}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "ours", Namespace: ns, Labels: map[string]string{labelManagedBy: managedBy},
		}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "theirs", Namespace: ns}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
			Name: "ours", Namespace: ns, Labels: map[string]string{labelManagedBy: managedBy},
		}})).To(Succeed())
		pod := func(name string, labels map[string]string) *corev1.Pod {
			return &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: containerName, Image: testImage}}},
			}
		}
		Expect(k8sClient.Create(ctx, pod("theirs", nil))).To(Succeed())
		Expect(k8sClient.Create(ctx, pod("desk-0", map[string]string{labelInstance: "desk"}))).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-cache"}})).To(Succeed())

		// Objects of one kind reach the cache in the order they were made.
		Eventually(func() error { return cached.Get(ctx, key("ours"), &corev1.Secret{}) }).Should(Succeed())
		Expect(apierrors.IsNotFound(cached.Get(ctx, key("theirs"), &corev1.Secret{}))).To(BeTrue())
		Eventually(func() error { return cached.Get(ctx, key("ours"), &networkingv1.NetworkPolicy{}) }).Should(Succeed())
		Expect(apierrors.IsNotFound(cached.Get(ctx, key("theirs"), &networkingv1.NetworkPolicy{}))).To(BeTrue())
		Eventually(func(g Gomega) {
			pods := &corev1.PodList{}
			g.Expect(cached.List(ctx, pods, client.InNamespace(ns))).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
			g.Expect(pods.Items[0].Name).To(Equal("desk-0"))
		}).Should(Succeed())
		Eventually(func() error { return cached.Get(ctx, client.ObjectKey{Name: "node-cache"}, &corev1.Node{}) }).Should(Succeed())
	})

	It("holds every pool and claim: people make claims and label nothing", func() {
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiPool{
			ObjectMeta: metav1.ObjectMeta{Name: "cached", Namespace: ns},
			Spec: vdiv1alpha1.VdiPoolSpec{
				ClassName: "cache-none", Seats: 1,
				Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "erin"}},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "cached", Namespace: ns},
			Spec:       vdiv1alpha1.VdiClaimSpec{PoolName: "cached", User: "erin"},
		})).To(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("cached"), &vdiv1alpha1.VdiPool{}) }).Should(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("cached"), &vdiv1alpha1.VdiClaim{}) }).Should(Succeed())

		// A pass that reads through the cache serves the claim.
		_, err := r.reconcilePool(ctx, reconcile.Request{NamespacedName: key("cached")})
		Expect(err).NotTo(HaveOccurred())
		claim := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key("cached"), claim)).To(Succeed())
		Expect(claim.Status.Phase).To(Equal(vdiv1alpha1.ClaimWaiting))
		// What the pool hands its users is labelled, so the cache holds it
		// and a change to it wakes the pool.
		Eventually(func() error { return cached.Get(ctx, key("cached-users"), &rbacv1.Role{}) }).Should(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("cached-users"), &rbacv1.RoleBinding{}) }).Should(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("cached-claims"), &rbacv1.RoleBinding{}) }).Should(Succeed())
	})

	It("holds every namespace as metadata, its labels and groups", func() {
		const project = "vdi-cache-project"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   project,
			Labels: map[string]string{"vdi-cache": "selected"},
			Annotations: map[string]string{
				annotationSupplementalGroups: "1000680000/10000", "openshift.io/description": "design",
			},
		}})).To(Succeed())
		held := &metav1.PartialObjectMetadata{}
		held.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
		Eventually(func() error { return cached.Get(ctx, client.ObjectKey{Name: project}, held) }).Should(Succeed())
		Expect(held.Annotations).To(Equal(map[string]string{annotationSupplementalGroups: "1000680000/10000"}))
		Expect(held.Labels).To(HaveKeyWithValue("vdi-cache", "selected"))
		Expect(held.ManagedFields).To(BeEmpty())
		Expect(r.desktopFSGroup(ctx, project)).To(Equal(int64(1000680000)))

		// A door's namespaceSelector resolves through the same informer.
		selected := &metav1.PartialObjectMetadataList{}
		selected.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NamespaceList"))
		Expect(cached.List(ctx, selected, client.MatchingLabels{"vdi-cache": "selected"})).To(Succeed())
		Expect(selected.Items).To(HaveLen(1))
		Expect(selected.Items[0].Name).To(Equal(project))
		doors := &DoorReconciler{Client: cached, Scheme: scheme.Scheme}
		served, absent, err := doors.resolve(ctx, &vdiv1alpha1.VdiDoor{Spec: vdiv1alpha1.VdiDoorSpec{
			Namespace:         "vdi-cache-door",
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"vdi-cache": "selected"}},
		}})
		Expect(err).NotTo(HaveOccurred())
		Expect(served).To(Equal([]string{project}))
		Expect(absent).To(BeEmpty())
	})

	It("finds a desktop's claims through the cache's index, as the manager does", func() {
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "gus", Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: "gus",
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}},
			},
		})).To(Succeed())
		onDesk := func(name, desk string) *vdiv1alpha1.VdiClaim {
			return &vdiv1alpha1.VdiClaim{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec:       vdiv1alpha1.VdiClaimSpec{DesktopName: desk, User: "gus", Running: ptr.To(false)},
			}
		}
		Expect(k8sClient.Create(ctx, onDesk("gus", "gus"))).To(Succeed())
		Expect(k8sClient.Create(ctx, onDesk("gus-elsewhere", "elsewhere"))).To(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("gus"), &vdiv1alpha1.VdiInstance{}) }).Should(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("gus-elsewhere"), &vdiv1alpha1.VdiClaim{}) }).Should(Succeed())

		claims, err := claimsOfDesktop(ctx, cached, key("gus"))
		Expect(err).NotTo(HaveOccurred())
		Expect(claims).To(ConsistOf(HaveField("Name", "gus")))
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key("gus")})
		Expect(err).NotTo(HaveOccurred())
		claim := &vdiv1alpha1.VdiClaim{}
		Expect(k8sClient.Get(ctx, key("gus"), claim)).To(Succeed())
		Expect(claim.Status.Phase).To(Equal(vdiv1alpha1.ClaimBound))
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("gus"), dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(BeZero())
	})

	// Its first pass reads both owner binding names once: a desktop of
	// its name, deleted with orphans, may have left them unlabeled.
	It("reads no binding past the cache on a desktop without an owner, after its first pass", func() {
		var gets int
		counted, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		counting := *r
		counting.APIReader = interceptor.NewClient(counted, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*rbacv1.RoleBinding); ok {
					gets++
				}
				return c.Get(ctx, k, obj, opts...)
			},
		})
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "kim", Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage,
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}},
			},
		})).To(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("kim"), &vdiv1alpha1.VdiInstance{}) }).Should(Succeed())
		_, err = counting.Reconcile(ctx, ctrl.Request{NamespacedName: key("kim")})
		Expect(err).NotTo(HaveOccurred())
		Expect(gets).To(Equal(2))
		Eventually(func(g Gomega) {
			kim := &vdiv1alpha1.VdiInstance{}
			g.Expect(cached.Get(ctx, key("kim"), kim)).To(Succeed())
			g.Expect(kim.Status.ObservedGeneration).NotTo(BeZero())
		}).Should(Succeed())
		gets = 0
		for range 5 {
			_, err := counting.Reconcile(ctx, ctrl.Request{NamespacedName: key("kim")})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(gets).To(BeZero())
	})

	It("labels once at start what an older manager left unlabeled, and a pass then cleans it", func() {
		hal := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "hal", Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: "hal", NestedSandboxes: ptr.To(true),
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}},
			},
		}
		Expect(k8sClient.Create(ctx, hal)).To(Succeed())
		older := *r
		older.Client = k8sClient
		_, err := older.Reconcile(ctx, ctrl.Request{NamespacedName: key("hal")})
		Expect(err).NotTo(HaveOccurred())
		// As a manager before labels left them: the cache never holds them.
		// Its owner bindings name gil, an owner changed in place before
		// spec.owner was set once, with no pass since.
		left := []client.Object{
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "hal-owner"}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "hal-owner-claim"}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "hal-owner"}},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "hal-desktop"}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "hal-desktop"}},
		}
		for _, obj := range left {
			Expect(k8sClient.Get(ctx, key(obj.GetName()), obj)).To(Succeed())
			obj.SetLabels(nil)
			if b, ok := obj.(*rbacv1.RoleBinding); ok && strings.HasPrefix(b.Name, "hal-owner") {
				b.Subjects[0].Name = "gil"
			}
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			Eventually(func() bool { return apierrors.IsNotFound(cached.Get(ctx, key(obj.GetName()), fresh(obj))) }).
				Should(BeTrue(), obj.GetName())
		}
		// A binding of such a name no desktop controls is not the sweep's.
		theirs := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "ghost-owner", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "hal"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
		}
		Expect(k8sClient.Create(ctx, theirs)).To(Succeed())

		// A pass that stops at a missing class. Unseen, the former owner's
		// bindings stay.
		pass := func() {
			GinkgoHelper()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key("hal")})
			Expect(err).NotTo(HaveOccurred())
		}
		change := func(edit func(*vdiv1alpha1.VdiInstanceSpec)) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, key("hal"), hal)).To(Succeed())
			edit(&hal.Spec)
			Expect(k8sClient.Update(ctx, hal)).To(Succeed())
			Eventually(func(g Gomega) {
				seen := &vdiv1alpha1.VdiInstance{}
				g.Expect(cached.Get(ctx, key("hal"), seen)).To(Succeed())
				g.Expect(seen.Generation).To(Equal(hal.Generation))
			}).Should(Succeed())
		}
		change(func(spec *vdiv1alpha1.VdiInstanceSpec) { spec.ClassName = "cache-gone" })
		pass()
		Expect(k8sClient.Get(ctx, key("hal-owner"), &rbacv1.RoleBinding{})).To(Succeed())

		sweep := &unlabeledSweep{r: r, synced: func(context.Context) bool { return true }}
		Expect(sweep.NeedLeaderElection()).To(BeTrue())
		Expect(sweep.Start(ctx)).To(Succeed())
		for _, obj := range left {
			Eventually(func() error { return cached.Get(ctx, key(obj.GetName()), fresh(obj)) }).Should(Succeed(), obj.GetName())
		}
		pass()
		for _, name := range []string{"hal-owner", "hal-owner-claim"} {
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(name), &rbacv1.RoleBinding{}))).To(BeTrue(), name)
		}
		// deleteOwned sees them now too: sandboxes turned off take their identity.
		change(func(spec *vdiv1alpha1.VdiInstanceSpec) { spec.ClassName, spec.NestedSandboxes = "", ptr.To(false) })
		pass()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("hal-desktop"), &rbacv1.RoleBinding{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("hal-desktop"), &corev1.ServiceAccount{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, key("ghost-owner"), theirs)).To(Succeed())
		Expect(theirs.Labels).To(BeEmpty())
	})

	It("tries the sweep again until it succeeds, and gives up only when the manager stops", func() {
		failed := 0
		listed, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		flaky := *r
		flaky.APIReader = interceptor.NewClient(listed, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if failed == 0 {
					failed++
					return errors.New("etcdserver: request timed out")
				}
				return c.List(ctx, list, opts...)
			},
		})
		Expect((&unlabeledSweep{r: &flaky, synced: func(context.Context) bool { return true }}).Start(ctx)).To(Succeed())
		Expect(failed).To(Equal(1))
		// The cache never synced: the manager is stopping.
		Expect((&unlabeledSweep{r: &flaky, synced: func(context.Context) bool { return false }}).Start(ctx)).To(Succeed())
	})

	It("adopts the unlabeled children an older manager made, in one pass", func() {
		erin := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "erin", Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage, Owner: "erin", NestedSandboxes: ptr.To(true),
				// The last window: the other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{BasePort: 32736},
			},
		}
		Expect(k8sClient.Create(ctx, erin)).To(Succeed())
		// What the previous release left: no labels, but the instance
		// label on the claim, the Deployment and the Service.
		older := *r
		older.Client = k8sClient
		_, err := older.Reconcile(ctx, ctrl.Request{NamespacedName: key("erin")})
		Expect(err).NotTo(HaveOccurred())
		var password []byte
		for _, child := range children() {
			Expect(k8sClient.Get(ctx, key(child.GetName()), child)).To(Succeed())
			switch child.(type) {
			case *networkingv1.NetworkPolicy:
				// It made none.
				Expect(k8sClient.Delete(ctx, child)).To(Succeed())
				continue
			case *corev1.PersistentVolumeClaim, *appsv1.Deployment, *corev1.Service:
				child.SetLabels(map[string]string{labelInstance: "erin"})
			default:
				child.SetLabels(nil)
			}
			if secret, ok := child.(*corev1.Secret); ok {
				password = secret.Data["password"]
			}
			Expect(k8sClient.Update(ctx, child)).To(Succeed())
		}
		Eventually(func(g Gomega) {
			for _, child := range children() {
				err := cached.Get(ctx, key(child.GetName()), fresh(child))
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), child.GetName())
			}
		}).Should(Succeed())

		// Reconcile turns AlreadyExists into a quiet retry; reconcile shows it.
		Expect(k8sClient.Get(ctx, key("erin"), erin)).To(Succeed())
		_, err = r.reconcile(ctx, erin, nil)
		Expect(err).NotTo(HaveOccurred())

		for _, child := range children() {
			Expect(k8sClient.Get(ctx, key(child.GetName()), child)).To(Succeed())
			Expect(child.GetLabels()).To(HaveKeyWithValue(labelManagedBy, managedBy), child.GetName())
			Expect(child.GetLabels()).To(HaveKeyWithValue(labelInstance, "erin"), child.GetName())
		}
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, key("erin-sunshine-admin"), secret)).To(Succeed())
		Expect(secret.Data["password"]).To(Equal(password))
		// Read past the cache: the namespace's default account is not ours.
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("erin"), dep)).To(Succeed())
		Expect(dep.Spec.Template.Spec.ImagePullSecrets).To(ConsistOf(corev1.LocalObjectReference{Name: "registry"}))

		// The cache catches up, and from then on nothing is written.
		versions := make([]string, len(children()))
		Eventually(func(g Gomega) {
			for i, child := range children() {
				seen := fresh(child)
				g.Expect(cached.Get(ctx, key(child.GetName()), seen)).To(Succeed())
				g.Expect(k8sClient.Get(ctx, key(child.GetName()), child)).To(Succeed())
				g.Expect(seen.GetResourceVersion()).To(Equal(child.GetResourceVersion()), child.GetName())
				versions[i] = child.GetResourceVersion()
			}
		}).Should(Succeed())
		Expect(k8sClient.Get(ctx, key("erin"), erin)).To(Succeed())
		_, err = r.reconcile(ctx, erin, nil)
		Expect(err).NotTo(HaveOccurred())
		for i, child := range children() {
			Expect(k8sClient.Get(ctx, key(child.GetName()), child)).To(Succeed())
			Expect(child.GetResourceVersion()).To(Equal(versions[i]), child.GetName())
		}
	})

	It("asks the API server nothing of a sandbox identity a desktop does not have", func() {
		var (
			mu    sync.Mutex
			asked []string
		)
		traced := rest.CopyConfig(cfg)
		traced.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/fay-desktop") {
					mu.Lock()
					asked = append(asked, req.Method+" "+req.URL.Path)
					mu.Unlock()
				}
				return next.RoundTrip(req)
			})
		})
		calls := func() []string {
			mu.Lock()
			defer mu.Unlock()
			defer func() { asked = nil }()
			return asked
		}
		var err error
		tracing := *r
		tracing.Client, err = client.New(traced, client.Options{Scheme: scheme.Scheme, Cache: &client.CacheOptions{Reader: informers}})
		Expect(err).NotTo(HaveOccurred())
		tracing.APIReader, err = client.New(traced, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		pass := func() {
			GinkgoHelper()
			_, err := tracing.Reconcile(ctx, ctrl.Request{NamespacedName: key("fay")})
			Expect(err).NotTo(HaveOccurred())
		}
		sandboxed := func(on bool) {
			GinkgoHelper()
			fay := &vdiv1alpha1.VdiInstance{}
			Expect(k8sClient.Get(ctx, key("fay"), fay)).To(Succeed())
			fay.Spec.NestedSandboxes = ptr.To(on)
			Expect(k8sClient.Update(ctx, fay)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(cached.Get(ctx, key("fay"), fay)).To(Succeed())
				g.Expect(fay.Spec.NestedSandboxes).To(Equal(ptr.To(on)))
			}).Should(Succeed())
		}
		identity := func(c client.Reader) []error {
			return []error{
				c.Get(ctx, key("fay-desktop"), &corev1.ServiceAccount{}),
				c.Get(ctx, key("fay-desktop"), &rbacv1.RoleBinding{}),
			}
		}
		gone := func(errs []error) bool {
			return apierrors.IsNotFound(errs[0]) && apierrors.IsNotFound(errs[1])
		}

		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "fay", Namespace: ns},
			Spec: vdiv1alpha1.VdiInstanceSpec{
				Image: testImage,
				// No node port window: other specs count on the first ones.
				Expose: vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}},
			},
		})).To(Succeed())
		Eventually(func() error { return cached.Get(ctx, key("fay"), &vdiv1alpha1.VdiInstance{}) }).Should(Succeed())
		for range 3 {
			pass()
		}
		Expect(k8sClient.Get(ctx, key("fay"), &appsv1.Deployment{})).To(Succeed())
		Expect(calls()).To(BeEmpty())

		sandboxed(true)
		pass()
		Expect(identity(k8sClient)).To(HaveEach(Succeed()))
		Eventually(func() []error { return identity(cached) }).Should(HaveEach(Succeed()))
		calls()

		// Turned off, it loses both at once.
		sandboxed(false)
		pass()
		Expect(gone(identity(k8sClient))).To(BeTrue())
		Expect(calls()).To(ConsistOf(
			"DELETE /api/v1/namespaces/vdi-cache/serviceaccounts/fay-desktop",
			"DELETE /apis/rbac.authorization.k8s.io/v1/namespaces/vdi-cache/rolebindings/fay-desktop",
		))
		Eventually(func() bool { return gone(identity(cached)) }).Should(BeTrue())
		pass()
		Expect(calls()).To(BeEmpty())
	})

	It("takes from a desktop made again under its name the unlabeled binding an older manager left", func() {
		lb := vdiv1alpha1.ExposeSpec{ClassExposeSpec: vdiv1alpha1.ClassExposeSpec{Type: vdiv1alpha1.ExposeLoadBalancer}}
		Expect(k8sClient.Create(ctx, &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ivy", Namespace: ns},
			// No node port window: other specs count on the first ones.
			Spec: vdiv1alpha1.VdiInstanceSpec{Image: testImage, Owner: "ian", Expose: lb},
		})).To(Succeed())
		older := *r
		older.Client = k8sClient
		_, err := older.Reconcile(ctx, ctrl.Request{NamespacedName: key("ivy")})
		Expect(err).NotTo(HaveOccurred())
		deleteWithOrphans(ns, "ivy")
		// As a manager before labels left it: the cache never holds it.
		left := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, key("ivy-owner"), left)).To(Succeed())
		left.SetLabels(nil)
		Expect(k8sClient.Update(ctx, left)).To(Succeed())
		Eventually(func() bool { return apierrors.IsNotFound(cached.Get(ctx, key("ivy-owner"), &rbacv1.RoleBinding{})) }).
			Should(BeTrue())
		// An admin's binding of the other name, to another role, is not the former owner's.
		Expect(k8sClient.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "ivy-owner-claim", Namespace: ns}})).
			To(Succeed())
		theirs := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "ivy-owner-claim", Namespace: ns},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "ian"}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
		}
		Expect(k8sClient.Create(ctx, theirs)).To(Succeed())

		// Made again with no owner, on a class that does not exist: its
		// passes end early, and never bind an owner over the left one.
		again := &vdiv1alpha1.VdiInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ivy", Namespace: ns},
			Spec:       vdiv1alpha1.VdiInstanceSpec{ClassName: "cache-none", Expose: lb},
		}
		Expect(k8sClient.Create(ctx, again)).To(Succeed())
		Eventually(func(g Gomega) {
			seen := &vdiv1alpha1.VdiInstance{}
			g.Expect(cached.Get(ctx, key("ivy"), seen)).To(Succeed())
			g.Expect(seen.UID).To(Equal(again.UID))
		}).Should(Succeed())
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key("ivy")})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("ivy-owner"), &rbacv1.RoleBinding{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, key("ivy-owner-claim"), theirs)).To(Succeed())
	})
})

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
