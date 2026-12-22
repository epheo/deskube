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
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/relay"
	"github.com/epheo/deskube/internal/sunshine"
)

// Condition types on a VdiInstance. Ready aggregates the other three.
const (
	ConditionPodReady       = "PodReady"
	ConditionNetworkReady   = "NetworkReady"
	ConditionStreamingReady = "StreamingReady"
	ConditionReady          = "Ready"
	// ConditionSeccompFiltered is not part of Ready: it says whether the
	// desktop runs under a seccomp filter, and which.
	ConditionSeccompFiltered = "SeccompFiltered"
	// ConditionUpdatePending is not part of Ready either: True while a pod
	// change waits for the session to end.
	ConditionUpdatePending = "UpdatePending"
	// ConditionUnpairPending is True while clients its owner did not pair
	// are removed, and the desktop takes no client. Ready is False meanwhile.
	ConditionUnpairPending = "UnpairPending"
	// ConditionBridgeClient is not part of Ready: False while the web
	// bridge's new client is not recorded, or its former one not unpaired.
	ConditionBridgeClient = "BridgeClient"

	labelInstance = "vdi.desku.be/instance"
	adminUser     = "admin"
	containerName = "desktop"
	// The image's user and home; an arbitrary UID gets the same home.
	homePath = "/home/desk"
	// Not under /etc/deskube, which the image fills.
	adminPasswordFile = "/run/deskube/admin/password"
	// What a sandbox desktop runs as inside its own user namespace, and
	// the image's user and group.
	desktopUID = int64(1000)
	// OpenShift's ClusterRole that grants use of the nested-container SCC.
	NestedSCCRole = "system:openshift:scc:nested-container"

	requeueStarting = 10 * time.Second
	requeueReady    = 30 * time.Second
	// Not a second, as when a session ends: each try may wait out the probe's timeout.
	requeueSessionUnknown = 5 * time.Second

	// The manager's cache holds no object it made without this label.
	labelManagedBy = "app.kubernetes.io/managed-by"
	managedBy      = "deskube"
)

// ProbeFunc reads Sunshine serverinfo; tests replace it.
type ProbeFunc func(ctx context.Context, dial sunshine.Dialer) (*sunshine.ServerInfo, error)

// RelayDialer reaches Sunshine in a pod through its relay container.
type RelayDialer interface {
	For(namespace, pod string) sunshine.Dialer
}

// VdiInstanceReconciler turns a VdiInstance into a desktop pod with a
// home volume and a Service, and pairs Moonlight clients with it.
type VdiInstanceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Relay reaches Sunshine in every pod with a relay, whatever its
	// network or runtime.
	Relay RelayDialer
	// RelayImage holds cmd/relay, the door's image.
	RelayImage string
	// ManagerNamespace is where the manager's pods run; a pod an older
	// manager made, with no relay, admits them to Sunshine by it.
	ManagerNamespace string
	Probe            ProbeFunc
	// AdminClient builds the Sunshine admin API client; tests inject a fake.
	AdminClient NewPairingClient
	// APIReader reads past the cache, which holds only what DeskuBe made.
	// ClusterRoles too: the manager may get one by name, not watch them all.
	// Port allocation too: it must see every Service in the cluster, fresh.
	APIReader client.Reader
	// now is the pairing requests' clock; tests move it on.
	now func() time.Time
	// SandboxSeccompProfile names a seccomp profile already on the
	// nodes, relative to the kubelet's seccomp directory, for sandbox
	// desktops. It overrides the profile the manager would otherwise
	// have the Security Profiles Operator install.
	SandboxSeccompProfile string
	// SandboxSCCRole names the ClusterRole a sandbox desktop's account is
	// bound to, for its SCC. Empty is NestedSCCRole, and a cluster
	// without it is no OpenShift. A name given must exist: a cloud that
	// names its own SCC would otherwise run sandbox desktops under none.
	SandboxSCCRole string
	// ClaimUserRole names the ClusterRole a pool binds its subjects to
	// for the claim verbs, and a declared desktop its owner,
	// DefaultClaimUserRole when empty. The manager may bind no other.
	ClaimUserRole string
	// BridgeImage is the web bridge's image, DefaultBridgeImage when
	// empty.
	BridgeImage string
	// NoOwnerBindings makes no RBAC for a desktop's owner, and deletes
	// what an earlier manager made: for a platform that refuses User
	// subjects, and binds its people through a group role.
	NoOwnerBindings bool
	// quota spaces the passes that try again what a quota refused.
	quota *quotaRetry
}

// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdiinstances,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdiinstances/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdiinstances/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets;services;persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=nodes;pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,resourceNames="system:openshift:scc:nested-container",verbs=get;bind
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete

