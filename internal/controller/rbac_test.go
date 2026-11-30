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
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/client-go/kubernetes/scheme"
)

// seat on a pool lets its holder write the labels, owner reference and
// spec of the pool's desktops: hand a desktop, its home and its paired
// clients to another claim. Only the manager may hold it.
func TestOnlyTheManagerSeats(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "config", "rbac", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	has := func(list []string, want string) bool {
		return slices.Contains(list, want) || slices.Contains(list, "*")
	}
	managerSeats := false
	for _, path := range files {
		role := &rbacv1.ClusterRole{}
		if err := readManifest(path, role); err != nil {
			t.Fatal(err)
		}
		if role.Kind != "ClusterRole" {
			continue
		}
		for _, rule := range role.Rules {
			if !has(rule.APIGroups, "vdi.desku.be") || !has(rule.Resources, "vdipools") || !has(rule.Verbs, "seat") {
				continue
			}
			if role.Name != "manager-role" {
				t.Errorf("%s holds seat on pools: only the manager may", role.Name)
			}
			managerSeats = managerSeats || len(rule.ResourceNames) == 0
		}
	}
	if !managerSeats {
		t.Error("the manager does not hold seat on every pool: it could not write its own desktops")
	}
}

// An aggregated role reaches everyone bound to view, edit or admin in
// any namespace. Write on desktops or pools there would let a namespace
// admin name any class, sandboxed and GPU ones included, and have the
// manager bind a desktop to the nested-container SCC: who runs desktops
// is a grant the platform makes, per namespace.
func TestOnlyReadIsAggregated(t *testing.T) {
	dir := filepath.Join("..", "..", "config", "rbac")
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{"get": true, "list": true, "watch": true}
	viewers := map[string]bool{}
	doorRoles := map[string]bool{}
	for _, path := range files {
		role := &rbacv1.ClusterRole{}
		if err := readManifest(path, role); err != nil {
			t.Fatal(err)
		}
		if role.Kind != "ClusterRole" {
			continue
		}
		aggregated := false
		for label := range role.Labels {
			if strings.HasPrefix(label, "rbac.authorization.k8s.io/aggregate-to-") {
				aggregated = true
				if label != "rbac.authorization.k8s.io/aggregate-to-view" {
					t.Errorf("%s aggregates by %s: only view may take DeskuBe's roles", role.Name, label)
				}
			}
		}
		// A door's pods reach the bridges of the namespaces it names, and
		// a bridge believes whoever they say is signed in: no namespace
		// role reads or writes one.
		if slices.ContainsFunc(role.Rules, func(r rbacv1.PolicyRule) bool { return slices.Contains(r.Resources, "vdidoors") }) {
			doorRoles[role.Name] = true
			if aggregated {
				t.Errorf("%s is aggregated and grants on doors", role.Name)
			}
		}
		if !aggregated {
			continue
		}
		viewers[role.Name] = true
		for _, rule := range role.Rules {
			for _, verb := range rule.Verbs {
				if !read[verb] {
					t.Errorf("%s is aggregated and grants %s on %v", role.Name, verb, rule.Resources)
				}
			}
			if slices.Contains(rule.Resources, "secrets") || slices.Contains(rule.Resources, "*") ||
				slices.Contains(rule.APIGroups, "*") {
				t.Errorf("%s is aggregated and may read Secrets", role.Name)
			}
			if slices.Contains(rule.Resources, "vdipairings") {
				t.Errorf("%s is aggregated and reads pending pairing PINs", role.Name)
			}
		}
	}
	// A project repo that declares one of these kinds is read whole only
	// by whoever may list it: viewers would lose the repo, not the kind.
	// A desktop holds no PIN and no client address: those stay in the
	// request, which no viewer reads.
	for _, want := range []string{"vdipool-viewer-role", "vdiclaim-viewer-role", "vdiinstance-viewer-role"} {
		if !viewers[want] {
			t.Errorf("%s is not aggregated into view", want)
		}
	}
	// A pending request's PIN pairs the first Moonlight that presents it:
	// every viewer of the namespace could take the desktop.
	if viewers["vdipairing-viewer-role"] {
		t.Error("vdipairing-viewer-role is aggregated into view, and with it every pending pairing PIN")
	}
	for _, want := range []string{"vdidoor-viewer-role", "vdidoor-editor-role", "manager-role"} {
		if !doorRoles[want] {
			t.Errorf("%s grants nothing on doors", want)
		}
	}
}

// The manager holds on pairing requests the verbs it uses, and create
// only to put it in owner Roles. Each verb more is one more way to a
// pending PIN, or to a request it could change under its owner.
func TestManagerPairingVerbs(t *testing.T) {
	role := &rbacv1.ClusterRole{}
	if err := readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), role); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, rule := range role.Rules {
		if !slices.Contains(rule.APIGroups, "vdi.desku.be") && !slices.Contains(rule.APIGroups, "*") {
			continue
		}
		for _, resource := range rule.Resources {
			if resource == "*" || strings.HasPrefix(resource, "vdipairings") {
				got[resource] = append(got[resource], rule.Verbs...)
			}
		}
	}
	want := map[string][]string{
		"vdipairings":        {"create", "delete", "get", "list", "watch"},
		"vdipairings/status": {"update"},
	}
	for resource := range got {
		if _, ok := want[resource]; !ok {
			t.Errorf("the manager holds %v on %s", got[resource], resource)
		}
	}
	for resource, verbs := range want {
		slices.Sort(got[resource])
		if !slices.Equal(got[resource], verbs) {
			t.Errorf("the manager holds %v on %s, want %v", got[resource], resource, verbs)
		}
	}
}

// A desktop made again under a former one's name takes the children it
// left, deleted with orphans, by setting itself as their controller.
// OpenShift's OwnerReferencesPermissionEnforcement refuses an owner
// reference change to whoever may not delete the object: without delete
// the pass fails there, before it closes the former pod's policy.
func TestManagerDeletesWhatItAdopts(t *testing.T) {
	role := &rbacv1.ClusterRole{}
	if err := readManifest(filepath.Join("..", "..", "config", "rbac", "role.yaml"), role); err != nil {
		t.Fatal(err)
	}
	for obj := range CacheByObject() {
		switch obj.(type) {
		case *corev1.Pod, *appsv1.ReplicaSet:
			continue // made by the Deployment, never adopted
		case *corev1.Namespace:
			continue // read alone
		}
		gvks, _, err := scheme.Scheme.ObjectKinds(obj)
		if err != nil {
			t.Fatal(err)
		}
		kind := strings.ToLower(gvks[0].Kind)
		resource := kind + "s"
		if strings.HasSuffix(kind, "y") {
			resource = strings.TrimSuffix(kind, "y") + "ies"
		}
		deletes := slices.ContainsFunc(role.Rules, func(r rbacv1.PolicyRule) bool {
			return slices.Contains(r.APIGroups, gvks[0].Group) && slices.Contains(r.Resources, resource) &&
				len(r.ResourceNames) == 0 && (slices.Contains(r.Verbs, "delete") || slices.Contains(r.Verbs, "*"))
		})
		if !deletes {
			t.Errorf("the manager may not delete %s.%s: it cannot adopt one a former desktop left", resource, gvks[0].Group)
		}
	}
}
