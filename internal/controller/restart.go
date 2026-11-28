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

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// annotationRestart asks for a restart, a new value per request.
// Never removed by the operator: a GitOps tool would put it back.
const annotationRestart = "vdi.desku.be/restart"

// stampRestart carries a new restart request into the pod template,
// and says whether there was one. Recreate then ends the old pod before
// the new one starts; a pod deleted by hand is replaced at once, and
// both write the home while the old one terminates.
// A request removed keeps the last stamp: removing it restarts nothing.
func stampRestart(vdi *vdiv1alpha1.VdiInstance, template *corev1.PodTemplateSpec) bool {
	value := vdi.Annotations[annotationRestart]
	if value == "" || template.Annotations[annotationRestart] == value {
		return false
	}
	if template.Annotations == nil {
		template.Annotations = map[string]string{}
	}
	template.Annotations[annotationRestart] = value
	return true
}
