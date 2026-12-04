package main

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbtest"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/server"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

// `device remove` runs in another process: its DeleteDevice NOTIFY must
// reach the serving process's hub, which drops the connection at once. The
// sweep is set to an hour, so only the notification can do it.
func TestDeviceRemoveKicksLiveConnectionThroughNotify(t *testing.T) {
	pool := dbtest.New(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvCfg := config.Default().Server
	srvCfg.SweepEvery = time.Hour
	log := slog.New(slog.DiscardHandler)
	hub := server.NewHub(server.HubOptions{
		Store: pgstore.New(pool), Models: engine.NewRegistry(), Format: audio.FormatPCM16,
		Limits: config.Default().Limits, Server: srvCfg, Version: "test", Log: log,
	})
	srv := httptest.NewServer(server.NewHandler(server.Options{Version: "test", Hub: hub}))
	defer srv.Close()
	defer hub.Close()
	stop := watchDevices(ctx, pool, hub, log)
	defer stop()

	tok, hash, err := auth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	d, err := pgstore.New(pool).CreateDevice(ctx, "phone", hash)
	if err != nil {
		t.Fatal(err)
	}
	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	defer dcancel()
	ws, res, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/ws", nil)
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	hello, _ := protocol.Encode(protocol.Hello{Token: tok, Protocol: 1, Formats: []string{"pcm16"}})
	if err := ws.Write(dctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	read := func() protocol.Message {
		t.Helper()
		_, b, err := ws.Read(dctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		m, err := protocol.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if _, ok := read().(protocol.Welcome); !ok {
		t.Fatal("no welcome")
	}

	// "Another process" removes the device.
	start := time.Now()
	if err := deviceAction(ctx, pgstore.New(pool), "remove", []string{d.ID}, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	m := read()
	if e, ok := m.(protocol.Error); !ok || e.Code != protocol.CodeRevoked {
		t.Fatalf("got %#v, want error revoked", m)
	}
	if _, _, err := ws.Read(dctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("close: %v", err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("revocation took %s", el)
	}
}
