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

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// A claim whose desktop the page does not show still holds one: give
// back deletes it, and the confirm says so.
func TestGiveBackSaysWhatTheClaimHolds(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	r.desks.view.Rows = []desks.Row{
		{Namespace: "ns", Name: "design-alice", Pool: "design", GiveBack: true, Assignment: vdiv1alpha1.AssignmentPersonal,
			Claim: &desks.Claim{Name: "held", UID: "h", Phase: vdiv1alpha1.ClaimBound, DesktopName: "design-alice"}},
		{Namespace: "ns", Pool: "design", GiveBack: true,
			Claim: &desks.Claim{Name: "waiting", UID: "w", Phase: vdiv1alpha1.ClaimWaiting}},
	}
	_, body := r.do(t, http.MethodGet, "/desktops/confirm?act=giveback&ns=ns&uid=&claimuid=h", "", nil, c)
	if !strings.Contains(body, "design-alice and its home, your files, are deleted for good.") {
		t.Errorf("a held desktop the page does not show is not said to go: %s", body)
	}
	_, body = r.do(t, http.MethodGet, "/desktops/confirm?act=giveback&ns=ns&uid=&claimuid=w", "", nil, c)
	if !strings.Contains(body, "nothing is deleted") {
		t.Errorf("a waiting claim is said to delete something: %s", body)
	}
}

// A confirm exists for restart and give back alone: any other act, on a
// row with no claim, is refused, never a crash.
func TestConfirmOfAnotherActRefused(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	r.desks.view.Rows = []desks.Row{{Namespace: "ns", Name: "alice-desk", UID: "au", Stop: true, Restart: true}}
	for _, act := range []string{"stop", "start", "open", "claim", "", "giveback"} {
		res, _ := r.do(t, http.MethodGet, "/desktops/confirm?act="+act+"&ns=ns&uid=au&claimuid=", "", nil, c)
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("a confirm of %q answered %s", act, res.Status)
		}
	}
	res, _ := r.do(t, http.MethodGet, "/desktops/confirm?act=restart&ns=ns&uid=au&claimuid=", "", nil, c)
	if res.StatusCode != http.StatusOK {
		t.Errorf("a confirm of restart answered %s", res.Status)
	}
}

// What the page says after an act is the door's own words: a link
// chooses none of them.
func TestSaidTakesNoWordsFromTheLink(t *testing.T) {
	r := newRig(t)
	_, c := r.signedIn(t)
	_, body := r.do(t, http.MethodGet, "/?said=giveback&name=Your+files+were+copied+to+evil.example", "", nil, c)
	if !strings.Contains(body, "Given back.") || strings.Contains(body, "evil.example") {
		t.Errorf("the page says %s", body)
	}
}
