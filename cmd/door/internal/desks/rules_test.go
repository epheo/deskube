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

package desks

import (
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

const group = "vdi.desku.be"

// The owner Role and a pool's use name their objects; the claim verbs
// name none, and cover every claim.
func TestAllowsReadsResourceNames(t *testing.T) {
	rules := []authorizationv1.ResourceRule{
		{Verbs: []string{"get", "update", "patch"}, APIGroups: []string{group}, Resources: []string{"vdiinstances"},
			ResourceNames: []string{"alice-desk"}},
		{Verbs: []string{"use"}, APIGroups: []string{group}, Resources: []string{"vdipools"}, ResourceNames: []string{"design"}},
		{Verbs: []string{"create", "get", "list"}, APIGroups: []string{group}, Resources: []string{"vdiclaims"}},
		{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"vdipairings"}},
	}
	for _, c := range []struct {
		verb, resource, name string
		want                 bool
	}{
		{"get", "vdiinstances", "alice-desk", true},
		{"get", "vdiinstances", "bob-desk", false},
		{"list", "vdiinstances", "", false},
		{"use", "vdipools", "design", true},
		{"use", "vdipools", "render", false},
		{"get", "vdiclaims", "anyone", true},
		{"create", "vdiclaims", "", true},
		{"delete", "vdiclaims", "mine", false},
		{"create", "vdipairings", "", true},
		{"get", "vdiclasses", "desktop", false},
	} {
		if got := allows(rules, c.verb, group, c.resource, c.name); got != c.want {
			t.Errorf("allows(%s %s %q) = %v; want %v", c.verb, c.resource, c.name, got, c.want)
		}
	}
	// A rule naming objects grants no create: the name is not known yet.
	named := []authorizationv1.ResourceRule{
		{Verbs: []string{"create"}, APIGroups: []string{group}, Resources: []string{"vdiclaims"}, ResourceNames: []string{"x"}},
	}
	if allows(named, "create", group, "vdiclaims", "") {
		t.Error("a rule with names covers a create")
	}
}

// Rules a webhook authorizer leaves incomplete fall back to a review by
// name, never to hiding; complete ones are the answer.
func TestDecideFallsBackWhenIncomplete(t *testing.T) {
	asked := 0
	ask := func() (bool, error) { asked++; return true, nil }
	none := &authorizationv1.SubjectRulesReviewStatus{}
	if ok, _ := decide(none, "get", group, "vdiinstances", "alice-desk", ask); ok || asked != 0 {
		t.Fatalf("complete rules naming nothing: shown %v, asked %d", ok, asked)
	}
	incomplete := &authorizationv1.SubjectRulesReviewStatus{Incomplete: true}
	if ok, _ := decide(incomplete, "get", group, "vdiinstances", "alice-desk", ask); !ok || asked != 1 {
		t.Fatalf("incomplete rules: shown %v, asked %d; want the review's answer", ok, asked)
	}
	failed := &authorizationv1.SubjectRulesReviewStatus{EvaluationError: "a role is missing"}
	if ok, _ := decide(failed, "get", group, "vdiinstances", "alice-desk", ask); !ok || asked != 2 {
		t.Fatalf("rules that failed to evaluate: shown %v, asked %d", ok, asked)
	}
}

// One client per token, so its rate limiter limits the session.
func TestOneClientPerToken(t *testing.T) {
	u := newUsers(&rest.Config{Host: "https://127.0.0.1:6443"}, scheme.Scheme)
	a, err := u.client("t-alice")
	if err != nil {
		t.Fatal(err)
	}
	again, _ := u.client("t-alice")
	bob, _ := u.client("t-bob")
	if a != again || a == bob {
		t.Fatal("a token's calls do not share one client")
	}
}
