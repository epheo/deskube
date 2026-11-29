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

package web

import (
	"net/http"
	"strings"
	"testing"
)

// The return a sign-in lands on stays on the door, whatever a link puts
// in it.
func TestReturnStaysOnTheDoor(t *testing.T) {
	r := newRig(t)
	for _, ret := range []string{
		"%2F%09%2Fevil.example", "%2F%09%5Cevil.example", "%2F%5Cevil.example", "https:%2F%2Fevil.example",
		"%2F%0A%2Fevil.example",
	} {
		_, body := r.do(t, http.MethodGet, "/signin?return="+ret, "", nil)
		if !strings.Contains(body, `name="return" value="/"`) {
			t.Errorf("return=%s leads elsewhere: %s", ret, body)
		}
	}
}
