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
	"net"
	"strings"
	"testing"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/browsertest"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// The door's own forms post from a real browser: sign in with a pasted
// token, stop a desktop, sign out. Under Referrer-Policy no-referrer each
// was refused, its Origin null.
func TestBrowserFormsPost(t *testing.T) {
	r := newRig(t)
	r.desks.view.Rows = []desks.Row{{
		Namespace: "ns", Name: "design-alice", UID: "du", Pool: "design", Stop: true,
		Assignment: vdiv1alpha1.AssignmentPersonal, State: desks.State{Label: "Ready", Tone: desks.ToneOK},
		Claim: &desks.Claim{Name: "design-x", UID: "cu", Phase: vdiv1alpha1.ClaimBound, Running: true},
	}}
	// localhost, not 127.0.0.1: a browser keeps Secure cookies there
	// over plain HTTP.
	_, port, err := net.SplitHostPort(strings.TrimPrefix(r.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	door := "http://localhost:" + port
	c := browsertest.Start(t)
	c.Call(t, "Page.navigate", map[string]any{"url": door + "/signin"}, nil)
	c.Until(t, "Paste a token")
	c.Eval(t, `document.getElementById('token').value = 't-alice';
		document.querySelector('form.paste button').click(); 'sent'`)
	c.Until(t, "Your desktops")

	c.Eval(t, `document.querySelector('form[action="/desktops/stop"] button').click(); 'sent'`)
	c.Until(t, "Stop requested")
	if len(r.desks.running) != 1 || r.desks.running[0] != "alice design-x stop" {
		t.Fatalf("the stop reached the door as %v", r.desks.running)
	}

	c.Eval(t, `document.querySelector('form[action="/signout"] button').click(); 'sent'`)
	c.Until(t, "You signed out.")
	if got := c.Eval(t, "location.pathname"); got != "/signin" {
		t.Fatalf("signed out to %s", got)
	}
}
