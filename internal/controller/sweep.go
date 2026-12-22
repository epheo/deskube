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
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// unlabeledSweep labels, once at start, what a manager before
// 2026-11-08 made a desktop without managed-by and the cache never
// holds: a pass would not take a former owner's binding, nor delete a
// sandbox identity a desktop no longer needs. Labeled, the cache holds
// them, and each event wakes its desktop.
// The other children are labeled by the pass that writes them. Pools
// came after labels.
type unlabeledSweep struct {
	r      *VdiInstanceReconciler
	synced func(context.Context) bool
}

// NeedLeaderElection keeps the sweep to the leader: it writes.
func (s *unlabeledSweep) NeedLeaderElection() bool { return true }

// Start sweeps once the cache syncs, and tries again until it succeeds
// or the manager stops. Until then a former owner whose binding an
// older manager left unlabeled keeps it; desktops run as before.
func (s *unlabeledSweep) Start(ctx context.Context) error {
	if !s.synced(ctx) {
		return nil
	}
	log := logf.FromContext(ctx).WithName("unlabeled-sweep")
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		err := s.r.sweepUnlabeled(ctx)
		if err == nil {
			return nil
		}
		log.Error(err, "cannot label what an older manager made, trying again", "in", delay)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}

// sweepOne labels obj, or under NoOwnerBindings deletes an owner's: a
// platform that refuses User subjects may refuse the label too, and the
// sweep would stop there for good.
func (r *VdiInstanceReconciler) sweepOne(
	ctx context.Context, desktop *vdiv1alpha1.VdiInstance, obj client.Object,
) error {
	if r.NoOwnerBindings && obj.GetName() != sandboxAccountName(desktop) {
		return r.Delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID())})
	}
	before := obj.DeepCopyObject().(client.Object)
	labelManaged(obj, desktop.Name)
	return r.Patch(ctx, obj, client.MergeFrom(before))
}

// sweepUnlabeled labels the Roles, RoleBindings and ServiceAccounts a
// desktop controls under the names it gives them and that lack
// managed-by. One read past the cache per kind, a page at a time.
func (r *VdiInstanceReconciler) sweepUnlabeled(ctx context.Context) error {
	unlabeled, err := labels.NewRequirement(labelManagedBy, selection.DoesNotExist, nil)
	if err != nil {
		return err
	}
	selector := client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*unlabeled)}
	for _, kind := range []struct {
		list  func() client.ObjectList
		names func(*vdiv1alpha1.VdiInstance) []string
	}{
		{
			func() client.ObjectList { return &rbacv1.RoleBindingList{} },
			func(d *vdiv1alpha1.VdiInstance) []string {
				return []string{ownerName(d), ownerClaimName(d), sandboxAccountName(d)}
			},
		},
		{
			func() client.ObjectList { return &rbacv1.RoleList{} },
			func(d *vdiv1alpha1.VdiInstance) []string { return []string{ownerName(d)} },
		},
		{
			func() client.ObjectList { return &corev1.ServiceAccountList{} },
			func(d *vdiv1alpha1.VdiInstance) []string { return []string{sandboxAccountName(d)} },
		},
	} {
		for page := ""; ; {
			list := kind.list()
			if err := r.reader().List(ctx, list, selector, client.Limit(500), client.Continue(page)); err != nil {
				return err
			}
			items, err := meta.ExtractList(list)
			if err != nil {
				return err
			}
			for _, item := range items {
				obj := item.(client.Object)
				ref := metav1.GetControllerOf(obj)
				if ref == nil || ref.Kind != "VdiInstance" ||
					!strings.HasPrefix(ref.APIVersion, vdiv1alpha1.GroupVersion.Group+"/") {
					continue
				}
				desktop := &vdiv1alpha1.VdiInstance{ObjectMeta: metav1.ObjectMeta{Name: ref.Name}}
				if !slices.Contains(kind.names(desktop), obj.GetName()) {
					continue
				}
				if err := r.sweepOne(ctx, desktop, obj); client.IgnoreNotFound(err) != nil {
					return err
				}
			}
			if page = list.GetContinue(); page == "" {
				break
			}
		}
	}
	return nil
}
