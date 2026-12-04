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

package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/epheo/deskube/internal/sunshine"
)

func TestOffsetsAreSunshines(t *testing.T) {
	want := map[string]int{sunshine.PortHTTP: int(sunshine.OffsetHTTP), sunshine.PortWeb: int(sunshine.OffsetWeb)}
	if len(offsets) != len(want) {
		t.Fatalf("offsets %v, want %v", offsets, want)
	}
	for name, off := range want {
		if offsets[name] != off {
			t.Errorf("%s at %d, Sunshine's at %d", name, offsets[name], off)
		}
	}
}

// answer serves one line: what it read, upper cased, then closes.
func answer(t *testing.T) (port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		line, _ := bufio.NewReader(conn).ReadString('\n')
		_, _ = io.WriteString(conn, strings.ToUpper(line))
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestRunCarriesOneConnection(t *testing.T) {
	for name, offset := range offsets {
		t.Run(name, func(t *testing.T) {
			base := strconv.Itoa(answer(t) - offset)
			var out, errs bytes.Buffer
			if code := run([]string{name}, base, strings.NewReader("ping\n"), &out, &errs); code != 0 {
				t.Fatalf("exit %d: %s", code, errs.String())
			}
			if out.String() != "PING\n" {
				t.Fatalf("got %q", out.String())
			}
		})
	}
}

func TestRunRefuses(t *testing.T) {
	cases := []struct {
		name string
		args []string
		base string
		code int
	}{
		{"no argument", nil, "47989", 2},
		{"two arguments", []string{"http", "web"}, "47989", 2},
		{"another port", []string{"https"}, "47989", 2},
		{"a number", []string{"47989"}, "47989", 2},
		{"no base", []string{"http"}, "", 1},
		{"a word", []string{"http"}, "port", 1},
		{"privileged", []string{"http"}, "1023", 1},
		{"no room for web", []string{"web"}, "65535", 1},
		{"negative", []string{"http"}, "-1", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errs bytes.Buffer
			if code := run(c.args, c.base, strings.NewReader(""), &out, &errs); code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, errs.String())
			}
			// The refusal says why: no dial was tried.
			want := "usage"
			if c.code == 1 {
				want = baseEnv
			}
			if out.Len() != 0 || !strings.Contains(errs.String(), want) {
				t.Fatalf("out %q, errors %q, want %s", out.String(), errs.String(), want)
			}
		})
	}
}
