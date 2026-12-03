package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type check struct {
	name string
	err  error
}

func (c check) Name() string { return c.name }
func (c check) Check() error { return c.err }

func get(t *testing.T, h http.Handler) (int, healthResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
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