// Reconcile converges the children, then reports how to connect.
func (r *VdiInstanceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	vdi := &vdiv1alpha1.VdiInstance{}
	if err := r.Get(ctx, req.NamespacedName, vdi); err != nil {
		if apierrors.IsNotFound(err) {
			r.quota.done(desktopRetry(req.NamespacedName))
			if err := r.desktopGone(ctx, req.NamespacedName); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, r.pairingsGone(ctx, req.NamespacedName, "does not exist")
		}
		return ctrl.Result{}, err
	}
	// Children carry owner references, garbage collection removes them.
	if !vdi.DeletionTimestamp.IsZero() {
		r.quota.done(desktopRetry(req.NamespacedName))
		return ctrl.Result{}, r.pairingsGone(ctx, req.NamespacedName, "is being deleted")
	}
	served, left, err := r.settlePairings(ctx, vdi)
	var result ctrl.Result
	if err == nil {
		result, err = r.reconcile(ctx, vdi, served)
	}
	if isTransient(err) {
		// The cache lags one write behind; the next pass sees it.
		log.V(1).Info("retrying after a stale read", "cause", err.Error())
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// A pass that ends early asks for none: the served request still expires.
	if err == nil && left > 0 && (result.RequeueAfter == 0 || left < result.RequeueAfter) {
		result.RequeueAfter = left
	}
	return result, err
}

func (r *VdiInstanceReconciler) reconcile(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, served *vdiv1alpha1.VdiPairing,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	home, clientsKey, err := r.takeHome(ctx, vdi)
	if err != nil {
		return ctrl.Result{}, err
	}
	if home == homeRefused {
		return r.refuseHome(ctx, vdi)
	}
	mark := clientsMark(clientsKey, vdi.Spec.Owner)
	// Before the class: a desktop whose class went away still stops.
	claim, err := r.beginPass(ctx, vdi, mark, home == homeUnmarked)
	if err != nil {
		return ctrl.Result{}, err
	}
	running := wantsRunning(vdi, claim)
	if _, err := r.ensureEndpoints(ctx, vdi); err != nil {
		return r.fail(ctx, vdi, ConditionNetworkReady, "EndpointsApply", err)
	}
	class, err := r.classOf(ctx, vdi)
	if apierrors.IsNotFound(err) {
		return r.waitForClass(ctx, vdi, running)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	settings := resolve(vdi, class)
	vdi.Status.GPU = extendedResources(settings.Resources)
	if held, err := r.isolate(ctx, vdi, &settings, running); held {
		return ctrl.Result{}, err
	}

	dropOffWindowBase(vdi, &settings)
	if vdi.Status.BasePort == 0 {
		base, err := r.chooseBasePort(ctx, vdi, &settings)
		if err != nil {
			reason := "PortAllocation"
			if _, ok := errors.AsType[*portConflictError](err); ok {
				reason = "PortConflict"
			}
			return r.fail(ctx, vdi, ConditionNetworkReady, reason, err)
		}
		vdi.Status.BasePort = base
		vdi.Status.Phase = vdiv1alpha1.PhaseProvisioning
		// Persist before creating children so a retry reuses the same window.
		if err := r.Status().Update(ctx, vdi); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("allocated base port", "basePort", base)
	}

	// The Service claims the node ports before a pod starts on them.
	svc, err := r.ensureService(ctx, vdi, &settings)
	if err != nil {
		if svc.UID == "" && nodePortTaken(err) {
			return r.releaseWindow(ctx, vdi, err)
		}
		return r.fail(ctx, vdi, ConditionNetworkReady, "ServiceApply", err)
	}
	if err := r.ensureBridgeService(ctx, vdi, &settings); err != nil {
		return r.fail(ctx, vdi, ConditionNetworkReady, "BridgeServiceApply", err)
	}
	// Before the Deployment, so a new desktop never runs open.
	if err := r.ensureNetworkPolicy(ctx, vdi, &settings, mark); err != nil {
		return r.fail(ctx, vdi, ConditionNetworkReady, "NetworkPolicyApply", err)
	}
	if err := r.ensureHome(ctx, vdi, &settings, mark); err != nil {
		return r.fail(ctx, vdi, ConditionPodReady, "HomeApply", err)
	}
	pullSecrets, err := r.ensureSandboxIdentity(ctx, vdi, &settings)
	if err != nil {
		return r.fail(ctx, vdi, ConditionPodReady, sandboxReason(err), err)
	}
	seccomp, err := r.chooseSeccomp(ctx, vdi, &settings)
	if err != nil {
		return r.fail(ctx, vdi, ConditionPodReady, "SeccompProfile", err)
	}
	reportSeccomp(vdi, seccomp)
	if seccomp.Profile == nil {
		// Starting unfiltered now and filtered later would restart the
		// desktop under its user; a few seconds of waiting does not.
		setCondition(vdi, ConditionPodReady, false, seccomp.Reason, seccomp.Message)
		setCondition(vdi, ConditionReady, false, seccomp.Reason, "")
		vdi.Status.Phase, vdi.Status.StopAt = vdiv1alpha1.PhaseProvisioning, nil
		if err := r.Status().Update(ctx, vdi); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
	}
	dep, held, live, err := r.ensureDeployment(ctx, vdi, &settings, running, pullSecrets, seccomp.Profile)
	if err != nil {
		return r.fail(ctx, vdi, ConditionPodReady, deploymentReason(err), err)
	}
	reportHeld(vdi, held)
	serving, err := r.ensureEndpoints(ctx, vdi)
	if err != nil {
		return r.fail(ctx, vdi, ConditionNetworkReady, "EndpointsApply", err)
	}
	if err := r.ensureOwnerRBAC(ctx, vdi, &settings, settled(vdi, mark)); err != nil {
		return ctrl.Result{}, err
	}
	result, err := r.updateStatus(ctx, vdi, &settings, claim, running, dep, svc, live, mark, serving)
	if err != nil {
		return result, err
	}
	switch {
	case held != nil && held.reason == reasonSessionUnknown:
		result.RequeueAfter = requeueSessionUnknown
	case held != nil && vdi.Status.SessionState != sessionBusy:
		// This pass saw the session end; the next one changes the pod.
		result.RequeueAfter = time.Second
	}
	return r.endPass(ctx, vdi, &settings, served, result, mark)
}

// reportHeld says on UpdatePending what pod change waits, and on what.
func reportHeld(vdi *vdiv1alpha1.VdiInstance, held *heldUpdate) {
	switch {
	case held == nil:
		setCondition(vdi, ConditionUpdatePending, false, "UpToDate", "")
	case held.reason == reasonSessionUnknown:
		setCondition(vdi, ConditionUpdatePending, true, held.reason,
			"waiting for Sunshine to say whether a session runs: "+strings.Join(held.changes, ", "))
	default:
		setCondition(vdi, ConditionUpdatePending, true, held.reason,
			"waiting for the session to end: "+strings.Join(held.changes, ", "))
	}
}

// endPass talks to Sunshine's admin API, once the status says whether
// it answers: the former owner's clients, the admin password, pairing.
func (r *VdiInstanceReconciler) endPass(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
	served *vdiv1alpha1.VdiPairing, result ctrl.Result, mark string,
) (ctrl.Result, error) {
	var err error
	if unpairing(vdi, mark) || firstOwner(vdi) {
		if result, err = r.unpairFormerClients(ctx, vdi, settings, result, mark); err != nil {
			return result, err
		}
	} else if err := r.settleAdminPassword(ctx, vdi); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.retryBridgeClient(ctx, vdi, mark); err != nil {
		return ctrl.Result{}, err
	}
	return r.reconcilePairing(ctx, vdi, served, result, mark)
}

// dropOffWindowBase drops a base its own address took, 47989 say, from a
// desktop that now needs node ports: its Service would be refused.
func dropOffWindowBase(vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec) {
	if nodeWindow(settings.Expose.Type) && vdi.Status.BasePort != 0 && !nodePortBaseValid(vdi.Status.BasePort) {
		vdi.Status.BasePort = 0
	}
}

// chooseBasePort honours a pinned port, else takes the lowest free window.
func (r *VdiInstanceReconciler) chooseBasePort(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
) (int32, error) {
	if !nodeWindow(settings.Expose.Type) {
		if vdi.Spec.Expose.BasePort != 0 {
			return vdi.Spec.Expose.BasePort, nil
		}
		return ownAddressBasePort, nil
	}
	pinned := vdi.Spec.Expose.BasePort
	if pinned != 0 && !nodePortBaseValid(pinned) {
		return 0, fmt.Errorf("basePort %d leaves the NodePort range %d-%d", pinned, nodePortMin, nodePortMax)
	}
	// Two desktops pinned to one window would refuse each other forever
	// if pins counted here; the first to hold it keeps it.
	held, err := r.heldNodePorts(ctx, vdi, pinned == 0)
	if err != nil {
		return 0, err
	}
	if pinned == 0 {
		if base, ok, err := r.formerWindow(ctx, vdi, held); err != nil || ok {
			return base, err
		}
		return allocateNodePortBase(held)
	}
	if port, holder, taken := held.conflict(pinned); taken {
		return 0, &portConflictError{base: pinned, port: port, holder: holder}
	}
	return pinned, nil
}

// heldNodePorts lists the node ports other desktops hold or, with pins,
// have asked for, and those any Service in the cluster holds. Both are
// read uncached: allocation is rare, a stale read hands out a window
// twice, and the cache does not carry foreign Services.
func (r *VdiInstanceReconciler) heldNodePorts(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, pins bool,
) (heldPorts, error) {
	held := heldPorts{}
	desktops := &vdiv1alpha1.VdiInstanceList{}
	if err := r.reader().List(ctx, desktops); err != nil {
		return nil, err
	}
	classes := &vdiv1alpha1.VdiClassList{}
	if err := r.List(ctx, classes); err != nil {
		return nil, err
	}
	classByName := make(map[string]*vdiv1alpha1.VdiClass, len(classes.Items))
	for i := range classes.Items {
		classByName[classes.Items[i].Name] = &classes.Items[i]
	}
	for i := range desktops.Items {
		other := &desktops.Items[i]
		if other.UID == vdi.UID || !nodeWindow(resolve(other, classByName[other.Spec.ClassName]).Expose.Type) {
			continue
		}
		holder := "VdiInstance " + other.Namespace + "/" + other.Name
		if other.Status.BasePort != 0 {
			held.holdWindow(other.Status.BasePort, holder)
		}
		if pins && other.Spec.Expose.BasePort != 0 {
			held.holdWindow(other.Spec.Expose.BasePort, holder)
		}
	}
	services := &corev1.ServiceList{}
	if err := r.reader().List(ctx, services); err != nil {
		return nil, err
	}
	for i := range services.Items {
		svc := &services.Items[i]
		if metav1.IsControlledBy(svc, vdi) || formerService(svc, vdi) {
			continue
		}
		for _, p := range svc.Spec.Ports {
			if p.NodePort != 0 {
				held.hold(p.NodePort, "Service "+svc.Namespace+"/"+svc.Name)
			}
		}
	}
	return held, nil
}

// formerWindow is the window of the Service a former desktop of this
// name left, deleted with orphans, while no one else holds it: the pod
// it left, taken with its Deployment, listens there. Another window
// would name, in the status and the policy, ports nothing answers on,
// and the change that moves the pod would wait on a session it cannot
// read.
func (r *VdiInstanceReconciler) formerWindow(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, held heldPorts,
) (int32, bool, error) {
	svc := &corev1.Service{}
	err := r.reader().Get(ctx, client.ObjectKey{Name: vdi.Name, Namespace: vdi.Namespace}, svc)
	if apierrors.IsNotFound(err) || (err == nil && !formerService(svc, vdi)) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	for _, p := range svc.Spec.Ports {
		if p.Name != "http" {
			continue
		}
		base := p.Port - sunshine.OffsetHTTP
		if _, _, taken := held.conflict(base); !nodePortBaseValid(base) || taken {
			return 0, false, nil
		}
		return base, true, nil
	}
	return 0, false, nil
}

// formerService is the Service a former desktop of vdi's name left.
func formerService(svc *corev1.Service, vdi *vdiv1alpha1.VdiInstance) bool {
	return svc.Namespace == vdi.Namespace && svc.Name == vdi.Name &&
		metav1.GetControllerOf(svc) == nil && svc.Labels[labelManagedBy] == managedBy
}

// releaseWindow drops a window the API server refused node ports for, so
// the next pass allocates another or, for a pinned base, names the holder.
func (r *VdiInstanceReconciler) releaseWindow(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, cause error,
) (ctrl.Result, error) {
	// A Service the cache missed holds these ports itself; its window stays.
	err := r.reader().Get(ctx, client.ObjectKey{Name: vdi.Name, Namespace: vdi.Namespace}, &corev1.Service{})
	switch {
	case err == nil:
		logf.FromContext(ctx).V(1).Info("retrying after a stale read", "cause", cause.Error())
		return ctrl.Result{RequeueAfter: time.Second}, nil
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, err
	}
	logf.FromContext(ctx).Info("node ports taken, giving up the window", "basePort", vdi.Status.BasePort)
	vdi.Status.BasePort = 0
	return r.fail(ctx, vdi, ConditionNetworkReady, "PortConflict", cause)
}

// reader reads past the cache.
func (r *VdiInstanceReconciler) reader() client.Reader {
	if r.APIReader == nil {
		return r.Client
	}
	return r.APIReader
}

// ensureAdminSecret returns the key the home's record of whose clients
// it holds is made with. A Secret a former desktop of this name left
// keeps its password and key only with a home its own owner's mark
// names, taken along: whoever owned it may have read them, and a fresh
// Sunshine would start on them.
// One a deleted desktop still controls goes with a home garbage
// collection takes: SetControllerReference matches the name, not the
// UID.
// renew: no home of this owner's is taken along.
func (r *VdiInstanceReconciler) ensureAdminSecret(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, renew bool,
) ([]byte, error) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: adminSecretName(vdi), Namespace: vdi.Namespace}}
	_, err := r.createOrUpdate(ctx, secret, func() error {
		labelManaged(secret, vdi.Name)
		former := secret.UID != "" && !metav1.IsControlledBy(secret, vdi)
		if secret.Data == nil || (former && (renew || metav1.GetControllerOf(secret) != nil)) {
			secret.Data = map[string][]byte{}
		}
		if len(secret.Data[adminPasswordKey]) == 0 {
			password, err := newAdminPassword()
			if err != nil {
				return err
			}
			secret.Data[adminPasswordKey] = password
		}
		if len(secret.Data[clientsKeyKey]) == 0 {
			key, err := newAdminPassword()
			if err != nil {
				return err
			}
			secret.Data[clientsKeyKey] = key
		}
		secret.Data["username"] = []byte(adminUser)
		return controllerutil.SetControllerReference(vdi, secret, r.Scheme)
	})
	return secret.Data[clientsKeyKey], err
}

