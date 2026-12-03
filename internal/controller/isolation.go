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
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;watch

const (
	runtimeClassField = "spec.placement.runtimeClassName"

	reasonRuntimeClassNotFound = "RuntimeClassNotFound"
	reasonVMSettingsRefused    = "VMSettingsRefused"
)

func runtimeClassOf(settings *vdiv1alpha1.VdiClassSpec) string {
	return ptr.Deref(ptr.Deref(settings.Placement, vdiv1alpha1.Placement{}).RuntimeClassName, "")
}

// isolationOf reads the tier off the desktop's RuntimeClass, empty when
// it names one that does not exist.
func (r *VdiInstanceReconciler) isolationOf(ctx context.Context, settings *vdiv1alpha1.VdiClassSpec) (string, error) {
	name := runtimeClassOf(settings)
	if name == "" {
		return vdiv1alpha1.IsolationContainer, nil
	}
	rc := &metav1.PartialObjectMetadata{}
	rc.SetGroupVersionKind(nodev1.SchemeGroupVersion.WithKind("RuntimeClass"))
	if err := r.Get(ctx, client.ObjectKey{Name: name}, rc); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	if rc.GetLabels()[vdiv1alpha1.IsolationLabel] == vdiv1alpha1.IsolationVM {
		return vdiv1alpha1.IsolationVM, nil
	}
	return vdiv1alpha1.IsolationContainer, nil
}

// adminSetsOn is where an admin changes what a desktop runs with.
func adminSetsOn(pooled bool) string {
	if pooled {
		return "its class"
	}
	return "the desktop or its class"
}

// vmRefusal says what keeps a VM desktop's settings from making a pod,
// empty when nothing does. Kata sizes the VM from the pod's limits, and
// guest memory once touched stays held on the node.
func vmRefusal(settings *vdiv1alpha1.VdiClassSpec, pooled bool) string {
	on := adminSetsOn(pooled)
	var why []string
	if ptr.Deref(settings.NestedSandboxes, false) {
		why = append(why, "a VM gives its desktop sandboxes: an admin unsets nestedSandboxes on "+on)
	}
	limits, requests := settings.Resources.Limits, settings.Resources.Requests
	_, cpu := limits[corev1.ResourceCPU]
	memory, hasMemory := limits[corev1.ResourceMemory]
	if !cpu || !hasMemory {
		why = append(why, "a VM is sized from the desktop's limits: an admin sets resources.limits cpu and memory on "+on)
	} else if asked, ok := requests[corev1.ResourceMemory]; ok && asked.Cmp(memory) != 0 {
		why = append(why, "a VM holds the memory it touched: an admin sets the memory request to the limit on "+on)
	}
	if gpus := extendedResources(settings.Resources); len(gpus) > 0 {
		names := make([]string, 0, len(gpus))
		for _, name := range slices.Sorted(maps.Keys(gpus)) {
			names = append(names, string(name))
		}
		why = append(why, "a VM desktop takes no GPU: an admin removes "+strings.Join(names, ", ")+" from resources on "+on)
	}
	return strings.Join(why, "; ")
}

// holdPod reports why the desktop's settings make no pod, and changes
// none: a running pod keeps its session, a pod not meant to run stops.
func (r *VdiInstanceReconciler) holdPod(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, running bool,
	phase vdiv1alpha1.VdiInstancePhase, reason, message string,
) error {
	if !running {
		if err := r.stopDeployment(ctx, vdi); err != nil {
			return err
		}
	}
	setCondition(vdi, ConditionPodReady, false, reason, message)
	setCondition(vdi, ConditionReady, false, reason, "")
	vdi.Status.Phase, vdi.Status.StopAt = phase, nil
	return r.Status().Update(ctx, vdi)
}

// isolate sets the desktop's tier, and holds its pod while its
// settings cannot make one: held ends the pass, an error too. The
// RuntimeClass name stays out of the status: it may be the class's,
// which the owner does not read.
func (r *VdiInstanceReconciler) isolate(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, settings *vdiv1alpha1.VdiClassSpec, running bool,
) (held bool, err error) {
	isolation, err := r.isolationOf(ctx, settings)
	if err != nil {
		return true, err
	}
	pooled := pooledBy(vdi) != ""
	if isolation == "" {
		logf.FromContext(ctx).Info("the desktop's RuntimeClass does not exist", "runtimeClass", runtimeClassOf(settings))
		return true, r.holdPod(ctx, vdi, running, vdiv1alpha1.PhaseProvisioning, reasonRuntimeClassNotFound,
			"the desktop's RuntimeClass does not exist: an admin creates it, or names another on "+adminSetsOn(pooled))
	}
	vdi.Status.Isolation = isolation
	if isolation != vdiv1alpha1.IsolationVM {
		return false, nil
	}
	if why := vmRefusal(settings, pooled); why != "" {
		return true, r.holdPod(ctx, vdi, running, vdiv1alpha1.PhaseFailed, reasonVMSettingsRefused, why)
	}
	return false, nil
}

func indexRuntimeClass(obj client.Object) []string {
	var place *vdiv1alpha1.Placement
	switch o := obj.(type) {
	case *vdiv1alpha1.VdiInstance:
		place = o.Spec.Placement
	case *vdiv1alpha1.VdiClass:
		place = o.Spec.Placement
	}
	if name := ptr.Deref(ptr.Deref(place, vdiv1alpha1.Placement{}).RuntimeClassName, ""); name != "" {
		return []string{name}
	}
	return nil
}

// desktopsOfRuntimeClass wakes the desktops that name it, and those
// whose class does: its label sets their tier.
func (r *VdiInstanceReconciler) desktopsOfRuntimeClass(ctx context.Context, rc client.Object) []reconcile.Request {
	log := logf.FromContext(ctx)
	desktops := &vdiv1alpha1.VdiInstanceList{}
	if err := r.List(ctx, desktops, client.MatchingFields{runtimeClassField: rc.GetName()}); err != nil {
		log.Error(err, "cannot list the desktops of a RuntimeClass", "runtimeClass", rc.GetName())
		return nil
	}
	classes := &vdiv1alpha1.VdiClassList{}
	if err := r.List(ctx, classes, client.MatchingFields{runtimeClassField: rc.GetName()}); err != nil {
		log.Error(err, "cannot list the classes of a RuntimeClass", "runtimeClass", rc.GetName())
		return nil
	}
	for i := range classes.Items {
		taking := &vdiv1alpha1.VdiInstanceList{}
		if err := r.List(ctx, taking, client.MatchingFields{classNameField: classes.Items[i].Name}); err != nil {
			log.Error(err, "cannot list the desktops of a class", "class", classes.Items[i].Name)
			return nil
		}
		desktops.Items = append(desktops.Items, taking.Items...)
	}
	seen := map[types.NamespacedName]bool{}
	var requests []reconcile.Request
	for i := range desktops.Items {
		key := client.ObjectKeyFromObject(&desktops.Items[i])
		if !seen[key] {
			seen[key] = true
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}
