package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/memstore"
)

func TestNewTokenIsRandomAndHashed(t *testing.T) {
	a, ha, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("two tokens are equal")
	}
	if len(a) != 43 {
		t.Fatalf("token length %d, want 43", len(a))
	}
	if string(ha) != string(HashToken(a)) || len(ha) != 32 {
		t.Fatal("hash mismatch")
	}
}

func TestAuthenticate(t *testing.T) {
	ctx := context.Background()
	st := memstore.New(nil)
	tok, hash, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	d, err := st.CreateDevice(ctx, "phone", hash)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Authenticate(ctx, st, tok)
	if err != nil || got.ID != d.ID {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	devs, _ := st.ListDevices(ctx)
	if devs[0].LastSeenAt == nil {
		t.Fatal("device not touched")
	}
	other, _, _ := NewToken()
	for _, bad := range []string{"", "short", other, tok + "x"} {
		if _, err := Authenticate(ctx, st, bad); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("token %q: %v", bad, err)
		}
	}
}

type failing struct{ store.DeviceStore }

func (failing) DeviceByTokenHash(context.Context, []byte) (store.Device, error) {
	return store.Device{}, errors.New("db down")
}

func TestAuthenticateStoreErrorIsNotUnauthorized(t *testing.T) {
	tok, _, _ := NewToken()
	_, err := Authenticate(context.Background(), failing{}, tok)
	if err == nil || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("got %v", err)
	}
}

func TestPairCodes(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		c, err := NewPairCode()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidCode(c) {
			t.Fatalf("code %q", c)
		}
		seen[c] = true
	}
	if len(seen) < 190 {
		t.Fatalf("only %d distinct codes in 200", len(seen))
	}
	for _, bad := range []string{"", "12345", "1234567", "12345a", "١٢٣٤٥٦", " 12345"} {
		if ValidCode(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	if string(HashCode("123456")) == string(HashCode("123457")) || len(HashCode("1")) != 32 {
		t.Fatal("code hash")
	}
}

func TestPair(t *testing.T) {
	ctx := context.Background()
	st := memstore.New(nil)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if _, err := st.CreatePairing(ctx, HashCode("123456"), now.Add(PairTTL)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "   ", strings.Repeat("é", MaxDeviceName+1), "a\x00b"} {
		if _, _, err := Pair(ctx, st, "123456", name, now); !errors.Is(err, ErrBadName) {
			t.Errorf("name %q: %v", name, err)
		}
	}
	// A malformed code does not count as a failure.
	for range PairMaxFailures + 1 {
		if _, _, err := Pair(ctx, st, "12x456", "Pixel", now); !errors.Is(err, ErrBadCode) {
			t.Fatalf("malformed: %v", err)
		}
	}
	d, tok, err := Pair(ctx, st, "123456", "  Pixel 7 ", now)
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "Pixel 7" {
		t.Fatalf("name %q", d.Name)
	}
	got, err := Authenticate(ctx, st, tok)
	if err != nil || got.ID != d.ID {
		t.Fatalf("paired token: %+v %v", got, err)
	}
	if _, _, err := Pair(ctx, st, "123456", "again", now); !errors.Is(err, ErrBadCode) {
		t.Fatalf("reuse: %v", err)
	}
}

// removedMidway finds the device, then reports it gone on TouchDevice, as
// when `device remove` commits between the two queries.
type removedMidway struct{ store.DeviceStore }

func (removedMidway) TouchDevice(context.Context, string) error { return store.ErrNotFound }

func TestAuthenticateDeviceRemovedMidway(t *testing.T) {
	ctx := context.Background()
	st := memstore.New(nil)
	tok, hash, _ := NewToken()
	if _, err := st.CreateDevice(ctx, "phone", hash); err != nil {
		t.Fatal(err)
	}
	if _, err := Authenticate(ctx, removedMidway{st}, tok); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("got %v, want unauthorized (not a retryable error)", err)
	}
}

func TestCleanNameRejectsControlCharacters(t *testing.T) {
	for _, bad := range []string{"a\x1b[2Jb", "a\tb", "evil\u202etxt", "a\u0085b"} {
		if _, err := CleanName(bad); !errors.Is(err, ErrBadName) {
			t.Errorf("%q accepted", bad)
		}
	}
	if n, err := CleanName("Pixel 7 · Răzvan"); err != nil || n != "Pixel 7 · Răzvan" {
		t.Fatalf("%q %v", n, err)
	}
}
