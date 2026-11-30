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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"golang.org/x/sync/singleflight"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// The page shows what a person's rules in a namespace say they may get:
// one SelfSubjectRulesReview per namespace and token, where a review by
// name of each claim, desktop and pool grew as pools times people. An
// act still asks by name first.

// rulesCache keeps each answer for ttl, as Rights does.
type rulesCache struct {
	ttl   time.Duration
	now   func() time.Time
	group singleflight.Group

	mu    sync.Mutex
	m     map[string]rulesAnswer
	swept time.Time
}

type rulesAnswer struct {
	status *authorizationv1.SubjectRulesReviewStatus
	at     time.Time
}

func newRulesCache(ttl time.Duration) *rulesCache {
	return &rulesCache{ttl: ttl, now: time.Now, m: map[string]rulesAnswer{}}
}

func (r *rulesCache) get(
	ctx context.Context, token, ns string, ask func(context.Context) (*authorizationv1.SubjectRulesReviewStatus, error),
) (*authorizationv1.SubjectRulesReviewStatus, error) {
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:]) + "\x00" + ns
	now := r.now()
	r.mu.Lock()
	if a, ok := r.m[key]; ok && now.Sub(a.at) < r.ttl {
		r.mu.Unlock()
		return a.status, nil
	}
	if now.Sub(r.swept) > r.ttl {
		for k, a := range r.m {
			if now.Sub(a.at) >= r.ttl {
				delete(r.m, k)
			}
		}
		r.swept = now
	}
	r.mu.Unlock()
	v, err, _ := r.group.Do(key, func() (any, error) {
		st, err := ask(ctx)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.m[key] = rulesAnswer{status: st, at: r.now()}
		r.mu.Unlock()
		return st, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*authorizationv1.SubjectRulesReviewStatus), nil
}

// rulesIn are the caller's rules in ns, as the apiserver says them.
func (d *Desks) rulesIn(
	ctx context.Context, token string, cl client.Client, ns string,
) (*authorizationv1.SubjectRulesReviewStatus, error) {
	return d.rules.get(ctx, token, ns, func(ctx context.Context) (*authorizationv1.SubjectRulesReviewStatus, error) {
		review := &authorizationv1.SelfSubjectRulesReview{Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: ns}}
		if err := cl.Create(ctx, review); err != nil {
			return nil, mapErr(err)
		}
		return &review.Status, nil
	})
}

// shown is whether the page shows the object: the caller's rules say
// they may verb it by name. Rules that are incomplete, as a webhook
// authorizer in the chain leaves them, fall back to a review by name:
// never to hiding.
func (d *Desks) shown(
	ctx context.Context, token string, cl client.Client, verb, resource, ns, name string,
) (bool, error) {
	st, err := d.rulesIn(ctx, token, cl, ns)
	if err != nil {
		return false, err
	}
	return decide(st, verb, vdiv1alpha1.GroupVersion.Group, resource, name, func() (bool, error) {
		return d.may(ctx, token, cl, cachedRight, verb, resource, ns, name)
	})
}

func decide(
	st *authorizationv1.SubjectRulesReviewStatus, verb, group, resource, name string, ask func() (bool, error),
) (bool, error) {
	if st.Incomplete || st.EvaluationError != "" {
		return ask()
	}
	return allows(st.ResourceRules, verb, group, resource, name), nil
}

// allows reads RBAC's own way: a rule with no resourceNames covers
// every name, one with names covers those alone, and none covers an
// object not named yet, as on create.
func allows(rules []authorizationv1.ResourceRule, verb, group, resource, name string) bool {
	covers := func(list []string, v string) bool { return slices.Contains(list, v) || slices.Contains(list, "*") }
	for _, r := range rules {
		if !covers(r.Verbs, verb) || !covers(r.APIGroups, group) || !covers(r.Resources, resource) {
			continue
		}
		if len(r.ResourceNames) == 0 || name != "" && slices.Contains(r.ResourceNames, name) {
			return true
		}
	}
	return false
}
