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

// Package browsertest drives headless Chromium for the door's tests:
// only a browser shows what a page may send, and from which origin.
package browsertest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// path is DOOR_TEST_BROWSER, else the first of these on PATH.
func path(t testing.TB) string {
	t.Helper()
	if b := os.Getenv("DOOR_TEST_BROWSER"); b != "" {
		return b
	}
	for _, name := range []string{"chromium-browser", "chromium", "google-chrome", "google-chrome-stable"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	// CI's runners carry Chrome: a skip there would hide the only tests
	// of what a browser sends.
	if os.Getenv("CI") != "" {
		t.Fatal("no Chromium on PATH in CI: set DOOR_TEST_BROWSER")
	}
	t.Skip("no Chromium on PATH: set DOOR_TEST_BROWSER")
	return ""
}

// Browser speaks the DevTools protocol over --remote-debugging-pipe:
// no WebSocket, no dependency.
type Browser struct {
	w       *os.File
	mu      sync.Mutex
	next    int
	waiting map[int]chan json.RawMessage
	session string
}

// Start runs a browser with one blank tab, gone when t ends.
func Start(t testing.TB) *Browser {
	t.Helper()
	toBrowser, ours, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	theirs, fromBrowser, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := os.MkdirTemp("", "door-browser")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path(t), "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run",
		"--no-default-browser-check", "--remote-debugging-pipe", "--user-data-dir="+profile, "about:blank")
	cmd.ExtraFiles = []*os.File{toBrowser, fromBrowser}
	// Its own group: the browser's helpers go with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		_ = os.RemoveAll(profile)
	})
	_ = toBrowser.Close()
	_ = fromBrowser.Close()
	b := &Browser{w: ours, waiting: map[int]chan json.RawMessage{}}
	go b.read(theirs)
	var target struct {
		TargetID string `json:"targetId"`
	}
	b.Call(t, "Target.createTarget", map[string]any{"url": "about:blank"}, &target)
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	b.Call(t, "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached)
	b.session = attached.SessionID
	return b
}

func (b *Browser) read(from *os.File) {
	r := bufio.NewReader(from)
	for {
		msg, err := r.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(msg[:len(msg)-1], &m) != nil || m.ID == 0 {
			continue
		}
		b.mu.Lock()
		ch := b.waiting[m.ID]
		delete(b.waiting, m.ID)
		b.mu.Unlock()
		if ch != nil {
			if m.Error != nil {
				ch <- m.Error
			} else {
				ch <- m.Result
			}
		}
	}
}

// Call sends method to the tab and decodes its answer into out.
func (b *Browser) Call(t testing.TB, method string, params map[string]any, out any) {
	t.Helper()
	b.mu.Lock()
	b.next++
	id := b.next
	ch := make(chan json.RawMessage, 1)
	b.waiting[id] = ch
	msg := map[string]any{"id": id, "method": method, "params": params}
	if b.session != "" {
		msg["sessionId"] = b.session
	}
	raw, _ := json.Marshal(msg)
	_, err := b.w.Write(append(raw, 0))
	b.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-ch:
		if out != nil {
			if err := json.Unmarshal(res, out); err != nil {
				t.Fatalf("%s: %s", method, res)
			}
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: no answer from the browser", method)
	}
}

// Eval runs script in the page, past its CSP: as a person's clicks are.
func (b *Browser) Eval(t testing.TB, script string) string {
	t.Helper()
	var res struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	b.Call(t, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true}, &res)
	return fmt.Sprint(res.Result.Value)
}

// Until waits for the page's text to hold want, and returns it.
func (b *Browser) Until(t testing.TB, want string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		text := b.Eval(t, "document.readyState === 'complete' && document.body ? document.body.innerText : ''")
		if strings.Contains(text, want) {
			return text
		}
		if time.Now().After(deadline) {
			t.Fatalf("the page never said %q; it says %q", want, text)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
