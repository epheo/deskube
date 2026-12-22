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
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// DefaultDoorImage is the door at 569fd47, as images.yaml published it:
// the index, for every platform built. Older pins lack /relay, which
// every desktop pod runs from it by default.
const DefaultDoorImage = "ghcr.io/epheo/deskube-door" +
	"@sha256:02a4bdda07794127390d7084a562ca332be634ae2977d6e6922dab7d273d041c"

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
// It resolves a door's namespaceSelector from Namespaces' metadata.
// It writes the namespaces served into a Secret of the door's namespace,
// which a Role there lets the door's account get and watch by name:
// with rights it holds already for Secrets, Roles and RoleBindings.
// Nothing cluster wide: a binding there, its bind on the nested
// container SCC's role included, would reach every namespace at once.
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdidoors/status,verbs=update;patch
// +kubebuilder:rbac:groups=vdi.desku.be,resources=vdidoors/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=list;watch

// DoorReconciler runs each VdiDoor: its pods in spec.namespace, labeled
// with the door's name, which the desktops' policies admit to their
// bridges, and its account's rights. Exposure stays the admin's.
type DoorReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Image is the door's image, pinned by digest. Empty, no door runs.
	Image string
	// APIReader finds what the cache misses: an object of the door's
	// name nobody labeled, which the door must not take.
	APIReader client.Reader
	// ManagerNamespace is where the manager's pods run, and the client
	// secrets doors share are kept.
	ManagerNamespace string
	// shared reads those Secrets, APIReader when nil.
	shared client.Reader

	droppedMu sync.Mutex
	// dropped is when each namespace left a door's served list, by door
	// name, held for unbindGrace.
	dropped map[types.NamespacedName]time.Time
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

// DoorServed names the Secret, in the door's namespace, that holds the
// namespaces it serves, one a line.
func DoorServed(door string) string { return door + "-served" }

// DoorServedKey is the Secret's key the door reads.
const DoorServedKey = "namespaces"

// doorServedRole names the Role and RoleBinding that let the door read
// that Secret. A dot no door's name holds: deskube-door-<door> is a
// reader binding, which another door may hold in this namespace.
func doorServedRole(door *vdiv1alpha1.VdiDoor) string { return "deskube-door-" + door.Name + ".served" }

// DoorServedRules are the door's rights in its own namespace: a get,
// then a watch of that one Secret by name. No list: the get gives the
// version the watch starts from.
func DoorServedRules(door string) []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"secrets"},
		ResourceNames: []string{DoorServed(door)}, Verbs: []string{verbGet, "watch"},
	}}
}

const verbGet = "get"

