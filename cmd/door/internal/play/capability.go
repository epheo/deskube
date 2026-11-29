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

// Package play opens a person's desktop in their browser: a capability
// the player's frame loads, and the door relaying it to the desktop's
// web bridge while the capability holds.
package play

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// Capability is what a link to the player carries: whose session,
// which desktop, until when. The frame that loads it runs in an opaque
// origin and sends no cookie, so the link is its whole credential.
// Never logged.
type Capability struct {
	ID        string    `json:"id"`
	Session   string    `json:"sid"`
	User      string    `json:"user"`
	Namespace string    `json:"ns"`
	Desktop   string    `json:"name"`
	UID       types.UID `json:"uid"`
	Expiry    int64     `json:"exp"`
}

// ErrBadCapability is a link forged, altered, or past its expiry.
var ErrBadCapability = errors.New("this link to the desktop does not hold")

const capabilityPurpose = "deskube door capability v1\x00"

func mac(key []byte, payload string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(capabilityPurpose))
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// Sign makes c's link token.
func Sign(key []byte, c Capability) string {
	raw, err := json.Marshal(c)
	if err != nil {
		panic(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac(key, payload))
}

// Verify opens token, signed with key and not past its expiry at now.
func Verify(key []byte, token string, now time.Time) (Capability, error) {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok {
		return Capability{}, ErrBadCapability
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, mac(key, payload)) {
		return Capability{}, ErrBadCapability
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Capability{}, ErrBadCapability
	}
	var c Capability
	if json.Unmarshal(raw, &c) != nil || c.ID == "" || !now.Before(time.Unix(c.Expiry, 0)) {
		return Capability{}, ErrBadCapability
	}
	return c, nil
}
