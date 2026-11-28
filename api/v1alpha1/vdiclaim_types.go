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

// VdiClaimSpec asks a pool for one desktop for one person.
type VdiClaimSpec struct {
	// PoolName names the VdiPool, in the claim's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="poolName is immutable"
	PoolName string `json:"poolName"`
	// User is the Kubernetes username the desktop is for. One person
	// holds one desktop per pool: their oldest claim wins.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="user is immutable"
	User string `json:"user"`
	// Running is the person's start and stop. The idle stop of a
	// Personal pool writes false here, never on the desktop.
	// +kubebuilder:default=true
	// +optional
	Running *bool `json:"running,omitempty"`
}

// VdiClaimPhase says where a claim stands with its pool.
type VdiClaimPhase string

// Claim phases.
const (
	// ClaimWaiting has no desktop yet: the pool is full, or does not exist.
	ClaimWaiting VdiClaimPhase = "Waiting"
	// ClaimBound holds the desktop status.desktopName names.
	ClaimBound VdiClaimPhase = "Bound"
	// ClaimRefused gets none: its user already has a claim on the pool.
	ClaimRefused VdiClaimPhase = "Refused"
)

// VdiClaimStatus reports the desktop the claim got, or why it has none.
type VdiClaimStatus struct {
	// +optional
	Phase VdiClaimPhase `json:"phase,omitempty"`
	// DesktopName is the VdiInstance the claim holds. Its status has the
	// address to dial.
	// +optional
	DesktopName string `json:"desktopName,omitempty"`
	// Position is the claim's place in the pool's queue, from 1, while it
	// waits for a seat.
	// +optional
	Position int32 `json:"position,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// LastUsed is where the pool's releaseAfter counts from: when the
	// claim got its desktop, when its user last started or stopped it,
	// or the session last seen on the desktop when it stopped, whichever
	// is latest. While the desktop runs, its own status.lastActive is
	// later still.
	// +optional
	LastUsed *metav1.Time `json:"lastUsed,omitempty"`
	// ObservedGeneration stays empty until the claim's pool has seen it.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.poolName`
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Desktop",type=string,JSONPath=`.status.desktopName`
// +kubebuilder:printcolumn:name="Position",type=integer,JSONPath=`.status.position`
// +kubebuilder:printcolumn:name="Running",type=boolean,JSONPath=`.spec.running`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
// +kubebuilder:printcolumn:name="Last used",type=date,JSONPath=`.status.lastUsed`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="a claim's name labels its desktop: 63 characters at most"

// VdiClaim is a person's request for a desktop of a pool. It lives in
// the cluster only, never in git. Deleting it gives the desktop back:
// the desktop and its home are deleted.
type VdiClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VdiClaimSpec   `json:"spec"`
	Status VdiClaimStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VdiClaimList contains a list of VdiClaim.
type VdiClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VdiClaim `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VdiClaim{}, &VdiClaimList{})
}
