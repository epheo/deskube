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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// The web bridge is moonlight-web-stream beside the desktop: a Moonlight
// client that hands Sunshine's stream to a browser, through a door. It
// reaches Sunshine on localhost, so no Sunshine port changes.
const (
	// DefaultBridgeImage is moonlight-web-stream 3.0.2 as deskube-images
	// builds it, at 160ccea. Its config keeps ice_servers empty, and
	// first_login_create_admin off: another image must keep both.
	DefaultBridgeImage = "ghcr.io/epheo/deskube-bridge" +
		"@sha256:f0409c353613ee75d932e1f82a562ae8469275f250decfc54b316e496d4becba"

	bridgeName = vdiv1alpha1.BridgePortName
	// data.json there holds the bridge's pairing key. Never the home:
	// the desktop's programs would read it, and stream from wherever the
	// node ports reach.
	bridgeStatePath = "/moonlight-web/server"
)

// Read alone, from the cache, to write each desktop's policy: a door's
// spec.namespace and status.namespaces say whose pods reach the bridges.
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdidoors,verbs=list;watch

func (r *VdiInstanceReconciler) bridgeImage() string {
	return cmp.Or(r.BridgeImage, DefaultBridgeImage)
}

// browserPlay says whether the desktop runs the web bridge: unless its
// class or itself turns it off.
func browserPlay(settings *vdiv1alpha1.VdiClassSpec) bool {
	return ptr.Deref(settings.Expose.Browser, true)
}

// clipboardOn says the desktop's clipboard agent runs, for doors to
// reach: a door's player is its one way in, so with browser play alone.
func clipboardOn(settings *vdiv1alpha1.VdiClassSpec) bool {
	return browserPlay(settings) && ptr.Deref(settings.Expose.Clipboard, true)
}

// clipboardEnv tells desk-session whether to start the agent, on or
// off, always set: it starts on on alone, so no default decides. Off is
// off, not merely out of reach.
const clipboardEnv = "DESKUBE_CLIPBOARD"

func clipboardValue(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// agentStarts says the template's desktop runs the clipboard agent.
func agentStarts(template *corev1.PodTemplateSpec) bool {
	for _, c := range template.Spec.Containers {
		if c.Name == containerName {
			return slices.Contains(c.Env, corev1.EnvVar{Name: clipboardEnv, Value: clipboardValue(true)})
		}
	}
	return false
}

// fillBridge fills the bridge's container in place, as fillPodSpec
// does the desktop's.
func fillBridge(c *corev1.Container, image string, vm bool) {
	c.Image = image
	// Pinned by digest: a restart must not wait on the registry.
	c.ImagePullPolicy = corev1.PullIfNotPresent
	c.Env = []corev1.EnvVar{
		// IPv4, as proven. The image's own port is 8080.
		{Name: "BIND_ADDRESS", Value: "0.0.0.0:" + strconv.Itoa(int(vdiv1alpha1.BridgePort))},
		{Name: "FORWARDED_HEADER", Value: vdiv1alpha1.BridgeUserHeader},
		{Name: "PATH_PREFIX", Value: vdiv1alpha1.BridgePathPrefix},
	}
	c.Ports = []corev1.ContainerPort{
		{Name: bridgeName, ContainerPort: vdiv1alpha1.BridgePort, Protocol: corev1.ProtocolTCP},
	}
	// Measured on OpenShift, 1920x1080 at 60 fps of scrolling noise over
	// its WebSocket, software encoded: 29m at the page's default 10 Mbit/s,
	// 62m at 100, whose worst 100 ms took 104m; 5.5 MiB at most.
	// The limit is five times that worst slice: a GPU encoder pushes more
	// bytes, and a throttled stream stutters. A quota on limits.cpu, and
	// Kata sizing its VM, need one.
	c.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("32Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	if vm {
		// It sits in the VM, whose memory once touched stays held: the
		// pod's memory request is its limit, as the desktop's must be.
		c.Resources.Requests[corev1.ResourceMemory] = c.Resources.Limits[corev1.ResourceMemory]
	}
	c.VolumeMounts = []corev1.VolumeMount{{Name: bridgeName, MountPath: bridgeStatePath}}
	c.SecurityContext = &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAll}},
		ReadOnlyRootFilesystem:   ptr.To(true),
		// Not the pod's: a sandbox desktop's lets nested namespaces in.
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// bridgeVolume keeps the bridge's pairing for the pod's life: a new pod
// pairs again, in seconds.
func bridgeVolume() corev1.Volume {
	return corev1.Volume{Name: bridgeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
		SizeLimit: ptr.To(resource.MustParse("16Mi")),
	}}}
}

