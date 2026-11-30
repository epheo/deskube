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

package play

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// Bridges reaches each desktop's web bridge, moonlight-web-stream, as
// the desktop's owner: the bridge keeps hosts and pairings per user,
// named by its user header.
type Bridges struct {
	Client *http.Client
	// Slices reads an EndpointSlice by namespace and name, from the
	// door's cache.
	Slices func(ctx context.Context, ns, name string) (*discoveryv1.EndpointSlice, bool)
	// Address is the bridge's host:port; tests point it elsewhere.
	Address func(v *vdiv1alpha1.VdiInstance) string

	mu    sync.Mutex
	locks map[types.NamespacedName]*refLock
}

// The bridge Service's slice, as the manager writes it.
const (
	sliceManager   = "deskube.desku.be"
	errNoEndpoints = bridgeError("the bridge's EndpointSlice names no ready pod of the desktop's")
)

type bridgeError string

func (e bridgeError) Error() string { return string(e) }

// Address is where the bridge listens: an endpoint of the slice the
// manager wrote for the Service status.bridge names, and the desktop
// controls. Not the Service's DNS name: whoever may edit the Service in
// the namespace could turn it into an ExternalName, and the door would
// carry its people's sessions there.
func Address(slice *discoveryv1.EndpointSlice, v *vdiv1alpha1.VdiInstance) (string, error) {
	return endpoint(slice, v, vdiv1alpha1.BridgePortName, vdiv1alpha1.BridgePort)
}

// ClipboardAddress is where the desktop's clipboard agent listens: the
// same slice's endpoint, at its port clipboard.
func ClipboardAddress(slice *discoveryv1.EndpointSlice, v *vdiv1alpha1.VdiInstance) (string, error) {
	return endpoint(slice, v, vdiv1alpha1.ClipboardPortName, vdiv1alpha1.ClipboardPort)
}

// endpoint is a ready address of the slice, at the port of that name and
// number.
func endpoint(slice *discoveryv1.EndpointSlice, v *vdiv1alpha1.VdiInstance, name string, want int32) (string, error) {
	ref := metav1.GetControllerOf(slice)
	if ref == nil || ref.Kind != "VdiInstance" || ref.UID != v.UID ||
		slice.Labels[discoveryv1.LabelServiceName] != v.Status.Bridge ||
		slice.Labels[discoveryv1.LabelManagedBy] != sliceManager {
		return "", errNoEndpoints
	}
	// As the manager writes it: an address of the pod, and the port of
	// its Service by name and number, TCP. An FQDN endpoint would name
	// anywhere.
	if slice.AddressType != discoveryv1.AddressTypeIPv4 && slice.AddressType != discoveryv1.AddressTypeIPv6 {
		return "", errNoEndpoints
	}
	port := int32(0)
	for _, p := range slice.Ports {
		if p.Name != nil && *p.Name == name && p.Port != nil && *p.Port == want &&
			(p.Protocol == nil || *p.Protocol == corev1.ProtocolTCP) {
			port = *p.Port
		}
	}
	if port == 0 {
		return "", errNoEndpoints
	}
	for _, e := range slice.Endpoints {
		if (e.Conditions.Ready == nil || *e.Conditions.Ready) && len(e.Addresses) > 0 {
			return net.JoinHostPort(e.Addresses[0], strconv.Itoa(int(port))), nil
		}
	}
	return "", errNoEndpoints
}

// Target is the bridge's base, under its fixed path prefix.
func (b *Bridges) Target(ctx context.Context, v *vdiv1alpha1.VdiInstance) (*url.URL, error) {
	if v.Status.Bridge == "" {
		return nil, ErrNoBridge
	}
	var addr string
	if b.Address != nil {
		addr = b.Address(v)
	} else {
		slice, ok := b.Slices(ctx, v.Namespace, v.Status.Bridge)
		if !ok {
			return nil, errNoEndpoints
		}
		var err error
		if addr, err = Address(slice, v); err != nil {
			return nil, err
		}
	}
	return &url.URL{Scheme: "http", Host: addr, Path: vdiv1alpha1.BridgePathPrefix}, nil
}

func (b *Bridges) call(
	ctx context.Context, v *vdiv1alpha1.VdiInstance, method, path string, body any,
) (*http.Response, error) {
	base, err := b.Target(ctx, v)
	if err != nil {
		return nil, err
	}
	var in io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		in = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base.String()+path, in)
	if err != nil {
		return nil, err
	}
	req.Header.Set(vdiv1alpha1.BridgeUserHeader, v.Spec.Owner)
	req.Header.Set("Content-Type", "application/json")
	res, err := b.Client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		_ = res.Body.Close()
		return nil, fmt.Errorf("%s %s answered %s", method, path, res.Status)
	}
	return res, nil
}

