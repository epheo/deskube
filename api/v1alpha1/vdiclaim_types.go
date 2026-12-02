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

// VdiClaimSpec asks for one desktop for one person: a desktop of a
// pool, or the start and stop of one declared for them.
// +kubebuilder:validation:XValidation:rule="has(self.poolName) != has(self.desktopName)",message="a claim names one of poolName and desktopName"
// +kubebuilder:validation:XValidation:rule="has(self.poolName) == has(oldSelf.poolName)",message="a claim cannot move between a pool and a desktop"
type VdiClaimSpec struct {
	// PoolName names the VdiPool, in the claim's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="poolName is immutable"
	// +optional
	PoolName string `json:"poolName,omitempty"`
	// DesktopName names a VdiInstance no pool controls, in the claim's
	// namespace. Only its owner's claim counts: the desktop then runs
	// while both its spec.running and the claim's say so. It is never
	// released.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="desktopName is immutable"
	// +optional
	DesktopName string `json:"desktopName,omitempty"`
	// User is the Kubernetes username the desktop is for. One person
	// holds one desktop per pool, and one claim per desktop: their
	// oldest claim wins. On a desktop it must be its spec.owner.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="user is immutable"
	User string `json:"user"`
	// Running is the person's start and stop. The idle stop writes false
	// here, never on the desktop, except on a Shared pool, whose desktop
	// it gives back.
	// +kubebuilder:default=true
	// +optional
	Running *bool `json:"running,omitempty"`
}

// VdiClaimPhase says where a claim stands with its pool.
type VdiClaimPhase string

// Claim phases.
const (
	// ClaimWaiting has no desktop yet: the pool is full, or the pool or
	// the desktop does not exist.
	ClaimWaiting VdiClaimPhase = "Waiting"
	// ClaimBound holds the desktop status.desktopName names.
	ClaimBound VdiClaimPhase = "Bound"
	// ClaimRefused gets none: its user already has a claim on the pool
	// or the desktop, or the desktop is not theirs to claim.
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
	// Reason is why the claim waits, or why its desktop does not start,
	// in one word: QuotaExceeded when the namespace's quota has no room,
	// QuotaUnmet when it asks what the desktop's pod leaves unset.
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// LastUsed is where the pool's releaseAfter counts from: when the
	// claim got its desktop, or when it was last started or stopped,
	// whichever is later. While the desktop runs, its last session and
	// the time it last got Ready count when later still.
	// +optional
	LastUsed *metav1.Time `json:"lastUsed,omitempty"`
	// ReleaseAt is when the pool deletes the claim, its desktop and its
	// home: lastUsed, or the desktop's last session or return to Ready
	// when later, plus the pool's releaseAfter. Absent while nothing
	// would: no releaseAfter, a Shared pool, a session, or a desktop
	// wanted running and not Ready. Past, it waits on Sunshine to say
	// the desktop is free.
	// +optional
	ReleaseAt *metav1.Time `json:"releaseAt,omitempty"`
	// ObservedGeneration stays empty until the claim's pool, or its
	// desktop, has seen it.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=".spec.desktopName"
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

// VdiClaim is a person's request for a desktop of a pool, or their start
// and stop of a desktop declared for them. It lives in the cluster only,
// never in git. Deleting a pool's claim gives the desktop back: the
// desktop and its home are deleted. Deleting a desktop's claim leaves
// the desktop as it was: stopped, it stays stopped.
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
