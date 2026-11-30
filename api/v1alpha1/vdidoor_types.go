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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// What a door and the desktops it serves agree on.
const (
	// DoorLabel, on a pod of a door's namespace, names the VdiDoor it
	// runs for. Such a pod reaches the web bridge of every desktop the
	// door serves, on BridgePort and ClipboardPort alone.
	DoorLabel = "vdi.desku.be/door"
	// BridgePort is the web bridge's HTTP port, on the Service a
	// desktop's status.bridge names, by BridgePortName.
	BridgePort     int32 = 8090
	BridgePortName       = "bridge"
	// ClipboardPort is the desktop's clipboard agent, on the same Service
	// by ClipboardPortName while expose.clipboard is on. It moves text for
	// any caller: a door asks as the desktop's owner first.
	ClipboardPort     int32 = 8091
	ClipboardPortName       = "clipboard"
	// BridgePathPrefix starts every path the bridge serves: its page,
	// its API and the stream.
	BridgePathPrefix = "/play"
	// BridgeUserHeader names the signed in user to the bridge. It
	// believes the header from any caller: a door drops one a client
	// sent, and sets its own.
	BridgeUserHeader = "X-Deskube-User"
)

// VdiDoorSpec says where a door runs, whose desktops it serves, and
// how people sign in to it.
// +kubebuilder:validation:XValidation:rule="!(self.namespace in self.namespaces)",message="a door serves no namespace it runs in: whoever creates pods there could label one as the door"
// +kubebuilder:validation:XValidation:rule="(!has(self.oauth) && !has(self.oidc)) || has(self.publicURL)",message="a sign-in flow comes back to publicURL: set it"
// +kubebuilder:validation:XValidation:rule="!has(self.route) || (has(self.publicURL) && self.publicURL.matches('^https://[^/?#:@]+/?$'))",message="a Route serves publicURL's host on 443: set publicURL, with no port"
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
	// PublicURL is the door's address as browsers use it. Sign-in flows
	// come back to it, at /auth/callback, and its origin is the only one
	// the door's routes take. The admin exposes the door's Service
	// there, with a Route, an HTTPRoute or an Ingress, or sets route.
	// +kubebuilder:validation:Pattern=`^https://[^/?#]+/?$`
	// +optional
	PublicURL string `json:"publicURL,omitempty"`
	// Route, set, has the manager expose the door at publicURL with an
	// OpenShift Route in namespace: edge TLS, plain HTTP redirected.
	// Unset, exposure is the admin's.
	// +optional
	Route *DoorRoute `json:"route,omitempty"`
	// Title names the door's pages, DeskuBe when empty.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Title string `json:"title,omitempty"`
	// OAuth signs people in at the OAuth server the apiserver names, as
	// OpenShift's: its access token is the bearer.
	// +optional
	OAuth *DoorOAuth `json:"oauth,omitempty"`
	// OIDC signs people in at an issuer the apiserver trusts, with the
	// door's client as audience: its ID token is the bearer.
	// +optional
	OIDC *DoorOIDC `json:"oidc,omitempty"`
	// PasteToken offers signing in with a pasted token, for admins and
	// tests. When unset, on only while neither oauth nor oidc is set.
	// +optional
	PasteToken *bool `json:"pasteToken,omitempty"`
}

// DoorRoute is the Route the manager makes for a door, named after it:
// publicURL's host to the door's Service, port door, TLS ended at the
// router with its default certificate. A certificate an admin puts in
// the Route's tls is kept. Empty: nothing to choose yet.
type DoorRoute struct{}

// DoorClient is the client a door is registered as at a sign-in
// service. Secret and CA are keys of a Secret and a ConfigMap in the
// door's namespace.
type DoorClient struct {
	// +kubebuilder:validation:MinLength=1
	ClientID string `json:"clientID"`
	// ClientSecret is empty for a public client, which PKCE alone
	// protects.
	// +optional
	ClientSecret *corev1.SecretKeySelector `json:"clientSecret,omitempty"`
	// Scopes the token asks for.
	// +optional
	// +listType=atomic
	Scopes []string `json:"scopes,omitempty"`
	// CA trusts the service's endpoints when their signer is not in the
	// system pool, as for OpenShift's oauth route.
	// +optional
	CA *corev1.ConfigMapKeySelector `json:"ca,omitempty"`
	// Label is the sign-in button.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Label string `json:"label,omitempty"`
}

// DoorOAuth is the OAuth server's client, an OAuthClient on
// OpenShift, whose redirect URI is publicURL and /auth/callback. Scopes
// are user:full when empty.
type DoorOAuth struct {
	DoorClient `json:",inline"`
}

// DoorOIDC is an OIDC issuer's client. Scopes are openid, profile,
// email and offline_access when empty: offline_access asks for a
// refresh token, which the door renews with.
type DoorOIDC struct {
	DoorClient `json:",inline"`
	// Issuer exactly as its tokens and the apiserver name it.
	// +kubebuilder:validation:Pattern=`^https://`
	Issuer string `json:"issuer"`
}

// VdiDoorStatus says how the door's pods stand.
type VdiDoorStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Service is the door's Service in spec.namespace, port 8080, to
	// expose at publicURL.
	// +optional
	Service string `json:"service,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.spec.namespace`
// +kubebuilder:printcolumn:name="Serves",type=string,JSONPath=`.spec.namespaces`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=`.status.service`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="a door's name labels its pods: a DNS label that starts with a letter, 63 characters at most"

// VdiDoor is the portal people play their desktops through, in a
// browser. Its pods reach the web bridge of every desktop of the
// namespaces it names: platform admins alone make one.
type VdiDoor struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VdiDoorSpec   `json:"spec"`
	Status VdiDoorStatus `json:"status,omitempty"`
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
