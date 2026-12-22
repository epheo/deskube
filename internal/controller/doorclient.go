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
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// A client secret several doors share is kept once, beside the manager.
// A door's writer names it, and names the issuer it is posted to and the
// namespace its copy lands in: unchecked, they could have it posted to
// an issuer of their own, or have any Secret beside the manager copied
// where they read. So the Secret itself says what it is for, and the
// manager copies it for nothing else.
// The rights are those on Secrets the manager holds already. What it
// caches of them is less: labeled ones, of its own namespace.

// errNotShared is a shared Secret the door may not have. Its text goes
// to the log alone: a door's writer may not read Secrets beside the
// manager, nor learn from the door which exist.
var errNotShared = errors.New("not shared with this door")

// annotationDoorClient, on a door's pods, moves with the shared secret:
// the door reads its file once, at start.
const annotationDoorClient = "vdi.desku.be/client-secret"

// doorClientCopy names the copy, in the door's namespace.
func doorClientCopy(door *vdiv1alpha1.VdiDoor) string { return door.Name + "-oidc-client" }

func sharedOf(door *vdiv1alpha1.VdiDoor) *vdiv1alpha1.SharedSecretKey {
	if door.Spec.OIDC == nil {
		return nil
	}
	return door.Spec.OIDC.SharedClientSecret
}

// oidcClient is the door's OIDC client as its pod reads it: a shared
// secret is the copy.
func oidcClient(door *vdiv1alpha1.VdiDoor) vdiv1alpha1.DoorClient {
	c := door.Spec.OIDC.DoorClient
	if sharedOf(door) != nil {
		c.ClientSecret = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: doorClientCopy(door)}, Key: doorSecretKey,
		}
	}
	return c
}

// sharedClient is the shared secret the door names, nil when it names
// none, errNotShared when the Secret does not offer itself to this
// issuer, client ID and namespace.
func (r *DoorReconciler) sharedClient(ctx context.Context, door *vdiv1alpha1.VdiDoor) ([]byte, error) {
	want := sharedOf(door)
	if want == nil {
		return nil, nil
	}
	if r.ManagerNamespace == "" {
		return nil, fmt.Errorf("%w: the manager does not know its namespace, POD_NAMESPACE is unset", errNotShared)
	}
	read := r.shared
	if read == nil {
		read = r.reader()
	}
	secret := &corev1.Secret{}
	err := read.Get(ctx, client.ObjectKey{Namespace: r.ManagerNamespace, Name: want.Name}, secret)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: no Secret %s/%s labeled %s: %s", errNotShared,
			r.ManagerNamespace, want.Name, vdiv1alpha1.SharedClientLabel, vdiv1alpha1.SharedClientEnabled)
	}
	if err != nil {
		return nil, err
	}
	home := &metav1.PartialObjectMetadata{}
	home.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	if err := r.Get(ctx, client.ObjectKey{Name: door.Spec.Namespace}, home); client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	if why := unshared(secret, door.Spec.OIDC, home.Labels); why != "" {
		return nil, fmt.Errorf("%w: %s", errNotShared, why)
	}
	return secret.Data[want.Key], nil
}

// unshared says why secret is not for this client, in a namespace so
// labeled, empty when it is.
func unshared(secret *corev1.Secret, oidc *vdiv1alpha1.DoorOIDC, home map[string]string) string {
	pins := secret.Annotations
	switch {
	case secret.Labels[vdiv1alpha1.SharedClientLabel] != vdiv1alpha1.SharedClientEnabled:
		return "it does not carry the label " + vdiv1alpha1.SharedClientLabel
	case pins[vdiv1alpha1.SharedClientIssuer] != oidc.Issuer:
		return vdiv1alpha1.SharedClientIssuer + " is not the door's issuer"
	case pins[vdiv1alpha1.SharedClientID] != oidc.ClientID:
		return vdiv1alpha1.SharedClientID + " is not the door's clientID"
	case len(secret.Data[oidc.SharedClientSecret.Key]) == 0:
		return "it holds nothing under the key the door names"
	}
	sel, err := labels.Parse(pins[vdiv1alpha1.SharedClientNamespaces])
	switch {
	case err != nil:
		return vdiv1alpha1.SharedClientNamespaces + " does not parse"
	case !namesLabel(sel):
		return vdiv1alpha1.SharedClientNamespaces + " names no label the namespace carries, with =, in or the key alone"
	case !sel.Matches(labels.Set(home)):
		return vdiv1alpha1.SharedClientNamespaces + " does not select the door's namespace"
	}
	return ""
}

