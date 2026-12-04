package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
)

type check struct {
	name string
	err  error
	hang bool
}

func (c check) Name() string { return c.name }
func (c check) Check(ctx context.Context) error {
	if c.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return c.err
}

// lanRequest is a request from a LAN client: httptest's default peer
// (192.0.2.1) is a public address, which netguard refuses.
func lanRequest(method, path string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, path, body)
	req.RemoteAddr = "192.168.1.50:40000"
	return req
}

func get(t *testing.T, h http.Handler) (int, healthResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, lanRequest(http.MethodGet, "/healthz", nil))
	var res healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return rec.Code, res
}

func TestHealthzOK(t *testing.T) {
	code, res := get(t, NewHandler(Options{Version: "t", Checks: []Health{check{name: "engine"}}}))
	if code != http.StatusOK || res.Status != "ok" || res.Checks["engine"] != "ok" {
		t.Fatalf("got %d %+v", code, res)
	}
}

func TestHealthzDegraded(t *testing.T) {
	code, res := get(t, NewHandler(Options{Checks: []Health{check{name: "db", err: errors.New("down")}}}))
	if code != http.StatusServiceUnavailable || res.Status != "degraded" || res.Checks["db"] != "down" {
		t.Fatalf("got %d %+v", code, res)
	}
}

func TestHealthzHangingCheckTimesOut(t *testing.T) {
	start := time.Now()
	code, _ := get(t, NewHandler(Options{CheckTimeout: 50 * time.Millisecond, Checks: []Health{check{name: "db", hang: true}}}))
	if code != http.StatusServiceUnavailable || time.Since(start) > time.Second {
		t.Fatalf("code %d after %s", code, time.Since(start))
	}
}

// ---- /v1 API ----

func newAPI(t *testing.T) (*hubEnv, http.Handler, string) {
	t.Helper()
	e := newHubEnv(t, failText)
	_, tok := e.device(t, "phone")
	h := NewHandler(Options{Version: "t", API: &APIOptions{
		Store: e.st, Engines: e.reg, Limits: config.Default().Limits, PeakDB: -1, SynthTimeout: 5 * time.Second,
	}})
	return e, h, tok
}

func call(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := lanRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func apiErr(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var e apiError
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return e.Error
}

func TestAPIRequiresToken(t *testing.T) {
	_, h, _ := newAPI(t)
	for _, route := range [][2]string{{"GET", "/v1/models"}, {"POST", "/v1/synthesize"}, {"GET", "/v1/jobs"}} {
		for _, tok := range []string{"", "wrong"} {
			rec := call(h, route[0], route[1], tok, "{}")
			if rec.Code != http.StatusUnauthorized || apiErr(t, rec) != "unauthorized" || rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("%s %s token %q: %d %s", route[0], route[1], tok, rec.Code, rec.Body.String())
			}
		}
	}
	rec := call(h, "GET", "/healthz", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz needs no token: %d", rec.Code)
	}
}

func TestAPIWithoutDatabase(t *testing.T) {
	h := NewHandler(Options{Version: "t"})
	rec := call(h, "GET", "/v1/models", "x", "")
	if rec.Code != http.StatusServiceUnavailable || apiErr(t, rec) != "no_database" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestAPIModels(t *testing.T) {
	_, h, tok := newAPI(t)
	rec := call(h, "GET", "/v1/models", tok, "")
	var res struct{ Models []protocol.Model }
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != 200 {
		t.Fatalf("%d %v", rec.Code, err)
	}
	if len(res.Models) != 1 || res.Models[0].ID != "fake-model" || res.Models[0].App != "fake" {
		t.Fatalf("%+v", res.Models)
	}
}

func TestAPISynthesize(t *testing.T) {
	_, h, tok := newAPI(t)
	rec := call(h, "POST", "/v1/synthesize", tok, `{"model":"fake","voice":"fake-b","text":"Hello there.","lang":"en-US"}`)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/wav" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	samples, rate, err := audio.ReadWAV(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || rate != 24000 || len(samples) == 0 {
		t.Fatalf("wav: %d samples at %d: %v", len(samples), rate, err)
	}
	secret := "secret sentence"
	cases := []struct {
		body, code string
		status     int
	}{
		{`{"model":"fake","text":""}`, "invalid_text", 400},
		{`{"model":"fake","text":"` + strings.Repeat("a", 401) + `"}`, "invalid_text", 400},
		{`{"model":"fake","text":"` + secret + `\u0000"}`, "invalid_text", 400},
		{`{"model":"xtts","text":"` + secret + `"}`, "unknown_model", 404},
		{`{"model":"fake","voice":"zz","text":"` + secret + `"}`, "unknown_voice", 404},
		{`{"model":"fake","text":"FAIL ` + secret + `"}`, "empty_text", 400},
		{`{not json ` + secret, "bad_message", 400},
		{`{"model":"fake","text":"` + strings.Repeat("a", 70<<10) + `"}`, "too_large", 413},
	}
	for _, c := range cases {
		rec := call(h, "POST", "/v1/synthesize", tok, c.body)
		if rec.Code != c.status || apiErr(t, rec) != c.code {
			t.Errorf("%.40s: %d %s, want %d %s", c.body, rec.Code, rec.Body.String(), c.status, c.code)
		}
		if strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("response echoes the text: %s", rec.Body.String())
		}
	}
}

func TestAPIJobs(t *testing.T) {
	e, h, tok := newAPI(t)
	c, _ := e.connect(t, tok)
	c.submit("job-1", []string{"one."}, []string{"FAIL two."})
	c.expectAccepted("job-1", 2)
	c.mustChapter(nil)
	c.mustChapter(nil)
	rec := call(h, "GET", "/v1/jobs", tok, "")
	var res struct{ Jobs []jobSummary }
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != 200 {
		t.Fatalf("%d %v", rec.Code, err)
	}
	if len(res.Jobs) != 1 {
		t.Fatalf("%+v", res.Jobs)
	}
	j := res.Jobs[0]
	if j.JobID != "job-1" || j.Status != "done" || j.Total != 2 || j.Done != 1 || j.Chapters["ready"] != 1 || j.Chapters["failed"] != 1 {
		t.Fatalf("%+v", j)
	}
	// Another device sees nothing.
	_, other := e.device(t, "other")
	rec = call(h, "GET", "/v1/jobs", other, "")
	if !strings.Contains(rec.Body.String(), `"jobs":[]`) {
		t.Fatalf("other device: %s", rec.Body.String())
	}
}
