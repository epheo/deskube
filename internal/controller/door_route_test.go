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
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// The manager may write a door's Route by name, and read none it was
// not told of: a list would read every Route's TLS key.
func TestDoorRouteRights(t *testing.T) {
	manager := &rbacv1.ClusterRole{}
	if err := readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), manager); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, rule := range manager.Rules {
		if slices.Contains(rule.APIGroups, routeGVK.Group) {
			for _, res := range rule.Resources {
				got[res] = append(got[res], rule.Verbs...)
			}
		}
	}
	for res, want := range map[string][]string{
		"routes": {"create", "delete", "get", "update"}, "routes/custom-host": {"create", "update"},
	} {
		if v := slices.Sorted(slices.Values(got[res])); !slices.Equal(v, want) {
			t.Errorf("the manager holds %v on %s; want %v", v, res, want)
		}
		delete(got, res)
	}
	if len(got) > 0 {
		t.Errorf("the manager holds more of %s: %v", routeGVK.Group, got)
	}
}

// Where OpenShift's Route API is served, a CRD of it in an envtest of its
// own, the manager, with config/rbac's rights, makes the door's Route,
// keeps a certificate an admin put there, follows publicURL, moves the
// Route with the door, takes none it did not make, and deletes its own
// once the spec no longer asks.
func TestDoorRoute(t *testing.T) {
	utilruntime.Must(vdiv1alpha1.AddToScheme(scheme.Scheme))
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"), filepath.Join("testdata", "routes"),
		},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: filepath.Join("..", "..", "bin", "k8s",
			fmt.Sprintf("1.35.0-%s-%s", runtime.GOOS, runtime.GOARCH)),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	must(err)

	const home, elsewhere, served = "route-home", "route-elsewhere", "route-served"
	for _, ns := range []string{home, elsewhere, served} {
		must(admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	}
	reader := &rbacv1.ClusterRole{}
	must(readManifest(filepath.Join("..", "..", "config", "rbac", "door_reader_role.yaml"), reader))
	reader.Name = DefaultDoorReaderRole
	must(admin.Create(ctx, reader))
	role := &rbacv1.ClusterRole{}
	must(readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), role))
	role.Name = "route-manager"
	must(admin.Create(ctx, role))
	must(admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "route-manager"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "route-manager"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "route-manager"},
	}))
	u, err := env.AddUser(envtest.User{Name: "route-manager"}, nil)
	must(err)
	asManager, err := client.New(u.Config(), client.Options{Scheme: scheme.Scheme})
	must(err)
	r := &DoorReconciler{
		Client: doorsCached{Client: asManager, cache: admin}, APIReader: asManager, Scheme: scheme.Scheme,
		Image: "registry.example/deskube-door@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}

	pass := func(name string) *vdiv1alpha1.VdiDoor {
		t.Helper()
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		if err != nil || res != (ctrl.Result{}) {
			t.Fatalf("a pass of %s: %v, %+v", name, err, res)
		}
		door := &vdiv1alpha1.VdiDoor{}
		must(admin.Get(ctx, client.ObjectKey{Name: name}, door))
		return door
	}
	route := func(ns, name string) (*unstructured.Unstructured, error) {
		got := newRoute(name, ns)
		return got, admin.Get(ctx, client.ObjectKeyFromObject(got), got)
	}
	field := func(u *unstructured.Unstructured, path ...string) any {
		v, _, _ := unstructured.NestedFieldNoCopy(u.Object, path...)
		return v
	}
	edit := func(name string, change func(*vdiv1alpha1.VdiDoor)) {
		t.Helper()
		door := &vdiv1alpha1.VdiDoor{}
		must(admin.Get(ctx, client.ObjectKey{Name: name}, door))
		change(door)
		must(admin.Update(ctx, door))
	}
	routed := func(door *vdiv1alpha1.VdiDoor) *metav1.Condition {
		return meta.FindStatusCondition(door.Status.Conditions, condRouted)
	}

	must(admin.Create(ctx, &vdiv1alpha1.VdiDoor{
		ObjectMeta: metav1.ObjectMeta{Name: "front"},
		Spec: vdiv1alpha1.VdiDoorSpec{
			Namespace: home, Namespaces: []string{served}, PublicURL: "https://desks.example.org/",
			Route: &vdiv1alpha1.DoorRoute{},
		},
	}))
	door := pass("front")
	if c := routed(door); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Written" {
		t.Fatalf("Routed is %+v", c)
	}
	got, err := route(home, "front")
	must(err)
	for path, want := range map[string]any{
		"spec.host": "desks.example.org", "spec.to.kind": "Service", "spec.to.name": "front",
		"spec.port.targetPort": "door", "spec.tls.termination": "edge",
		"spec.tls.insecureEdgeTerminationPolicy": "Redirect", "spec.wildcardPolicy": "None",
	} {
		if v := field(got, strings.Split(path, ".")...); v != want {
			t.Errorf("%s is %v; want %v", path, v, want)
		}
	}
	if !metav1.IsControlledBy(got, door) {
		t.Errorf("the Route is not the door's: %v", got.GetOwnerReferences())
	}
	if got.GetLabels()[vdiv1alpha1.DoorLabel] != "front" {
		t.Errorf("the Route is not labeled the door's: %v", got.GetLabels())
	}

	// An admin's own certificate, kept.
	must(unstructured.SetNestedField(got.Object, "CERT", "spec", "tls", "certificate"))
	must(admin.Update(ctx, got))
	edit("front", func(d *vdiv1alpha1.VdiDoor) { d.Spec.PublicURL = "https://studio.example.org" })
	pass("front")
	got, err = route(home, "front")
	must(err)
	if field(got, "spec", "tls", "certificate") != "CERT" || field(got, "spec", "host") != "studio.example.org" {
		t.Errorf("the Route's tls is %v, host %v", field(got, "spec", "tls"), field(got, "spec", "host"))
	}

	// Moved: the Route goes with it, the former first, which held the
	// host.
	edit("front", func(d *vdiv1alpha1.VdiDoor) { d.Spec.Namespace = elsewhere })
	pass("front")
	if _, err := route(home, "front"); !apierrors.IsNotFound(err) {
		t.Errorf("the former Route is left: %v", err)
	}
	_, err = route(elsewhere, "front")
	must(err)

	// Asked no more: deleted, and the condition gone.
	edit("front", func(d *vdiv1alpha1.VdiDoor) { d.Spec.Route = nil })
	door = pass("front")
	if _, err := route(elsewhere, "front"); !apierrors.IsNotFound(err) {
		t.Errorf("the Route outlives the field: %v", err)
	}
	if c := routed(door); c != nil {
		t.Errorf("Routed stays: %+v", c)
	}

	// An admin's Route of the door's name: left alone, and said.
	theirs := newRoute("taken", home)
	must(unstructured.SetNestedField(theirs.Object, "theirs.example.org", "spec", "host"))
	must(admin.Create(ctx, theirs))
	must(admin.Create(ctx, &vdiv1alpha1.VdiDoor{
		ObjectMeta: metav1.ObjectMeta{Name: "taken"},
		Spec: vdiv1alpha1.VdiDoorSpec{
			Namespace: home, Namespaces: []string{served}, PublicURL: "https://taken.example.org",
			Route: &vdiv1alpha1.DoorRoute{},
		},
	}))
	door = pass("taken")
	if c := routed(door); c == nil || c.Reason != "NameTaken" {
		t.Errorf("Routed is %+v", c)
	}
	if c := meta.FindStatusCondition(door.Status.Conditions, "Ready"); c == nil || c.Reason != "Starting" {
		t.Errorf("a Route taken holds the door up: %+v", c)
	}
	got, err = route(home, "taken")
	must(err)
	if field(got, "spec", "host") != "theirs.example.org" || len(got.GetOwnerReferences()) > 0 {
		t.Errorf("the admin's Route was taken: %v", got.Object)
	}
	edit("taken", func(d *vdiv1alpha1.VdiDoor) { d.Spec.Route = nil })
	pass("taken")
	if _, err := route(home, "taken"); err != nil {
		t.Errorf("the admin's Route was deleted: %v", err)
	}
}

// doorsCached reads doors as the manager's cache does, with the list and
// watch it holds; it holds no get. Everything else goes as the manager.
type doorsCached struct {
	client.Client
	cache client.Reader
}

func (c doorsCached) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*vdiv1alpha1.VdiDoor); ok {
		return c.cache.Get(ctx, key, obj, opts...)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
