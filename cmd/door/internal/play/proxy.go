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
	"context"
	"crypto/rand"
	"encoding/base64"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	vdiv1alpha1 "github.com/epheo/deskube/api/v1alpha1"
)

// Prefix is where links live.
const Prefix = "/play/"

// Headers go on every /play response, the door's refusals and the
// bridge's 101 included. The sandbox puts the bridge's script in an
// opaque origin even when the link is loaded top-level: it reads no
// cookie of the door's, calls no API of it with the person's session,
// and registers no service worker. No allow-same-origin, no
// allow-top-navigation, no allow-popups-to-escape-sandbox.
func Headers(h http.Header) {
	for k, v := range headers {
		h.Set(k, v)
	}
}

var headers = map[string]string{
	"Content-Security-Policy": "sandbox allow-scripts; frame-ancestors 'self'",
	// The link is in the URL: no request the frame makes may carry it.
	"Referrer-Policy":        "no-referrer",
	"X-Content-Type-Options": "nosniff",
	"Cache-Control":          "no-store",
}

func randomID() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Handler serves /play/<capability>/... origin is the door's own origin
// for r: a frame sends Origin null, the door's pages its own, and any
// other is another site holding a link it should not.
func (h *Hub) Handler(origin func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Headers(w.Header())
		frameCORS(w.Header(), r.Header.Get("Origin"))
		refuse := func(code int, why string) {
			http.Error(w, why, code)
		}
		if o := r.Header.Get("Origin"); o != "" && o != opaque && o != origin(r) {
			refuse(http.StatusForbidden, "This link opens from the door only.")
			return
		}
		escaped := strings.TrimPrefix(r.URL.EscapedPath(), Prefix)
		token, rest, _ := strings.Cut(escaped, "/")
		if dotSegment(rest) {
			refuse(http.StatusBadRequest, "No dot segment in a link's path.")
			return
		}
		g, err := h.admit(token)
		if err != nil {
			refuse(http.StatusForbidden, "This link to the desktop no longer works. Open it again from your desktops.")
			return
		}
		if preflight(r) {
			answerPreflight(w)
			return
		}
		v, err := h.cfg.Desktops.Desktop(r.Context(), g.sess, g.cap.Namespace, g.cap.Desktop)
		if err != nil || v.UID != g.cap.UID {
			refuse(http.StatusForbidden, "This desktop is not yours to open.")
			return
		}
		target, err := h.cfg.Bridge.Target(r.Context(), v)
		if err != nil {
			log.Printf("door: play %s: %v", g.key(), err)
			refuse(http.StatusBadGateway, "The desktop's bridge is not there.")
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		// Ending the grant cancels the request: ReverseProxy then closes
		// the bridge's side of a WebSocket, and with it the browser's.
		stop := context.AfterFunc(g.ctx, cancel)
		defer stop()
		if upgrading(r) {
			code, ok := h.socket(g)
			if !ok {
				refuse(code, "This desktop is already open, or you have too many open.")
				return
			}
			defer h.unsocket(g)
		}
		h.track(g, 1)
		defer h.track(g, -1)
		// ReverseProxy adds the bridge's headers to these: the response
		// sets them again, once.
		for k := range w.Header() {
			w.Header().Del(k)
		}
		proxy(target, rest, Prefix+token, r.Header.Get("Origin"), g).ServeHTTP(w, r.WithContext(ctx))
	})
}

// dotSegment reports a . or .. segment, escaped or not: the bridge
// would read it as a step up its tree, past the prefix it was given.
func dotSegment(rest string) bool {
	for _, seg := range strings.Split(rest, "/") {
		if s, err := url.PathUnescape(seg); err != nil || s == "." || s == ".." {
			return true
		}
	}
	return false
}

// upgrading is ReverseProxy's own test of an upgrade: Connection names
// the upgrade token, whatever protocol Upgrade names. A narrower test
// let a second stream of another spelling past the count.
func upgrading(r *http.Request) bool {
	for _, v := range r.Header.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func proxy(target *url.URL, rest, prefix, origin string, g *grant) *httputil.ReverseProxy {
	config := rest == configPath
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			config = config && pr.In.Method == http.MethodGet
			if config {
				// Plain, to rewrite: the transport asks gzip and undoes it.
				pr.Out.Header.Del("Accept-Encoding")
			}
			out := pr.Out.URL
			out.Scheme, out.Host = target.Scheme, target.Host
			out.RawPath = strings.TrimSuffix(target.EscapedPath(), "/") + "/" + rest
			out.Path, _ = url.PathUnescape(out.RawPath)
			out.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = target.Host
			// The bridge gets none of the person's credentials.
			for _, name := range []string{"Cookie", "Authorization", "Proxy-Authorization", "Referer"} {
				pr.Out.Header.Del(name)
			}
			// The bridge believes this header from any caller: the frame's
			// copy goes, the link's person is named.
			pr.Out.Header.Del(vdiv1alpha1.BridgeUserHeader)
			pr.Out.Header.Set(vdiv1alpha1.BridgeUserHeader, g.cap.User)
		},
		ModifyResponse: func(res *http.Response) error {
			// A cookie the bridge set would land on the door's origin, and
			// could shadow the session's.
			res.Header.Del("Set-Cookie")
			res.Header.Del("Content-Security-Policy-Report-Only")
			Headers(res.Header)
			frameCORS(res.Header, origin)
			if config {
				return rewriteConfig(res, prefix)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			Headers(w.Header())
			frameCORS(w.Header(), origin)
			if g.ctx.Err() == nil {
				log.Printf("door: play %s: %v", g.key(), err)
			}
			http.Error(w, "The desktop's bridge did not answer.", http.StatusBadGateway)
		},
		FlushInterval: -1,
		ErrorLog:      log.New(log.Writer(), "door: play: ", log.LstdFlags),
	}
}
