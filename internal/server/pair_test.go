package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/ratelimit"
)

type pairEnv struct {
	*hubEnv
	h   http.Handler
	now time.Time
}

func newPairEnv(t *testing.T, limiter *ratelimit.Limiter) *pairEnv {
	t.Helper()
	e := &pairEnv{hubEnv: newHubEnv(t), now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	e.h = NewHandler(Options{Version: "t", API: &APIOptions{
		Store: e.st, Engines: e.reg, Limits: config.Default().Limits, PeakDB: -1, SynthTimeout: 5 * time.Second,
		Version: "test", PairLimiter: limiter, Now: func() time.Time { return e.now },
	}})
	return e
}

func (e *pairEnv) startPairing(t *testing.T, code string) string {
	t.Helper()
	id, err := e.st.CreatePairing(context.Background(), auth.HashCode(code), e.now.Add(auth.PairTTL))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *pairEnv) pair(code, name string) (int, string, protocol.PairResponse) {
	body, _ := json.Marshal(protocol.PairRequest{Code: code, Name: name})
	rec := call(e.h, "POST", "/v1/pair", "", string(body))
	var res protocol.PairResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	var ae apiError
	_ = json.Unmarshal(rec.Body.Bytes(), &ae)
	return rec.Code, ae.Error, res
}

func TestPairThenTokenWorks(t *testing.T) {
	e := newPairEnv(t, nil)
	e.startPairing(t, "042137")
	code, errCode, res := e.pair("042137", "Pixel 7")
	if code != http.StatusOK || res.Token == "" || res.DeviceID == "" || res.Server != "abook-voice/test" || res.Protocol != 1 {
		t.Fatalf("pair: %d %s %+v", code, errCode, res)
	}
	// The token works for HTTP and for hello.
	if rec := call(e.h, "GET", "/v1/models", res.Token, ""); rec.Code != http.StatusOK {
		t.Fatalf("models with paired token: %d", rec.Code)
	}
	if _, w := e.connect(t, res.Token); w.Protocol != 1 {
		t.Fatalf("welcome %+v", w)
	}
	d, err := e.st.DeviceByID(context.Background(), res.DeviceID)
	if err != nil || d.Name != "Pixel 7" {
		t.Fatalf("device %+v %v", d, err)
	}
	// A code works once.
	if code, errCode, _ := e.pair("042137", "Other"); code != http.StatusUnauthorized || errCode != protocol.CodeInvalidCode {
		t.Fatalf("reuse: %d %s", code, errCode)
	}
	// The code never reaches the log.
	if strings.Contains(e.logs.String(), "042137") || strings.Contains(e.logs.String(), res.Token) {
		t.Fatal("pairing secret in the log")
	}
}

func TestPairRefusals(t *testing.T) {
	e := newPairEnv(t, nil)
	e.startPairing(t, "042137")
	for _, tc := range []struct {
		code, name string
		status     int
		err        string
	}{
		{"042137", "", http.StatusBadRequest, protocol.CodeBadMessage},
		{"042137", strings.Repeat("x", 101), http.StatusBadRequest, protocol.CodeBadMessage},
		{"42137", "Pixel", http.StatusUnauthorized, protocol.CodeInvalidCode},
	} {
		if code, errCode, _ := e.pair(tc.code, tc.name); code != tc.status || errCode != tc.err {
			t.Errorf("%q/%q: %d %s", tc.code, tc.name, code, errCode)
		}
	}
	if rec := call(e.h, "POST", "/v1/pair", "", "{"); rec.Code != http.StatusBadRequest || apiErr(t, rec) != protocol.CodeBadMessage {
		t.Fatalf("bad json: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(e.h, "POST", "/v1/pair", "", `{"code":"`+strings.Repeat("1", 2000)+`"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("big body: %d", rec.Code)
	}
	// None of the above burned the code.
	if code, _, _ := e.pair("042137", "Pixel"); code != http.StatusOK {
		t.Fatalf("right code after refusals: %d", code)
	}
}

func TestPairBurnsAfterFiveWrongCodes(t *testing.T) {
	e := newPairEnv(t, nil)
	e.startPairing(t, "042137")
	for i := range auth.PairMaxFailures {
		if code, errCode, _ := e.pair("999999", "Pixel"); code != http.StatusUnauthorized || errCode != protocol.CodeInvalidCode {
			t.Fatalf("wrong code %d: %d %s", i, code, errCode)
		}
	}
	if code, _, _ := e.pair("042137", "Pixel"); code != http.StatusUnauthorized {
		t.Fatalf("right code after the burn: %d", code)
	}
	// A new pairing works again.
	e.startPairing(t, "111111")
	if code, _, _ := e.pair("111111", "Pixel"); code != http.StatusOK {
		t.Fatalf("new pairing: %d", code)
	}
}

func TestPairCodeExpires(t *testing.T) {
	e := newPairEnv(t, nil)
	e.startPairing(t, "042137")
	e.now = e.now.Add(auth.PairTTL)
	if code, errCode, _ := e.pair("042137", "Pixel"); code != http.StatusUnauthorized || errCode != protocol.CodeInvalidCode {
		t.Fatalf("expired: %d %s", code, errCode)
	}
}

func TestPairIsRateLimited(t *testing.T) {
	e := newPairEnv(t, ratelimit.New(5.0/60, 2, nil))
	for range 2 {
		if code, _, _ := e.pair("999999", "Pixel"); code != http.StatusUnauthorized {
			t.Fatalf("within the burst: %d", code)
		}
	}
	rec := call(e.h, "POST", "/v1/pair", "", `{"code":"999999","name":"Pixel"}`)
	if rec.Code != http.StatusTooManyRequests || apiErr(t, rec) != protocol.CodeRateLimited || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("over the burst: %d %s %q", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
}

func TestPairWithoutDatabase(t *testing.T) {
	h := NewHandler(Options{Version: "t"})
	rec := call(h, "POST", "/v1/pair", "", `{"code":"123456","name":"x"}`)
	if rec.Code != http.StatusServiceUnavailable || apiErr(t, rec) != "no_database" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}