// Reconcile converges a door, then reports how it stands.
func (r *DoorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	door := &vdiv1alpha1.VdiDoor{}
	if err := r.Get(ctx, req.NamespacedName, door); err != nil {
		if apierrors.IsNotFound(err) {
			r.droppedMu.Lock()
			maps.DeleteFunc(r.dropped, func(k types.NamespacedName, _ time.Time) bool { return k.Name == req.Name })
			r.droppedMu.Unlock()
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// Its children carry its reference: garbage collection removes them.
	if !door.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	cond := metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, ObservedGeneration: door.Generation}
	var deploy *appsv1.Deployment
	var resolved, absent, bound, skipped []string
	var err, resolveErr error
	if r.Image != "" {
		resolved, absent, resolveErr = r.resolve(ctx, door)
		if resolveErr != nil {
			// Served as before: one bad edit, or a cache not read, must not
			// end every stream and close every policy.
			resolved = slices.Clone(door.Status.Namespaces)
		}
		deploy, bound, skipped, err = r.serve(ctx, door, resolved)
	}
	served := servedNow(door.Status.Namespaces, resolved, bound, skipped, err)
	// The door reads this Secret: written once a new namespace's binding
	// is, and before a dropped one's goes.
	mirrored := false
	if r.Image != "" {
		if merr := r.mirror(ctx, door, served); merr != nil {
			served = door.Status.Namespaces
			if err == nil {
				err = merr
			}
		} else {
			mirrored = true
		}
	}
	var taken takenError
	switch {
	case r.Image == "":
		cond.Reason, cond.Message = "NoImage", "the manager runs with no --door-image: no door runs"
	case errors.As(err, &taken):
		cond.Reason = "NameTaken"
		cond.Message = fmt.Sprintf("%s %s/%s exists and is not this door's", taken.kind, taken.namespace, taken.name)
	case errors.Is(err, errNotShared):
		cond.Reason, cond.Message = "ClientSecretNotShared", notSharedMessage(door)
		logf.FromContext(ctx).Info("no shared client secret for a door", "door", door.Name, "cause", err.Error())
	case err != nil:
		cond.Reason, cond.Message = "Failed", "the door's objects could not be written: the manager's log says why"
	case deploy.Status.ObservedGeneration >= deploy.Generation && deploy.Status.AvailableReplicas > 0:
		cond.Status, cond.Reason = metav1.ConditionTrue, "Available"
		cond.Message = "serving " + strings.Join(bound, ", ")
	default:
		cond.Reason, cond.Message = "Starting", "its pod is not ready yet"
	}
	before := door.DeepCopy()
	door.Status.ObservedGeneration = door.Generation
	door.Status.Service = ""
	if deploy != nil {
		door.Status.Service = door.Name
	}
	door.Status.Namespaces = served
	meta.SetStatusCondition(&door.Status.Conditions, cond)
	meta.SetStatusCondition(&door.Status.Conditions, servedCondition(door, absent, skipped, resolveErr))
	// Not retried: the Secret and the namespace bring the next pass.
	if errors.As(err, &taken) || errors.Is(err, errNotShared) {
		err = nil
	}
	serr := r.Status().Patch(ctx, door, client.MergeFrom(before))
	// A namespace leaves the Secret, which the door follows, and the
	// status, which the desktops' policies follow, a grace before its
	// binding goes: the door stops reading it before it may no longer.
	var after time.Duration
	if serr == nil && mirrored {
		var held []string
		held, after = r.hold(door.Name, before.Status.Namespaces, served)
		serr = r.unbind(ctx, door, slices.Concat(resolved, held))
	}
	if serr != nil && err == nil {
		err = serr
	}
	if err == nil && resolveErr != nil && !errors.Is(resolveErr, errBadSelector) {
		err = resolveErr
	}
	// The admin's binding is not in the cache: its deletion brings no
	// event, so the door asks again.
	if len(skipped) > 0 && (after == 0 || takenRetry < after) {
		after = takenRetry
	}
	if err != nil {
		after = 0
	}
	return ctrl.Result{RequeueAfter: after}, err
}

// unbindGrace is how long a namespace dropped from the served Secret
// keeps its binding: the door reads the Secret first, then loses its
// right, never the other way round.
const unbindGrace = 5 * time.Second

// hold says which namespaces dropped from door's served list keep their
// binding a while yet, and when to look again. In memory: a pass the
// Secret's own write brings must not unbind what the last one dropped.
// A new manager, a second after a rollout, forgets it and unbinds at
// once: that fails closed, the door's reads refused until it reads the
// Secret, milliseconds later.
func (r *DoorReconciler) hold(door string, was, served []string) ([]string, time.Duration) {
	r.droppedMu.Lock()
	defer r.droppedMu.Unlock()
	if r.dropped == nil {
		r.dropped = map[types.NamespacedName]time.Time{}
	}
	now := time.Now()
	for _, ns := range was {
		key := types.NamespacedName{Namespace: ns, Name: door}
		if _, ok := r.dropped[key]; !ok && !slices.Contains(served, ns) {
			r.dropped[key] = now
		}
	}
	var held []string
	var wait time.Duration
	for key, at := range r.dropped {
		if key.Name != door {
			continue
		}
		left := unbindGrace - now.Sub(at)
		if slices.Contains(served, key.Namespace) || left <= 0 {
			delete(r.dropped, key)
			continue
		}
		held = append(held, key.Namespace)
		if wait == 0 || left < wait {
			wait = left
		}
	}
	return held, wait
}

// errBadSelector is a namespaceSelector the API admitted that does not
// parse: said in the condition, and not retried, as only an edit fixes
// it.
var errBadSelector = errors.New("the namespaceSelector does not parse")

// servedNow is what the door may serve: on a pass that wrote everything,
// each namespace bound; else those it served and still may, none added.
// Sorted: the door diffs it, and a new order would be a status write.
func servedNow(was, resolved, bound, skipped []string, err error) []string {
	var out []string
	if err == nil {
		out = slices.Clone(bound)
	} else {
		for _, ns := range was {
			if slices.Contains(resolved, ns) && !slices.Contains(skipped, ns) {
				out = append(out, ns)
			}
		}
	}
	slices.Sort(out)
	return out
}

func servedCondition(door *vdiv1alpha1.VdiDoor, absent, skipped []string, resolveErr error) metav1.Condition {
	c := metav1.Condition{
		Type: "NamespacesServed", Status: metav1.ConditionTrue, ObservedGeneration: door.Generation,
		Reason: "Bound", Message: "the door's account reads every namespace named or selected",
	}
	switch {
	case errors.Is(resolveErr, errBadSelector):
		c.Status, c.Reason = metav1.ConditionFalse, "SelectorInvalid"
		c.Message = resolveErr.Error() + ": the namespaces served stay as they were until it is fixed"
		return c
	case resolveErr != nil:
		c.Status, c.Reason = metav1.ConditionFalse, "NamespacesUnread"
		c.Message = "the namespaces could not be read: the namespaces served stay as they were"
		return c
	}
	var why []string
	if len(skipped) > 0 {
		c.Reason = "NameTaken"
		why = append(why, "RoleBinding "+doorBinding(door)+" exists and is not this door's in "+
			strings.Join(skipped, ", ")+": the door reads them once it is gone")
	}
	if len(absent) > 0 {
		if c.Reason == "Bound" {
			c.Reason = "NotFound"
		}
		why = append(why, "no such namespace, or ending: "+strings.Join(absent, ", "))
	}
	if len(why) > 0 {
		c.Status, c.Message = metav1.ConditionFalse, strings.Join(why, "; ")
	}
	return c
}

// resolve is every namespace the door serves, sorted: those named, and
// those its selector matches. A namespace absent or ending is left out,
// a named one reported: a binding there would fail and hold up every
// other. Never spec.namespace: its pod creators could label a pod as
// the door.
func (r *DoorReconciler) resolve(ctx context.Context, door *vdiv1alpha1.VdiDoor) ([]string, []string, error) {
	var sel labels.Selector
	if door.Spec.NamespaceSelector != nil {
		s, err := metav1.LabelSelectorAsSelector(door.Spec.NamespaceSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errBadSelector, err)
		}
		sel = s
	}
	all := &metav1.PartialObjectMetadataList{}
	all.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NamespaceList"))
	if err := r.List(ctx, all); err != nil {
		return nil, nil, err
	}
	live := map[string]bool{}
	var out, absent []string
	for _, ns := range all.Items {
		if !ns.DeletionTimestamp.IsZero() || ns.Name == door.Spec.Namespace {
			continue
		}
		live[ns.Name] = true
		if sel != nil && sel.Matches(labels.Set(ns.Labels)) {
			out = append(out, ns.Name)
		}
	}
	for _, ns := range door.Spec.Namespaces {
		switch {
		case !live[ns]:
			absent = append(absent, ns)
		case !slices.Contains(out, ns):
			out = append(out, ns)
		}
	}
	slices.Sort(out)
	return out, absent, nil
}

