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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// DefaultDoorImage is the door of main at ca9e278, as CI published it:
// the index, for every platform built. Older pins lack the player's
// tightened /play policy.
const DefaultDoorImage = "ghcr.io/epheo/deskube-door" +
	"@sha256:7eeae79d2839644c76ba8f9f5bdd5e258181e692d4092c2b685a1aaf88366dfc"

// DefaultDoorReaderRole is config/rbac's door_reader_role.yaml as
// config/default names it. TestDoorRoleNames holds them together.
const DefaultDoorReaderRole = "deskube-door-reader-role"

const (
	doorPort      = 8080
	doorPortName  = "door"
	doorSecretKey = "secret"
	doorFiles     = "/run/door"
)

// The manager makes each door's Deployment, Service, ServiceAccount and
// session Secret, and binds the door's account to the reader role in
// each namespace served, with the rights it holds for desktops: it holds
// every rule of that role, so RBAC lets it bind it without bind.
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdidoors/status,verbs=update;patch
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdidoors/finalizers,verbs=update

// A door's Route, when its spec asks: in spec.namespace, which RBAC
// cannot name ahead, so cluster wide. Read by name, past the cache: no
// list or watch, which would read every Route's TLS key. delete: the
// field removed, or the door moved. custom-host: OpenShift asks it of
// whoever sets or changes a Route's host.
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=create;get;update;delete
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes/custom-host,verbs=create;update

// DoorReconciler runs each VdiDoor: its pods in spec.namespace, labeled
// with the door's name, which the desktops' policies admit to their
// bridges, and its account's rights. Exposure is the admin's, or a
// Route when the spec asks.
type DoorReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Image is the door's image, pinned by digest. Empty, no door runs.
	Image string
	// APIReader finds what the cache misses: an object of the door's
	// name nobody labeled, which the door must not take.
	APIReader client.Reader
}

func (r *DoorReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// errNameTaken is an object of a door's name the door does not control.
var errNameTaken = errors.New("taken")

func doorLabels(door *vdiv1alpha1.VdiDoor, obj metav1.Object) {
	labelManaged(obj, "")
	l := obj.GetLabels()
	l[vdiv1alpha1.DoorLabel] = door.Name
	l["app.kubernetes.io/name"] = "deskube-door"
	obj.SetLabels(l)
}

// doorBinding names the door's bindings, apart from a tenant's own in
// a namespace it serves.
func doorBinding(door *vdiv1alpha1.VdiDoor) string { return "deskube-door-" + door.Name }

func doorSessionSecret(door *vdiv1alpha1.VdiDoor) string { return door.Name + "-session" }

// Reconcile converges a door, then reports how it stands.
func (r *DoorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	door := &vdiv1alpha1.VdiDoor{}
	if err := r.Get(ctx, req.NamespacedName, door); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// Its children carry its reference: garbage collection removes them.
	if !door.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	cond := metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, ObservedGeneration: door.Generation}
	var deploy *appsv1.Deployment
	var skipped []string
	var err error
	if r.Image != "" {
		deploy, skipped, err = r.serve(ctx, door)
	}
	var taken takenError
	switch {
	case r.Image == "":
		cond.Reason, cond.Message = "NoImage", "the manager runs with no --door-image: no door runs"
	case errors.As(err, &taken):
		cond.Reason = reasonNameTaken
		cond.Message = fmt.Sprintf("%s %s/%s exists and is not this door's", taken.kind, taken.namespace, taken.name)
		err = nil
	case err != nil:
		cond.Reason, cond.Message = "Failed", "the door's objects could not be written: the manager's log says why"
	case deploy.Status.ObservedGeneration >= deploy.Generation && deploy.Status.AvailableReplicas > 0:
		cond.Status, cond.Reason = metav1.ConditionTrue, "Available"
		cond.Message = "serving " + strings.Join(door.Spec.Namespaces, ", ")
	default:
		cond.Reason, cond.Message = "Starting", "its pod is not ready yet"
	}
	var routed *metav1.Condition
	if deploy != nil && err == nil {
		routed, err = r.expose(ctx, door)
	}
	before := door.DeepCopy()
	door.Status.ObservedGeneration = door.Generation
	door.Status.Service = ""
	if deploy != nil {
		door.Status.Service = door.Name
	}
	meta.SetStatusCondition(&door.Status.Conditions, cond)
	switch {
	case door.Spec.Route == nil:
		meta.RemoveStatusCondition(&door.Status.Conditions, condRouted)
	case routed != nil:
		meta.SetStatusCondition(&door.Status.Conditions, *routed)
	}
	served := metav1.Condition{
		Type: "NamespacesServed", Status: metav1.ConditionTrue, ObservedGeneration: door.Generation,
		Reason: "Bound", Message: "the door's account reads every namespace named",
	}
	if len(skipped) > 0 {
		served.Status, served.Reason = metav1.ConditionFalse, reasonNameTaken
		served.Message = "RoleBinding " + doorBinding(door) + " exists and is not this door's in " +
			strings.Join(skipped, ", ") + ": the door reads them once it is gone"
	}
	meta.SetStatusCondition(&door.Status.Conditions, served)
	if serr := r.Status().Patch(ctx, door, client.MergeFrom(before)); serr != nil && err == nil {
		err = serr
	}
	// The admin's binding is not in the cache: its deletion brings no
	// event, so the door asks again.
	if len(skipped) > 0 && err == nil {
		return ctrl.Result{RequeueAfter: takenRetry}, nil
	}
	return ctrl.Result{}, err
}

