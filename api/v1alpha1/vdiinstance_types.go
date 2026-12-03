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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// HomeSpec is the volume that keeps the desktop user's files, pairings
// included, across restarts.
type HomeSpec struct {
	// Size is 20Gi when empty.
	// +optional
	Size resource.Quantity `json:"size,omitempty"`
	// StorageClassName is the cluster default when empty.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`
}

// ExposeType selects how the stream reaches the client.
// +kubebuilder:validation:Enum=NodePort;LoadBalancer;None
type ExposeType string

// Exposure types.
const (
	ExposeNodePort     ExposeType = "NodePort"
	ExposeLoadBalancer ExposeType = "LoadBalancer"
	// ExposeNone publishes no address: a door's browser is the one way in.
	ExposeNone ExposeType = "None"
)

// ClassExposeSpec is the part of ExposeSpec a class may set too.
type ClassExposeSpec struct {
	// Type is NodePort when empty. None makes no Service for the stream
	// and takes no node port: only a door's browser reaches the desktop,
	// and Moonlight cannot.
	// +optional
	Type ExposeType `json:"type,omitempty"`
	// WebUI publishes Sunshine's admin web UI, on base+1, and lets it
	// answer any address instead of private ones only. Changing it
	// restarts the desktop. Behind a LoadBalancer the web UI also needs
	// host: it refuses changes from an address it was not started with.
	// None publishes nothing: there it stays off.
	// +optional
	WebUI *bool `json:"webUI,omitempty"`
	// Browser runs the web bridge beside the desktop, for a VdiDoor to
	// stream it to a browser. On when unset. A class's false holds for
	// its desktops, whatever they set. Changing it restarts the desktop.
	// +optional
	Browser *bool `json:"browser,omitempty"`
	// Clipboard lets a door's player copy and paste text to and from the
	// desktop, on a click of its owner. On when unset, and only with
	// browser. A class's false holds for its desktops, whatever they set.
	// Off, the desktop's clipboard agent does not start. Changing it
	// restarts the desktop.
	// +optional
	Clipboard *bool `json:"clipboard,omitempty"`
}

// ExposeSpec controls the Service in front of the desktop.
type ExposeSpec struct {
	ClassExposeSpec `json:",inline"`
	// BasePort pins the Sunshine base port. Allocated when empty.
	// Moonlight derives the other ports from it: -5, +1, +9, +10, +11, +21.
	// +kubebuilder:validation:Minimum=1029
	// +kubebuilder:validation:Maximum=65514
	// +optional
	BasePort int32 `json:"basePort,omitempty"`
	// Host overrides the address reported to clients, for example a DNS
	// name. Type None reports none.
	// +optional
	Host string `json:"host,omitempty"`
}

// StreamSpec is passed to the session inside the desktop.
type StreamSpec struct {
	// Encoder is chosen by the image when empty: nvenc on an NVIDIA GPU,
	// vaapi on another GPU, software without one.
	// +kubebuilder:validation:Enum=software;vaapi;nvenc
	// +optional
	Encoder string `json:"encoder,omitempty"`
	// KeyboardLayout is up to four XKB layout names separated by commas,
	// us when empty. Variants and options are not accepted.
	// +kubebuilder:validation:Pattern=`^[a-z]{2,8}(,[a-z]{2,8}){0,3}$`
	// +optional
	KeyboardLayout string `json:"keyboardLayout,omitempty"`
}