const takenRetry = time.Minute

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

// serve writes the door's objects. It returns the namespaces bound, and
// those skipped: one where another holds the binding's name is left
// unbound, so a namespace's admin cannot wedge every other namespace
// the door serves.
func (r *DoorReconciler) serve(
	ctx context.Context, door *vdiv1alpha1.VdiDoor, namespaces []string,
) (*appsv1.Deployment, []string, []string, error) {
	ns := door.Spec.Namespace
	// First: a secret no longer shared leaves whatever else fails. A door
	// that runs keeps running on what it read, as on any other error.
	shared, err := r.sharedClient(ctx, door)
	if errors.Is(err, errNotShared) {
		if derr := r.dropClientCopy(ctx, door); derr != nil {
			return nil, nil, nil, derr
		}
	}
	if err != nil {
		return nil, nil, nil, err
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: door.Name, Namespace: ns}}
	if err := r.own(ctx, door, sa, func() error { return nil }); err != nil {
		return nil, nil, nil, err
	}
	if err := r.grantServed(ctx, door); err != nil {
		return nil, nil, nil, err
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
		return nil, nil, nil, err
	}
	mark := ""
	if shared != nil {
		if err := r.copyClient(ctx, door, shared); err != nil {
			return nil, nil, nil, err
		}
		mark = keyedMark(secret.Data[doorSecretKey], shared)
	}
	bound, skipped, err := r.bindAccount(ctx, door, namespaces)
	if err != nil {
		return nil, bound, skipped, err
	}
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: door.Name, Namespace: ns}}
	if err := r.own(ctx, door, deploy, func() error {
		// No namespace in it: the door follows its served Secret. Any
		// change here rolls the door out, signing everyone out.
		fillDoorDeployment(deploy, door, r.Image)
		stampClient(deploy, mark)
		return nil
	}); err != nil {
		return nil, bound, skipped, err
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
		return nil, bound, skipped, err
	}
	if shared == nil {
		if err := r.dropClientCopy(ctx, door); err != nil {
			return deploy, bound, skipped, err
		}
	}
	return deploy, bound, skipped, r.prune(ctx, door)
}

