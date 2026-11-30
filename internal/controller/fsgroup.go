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
	"math"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// OpenShift's allocations on a namespace, which its SCCs take IDs from.
const (
	annotationSupplementalGroups = "openshift.io/sa.scc.supplemental-groups"
	annotationUIDRange           = "openshift.io/sa.scc.uid-range"

	reasonNamespaceGroups = "NamespaceGroupsInvalid"
)

// Metadata alone, from the cache: every namespace, and only its groups.
// get is for a client without the cache, as specs run the manager.
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch

// groupsError is a namespace whose groups annotation does not parse:
// the desktop reports it, and its pod stays as it is, or stops.
type groupsError struct{ msg string }

func (e *groupsError) Error() string { return e.msg }

// podFSGroup is the group the desktop's volumes belong to. A sandbox
// desktop's is its own user's, in its own user namespace.
func (r *VdiInstanceReconciler) podFSGroup(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec,
) (int64, error) {
	if ptr.Deref(settings.NestedSandboxes, false) {
		return desktopUID, nil
	}
	return r.desktopFSGroup(ctx, vdi.Namespace)
}

// scaleToZero stops the desktop's pod and changes nothing else of its
// Deployment: the template it would write cannot be made.
func (r *VdiInstanceReconciler) scaleToZero(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) error {
	dep := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{Name: vdi.Name, Namespace: vdi.Namespace}, dep)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(dep, vdi) || ptr.Deref(dep.Spec.Replicas, 1) == 0 {
		return nil
	}
	before := dep.DeepCopy()
	dep.Spec.Replicas = ptr.To(int32(0))
	return r.Patch(ctx, dep, client.MergeFrom(before))
}

// deploymentReason tells a namespace's groups apart: an admin fixes them,
// no retry does.
func deploymentReason(err error) string {
	if _, ok := errors.AsType[*groupsError](err); ok {
		return reasonNamespaceGroups
	}
	return "DeploymentApply"
}

// desktopFSGroup is the group an ordinary desktop's volumes belong to:
// the one restricted-v2 assigns, so the SCC admits it. Where no SCC runs,
// such as OpenShift's default namespace or plain Kubernetes, the image's
// user reads its admin password and writes its home through it.
// Without OpenShift's annotations, the image's own group.
func (r *VdiInstanceReconciler) desktopFSGroup(ctx context.Context, namespace string) (int64, error) {
	ns := &metav1.PartialObjectMetadata{}
	ns.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	if err := r.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return 0, err
	}
	key, groups, found := namespaceGroups(ns.GetAnnotations())
	if !found {
		return desktopUID, nil
	}
	group, err := firstGroup(groups)
	if err != nil {
		return 0, &groupsError{fmt.Sprintf("namespace %s: annotation %s %q: %v", namespace, key, groups, err)}
	}
	return group, nil
}

// namespaceGroups is what OpenShift takes the fsGroup from: the uid range
// when the namespace has no supplemental groups, as its SCC admission does.
func namespaceGroups(annotations map[string]string) (key, groups string, found bool) {
	for _, key := range []string{annotationSupplementalGroups, annotationUIDRange} {
		if groups, ok := annotations[key]; ok {
			return key, groups, true
		}
	}
	return "", "", false
}

// firstGroup is the start of the first block of OpenShift's
// comma-separated blocks, each <start>/<size> or <start>-<end>. A block
// that does not parse fails the whole, as it fails the SCC.
func firstGroup(groups string) (int64, error) {
	var first int64
	for i, block := range strings.Split(groups, ",") {
		start, err := blockStart(strings.TrimSpace(block))
		if err != nil {
			return 0, err
		}
		if i == 0 {
			first = start
		}
	}
	return first, nil
}

func blockStart(block string) (int64, error) {
	sep := "-"
	if strings.Contains(block, "/") {
		sep = "/"
	}
	a, b, ok := strings.Cut(block, sep)
	if !ok {
		return 0, fmt.Errorf("block %q is neither <start>/<size> nor <start>-<end>", block)
	}
	start, err := groupID(a)
	if err != nil {
		return 0, fmt.Errorf("block %q: %w", block, err)
	}
	n, err := groupID(b)
	if err != nil {
		return 0, fmt.Errorf("block %q: %w", block, err)
	}
	last := n
	if sep == "/" {
		last = start + n - 1
	}
	if last < start || last > math.MaxUint32 {
		return 0, fmt.Errorf("block %q holds no group", block)
	}
	return start, nil
}

// ParseUint refuses a sign and spaces: digits alone pass.
func groupID(s string) (int64, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("%q is not a group ID", s)
	}
	return int64(n), nil
}

// keepNamespaceGroups is the namespaces' cache transform: a cluster has
// many, and the manager reads two annotations of each. Anything else
// read from a cached namespace is missing.
func keepNamespaceGroups(in any) (any, error) {
	obj, err := meta.Accessor(in)
	if err != nil {
		return in, nil
	}
	kept := map[string]string{}
	for _, key := range []string{annotationSupplementalGroups, annotationUIDRange} {
		if v, ok := obj.GetAnnotations()[key]; ok {
			kept[key] = v
		}
	}
	obj.SetAnnotations(kept)
	obj.SetLabels(nil)
	obj.SetManagedFields(nil)
	return in, nil
}

// groupsMoved passes a namespace's change of the groups its desktops
// take: no create, every desktop is reconciled at start anyway.
var groupsMoved = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldKey, oldGroups, _ := namespaceGroups(e.ObjectOld.GetAnnotations())
		newKey, newGroups, _ := namespaceGroups(e.ObjectNew.GetAnnotations())
		return oldKey != newKey || oldGroups != newGroups
	},
}

func (r *VdiInstanceReconciler) desktopsOfNamespace(ctx context.Context, ns client.Object) []reconcile.Request {
	desktops := &vdiv1alpha1.VdiInstanceList{}
	if err := r.List(ctx, desktops, client.InNamespace(ns.GetName())); err != nil {
		logf.FromContext(ctx).Error(err, "cannot list the desktops of a namespace", "namespace", ns.GetName())
		return nil
	}
	requests := make([]reconcile.Request, 0, len(desktops.Items))
	for i := range desktops.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&desktops.Items[i])})
	}
	return requests
}