// Placement picks the nodes a desktop runs on. Each field goes to the
// pod as is. An instance field replaces the class's whole: nodeSelector
// keys and tolerations are not merged. An empty one counts as unset.
// Changing one restarts the desktop.
type Placement struct {
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
	// PriorityClassName lets a desktop preempt pods of a lower priority.
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`
	// RuntimeClassName picks the container runtime, a GPU one for example.
	// One labeled IsolationLabel: VM makes a VM desktop, see
	// status.isolation. While it does not exist the desktop waits.
	// +kubebuilder:validation:MinLength=1
	// +optional
	RuntimeClassName *string `json:"runtimeClassName,omitempty"`
}

// IsolationLabel, set to IsolationVM on a RuntimeClass, says it starts
// a VM for each pod. Staff set it on the RuntimeClass, not on each
// class: every desktop on that runtime gets the VM tier, whoever wrote
// its class.
const (
	IsolationLabel     = "vdi.desku.be/isolation"
	IsolationVM        = "VM"
	IsolationContainer = "Container"
)

// VdiInstanceSpec defines one desktop for one owner. A field it sets
// wins over its class's; expose, stream, home and placement merge field
// by field.
// +kubebuilder:validation:XValidation:rule="has(self.image) || has(self.className)",message="needs image or className"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.owner) || size(oldSelf.owner) == 0 || (has(self.owner) && self.owner == oldSelf.owner)",message="spec.owner is set once: hand a desktop over as a new one"
type VdiInstanceSpec struct {
	// ClassName names the VdiClass this desktop takes what it leaves
	// unset from. While the class does not exist the desktop waits. A
	// class change reaches the desktop, and restarts it when the pod
	// changes.
	// +kubebuilder:validation:MinLength=1
	// +optional
	ClassName string `json:"className,omitempty"`
	// Image is the desktop's container image, its class's when empty.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Image string `json:"image,omitempty"`
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	// Resources bound the desktop's CPU and memory. When set they replace
	// the class's whole: requests and limits are not merged by resource.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
	// +optional
	Home HomeSpec `json:"home,omitempty"`
	// Owner is the Kubernetes user allowed to read this instance and, with
	// a VdiPairing, pair clients. Once set it never changes, cluster
	// admins and the operator included: the home keeps what its owner
	// left there. Another person gets a new desktop, with a fresh home.
	// +optional
	Owner string `json:"owner,omitempty"`
	// Running is the power state declared. A stopped desktop keeps its
	// home. Its owner stops it on top with a VdiClaim that names it. The
	// operator writes it only on a pool's desktop, from the pool's claim.
	// +kubebuilder:default=true
	// +optional
	Running *bool `json:"running,omitempty"`
	// IdleTimeout stops the desktop after this long without a session:
	// running false on the claim that holds it, else status.idleStopped.
	// A claim with running true resumes it. 0s never stops it, even when
	// its class sets a timeout.
	// +optional
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`
	// +optional
	Expose ExposeSpec `json:"expose,omitempty"`
	// +optional
	Stream StreamSpec `json:"stream,omitempty"`
	// NestedSandboxes lets programs in the desktop build sandboxes of
	// their own, as Steam, Flatpak, and container engines do. The pod
	// then runs in its own user namespace with an unmasked /proc, and on
	// OpenShift under the nested-container SCC. It still holds no
	// capability, cannot gain any, and is not root in its namespace. What
	// it gives up is the runtime's default seccomp filter, which forbids
	// nested namespaces, unless the manager was given a profile to use.
	// +optional
	NestedSandboxes *bool `json:"nestedSandboxes,omitempty"`
	// Placement is an admin's one-off for this desktop, over the class's.
	// +optional
	Placement *Placement `json:"placement,omitempty"`
}

// VdiInstancePhase is a one word summary of the status conditions.
type VdiInstancePhase string

// Phases, from creation to a desktop a client can dial.
const (
	PhaseProvisioning VdiInstancePhase = "Provisioning"
	PhaseStarting     VdiInstancePhase = "Starting"
	PhaseReady        VdiInstancePhase = "Ready"
	PhaseStopping     VdiInstancePhase = "Stopping"
	PhaseStopped      VdiInstancePhase = "Stopped"
	PhaseFailed       VdiInstancePhase = "Failed"
)

// PairingPhase is the outcome of a pairing request.
type PairingPhase string

// Pairing phases; Pending retries, the other two are final.
const (
	PairingPending PairingPhase = "Pending"
	PairingPaired  PairingPhase = "Paired"
	PairingFailed  PairingPhase = "Failed"
)

