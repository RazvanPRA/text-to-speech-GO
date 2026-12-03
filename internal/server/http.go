// Package server exposes the HTTP API (and, from S6, the WebSocket hub).
package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// Health reports the status of a dependency for /healthz.
type Health interface {
	Name() string
	Check(ctx context.Context) error
}

// Options configures the HTTP handler.
type Options struct {
	Version      string
	Logger       *slog.Logger
	Checks       []Health
	CheckTimeout time.Duration // per /healthz request; default 2s
}

// NewHandler returns the root HTTP handler.
func NewHandler(o Options) http.Handler {
	if o.CheckTimeout <= 0 {
		o.CheckTimeout = 2 * time.Second
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz(o))
	return mux
}

type healthResponse struct {
	Status  string            `json:"status"`
	Version string            `json:"version"`
	Checks  map[string]string `json:"checks"`
	Time    time.Time         `json:"time"`
}

func healthz(o Options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), o.CheckTimeout)
		defer cancel()
		res := healthResponse{Status: "ok", Version: o.Version, Checks: map[string]string{}, Time: time.Now().UTC()}
		code := http.StatusOK
		for _, c := range o.Checks {
			if err := c.Check(ctx); err != nil {
				res.Checks[c.Name()] = err.Error()
				res.Status = "degraded"
				code = http.StatusServiceUnavailable
				continue
			}
			res.Checks[c.Name()] = "ok"
		}
		writeJSON(w, code, res)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
