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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authnv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	"k8s.io/client-go/rest"

	"golang.org/x/time/rate"
)

// ErrRejected is a token the cluster does not accept.
var ErrRejected = errors.New("the cluster does not accept this token")

// ErrThrottled is a review refused by the door's own budget.
var ErrThrottled = errors.New("too many sign-ins at once: try again in a moment")

// SelfSubjectReviews asks the cluster who a token is, with the token
// itself: every signed-in user may create a SelfSubjectReview, so the
// door's own account needs no right for it, and a token the cluster
// refuses answers 401.
type SelfSubjectReviews struct {
	// base is the apiserver's address and CA, none of the door's
	// credentials.
	base *rest.Config
	// limit bounds the reviews sign-in attempts cost the apiserver: the
	// sign-in routes answer before anyone is known.
	limit *rate.Limiter
}

// NewSelfSubjectReviews reviews at most perSecond tokens a second, burst
// at once, at the apiserver cfg names. Each caller gets its own budget:
// sign-ins nobody vouches for yet cannot starve renewals.
func NewSelfSubjectReviews(cfg *rest.Config, perSecond float64, burst int) *SelfSubjectReviews {
	return &SelfSubjectReviews{base: rest.AnonymousClientConfig(cfg), limit: rate.NewLimiter(rate.Limit(perSecond), burst)}
}

// Review returns the username the cluster gives token.
func (s *SelfSubjectReviews) Review(ctx context.Context, token string) (string, error) {
	if token == "" {
		return "", ErrRejected
	}
	if !s.limit.Allow() {
		return "", ErrThrottled
	}
	cfg := rest.CopyConfig(s.base)
	cfg.BearerToken = token
	c, err := authnv1client.NewForConfig(cfg)
	if err != nil {
		return "", err
	}
	res, err := c.SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	switch {
	case apierrors.IsUnauthorized(err):
		return "", ErrRejected
	case err != nil:
		return "", fmt.Errorf("self subject review: %w", err)
	case res.Status.UserInfo.Username == "":
		return "", ErrRejected
	}
	return res.Status.UserInfo.Username, nil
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