// ensureHome creates the home volume once. It outlives every restart
// of the desktop and goes away with the instance.
func (r *VdiInstanceReconciler) ensureHome(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, mark string,
) error {
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: homeClaimName(vdi), Namespace: vdi.Namespace}}
	_, err := r.createOrUpdate(ctx, pvc, func() error {
		// A desktop deleted a moment ago leaves its home to garbage
		// collection. Taken by a new desktop of the same name, it would
		// vanish under it once collected.
		if owner := metav1.GetControllerOf(pvc); owner != nil && owner.UID != vdi.UID {
			return fmt.Errorf("home %s still belongs to a deleted desktop of this name", pvc.Name)
		}
		labelManaged(pvc, vdi.Name)
		recordClients(vdi, pvc, mark)
		// A bound claim accepts next to no change. One a former desktop
		// left becomes this one's, and goes with it.
		if pvc.UID != "" {
			return controllerutil.SetControllerReference(vdi, pvc, r.Scheme)
		}
		pvc.Spec = corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: settings.Home.StorageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: settings.Home.Size},
			},
		}
		return controllerutil.SetControllerReference(vdi, pvc, r.Scheme)
	})
	if err != nil {
		return err
	}
	vdi.Status.HomeSize = homeSize(pvc)
	return nil
}

var errNoSandboxSCCRole = errors.New("does not exist: the desktop starts once it does")

const reasonNoSandboxSCCRole = "SandboxSCCRoleMissing"

func sandboxReason(err error) string {
	if errors.Is(err, errNoSandboxSCCRole) {
		return reasonNoSandboxSCCRole
	}
	return "SandboxIdentity"
}

// ensureSandboxIdentity gives a sandbox desktop a service account of
// its own and, on OpenShift, binds only that account to the
// nested-container SCC, or the SCC role the manager was given. Other
// desktops keep the namespace default and its restricted SCC. It
// returns the pull secrets the default account carries, which the new
// account does not inherit.
func (r *VdiInstanceReconciler) ensureSandboxIdentity(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
) ([]corev1.LocalObjectReference, error) {
	meta := metav1.ObjectMeta{Name: sandboxAccountName(vdi), Namespace: vdi.Namespace}
	sa := &corev1.ServiceAccount{ObjectMeta: meta}
	binding := &rbacv1.RoleBinding{ObjectMeta: meta}
	if !ptr.Deref(settings.NestedSandboxes, false) {
		return nil, r.deleteOwned(ctx, vdi, binding, sa)
	}
	if _, err := r.createOrUpdate(ctx, sa, func() error {
		labelManaged(sa, vdi.Name)
		// The desktop never sees a token of this account.
		sa.AutomountServiceAccountToken = ptr.To(false)
		return controllerutil.SetControllerReference(vdi, sa, r.Scheme)
	}); err != nil {
		return nil, err
	}

	role := r.SandboxSCCRole
	if role == "" {
		role = NestedSCCRole
	}
	err := r.reader().Get(ctx, client.ObjectKey{Name: role}, &rbacv1.ClusterRole{})
	switch {
	case apierrors.IsNotFound(err) && r.SandboxSCCRole != "":
		return nil, fmt.Errorf("ClusterRole %s, named by the manager's --sandbox-scc-role, %w", role, errNoSandboxSCCRole)
	case apierrors.IsNotFound(err):
		// Not OpenShift: Pod Security Admission decides, nothing to bind.
	case err != nil:
		return nil, err
	default:
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}
		_, err := r.createOrUpdate(ctx, binding, func() error {
			if binding.UID != "" && binding.RoleRef != ref {
				return errOtherRole
			}
			labelManaged(binding, vdi.Name)
			binding.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sa.Name, Namespace: sa.Namespace}}
			binding.RoleRef = ref
			return controllerutil.SetControllerReference(vdi, binding, r.Scheme)
		})
		if errors.Is(err, errOtherRole) {
			// The role was renamed: its deletion brings the pass that binds the new one.
			err = r.deleteOwned(ctx, vdi, binding)
		}
		if err != nil {
			return nil, err
		}
	}

	def := &corev1.ServiceAccount{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: "default", Namespace: vdi.Namespace}, def); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	var pullSecrets []corev1.LocalObjectReference
	for _, ref := range def.ImagePullSecrets {
		// OpenShift's own registry credential is tied to the default account.
		if !strings.HasPrefix(ref.Name, "default-dockercfg-") {
			pullSecrets = append(pullSecrets, ref)
		}
	}
	return pullSecrets, nil
}

