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
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"

	"golang.org/x/sync/singleflight"
)

// Rights caches the apiserver's answers to SelfSubjectAccessReviews, by
// token: a revoked binding shows within ttl, and a page refresh costs
// the apiserver nothing within it.
type Rights struct {
	ttl   time.Duration
	now   func() time.Time
	group singleflight.Group

	mu    sync.Mutex
	m     map[string]answer
	swept time.Time
}

type answer struct {
	allowed bool
	at      time.Time
}

// NewRights keeps each answer for ttl.
func NewRights(ttl time.Duration) *Rights {
	return &Rights{ttl: ttl, now: time.Now, m: map[string]answer{}}
}

func rightsKey(token string, a authorizationv1.ResourceAttributes) string {
	sum := sha256.Sum256([]byte(token))
	return strings.Join([]string{hex.EncodeToString(sum[:]), a.Verb, a.Group, a.Resource, a.Namespace, a.Name}, "\x00")
}

// Allowed is the cached answer for token, or ask's.
func (r *Rights) Allowed(
	ctx context.Context, token string, attrs authorizationv1.ResourceAttributes,
	ask func(context.Context) (bool, error),
) (bool, error) {
	key := rightsKey(token, attrs)
	now := r.now()
	r.mu.Lock()
	if a, ok := r.m[key]; ok && now.Sub(a.at) < r.ttl {
		r.mu.Unlock()
		return a.allowed, nil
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
		ok, err := ask(ctx)
		if err != nil {
			return false, err
		}
		r.mu.Lock()
		r.m[key] = answer{allowed: ok, at: r.now()}
		r.mu.Unlock()
		return ok, nil
	})
	if err != nil {
		return false, err
	}
	return v.(bool), nil
}

// Fresh is ask's answer: no cached one, nor one in flight that began
// before this call.
func (r *Rights) Fresh(
	ctx context.Context, _ string, _ authorizationv1.ResourceAttributes,
	ask func(context.Context) (bool, error),
) (bool, error) {
	return ask(ctx)
}
