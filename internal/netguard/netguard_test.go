package netguard

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/ratelimit"
)

func TestAllowed(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1":          true,
		"::1":                true,
		"10.1.2.3":           true,
		"172.16.0.1":         true,
		"172.31.255.255":     true,
		"192.168.1.10":       true,
		"169.254.10.1":       true,
		"fd12:3456::1":       true,
		"fe80::1":            true,
		"::ffff:192.168.1.2": true,
		"172.32.0.1":         false,
		"8.8.8.8":            false,
		"100.64.0.1":         false, // CGNAT is not a home LAN
		"2001:4860::8888":    false,
		"::ffff:8.8.8.8":     false,
		"0.0.0.0":            false,
		"224.0.0.1":          false,
	}
	for s, want := range cases {
		if got := Allowed(netip.MustParseAddr(s)); got != want {
			t.Errorf("%s: got %v, want %v", s, got, want)
		}
	}
}

func serve(h http.Handler, remote, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = remote
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

func TestMiddlewareRefusesPublicClients(t *testing.T) {
	h := Middleware(okHandler, Options{})
	if w := serve(h, "203.0.113.7:5555", "/v1/models"); w.Code != http.StatusForbidden || w.Body.String() != "{\"error\":\"forbidden\"}\n" {
		t.Fatalf("public: %d %q", w.Code, w.Body.String())
	}
	if w := serve(h, "203.0.113.7:5555", "/healthz"); w.Code != http.StatusForbidden {
		t.Fatalf("public healthz: %d", w.Code)
	}
	if w := serve(h, "garbage", "/v1/models"); w.Code != http.StatusForbidden {
		t.Fatalf("unparsable remote: %d", w.Code)
	}
	for _, remote := range []string{"192.168.1.5:40000", "[fe80::1%eth0]:40000", "[::1]:1"} {
		if w := serve(h, remote, "/v1/models"); w.Code != http.StatusNoContent {
			t.Fatalf("%s: %d", remote, w.Code)
		}
	}
	open := Middleware(okHandler, Options{AllowPublic: true})
	if w := serve(open, "203.0.113.7:5555", "/v1/models"); w.Code != http.StatusNoContent {
		t.Fatalf("allowPublic: %d", w.Code)
	}
}

func TestMiddlewareRateLimitsPerIP(t *testing.T) {
	now := time.Unix(1000, 0)
	h := Middleware(okHandler, Options{
		Limiter: ratelimit.New(1, 2, func() time.Time { return now }),
		Limited: UnderV1,
	})
	for range 2 {
		if w := serve(h, "192.168.1.5:1", "/v1/ws"); w.Code != http.StatusNoContent {
			t.Fatalf("within burst: %d", w.Code)
		}
	}
	w := serve(h, "192.168.1.5:2", "/v1/ws") // another port, same IP
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" || w.Body.String() != "{\"error\":\"rate_limited\"}\n" {
		t.Fatalf("over burst: %d %q %q", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if w := serve(h, "192.168.1.6:1", "/v1/ws"); w.Code != http.StatusNoContent {
		t.Fatalf("other IP: %d", w.Code)
	}
	if w := serve(h, "192.168.1.5:1", "/healthz"); w.Code != http.StatusNoContent {
		t.Fatalf("healthz is not limited: %d", w.Code)
	}
}

func TestKeyGroupsIPv6By64(t *testing.T) {
	a := Key(netip.MustParseAddr("fd12:3456:789a:1::1"))
	b := Key(netip.MustParseAddr("fd12:3456:789a:1:ffff::2"))
	c := Key(netip.MustParseAddr("fd12:3456:789a:2::1"))
	z := Key(netip.MustParseAddr("fe80::1%eth0"))
	if a != b || a == c || z != "fe80::/64" {
		t.Fatalf("keys %q %q %q %q", a, b, c, z)
	}
	if Key(netip.MustParseAddr("192.168.1.5")) != "192.168.1.5" {
		t.Fatal("IPv4 key")
	}
}

func TestTrustedPassesAnEmptyBucket(t *testing.T) {
	now := time.Unix(1000, 0)
	asked := 0
	h := Middleware(okHandler, Options{
		Limiter: ratelimit.New(1, 1, func() time.Time { return now }),
		Trusted: func(r *http.Request) bool { asked++; return r.Header.Get("Authorization") == "Bearer good" },
	})
	if w := serve(h, "192.168.1.5:1", "/v1/ws"); w.Code != http.StatusNoContent || asked != 0 {
		t.Fatalf("first: %d, trusted asked %d times", w.Code, asked)
	}
	if w := serve(h, "192.168.1.5:1", "/v1/ws"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("untrusted over the burst: %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/ws", nil)
	r.RemoteAddr = "192.168.1.5:1"
	r.Header.Set("Authorization", "Bearer good")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("trusted over the burst: %d", w.Code)
	}
}
