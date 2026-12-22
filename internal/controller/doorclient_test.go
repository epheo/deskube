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
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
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

const sharedIssuer = "https://id.example.org/realms/people"

// sharedClientSecret offers itself to one issuer and client, for doors
// that run in home.
func sharedClientSecret(ns, name, home, value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels: map[string]string{vdiv1alpha1.SharedClientLabel: vdiv1alpha1.SharedClientEnabled},
			Annotations: map[string]string{
				vdiv1alpha1.SharedClientIssuer:     sharedIssuer,
				vdiv1alpha1.SharedClientID:         "desks",
				vdiv1alpha1.SharedClientNamespaces: corev1.LabelMetadataName + "=" + home,
			},
		},
		Data: map[string][]byte{"client-secret": []byte(value), "other": []byte("not a client's")},
	}
}

func sharedOIDC(secret string) *vdiv1alpha1.DoorOIDC {
	return &vdiv1alpha1.DoorOIDC{
		Issuer: sharedIssuer, DoorClient: vdiv1alpha1.DoorClient{ClientID: "desks"},
		SharedClientSecret: &vdiv1alpha1.SharedSecretKey{Name: secret, Key: "client-secret"},
	}
}

// A shared secret goes to the issuer, client and namespaces it names,
// and what it does not say it refuses.
func TestSharedClientSaysWhatItIsFor(t *testing.T) {
	home := map[string]string{corev1.LabelMetadataName: "home", "tier": "doors"}
	for name, c := range map[string]struct {
		secret func(*corev1.Secret)
		oidc   func(*vdiv1alpha1.DoorOIDC)
		shared bool
	}{
		"as offered":            {shared: true},
		"by a namespace label":  {secret: func(s *corev1.Secret) { s.Annotations[vdiv1alpha1.SharedClientNamespaces] = "tier=doors" }, shared: true},
		"no label":              {secret: func(s *corev1.Secret) { s.Labels = nil }},
		"another label value":   {secret: func(s *corev1.Secret) { s.Labels[vdiv1alpha1.SharedClientLabel] = "disabled" }},
		"no annotation":         {secret: func(s *corev1.Secret) { s.Annotations = nil }},
		"no issuer":             {secret: func(s *corev1.Secret) { delete(s.Annotations, vdiv1alpha1.SharedClientIssuer) }},
		"no client ID":          {secret: func(s *corev1.Secret) { delete(s.Annotations, vdiv1alpha1.SharedClientID) }},
		"no namespaces":         {secret: func(s *corev1.Secret) { delete(s.Annotations, vdiv1alpha1.SharedClientNamespaces) }},
		"blank namespaces":      {secret: func(s *corev1.Secret) { s.Annotations[vdiv1alpha1.SharedClientNamespaces] = " " }},
		"namespaces not parsed": {secret: func(s *corev1.Secret) { s.Annotations[vdiv1alpha1.SharedClientNamespaces] = "a==b=c" }},
		"only what it is not":   {secret: func(s *corev1.Secret) { s.Annotations[vdiv1alpha1.SharedClientNamespaces] = "tier!=tenant" }},
		"only what it is not in": {secret: func(s *corev1.Secret) {
			s.Annotations[vdiv1alpha1.SharedClientNamespaces] = "tier notin (tenant),!tenant"
		}},
		"by values": {secret: func(s *corev1.Secret) {
			s.Annotations[vdiv1alpha1.SharedClientNamespaces] = "tier in (doors,desks)"
		}, shared: true},
		"by a key, less some": {secret: func(s *corev1.Secret) {
			s.Annotations[vdiv1alpha1.SharedClientNamespaces] = "tier,tier!=tenant"
		}, shared: true},
		"another namespace": {secret: func(s *corev1.Secret) {
			s.Annotations[vdiv1alpha1.SharedClientNamespaces] = corev1.LabelMetadataName + "=elsewhere"
		}},
		"another issuer":    {oidc: func(o *vdiv1alpha1.DoorOIDC) { o.Issuer = "https://id.evil.example" }},
		"the issuer longer": {oidc: func(o *vdiv1alpha1.DoorOIDC) { o.Issuer += "/" }},
		"another client":    {oidc: func(o *vdiv1alpha1.DoorOIDC) { o.ClientID = "else" }},
		"a key it lacks":    {oidc: func(o *vdiv1alpha1.DoorOIDC) { o.SharedClientSecret.Key = "none" }},
	} {
		secret, oidc := sharedClientSecret("manager", "shared", "home", "v"), sharedOIDC("shared")
		if c.secret != nil {
			c.secret(secret)
		}
		if c.oidc != nil {
			c.oidc(oidc)
		}
		if why := unshared(secret, oidc, home); (why == "") != c.shared {
			t.Errorf("%s: %q, want shared %v", name, why, c.shared)
		}
	}
}