// PairingStatus reports the owner's last pairing request. It never
// carries the PIN: whoever reads a desktop, through Argo CD's UI too,
// must not read a pending one.
type PairingStatus struct {
	// Request names the VdiPairing this status is about. The operator
	// deletes it once Paired or Failed.
	// +optional
	Request string `json:"request,omitempty"`
	// RequestUID tells that request from one made again under its name.
	// +optional
	RequestUID types.UID `json:"requestUID,omitempty"`
	// +optional
	ClientName string `json:"clientName,omitempty"`
	// +optional
	Phase PairingPhase `json:"phase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// RequestedAt is when the operator first saw the request. Moonlight
	// gives up ten minutes later, and so does the operator.
	// +optional
	RequestedAt *metav1.Time `json:"requestedAt,omitempty"`
	// +optional
	PairedAt *metav1.Time `json:"pairedAt,omitempty"`
}

// StreamStatus is read from Sunshine's log at info level: numbers and
// a known encoder name alone, never the log's text, which carries
// client addresses and names. A field Sunshine did not log is absent.
// Neither the client's kind, browser or Moonlight, nor the frame rate
// delivered: Sunshine logs neither.
type StreamStatus struct {
	// Encoder is the name Sunshine logs, libx264 or h264_nvenc for
	// two, or other for a name it did not log in v2026.1128.
	// +optional
	Encoder string `json:"encoder,omitempty"`
	// GPU is true for an encoder on a GPU: nvenc, vaapi, vulkan, qsv,
	// amf, mf, vt. False for libx264, libx265, libsvtav1 and other.
	GPU bool `json:"gpu"`
	// Bitrate is in bits per second.
	// +optional
	Bitrate int64 `json:"bitrate,omitempty"`
	// Width and Height are of the output Sunshine captures.
	// +optional
	Width int32 `json:"width,omitempty"`
	// +optional
	Height int32 `json:"height,omitempty"`
	// FPS is the rate the client asked for. Only the wlgrab capture logs
	// it: absent under the wayland one.
	// +optional
	FPS int32 `json:"fps,omitempty"`
}

// VdiInstanceStatus reports what a client needs to connect.
type VdiInstanceStatus struct {
	// +optional
	Phase VdiInstancePhase `json:"phase,omitempty"`
	// Address is what to type in Moonlight, host:port; none under
	// expose type None.
	// +optional
	Address string `json:"address,omitempty"`
	// +optional
	BasePort int32 `json:"basePort,omitempty"`
	// WebUI is the URL a browser opens for Sunshine's web UI, empty while
	// expose.webUI does not publish it.
	// +optional
	WebUI string `json:"webUI,omitempty"`
	// AdminSecret holds the Sunshine web UI credentials.
	// +optional
	AdminSecret string `json:"adminSecret,omitempty"`
	// SessionState is free or busy, from Sunshine serverinfo.
	// +optional
	SessionState string `json:"sessionState,omitempty"`
	// SessionSince is when the manager first read the session busy,
	// while sessionState is busy. Sunshine gives no start time: it is up
	// to one probe late, 30 seconds.
	// +optional
	SessionSince *metav1.Time `json:"sessionSince,omitempty"`
	// Stream is what Sunshine logged of the session's stream, read once
	// when sessionState turns busy, absent while it is not.
	// +optional
	Stream *StreamStatus `json:"stream,omitempty"`
	// GPU is the extended resources, GPUs or shares of one, the desktop's
	// pod requests: its own resources, else its class's. Each request,
	// else its limit. Absent when it requests none.
	// +optional
	GPU corev1.ResourceList `json:"gpu,omitempty"`
	// Isolation is VM when the desktop's RuntimeClass is labeled
	// vdi.desku.be/isolation: VM, Container otherwise. A VM desktop holds
	// its whole memory limit while it runs. It needs CPU and memory
	// limits, its memory request at its limit, no nestedSandboxes and no
	// GPU. While its RuntimeClass does not exist it keeps the tier last
	// read, the one a pod still running has.
	// +kubebuilder:validation:Enum=Container;VM
	// +optional
	Isolation string `json:"isolation,omitempty"`
	// RunningSince is when the desktop's current pod was scheduled to a
	// node, its requests held there from then: what billing counts as
	// running. Absent while no pod of it is scheduled. A new pod, after a
	// restart or a stop and start, sets it anew.
	// +optional
	RunningSince *metav1.Time `json:"runningSince,omitempty"`
	// HomeSize is the home's size as its claim is bound, else as asked
	// until bound: what billing counts as storage, running or not.
	// Absent while it has no home.
	// +optional
	HomeSize *resource.Quantity `json:"homeSize,omitempty"`
	// LastActive is when a session was last seen, or when the desktop became Ready.
	// +optional
	LastActive *metav1.Time `json:"lastActive,omitempty"`
	// StopAt is when the idle stop acts: lastActive plus the idleTimeout
	// that applies, in whole seconds, the one function the stop runs too.
	// It counts time without a session, not without input: a session
	// open and untouched holds it off. Absent while nothing would stop
	// it: no timeout, a session, a desktop not running or not Ready, a
	// pool's warm desktop no claim holds. On a Shared pool's desktop the
	// stop gives it back. Past, the stop is under way.
	// +optional
	StopAt *metav1.Time `json:"stopAt,omitempty"`
	// IdleStopped is when a desktop no claim holds was turned off: by
	// the idle stop, or by a claim deleted while it held the desktop
	// stopped. It stays off until a claim with running true holds it, or
	// a pass sees spec.running false. No other change to the spec ends it.
	// +optional
	IdleStopped *metav1.Time `json:"idleStopped,omitempty"`
	// ClientsOf marks the owner whose Moonlight clients Sunshine holds
	// paired, in the home: a hash of the name, keyed in the admin
	// Secret, never the name, as the owner, the namespace's viewers and
	// Argo CD viewers read it.
	// spec.owner is set once, and a home a desktop of this name, deleted
	// with orphans, left goes to its own owner alone. So it is set and
	// not spec.owner's mark in two cases: before-owner, for clients
	// paired before a first owner, and a mark made with a key the admin
	// Secret lost when made again. The desktop then takes no client: the
	// operator closes the app, unpairs every client, changes the admin
	// password, restarts the pod, and only then sets it to spec.owner's
	// mark.
	// +optional
	ClientsOf string `json:"clientsOf,omitempty"`
	// Pairing reports the owner's last VdiPairing.
	// +optional
	Pairing *PairingStatus `json:"pairing,omitempty"`
	// Bridge names the Service a VdiDoor reaches the web bridge through,
	// empty while expose.browser is off. A door offers browser play from
	// it: neither owners nor doors read classes.
	// +optional
	Bridge string `json:"bridge,omitempty"`
	// Clipboard says a door may offer copy and paste: the Service bridge
	// names carries the clipboard port, and the desktop's pod template
	// starts the agent. False while expose.clipboard or expose.browser is
	// off, and while turning it on waits for a session to end.
	// +optional
	Clipboard bool `json:"clipboard,omitempty"`
	// BridgeClient is the uuid Sunshine gave the web bridge's pairing.
	// The bridge keeps its key in its pod alone: the next bridge pairing
	// unpairs this one.
	// +optional
	BridgeClient string `json:"bridgeClient,omitempty"`
	// Links are the desktop's own address on each door that serves its
	// namespace and has a publicURL, <publicURL>/desktops/<namespace>/<name>:
	// a GitOps UI's Open, for whoever may read the desktop. URLs alone: a
	// door's name is no owner's to read.
	// +optional
	// +listType=set
	Links []string `json:"links,omitempty"`
	// Restart is the last vdi.desku.be/restart annotation the operator
	// rolled out, once the Deployment's pod template carries it. While
	// the annotation holds another value, its restart is still to come.
	// +optional
	Restart string `json:"restart,omitempty"`
	// UnmetNeeds names the spec fields the image needs true and the pod
	// lacks, nestedSandboxes for one: the image's session stopped at
	// start and said so. Anything in the desktop can say so: an admin
	// checks the image's vdi.desku.be/needs label, then sets each true
	// on the desktop or its class, on its class alone for a pool's
	// desktop. That restarts it. Empty once a pod runs without that stop.
	// +optional
	// +listType=set
	UnmetNeeds []string `json:"unmetNeeds,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`
// +kubebuilder:printcolumn:name="Session",type=string,JSONPath=`.status.sessionState`
// +kubebuilder:printcolumn:name="Owner",type=string,JSONPath=`.spec.owner`
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.className`,priority=1
// +kubebuilder:printcolumn:name="Isolation",type=string,JSONPath=`.status.isolation`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// VdiInstance is a streamed virtual desktop.
type VdiInstance struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   VdiInstanceSpec   `json:"spec,omitempty"`
	Status VdiInstanceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VdiInstanceList contains a list of VdiInstance.
type VdiInstanceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VdiInstance `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VdiInstance{}, &VdiInstanceList{})
}
