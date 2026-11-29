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

// What a door and the desktops it serves agree on.
const (
	// DoorLabel, on a pod of a door's namespace, names the VdiDoor it
	// runs for. Such a pod reaches the web bridge of every desktop the
	// door serves, on BridgePort alone.
	DoorLabel = "vdi.desku.be/door"
	// BridgePort is the web bridge's HTTP port, on the Service a
	// desktop's status.bridge names.
	BridgePort int32 = 8090
	// BridgePathPrefix starts every path the bridge serves: its page,
	// its API and the stream.
	BridgePathPrefix = "/play"
	// BridgeUserHeader names the signed in user to the bridge. It
	// believes the header from any caller: a door drops one a client
	// sent, and sets its own.
	BridgeUserHeader = "X-Deskube-User"
)

// VdiDoorSpec says where a door runs and whose desktops it serves.
// +kubebuilder:validation:XValidation:rule="!(self.namespace in self.namespaces)",message="a door serves no namespace it runs in: whoever creates pods there could label one as the door"
type VdiDoorSpec struct {
	// Namespace is where the door's pods run. Its pods labeled
	// vdi.desku.be/door with the door's name reach the web bridge of
	// every desktop it serves.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// Namespaces are those whose desktops the door serves.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +listType=set
	Namespaces []string `json:"namespaces"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.spec.namespace`
// +kubebuilder:printcolumn:name="Serves",type=string,JSONPath=`.spec.namespaces`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="a door's name labels its pods: a DNS label that starts with a letter, 63 characters at most"

// VdiDoor is the portal people play their desktops through, in a
// browser. Its pods reach the web bridge of every desktop of the
// namespaces it names: platform admins alone make one.
type VdiDoor struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec VdiDoorSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// VdiDoorList contains a list of VdiDoor.
type VdiDoorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VdiDoor `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VdiDoor{}, &VdiDoorList{})
}