func (r *VdiInstanceReconciler) ensureDeployment(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, running bool,
	pullSecrets []corev1.LocalObjectReference, seccomp *corev1.SeccompProfile,
) (dep *appsv1.Deployment, held *heldUpdate, live *sessionRead, err error) {
	fsGroup, err := r.podFSGroup(ctx, vdi, settings)
	if err != nil {
		if !running {
			// A stop never waits on the template: the pod holds a GPU share and CPU.
			err = errors.Join(err, r.scaleToZero(ctx, vdi))
		}
		return nil, nil, nil, err
	}
	dep = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: vdi.Name, Namespace: vdi.Namespace}}
	_, err = r.createOrUpdate(ctx, dep, func() error {
		held, live = nil, nil
		// The pod keeps this one label: another would restart every desktop.
		labels := map[string]string{labelInstance: vdi.Name}
		replicas := int32(1)
		if !running {
			replicas = 0
		}
		labelManaged(dep, vdi.Name)
		dep.Spec.Replicas = &replicas
		// The home volume and the ports belong to one pod at a time.
		dep.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		if dep.UID == "" {
			dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		}
		current := dep.Spec.Template.DeepCopy()
		dep.Spec.Template.Labels = labels
		fillPodSpec(vdi, settings, &dep.Spec.Template.Spec, pullSecrets, seccomp, r.bridgeImage(), r.relayImage(), fsGroup)
		restart := stampRestart(ctx, vdi, &dep.Spec.Template)
		restart = stampUnpair(vdi, &dep.Spec.Template) || restart
		// A new template restarts the pod and would end the session under
		// its user. Without a ready pod there is no session to end. A
		// restart request, or an unpair's, ends it on purpose, held
		// changes included.
		if dep.UID != "" && running && !restart && dep.Status.ReadyReplicas > 0 {
			if changes := templateChanges(current, &dep.Spec.Template); len(changes) > 0 {
				reason, read, holdErr := r.sessionHold(ctx, vdi)
				if holdErr != nil {
					return holdErr
				}
				live = read
				if reason != "" {
					held = &heldUpdate{reason: reason, changes: changes}
					dep.Spec.Template = *current
				}
			}
		}
		return controllerutil.SetControllerReference(vdi, dep, r.Scheme)
	})
	return dep, held, live, err
}

// sessionHold says why a pod change must wait, empty when it need not.
// Busy as of the last probe is reason enough. Free is up to requeueReady
// old, so Sunshine is asked again. No answer is no proof nobody watches.
func (r *VdiInstanceReconciler) sessionHold(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (string, *sessionRead, error) {
	if vdi.Status.SessionState == sessionBusy {
		return reasonSessionBusy, nil, nil
	}
	pod, err := r.findPod(ctx, vdi)
	if err != nil {
		return "", nil, err
	}
	live := r.readSession(ctx, vdi, pod)
	if !live.answered() {
		return reasonSessionUnknown, live, nil
	}
	switch live.info.SessionState() {
	case sessionFree:
		return "", live, nil
	case sessionBusy:
		return reasonSessionBusy, live, nil
	}
	return reasonSessionUnknown, live, nil
}

// fillPodSpec fills the pod in place. Fields it does not name keep what
// the API server defaulted, so an unchanged instance writes nothing.
func fillPodSpec(
	vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, pod *corev1.PodSpec,
	pullSecrets []corev1.LocalObjectReference, seccomp *corev1.SeccompProfile, bridgeImage, relayImage string,
	fsGroup int64,
) {
	base := vdi.Status.BasePort
	web := strconv.Itoa(int(base + sunshine.OffsetWeb))

	pod.Hostname = vdi.Name
	// A desktop runs whatever its user starts; none of it gets an API token.
	pod.AutomountServiceAccountToken = ptr.To(false)
	pod.EnableServiceLinks = ptr.To(false)
	pod.TerminationGracePeriodSeconds = ptr.To(int64(10))
	pod.ImagePullSecrets = append(append([]corev1.LocalObjectReference{}, settings.ImagePullSecrets...), pullSecrets...)
	if len(pod.ImagePullSecrets) == 0 {
		pod.ImagePullSecrets = nil
	}
	// Unset is nil, as before placement existed: desktops without one keep their pod.
	place := ptr.Deref(settings.Placement, vdiv1alpha1.Placement{})
	pod.NodeSelector = place.NodeSelector
	pod.Tolerations = place.Tolerations
	pod.Affinity = place.Affinity
	pod.PriorityClassName = place.PriorityClassName
	pod.RuntimeClassName = place.RuntimeClassName
	if pod.SecurityContext == nil {
		pod.SecurityContext = &corev1.PodSecurityContext{}
	}
	psc := pod.SecurityContext
	psc.RunAsNonRoot = ptr.To(true)
	psc.SeccompProfile = seccomp
	sandbox := ptr.Deref(settings.NestedSandboxes, false)
	if sandbox {
		pod.ServiceAccountName = sandboxAccountName(vdi)
		pod.DeprecatedServiceAccount = pod.ServiceAccountName
		// Its own user namespace is what makes the rest safe to grant:
		// every ID in the pod is an unprivileged one on the node.
		pod.HostUsers = ptr.To(false)
		// The SCC would default to root inside the namespace.
		psc.RunAsUser, psc.RunAsGroup, psc.FSGroup = ptr.To(desktopUID), ptr.To(desktopUID), ptr.To(desktopUID)
	} else {
		if pod.ServiceAccountName == sandboxAccountName(vdi) {
			pod.ServiceAccountName, pod.DeprecatedServiceAccount = "", ""
		}
		pod.HostUsers = nil
		// The user is the SCC's, or the image's where none runs. The group
		// is always set: no SCC runs in OpenShift's default namespace, nor
		// on plain Kubernetes, to give one.
		psc.RunAsUser, psc.RunAsGroup = nil, nil
		psc.FSGroup = ptr.To(fsGroup)
	}
	// The default, Always, walks the whole home at every start.
	psc.FSGroupChangePolicy = ptr.To(corev1.FSGroupChangeOnRootMismatch)
	pod.Volumes = []corev1.Volume{
		{Name: "home", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: homeClaimName(vdi)},
		}},
		// The default 64Mi of /dev/shm starves browsers and games.
		{Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium: corev1.StorageMediumMemory, SizeLimit: ptr.To(resource.MustParse("1Gi")),
		}}},
		// Read through the fsGroup, which every desktop's user is in.
		{Name: "admin", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  adminSecretName(vdi),
			Items:       []corev1.KeyToPath{{Key: adminPasswordKey, Path: adminPasswordKey}},
			DefaultMode: ptr.To(int32(0o440)),
		}}},
	}

	desktop, bridge := podContainer(pod, containerName), podContainer(pod, bridgeName)
	relayC := podContainer(pod, relay.Container)
	pod.Containers = []corev1.Container{desktop}
	vm := vdi.Status.Isolation == vdiv1alpha1.IsolationVM
	if browserPlay(settings) {
		fillBridge(&bridge, bridgeImage, vm)
		pod.Containers = append(pod.Containers, bridge)
		pod.Volumes = append(pod.Volumes, bridgeVolume())
	}
	fillRelay(&relayC, relayImage, base, vm)
	pod.Containers = append(pod.Containers, relayC)
	c := &pod.Containers[0]
	c.Image = settings.Image
	if settings.ImagePullPolicy != "" {
		c.ImagePullPolicy = settings.ImagePullPolicy
	}
	c.Resources = settings.Resources
	// The session writes there why it stopped, see unmetNeeds. The log's
	// tail instead would carry any program's words into the status.
	c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	c.Env = []corev1.EnvVar{
		{Name: "DESKUBE_NAME", Value: vdi.Name},
		{Name: "DESKUBE_PORT", Value: strconv.Itoa(int(base))},
		// In the environment it sat in PID 1's environ and the runtime's container config.
		{Name: "DESKUBE_ADMIN_PASSWORD_FILE", Value: adminPasswordFile},
		// The web UI only accepts writes from origins it was told about.
		// The node address is what a NodePort client browses to.
		{Name: "DESKUBE_HOST_IP", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "status.hostIP"},
		}},
		// lan admits the relay, on localhost, and the manager on the pod IP of
		// a pod with no relay.
		{Name: "DESKUBE_WEB_UI_ALLOWED", Value: webUIAllowed(settings)},
	}
	if host := vdi.Spec.Expose.Host; host != "" {
		c.Env = append(c.Env, corev1.EnvVar{Name: "DESKUBE_WEB_ORIGINS", Value: "https://" + net.JoinHostPort(host, web)})
	}
	if settings.Stream.Encoder != "" {
		c.Env = append(c.Env, corev1.EnvVar{Name: "DESKUBE_ENCODER", Value: settings.Stream.Encoder})
	}
	if settings.Stream.KeyboardLayout != "" {
		c.Env = append(c.Env, corev1.EnvVar{Name: "DESKUBE_KEYBOARD_LAYOUT", Value: settings.Stream.KeyboardLayout})
	}
	c.Env = append(c.Env, corev1.EnvVar{Name: clipboardEnv, Value: clipboardValue(clipboardOn(settings))})
	c.Ports = make([]corev1.ContainerPort, 0, len(sunshine.Ports))
	for _, p := range sunshine.Ports {
		c.Ports = append(c.Ports, corev1.ContainerPort{
			Name: p.Name, ContainerPort: base + p.Offset, Protocol: corev1.Protocol(p.Protocol),
		})
	}
	c.VolumeMounts = []corev1.VolumeMount{
		{Name: "home", MountPath: homePath},
		{Name: "shm", MountPath: "/dev/shm"},
		// One file, by subPath: the kubelet never refreshes it, so a
		// rotated password reaches no process of the pod. The pod after
		// the unpair's restart mounts it fresh.
		{Name: "admin", MountPath: adminPasswordFile, SubPath: adminPasswordKey, ReadOnly: true},
	}
	c.SecurityContext = &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAll}},
	}
	if sandbox {
		// A sandbox mounts a fresh /proc, which the kernel refuses while
		// parts of the outer one are hidden.
		c.SecurityContext.ProcMount = ptr.To(corev1.UnmaskedProcMount)
	}
	// Every field is spelled out: a defaulted one would read as a change.
	c.ReadinessProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/serverinfo", Port: intstr.FromInt32(base), Scheme: corev1.URISchemeHTTP,
		}},
		PeriodSeconds: 5, TimeoutSeconds: 2, SuccessThreshold: 1, FailureThreshold: 3,
	}
}