// ensureBridgeService gives doors a name for the bridge, in the cluster
// alone. Doors dial the address of its slice, never its ClusterIP: on a
// namespace's own network no slice OVN-Kubernetes reads backs it. Not a
// port of the desktop's Service: its ports reach it from outside the
// cluster, a NodePort one would take a node port out of the windows,
// and the bridge believes its user header from any caller.
func (r *VdiInstanceReconciler) ensureBridgeService(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: bridgeServiceName(vdi), Namespace: vdi.Namespace}}
	if !clipboardOn(settings) {
		vdi.Status.Clipboard = false
	}
	if !browserPlay(settings) {
		vdi.Status.Bridge = ""
		return r.deleteOwned(ctx, vdi, svc)
	}
	_, err := r.createOrUpdate(ctx, svc, func() error {
		labelManaged(svc, vdi.Name)
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		// The manager writes its endpoints: see ensureEndpoints.
		svc.Spec.Selector = nil
		svc.Spec.Ports = []corev1.ServicePort{{
			Name: bridgeName, Protocol: corev1.ProtocolTCP,
			Port: vdiv1alpha1.BridgePort, TargetPort: intstr.FromInt32(vdiv1alpha1.BridgePort),
		}}
		// A port of this Service, not a Service of its own: the door
		// dials what the manager wrote in this one slice.
		if clipboardOn(settings) {
			svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{
				Name: vdiv1alpha1.ClipboardPortName, Protocol: corev1.ProtocolTCP,
				Port: vdiv1alpha1.ClipboardPort, TargetPort: intstr.FromInt32(vdiv1alpha1.ClipboardPort),
			})
		}
		return controllerutil.SetControllerReference(vdi, svc, r.Scheme)
	})
	if err == nil {
		vdi.Status.Bridge = svc.Name
	}
	return err
}

// bridgeServiceName fits a DNS label: a long name, as a pool's desktop
// may have, is cut and ends in a hash of it.
func bridgeServiceName(vdi *vdiv1alpha1.VdiInstance) string {
	const suffix = "-" + bridgeName
	if len(vdi.Name)+len(suffix) <= desktopNameMax {
		return vdi.Name + suffix
	}
	sum := sha256.Sum256([]byte(vdi.Name))
	hash := hex.EncodeToString(sum[:4])
	return vdi.Name[:desktopNameMax-len(suffix)-len(hash)-1] + "-" + hash + suffix
}

// doorPeers are the pods of every door that serves the namespace: in
// the door's namespace, labeled with its name. A door's label, not one
// all doors share: another door in that namespace may serve others.
// Doors are few, and a list field is not a selectable one: the list is
// read whole. Served is status.namespaces, as the door controller
// resolved names and selector: what the door itself reads.
func (r *VdiInstanceReconciler) doorPeers(
	ctx context.Context, namespace string,
) ([]networkingv1.NetworkPolicyPeer, error) {
	doors := &vdiv1alpha1.VdiDoorList{}
	if err := r.List(ctx, doors); err != nil {
		return nil, err
	}
	slices.SortFunc(doors.Items, func(a, b vdiv1alpha1.VdiDoor) int { return strings.Compare(a.Name, b.Name) })
	var peers []networkingv1.NetworkPolicyPeer
	for _, door := range doors.Items {
		if !door.DeletionTimestamp.IsZero() || !slices.Contains(door.Status.Namespaces, namespace) {
			continue
		}
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{corev1.LabelMetadataName: door.Spec.Namespace},
			},
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{vdiv1alpha1.DoorLabel: door.Name}},
		})
	}
	return peers, nil
}

// doorLinks are the desktop's address on every door that serves its
// namespace, as doorPeers reads them, and has a publicURL to give.
// Sorted, so a pass writes no new order, and each once: two doors at one
// publicURL would repeat it, and a set with a repeat fails the whole
// status write.
func (r *VdiInstanceReconciler) doorLinks(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) ([]string, error) {
	doors := &vdiv1alpha1.VdiDoorList{}
	if err := r.List(ctx, doors); err != nil {
		return nil, err
	}
	var links []string
	for _, door := range doors.Items {
		if !door.DeletionTimestamp.IsZero() || door.Spec.PublicURL == "" ||
			!slices.Contains(door.Status.Namespaces, vdi.Namespace) {
			continue
		}
		links = append(links, strings.TrimSuffix(door.Spec.PublicURL, "/")+"/desktops/"+
			url.PathEscape(vdi.Namespace)+"/"+url.PathEscape(vdi.Name))
	}
	slices.Sort(links)
	return slices.Compact(links), nil
}

