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

package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"golang.org/x/time/rate"
)

// ErrRejected is a token the cluster does not accept.
var ErrRejected = errors.New("the cluster does not accept this token")

// ErrThrottled is a review refused by the door's own budget.
var ErrThrottled = errors.New("too many sign-ins at once: try again in a moment")

// TokenReviews asks the cluster who a token is, as the door's own
// ServiceAccount: create on tokenreviews is the one right it needs.
type TokenReviews struct {
	Client kubernetes.Interface
	// limit bounds the reviews sign-in attempts cost the apiserver: the
	// sign-in routes answer before anyone is known.
	limit *rate.Limiter
}

// NewTokenReviews reviews at most 20 tokens a second, 40 at once.
func NewTokenReviews(c kubernetes.Interface) *TokenReviews {
	return &TokenReviews{Client: c, limit: rate.NewLimiter(20, 40)}
}

// Review returns the username the cluster gives token.
func (t *TokenReviews) Review(ctx context.Context, token string) (string, error) {
	if token == "" {
		return "", ErrRejected
	}
	if !t.limit.Allow() {
		return "", ErrThrottled
	}
	res, err := t.Client.AuthenticationV1().TokenReviews().Create(ctx,
		&authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: token}}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("token review: %w", err)
	}
	if !res.Status.Authenticated || res.Status.User.Username == "" {
		return "", ErrRejected
	}
	return res.Status.User.Username, nil
}

// jwtClaims reads a JWT's payload without checking it. The apiserver
// checks every token on every call; the door reads only when one ends,
// and the nonce its own issuer echoes over TLS.
type jwtClaims struct {
	Exp   int64  `json:"exp"`
	Nonce string `json:"nonce"`
}

func readJWT(token string) (jwtClaims, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return jwtClaims{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtClaims{}, false
	}
	var c jwtClaims
	if json.Unmarshal(raw, &c) != nil {
		return jwtClaims{}, false
	}
	return c, true
}

// PastedGrant is the grant of a token someone pasted: it ends when the
// token says it does, when it says.
func PastedGrant(token string) Grant {
	g := Grant{Token: token}
	if c, ok := readJWT(token); ok && c.Exp > 0 {
		g.Expiry = time.Unix(c.Exp, 0)
	}
	return g
}
