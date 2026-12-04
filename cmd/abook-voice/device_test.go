package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/memstore"
)

func TestDeviceAddListRemove(t *testing.T) {
	ctx := context.Background()
	st := memstore.New(nil)
	var out bytes.Buffer
	if err := deviceAction(ctx, st, "add", []string{"Pixel", "8"}, &out); err != nil {
		t.Fatal(err)
	}
	var id, tok string
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "device" {
			id = f[1]
		} else if len(f) == 2 && f[0] == "token" {
			tok = f[1]
		}
	}
	d, err := auth.Authenticate(ctx, st, tok)
	if err != nil || d.ID != id || d.Name != "Pixel 8" {
		t.Fatalf("printed token does not authenticate: %+v %v\n%s", d, err, out.String())
	}
	out.Reset()
	if err := deviceAction(ctx, st, "list", nil, &out); err != nil || !strings.Contains(out.String(), id) {
		t.Fatalf("list: %v %q", err, out.String())
	}
	if strings.Contains(out.String(), tok) {
		t.Fatal("list prints the token")
	}
	if err := deviceAction(ctx, st, "remove", []string{id}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, st, tok); err == nil {
		t.Fatal("removed device still authenticates")
	}
	if err := deviceAction(ctx, st, "add", nil, &out); err == nil {
		t.Fatal("add without a name succeeded")
	}
}