// doorServes is a change of the namespaces a door serves, which its
// status says: no new generation.
var doorServes = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		old, now := e.ObjectOld.(*vdiv1alpha1.VdiDoor), e.ObjectNew.(*vdiv1alpha1.VdiDoor)
		return !slices.Equal(old.Status.Namespaces, now.Status.Namespaces)
	},
}

// desktopsOfDoor names the desktops of the namespaces a door serves. An
// update maps the old door too: a namespace it no longer serves closes
// to its pods.
func (r *VdiInstanceReconciler) desktopsOfDoor(ctx context.Context, obj client.Object) []reconcile.Request {
	door := obj.(*vdiv1alpha1.VdiDoor)
	var requests []reconcile.Request
	for _, ns := range door.Status.Namespaces {
		desktops := &vdiv1alpha1.VdiInstanceList{}
		if err := r.List(ctx, desktops, client.InNamespace(ns)); err != nil {
			logf.FromContext(ctx).Error(err, "cannot list the desktops a door serves", "door", door.Name, "namespace", ns)
			continue
		}
		for i := range desktops.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&desktops.Items[i])})
		}
	}
	return requests
}

// fromBridge says the pairing comes from inside the pod: the bridge
// reaches Sunshine on localhost, a Moonlight through the node ports, a
// load balancer or the pod network. Not by its name: a person may name
// a client anything.
func fromBridge(p sunshine.PendingPairing) bool {
	addr, err := netip.ParseAddr(p.Address)
	return err == nil && addr.IsLoopback()
}

// bridgeClientName is the name the bridge of the pod pairs as in
// Sunshine, whatever the request's clientName: no other client is
// approved under it.
func bridgeClientName(pod *corev1.Pod) string {
	return "deskube-bridge-" + string(pod.UID)[:8]
}

// recordBridgeClient records the client the bridge of the pod paired
// as, and unpairs the one recorded before: that bridge's key was in its
// pod alone, and each new pod pairs again. Sunshine accepted the
// pairing already, so nothing here fails it. Until both are done the
// former stays recorded, the condition says so, and later passes try
// again: an empty record would let certificates pile up.
func recordBridgeClient(ctx context.Context, vdi *vdiv1alpha1.VdiInstance, api PairingClient, pod *corev1.Pod) {
	log := logf.FromContext(ctx).WithValues("desktop", client.ObjectKeyFromObject(vdi))
	clients, err := api.PairedClients(ctx)
	var found []string
	for _, c := range clients {
		if pod != nil && c.Name == bridgeClientName(pod) {
			found = append(found, c.UUID)
		}
	}
	if len(found) != 1 {
		log.Info("cannot tell the bridge's new client", "found", len(found), "cause", errString(err))
		setCondition(vdi, ConditionBridgeClient, false, "Unidentified", bridgeUnidentified)
		return
	}
	// After the approval: Sunshine closes the app once it holds no client.
	if former := vdi.Status.BridgeClient; former != "" && former != found[0] {
		if _, err := api.UnpairClient(ctx, former); err != nil {
			log.Info("cannot unpair the bridge's former client", "cause", err.Error())
			setCondition(vdi, ConditionBridgeClient, false, "FormerPaired", bridgeFormerPaired)
			return
		}
	}
	vdi.Status.BridgeClient = found[0]
	setCondition(vdi, ConditionBridgeClient, true, "Recorded", "")
}

const (
	bridgeUnidentified = "the web bridge's new client is not known yet, retrying: its former one stays paired until then"
	bridgeFormerPaired = "the web bridge's former client could not be unpaired, retrying"
)

// retryBridgeClient finishes on a later pass what an approval of the
// bridge left undone, while the desktop is Ready and open.
func (r *VdiInstanceReconciler) retryBridgeClient(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, mark string,
) error {
	if !meta.IsStatusConditionFalse(vdi.Status.Conditions, ConditionBridgeClient) ||
		vdi.Status.Phase != vdiv1alpha1.PhaseReady || unpairing(vdi, mark) {
		return nil
	}
	api, _, detail := r.adminAPI(ctx, vdi)
	if api == nil {
		logf.FromContext(ctx).Info("cannot tell the bridge's new client", "cause", detail)
		return nil
	}
	pod, err := r.findPod(ctx, vdi)
	if err != nil {
		return err
	}
	before := vdi.DeepCopy()
	recordBridgeClient(ctx, vdi, api, pod)
	if equality.Semantic.DeepEqual(before.Status, vdi.Status) {
		return nil
	}
	return r.Status().Patch(ctx, vdi, client.MergeFrom(before))
}
