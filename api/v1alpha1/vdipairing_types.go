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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VdiPairingSpec carries the PIN Moonlight shows, so nobody types it
// inside the desktop.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a pairing request is immutable: create another"
type VdiPairingSpec struct {
	// DesktopName names the VdiInstance, in the request's namespace.
	// +kubebuilder:validation:MinLength=1
	DesktopName string `json:"desktopName"`
	// User is the requester's own username, and must be the desktop's
	// spec.owner, unless Admin.
	// +kubebuilder:validation:MinLength=1
	User string `json:"user"`
	// Admin pairs a desktop with no owner: its requester needs create on
	// VdiInstances in the namespace and update on this one. A desktop
	// with an owner refuses it: a client paired there takes it over.
	// +optional
	Admin bool `json:"admin,omitempty"`
	// +kubebuilder:validation:Pattern=`^[0-9]{4}$`
	PIN string `json:"pin"`
	// ClientName labels the paired client in Sunshine.
	// +kubebuilder:default=moonlight
	// +optional
	ClientName string `json:"clientName,omitempty"`
}

// VdiPairingStatus is the request's outcome. The desktop's
// status.pairing keeps it once the request is deleted.
type VdiPairingStatus struct {
	// +optional
	Phase PairingPhase `json:"phase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=".spec.desktopName"
// +kubebuilder:printcolumn:name="Desktop",type=string,JSONPath=`.spec.desktopName`
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Admin",type=boolean,JSONPath=`.spec.admin`,priority=1
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// VdiPairing is a desktop owner's request to pair the Moonlight client
// waiting for its PIN, or an admin's on a desktop with no owner. Only
// its requester creates it, and only admins read it: whoever reads a
// pending PIN may pair a client of their own.
// The operator deletes it once Paired or Failed.
type VdiPairing struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   VdiPairingSpec   `json:"spec"`
	Status VdiPairingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VdiPairingList contains a list of VdiPairing.
type VdiPairingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VdiPairing `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VdiPairing{}, &VdiPairingList{})
}
