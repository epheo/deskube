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
	"testing"
	"time"
)

// A sign-in loop of one person cannot fill the door's memory: past the
// bound, their oldest session ends, and says why.
func TestSessionsPerPerson(t *testing.T) {
	st, _ := testStore(t, time.Hour)
	var all []*Session
	for i := 0; i <= maxSessionsPerUser; i++ {
		all = append(all, st.Start("alice", MethodToken, Grant{Token: "t-alice"}))
		time.Sleep(time.Millisecond)
	}
	if all[0].Ended() != Crowded {
		t.Fatalf("the oldest session ended %q; want crowded", all[0].Ended())
	}
	for _, s := range all[1:] {
		if s.Ended() != "" {
			t.Fatalf("a session within the bound ended %q", s.Ended())
		}
	}
	if bob := st.Start("bob", MethodToken, Grant{Token: "t-bob"}); bob.Ended() != "" {
		t.Fatal("another person's session paid for alice's")
	}
}
