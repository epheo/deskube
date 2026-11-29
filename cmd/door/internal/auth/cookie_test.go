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
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An ID token heavy with groups passes 4096 bytes; a browser drops a
// cookie that size, and the sign-in loops. The cookie holds no token.
func TestCookieHoldsNoToken(t *testing.T) {
	st, keys := testStore(t, time.Hour)
	token := "t-" + strings.Repeat("g", 8000)
	s := st.Start("alice", MethodOIDC, Grant{Token: token})
	rec := httptest.NewRecorder()
	st.SetCookie(rec, s)
	c := rec.Result().Cookies()[0]
	if len(c.Value) > 256 {
		t.Fatalf("the cookie is %d bytes: it carries the token", len(c.Value))
	}
	plain, ok := keys.open(sessionPurpose, c.Value)
	if !ok || strings.Contains(string(plain), "ggg") {
		t.Fatal("the cookie seals the token")
	}
	if got, _ := st.FromRequest(withCookie(rec)); got != s {
		t.Fatal("the cookie opens no session")
	}
}