// namesLabel says whether sel asks for a label, as a door's
// namespaceSelector must in the CRD. Empty, or with !=, notin or !key
// alone, it selects nearly every namespace.
func namesLabel(sel labels.Selector) bool {
	reqs, _ := sel.Requirements()
	return slices.ContainsFunc(reqs, func(r labels.Requirement) bool {
		switch r.Operator() {
		case selection.Equals, selection.DoubleEquals, selection.In, selection.Exists:
			return true
		}
		return false
	})
}

func notSharedMessage(door *vdiv1alpha1.VdiDoor) string {
	return "no Secret " + sharedOf(door).Name + " beside the manager is shared with this door's issuer, client ID and " +
		"namespace: whoever runs the manager reads why in its log"
}

// copyClient writes the shared secret beside the door, under the key
// doorSecretKey, and nothing else the shared Secret holds.
func (r *DoorReconciler) copyClient(ctx context.Context, door *vdiv1alpha1.VdiDoor, value []byte) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: doorClientCopy(door), Namespace: door.Spec.Namespace}}
	return r.own(ctx, door, secret, func() error {
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{doorSecretKey: value}
		return nil
	})
}

// dropClientCopy deletes the door's copies, wherever it made them.
func (r *DoorReconciler) dropClientCopy(ctx context.Context, door *vdiv1alpha1.VdiDoor) error {
	copies := &corev1.SecretList{}
	if err := r.List(ctx, copies, doorMade(door)); err != nil {
		return err
	}
	for i := range copies.Items {
		if copies.Items[i].Name != doorClientCopy(door) {
			continue
		}
		if err := r.deleteMine(ctx, door, &copies.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

// stampClient has the door's pods follow the shared secret. mark is
// keyed: whoever may read Deployments learns nothing of it.
func stampClient(d *appsv1.Deployment, mark string) {
	pod := d.Spec.Template.Annotations
	if mark == "" {
		if delete(pod, annotationDoorClient); len(pod) == 0 {
			d.Spec.Template.Annotations = nil
		}
		return
	}
	if pod == nil {
		pod = map[string]string{}
	}
	pod[annotationDoorClient] = mark
	d.Spec.Template.Annotations = pod
}

// watchShared caches the Secrets offered to doors, in the manager's own
// namespace: apart from the manager's cache, whose Secrets are those it
// made, cluster wide.
func (r *DoorReconciler) watchShared(mgr ctrl.Manager) (source.Source, error) {
	offered := labels.SelectorFromSet(labels.Set{vdiv1alpha1.SharedClientLabel: vdiv1alpha1.SharedClientEnabled})
	c, err := cache.New(mgr.GetConfig(), cache.Options{
		HTTPClient: mgr.GetHTTPClient(), Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper(),
		DefaultNamespaces: map[string]cache.Config{r.ManagerNamespace: {}},
		ByObject:          map[client.Object]cache.ByObject{&corev1.Secret{}: {Label: offered}},
	})
	if err != nil {
		return nil, err
	}
	if err := mgr.Add(c); err != nil {
		return nil, err
	}
	r.shared = c
	return source.Kind(c, &corev1.Secret{}, handler.TypedEnqueueRequestsFromMapFunc(r.doorsOfShared)), nil
}

// doorsOfShared are the doors that name a shared Secret.
func (r *DoorReconciler) doorsOfShared(ctx context.Context, secret *corev1.Secret) []reconcile.Request {
	doors := &vdiv1alpha1.VdiDoorList{}
	if err := r.List(ctx, doors); err != nil {
		logf.FromContext(ctx).Error(err, "cannot list the doors a shared client secret may concern", "secret", secret.Name)
		return nil
	}
	var out []reconcile.Request
	for i := range doors.Items {
		if s := sharedOf(&doors.Items[i]); s != nil && s.Name == secret.Name {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&doors.Items[i])})
		}
	}
	return out
}
