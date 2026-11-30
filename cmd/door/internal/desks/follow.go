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

package desks

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ServedKey is the served Secret's key: the namespaces, one a line.
const ServedKey = "namespaces"

var errWatchEnded = errors.New("the watch ended")

// Follow serves the namespaces the served Secret names, as they change,
// until ctx ends. A get, then a watch of that one Secret by name: the two
// verbs the door's account holds, on it alone. The manager writes a
// namespace there once the door may read it, and takes it out before the
// door may no longer.
func (d *Desks) Follow(ctx context.Context, served types.NamespacedName) {
	c, err := client.NewWithWatch(d.cfg, client.Options{Scheme: d.scheme})
	if err != nil {
		log.Printf("door: cannot read %s: %v", served, err)
		return
	}
	const most = 30 * time.Second
	wait := time.Second
	for ctx.Err() == nil {
		read, err := d.follow(ctx, c, served)
		if ctx.Err() != nil {
			return
		}
		if read {
			wait = time.Second
		}
		if !errors.Is(err, errWatchEnded) {
			log.Printf("door: reading %s: %v; again in %s", served, err, wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, most)
	}
}

// follow reads the Secret once, then each change, until the watch ends.
// read says whether the get went through.
func (d *Desks) follow(ctx context.Context, c client.WithWatch, served types.NamespacedName) (bool, error) {
	// A namespace whose cache could not be built is served again with
	// backoff: the next change of the Secret may be an hour away.
	var last []string
	var retry <-chan time.Time
	wait := time.Second
	apply := func(namespaces []string) {
		last = namespaces
		if err := d.Serve(namespaces); err != nil {
			log.Printf("door: %v; again in %s", err, wait)
			retry = time.After(wait)
			wait = min(2*wait, 30*time.Second)
			return
		}
		retry, wait = nil, time.Second
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, served, secret); err != nil {
		if apierrors.IsNotFound(err) {
			apply(nil)
		}
		return false, err
	}
	apply(servedIn(secret))
	w, err := c.Watch(ctx, &corev1.SecretList{}, client.InNamespace(served.Namespace),
		client.MatchingFields{"metadata.name": served.Name},
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: secret.ResourceVersion}})
	if err != nil {
		return true, err
	}
	defer w.Stop()
	for {
		select {
		case <-ctx.Done():
			return true, nil
		case <-retry:
			apply(last)
		case ev, ok := <-w.ResultChan():
			if !ok {
				return true, errWatchEnded
			}
			switch ev.Type {
			case watch.Added, watch.Modified:
				if s, ok := ev.Object.(*corev1.Secret); ok {
					apply(servedIn(s))
				}
			case watch.Deleted:
				apply(nil)
			case watch.Error:
				return true, apierrors.FromObject(ev.Object)
			}
		}
	}
}

func servedIn(s *corev1.Secret) []string {
	var out []string
	for _, ns := range strings.Split(string(s.Data[ServedKey]), "\n") {
		if ns = strings.TrimSpace(ns); ns != "" {
			out = append(out, ns)
		}
	}
	return out
}