const takenRetry = time.Minute

// condRouted says how the door's Route stands, while the spec asks for
// one.
const condRouted = "Routed"

// reasonNameTaken is an object of the door's name it does not control.
const reasonNameTaken = "NameTaken"

// routeGVK is OpenShift's Route, written unstructured: no dependency on
// openshift/api, and a cluster without it answers no match. The
// manager's client reads unstructured objects from the API, never an
// informer: no list or watch is asked.
var routeGVK = schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "Route"}

func newRoute(name, namespace string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(routeGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	return u
}

// publicHost is publicURL's host, which CEL keeps free of a port when
// a route is asked for.
func publicHost(door *vdiv1alpha1.VdiDoor) string {
	u, err := url.Parse(door.Spec.PublicURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// fillRoute sets what the door needs of its Route, and only that: a
// certificate an admin put in tls stays.
func fillRoute(route *unstructured.Unstructured, door *vdiv1alpha1.VdiDoor) error {
	for _, f := range []struct {
		value any
		path  []string
	}{
		{publicHost(door), []string{"host"}},
		{map[string]any{"kind": "Service", "name": door.Name, "weight": int64(100)}, []string{"to"}},
		{doorPortName, []string{"port", "targetPort"}},
		{"edge", []string{"tls", "termination"}},
		{"Redirect", []string{"tls", "insecureEdgeTerminationPolicy"}},
		{"None", []string{"wildcardPolicy"}},
	} {
		if err := unstructured.SetNestedField(route.Object, f.value, append([]string{"spec"}, f.path...)...); err != nil {
			return err
		}
	}
	return nil
}

// expose writes the door's Route while the spec asks for one, and
// deletes the one it made once it no longer does. A cluster with no
// Route API says so in the condition, and is not asked again until the
// door changes: no error, so no retry.
func (r *DoorReconciler) expose(ctx context.Context, door *vdiv1alpha1.VdiDoor) (*metav1.Condition, error) {
	if door.Spec.Route == nil {
		return nil, r.deleteRoute(ctx, door, door.Spec.Namespace)
	}
	c := &metav1.Condition{Type: condRouted, Status: metav1.ConditionFalse, ObservedGeneration: door.Generation}
	route := newRoute(door.Name, door.Spec.Namespace)
	where := "Route " + door.Spec.Namespace + "/" + door.Name
	err := r.own(ctx, door, route, func() error { return fillRoute(route, door) })
	var taken takenError
	switch {
	case meta.IsNoMatchError(err):
		c.Reason = "RoutesUnavailable"
		c.Message = "this cluster serves no route.openshift.io/v1 Route: expose Service " + door.Name + " another way"
	case errors.As(err, &taken):
		c.Reason, c.Message = reasonNameTaken, where+" exists and is not this door's"
	case err != nil:
		return nil, err
	default:
		c.Status, c.Reason = metav1.ConditionTrue, "Written"
		c.Message = where + " sends https://" + publicHost(door) + " to the door, TLS ended at the router"
	}
	return c, nil
}

// deleteRoute deletes the door's Route in ns, if it made one there.
func (r *DoorReconciler) deleteRoute(ctx context.Context, door *vdiv1alpha1.VdiDoor, ns string) error {
	route := newRoute(door.Name, ns)
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(route), route)
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return r.deleteMine(ctx, door, route)
}

type takenError struct{ kind, namespace, name string }

func (e takenError) Error() string { return e.kind + " " + e.namespace + "/" + e.name + " is taken" }

// own writes obj as the door's child, refusing one of its name the door
// does not control: a door would take over an admin's Deployment.
func (r *DoorReconciler) own(
	ctx context.Context, door *vdiv1alpha1.VdiDoor, obj client.Object, mutate func() error,
) error {
	_, err := controllerutil.CreateOrUpdate(ctx, cacheThenAPI{Client: r.Client, api: r.reader()}, obj, func() error {
		if obj.GetUID() != "" && !metav1.IsControlledBy(obj, door) {
			return errNameTaken
		}
		doorLabels(door, obj)
		if err := mutate(); err != nil {
			return err
		}
		return controllerutil.SetControllerReference(door, obj, r.Scheme)
	})
	if errors.Is(err, errNameTaken) {
		kind := strings.TrimPrefix(fmt.Sprintf("%T", obj), "*v1.")
		return takenError{kind: kind, namespace: obj.GetNamespace(), name: obj.GetName()}
	}
	return err
}

// serve writes the door's objects. It returns the served namespaces it
// skipped: one where another holds the binding's name is left unbound,
// so a namespace's admin cannot wedge every other namespace the door
// serves.
func (r *DoorReconciler) serve(ctx context.Context, door *vdiv1alpha1.VdiDoor) (*appsv1.Deployment, []string, error) {
	ns := door.Spec.Namespace
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: door.Name, Namespace: ns}}
	if err := r.own(ctx, door, sa, func() error { return nil }); err != nil {
		return nil, nil, err
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: doorSessionSecret(door), Namespace: ns}}
	if err := r.own(ctx, door, secret, func() error {
		// Kept: a new key signs everyone out and breaks every link.
		if len(secret.Data[doorSecretKey]) == 0 {
			key := make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				return err
			}
			secret.Data = map[string][]byte{doorSecretKey: []byte(hex.EncodeToString(key))}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	skipped, err := r.bindAccount(ctx, door)
	if err != nil {
		return nil, skipped, err
	}
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: door.Name, Namespace: ns}}
	if err := r.own(ctx, door, deploy, func() error {
		// Every namespace named, skipped ones too: the door reads each it
		// may and retries the others. Arguments that followed the
		// bindings rolled the door out, signing everyone out, whenever a
		// namespace's admin took or gave back a name.
		fillDoorDeployment(deploy, door, r.Image, door.Spec.Namespaces)
		return nil
	}); err != nil {
		return nil, skipped, err
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: door.Name, Namespace: ns}}
	if err := r.own(ctx, door, svc, func() error {
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.Selector = map[string]string{vdiv1alpha1.DoorLabel: door.Name}
		svc.Spec.Ports = []corev1.ServicePort{{
			Name: doorPortName, Port: doorPort, TargetPort: intstr.FromString(doorPortName), Protocol: corev1.ProtocolTCP,
		}}
		return nil
	}); err != nil {
		return nil, skipped, err
	}
	return deploy, skipped, r.prune(ctx, door)
}

