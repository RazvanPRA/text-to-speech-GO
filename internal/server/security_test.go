package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/RazvanPRA/text-to-speech-GO/internal/ratelimit"
)

// S7: the edge guards in front of the hub and the API.

func dialStatus(t *testing.T, url string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, url, nil)
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err == nil {
		_ = ws.CloseNow()
		return http.StatusSwitchingProtocols
	}
	if res == nil {
		t.Fatalf("dial: %v", err)
	}
	return res.StatusCode
}

func TestWebSocketUpgradeIsRateLimitedPerIP(t *testing.T) {
	e := newHubEnv(t)
	srv := httptest.NewServer(NewHandler(Options{Version: "t", Hub: e.hub, IPLimiter: ratelimit.New(0.001, 2, nil)}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ws"
	for i := range 2 {
		if got := dialStatus(t, url); got != http.StatusSwitchingProtocols {
			t.Fatalf("dial %d: %d", i, got)
		}
	}
	if got := dialStatus(t, url); got != http.StatusTooManyRequests {
		t.Fatalf("over the burst: %d", got)
	}
	// /healthz stays reachable for the container healthcheck.
	res, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %d", res.StatusCode)
	}
}

func TestHelloOverReadLimitCloses(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c := e.dial(t)
	// A valid-looking hello padded past the 4 KiB pre-auth limit.
	big := `{"type":"hello","token":"` + tok + `","client":"` + strings.Repeat("x", 5000) + `","protocol":1,"formats":["pcm16"]}`
	_ = c.ws.Write(context.Background(), websocket.MessageText, []byte(big))
	c.expectClosed(websocket.StatusMessageTooBig)
}

func TestGarbageBeforeHello(t *testing.T) {
	e := newHubEnv(t)
	c := e.dial(t)
	_ = c.ws.Write(context.Background(), websocket.MessageText, bytes.Repeat([]byte{0xff}, 16))
	c.expectError("bad_hello")
	c.expectClosed(websocket.StatusPolicyViolation)
}