// podContainer is the pod's container of that name, or a new one: one
// the API server defaulted keeps those fields.
func podContainer(pod *corev1.PodSpec, name string) corev1.Container {
	for _, c := range pod.Containers {
		if c.Name == name {
			return c
		}
	}
	return corev1.Container{Name: name}
}

// ensureService makes none for type None: the manager reads Sunshine
// through the relay, the bridge on 127.0.0.1, doors dial the bridge.
// One would only name the stream ports to every pod in the cluster.
func (r *VdiInstanceReconciler) ensureService(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
) (*corev1.Service, error) {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: vdi.Name, Namespace: vdi.Namespace}}
	if settings.Expose.Type == vdiv1alpha1.ExposeNone {
		err := r.deleteOwned(ctx, vdi, svc)
		// A former desktop's, which another type would take over, holds node ports.
		if err == nil && formerService(svc, vdi) {
			err = client.IgnoreNotFound(r.Delete(ctx, svc, client.Preconditions{UID: ptr.To(svc.UID)}))
		}
		return svc, err
	}
	_, err := r.createOrUpdate(ctx, svc, func() error {
		labelManaged(svc, vdi.Name)
		// The manager writes its endpoints: see ensureEndpoints.
		svc.Spec.Selector = nil
		svc.Spec.Type = corev1.ServiceTypeNodePort
		svc.Spec.AllocateLoadBalancerNodePorts = nil
		if settings.Expose.Type == vdiv1alpha1.ExposeLoadBalancer {
			svc.Spec.Type = corev1.ServiceTypeLoadBalancer
			// Random node ports would split the windows NodePort desktops need.
			svc.Spec.AllocateLoadBalancerNodePorts = ptr.To(false)
		}
		svc.Spec.Ports = servicePorts(vdi.Status.BasePort, svc.Spec.Type == corev1.ServiceTypeNodePort, webOpen(settings))
		return controllerutil.SetControllerReference(vdi, svc, r.Scheme)
	})
	return svc, err
}

// webOpen says whether the web port takes any source, on the Service and
// through the NetworkPolicy.
func webOpen(settings *vdiv1alpha1.VdiClassSpec) bool {
	return ptr.Deref(settings.Expose.WebUI, false)
}

// servicePorts maps each Sunshine port 1:1, so the desktop and the
// outside agree on the numbers RTSP advertises.
func servicePorts(base int32, pinNodePorts, web bool) []corev1.ServicePort {
	ports := make([]corev1.ServicePort, 0, len(sunshine.Ports))
	for _, p := range sunshine.Ports {
		if p.Offset == sunshine.OffsetWeb && !web {
			continue
		}
		n := base + p.Offset
		sp := corev1.ServicePort{
			Name:       p.Name,
			Protocol:   corev1.Protocol(p.Protocol),
			Port:       n,
			TargetPort: intstr.FromInt32(n),
		}
		if pinNodePorts {
			sp.NodePort = n
		}
		ports = append(ports, sp)
	}
	return ports
}

// ensureOwnerRBAC lets the owner read the instance, write to it, ask to
// pair it, and, with the web UI published, read its admin password, of
// no use to the owner otherwise. RBAC cannot tell one field from
// another: config/policy narrows the writes to annotations, a restart
// among them.
// The owner of a desktop no pool controls also gets the claim verbs, to
// claim it. A pool's desktop is claimed from the pool, with the verbs
// that come with the pool.
// Under NoOwnerBindings it makes none, and only deletes: a delete goes
// through where the platform refuses to create or change such a binding.
func (r *VdiInstanceReconciler) ensureOwnerRBAC(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, settled bool,
) error {
	named := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: vdi.Namespace} }
	role := &rbacv1.Role{ObjectMeta: named(ownerName(vdi))}
	binding := &rbacv1.RoleBinding{ObjectMeta: named(role.Name)}
	claims := &rbacv1.RoleBinding{ObjectMeta: named(ownerClaimName(vdi))}
	if vdi.Spec.Owner == "" || r.NoOwnerBindings {
		return r.deleteOwned(ctx, vdi, claims, binding, role)
	}
	if _, err := r.createOrUpdate(ctx, role, func() error {
		labelManaged(role, vdi.Name)
		// The admin Secret only once Sunshine holds this owner's clients
		// alone: before, its password is one the unpair still changes.
		role.Rules = ownerRules(vdi, ptr.Deref(settings.Expose.WebUI, false) && settled)
		return controllerutil.SetControllerReference(vdi, role, r.Scheme)
	}); err != nil {
		return err
	}
	if err := r.bindOwner(ctx, vdi, binding, "Role", role.Name); err != nil {
		return err
	}
	if pooledBy(vdi) != "" {
		return r.deleteOwned(ctx, vdi, claims)
	}
	return r.bindOwner(ctx, vdi, claims, "ClusterRole", r.claimUserRole())
}

// revokeFormerOwner deletes the owner's bindings that name another than
// spec.owner, before any step that may end the pass early: a missing
// class or a child that fails to apply would leave a former owner
// reading and restarting the new owner's desktop. ensureOwnerRBAC binds
// the new owner once the pass gets there.
// It drops status.pairing with them, at once: the former owner's last
// pairing, the name they gave their client among it, is theirs.
// Under NoOwnerBindings the owner's own go too, and status.pairing stays.
// From the cache: bindings an older manager left unlabeled reach it
// through unlabeledSweep, once at start, not through a read per pass.
func (r *VdiInstanceReconciler) revokeFormerOwner(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) error {
	owner := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: vdi.Spec.Owner}}
	// Until a full pass, past the cache too: a desktop of this name,
	// deleted with orphans, may have left bindings a manager before
	// 2026-11-08 made unlabeled. The cache never holds them, the sweep
	// has no controller to go by, and an unowned desktop's pass deletes
	// from the cache alone: the former owner would keep them for good.
	// One uncached read per name, on a new desktop's first passes only.
	var read client.Reader = r.Client
	if vdi.Status.ObservedGeneration == 0 {
		read = cacheThenAPI{Client: r.Client, api: r.reader()}
	}
	revoked := false
	for _, made := range []struct {
		name string
		ref  rbacv1.RoleRef
	}{
		{ownerName(vdi), rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: ownerName(vdi)}},
		{ownerClaimName(vdi), rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: r.claimUserRole()}},
	} {
		name := made.name
		binding := &rbacv1.RoleBinding{}
		err := read.Get(ctx, client.ObjectKey{Name: name, Namespace: vdi.Namespace}, binding)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		owners := vdi.Spec.Owner != "" && equality.Semantic.DeepEqual(binding.Subjects, owner)
		// One a desktop of this name left, deleted with orphans, is a
		// former owner's too. Unlabeled, its role tells it from an
		// admin's of the same name.
		orphaned := metav1.GetControllerOf(binding) == nil &&
			(binding.Labels[labelManagedBy] == managedBy || binding.RoleRef == made.ref)
		if (owners && !r.NoOwnerBindings) || (!metav1.IsControlledBy(binding, vdi) && !orphaned) {
			continue
		}
		logf.FromContext(ctx).Info("removing an owner binding", "binding", name, "former", !owners)
		err = r.Delete(ctx, binding, client.Preconditions{UID: ptr.To(binding.UID)})
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		revoked = revoked || !owners
	}
	if !revoked || vdi.Status.Pairing == nil {
		return nil
	}
	before := vdi.DeepCopy()
	vdi.Status.Pairing = nil
	return r.Status().Patch(ctx, vdi, client.MergeFrom(before))
}

