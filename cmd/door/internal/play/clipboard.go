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
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	discoveryv1 "k8s.io/api/discovery/v1"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/auth"
)

// Clipboard moves text to and from the clipboard agent in a desktop's
// pod. The agent asks nobody who calls: the hub asks as the person
// first, on every call.
type Clipboard interface {
	Set(ctx context.Context, v *vdiv1alpha1.VdiInstance, text []byte) error
	Get(ctx context.Context, v *vdiv1alpha1.VdiInstance) ([]byte, error)
}

// MaxClipboard bounds the text each way, as the agent does.
const MaxClipboard = 1 << 20

// agentTime bounds a call to the agent: a desktop program that owns the
// clipboard may stream into it without end.
var agentTime = 10 * time.Second

// What a clipboard call ends in, besides the text.
var (
	ErrNoClipboard       = errors.New("copy and paste is off for this desktop")
	ErrClipboardAway     = errors.New("the desktop's clipboard does not answer")
	ErrClipboardEmpty    = errors.New("the desktop's clipboard is empty")
	ErrClipboardNotText  = errors.New("the desktop's clipboard holds no text")
	ErrClipboardTooLarge = errors.New("the text is over 1 MiB")
	ErrClipboardBusy     = errors.New("the desktop's clipboard is busy")
)

// PlainText says a Content-Type is text/plain in UTF-8, the one type
// moved either way. The bytes are checked apart.
func PlainText(contentType string) bool {
	mt, params, err := mime.ParseMediaType(contentType)
	charset := params["charset"]
	return err == nil && mt == "text/plain" && (charset == "" || strings.EqualFold(charset, "utf-8"))
}

// Clipboards reaches each desktop's clipboard agent at the endpoint the
// manager wrote for the bridge Service's port clipboard.
type Clipboards struct {
	Client *http.Client
	// Slices reads an EndpointSlice by namespace and name, from the
	// door's cache.
	Slices func(ctx context.Context, ns, name string) (*discoveryv1.EndpointSlice, bool)
}

func (c *Clipboards) call(
	ctx context.Context, v *vdiv1alpha1.VdiInstance, path string, body []byte,
) (*http.Response, error) {
	if v.Status.Bridge == "" {
		return nil, ErrNoClipboard
	}
	slice, ok := c.Slices(ctx, v.Namespace, v.Status.Bridge)
	if !ok {
		return nil, ErrClipboardAway
	}
	addr, err := ClipboardAddress(slice, v)
	if err != nil {
		return nil, ErrClipboardAway
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	res, err := c.Client.Do(req)
	if err != nil {
		// The error names the address, never the text.
		log.Printf("door: clipboard of %s/%s: %v", v.Namespace, v.Name, err)
		return nil, ErrClipboardAway
	}
	return res, nil
}

func done(res *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
	_ = res.Body.Close()
}

// Set puts text on the desktop's clipboard.
func (c *Clipboards) Set(ctx context.Context, v *vdiv1alpha1.VdiInstance, text []byte) error {
	ctx, cancel := context.WithTimeout(ctx, agentTime)
	defer cancel()
	res, err := c.call(ctx, v, "/set", text)
	if err != nil {
		return err
	}
	defer done(res)
	if res.StatusCode/100 == 2 {
		return nil
	}
	return refused(v, "set", res)
}

// refused is what an agent's refusal means. Its body is never read out.
func refused(v *vdiv1alpha1.VdiInstance, verb string, res *http.Response) error {
	switch res.StatusCode {
	case http.StatusBadRequest, http.StatusUnsupportedMediaType:
		return ErrClipboardNotText
	case http.StatusRequestEntityTooLarge:
		return ErrClipboardTooLarge
	case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return ErrClipboardBusy
	}
	log.Printf("door: clipboard of %s/%s: %s answered %s", v.Namespace, v.Name, verb, res.Status)
	return ErrClipboardAway
}

// Get is the desktop's clipboard, as text.
func (c *Clipboards) Get(ctx context.Context, v *vdiv1alpha1.VdiInstance) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, agentTime)
	defer cancel()
	res, err := c.call(ctx, v, "/get", nil)
	if err != nil {
		return nil, err
	}
	defer done(res)
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNoContent:
		return nil, ErrClipboardEmpty
	default:
		return nil, refused(v, "get", res)
	}
	if !PlainText(res.Header.Get("Content-Type")) {
		return nil, ErrClipboardNotText
	}
	text, err := io.ReadAll(io.LimitReader(res.Body, MaxClipboard+1))
	switch {
	case err != nil:
		return nil, ErrClipboardAway
	case len(text) > MaxClipboard:
		return nil, ErrClipboardTooLarge
	case !utf8.Valid(text):
		return nil, ErrClipboardNotText
	case len(text) == 0:
		return nil, ErrClipboardEmpty
	}
	return text, nil
}

// clipboardOf is the caller's desktop ns/name, asked as them now: its
// owner the person the cluster says they are, and a get on it by name.
// Never on the word of an earlier Open or a cached right: a binding
// revoked since holds.
func (h *Hub) clipboardOf(ctx context.Context, s *auth.Session, ns, name string) (*vdiv1alpha1.VdiInstance, error) {
	if h.cfg.Clipboard == nil {
		return nil, ErrNoClipboard
	}
	v, err := h.cfg.Desktops.DesktopNow(ctx, s, ns, name)
	if err != nil {
		return nil, err
	}
	if !v.Status.Clipboard || v.Status.Bridge == "" {
		return nil, ErrNoClipboard
	}
	return v, nil
}

// SetClipboard puts the caller's text on their desktop's clipboard.
func (h *Hub) SetClipboard(ctx context.Context, s *auth.Session, ns, name string, text []byte) error {
	v, err := h.clipboardOf(ctx, s, ns, name)
	if err != nil {
		return err
	}
	return h.cfg.Clipboard.Set(ctx, v, text)
}

// ReadClipboard is the caller's desktop's clipboard.
func (h *Hub) ReadClipboard(ctx context.Context, s *auth.Session, ns, name string) ([]byte, error) {
	v, err := h.clipboardOf(ctx, s, ns, name)
	if err != nil {
		return nil, err
	}
	return h.cfg.Clipboard.Get(ctx, v)
}
