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
	"path/filepath"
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
	// exited closes when the browser does; stderr is what it said.
	exited  chan struct{}
	waitErr error
	stderr  *tail
}

// tail keeps the last tailSize bytes written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

const tailSize = 8 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - tailSize; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// A cold start answers far later than any call after it: on CI's four
// cores, beside envtest's apiservers and another package's browser, it
// passed 20 s twice (runs 46365863665 and 46923048405).
const (
	startupDeadline = 90 * time.Second
	callDeadline    = 20 * time.Second
)

// startLock makes one browser at a time start on this machine, across
// the packages go test runs at once: the start is what they contend
// for. It returns when this one may start, and its release.
func startLock(t testing.TB) func() {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(os.TempDir(), "deskube-browsertest.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}
}

// reportStartup says how long the browser took to answer first, and
// how long it waited for another's start: in the test's log and, on
// GitHub Actions, in the job's summary, where a passing run shows it.
func reportStartup(t testing.TB, waited, took time.Duration) {
	t.Helper()
	line := fmt.Sprintf("browser start-up %.1f s, after %.1f s waiting for another's, in %s",
		took.Seconds(), waited.Seconds(), t.Name())
	t.Log(line)
	if summary := os.Getenv("GITHUB_STEP_SUMMARY"); summary != "" {
		if f, err := os.OpenFile(summary, os.O_APPEND|os.O_WRONLY, 0); err == nil {
			_, _ = fmt.Fprintln(f, "- "+line)
			_ = f.Close()
		}
	}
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
	// A browser that never answers says why here: CI kept no trace once.
	b := &Browser{w: ours, waiting: map[int]chan json.RawMessage{}, exited: make(chan struct{}), stderr: &tail{}}
	cmd.Stderr = b.stderr
	// Its own group: the browser's helpers go with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	asked := time.Now()
	release := startLock(t)
	defer release()
	began := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		b.waitErr = cmd.Wait()
		close(b.exited)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-b.exited
		_ = os.RemoveAll(profile)
	})
	_ = toBrowser.Close()
	_ = fromBrowser.Close()
	go b.read(theirs)
	var target struct {
		TargetID string `json:"targetId"`
	}
	b.send(t, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &target, startupDeadline)
	release()
	reportStartup(t, began.Sub(asked), time.Since(began))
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
	b.send(t, b.session, method, params, out, callDeadline)
}

// Root sends method to the browser itself, as Browser.grantPermissions
// needs.
func (b *Browser) Root(t testing.TB, method string, params map[string]any, out any) {
	t.Helper()
	b.send(t, "", method, params, out, callDeadline)
}

func (b *Browser) send(t testing.TB, session, method string, params map[string]any, out any, within time.Duration) {
	t.Helper()
	b.mu.Lock()
	b.next++
	id := b.next
	ch := make(chan json.RawMessage, 1)
	b.waiting[id] = ch
	msg := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		msg["sessionId"] = session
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
	case <-b.exited:
		t.Fatalf("%s: the browser exited, %v; it said:\n%s", method, b.waitErr, b.stderr)
	case <-time.After(within):
		t.Fatalf("%s: no answer from the browser in %s; it said:\n%s", method, within, b.stderr)
	}
}

// Eval runs script in the page, past its CSP: as a person's clicks are.
func (b *Browser) Eval(t testing.TB, script string) string {
	t.Helper()
	return b.eval(t, script, false)
}

// Await is Eval of a script whose value is a promise, settled.
func (b *Browser) Await(t testing.TB, script string) string {
	t.Helper()
	return b.eval(t, script, true)
}

func (b *Browser) eval(t testing.TB, script string, await bool) string {
	t.Helper()
	var res struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		Exception *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	b.Call(t, "Runtime.evaluate", map[string]any{
		"expression": script, "returnByValue": true, "awaitPromise": await,
	}, &res)
	if await && res.Exception != nil {
		return "error: " + res.Exception.Text
	}
	return fmt.Sprint(res.Result.Value)
}

// Click presses and releases the mouse on the element selector names,
// as a person does: the page gets a click it may act on as theirs.
func (b *Browser) Click(t testing.TB, selector string) {
	t.Helper()
	x, y := b.center(t, selector)
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		b.Call(t, "Input.dispatchMouseEvent", map[string]any{
			"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1,
		}, nil)
	}
}

// Hover moves the mouse onto the element selector names.
func (b *Browser) Hover(t testing.TB, selector string) {
	t.Helper()
	x, y := b.center(t, selector)
	b.Call(t, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
}

func (b *Browser) center(t testing.TB, selector string) (x, y float64) {
	t.Helper()
	var box struct {
		Result struct {
			Value []float64 `json:"value"`
		} `json:"result"`
	}
	b.Call(t, "Runtime.evaluate", map[string]any{
		"expression": `(() => { const e = document.querySelector(` + quote(selector) + `);
			if (!e || e.hidden) { return []; }
			const r = e.getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2]; })()`,
		"returnByValue": true,
	}, &box)
	if len(box.Result.Value) != 2 {
		t.Fatalf("no %s to point at", selector)
	}
	return box.Result.Value[0], box.Result.Value[1]
}

func quote(s string) string {
	q, _ := json.Marshal(s)
	return string(q)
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
