package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/memstore"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func pairOpts(now func() time.Time) pairOptions {
	return pairOptions{Host: "192.168.1.10", Port: 7878, Now: now, Poll: 5 * time.Millisecond}
}

func TestPairJSONThenRedeem(t *testing.T) {
	ctx := context.Background()
	st := memstore.New(nil)
	now := time.Now()
	o := pairOpts(func() time.Time { return now })
	o.JSON = true
	var out bytes.Buffer
	if err := pairAction(ctx, st, o, &out); err != nil {
		t.Fatal(err)
	}
	var res pairJSON
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("%v: %q", err, out.String())
	}
	if !auth.ValidCode(res.Code) || res.URI != "abook://voice-server?host=192.168.1.10&port=7878&code="+res.Code ||
		!res.ExpiresAt.Equal(now.Add(auth.PairTTL).UTC()) {
		t.Fatalf("output %+v", res)
	}
	if _, _, err := auth.Pair(ctx, st, res.Code, "Pixel", now); err != nil {
		t.Fatalf("printed code does not pair: %v", err)
	}
}

func TestPairWaitsUntilPaired(t *testing.T) {
	ctx := context.Background()
	st := memstore.New(nil)
	out := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- pairAction(ctx, st, pairOpts(time.Now), out) }()
	var code string
	deadline := time.Now().Add(5 * time.Second)
	for code == "" && time.Now().Before(deadline) {
		for _, line := range strings.Split(out.String(), "\n") {
			if rest, ok := strings.CutPrefix(line, "Pairing code: "); ok {
				code = strings.ReplaceAll(rest, " ", "")
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, err := auth.Pair(ctx, st, code, "Pixel 7", time.Now()); err != nil {
		t.Fatalf("pair %q: %v\n%s", code, err, out.String())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "Paired: Pixel 7") || !strings.Contains(s, "█") {
		t.Fatalf("output:\n%s", s)
	}
}

func TestPairEndings(t *testing.T) {
	ctx := context.Background()

	// Expiry.
	st := memstore.New(nil)
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	done := make(chan error, 1)
	go func() { done <- pairAction(ctx, st, pairOpts(clock), &lockedBuffer{}) }()
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	now = now.Add(auth.PairTTL)
	mu.Unlock()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expiry: %v", err)
	}

	// Replaced by a newer pairing.
	st = memstore.New(nil)
	go func() { done <- pairAction(ctx, st, pairOpts(time.Now), &lockedBuffer{}) }()
	time.Sleep(20 * time.Millisecond)
	if _, err := st.CreatePairing(ctx, auth.HashCode("000000"), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("replaced: %v", err)
	}

	// Ctrl-C deletes the code.
	st = memstore.New(nil)
	cctx, cancel := context.WithCancel(ctx)
	o := pairOpts(time.Now)
	var out lockedBuffer
	go func() { done <- pairAction(cctx, st, o, &out) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("cancel: %v", err)
	}
	code := ""
	for _, line := range strings.Split(out.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, "Pairing code: "); ok {
			code = strings.ReplaceAll(rest, " ", "")
		}
	}
	if _, _, err := auth.Pair(ctx, st, code, "Pixel", time.Now()); err == nil {
		t.Fatal("a cancelled code still pairs")
	}
}

func TestPairNeedsAReachableHost(t *testing.T) {
	st := memstore.New(nil)
	for _, host := range []string{"", "0.0.0.0", "127.0.0.1", "my-pc.local"} {
		o := pairOpts(time.Now)
		o.Host = host
		if err := pairAction(context.Background(), st, o, &bytes.Buffer{}); err == nil {
			t.Errorf("host %q accepted", host)
		}
	}
}

func TestRenderQR(t *testing.T) {
	// A 2x2 code: dark on the diagonal.
	black := func(x, y int) bool { return x == y }
	got := renderQR(2, black, true) // invert: dark modules are blocks
	lines := strings.Split(got, "\n")
	if len(lines) != 5 { // (2 + 2*4) rows, two per line
		t.Fatalf("%d lines:\n%s", len(lines), got)
	}
	if mid := []rune(lines[2]); string(mid[4:6]) != "▀▄" {
		t.Fatalf("modules %q", string(mid))
	}
	if strings.ContainsAny(lines[0], "█▀▄") {
		t.Fatalf("quiet zone not empty: %q", lines[0])
	}
	if light := renderQR(2, black, false); !strings.HasPrefix(light, "██") {
		t.Fatalf("default draws light modules: %q", light[:8])
	}
}