// bindAccount grants the door's account read in each namespace served,
// and nothing cluster wide. A binding keeps its role for life.
// It returns the namespaces skipped, refusing when all are.
func (r *DoorReconciler) bindAccount(ctx context.Context, door *vdiv1alpha1.VdiDoor) ([]string, error) {
	subjects := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: door.Name, Namespace: door.Spec.Namespace}}
	reader := roleRef("ClusterRole", DefaultDoorReaderRole)
	var served, skipped []string
	var firstTaken error
	for _, ns := range door.Spec.Namespaces {
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: doorBinding(door), Namespace: ns}}
		err := r.own(ctx, door, rb, func() error {
			if rb.UID != "" && rb.RoleRef != reader {
				return errOtherRole
			}
			rb.Subjects, rb.RoleRef = subjects, reader
			return nil
		})
		var taken takenError
		switch {
		case errors.As(err, &taken):
			skipped = append(skipped, ns)
			if firstTaken == nil {
				firstTaken = err
			}
			continue
		case errors.Is(err, errOtherRole):
			// Made again on the pass its deletion brings; served meanwhile,
			// so the door does not roll out twice.
			if err := r.rebind(ctx, door, rb, err); err != nil {
				return skipped, err
			}
		case err != nil:
			return skipped, err
		}
		served = append(served, ns)
	}
	if len(served) == 0 && firstTaken != nil {
		return skipped, firstTaken
	}
	return skipped, nil
}