func (b *Bridges) get(ctx context.Context, v *vdiv1alpha1.VdiInstance, method, path string, body, out any) error {
	res, err := b.call(ctx, v, method, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}

type bridgeHost struct {
	ID     int64  `json:"host_id"`
	Paired string `json:"paired"`
}

// lock serialises a desktop's host lookups: two adds make two hosts.
// Its entry goes once nobody holds it.
func (b *Bridges) lock(v *vdiv1alpha1.VdiInstance) func() {
	key := types.NamespacedName{Namespace: v.Namespace, Name: v.Name}
	b.mu.Lock()
	if b.locks == nil {
		b.locks = map[types.NamespacedName]*refLock{}
	}
	l := b.locks[key]
	if l == nil {
		l = &refLock{}
		b.locks[key] = l
	}
	l.users++
	b.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		b.mu.Lock()
		if l.users--; l.users == 0 {
			delete(b.locks, key)
		}
		b.mu.Unlock()
	}
}

// host is the owner's host on the bridge, Sunshine in the same pod,
// added when the bridge has none.
func (b *Bridges) host(ctx context.Context, v *vdiv1alpha1.VdiInstance) (bridgeHost, error) {
	defer b.lock(v)()
	var list struct {
		Hosts []bridgeHost `json:"hosts"`
	}
	if err := b.get(ctx, v, http.MethodGet, "/api/hosts", nil, &list); err != nil {
		return bridgeHost{}, err
	}
	if len(list.Hosts) > 0 {
		return list.Hosts[0], nil
	}
	if v.Status.BasePort == 0 {
		return bridgeHost{}, errors.New("the desktop has no Sunshine port yet")
	}
	var added struct {
		Host bridgeHost `json:"host"`
	}
	err := b.get(ctx, v, http.MethodPost, "/api/host",
		map[string]any{"address": "127.0.0.1", "http_port": v.Status.BasePort}, &added)
	return added.Host, err
}

// Paired reports whether the bridge's client is paired with Sunshine.
func (b *Bridges) Paired(ctx context.Context, v *vdiv1alpha1.VdiInstance) (bool, error) {
	h, err := b.host(ctx, v)
	return h.Paired == "Paired", err
}

// BeginPairing asks the bridge to pair and returns its PIN. The answer
// streams the outcome later: it is read until ctx ends, as the bridge
// may drop a pairing whose caller left.
func (b *Bridges) BeginPairing(ctx context.Context, v *vdiv1alpha1.VdiInstance) (string, error) {
	h, err := b.host(ctx, v)
	if err != nil {
		return "", err
	}
	res, err := b.call(ctx, v, http.MethodPost, "/api/pair", map[string]any{"host_id": h.ID})
	if err != nil {
		return "", err
	}
	lines := bufio.NewScanner(io.LimitReader(res.Body, 64<<10))
	for lines.Scan() {
		var line struct {
			Pin string `json:"Pin"`
		}
		if json.Unmarshal(lines.Bytes(), &line) == nil && line.Pin != "" {
			go func() {
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
			}()
			return line.Pin, nil
		}
	}
	_ = res.Body.Close()
	return "", errors.New("the bridge gave no PIN")
}

// Entry is the bridge's page that plays the desktop's Desktop app,
// over its WebSocket: no UDP, no ICE server.
func (b *Bridges) Entry(ctx context.Context, v *vdiv1alpha1.VdiInstance) (string, error) {
	h, err := b.host(ctx, v)
	if err != nil {
		return "", err
	}
	var list struct {
		Apps []struct {
			ID    int64  `json:"app_id"`
			Title string `json:"title"`
		} `json:"apps"`
	}
	if err := b.get(ctx, v, http.MethodGet, "/api/apps?host_id="+strconv.FormatInt(h.ID, 10), nil, &list); err != nil {
		return "", err
	}
	if len(list.Apps) == 0 {
		return "", errors.New("the desktop's Sunshine lists no app")
	}
	app := list.Apps[0].ID
	for _, a := range list.Apps {
		if a.Title == "Desktop" {
			app = a.ID
			break
		}
	}
	q := url.Values{
		"hostId": {strconv.FormatInt(h.ID, 10)}, "appId": {strconv.FormatInt(app, 10)}, "dataTransport": {"websocket"},
	}
	return "stream.html?" + q.Encode(), nil
}

// CloseApp asks the bridge to close the app on Sunshine, as the owner.
func (b *Bridges) CloseApp(ctx context.Context, v *vdiv1alpha1.VdiInstance) error {
	h, err := b.host(ctx, v)
	if err != nil {
		return err
	}
	res, err := b.call(ctx, v, http.MethodPost, "/api/host/cancel", map[string]any{"host_id": h.ID})
	if err != nil {
		return err
	}
	done(res)
	return nil
}
