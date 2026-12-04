// Package auth issues and checks device tokens. A token is 32 random bytes,
// base64url-encoded; the server stores only its SHA-256 (devices.token_hash).
// Pairing by code or QR code (S7) builds on these helpers.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// TokenBytes is the entropy of a token.
const TokenBytes = 32

// ErrUnauthorized means the token is missing, malformed or unknown.
var ErrUnauthorized = errors.New("unauthorized")

// NewToken returns a fresh token and the hash to store.
func NewToken() (token string, hash []byte, err error) {
	b := make([]byte, TokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token), nil
}

// HashToken is the stored form of a token.
func HashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Authenticate finds the device that owns token and records that it was
// seen. Lookup is by hash, so the secret itself is never compared; the
// returned hash is still checked in constant time as a second guard.
// Store failures are returned as-is (not ErrUnauthorized), so callers can
// tell a bad token from a database outage.
func Authenticate(ctx context.Context, devices store.DeviceStore, token string) (store.Device, error) {
	if len(token) != base64.RawURLEncoding.EncodedLen(TokenBytes) {
		return store.Device{}, ErrUnauthorized
	}
	want := HashToken(token)
	d, err := devices.DeviceByTokenHash(ctx, want)
	if errors.Is(err, store.ErrNotFound) {
		return store.Device{}, ErrUnauthorized
	}
	if err != nil {
		return store.Device{}, err
	}
	if subtle.ConstantTimeCompare(d.TokenHash, want) != 1 {
		return store.Device{}, ErrUnauthorized
	}
	if err := devices.TouchDevice(ctx, d.ID); err != nil {
		return store.Device{}, err
	}
	return d, nil
}
