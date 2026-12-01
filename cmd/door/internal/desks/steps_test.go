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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

func TestOrdinal(t *testing.T) {
	for n, want := range map[int32]string{
		1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th", 21: "21st", 22: "22nd", 111: "111th",
	} {
		if got := Ordinal(n); got != want {
			t.Errorf("Ordinal(%d) = %s; want %s", n, got, want)
		}
	}
}

// A start's steps say what the claim's and the desktop's status say,
// timed only by what they date.
func TestStepsAsStatusSaysThem(t *testing.T) {
	at := func(m int) metav1.Time { return metav1.NewTime(time.Date(2026, 12, 1, 10, m, 0, 0, time.UTC)) }
	claim := &vdiv1alpha1.VdiClaim{}
	claim.Name, claim.Generation, claim.CreationTimestamp = "design-x", 1, at(0)
	claim.Spec.PoolName = "design"

	// In line: the seat is the step now, since the claim was made.
	claim.Status = vdiv1alpha1.VdiClaimStatus{Phase: vdiv1alpha1.ClaimWaiting, Position: 2}
	steps := stepsOf(nil, claim, true, true)
	if len(steps) != 4 || steps[0].State != StepNow || steps[0].Note != "2nd in line" ||
		!steps[0].Since.Equal(at(0).Time) || steps[1].State != StepTodo {
		t.Fatalf("in line: %+v", steps)
	}

	// Seated, its pod starting: the seat took until lastUsed.
	used := at(1)
	claim.Status = vdiv1alpha1.VdiClaimStatus{
		Phase: vdiv1alpha1.ClaimBound, DesktopName: "design-alice", ObservedGeneration: 1, LastUsed: &used,
	}
	v := &vdiv1alpha1.VdiInstance{}
	v.Namespace, v.Name = "ns", "design-alice"
	v.Status.Phase = vdiv1alpha1.PhaseStarting
	v.Status.Conditions = []metav1.Condition{{Type: "PodReady", Status: metav1.ConditionFalse, Reason: "ContainerCreating",
		LastTransitionTime: at(0)}}
	steps = stepsOf(v, claim, true, true)
	if steps[0].State != StepDone || !steps[0].Until.Equal(used.Time) ||
		steps[1].State != StepNow || steps[1].Note != "Starting" || !steps[1].Since.Equal(used.Time) {
		t.Fatalf("starting: %+v", steps)
	}

	// Ready: each step done, the last two dated by the conditions.
	v.Status.Phase = vdiv1alpha1.PhaseReady
	v.Status.Conditions = []metav1.Condition{
		{Type: "PodReady", Status: metav1.ConditionTrue, LastTransitionTime: at(2)},
		{Type: "Ready", Status: metav1.ConditionTrue, LastTransitionTime: at(3)},
	}
	steps = stepsOf(v, claim, true, true)
	if steps[1].State != StepDone || !steps[1].Until.Equal(at(2).Time) ||
		steps[2].State != StepDone || !steps[2].Since.Equal(at(2).Time) || !steps[2].Until.Equal(at(3).Time) ||
		steps[3].State != StepTodo {
		t.Fatalf("ready: %+v", steps)
	}

	// Started again: lastUsed dates that start, not the seat, until the
	// pool saw the new generation.
	claim.Generation = 3
	steps = stepsOf(v, claim, true, true)
	if !steps[0].Since.IsZero() || !steps[0].Until.IsZero() || !steps[1].Since.IsZero() {
		t.Fatalf("a claim started again, its pass not seen: %+v", steps)
	}

	// A pod ready before this start is a former one's: no time.
	claim.Status.ObservedGeneration = 3
	later := at(30)
	claim.Status.LastUsed = &later
	steps = stepsOf(v, claim, true, true)
	if !steps[1].Since.IsZero() || !steps[1].Until.IsZero() {
		t.Fatalf("a former pod's ready time: %+v", steps)
	}

	// A declared desktop started by a claim made for it.
	mine := &vdiv1alpha1.VdiClaim{}
	mine.Generation, mine.CreationTimestamp, mine.Spec.Running = 1, at(5), ptr.To(true)
	v.Status.Phase = vdiv1alpha1.PhaseProvisioning
	v.Status.Conditions = nil
	steps = stepsOf(v, mine, false, true)
	if len(steps) != 3 || steps[0].State != StepNow || !steps[0].Since.Equal(at(5).Time) {
		t.Fatalf("declared: %+v", steps)
	}
}

func TestProblemIsTheDesktopsOwnWords(t *testing.T) {
	v := &vdiv1alpha1.VdiInstance{}
	v.Namespace, v.Name = "lab", "alex-lab"
	v.Status.Phase = vdiv1alpha1.PhaseFailed
	v.Status.Conditions = []metav1.Condition{
		{Type: "NetworkReady", Status: metav1.ConditionFalse, Reason: "Address", Message: "no address yet"},
		{Type: "PodReady", Status: metav1.ConditionFalse, Reason: "ImageNeedsUnmet",
			Message: "the image needs nestedSandboxes: an admin sets it true on the desktop or its class"},
	}
	want := "Desktop lab/alex-lab, ImageNeedsUnmet: the image needs nestedSandboxes: an admin sets it true on the desktop or its class"
	if got := problemOf(v); got != want {
		t.Errorf("problemOf = %q; want %q", got, want)
	}
	steps := stepsOf(v, nil, false, true)
	if steps[0].State != StepFailed {
		t.Errorf("a failed desktop's start: %+v", steps)
	}
}
