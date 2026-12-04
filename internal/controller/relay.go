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
	"cmp"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/epheo/deskube/internal/relay"
)

// dropAll drops every capability: the restricted Pod Security profile's.
const dropAll corev1.Capability = "ALL"

// fillRelay fills the relay's container in place, as fillPodSpec does
// the desktop's. It runs in every desktop pod, browser or not: it is the
// manager's one way to Sunshine.
func fillRelay(c *corev1.Container, image string, base int32, vm bool) {
	c.Image = image
	// Pinned by digest: a restart must not wait on the registry.
	c.ImagePullPolicy = corev1.PullIfNotPresent
	c.Command = []string{relay.Binary, relay.Wait}
	c.Args = nil
	c.Env = []corev1.EnvVar{{Name: "DESKUBE_PORT", Value: strconv.Itoa(int(base))}}
	// It waits, and copies one request at a time. A quota on limits.cpu,
	// and Kata sizing its VM, need limits.
	c.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("5m"), corev1.ResourceMemory: resource.MustParse("16Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("32Mi"),
		},
	}
	if vm {
		// As the bridge's: a VM keeps the memory it touched.
		c.Resources.Requests[corev1.ResourceMemory] = c.Resources.Limits[corev1.ResourceMemory]
	}
	// The restricted Pod Security profile, which project namespaces enforce.
	c.SecurityContext = &corev1.SecurityContext{
		RunAsNonRoot:             ptr.To(true),
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAll}},
		ReadOnlyRootFilesystem:   ptr.To(true),
		// Not the pod's: a sandbox desktop's lets nested namespaces in.
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// hasRelay says the pod runs a relay: one this manager's template made.
func hasRelay(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == relay.Container })
}

func (r *VdiInstanceReconciler) relayImage() string {
	return cmp.Or(r.RelayImage, DefaultDoorImage)
}
