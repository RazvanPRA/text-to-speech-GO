package auth

import (
	"context"
	"errors"
	"testing"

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
