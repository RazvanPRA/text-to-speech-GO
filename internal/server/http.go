// Package server exposes the HTTP API and the WebSocket hub (/v1/ws).
// docs/protocol.md is the contract.
package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/netguard"
	"github.com/RazvanPRA/text-to-speech-GO/internal/ratelimit"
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
	Hub          *Hub          // nil without a database: /v1/ws answers 503
	API          *APIOptions   // nil without a database: the other /v1 routes answer 503
	// AllowPublicClients turns off the private-address check (netguard).
	AllowPublicClients bool
	// IPLimiter rate-limits /v1 requests and /v1/ws upgrades per client IP;
	// nil disables it.
	IPLimiter *ratelimit.Limiter
}

// NewHandler returns the root HTTP handler.
func NewHandler(o Options) http.Handler {
	if o.CheckTimeout <= 0 {
		o.CheckTimeout = 2 * time.Second
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthz(o))
	if o.Hub != nil {
		mux.Handle("GET /v1/ws", o.Hub)
	} else {
		mux.HandleFunc("GET /v1/ws", func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusServiceUnavailable, "no_database")
		})
	}
	registerAPI(mux, o.API)
	var trusted func(*http.Request) bool
	switch {
	case o.API != nil:
		trusted = func(r *http.Request) bool { return bearerValid(o.API.Store, r) }
	case o.Hub != nil:
		trusted = func(r *http.Request) bool { return bearerValid(o.Hub.o.Store, r) }
	}
	return netguard.Middleware(mux, netguard.Options{
		AllowPublic: o.AllowPublicClients,
		Limiter:     o.IPLimiter,
		Limited:     netguard.UnderV1,
		Trusted:     trusted,
		Log:         o.Logger,
	})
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
				// The detail (hosts, user names) goes to the log only:
				// /healthz needs no token.
				if o.Logger != nil {
					o.Logger.Warn("health check failed", "check", c.Name(), "err", err)
				}
				res.Checks[c.Name()] = "error"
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
