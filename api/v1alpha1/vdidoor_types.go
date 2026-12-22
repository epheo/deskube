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
	// DesktopsLabel, set to DesktopsEnabled on a namespace, is the opt-in
	// the OpenShift door template selects. It names no door, so a platform
	// sets it without reading VdiDoors. Not "on": YAML 1.1 reads that as a
	// bool, and a typed decode turns it into "true" without an error.
	DesktopsLabel   = "vdi.desku.be/desktops"
	DesktopsEnabled = "enabled"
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

// What a Secret beside the manager carries to be a client secret doors
// share. The label and all three annotations, or no door gets it: a
// door's writer names the issuer the secret is posted to, and the
// namespace its copy lands in.
const (
	// SharedClientLabel, set to SharedClientEnabled, offers the Secret.
	SharedClientLabel   = "vdi.desku.be/shared-client"
	SharedClientEnabled = "enabled"
	// SharedClientIssuer is the one issuer it may be posted to, as
	// spec.oidc.issuer spells it.
	SharedClientIssuer = "vdi.desku.be/oidc-issuer"
	// SharedClientID is the one client it may be used as.
	SharedClientID = "vdi.desku.be/oidc-client-id"
	// SharedClientNamespaces is a label selector on Namespaces: those a
	// door may run in and get a copy. Whoever may read Secrets or run
	// pods there reads it. As in namespaceSelector, one requirement at
	// least names a label they carry: =, in, or the key alone.
	SharedClientNamespaces = "vdi.desku.be/door-namespaces"
)

// VdiDoorSpec says where a door runs, whose desktops it serves, and
// how people sign in to it.
// +kubebuilder:validation:XValidation:rule="!has(self.namespaces) || !(self.namespace in self.namespaces)",message="a door serves no namespace it runs in: whoever creates pods there could label one as the door"
// +kubebuilder:validation:XValidation:rule="has(self.namespaces) || has(self.namespaceSelector)",message="name the namespaces the door serves, or select them"
// +kubebuilder:validation:XValidation:rule="(!has(self.oauth) && !has(self.oidc)) || has(self.publicURL)",message="a sign-in flow comes back to publicURL: set it"
type VdiDoorSpec struct {
	// Namespace is where the door's pods run. Its pods labeled
	// vdi.desku.be/door with the door's name reach the web bridge of
	// every desktop it serves.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// Namespaces are those whose desktops the door serves, by name.
	// Six at most: without a namespaceSelector, config/policy asks its
	// writer three authorizer checks in each, and CEL's cost budget
	// holds about twenty-eight a policy. Select more instead.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=6
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +listType=set
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`
	// NamespaceSelector serves besides every namespace whose labels it
	// matches, as they come and go. The label is the authorization: who
	// may label a Namespace opts it in. Never spec.namespace.
	// +kubebuilder:validation:XValidation:rule="(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && self.matchExpressions.exists(e, e.operator == 'In' || e.operator == 'Exists'))",message="name a label the namespaces carry: a matchLabels entry, or an In or Exists expression. Empty, NotIn or DoesNotExist alone select nearly every namespace, kube-system included"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, (e.operator == 'In' || e.operator == 'NotIn') ? (has(e.values) && size(e.values) > 0) : (!has(e.values) || size(e.values) == 0))",message="In and NotIn take values, Exists and DoesNotExist none"
	// +optional
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`
	// PublicURL is the door's address as browsers use it. Sign-in flows
	// come back to it, at /auth/callback, and its origin is the only one
	// the door's routes take. The admin exposes the door's Service
	// there, with a Route, an HTTPRoute or an Ingress.
	// +kubebuilder:validation:Pattern=`^https://[^/?#]+/?$`
	// +optional
	PublicURL string `json:"publicURL,omitempty"`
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
	// PodAnnotations go on the door's pods: k8s.v1.cni.cncf.io/networks,
	// say, attaches them to a network. Writing them asks what annotating
	// a pod there by hand takes, create on Deployments in spec.namespace.
	// A change rolls the door out, signing everyone out.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`
}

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
// +kubebuilder:validation:XValidation:rule="!has(self.clientSecret) || !has(self.sharedClientSecret)",message="name clientSecret or sharedClientSecret, not both"
type DoorOIDC struct {
	DoorClient `json:",inline"`
	// Issuer exactly as its tokens and the apiserver name it.
	// +kubebuilder:validation:Pattern=`^https://`
	Issuer string `json:"issuer"`
	// SharedClientSecret is a key of a Secret in the manager's namespace,
	// one for several doors, in place of clientSecret. The manager copies
	// that key into spec.namespace and follows it: a new value rolls the
	// door out, signing everyone out. The Secret itself says which issuer,
	// client ID and namespaces it is for, see the README's Signing in.
	// +optional
	SharedClientSecret *SharedSecretKey `json:"sharedClientSecret,omitempty"`
}

// SharedSecretKey is a key of a Secret in the manager's namespace.
type SharedSecretKey struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// VdiDoorStatus says how the door's pods stand.
type VdiDoorStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Service is the door's Service in spec.namespace, port 8080, to
	// expose at publicURL.
	// +optional
	Service string `json:"service,omitempty"`
	// Namespaces are those the door serves now: named or selected, and
	// its account bound there. The door reads them, live, from the Secret
	// <door>-served the manager writes in its namespace.
	// +optional
	// +listType=set
	Namespaces []string `json:"namespaces,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.spec.namespace`
// +kubebuilder:printcolumn:name="Serves",type=string,JSONPath=`.status.namespaces`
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