// The manager runs with config/rbac's rights: a shared secret takes no
// right it did not hold.
var _ = Describe("Doors sharing a client secret", Ordered, func() {
	const (
		beside = "door-shared-manager"
		home   = "door-shared-home"
		other  = "door-shared-other"
		served = "door-shared-served"
		secret = "sign-in"
		image  = "registry.example/deskube-door@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	key := func(name string) client.ObjectKey { return client.ObjectKey{Namespace: home, Name: name} }
	door := func(name string, oidc *vdiv1alpha1.DoorOIDC) *vdiv1alpha1.VdiDoor {
		return &vdiv1alpha1.VdiDoor{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: vdiv1alpha1.VdiDoorSpec{
				Namespace: home, Namespaces: []string{served}, PublicURL: "https://desks.example.org", OIDC: oidc,
			},
		}
	}
	ready := func(name string) func(g Gomega) string {
		return func(g Gomega) string {
			d := &vdiv1alpha1.VdiDoor{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, d)).To(Succeed())
			c := meta.FindStatusCondition(d.Status.Conditions, "Ready")
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.ObservedGeneration).To(Equal(d.Generation))
			return c.Reason
		}
	}
	message := func(name string) string {
		GinkgoHelper()
		d := &vdiv1alpha1.VdiDoor{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, d)).To(Succeed())
		return meta.FindStatusCondition(d.Status.Conditions, "Ready").Message
	}
	copied := func(ns, name string) func(g Gomega) map[string][]byte {
		return func(g Gomega) map[string][]byte {
			s := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name + "-oidc-client"}, s)).To(Succeed())
			return s.Data
		}
	}
	gone := func(ns, name string) func() bool {
		return func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name + "-oidc-client"}, &corev1.Secret{}))
		}
	}
	mark := func(name string) func(g Gomega) string {
		return func(g Gomega) string {
			d := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, key(name), d)).To(Succeed())
			return d.Spec.Template.Annotations[annotationDoorClient]
		}
	}
	change := func(obj client.Object, edit func()) {
		GinkgoHelper()
		Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				return err
			}
			edit()
			return k8sClient.Update(ctx, obj)
		}).Should(Succeed())
	}

	BeforeAll(func() {
		for _, ns := range []string{beside, home, other, served} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}
		role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: DefaultDoorReaderRole}}
		if err := k8sClient.Create(ctx, role); err == nil {
			DeferCleanup(k8sClient.Delete, ctx, role)
		} else {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
		}
		managerClient("door-shared-manager")
		u, err := testEnv.AddUser(envtest.User{Name: "door-shared-manager"}, nil)
		Expect(err).NotTo(HaveOccurred())
		mgr, err := ctrl.NewManager(u.Config(), ctrl.Options{
			Scheme:     scheme.Scheme,
			Cache:      cache.Options{ByObject: CacheByObject()},
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&DoorReconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(), Image: image,
			ManagerNamespace: beside,
		}).SetupWithManager(mgr)).To(Succeed())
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

	It("refuses a Secret beside the manager that does not offer itself, and one absent, alike", func() {
		plain := sharedClientSecret(beside, "manager-tls", home, "private key")
		plain.Labels = nil
		Expect(k8sClient.Create(ctx, plain)).To(Succeed())
		probe, absent := door("prober", sharedOIDC("manager-tls")), door("missing", sharedOIDC("never-made"))
		Expect(k8sClient.Create(ctx, probe)).To(Succeed())
		Expect(k8sClient.Create(ctx, absent)).To(Succeed())
		Eventually(ready("prober"), "10s").Should(Equal("ClientSecretNotShared"))
		Eventually(ready("missing"), "10s").Should(Equal("ClientSecretNotShared"))
		// A writer who may read no Secret there learns not which exist.
		words := func(secret string) string {
			return "no Secret " + secret + " beside the manager is shared with this door's issuer, client ID and namespace: " +
				"whoever runs the manager reads why in its log"
		}
		Expect(message("prober")).To(Equal(words("manager-tls")))
		Expect(message("missing")).To(Equal(words("never-made")))
		Expect(gone(home, "prober")()).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("prober"), &appsv1.Deployment{}))).To(BeTrue())
	})

	It("copies the one key beside each door that names it, once it is there", func() {
		for _, name := range []string{"left", "right"} {
			Expect(k8sClient.Create(ctx, door(name, sharedOIDC(secret)))).To(Succeed())
			Eventually(ready(name), "10s").Should(Equal("ClientSecretNotShared"))
		}
		Expect(k8sClient.Create(ctx, sharedClientSecret(beside, secret, home, "first"))).To(Succeed())
		for _, name := range []string{"left", "right"} {
			Eventually(copied(home, name), "10s").Should(Equal(map[string][]byte{"secret": []byte("first")}))
			Eventually(ready(name), "10s").Should(Equal("Starting"))
			d := &vdiv1alpha1.VdiDoor{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, d)).To(Succeed())
			s := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, key(name+"-oidc-client"), s)).To(Succeed())
			Expect(metav1.IsControlledBy(s, d)).To(BeTrue())
			Expect(s.Labels).NotTo(HaveKey(vdiv1alpha1.SharedClientLabel), "a copy offers itself to no door")

			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key(name), deploy)).To(Succeed())
			pod := deploy.Spec.Template.Spec
			Expect(pod.Containers[0].Args).To(ContainElement("--oidc-client-secret-file=/run/door/oidc/secret"))
			i := slices.IndexFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == "oidc" })
			Expect(i).To(BeNumerically(">=", 0))
			Expect(pod.Volumes[i].Secret.SecretName).To(Equal(name + "-oidc-client"))
			Expect(pod.Volumes[i].Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "secret", Path: "secret"}}))
		}
		Expect(mark("left")(Default)).NotTo(Equal(mark("right")(Default)), "the mark tells two doors hold one secret")
	})

	It("rolls each door out on a rotation, on nothing else, and puts a changed copy back", func() {
		left, right := mark("left")(Default), mark("right")(Default)
		shared := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: beside}}
		change(shared, func() { shared.Data["client-secret"] = []byte("second") })
		for name, was := range map[string]string{"left": left, "right": right} {
			Eventually(copied(home, name), "10s").Should(Equal(map[string][]byte{"secret": []byte("second")}))
			Eventually(mark(name), "10s").ShouldNot(Equal(was))
		}
		left = mark("left")(Default)
		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("left"), deploy)).To(Succeed())
		generation := deploy.Generation
		change(shared, func() { shared.Data["other"] = []byte("changed") })
		theirs := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "left-oidc-client", Namespace: home}}
		change(theirs, func() { theirs.Data["secret"] = []byte("forged") })
		Eventually(copied(home, "left"), "10s").Should(Equal(map[string][]byte{"secret": []byte("second")}))
		Expect(mark("left")(Default)).To(Equal(left))
		Expect(k8sClient.Get(ctx, key("left"), deploy)).To(Succeed())
		Expect(deploy.Generation).To(Equal(generation), "the door rolled out")
	})

	It("takes the copy away once the issuer is another, or the door runs elsewhere", func() {
		left := &vdiv1alpha1.VdiDoor{ObjectMeta: metav1.ObjectMeta{Name: "left"}}
		deploy := &appsv1.Deployment{}
		change(left, func() { left.Spec.OIDC.Issuer = "https://id.evil.example" })
		Eventually(ready("left"), "10s").Should(Equal("ClientSecretNotShared"))
		Eventually(gone(home, "left"), "10s").Should(BeTrue())
		Expect(k8sClient.Get(ctx, key("left"), deploy)).To(Succeed())
		Expect(deploy.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--oidc-issuer="+sharedIssuer),
			"the door posts the secret it read to the issuer just named")
		change(left, func() { left.Spec.OIDC.Issuer = sharedIssuer })
		Eventually(copied(home, "left"), "10s").Should(HaveLen(1))

		change(left, func() { left.Spec.Namespace = other })
		Eventually(ready("left"), "10s").Should(Equal("ClientSecretNotShared"))
		Eventually(gone(home, "left"), "10s").Should(BeTrue())
		Expect(gone(other, "left")()).To(BeTrue())

		By("the namespace labeled to be selected, then unlabeled")
		shared := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: beside}}
		change(shared, func() {
			shared.Annotations[vdiv1alpha1.SharedClientNamespaces] = "doors.example.org/home"
		})
		Eventually(gone(home, "right"), "10s").Should(BeTrue())
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: other}}
		change(ns, func() { ns.Labels["doors.example.org/home"] = "" })
		Eventually(copied(other, "left"), "10s").Should(HaveLen(1))
		change(ns, func() { delete(ns.Labels, "doors.example.org/home") })
		Eventually(gone(other, "left"), "10s").Should(BeTrue())
	})

	It("takes the copy away once the door names a Secret of its own, or the offer goes", func() {
		shared := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: beside}}
		change(shared, func() {
			shared.Annotations[vdiv1alpha1.SharedClientNamespaces] = corev1.LabelMetadataName + "=" + home
		})
		Eventually(copied(home, "right"), "10s").Should(HaveLen(1))
		right := &vdiv1alpha1.VdiDoor{ObjectMeta: metav1.ObjectMeta{Name: "right"}}
		change(right, func() {
			right.Spec.OIDC.SharedClientSecret = nil
			right.Spec.OIDC.ClientSecret = &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "own"}, Key: "k",
			}
		})
		Eventually(gone(home, "right"), "10s").Should(BeTrue())
		Eventually(mark("right"), "10s").Should(BeEmpty())
		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, key("right"), deploy)).To(Succeed())
		Expect(deploy.Spec.Template.Spec.Volumes).To(ContainElement(
			HaveField("VolumeSource.Secret.SecretName", "own")))

		third := door("third", sharedOIDC(secret))
		Expect(k8sClient.Create(ctx, third)).To(Succeed())
		Eventually(copied(home, "third"), "10s").Should(HaveLen(1))
		change(shared, func() { shared.Labels = nil })
		Eventually(ready("third"), "10s").Should(Equal("ClientSecretNotShared"))
		Eventually(gone(home, "third"), "10s").Should(BeTrue())
	})

	It("leaves another's Secret of the copy's name alone", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "squat-oidc-client", Namespace: home}, Data: map[string][]byte{"secret": []byte("theirs")},
		})).To(Succeed())
		shared := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secret, Namespace: beside}}
		change(shared, func() {
			shared.Labels = map[string]string{vdiv1alpha1.SharedClientLabel: vdiv1alpha1.SharedClientEnabled}
		})
		Expect(k8sClient.Create(ctx, door("squat", sharedOIDC(secret)))).To(Succeed())
		Eventually(ready("squat"), "10s").Should(Equal("NameTaken"))
		Expect(copied(home, "squat")(Default)).To(Equal(map[string][]byte{"secret": []byte("theirs")}))
	})

	It("refuses a door that names both forms, and takes either", func() {
		both := door("both", sharedOIDC(secret))
		both.Spec.OIDC.ClientSecret = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "own"}, Key: "secret",
		}
		err := k8sClient.Create(ctx, both, client.DryRunAll)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err).To(MatchError(ContainSubstring("name clientSecret or sharedClientSecret, not both")))
		both.Spec.OIDC.SharedClientSecret = nil
		Expect(k8sClient.Create(ctx, both, client.DryRunAll)).To(Succeed())
	})

	It("refuses every shared secret to a manager that does not know its namespace", func() {
		lost := &DoorReconciler{Client: k8sClient, Scheme: scheme.Scheme, Image: image}
		_, err := lost.sharedClient(ctx, door("lost", sharedOIDC(secret)))
		Expect(err).To(MatchError(errNotShared))
	})
})
