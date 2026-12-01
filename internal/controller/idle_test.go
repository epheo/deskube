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

package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

func TestIdleStopAt(t *testing.T) {
	active := time.Date(2026, 12, 1, 10, 37, 12, 900_000_000, time.UTC)
	minute := &metav1.Duration{Duration: time.Minute}
	desk := func(session string, last *time.Time) *vdiv1alpha1.VdiInstance {
		v := &vdiv1alpha1.VdiInstance{}
		v.Status.SessionState = session
		if last != nil {
			v.Status.LastActive = &metav1.Time{Time: *last}
		}
		return v
	}
	for name, c := range map[string]struct {
		v        *vdiv1alpha1.VdiInstance
		timeout  *metav1.Duration
		counting bool
		at       time.Time
	}{
		"free, whole seconds of lastActive plus the timeout": {
			v: desk(sessionFree, &active), timeout: minute, counting: true,
			at: time.Date(2026, 12, 1, 10, 38, 12, 0, time.UTC),
		},
		"a timeout under a second": {
			v: desk(sessionFree, &active), timeout: &metav1.Duration{Duration: 200 * time.Millisecond}, counting: true,
			at: time.Date(2026, 12, 1, 10, 37, 13, 0, time.UTC),
		},
		"a session holds it":         {v: desk(sessionBusy, &active), timeout: minute},
		"Sunshine said nothing":      {v: desk("", &active), timeout: minute},
		"no lastActive yet":          {v: desk(sessionFree, nil), timeout: minute},
		"no timeout":                 {v: desk(sessionFree, &active)},
		"zero turns the class's off": {v: desk(sessionFree, &active), timeout: &metav1.Duration{}},
		"a negative timeout":         {v: desk(sessionFree, &active), timeout: &metav1.Duration{Duration: -time.Minute}},
	} {
		at, counting := idleStopAt(c.v, c.timeout)
		if counting != c.counting || !at.Equal(c.at) {
			t.Errorf("%s: %v %v; want %v %v", name, at, counting, c.at, c.counting)
		}
	}
}

// trackIdle shows the very time it stops at: a pass before stopAt
// leaves the desktop running, a pass at stopAt stops it.
func TestTrackIdleStopsAtStopAt(t *testing.T) {
	r := &VdiInstanceReconciler{}
	ctx := context.Background()
	timeout := &metav1.Duration{Duration: time.Hour}
	desk := func(session string, last time.Time) *vdiv1alpha1.VdiInstance {
		v := &vdiv1alpha1.VdiInstance{}
		v.Status.SessionState, v.Status.LastActive = session, &metav1.Time{Time: last}
		return v
	}
	now := time.Now()

	// stopAt two seconds past the current one: no second boundary the
	// pass may cross reaches it.
	ahead := now.Truncate(time.Second).Add(2 * time.Second).Add(-timeout.Duration)
	v := desk(sessionFree, ahead)
	left, stopped, err := r.trackIdle(ctx, v, nil, timeout, true, true)
	if err != nil || stopped || left <= 0 || left > 2*time.Second {
		t.Fatalf("before stopAt: left %v, stopped %v, %v", left, stopped, err)
	}
	if want, _ := idleStopAt(v, timeout); v.Status.StopAt == nil || !v.Status.StopAt.Time.Equal(want) {
		t.Fatalf("stopAt %v; want %v", v.Status.StopAt, want)
	}
	if v.Status.IdleStopped != nil {
		t.Fatal("stopped before stopAt")
	}

	// stopAt the current second: the pass stops it, and stopAt goes.
	v = desk(sessionFree, now.Truncate(time.Second).Add(-timeout.Duration))
	_, stopped, err = r.trackIdle(ctx, v, nil, timeout, true, true)
	if err != nil || !stopped || v.Status.IdleStopped == nil || v.Status.StopAt != nil {
		t.Fatalf("at stopAt: stopped %v, idleStopped %v, stopAt %v, %v", stopped, v.Status.IdleStopped, v.Status.StopAt, err)
	}

	for name, c := range map[string]struct {
		v              *vdiv1alpha1.VdiInstance
		running, ready bool
	}{
		"a session":   {v: desk(sessionBusy, now.Add(-2*time.Hour)), running: true, ready: true},
		"not Ready":   {v: desk(sessionFree, now.Add(-2*time.Hour)), running: true},
		"not running": {v: desk(sessionFree, now.Add(-2*time.Hour)), ready: true},
	} {
		c.v.Status.StopAt = &metav1.Time{Time: now}
		_, stopped, err := r.trackIdle(ctx, c.v, nil, timeout, c.running, c.ready)
		if err != nil || stopped || c.v.Status.StopAt != nil || c.v.Status.IdleStopped != nil {
			t.Errorf("%s: stopped %v, stopAt %v, idleStopped %v, %v",
				name, stopped, c.v.Status.StopAt, c.v.Status.IdleStopped, err)
		}
	}

	// A pool's warm desktop: nobody sits idle at it.
	warm := desk(sessionFree, now.Add(-2*time.Hour))
	warm.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: vdiv1alpha1.GroupVersion.String(), Kind: "VdiPool", Name: "lab", UID: "p", Controller: ptr.To(true),
	}}
	if _, stopped, err := r.trackIdle(ctx, warm, nil, timeout, true, true); err != nil || stopped || warm.Status.StopAt != nil {
		t.Errorf("a warm desktop: stopped %v, stopAt %v, %v", stopped, warm.Status.StopAt, err)
	}
}
