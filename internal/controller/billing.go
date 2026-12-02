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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// scheduledAt is when pod was bound to a node, which holds its requests
// from then: status.runningSince, what billing counts as running. Nil
// for no pod, or one no node holds yet.
func scheduledAt(pod *corev1.Pod) *metav1.Time {
	if pod == nil || pod.Spec.NodeName == "" {
		return nil
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			at := c.LastTransitionTime
			return &at
		}
	}
	// Bound by hand, or by a scheduler that wrote no condition.
	if pod.Status.StartTime != nil {
		at := *pod.Status.StartTime
		return &at
	}
	return nil
}

// homeSize is the home claim's size as bound, else as asked: storage
// may round a request up.
func homeSize(pvc *corev1.PersistentVolumeClaim) *resource.Quantity {
	if q, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok {
		return &q
	}
	if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		return &q
	}
	return nil
}
