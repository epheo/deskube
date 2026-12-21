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

// Command relay carries one connection to Sunshine, on the pod's
// localhost, over its standard input and output. The manager runs it
// through exec: a pod on its project's own network has no address the
// manager reaches, and a Kata pod takes no port-forward, but both take
// exec.
//
//	relay wait   the container's process: it waits for SIGTERM
//	relay http   Sunshine's HTTP port, the base
//	relay web    its admin API, the base plus one
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// baseEnv is the desktop's base port, as the desktop's own container is
// told it.
const baseEnv = "DESKUBE_PORT"

// Offsets from the base, Sunshine's: internal/sunshine holds the same,
// and a test holds the two together. Nothing else is reachable.
var offsets = map[string]int{"http": 0, "web": 1}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "wait" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		<-ctx.Done()
		stop()
		return
	}
	os.Exit(run(os.Args[1:], os.Getenv(baseEnv), os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, base string, in io.Reader, out, errs io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprintln(errs, "usage: relay wait|http|web")
		return 2
	}
	offset, ok := offsets[args[0]]
	if !ok {
		_, _ = fmt.Fprintln(errs, "usage: relay wait|http|web")
		return 2
	}
	port, err := sunshinePort(base, offset)
	if err != nil {
		_, _ = fmt.Fprintln(errs, "relay:", err)
		return 1
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		_, _ = fmt.Fprintln(errs, "relay:", err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	// A Sunshine that never answers would keep this process, and its
	// exec, alive. The manager's calls take seconds.
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	go func() {
		_, _ = io.Copy(conn, in)
		// The request is whole: Sunshine answers, then closes.
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	if _, err := io.Copy(out, conn); err != nil {
		_, _ = fmt.Fprintln(errs, "relay:", err)
		return 1
	}
	return 0
}

// sunshinePort refuses a base a desktop never gets: a privileged port,
// or one whose web port would not fit.
func sunshinePort(base string, offset int) (int, error) {
	if base == "" {
		return 0, errors.New(baseEnv + " is not set")
	}
	n, err := strconv.Atoi(base)
	if err != nil || n < 1024 || n > 65534 {
		return 0, fmt.Errorf("%s=%q is no base port: 1024 to 65534", baseEnv, base)
	}
	return n + offset, nil
}