func roleRef(kind, name string) rbacv1.RoleRef {
	return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: name}
}

// rebind deletes a binding of another role, made again on the pass its
// deletion brings.
func (r *DoorReconciler) rebind(ctx context.Context, door *vdiv1alpha1.VdiDoor, obj client.Object, err error) error {
	if !errors.Is(err, errOtherRole) {
		return err
	}
	if metav1.IsControlledBy(obj, door) {
		return client.IgnoreNotFound(r.Delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID())}))
	}
	return nil
}

// prune deletes what the door made where it no longer runs or serves.
func (r *DoorReconciler) prune(ctx context.Context, door *vdiv1alpha1.VdiDoor) error {
	mine := client.MatchingLabels{vdiv1alpha1.DoorLabel: door.Name, labelManagedBy: managedBy}
	bindings := &rbacv1.RoleBindingList{}
	if err := r.List(ctx, bindings, mine); err != nil {
		return err
	}
	for i := range bindings.Items {
		b := &bindings.Items[i]
		if !slices.Contains(door.Spec.Namespaces, b.Namespace) {
			if err := r.deleteMine(ctx, door, b); err != nil {
				return err
			}
		}
	}
	lists := []client.ObjectList{
		&appsv1.DeploymentList{}, &corev1.ServiceList{}, &corev1.ServiceAccountList{}, &corev1.SecretList{},
	}
	var left []client.Object
	for _, list := range lists {
		if err := r.List(ctx, list, mine); err != nil {
			return err
		}
		err := meta.EachListItem(list, func(o runtime.Object) error {
			if obj := o.(client.Object); obj.GetNamespace() != door.Spec.Namespace {
				left = append(left, obj)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	// Its Route first, found where the rest is: the manager may not list
	// Routes. Left behind, it would hold the host, and the router refuse
	// the new one.
	routed := map[string]bool{}
	for _, obj := range left {
		if ns := obj.GetNamespace(); !routed[ns] {
			routed[ns] = true
			if err := r.deleteRoute(ctx, door, ns); err != nil {
				return err
			}
		}
	}
	for _, obj := range left {
		if err := r.deleteMine(ctx, door, obj); err != nil {
			return err
		}
	}
	return nil
}

func (r *DoorReconciler) deleteMine(ctx context.Context, door *vdiv1alpha1.VdiDoor, obj client.Object) error {
	if !metav1.IsControlledBy(obj, door) {
		return nil
	}
	err := r.Delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID())})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// doorArgs are the door's flags from its spec. Secrets reach it as
// files, never as arguments or environment.
func doorArgs(door *vdiv1alpha1.VdiDoor, namespaces []string) []string {
	served := slices.Clone(namespaces)
	slices.Sort(served)
	args := []string{
		"--listen=:" + strconv.Itoa(doorPort),
		"--namespaces=" + strings.Join(served, ","),
		"--secret-file=" + doorFiles + "/session/" + doorSecretKey,
		"--paste-token=" + strconv.FormatBool(
			ptr.Deref(door.Spec.PasteToken, door.Spec.OAuth == nil && door.Spec.OIDC == nil)),
	}
	if door.Spec.PublicURL != "" {
		args = append(args, "--public-url="+door.Spec.PublicURL)
	}
	if door.Spec.Title != "" {
		args = append(args, "--title="+door.Spec.Title)
	}
	flow := func(flag, dir string, c vdiv1alpha1.DoorClient) {
		args = append(args, "--"+flag+"-client-id="+c.ClientID)
		if c.ClientSecret != nil {
			args = append(args, "--"+flag+"-client-secret-file="+doorFiles+"/"+dir+"/secret")
		}
		if len(c.Scopes) > 0 {
			args = append(args, "--"+flag+"-scopes="+strings.Join(c.Scopes, ","))
		}
		if c.CA != nil {
			args = append(args, "--"+flag+"-ca-file="+doorFiles+"/"+dir+"-ca/ca.crt")
		}
		if c.Label != "" {
			args = append(args, "--"+flag+"-label="+c.Label)
		}
	}
	if o := door.Spec.OAuth; o != nil {
		flow("oauth", "oauth", o.DoorClient)
	}
	if o := door.Spec.OIDC; o != nil {
		args = append(args, "--oidc-issuer="+o.Issuer)
		flow("oidc", "oidc", o.DoorClient)
	}
	return args
}

func doorVolumes(door *vdiv1alpha1.VdiDoor) ([]corev1.Volume, []corev1.VolumeMount) {
	// The API server's default mode, spelled out: unset, every pass
	// would see a change and roll the door out again.
	mode := ptr.To[int32](corev1.SecretVolumeSourceDefaultMode)
	vols := []corev1.Volume{{Name: "session", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: doorSessionSecret(door), Items: []corev1.KeyToPath{{Key: doorSecretKey, Path: doorSecretKey}},
		DefaultMode: mode,
	}}}}
	add := func(dir string, c vdiv1alpha1.DoorClient) {
		if s := c.ClientSecret; s != nil {
			vols = append(vols, corev1.Volume{Name: dir, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: s.Name, Items: []corev1.KeyToPath{{Key: s.Key, Path: "secret"}}, DefaultMode: mode,
			}}})
		}
		if ca := c.CA; ca != nil {
			vols = append(vols, corev1.Volume{Name: dir + "-ca", VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: ca.LocalObjectReference, Items: []corev1.KeyToPath{{Key: ca.Key, Path: "ca.crt"}},
					DefaultMode: mode,
				},
			}})
		}
	}
	if o := door.Spec.OAuth; o != nil {
		add("oauth", o.DoorClient)
	}
	if o := door.Spec.OIDC; o != nil {
		add("oidc", o.DoorClient)
	}
	mounts := make([]corev1.VolumeMount, 0, len(vols))
	for _, v := range vols {
		mounts = append(mounts, corev1.VolumeMount{Name: v.Name, MountPath: doorFiles + "/" + v.Name, ReadOnly: true})
	}
	return vols, mounts
}

