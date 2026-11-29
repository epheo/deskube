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

// Package auth signs people in to the door and keeps their sessions.
// The cluster says who a token is, by a SelfSubjectReview the token
// itself asks; the door never reads a name out of a token.
package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// MinSecret is the shortest secret the door takes.
const MinSecret = 32

// Keys are every key the door uses, each derived from one secret under
// its own name: a value made for one purpose never opens as another.
type Keys struct {
	sealer cipher.AEAD
	csrf   []byte
	// Capability signs the links the player loads.
	Capability []byte
}

// NewKeys derives the door's keys from secret.
func NewKeys(secret []byte) (*Keys, error) {
	if len(secret) < MinSecret {
		return nil, errors.New("the door's secret needs 32 bytes or more")
	}
	derive := func(name string) []byte {
		k, err := hkdf.Key(sha256.New, secret, nil, name, 32)
		if err != nil {
			panic(err)
		}
		return k
	}
	block, err := aes.NewCipher(derive("deskube door cookie v1"))
	if err != nil {
		return nil, err
	}
	sealer, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Keys{
		sealer:     sealer,
		csrf:       derive("deskube door csrf v1"),
		Capability: derive("deskube door capability v1"),
	}, nil
}

// RandomSecret is a secret for a door given none: its sessions end with
// the process, as they do anyway.
func RandomSecret() []byte {
	b := make([]byte, MinSecret)
	_, _ = rand.Read(b)
	return b
}

const sealedPrefix = "v1."

func (k *Keys) seal(purpose string, plain []byte) string {
	return sealedPrefix + base64.RawURLEncoding.EncodeToString(k.sealer.Seal(nil, nil, plain, []byte(purpose)))
}

func (k *Keys) open(purpose, value string) ([]byte, bool) {
	enc, ok := strings.CutPrefix(value, sealedPrefix)
	if !ok {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil, false
	}
	plain, err := k.sealer.Open(nil, nil, raw, []byte(purpose))
	return plain, err == nil
}

func (k *Keys) mac(purpose, value string) string {
	m := hmac.New(sha256.New, k.csrf)
	m.Write([]byte(purpose))
	m.Write([]byte{0})
	m.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func randomString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// TokenKey names a token in caches without holding it.
func TokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