// grantServed lets the door's account get and watch its served Secret,
// and no other, in its own namespace. RBAC lets the manager write the
// Role: it holds get and watch on Secrets.
func (r *DoorReconciler) grantServed(ctx context.Context, door *vdiv1alpha1.VdiDoor) error {
	ns := door.Spec.Namespace
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: doorServedRole(door), Namespace: ns}}
	if err := r.own(ctx, door, role, func() error {
		role.Rules = DoorServedRules(door.Name)
		return nil
	}); err != nil {
		return err
	}
	ref := roleRef("Role", role.Name)
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: doorServedRole(door), Namespace: ns}}
	return r.own(ctx, door, binding, func() error {
		binding.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: door.Name, Namespace: ns}}
		binding.RoleRef = ref
		return nil
	})
}

// mirror writes the namespaces the door serves into its served Secret,
// sorted, one a line: the door's whole read of what it serves.
func (r *DoorReconciler) mirror(ctx context.Context, door *vdiv1alpha1.VdiDoor, served []string) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: DoorServed(door.Name), Namespace: door.Spec.Namespace}}
	return r.own(ctx, door, secret, func() error {
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{DoorServedKey: []byte(strings.Join(served, "\n"))}
		return nil
	})
}

// bindAccount grants the door's account read in each namespace served.
// A binding keeps its role for life. It returns the namespaces bound and
// those skipped, refusing when all are.
func (r *DoorReconciler) bindAccount(
	ctx context.Context, door *vdiv1alpha1.VdiDoor, namespaces []string,
) ([]string, []string, error) {
	subjects := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: door.Name, Namespace: door.Spec.Namespace}}
	reader := roleRef("ClusterRole", DefaultDoorReaderRole)
	var served, skipped []string
	var firstTaken error
	for _, ns := range namespaces {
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
			// Made again on the pass its deletion brings. A roleRef cannot
			// change, so a namespace already served is unbound for that
			// moment, and stays served; a new one waits for that pass, or it
			// would enter the Secret before the door may read it.
			if err := r.rebind(ctx, door, rb, err); err != nil {
				return served, skipped, err
			}
			if !slices.Contains(door.Status.Namespaces, ns) {
				continue
			}
		case err != nil:
			return served, skipped, err
		}
		served = append(served, ns)
	}
	if len(served) == 0 && firstTaken != nil {
		return served, skipped, firstTaken
	}
	return served, skipped, nil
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

// unbind deletes the door's reader bindings in the namespaces it no
// longer serves. Not the one in its own namespace: prune's.
func (r *DoorReconciler) unbind(ctx context.Context, door *vdiv1alpha1.VdiDoor, namespaces []string) error {
	bindings := &rbacv1.RoleBindingList{}
	if err := r.List(ctx, bindings, doorMade(door)); err != nil {
		return err
	}
	for i := range bindings.Items {
		b := &bindings.Items[i]
		if b.Name == doorBinding(door) && !slices.Contains(namespaces, b.Namespace) {
			if err := r.deleteMine(ctx, door, b); err != nil {
				return err
			}
		}
	}
	return nil
}

func doorMade(door *vdiv1alpha1.VdiDoor) client.MatchingLabels {
	return client.MatchingLabels{vdiv1alpha1.DoorLabel: door.Name, labelManagedBy: managedBy}
}