func (r *VdiInstanceReconciler) bindOwner(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, binding *rbacv1.RoleBinding, kind, role string,
) error {
	ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: role}
	_, err := r.createOrUpdate(ctx, binding, func() error {
		if binding.UID != "" && binding.RoleRef != ref {
			return errOtherRole
		}
		labelManaged(binding, vdi.Name)
		binding.Subjects = []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: vdi.Spec.Owner}}
		binding.RoleRef = ref
		return controllerutil.SetControllerReference(vdi, binding, r.Scheme)
	})
	if errors.Is(err, errOtherRole) {
		// A binding keeps its role for life: deleted, it is made again on
		// the pass its deletion brings.
		return r.deleteOwned(ctx, vdi, binding)
	}
	return err
}

// ownerRules names the one desktop, and grants neither list nor watch:
// both ignore resourceNames. With them every owner read every desktop of
// the namespace.
// create on pairing requests takes no name, so an owner may ask for any
// desktop of the namespace: config/policy holds spec.user to the
// requester, and a pass serves the desktop owner's alone. No verb lets
// an owner read a request, their own included: a pending one carries
// its PIN, and pairs whoever presents it first.
func ownerRules(vdi *vdiv1alpha1.VdiInstance, webUI bool) []rbacv1.PolicyRule {
	group := []string{vdiv1alpha1.GroupVersion.Group}
	rules := []rbacv1.PolicyRule{
		{
			APIGroups: group, Resources: []string{"vdiinstances"},
			ResourceNames: []string{vdi.Name}, Verbs: []string{verbGet, "update", "patch"},
		},
		{APIGroups: group, Resources: []string{"vdipairings"}, Verbs: []string{"create"}},
	}
	if webUI {
		rules = append(rules, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"secrets"},
			ResourceNames: []string{adminSecretName(vdi)}, Verbs: []string{verbGet},
		})
	}
	return rules
}

// updateStatus reuses live, Sunshine's answer to the pod change check
// this pass, when there was one: the status then shows what the change
// was decided on. serving is the pod the Services' endpoints name.
func (r *VdiInstanceReconciler) updateStatus(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
	claim *vdiv1alpha1.VdiClaim, running bool, dep *appsv1.Deployment, svc *corev1.Service, live *sessionRead,
	mark string, serving *corev1.Pod,
) (ctrl.Result, error) {
	r.quota.done(desktopRetry(client.ObjectKeyFromObject(vdi)))
	vdi.Status.AdminSecret = adminSecretName(vdi)
	vdi.Status.ObservedGeneration = vdi.Generation
	vdi.Status.Restart = dep.Spec.Template.Annotations[annotationRestart]
	// The template as it stands: turned on during a session, the agent
	// starts with the next pod, and no door offers it before.
	vdi.Status.Clipboard = vdi.Status.Bridge != "" && clipboardOn(settings) && agentStarts(&dep.Spec.Template)
	links, err := r.doorLinks(ctx, vdi)
	if err != nil {
		return ctrl.Result{}, err
	}
	vdi.Status.Links = links

	pod, err := r.findPod(ctx, vdi)
	if err != nil {
		return ctrl.Result{}, err
	}
	vdi.Status.RunningSince = scheduledAt(pod)
	// The readiness probe is Sunshine answering, so a ready pod streams.
	podReady := dep.Status.ReadyReplicas > 0
	refused := podRefused(ctx, vdi, dep, podReady, running)
	reason, message := reportNeeds(vdi, pod, podReady)
	reason, message = refused.over(vdi.Namespace, reason, message)
	setCondition(vdi, ConditionPodReady, podReady, reason, message)

	reached, wayIn := r.reportNetwork(ctx, vdi, settings, svc, pod)

	streaming := false
	vdi.Status.SessionState = ""
	if podReady && reached {
		if live == nil {
			live = r.readSession(ctx, vdi, pod)
		}
		message := ""
		if streaming = live.answered(); streaming {
			vdi.Status.SessionState = live.info.SessionState()
		} else {
			// The cause names the pod and quotes client-go: a desktop's
			// owner reads its status, not its pod.
			message = streamingDown
			logf.FromContext(ctx).Info("Sunshine does not answer", "cause", live.cause())
		}
		setCondition(vdi, ConditionStreamingReady, streaming, "ServerInfo", message)
	} else {
		setCondition(vdi, ConditionStreamingReady, false, "PodNotReady", "")
	}
	if stampSession(vdi) {
		r.readStream(ctx, vdi)
	}

	ready := podReady && streaming && wayIn
	reason, _ = refused.over(vdi.Namespace, "Aggregate", "")
	switch {
	case ready && (serving == nil || pod == nil || serving.UID != pod.UID):
		// The Services select no pod: until the manager names this one,
		// no client reaches it.
		ready, reason = false, "EndpointsPending"
	case ready && unpairing(vdi, mark):
		ready, reason = false, ConditionUnpairPending
	}
	setCondition(vdi, ConditionReady, ready, reason, "")

	idleLeft, stopped, err := r.trackIdle(ctx, vdi, claim, settings.IdleTimeout, running, ready)
	if err != nil {
		return ctrl.Result{}, err
	}
	running = running && !stopped
	vdi.Status.Phase = refused.phase(phase(running, ready, pod, len(vdi.Status.UnmetNeeds) > 0))

	if err := r.Status().Update(ctx, vdi); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case !running && pod == nil:
		return ctrl.Result{}, nil
	case ready && idleLeft > 0 && idleLeft < requeueReady:
		return ctrl.Result{RequeueAfter: idleLeft + time.Second}, nil
	case ready:
		return ctrl.Result{RequeueAfter: requeueReady}, nil
	default:
		return ctrl.Result{RequeueAfter: requeueStarting}, nil
	}
}

// stampSession keeps sessionSince from the first pass that reads busy,
// and says when that is this one.
func stampSession(vdi *vdiv1alpha1.VdiInstance) (began bool) {
	switch {
	case vdi.Status.SessionState != sessionBusy:
		vdi.Status.SessionSince, vdi.Status.Stream = nil, nil
	case vdi.Status.SessionSince == nil:
		now := metav1.Now()
		vdi.Status.SessionSince = &now
		return true
	}
	return false
}

// readStream reads the session's stream once: Sunshine's log holds
// every session since it started, and grows. A session caught busy
// before Sunshine logged its start, or reconnected while busy, keeps
// what that one read said.
func (r *VdiInstanceReconciler) readStream(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) {
	api, _, detail := r.adminAPI(ctx, vdi)
	var stream *sunshine.Stream
	var err error
	if api != nil {
		stream, err = api.LastStream(ctx)
	}
	if stream == nil {
		logf.FromContext(ctx).V(1).Info("no stream read from Sunshine's log", "detail", detail, "error", errString(err))
		return
	}
	vdi.Status.Stream = &vdiv1alpha1.StreamStatus{
		Encoder: stream.Encoder, GPU: stream.GPU, Bitrate: stream.Bitrate,
		Width: stream.Width, Height: stream.Height, FPS: stream.FPS,
	}
}

// readSession asks Sunshine's /serverinfo whether a session runs.
func (r *VdiInstanceReconciler) readSession(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, pod *corev1.Pod,
) *sessionRead {
	dial, err := r.sunshineDial(vdi, pod)
	if err != nil {
		return &sessionRead{err: err}
	}
	probe := r.Probe
	if probe == nil {
		probe = sunshine.GetServerInfo
	}
	info, err := probe(ctx, dial)
	return &sessionRead{info: info, err: err}
}

