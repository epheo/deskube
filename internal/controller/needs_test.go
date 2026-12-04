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
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

func TestUnmetNeeds(t *testing.T) {
	stopped := func(message string) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: message}}
	}
	pod := func(statuses ...corev1.ContainerStatus) *corev1.Pod {
		return &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: statuses}}
	}
	last := func(name, message string) corev1.ContainerStatus {
		return corev1.ContainerStatus{
			Name:                 name,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: stopped(message),
		}
	}
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
		want []string
	}{
		{"no pod", nil, nil},
		{"never stopped", pod(corev1.ContainerStatus{Name: containerName}), nil},
		{"the session's line", pod(last(containerName, "unmet-needs: nestedSandboxes\n")), []string{"nestedSandboxes"}},
		{"no space", pod(last(containerName, "unmet-needs:nestedSandboxes")), []string{"nestedSandboxes"}},
		{"stopped now", pod(corev1.ContainerStatus{
			Name: containerName, State: stopped("unmet-needs: nestedSandboxes"),
			LastTerminationState: stopped("something else"),
		}), []string{"nestedSandboxes"}},
		{"the latest stop said something else", pod(corev1.ContainerStatus{
			Name: containerName, State: stopped("something else"),
			LastTerminationState: stopped("unmet-needs: nestedSandboxes"),
		}), nil},
		{"unknown names dropped", pod(last(containerName, "unmet-needs: hostNetwork, nestedSandboxes,privileged")), []string{"nestedSandboxes"}},
		{"only unknown names", pod(last(containerName, "unmet-needs: hostNetwork")), nil},
		{"each once", pod(last(containerName, "unmet-needs: nestedSandboxes,nestedSandboxes")), []string{"nestedSandboxes"}},
		{"names as written", pod(last(containerName, "unmet-needs: NestedSandboxes,nested_sandboxes")), nil},
		{"the first line alone", pod(last(containerName, "unmet-needs: hostNetwork\nnestedSandboxes")), nil},
		{"not at the start", pod(last(containerName, "error: unmet-needs: nestedSandboxes")), nil},
		{"another container's stop", pod(
			corev1.ContainerStatus{Name: containerName},
			last(bridgeName, "unmet-needs: nestedSandboxes"),
		), nil},
		{"after another container", pod(
			corev1.ContainerStatus{Name: bridgeName},
			last(containerName, "unmet-needs: nestedSandboxes"),
		), []string{"nestedSandboxes"}},
	} {
		if got := unmetNeeds(tc.pod); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A need is a field set true on a desktop or its class: one name for both.
func TestImageNeedsAreSpecFields(t *testing.T) {
	boolFields := func(spec any) []string {
		var names []string
		typ := reflect.TypeOf(spec)
		for i := range typ.NumField() {
			f := typ.Field(i)
			if f.Type == reflect.TypeFor[*bool]() {
				name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				names = append(names, name)
			}
		}
		return names
	}
	class, instance := boolFields(vdiv1alpha1.VdiClassSpec{}), boolFields(vdiv1alpha1.VdiInstanceSpec{})
	for _, need := range imageNeeds {
		if !slices.Contains(class, need) || !slices.Contains(instance, need) {
			t.Errorf("%s is not a *bool field of both VdiClassSpec %v and VdiInstanceSpec %v", need, class, instance)
		}
	}
}

// The door shows the message to the desktop's person: it names who acts,
// and where, as the policies allow.
func TestUnmetNeedsMessage(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
		Name: containerName,
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 1, Message: "unmet-needs: nestedSandboxes",
		}},
	}}}}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{"a desktop", nil, "the image needs nestedSandboxes: an admin sets it true on the desktop or its class"},
		{"a pool's desktop", map[string]string{labelPool: "lab"}, "the image needs nestedSandboxes: an admin sets it true on its class"},
	} {
		vdi := &vdiv1alpha1.VdiInstance{}
		vdi.Labels = tc.labels
		if reason, got := reportNeeds(vdi, pod, false); reason != reasonImageNeedsUnmet || got != tc.want {
			t.Errorf("%s: %s %q", tc.name, reason, got)
		}
	}
	if got := unmetNeedsMessage([]string{"a", "b"}, false); got != "the image needs a, b: an admin sets each true on the desktop or its class" {
		t.Errorf("two: %q", got)
	}
}

// The termination message is the file the session writes, never the
// log's tail. The path stays the API server's default, where it writes.
func TestDesktopReadsItsTerminationFile(t *testing.T) {
	vdi := &vdiv1alpha1.VdiInstance{}
	vdi.Name = "t"
	pod := &corev1.PodSpec{}
	fillPodSpec(vdi, &vdiv1alpha1.VdiClassSpec{Image: "i"}, pod, nil, nil, DefaultBridgeImage, DefaultDoorImage, desktopUID)
	c := pod.Containers[0]
	if c.Name != containerName || c.TerminationMessagePolicy != corev1.TerminationMessageReadFile || c.TerminationMessagePath != "" {
		t.Errorf("%s: policy %q, path %q", c.Name, c.TerminationMessagePolicy, c.TerminationMessagePath)
	}
}
