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
	"errors"
	"io"
	"log"
	"net/http"
	"unicode/utf8"

	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/desks"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

// clipboardPrefix starts the player's copy and paste calls, a POST each
// with the CSRF header: set takes the person's text to their desktop,
// read brings the desktop's back. A read is a POST too: a GET would
// answer any page the browser loads it in.
const clipboardPrefix = "/api/clipboard/"

const (
	verbSet  = "set"
	verbRead = "read"
)

// errNotText is a paste of anything but UTF-8 text.
var errNotText = errors.New("not UTF-8 text")

// The text goes from the body to the agent and back, and into no log.
func (s *Server) clipboardAPI(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ns, name, verb := r.PathValue("ns"), r.PathValue("name"), r.PathValue("verb")
	var err error
	switch verb {
	case verbSet:
		var text []byte
		if text, err = readText(r); err == nil {
			err = s.cfg.Hub.SetClipboard(r.Context(), sess, ns, name, text)
		}
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case verbRead:
		var text []byte
		if text, err = s.cfg.Hub.ReadClipboard(r.Context(), sess, ns, name); err == nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(text)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	s.clipboardFailed(w, sess, verb, err)
}

func readText(r *http.Request) ([]byte, error) {
	if !play.PlainText(r.Header.Get("Content-Type")) {
		return nil, errNotText
	}
	text, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return nil, play.ErrClipboardTooLarge
	case err != nil:
		return nil, err
	case !utf8.Valid(text):
		return nil, errNotText
	}
	return text, nil
}

func (s *Server) clipboardFailed(w http.ResponseWriter, sess *auth.Session, verb string, err error) {
	code, why := http.StatusInternalServerError, unreachable
	switch {
	case errors.Is(err, desks.ErrUnauthorized):
		s.cfg.Store.End(sess, auth.Rejected)
		auth.ClearCookie(w)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"signIn": signInURL(auth.Rejected, ""), keyWhy: auth.Rejected.Words(),
		})
		return
	case errors.Is(err, desks.ErrNotYours):
		code, why = http.StatusNotFound, "You may no longer use this desktop."
	case errors.Is(err, play.ErrNoClipboard):
		code, why = http.StatusConflict, "Copy and paste is off for this desktop."
	case errors.Is(err, play.ErrClipboardAway):
		code, why = http.StatusBadGateway, "The desktop's clipboard does not answer yet. Try again in a moment."
	case errors.Is(err, play.ErrClipboardBusy):
		code, why = http.StatusServiceUnavailable, "The desktop's clipboard is busy. Try again in a moment."
	case errors.Is(err, play.ErrClipboardEmpty):
		w.WriteHeader(http.StatusNoContent)
		return
	case errors.Is(err, errNotText), errors.Is(err, play.ErrClipboardNotText) && verb == verbSet:
		code, why = http.StatusUnsupportedMediaType, "Only text pastes into the desktop."
	case errors.Is(err, play.ErrClipboardNotText):
		code, why = http.StatusUnsupportedMediaType, "The desktop's clipboard holds no text."
	case errors.Is(err, play.ErrClipboardTooLarge) && verb == verbSet:
		code, why = http.StatusRequestEntityTooLarge, "That text is over 1 MiB: paste less at a time."
	case errors.Is(err, play.ErrClipboardTooLarge):
		code, why = http.StatusRequestEntityTooLarge, "The desktop's clipboard holds over 1 MiB: copy less at a time."
	default:
		// Errors name what failed, never the text.
		log.Printf("door: clipboard %s: %v", verb, err)
	}
	writeJSON(w, code, map[string]string{keyWhy: why})
}