// prune deletes what the door made where it no longer runs.
func (r *DoorReconciler) prune(ctx context.Context, door *vdiv1alpha1.VdiDoor) error {
	mine := doorMade(door)
	lists := []client.ObjectList{
		&appsv1.DeploymentList{}, &corev1.ServiceList{}, &corev1.ServiceAccountList{}, &corev1.SecretList{},
		&rbacv1.RoleList{}, &rbacv1.RoleBindingList{},
	}
	for _, list := range lists {
		if err := r.List(ctx, list, mine); err != nil {
			return err
		}
		err := meta.EachListItem(list, func(o runtime.Object) error {
			obj := o.(client.Object)
			// A reader binding is unbind's: it lives where the door serves.
			if _, ok := obj.(*rbacv1.RoleBinding); ok && obj.GetName() != doorServedRole(door) {
				return nil
			}
			if obj.GetNamespace() == door.Spec.Namespace {
				return nil
			}
			return r.deleteMine(ctx, door, obj)
		})
		if err != nil {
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
func doorArgs(door *vdiv1alpha1.VdiDoor) []string {
	args := []string{
		"--listen=:" + strconv.Itoa(doorPort),
		"--served-from=" + door.Spec.Namespace + "/" + DoorServed(door.Name),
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
		flow("oidc", "oidc", oidcClient(door))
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
	if door.Spec.OIDC != nil {
		add("oidc", oidcClient(door))
	}
	mounts := make([]corev1.VolumeMount, 0, len(vols))
	for _, v := range vols {
		mounts = append(mounts, corev1.VolumeMount{Name: v.Name, MountPath: doorFiles + "/" + v.Name, ReadOnly: true})
	}
	return vols, mounts
}

// annotationDoorPodKeys records on a door's Deployment the pod
// annotations its spec put there. One dropped from the spec leaves the
// pods; another's, as kubectl rollout restart's, stays and restarts
// nothing again.
const annotationDoorPodKeys = "vdi.desku.be/pod-annotations"

func annotateDoorPods(d *appsv1.Deployment, want map[string]string) {
	pod := d.Spec.Template.Annotations
	for _, k := range strings.Split(d.Annotations[annotationDoorPodKeys], ",") {
		if _, kept := want[k]; !kept {
			delete(pod, k)
		}
	}
	if len(want) > 0 && pod == nil {
		pod = map[string]string{}
	}
	maps.Copy(pod, want)
	if len(pod) == 0 {
		pod = nil
	}
	d.Spec.Template.Annotations = pod
	if len(want) == 0 {
		delete(d.Annotations, annotationDoorPodKeys)
		return
	}
	if d.Annotations == nil {
		d.Annotations = map[string]string{}
	}
	d.Annotations[annotationDoorPodKeys] = strings.Join(slices.Sorted(maps.Keys(want)), ",")
}

// fillDoorDeployment fills the door's Deployment in place.
// One replica, Recreate: sessions and links live in a door's memory,
// and two pods would each hold half.
func fillDoorDeployment(d *appsv1.Deployment, door *vdiv1alpha1.VdiDoor, image string) {
	pod := map[string]string{vdiv1alpha1.DoorLabel: door.Name, "app.kubernetes.io/name": "deskube-door"}
	d.Spec.Replicas = ptr.To[int32](1)
	d.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	if d.Spec.Selector == nil {
		d.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{vdiv1alpha1.DoorLabel: door.Name}}
	}
	d.Spec.Template.Labels = pod
	annotateDoorPods(d, door.Spec.PodAnnotations)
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
		Args:         doorArgs(door),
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

// SetupWithManager runs a door on its spec, its children, the shared
// client secret it names, and the namespaces it runs in, names, selects
// or serves. Its status is its own: a write there is no news.
func (r *DoorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr)
	if r.ManagerNamespace != "" {
		shared, err := r.watchShared(mgr)
		if err != nil {
			return err
		}
		b = b.WatchesRawSource(shared)
	}
	return b.
		For(&vdiv1alpha1.VdiDoor{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&corev1.Secret{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		// Metadata only: labels are all a door reads of a namespace.
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.doorsOfNamespace),
			builder.OnlyMetadata, builder.WithPredicates(namespaceMoves)).
		Named("vdidoor").
		Complete(r)
}

// namespaceMoves are the changes that make a namespace served or not:
// made, deleted, ending, labeled.
var namespaceMoves = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		return !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) ||
			e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// doorsOfNamespace are the doors that name, select or serve ns, or run
// there: a shared client secret goes by its labels. An update maps the
// old namespace too: one unlabeled was selected.
func (r *DoorReconciler) doorsOfNamespace(ctx context.Context, ns client.Object) []reconcile.Request {
	doors := &vdiv1alpha1.VdiDoorList{}
	if err := r.List(ctx, doors); err != nil {
		logf.FromContext(ctx).Error(err, "cannot list the doors a namespace may concern", "namespace", ns.GetName())
		return nil
	}
	var out []reconcile.Request
	for i := range doors.Items {
		door := &doors.Items[i]
		if door.Spec.Namespace == ns.GetName() || slices.Contains(door.Spec.Namespaces, ns.GetName()) ||
			slices.Contains(door.Status.Namespaces, ns.GetName()) || selects(door, ns.GetLabels()) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(door)})
		}
	}
	return out
}

func selects(door *vdiv1alpha1.VdiDoor, l map[string]string) bool {
	if door.Spec.NamespaceSelector == nil {
		return false
	}
	sel, err := metav1.LabelSelectorAsSelector(door.Spec.NamespaceSelector)
	return err == nil && sel.Matches(labels.Set(l))
}
