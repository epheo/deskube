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
	"k8s.io/apimachinery/pkg/api/resource"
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
	// The quota asks the pod for limits or requests it leaves unset, or
	// allows less than it asks with nothing else used: an admin changes
	// the class or the quota.
	reasonQuotaUnmet = "QuotaUnmet"
)

var (
	// apiserver/pkg/admission/plugin/resourcequota: the exceeded resources alone.
	quotaRoom = regexp.MustCompile(`exceeded quota: [^,]+, requested: (\S+), used: \S+, limited: (\S+)`)
	// "failed quota: <name>: must specify limits.cpu for: bridge", say.
	quotaUnset    = regexp.MustCompile(`failed quota: [^:]+: must specify (.*)`)
	quotaResource = regexp.MustCompile(`(?:requests|limits)\.[A-Za-z0-9./-]+|\b(?:cpu|memory)\b`)
)

// quotaDesktops is the word for a pool's count of desktops.
const quotaDesktops = "desktops"

// quotaRefusal is a quota's refusal of what the manager made, told in
// words its person may read.
type quotaRefusal struct {
	reason string
	kinds  []string
	// tooSmall: the quota allows less than asked even with nothing else
	// used, as a limit of 0 node ports does.
	tooSmall bool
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
	q := &quotaRefusal{reason: reasonQuotaExceeded, detail: message}
	var names []string
	if m := quotaRoom.FindStringSubmatch(message); m != nil {
		limited := map[string]*resource.Quantity{}
		for _, a := range quotaAmounts(m[2]) {
			limited[a.name] = a.amount
		}
		var short []string
		for _, a := range quotaAmounts(m[1]) {
			names = append(names, a.name)
			if limit := limited[a.name]; a.amount != nil && limit != nil && a.amount.Cmp(*limit) > 0 {
				short = append(short, a.name)
			}
		}
		if len(short) > 0 {
			q.reason, q.tooSmall, names = reasonQuotaUnmet, true, short
		}
	} else if m := quotaUnset.FindStringSubmatch(message); m != nil {
		q.reason, names = reasonQuotaUnmet, quotaResource.FindAllString(m[1], -1)
	}
	if len(names) == 0 {
		return nil
	}
	for _, name := range names {
		// What the pod must set is named as the pod spells it.
		if q.reason == reasonQuotaExceeded || q.tooSmall {
			name = quotaWord(name)
		}
		if !slices.Contains(q.kinds, name) {
			q.kinds = append(q.kinds, name)
		}
	}
	return q
}

// quotaAmount is nil where the message's amount does not parse: never
// read as too small then.
type quotaAmount struct {
	name   string
	amount *resource.Quantity
}

// quotaAmounts reads "name=amount,...", in its order.
func quotaAmounts(list string) []quotaAmount {
	var out []quotaAmount
	for pair := range strings.SplitSeq(list, ",") {
		name, amount, _ := strings.Cut(pair, "=")
		a := quotaAmount{name: name}
		if parsed, err := resource.ParseQuantity(amount); err == nil {
			a.amount = &parsed
		}
		out = append(out, a)
	}
	return out
}

// quotaWord is a quota's resource name in a word a person reads. A
// storage class's name stays out: it is the cluster's, not theirs.
func quotaWord(res string) string {
	name := strings.TrimPrefix(strings.TrimPrefix(res, "requests."), "limits.")
	switch {
	case strings.Contains(name, "gpu"):
		return "GPU"
	case name == "cpu":
		return "CPU"
	case name == "memory":
		return "memory"
	case name == "ephemeral-storage":
		return "local storage"
	case name == "storage", strings.Contains(res, "persistentvolumeclaims"),
		strings.Contains(res, ".storageclass.storage.k8s.io/"):
		return "storage"
	case res == "count/vdiinstances.vdi.desku.be":
		return quotaDesktops
	case res == "pods", res == "count/pods":
		return "pods"
	case res == "services.nodeports":
		return "node ports"
	case res == "services.loadbalancers":
		return "load balancers"
	case res == "services", res == "count/services":
		return "services"
	}
	return res
}

// desktopMessage says what a quota's refusal of a desktop's pod or home
// means, and what happens next.
func (q *quotaRefusal) desktopMessage(namespace string) string {
	if q.tooSmall {
		return "The quota of namespace " + namespace + " is too small for this desktop's " + words(q.kinds) +
			": an admin changes its class or the quota."
	}
	if q.reason == reasonQuotaUnmet {
		return "The quota of namespace " + namespace + " asks each pod to set " + words(q.kinds) +
			", which this desktop's pod leaves unset: an admin changes its class or the quota."
	}
	return "The quota of namespace " + namespace + " has no room for this desktop's " + words(q.kinds) +
		". It starts once there is: when another desktop stops, or an admin raises the quota."
}

// claimMessage says the same to a claim no desktop could be made for.
func (q *quotaRefusal) claimMessage(namespace string) string {
	switch {
	case q.tooSmall && slices.Equal(q.kinds, []string{quotaDesktops}):
		return "The quota of namespace " + namespace + " allows no desktop: an admin raises it."
	case q.tooSmall:
		return "The quota of namespace " + namespace + " is too small for a desktop's " + words(q.kinds) +
			": an admin changes the pool's class or the quota."
	}
	if slices.Equal(q.kinds, []string{quotaDesktops}) {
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
