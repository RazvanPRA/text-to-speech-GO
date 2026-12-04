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

	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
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
	c.expectError(protocol.CodeBadHello)
	c.expectClosed(websocket.StatusPolicyViolation)
}

func TestRecheckKicksRemovedDevice(t *testing.T) {
	e := newHubEnv(t)
	d, tok := e.device(t, "phone")
	_, tokB := e.device(t, "other")
	c, _ := e.connect(t, tok)
	other, _ := e.connect(t, tokB)
	e.hub.Kick("no-such-device") // no connection: nothing happens
	e.hub.RecheckDevices(context.Background())
	if err := e.st.DeleteDevice(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	e.hub.RecheckDevices(context.Background())
	c.expectError(protocol.CodeRevoked)
	c.expectClosed(websocket.StatusPolicyViolation)
	// The other device keeps its connection.
	other.send(protocol.JobCancel{JobID: jobJ})
	other.expectError(protocol.CodeNotFound)
	// The removed token no longer opens a connection.
	again := e.dial(t)
	again.send(protocol.Hello{Token: tok, Protocol: 1, Formats: []string{"pcm16"}})
	again.expectError(protocol.CodeUnauthorized)
}

func TestSweepDropsRemovedDevice(t *testing.T) {
	e := newHubEnv(t, func(_ *config.Limits, s *config.Server, _ *hooked) { s.SweepEvery = 30 * time.Millisecond })
	d, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	if err := e.st.DeleteDevice(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	c.expectError(protocol.CodeRevoked) // no NOTIFY, no RecheckDevices: the sweep notices
}

func TestJobIDMustBeAUUID(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	for _, id := range []string{"job-1", "6f1c2d3e4a5b4c6d8e7f000000000001", "6f1c2d3e-4a5b-4c6d-8e7f-00000000000g", " " + job1[1:]} {
		c.send(protocol.JobOpen{JobID: id, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 1})
		if er := c.expectError(protocol.CodeBadMessage); er.JobID != "" {
			t.Fatalf("%q echoed in the error: %+v", id, er)
		}
	}
	// Upper-case hex is a UUID too, and is echoed as sent.
	upper := strings.ToUpper(jobJ)
	c.submit(upper, []string{"one."})
	c.expectAccepted(upper, 1)
}

func TestJobsPerHourAreCapped(t *testing.T) {
	e := newHubEnv(t, func(l *config.Limits, _ *config.Server, _ *hooked) { l.MaxJobsPerHour = 2 })
	_, tok := e.device(t, "phone")
	c, w := e.connect(t, tok)
	if w.Limits.MaxJobsPerHour != 2 {
		t.Fatalf("welcome limits %+v", w.Limits)
	}
	for _, id := range []string{job1, jobA} { // open-then-cancel still counts
		c.send(protocol.JobOpen{JobID: id, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 1})
		c.send(protocol.JobCancel{JobID: id})
	}
	waitFor(t, "cancelled", func() bool {
		n, _ := e.st.CountActiveJobs(context.Background(), mustDeviceID(t, e, tok))
		return n == 0
	})
	c.send(protocol.JobOpen{JobID: jobJ, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 1})
	if er := c.expectError(protocol.CodeRateLimited); er.JobID != jobJ {
		t.Fatalf("error %+v", er)
	}
	if _, err := e.st.GetJob(context.Background(), jobJ); err == nil {
		t.Fatal("rate-limited job was created")
	}
	// The connection stays usable, and known jobs still answer.
	c.send(protocol.JobOpen{JobID: job1, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 1})
	c.expectError(protocol.CodeNotFound) // cancelled
}

// Behind Docker's NAT an unauthenticated LAN host shares the phone's IP
// bucket; a valid token on the upgrade still gets the phone through.
func TestValidTokenPassesTheSharedIPLimit(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	srv := httptest.NewServer(NewHandler(Options{Version: "t", Hub: e.hub, IPLimiter: ratelimit.New(0.001, 1, nil)}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ws"
	dialStatus(t, url) // the attacker empties the bucket
	if got := dialStatus(t, url); got != http.StatusTooManyRequests {
		t.Fatalf("anonymous: %d", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}}})
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err != nil {
		t.Fatalf("with a valid token: %v", err)
	}
	_ = ws.CloseNow()
	_, res, err = websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer nope"}}})
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err == nil {
		t.Fatal("a wrong token passed the limit")
	}
}
