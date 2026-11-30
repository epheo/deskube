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

package web

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
	"github.com/epheo/deskube/cmd/door/internal/desks"
)

// A Go client sends the Origin a test sets: only a browser shows which
// Origin its own form posts carry under the pages' Referrer-Policy.
// DOOR_TEST_BROWSER names one; else the first of these on PATH.
func browser(t *testing.T) string {
	t.Helper()
	if b := os.Getenv("DOOR_TEST_BROWSER"); b != "" {
		return b
	}
	for _, name := range []string{"chromium-browser", "chromium", "google-chrome", "google-chrome-stable"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	// CI's runners carry Chrome: a skip there would hide the one test of
	// what a browser sends.
	if os.Getenv("CI") != "" {
		t.Fatal("no Chromium on PATH in CI: set DOOR_TEST_BROWSER")
	}
	t.Skip("no Chromium on PATH: set DOOR_TEST_BROWSER")
	return ""
}

// cdp speaks the DevTools protocol over --remote-debugging-pipe: no
// WebSocket, no dependency.
type cdp struct {
	w       *os.File
	mu      sync.Mutex
	next    int
	waiting map[int]chan json.RawMessage
	session string
}

func startBrowser(t *testing.T) *cdp {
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
	cmd := exec.Command(browser(t), "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run",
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
	c := &cdp{w: ours, waiting: map[int]chan json.RawMessage{}}
	go func() {
		r := bufio.NewReader(theirs)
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
			c.mu.Lock()
			ch := c.waiting[m.ID]
			delete(c.waiting, m.ID)
			c.mu.Unlock()
			if ch != nil {
				if m.Error != nil {
					ch <- m.Error
				} else {
					ch <- m.Result
				}
			}
		}
	}()
	var target struct {
		TargetID string `json:"targetId"`
	}
	c.call(t, "Target.createTarget", map[string]any{"url": "about:blank"}, &target)
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	c.call(t, "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached)
	c.session = attached.SessionID
	return c
}

func (c *cdp) call(t *testing.T, method string, params map[string]any, out any) {
	t.Helper()
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan json.RawMessage, 1)
	c.waiting[id] = ch
	msg := map[string]any{"id": id, "method": method, "params": params}
	if c.session != "" {
		msg["sessionId"] = c.session
	}
	raw, _ := json.Marshal(msg)
	_, err := c.w.Write(append(raw, 0))
	c.mu.Unlock()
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

// eval runs script in the page, past its CSP: as a person's clicks are.
func (c *cdp) eval(t *testing.T, script string) string {
	t.Helper()
	var res struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	c.call(t, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true}, &res)
	return fmt.Sprint(res.Result.Value)
}

// until waits for the page's text to hold want.
func (c *cdp) until(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		text := c.eval(t, "document.readyState === 'complete' ? document.body.innerText : ''")
		if strings.Contains(text, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the page never said %q; it says %q", want, text)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The door's own forms post from a real browser: sign in with a pasted
// token, stop a desktop, sign out. Under Referrer-Policy no-referrer each
// was refused, its Origin null.
func TestBrowserFormsPost(t *testing.T) {
	r := newRig(t)
	r.desks.view.Rows = []desks.Row{{
		Namespace: "ns", Name: "design-alice", UID: "du", Pool: "design", Stop: true,
		Assignment: vdiv1alpha1.AssignmentPersonal, State: desks.State{Label: "Ready", Tone: desks.ToneOK},
		Claim: &desks.Claim{Name: "design-x", UID: "cu", Phase: vdiv1alpha1.ClaimBound, Running: true},
	}}
	// localhost, not 127.0.0.1: a browser keeps Secure cookies there
	// over plain HTTP.
	_, port, err := net.SplitHostPort(strings.TrimPrefix(r.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	door := "http://localhost:" + port
	c := startBrowser(t)
	c.call(t, "Page.navigate", map[string]any{"url": door + "/signin"}, nil)
	c.until(t, "Paste a token")
	c.eval(t, `document.getElementById('token').value = 't-alice';
		document.querySelector('form.paste button').click(); 'sent'`)
	c.until(t, "Your desktops")

	c.eval(t, `document.querySelector('form[action="/desktops/stop"] button').click(); 'sent'`)
	c.until(t, "Stop requested")
	if len(r.desks.running) != 1 || r.desks.running[0] != "alice design-x stop" {
		t.Fatalf("the stop reached the door as %v", r.desks.running)
	}

	c.eval(t, `document.querySelector('form[action="/signout"] button').click(); 'sent'`)
	c.until(t, "You signed out.")
	if got := c.eval(t, "location.pathname"); got != "/signin" {
		t.Fatalf("signed out to %s", got)
	}
}
