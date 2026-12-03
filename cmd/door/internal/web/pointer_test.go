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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/epheo/deskube/cmd/door/internal/browsertest"
)

// In Chromium, through the door's player: a click in its frame may lock
// the pointer, as the client's "Lock Mouse" does. Both the frame's
// sandbox and the bridge page's policy allow it.
func TestBrowserPlayerFrameLocksThePointer(t *testing.T) {
	r := newSizeRig(t)
	r.bridge.mu.Lock()
	r.bridge.files = map[string]string{
		"stream.html": `<!doctype html><title>desktop</title>` +
			`<div id="input" style="position:fixed;inset:0"></div><script src="lock.js"></script>`,
		"lock.js": `const input = document.getElementById("input");
const say = (what) => fetch("heard", { method: "POST", body: what });
document.addEventListener("pointerlockchange", () => say(document.pointerLockElement === input ? "locked" : "released"));
document.addEventListener("pointerlockerror", () => say("refused"));
let over = false;
input.addEventListener("mousemove", () => { if (!over) { over = true; say("over"); } });
// As the client: raw motion first, the plain lock where it is not supported.
input.addEventListener("mousedown", async () => {
  try { await input.requestPointerLock({ unadjustedMovement: true }); }
  catch (e) {
    say("raw " + e.name);
    if (e.name === "NotSupportedError") input.requestPointerLock();
  }
});
say("ready");`,
	}
	r.bridge.mu.Unlock()
	heard := func(want string) bool {
		r.bridge.mu.Lock()
		defer r.bridge.mu.Unlock()
		return slices.Contains(r.bridge.heard, want)
	}
	door := strings.Replace(r.srv.URL, "127.0.0.1", "localhost", 1)
	c := browsertest.Start(t)
	c.Call(t, "Page.navigate", map[string]any{"url": door + "/signin"}, nil)
	c.Until(t, "Paste a token")
	c.Eval(t, `document.getElementById('token').value = 't-alice';
		document.querySelector('form.paste button').click(); 'sent'`)
	c.Until(t, "Your desktops")
	c.Eval(t, `document.querySelector('form[action="/desktops/open"]').submit(); 'sent'`)
	deadline := time.Now().Add(15 * time.Second)
	for !heard("ready") {
		if time.Now().After(deadline) {
			t.Fatal("the frame's page never loaded")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The frame is another site's, so another process's: Chromium sends it
	// input only once its hit-test data reached the browser, a while
	// after its page ran. A press before went to the player's page.
	for deadline = time.Now().Add(5 * time.Second); !heard("over"); {
		if time.Now().After(deadline) {
			t.Fatal("the frame never got the pointer")
		}
		c.Hover(t, "#screen")
		time.Sleep(100 * time.Millisecond)
	}
	c.Click(t, "#screen")
	for deadline = time.Now().Add(5 * time.Second); !heard("locked"); {
		if time.Now().After(deadline) {
			r.bridge.mu.Lock()
			defer r.bridge.mu.Unlock()
			t.Fatalf("the frame said %v; want locked", r.bridge.heard)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