// fillDoorDeployment fills the door's Deployment in place.
// One replica, Recreate: sessions and links live in a door's memory,
// and two pods would each hold half.
func fillDoorDeployment(d *appsv1.Deployment, door *vdiv1alpha1.VdiDoor, image string, served []string) {
	pod := map[string]string{vdiv1alpha1.DoorLabel: door.Name, "app.kubernetes.io/name": "deskube-door"}
	d.Spec.Replicas = ptr.To[int32](1)
	d.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	if d.Spec.Selector == nil {
		d.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{vdiv1alpha1.DoorLabel: door.Name}}
	}
	d.Spec.Template.Labels = pod
	vols, mounts := doorVolumes(door)
	spec := &d.Spec.Template.Spec
	spec.ServiceAccountName = door.Name
	spec.Volumes = vols
	spec.SecurityContext = &corev1.PodSecurityContext{
		RunAsNonRoot: ptr.To(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	probe := func(delay, period, failures int32) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/healthz", Port: intstr.FromString(doorPortName), Scheme: corev1.URISchemeHTTP,
			}},
			InitialDelaySeconds: delay, PeriodSeconds: period, FailureThreshold: failures,
			TimeoutSeconds: 1, SuccessThreshold: 1,
		}
	}
	// No CPU limit: the door relays every stream, and a throttled
	// stream stutters.
	spec.Containers = []corev1.Container{{
		Name: "door", Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
		Args:         doorArgs(door, served),
		Ports:        []corev1.ContainerPort{{Name: doorPortName, ContainerPort: doorPort, Protocol: corev1.ProtocolTCP}},
		VolumeMounts: mounts,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
		ReadinessProbe: probe(2, 10, 3),
		LivenessProbe:  probe(30, 20, 6),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
			Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{corev1.Capability("ALL")}},
		},
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
	}}
}

// SetupWithManager runs a door on its spec and its children. Its status
// is its own: a write there is no news.
func (r *DoorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&vdiv1alpha1.VdiDoor{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&corev1.Secret{}).
		Owns(&rbacv1.RoleBinding{}).
		Named("vdidoor").
		Complete(r)
}
