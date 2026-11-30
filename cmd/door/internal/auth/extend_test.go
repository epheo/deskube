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
	"errors"
	"strings"
	"testing"
	"time"
)

// A sign-in that lands while a renewal of the grant before it is in
// flight keeps its own grant: the renewal's answer, good or bad, is for
// a grant the session no longer holds.
func TestRenewalInFlightKeepsAFreshSignIn(t *testing.T) {
	for name, answer := range map[string]func() (Grant, error){
		"renewed": func() (Grant, error) {
			return Grant{Token: "t-renewed", Refresh: "r-renewed", Expiry: time.Now().Add(time.Hour)}, nil
		},
		"refused": func() (Grant, error) { return Grant{}, ErrGrantEnded },
		"failed":  func() (Grant, error) { return Grant{Refresh: "r-rotated"}, errors.New("no id_token") },
	} {
		t.Run(name, func(t *testing.T) {
			keys, _ := NewKeys([]byte(strings.Repeat("k", 32)))
			st := NewStore(keys, &blip{}, time.Hour)
			inFlight, release := make(chan struct{}), make(chan struct{})
			renew := func(context.Context, string) (Grant, error) {
				close(inFlight)
				<-release
				return answer()
			}
			s := st.Start("alice", MethodOIDC, Grant{Token: "t-old", Refresh: "r-old", Renew: renew, Expiry: time.Now()})
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = s.Token(context.Background())
			}()
			<-inFlight
			if !st.Extend(s, MethodOIDC, Grant{Token: "t-fresh", Refresh: "r-fresh", Renew: renew,
				Expiry: time.Now().Add(time.Hour)}) {
				t.Fatal("Extend refused")
			}
			close(release)
			<-done
			s.mu.Lock()
			g := s.grant
			s.mu.Unlock()
			if s.Ended() != "" || g.Token != "t-fresh" || g.Refresh != "r-fresh" {
				t.Fatalf("ended %q, token %q, refresh %q: the fresh sign-in was overwritten", s.Ended(), g.Token, g.Refresh)
			}
		})
	}
}
