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
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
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

	bridgeName = "bridge"
	// data.json there holds the bridge's pairing key. Never the home:
	// the desktop's programs would read it, and stream from wherever the
	// node ports reach.
	bridgeStatePath = "/moonlight-web/server"
)

// Read alone, from the cache, to write each desktop's policy: a door's
// spec says whose pods reach the bridges.
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdidoors,verbs=list;watch

func (r *VdiInstanceReconciler) bridgeImage() string {
	return cmp.Or(r.BridgeImage, DefaultBridgeImage)
}

// browserPlay says whether the desktop runs the web bridge: unless its
// class or itself turns it off.
func browserPlay(settings *vdiv1alpha1.VdiClassSpec) bool {
	return ptr.Deref(settings.Expose.Browser, true)
}

// fillBridge fills the bridge's container in place, as fillPodSpec
// does the desktop's.
func fillBridge(c *corev1.Container, image string) {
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
	// Measured with podman, 1920x1080 at 60 fps over its WebSocket: 1.7 to
	// 2.2 % of one CPU, 18 MiB resident at most. No CPU limit: a
	// throttled stream stutters.
	c.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("25m"), corev1.ResourceMemory: resource.MustParse("32Mi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
	}
	c.VolumeMounts = []corev1.VolumeMount{{Name: bridgeName, MountPath: bridgeStatePath}}
	c.SecurityContext = &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		ReadOnlyRootFilesystem:   ptr.To(true),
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
// alone. Not a port of the desktop's Service: its ports reach it from
// outside the cluster, a NodePort one would take a node port out of the
// windows, and the bridge believes its user header from any caller.
func (r *VdiInstanceReconciler) ensureBridgeService(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: bridgeServiceName(vdi), Namespace: vdi.Namespace}}
	if !browserPlay(settings) {
		vdi.Status.Bridge = ""
		return r.deleteOwned(ctx, vdi, svc)
	}
	_, err := r.createOrUpdate(ctx, svc, func() error {
		labelManaged(svc, vdi.Name)
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.Selector = map[string]string{labelInstance: vdi.Name}
		svc.Spec.Ports = []corev1.ServicePort{{
			Name: bridgeName, Protocol: corev1.ProtocolTCP,
			Port: vdiv1alpha1.BridgePort, TargetPort: intstr.FromInt32(vdiv1alpha1.BridgePort),
		}}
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
// read whole.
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
		if !door.DeletionTimestamp.IsZero() || !slices.Contains(door.Spec.Namespaces, namespace) {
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

// desktopsOfDoor names the desktops of the namespaces a door serves. An
// update maps the old door too: a namespace it no longer serves closes
// to its pods.
func (r *VdiInstanceReconciler) desktopsOfDoor(ctx context.Context, obj client.Object) []reconcile.Request {
	door := obj.(*vdiv1alpha1.VdiDoor)
	var requests []reconcile.Request
	for _, ns := range door.Spec.Namespaces {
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

// replaceBridgeClient records the client an approval of the bridge
// added, and unpairs the one it recorded before: that bridge's key was
// in its pod alone, and each new pod pairs again. Sunshine accepted the
// pairing already, so nothing here fails it: what goes wrong is logged.
func replaceBridgeClient(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, api PairingClient, before []sunshine.PairedClient, name string,
) {
	log := logf.FromContext(ctx).WithValues("desktop", client.ObjectKeyFromObject(vdi))
	after, err := api.PairedClients(ctx)
	if err != nil {
		log.Info("cannot list the bridge's new client", "cause", err.Error())
	}
	var added []string
	for _, c := range after {
		known := slices.ContainsFunc(before, func(b sunshine.PairedClient) bool { return b.UUID == c.UUID })
		if c.Name == name && !known {
			added = append(added, c.UUID)
		}
	}
	// After the approval: Sunshine closes the app once it holds no client.
	if former := vdi.Status.BridgeClient; former != "" {
		if _, err := api.UnpairClient(ctx, former); err != nil {
			log.Info("cannot unpair the bridge's former client", "cause", err.Error())
		}
	}
	vdi.Status.BridgeClient = ""
	if len(added) == 1 {
		vdi.Status.BridgeClient = added[0]
	} else {
		log.Info("cannot tell the bridge's new client", "added", len(added))
	}
}
