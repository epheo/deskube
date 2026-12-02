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
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// A ResourceQuota's refusal names the quota, what it allows and what the
// namespace uses. A desktop's person may get their desktop and claim, not
// list quotas: status says the kinds of resource alone, and the manager's
// log the apiserver's words.
const (
	// The quota has no room: it starts by itself once there is.
	reasonQuotaExceeded = "QuotaExceeded"
	// The quota asks the pod for limits or requests it leaves unset: an
	// admin changes the class or the quota.
	reasonQuotaUnmet = "QuotaUnmet"
)

var (
	// apiserver/pkg/admission/plugin/resourcequota: the exceeded resources alone.
	quotaRoom = regexp.MustCompile(`exceeded quota: [^,]+, requested: (\S+), used: `)
	// "failed quota: <name>: must specify limits.cpu for: bridge", say.
	quotaUnset    = regexp.MustCompile(`failed quota: [^:]+: must specify (.*)`)
	quotaResource = regexp.MustCompile(`(?:requests|limits)\.[A-Za-z0-9./-]+|\b(?:cpu|memory)\b`)
)

// quotaRefusal is a quota's refusal of what the manager made, told in
// words its person may read.
type quotaRefusal struct {
	reason string
	kinds  []string
	// The apiserver's message, for the manager's log alone.
	detail string
}

// asQuotaRefusal reads a quota's refusal from an apiserver error, nil for
// any other error.
func asQuotaRefusal(err error) *quotaRefusal {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || !apierrors.IsForbidden(err) {
		return nil
	}
	return quotaRefusalIn(status.Status().Message)
}

// quotaRefusalIn reads a quota's refusal from a message, as a ReplicaSet
// condition carries one, nil when it is none.
func quotaRefusalIn(message string) *quotaRefusal {
	var names []string
	reason := reasonQuotaExceeded
	if m := quotaRoom.FindStringSubmatch(message); m != nil {
		for _, pair := range strings.Split(m[1], ",") {
			name, _, _ := strings.Cut(pair, "=")
			names = append(names, name)
		}
	} else if m := quotaUnset.FindStringSubmatch(message); m != nil {
		reason, names = reasonQuotaUnmet, quotaResource.FindAllString(m[1], -1)
	}
	if len(names) == 0 {
		return nil
	}
	q := &quotaRefusal{reason: reason, detail: message}
	for _, name := range names {
		// What the pod must set is named as the pod spells it.
		if reason == reasonQuotaExceeded {
			name = quotaWord(name)
		}
		if !slices.Contains(q.kinds, name) {
			q.kinds = append(q.kinds, name)
		}
	}
	return q
}

// quotaWord is a quota's resource name in a word a person reads. A
// storage class's name stays out: it is the cluster's, not theirs.
func quotaWord(resource string) string {
	name := strings.TrimPrefix(strings.TrimPrefix(resource, "requests."), "limits.")
	switch {
	case strings.Contains(name, "gpu"):
		return "GPU"
	case name == "cpu":
		return "CPU"
	case name == "memory":
		return "memory"
	case name == "ephemeral-storage":
		return "local storage"
	case name == "storage", strings.Contains(resource, "persistentvolumeclaims"),
		strings.Contains(resource, ".storageclass.storage.k8s.io/"):
		return "storage"
	case resource == "count/vdiinstances.vdi.desku.be":
		return "desktops"
	case resource == "pods", resource == "count/pods":
		return "pods"
	}
	return resource
}

// desktopMessage says what a quota's refusal of a desktop's pod or home
// means, and what happens next.
func (q *quotaRefusal) desktopMessage(namespace string) string {
	if q.reason == reasonQuotaUnmet {
		return "The quota of namespace " + namespace + " asks each pod to set " + words(q.kinds) +
			", which this desktop's pod leaves unset: an admin changes its class or the quota."
	}
	return "The quota of namespace " + namespace + " has no room for this desktop's " + words(q.kinds) +
		". It starts once there is: when another desktop stops, or an admin raises the quota."
}

// claimMessage says the same to a claim no desktop could be made for.
func (q *quotaRefusal) claimMessage(namespace string) string {
	if slices.Equal(q.kinds, []string{"desktops"}) {
		return "The quota of namespace " + namespace + " has no room for another desktop. " +
			"You get one once there is: when another is given back, or an admin raises the quota."
	}
	return "The quota of namespace " + namespace + " has no room for a desktop's " + words(q.kinds) +
		". You get one once there is: when another is given back, or an admin raises the quota."
}

func words(kinds []string) string {
	if len(kinds) < 2 {
		return strings.Join(kinds, "")
	}
	return strings.Join(kinds[:len(kinds)-1], ", ") + " and " + kinds[len(kinds)-1]
}

// quotaRetry spaces the passes that try again what a quota refused: the
// manager watches no quota. 30 s, then 60, then every 2 minutes, so a few
// hundred desktops waiting cost a few refused creates a second. A pod
// is not tried here: its ReplicaSet tries again by itself.
// Nil, as in tests that make no manager, every try is 30 s.
// By kind and name, not UID: a deletion seen as NotFound forgets it.
type quotaRetry struct {
	mu    sync.Mutex
	tries map[string]int
}

func desktopRetry(key types.NamespacedName) string { return "vdiinstances/" + key.String() }

func poolRetry(key types.NamespacedName) string { return "vdipools/" + key.String() }

const (
	quotaRetryFirst = 30 * time.Second
	quotaRetryMost  = 2 * time.Minute
)

func (q *quotaRetry) next(key string) time.Duration {
	if q == nil {
		return quotaRetryFirst
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.tries == nil {
		q.tries = map[string]int{}
	}
	n := q.tries[key]
	q.tries[key] = n + 1
	return min(quotaRetryFirst<<min(n, 4), quotaRetryMost)
}

func (q *quotaRetry) done(key string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.tries, key)
}

// quotaOf is the quota's refusal a desktop's PodReady reports, for the
// claim that holds it.
func quotaOf(vdi *vdiv1alpha1.VdiInstance) (reason, message string) {
	c := meta.FindStatusCondition(vdi.Status.Conditions, ConditionPodReady)
	if c != nil && c.Status == metav1.ConditionFalse && (c.Reason == reasonQuotaExceeded || c.Reason == reasonQuotaUnmet) {
		return c.Reason, c.Message
	}
	return "", ""
}

// podRefused is the quota's refusal of the desktop's pod, as its
// ReplicaSet tells the Deployment, nil while none stands: a ready pod,
// or none to run, holds no refusal.
func podRefused(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, dep *appsv1.Deployment, podReady, running bool,
) *quotaRefusal {
	if podReady || !running {
		return nil
	}
	for _, c := range dep.Status.Conditions {
		if c.Type != appsv1.DeploymentReplicaFailure || c.Status != corev1.ConditionTrue {
			continue
		}
		if q := quotaRefusalIn(c.Message); q != nil {
			if reason, _ := quotaOf(vdi); reason != q.reason {
				logf.FromContext(ctx).Info("pod refused by a quota", "desktop", vdi.Name, "detail", q.detail)
			}
			return q
		}
	}
	return nil
}

// over is the reason and message a refusal puts in place of these, the
// same with none.
func (q *quotaRefusal) over(namespace, reason, message string) (string, string) {
	if q == nil {
		return reason, message
	}
	return q.reason, q.desktopMessage(namespace)
}

// phase is the desktop's phase with its pod refused, the same with none.
func (q *quotaRefusal) phase(p vdiv1alpha1.VdiInstancePhase) vdiv1alpha1.VdiInstancePhase {
	if q == nil {
		return p
	}
	return quotaPhase(q.reason)
}