// get on pods/exec is the WebSocket upgrade's, create SPDY's.
// config/policy/relay_exec.yaml limits both to the relay.
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create;get

// sunshineDial is how the manager reaches Sunshine, for /serverinfo and
// the admin API alike: through the pod's relay, which a pod on its own
// network and a Kata pod both take. A pod an older manager made has
// none: its address, until it is replaced.
func (r *VdiInstanceReconciler) sunshineDial(vdi *vdiv1alpha1.VdiInstance, pod *corev1.Pod) (sunshine.Dialer, error) {
	if pod == nil {
		return nil, errors.New("desktop pod not found yet")
	}
	if hasRelay(pod) {
		if r.Relay == nil {
			return noRelay{}, nil
		}
		return r.Relay.For(pod.Namespace, pod.Name), nil
	}
	if pod.Status.PodIP == "" || vdi.Status.BasePort == 0 {
		return nil, errors.New("desktop pod has no IP yet")
	}
	return sunshine.Host{Addr: pod.Status.PodIP, Base: vdi.Status.BasePort}, nil
}

// noRelay is the dialer of a manager given none, as in tests.
type noRelay struct{}

func (noRelay) DialSunshine(context.Context, string) (net.Conn, error) {
	return nil, errors.New("the manager runs with no exec dialer")
}

// findPod returns the instance's own pod, nil when there is none: one a
// ReplicaSet of its Deployment controls. The label alone is no proof:
// whoever may create pods in the namespace may set it, and the manager
// hands the pod the admin password.
func (r *VdiInstanceReconciler) findPod(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) (*corev1.Pod, error) {
	dep, owned, err := r.ownPods(ctx, vdi)
	if err != nil {
		return nil, err
	}
	// Recreate leaves the old pod terminating next to the new one. A
	// ReplicaSet the Deployment adopted runs another template.
	rank := func(o ownedPod) int {
		n := 0
		if o.pod.DeletionTimestamp.IsZero() {
			n += 2
		}
		if runsTemplate(o.rs, dep) {
			n++
		}
		return n
	}
	var found *ownedPod
	for i := range owned {
		if found == nil || rank(owned[i]) > rank(*found) {
			found = &owned[i]
		}
	}
	if found == nil {
		return nil, nil
	}
	return found.pod, nil
}

// podState says why the desktop is not up yet, in the kubelet's words.
func podState(pod *corev1.Pod) (reason, message string) {
	if pod == nil {
		return "NoPod", ""
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return w.Reason, w.Message
		}
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			return cond.Reason, cond.Message
		}
	}
	return string(pod.Status.Phase), ""
}

// trackIdle keeps lastActive fresh while a session runs and turns the
// desktop off once it sat free for idleTimeout: on the claim that holds
// it, through its pool for a pool's desktop, and in its status when no
// claim holds it. Never on spec.running: written there, the stop is put
// back by Argo CD's self-heal, which starts the desktop again.
// It returns how long the desktop may still idle, zero when no timeout
// applies, and whether it stopped the desktop this pass.
func (r *VdiInstanceReconciler) trackIdle(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, claim *vdiv1alpha1.VdiClaim,
	timeout *metav1.Duration, running, ready bool,
) (left time.Duration, stopped bool, err error) {
	vdi.Status.StopAt = nil
	if !running {
		vdi.Status.LastActive = nil
		return 0, false, nil
	}
	if !ready {
		return 0, false, nil
	}
	pool := poolOf(vdi)
	if pool != "" && vdi.Labels[labelClaim] == "" {
		// Nobody sits idle at a warm desktop: it stays up, and its clock
		// starts when a claim takes it.
		vdi.Status.LastActive = nil
		return 0, false, nil
	}
	now := metav1.Now()
	if vdi.Status.SessionState == sessionBusy || vdi.Status.LastActive == nil {
		vdi.Status.LastActive = &now
	}
	at, counting := idleStopAt(vdi, timeout)
	if !counting {
		return 0, false, nil
	}
	vdi.Status.StopAt = &metav1.Time{Time: at}
	if left = at.Sub(now.Time); left > 0 {
		return left, false, nil
	}
	if pool != "" {
		// The pool carries the stop to the desktop, or gives it back.
		return 0, false, r.idleClaim(ctx, vdi, timeout.Duration)
	}
	log := logf.FromContext(ctx).WithValues("idleTimeout", timeout.Duration)
	if claim != nil {
		log.Info("idle timeout reached, stopping the claim", "claim", claim.Name)
		if err := r.stopClaim(ctx, claim); err != nil {
			return 0, false, err
		}
	} else {
		log.Info("idle timeout reached, stopping the desktop")
		vdi.Status.IdleStopped = &now
	}
	vdi.Status.StopAt = nil
	message := "stopped after " + timeout.Duration.String() + " without a session"
	setCondition(vdi, ConditionReady, false, "IdleShutdown", message)
	return 0, true, nil
}

// idleStopAt says when the idle stop acts, for the status and the stop
// alike: lastActive plus the timeout. It counts time without a session,
// as Sunshine reports one, never time without input.
// counting is false while a session runs, while Sunshine said nothing,
// and while no timeout applies: zero is how a desktop turns off its
// class's.
func idleStopAt(vdi *vdiv1alpha1.VdiInstance, timeout *metav1.Duration) (at time.Time, counting bool) {
	if timeout == nil || timeout.Duration <= 0 || vdi.Status.SessionState != sessionFree ||
		vdi.Status.LastActive == nil {
		return time.Time{}, false
	}
	// Whole seconds, as the status stores it: the status names the very
	// time the stop acts on, and an unchanged one is no write.
	return vdi.Status.LastActive.Add(timeout.Duration).Truncate(time.Second), true
}

// Waiting reasons a retry does not cure on its own.
var failedWaiting = map[string]bool{
	"CrashLoopBackOff": true, "ImagePullBackOff": true, "ErrImagePull": true,
	"InvalidImageName": true, "CreateContainerConfigError": true, "CreateContainerError": true,
}

func phase(running, ready bool, pod *corev1.Pod, unmetNeeds bool) vdiv1alpha1.VdiInstancePhase {
	switch {
	case !running && pod != nil:
		return vdiv1alpha1.PhaseStopping
	case !running:
		return vdiv1alpha1.PhaseStopped
	case ready:
		return vdiv1alpha1.PhaseReady
	case unmetNeeds:
		// Between restarts the container runs a moment: its state alone reads Starting.
		return vdiv1alpha1.PhaseFailed
	case pod == nil || pod.Spec.NodeName == "":
		return vdiv1alpha1.PhaseProvisioning
	}
	if reason, _ := podState(pod); failedWaiting[reason] {
		return vdiv1alpha1.PhaseFailed
	}
	return vdiv1alpha1.PhaseStarting
}

// NetworkReady's reasons under expose type None.
const (
	reasonDoorOnly = "DoorOnly"
	reasonNoWayIn  = "NoWayIn"
)

// reportNetwork sets the client address and NetworkReady. reached: the
// manager may read Sunshine. wayIn: a client has a way to the desktop.
func (r *VdiInstanceReconciler) reportNetwork(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
	svc *corev1.Service, pod *corev1.Pod,
) (reached, wayIn bool) {
	if settings.Expose.Type == vdiv1alpha1.ExposeNone {
		vdi.Status.Address, vdi.Status.WebUI = "", ""
		if !browserPlay(settings) {
			setCondition(vdi, ConditionNetworkReady, false, reasonNoWayIn,
				"the desktop has no way in: expose type None publishes no address, and its browser is off: "+
					"an admin turns the browser on, or sets another type, on "+adminSetsOn(pooledBy(vdi) != ""))
			return true, false
		}
		setCondition(vdi, ConditionNetworkReady, true, reasonDoorOnly, "")
		return true, true
	}
	host, err := r.clientHost(ctx, vdi, svc, pod)
	if host != "" {
		vdi.Status.Address = net.JoinHostPort(host, strconv.Itoa(int(vdi.Status.BasePort)))
		vdi.Status.WebUI = "https://" + net.JoinHostPort(host, strconv.Itoa(int(vdi.Status.BasePort+sunshine.OffsetWeb)))
	}
	if !webOpen(settings) {
		vdi.Status.WebUI = ""
	}
	setCondition(vdi, ConditionNetworkReady, err == nil && host != "", "Address", errString(err))
	return host != "", host != ""
}

