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
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PoolAssignment says how long a person keeps a desktop of the pool.
// +kubebuilder:validation:Enum=Personal;Shared
type PoolAssignment string

// Assignments.
const (
	// AssignmentPersonal keeps the desktop and its home with the person
	// until they delete their claim.
	AssignmentPersonal PoolAssignment = "Personal"
	// AssignmentShared hands out any free desktop, and deletes it with
	// its home when the person leaves or sits idle.
	AssignmentShared PoolAssignment = "Shared"
)

// VdiPoolSpec is what git holds of a pool: never its desktops.
// +kubebuilder:validation:XValidation:rule="!has(self.warm) || self.warm <= self.seats",message="warm cannot exceed seats"
// +kubebuilder:validation:XValidation:rule="!has(self.releaseAfter) || !has(self.assignment) || self.assignment == 'Personal'",message="releaseAfter needs assignment Personal"
type VdiPoolSpec struct {
	// ClassName names the VdiClass of the pool's desktops. While the
	// class does not exist the pool makes no desktop.
	// +kubebuilder:validation:MinLength=1
	ClassName string `json:"className"`
	// Seats is how many desktops the pool may hold, stopped and warm
	// ones included. Lowered below what is held, nobody loses a desktop
	// and nothing new is bound until the pool is under its seats.
	// +kubebuilder:validation:Minimum=1
	Seats int32 `json:"seats"`
	// Warm is how many running desktops the pool keeps ahead of claims,
	// within its seats.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	// +optional
	Warm int32 `json:"warm,omitempty"`
	// +kubebuilder:default=Personal
	// +optional
	Assignment PoolAssignment `json:"assignment,omitempty"`
	// Subjects may claim a desktop of this pool. The operator binds them,
	// in the namespace, to use on this pool and to the claim verbs.
	// Empty, the operator binds nobody: grant both elsewhere.
	// +kubebuilder:validation:items:XValidation:rule="self.kind == 'User' || self.kind == 'Group'",message="a subject is a User or a Group"
	// +optional
	// +listType=atomic
	Subjects []rbacv1.Subject `json:"subjects,omitempty"`
	// IdleTimeout goes to the pool's desktops, over the class's. A
	// Personal desktop that sat idle is stopped on its claim, a Shared
	// one is given back.
	// +optional
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`
	// ReleaseAfter deletes a Personal claim, its desktop and its home
	// once the desktop saw no session for this long. A desktop nobody
	// used yet counts from when the claim got it, a stopped one from
	// when it was stopped. The clock does not run while the claim wants
	// the desktop running and it is not Ready: nobody loses a home for
	// a desktop they could not use, and the seat stays held. It starts
	// again when the desktop gets Ready, or when the claim is stopped.
	// Unset or 0s never does.
	// +optional
	ReleaseAfter *metav1.Duration `json:"releaseAfter,omitempty"`
	// Closed gives no desktop to a claim that holds none: it waits. The
	// claims that hold one keep it. A closed pool keeps no warm desktop.
	// Emptying a pool for good starts here: whoever is entitled
	// elsewhere could claim again while its claims are deleted.
	// +optional
	Closed bool `json:"closed,omitempty"`
}

// VdiPoolStatus counts the pool's seats. Held, warm and free add up to
// spec.seats, less the desktops being deleted, unless seats were
// lowered below what is held.
// Every count is defaulted: a status patch leaves out one that stays 0.
type VdiPoolStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Held is the desktops a claim holds, stopped ones included. While
	// it is above 0, config/policy refuses to delete the pool.
	// +kubebuilder:default=0
	// +optional
	Held int32 `json:"held"`
	// InSession is the desktops a client streams from.
	// +kubebuilder:default=0
	// +optional
	InSession int32 `json:"inSession"`
	// Ready is the desktops a client can dial, warm ones included.
	// +kubebuilder:default=0
	// +optional
	Ready int32 `json:"ready"`
	// Stopped is the held desktops their claim stopped.
	// +kubebuilder:default=0
	// +optional
	Stopped int32 `json:"stopped"`
	// Warm is the desktops no claim holds yet.
	// +kubebuilder:default=0
	// +optional
	Warm int32 `json:"warm"`
	// Free is the seats without a desktop. A desktop being deleted still
	// has its seat.
	// +kubebuilder:default=0
	// +optional
	Free int32 `json:"free"`
	// Waiting is the claims the pool has no seat for.
	// +kubebuilder:default=0
	// +optional
	Waiting int32 `json:"waiting"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.className`
// +kubebuilder:printcolumn:name="Seats",type=integer,JSONPath=`.spec.seats`
// +kubebuilder:printcolumn:name="Held",type=integer,JSONPath=`.status.held`
// +kubebuilder:printcolumn:name="Warm",type=integer,JSONPath=`.status.warm`
// +kubebuilder:printcolumn:name="Free",type=integer,JSONPath=`.status.free`
// +kubebuilder:printcolumn:name="Waiting",type=integer,JSONPath=`.status.waiting`
// +kubebuilder:printcolumn:name="In session",type=integer,JSONPath=`.status.inSession`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.ready`,priority=1
// +kubebuilder:printcolumn:name="Stopped",type=integer,JSONPath=`.status.stopped`,priority=1
// +kubebuilder:printcolumn:name="Assignment",type=string,JSONPath=`.spec.assignment`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 40 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="a pool's name starts its desktops' names: a DNS label that starts with a letter, 40 characters at most"

// VdiPool is a set of desktops of one class that people claim. Git
// holds the pool; a VdiClaim asks it for a desktop.
type VdiPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VdiPoolSpec   `json:"spec"`
	Status VdiPoolStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VdiPoolList contains a list of VdiPool.
type VdiPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VdiPool `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VdiPool{}, &VdiPoolList{})
}
