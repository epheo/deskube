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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// An image declares the VdiClass fields it needs true. Its session
// checks them at start and, one unmet, stops with this prefix in its
// termination message. The manager never reads the image itself: that
// takes pull secrets and a way out to the registry.
const (
	unmetNeedsPrefix      = "unmet-needs:"
	reasonImageNeedsUnmet = "ImageNeedsUnmet"
)

// imageNeeds are the fields an image may need. Any program in the
// desktop can write the termination message: other names are dropped.
var imageNeeds = []string{"nestedSandboxes"}

// unmetNeeds reads the needs the desktop container's latest stop
// reported, nil when it reported none.
func unmetNeeds(pod *corev1.Pod) []string {
	if pod == nil {
		return nil
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != containerName {
			continue
		}
		stop := cs.State.Terminated
		if stop == nil {
			stop = cs.LastTerminationState.Terminated
		}
		if stop == nil {
			return nil
		}
		line, _, _ := strings.Cut(stop.Message, "\n")
		names, ok := strings.CutPrefix(line, unmetNeedsPrefix)
		if !ok {
			return nil
		}
		var needs []string
		for name := range strings.SplitSeq(names, ",") {
			name = strings.TrimSpace(name)
			if slices.Contains(imageNeeds, name) && !slices.Contains(needs, name) {
				needs = append(needs, name)
			}
		}
		return needs
	}
	return nil
}

// reportNeeds returns PodReady's reason and message.
func reportNeeds(vdi *vdiv1alpha1.VdiInstance, pod *corev1.Pod, podReady bool) (reason, message string) {
	vdi.Status.UnmetNeeds = nil
	// A ready pod met them, whatever its last stop said.
	if !podReady {
		vdi.Status.UnmetNeeds = unmetNeeds(pod)
	}
	if len(vdi.Status.UnmetNeeds) > 0 {
		return reasonImageNeedsUnmet, unmetNeedsMessage(vdi.Status.UnmetNeeds, pooledBy(vdi) != "")
	}
	return podState(pod)
}

// The door shows it to the desktop's person, who may set none of these:
// the owner fields policy refuses them, and the pool fields policy
// refuses them on a pool's desktop, which takes them from its class.
func unmetNeedsMessage(needs []string, pooled bool) string {
	what, where := "it", "the desktop or its class"
	if len(needs) > 1 {
		what = "each"
	}
	if pooled {
		where = "its class"
	}
	return "the image needs " + strings.Join(needs, ", ") + ": an admin sets " + what + " true on " + where
}
