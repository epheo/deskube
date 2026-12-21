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

// Package relay reaches Sunshine in a desktop pod through an exec into
// the pod's relay container, cmd/relay. No pod address is needed: a pod
// on its project's own network keeps none the manager can reach, and a
// Kata pod takes exec but no port-forward.
package relay

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/epheo/deskube/internal/sunshine"
)

// The relay container and its command, as config/policy/relay_exec.yaml
// admits them: the manager's exec runs nothing else, nowhere else.
const (
	Container = "deskube-relay"
	Binary    = "/relay"
	// Wait is the container's own process.
	Wait = "wait"
)

// Command is the exec's whole argv for one of Sunshine's ports.
func Command(port string) []string { return []string{Binary, port} }

// Dialer opens exec streams through the API server.
type Dialer struct {
	config *rest.Config
	client rest.Interface
}

// NewDialer reaches pods with config's identity, which needs create and
// get on pods/exec: get for the WebSocket upgrade, create for SPDY.
func NewDialer(config *rest.Config) (*Dialer, error) {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return &Dialer{config: config, client: clientset.CoreV1().RESTClient()}, nil
}

// For reaches Sunshine in the pod through its relay.
func (d *Dialer) For(namespace, pod string) sunshine.Dialer {
	return Pod{dialer: d, Namespace: namespace, Name: pod}
}

// Pod is a desktop pod's relay.
type Pod struct {
	dialer    *Dialer
	Namespace string
	Name      string
}

// DialSunshine opens the port through a new exec.
func (p Pod) DialSunshine(ctx context.Context, port string) (net.Conn, error) {
	return p.dialer.dial(ctx, p.Namespace, p.Name, port)
}

func (d *Dialer) dial(ctx context.Context, namespace, pod, port string) (net.Conn, error) {
	req := d.client.Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: Container, Command: Command(port), Stdin: true, Stdout: true, Stderr: true,
		}, scheme.ParameterCodec)
	ws, err := remotecommand.NewWebSocketExecutor(d.config, "GET", req.URL().String())
	if err != nil {
		return nil, err
	}
	spdy, err := remotecommand.NewSPDYExecutor(d.config, "POST", req.URL())
	if err != nil {
		return nil, err
	}
	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return nil, err
	}
	ours, theirs := net.Pipe()
	// The dial's context ends with the dial; the stream lives until Close.
	stream, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c := &conn{Conn: ours, cancel: cancel, done: make(chan struct{})}
	go func() {
		stderr := &capped{max: 1024}
		err := exec.StreamWithContext(stream, remotecommand.StreamOptions{Stdin: theirs, Stdout: theirs, Stderr: stderr})
		if err != nil && stream.Err() == nil {
			c.err = fmt.Errorf("relay %s in %s/%s: %w%s", port, namespace, pod, err, stderr.detail())
		}
		close(c.done)
		_ = theirs.Close()
	}()
	return c, nil
}

// conn reads and writes one exec's stdin and stdout. Once the exec has
// ended, its error stands for the pipe's own.
type conn struct {
	net.Conn
	cancel context.CancelFunc
	done   chan struct{}
	err    error
	once   sync.Once
}

func (c *conn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	return n, c.cause(err)
}

func (c *conn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	return n, c.cause(err)
}

func (c *conn) cause(err error) error {
	if err == nil {
		return nil
	}
	select {
	case <-c.done:
		if c.err != nil {
			return c.err
		}
	default:
	}
	return err
}

// closeGrace bounds how long an exec may outlive its connection.
const closeGrace = 10 * time.Second

// Close ends the relay's stdin: it closes Sunshine's connection, exits,
// and the exec ends cleanly. Only an exec that outlives that is
// cancelled: one cancelled at once has client-go log the WebSocket it
// tears down as errors, several an exec.
func (c *conn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		go func() {
			select {
			case <-c.done:
			case <-time.After(closeGrace):
			}
			c.cancel()
		}()
	})
	return err
}

// A relay's stderr has no bound: the exec's error quotes its start.
type capped struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (w *capped) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := w.max - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (w *capped) detail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := strings.TrimSpace(w.buf.String()); s != "" {
		return ": " + s
	}
	return ""
}
