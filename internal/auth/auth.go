// Package auth issues and checks device tokens. A token is 32 random bytes,
// base64url-encoded; the server stores only its SHA-256 (devices.token_hash).
// Pairing (S7) exchanges a short-lived 6-digit code for a new token.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
		if errors.Is(err, store.ErrNotFound) { // removed since the lookup
			return store.Device{}, ErrUnauthorized
		}
		return store.Device{}, err
	}
	return d, nil
}

// Pairing parameters (docs/protocol.md, "Pairing").
const (
	PairCodeDigits  = 6
	PairTTL         = 5 * time.Minute
	PairMaxFailures = 5   // wrong codes, in total, that burn the pending code
	MaxDeviceName   = 100 // characters
)

// ErrBadCode means the code is malformed, wrong, expired, used or burned.
// The caller cannot tell which, on purpose.
var ErrBadCode = store.ErrBadCode

// ErrBadName rejects an empty, too long or invalid device name.
var ErrBadName = errors.New("bad device name")

// NewPairCode returns a uniformly random 6-digit code.
func NewPairCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// HashCode is the stored form of a pairing code.
func HashCode(code string) []byte {
	h := sha256.Sum256([]byte("abook-voice pair " + code))
	return h[:]
}

// ValidCode reports whether code is exactly six ASCII digits.
func ValidCode(code string) bool {
	if len(code) != PairCodeDigits {
		return false
	}
	for _, c := range []byte(code) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// CleanName trims a device name and checks it: 1..MaxDeviceName
// characters of valid text.
func CleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxDeviceName || !store.ValidText(name) {
		return "", ErrBadName
	}
	// The name is printed in the owner's terminal (pair, device list):
	// no control characters (escape sequences) and no bidi overrides.
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return "", ErrBadName
		}
	}
	return name, nil
}

// Pair redeems code for a new device called name and returns it with its
// token, which is never stored. A malformed code is refused without
// touching the store (it does not count towards the burn).
func Pair(ctx context.Context, devices store.DeviceStore, code, name string, now time.Time) (store.Device, string, error) {
	name, err := CleanName(name)
	if err != nil {
		return store.Device{}, "", err
	}
	if !ValidCode(code) {
		return store.Device{}, "", ErrBadCode
	}
	tok, hash, err := NewToken()
	if err != nil {
		return store.Device{}, "", err
	}
	d, err := devices.RedeemPairing(ctx, store.PairRedeem{
		CodeHash: HashCode(code), Name: name, TokenHash: hash, MaxFailures: PairMaxFailures, Now: now,
	})
	if err != nil {
		return store.Device{}, "", err
	}
	return d, tok, nil
}
