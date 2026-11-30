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
	"net/http"
	"time"

	"github.com/epheo/deskube/cmd/door/internal/auth"
	"github.com/epheo/deskube/cmd/door/internal/play"
)

type playerPage struct {
	frame
	ID     string
	Status play.Status
	// Card is the desktop's row, for the acts the player offers too.
	Card *card
}

func (s *Server) player(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	st, err := s.cfg.Hub.Status(sess, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, sess, err)
		return
	}
	p := playerPage{frame: s.frame(sess), ID: r.PathValue("id"), Status: st}
	if v, ok := s.view(w, r, sess, nil); ok {
		for i := range v.Cards {
			if c := &v.Cards[i]; c.Namespace == st.Namespace && c.Name == st.Desktop {
				p.Card = c
			}
		}
	} else {
		return
	}
	s.render(w, http.StatusOK, "player.html", p)
}

// playReply is a link's status, and when its sign-in ends: the player
// asks for a new sign-in before then, so no stream stops unsaid.
type playReply struct {
	play.Status
	SignInLeft int64 `json:"signInLeft"`
}

func (s *Server) playAPI(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	id := r.PathValue("id")
	var st play.Status
	var err error
	switch r.PathValue("verb") {
	case "keep":
		st, err = s.cfg.Hub.Keep(sess, id)
	case "leave":
		if err = s.cfg.Hub.Leave(sess, id); err == nil {
			st, err = s.cfg.Hub.Status(sess, id)
		}
	default:
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, play.ErrNoGrant) {
		writeJSON(w, http.StatusNotFound, map[string]string{keyWhy: "This desktop link is gone. Open the desktop again."})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{keyWhy: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, playReply{Status: st, SignInLeft: int64(time.Until(st.SignInEnds) / time.Second)})
}