// clientHost is the address a Moonlight client dials.
func (r *VdiInstanceReconciler) clientHost(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, svc *corev1.Service, pod *corev1.Pod,
) (string, error) {
	if vdi.Spec.Expose.Host != "" {
		return vdi.Spec.Expose.Host, nil
	}
	if svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
		for _, ing := range svc.Status.LoadBalancer.Ingress {
			if ing.IP != "" {
				return ing.IP, nil
			}
			if ing.Hostname != "" {
				return ing.Hostname, nil
			}
		}
		return "", fmt.Errorf("load balancer address not assigned yet")
	}
	// NodePorts answer on every node, the one running the desktop has
	// the shortest path.
	nodeName := ""
	if pod != nil {
		nodeName = pod.Spec.NodeName
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return "", err
	}
	var fallback string
	for i := range nodes.Items {
		addr := nodeAddress(&nodes.Items[i])
		if addr == "" {
			continue
		}
		if nodes.Items[i].Name == nodeName {
			return addr, nil
		}
		if fallback == "" {
			fallback = addr
		}
	}
	if fallback == "" {
		return "", fmt.Errorf("no node address found")
	}
	return fallback, nil
}

func nodeAddress(node *corev1.Node) string {
	for _, t := range []corev1.NodeAddressType{corev1.NodeExternalIP, corev1.NodeInternalIP} {
		for _, a := range node.Status.Addresses {
			if a.Type == t && a.Address != "" {
				return a.Address
			}
		}
	}
	return ""
}

// fail records the error on a condition and asks for a retry.
func (r *VdiInstanceReconciler) fail(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, condition, reason string, cause error,
) (ctrl.Result, error) {
	if q := asQuotaRefusal(cause); q != nil {
		return r.waitQuota(ctx, vdi, condition, q)
	}
	setCondition(vdi, condition, false, reason, cause.Error())
	setCondition(vdi, ConditionReady, false, reason, "")
	vdi.Status.Phase, vdi.Status.StopAt = vdiv1alpha1.PhaseFailed, nil
	if err := r.Status().Update(ctx, vdi); err != nil && !apierrors.IsConflict(err) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, cause
}

// waitQuota reports what a quota refused, in words the desktop's person
// may read, and tries again later: the quota may free, or be raised.
func (r *VdiInstanceReconciler) waitQuota(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, condition string, q *quotaRefusal,
) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("refused by a quota", "desktop", vdi.Name, "detail", q.detail)
	setCondition(vdi, condition, false, q.reason, q.desktopMessage(vdi.Namespace))
	setCondition(vdi, ConditionReady, false, q.reason, "")
	vdi.Status.Phase, vdi.Status.StopAt = quotaPhase(q.reason), nil
	if err := r.Status().Update(ctx, vdi); err != nil && !apierrors.IsConflict(err) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.quota.next(desktopRetry(client.ObjectKeyFromObject(vdi)))}, nil
}

// quotaPhase: room may come by itself, a pod spec does not change itself.
func quotaPhase(reason string) vdiv1alpha1.VdiInstancePhase {
	if reason == reasonQuotaUnmet {
		return vdiv1alpha1.PhaseFailed
	}
	return vdiv1alpha1.PhaseProvisioning
}

// isTransient covers the two errors a stale informer cache produces.
func isTransient(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
}

func setCondition(vdi *vdiv1alpha1.VdiInstance, conditionType string, ok bool, reason, message string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	setConditionStatus(vdi, conditionType, status, reason, message)
}

func setConditionStatus(
	vdi *vdiv1alpha1.VdiInstance, conditionType string, status metav1.ConditionStatus, reason, message string,
) {
	if reason == "" {
		reason = "Unknown"
	}
	meta.SetStatusCondition(&vdi.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             sanitizeReason(reason),
		Message:            message,
		ObservedGeneration: vdi.Generation,
	})
}

// sanitizeReason keeps free form reasons valid as condition reasons.
func sanitizeReason(s string) string {
	var b strings.Builder
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "Unknown"
	}
	return b.String()
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// webUIAllowed is what desk-session writes to Sunshine's origin_web_ui_allowed.
func webUIAllowed(settings *vdiv1alpha1.VdiClassSpec) string {
	if ptr.Deref(settings.Expose.WebUI, false) {
		return "wan"
	}
	return "lan"
}

func adminSecretName(vdi *vdiv1alpha1.VdiInstance) string { return vdi.Name + "-sunshine-admin" }
func ownerName(vdi *vdiv1alpha1.VdiInstance) string       { return vdi.Name + "-owner" }

// Not -claims: a pool named <desktop>-owner binds its subjects under that name.
func ownerClaimName(vdi *vdiv1alpha1.VdiInstance) string { return vdi.Name + "-owner-claim" }
func homeClaimName(vdi *vdiv1alpha1.VdiInstance) string  { return vdi.Name + "-home" }

func sandboxAccountName(vdi *vdiv1alpha1.VdiInstance) string { return vdi.Name + "-desktop" }

// labelManaged keeps the labels others set. An empty instance names none.
func labelManaged(obj metav1.Object, instance string) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[labelManagedBy] = managedBy
	if instance != "" {
		labels[labelInstance] = instance
	}
	obj.SetLabels(labels)
}

// SetupWithManager registers the controller, its owned resources, the
// classes its instances name, the claims and pairing requests on them,
// the doors that serve them, and their namespaces' groups. A second
// controller keeps those classes from going away; both read the one
// index. A third seats the claims of each pool.
func (r *VdiInstanceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.quota = &quotaRetry{}
	if err := indexFields(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return err
	}
	if err := mgr.Add(&unlabeledSweep{r: r, synced: mgr.GetCache().WaitForCacheSync}); err != nil {
		return err
	}
	err := ctrl.NewControllerManagedBy(mgr).
		For(&vdiv1alpha1.VdiClass{}).
		Watches(&vdiv1alpha1.VdiInstance{}, handler.EnqueueRequestsFromMapFunc(classOfInstance)).
		Named("vdiclass").
		Complete(reconcile.Func(r.reconcileClass))
	if err != nil {
		return err
	}
	err = ctrl.NewControllerManagedBy(mgr).
		For(&vdiv1alpha1.VdiPool{}).
		Owns(&vdiv1alpha1.VdiInstance{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Watches(&vdiv1alpha1.VdiClaim{}, handler.EnqueueRequestsFromMapFunc(poolOfClaim)).
		Watches(&vdiv1alpha1.VdiClass{}, handler.EnqueueRequestsFromMapFunc(r.poolsOfClass)).
		Named("vdipool").
		Complete(reconcile.Func(r.reconcilePool))
	if err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&vdiv1alpha1.VdiInstance{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Watches(&vdiv1alpha1.VdiClass{}, handler.EnqueueRequestsFromMapFunc(r.desktopsOfClass)).
		Watches(&vdiv1alpha1.VdiClaim{}, handler.EnqueueRequestsFromMapFunc(desktopOfClaim)).
		// The Services select no pod: the manager follows its own, and
		// deletes the slices another writes.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(desktopOfLabeled), builder.WithPredicates(podMoves)).
		Watches(&discoveryv1.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(desktopOfLabeled)).
		// Its spec.namespace and status.namespaces alone say whose pods
		// reach the bridges: nothing else of it wakes a desktop.
		Watches(&vdiv1alpha1.VdiDoor{}, handler.EnqueueRequestsFromMapFunc(r.desktopsOfDoor),
			builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, doorServes))).
		// A request's spec is immutable and its status the manager's own:
		// only its creation and deletion are news to the desktop.
		Watches(&vdiv1alpha1.VdiPairing{}, handler.EnqueueRequestsFromMapFunc(desktopOfPairing),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Metadata alone: the groups are all of a namespace a desktop takes.
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.desktopsOfNamespace),
			builder.OnlyMetadata, builder.WithPredicates(groupsMoved)).
		// Its label alone sets a desktop's tier.
		Watches(&nodev1.RuntimeClass{}, handler.EnqueueRequestsFromMapFunc(r.desktopsOfRuntimeClass),
			builder.OnlyMetadata, builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Named("vdiinstance").
		Complete(r)
}
