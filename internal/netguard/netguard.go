// Package netguard is the server's first line at the network edge: it
// refuses clients outside private address ranges and rate-limits each
// client IP. Behind Docker Desktop's NAT every client may share one source
// address, so the device token stays the real guard; this is defence in depth.
package netguard

import (
	"encoding/json"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/RazvanPRA/text-to-speech-GO/internal/ratelimit"
)

// Error codes in {"error": code} bodies (docs/protocol.md, HTTP).
const (
	CodeForbidden   = "forbidden"
	CodeRateLimited = "rate_limited"
)

var ula = netip.MustParsePrefix("fc00::/7") // IPv6 unique local; netip's IsPrivate covers it, kept explicit for readers

// Allowed reports whether a client address belongs on a home LAN:
// loopback, RFC 1918, IPv6 unique local, or link-local.
func Allowed(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || ula.Contains(a) || a.IsLinkLocalUnicast()
}

// ClientAddr is the TCP peer of r. X-Forwarded-For and similar headers are
// ignored on purpose: nothing trusted sits in front of the server.
func ClientAddr(r *http.Request) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err == nil {
		return ap.Addr().Unmap(), true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(host)
	return a.Unmap(), err == nil
}

// Options configures Middleware.
type Options struct {
	AllowPublic bool               // skip the private-address check
	Limiter     *ratelimit.Limiter // nil: no rate limit
	// Limited reports whether a path is rate-limited; nil limits every path.
	Limited func(path string) bool
	// Trusted, if set, is asked only when a client's bucket is empty: a
	// request it accepts (one carrying a valid device token) passes anyway.
	// Behind Docker's NAT every client shares one bucket, so without this an
	// unauthenticated LAN host could starve the paired phone.
	Trusted func(r *http.Request) bool
	Log     *slog.Logger
}

// Middleware refuses non-private clients with 403 and, on limited paths,
// clients over their rate with 429 and Retry-After. A WebSocket upgrade is
// refused the same way, before the upgrade.
func Middleware(next http.Handler, o Options) http.Handler {
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, ok := ClientAddr(r)
		if !ok || (!o.AllowPublic && !Allowed(addr)) {
			log.Debug("refused non-private client", "remote", r.RemoteAddr, "path", r.URL.Path) // Debug: unthrottled
			fail(w, http.StatusForbidden, CodeForbidden)
			return
		}
		if o.Limiter != nil && (o.Limited == nil || o.Limited(r.URL.Path)) {
			if ok, wait := o.Limiter.Allow(Key(addr)); !ok && (o.Trusted == nil || !o.Trusted(r)) {
				secs := int(math.Ceil(wait.Seconds()))
				w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
				log.Debug("rate limited", "remote", addr.String(), "path", r.URL.Path)
				fail(w, http.StatusTooManyRequests, CodeRateLimited)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Key is the rate-limit key of an address: the address itself for IPv4,
// its /64 for IPv6, where one host can pick any address in its prefix.
func Key(a netip.Addr) string {
	if a.Is6() {
		return netip.PrefixFrom(a.WithZone(""), 64).Masked().String()
	}
	return a.String()
}

// UnderV1 limits /v1/ paths only (not /healthz).
func UnderV1(path string) bool { return strings.HasPrefix(path, "/v1/") }

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
