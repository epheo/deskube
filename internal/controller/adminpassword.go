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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/internal/sunshine"
)

// The admin Secret's keys. The pod mounts the current one alone.
// pending holds a new password from before Sunshine has it until the
// Secret takes it as current: the operator never holds the only copy,
// whichever step a crash ends.
const (
	adminPasswordKey = "password"
	adminPendingKey  = "pending"
)

func newAdminPassword() ([]byte, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	return []byte(hex.EncodeToString(raw)), nil
}

// adminAPI is the desktop's Sunshine admin API, nil when it cannot be
// reached yet: message then says what for the desktop, detail why.
func (r *VdiInstanceReconciler) adminAPI(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (api PairingClient, message, detail string) {
	api, _, message, detail = r.adminLogin(ctx, vdi)
	return api, message, detail
}

// adminLogin logs in with the current password. While a pending one is
// there, it tries that one when Sunshine refuses the current: a change
// reached Sunshine before the Secret took it, and the Secret takes it now.
func (r *VdiInstanceReconciler) adminLogin(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance,
) (api PairingClient, secret *corev1.Secret, message, detail string) {
	pod, err := r.findPod(ctx, vdi)
	if err != nil {
		return nil, nil, "the desktop pod cannot be read", err.Error()
	}
	host, err := r.sunshineHost(vdi, pod)
	if err != nil {
		return nil, nil, "Sunshine cannot be reached yet", err.Error()
	}
	secret = &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: adminSecretName(vdi), Namespace: vdi.Namespace}, secret); err != nil {
		return nil, nil, "the admin secret cannot be read", "admin secret: " + err.Error()
	}
	newClient := r.AdminClient
	if newClient == nil {
		newClient = func(host string, basePort int32, username, password string) PairingClient {
			return sunshine.NewClient(host, basePort, username, password)
		}
	}
	login := func(key string) PairingClient {
		return newClient(host, vdi.Status.BasePort, string(secret.Data["username"]), string(secret.Data[key]))
	}
	api = login(adminPasswordKey)
	if len(secret.Data[adminPendingKey]) == 0 {
		return api, secret, "", ""
	}
	if _, err := api.PairedClients(ctx); !errors.Is(err, sunshine.ErrUnauthorized) {
		return api, secret, "", ""
	}
	next := login(adminPendingKey)
	if _, err := next.PairedClients(ctx); err != nil {
		return nil, nil, adminAPIFailed, "admin API, with the current and the pending password: " + err.Error()
	}
	if err := r.adoptPendingPassword(ctx, secret); err != nil {
		return nil, nil, "the admin secret cannot be written", "admin secret: " + err.Error()
	}
	logf.FromContext(ctx).Info("Sunshine had the pending admin password, the Secret takes it",
		"desktop", client.ObjectKeyFromObject(vdi))
	return next, secret, "", ""
}

// adoptPendingPassword makes the pending password the current one. One
// write: the switch and the drop of the old one cannot come apart.
func (r *VdiInstanceReconciler) adoptPendingPassword(ctx context.Context, secret *corev1.Secret) error {
	secret.Data[adminPasswordKey] = secret.Data[adminPendingKey]
	delete(secret.Data, adminPendingKey)
	return r.Update(ctx, secret)
}

// rotateAdminPassword gives Sunshine a password the former owner never
// read: pending first in the Secret, then in Sunshine, then current. A
// crash before Sunshine has it leaves pending to reuse; one after,
// adminLogin finds Sunshine refusing the current and takes pending.
// The Secret is read past the cache: adminLogin may have just written it.
func (r *VdiInstanceReconciler) rotateAdminPassword(
	ctx context.Context, vdi *vdiv1alpha1.VdiInstance, api PairingClient,
) error {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Name: adminSecretName(vdi), Namespace: vdi.Namespace}
	if err := r.reader().Get(ctx, key, secret); err != nil {
		return err
	}
	pending := secret.Data[adminPendingKey]
	if len(pending) == 0 {
		var err error
		if pending, err = newAdminPassword(); err != nil {
			return err
		}
		secret.Data[adminPendingKey] = pending
		if err := r.Update(ctx, secret); err != nil {
			return err
		}
	}
	if err := api.ChangePassword(ctx, string(pending)); err != nil {
		return err
	}
	// The clients' key changes with it: the new owner gets this Secret,
	// and must not test names against the former owner's mark.
	clientsKey, err := newAdminPassword()
	if err != nil {
		return err
	}
	secret.Data[clientsKeyKey] = clientsKey
	return r.adoptPendingPassword(ctx, secret)
}

// settleAdminPassword finishes, on any pass, a change a crash left with
// a pending password: taken up when Sunshine has it, dropped when not,
// as no unpair wants it any more.
func (r *VdiInstanceReconciler) settleAdminPassword(ctx context.Context, vdi *vdiv1alpha1.VdiInstance) error {
	if !meta.IsStatusConditionTrue(vdi.Status.Conditions, ConditionStreamingReady) {
		return nil
	}
	secret := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: adminSecretName(vdi), Namespace: vdi.Namespace}, secret)
	if err != nil || len(secret.Data[adminPendingKey]) == 0 {
		return client.IgnoreNotFound(err)
	}
	api, secret, _, detail := r.adminLogin(ctx, vdi)
	if api == nil {
		logf.FromContext(ctx).Info("cannot settle the pending admin password", "desktop",
			client.ObjectKeyFromObject(vdi), "cause", detail)
		return nil
	}
	if len(secret.Data[adminPendingKey]) == 0 {
		return nil
	}
	delete(secret.Data, adminPendingKey)
	return r.Update(ctx, secret)
}
