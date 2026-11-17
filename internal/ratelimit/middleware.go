package ratelimit

import (
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"

	"github.com/cakash691/url-shortener/internal/httpx"
)

// Middleware returns HTTP middleware that rate-limits each client with l.
// Every checked response carries X-RateLimit-Limit and X-RateLimit-Remaining;
// a denied request gets 429 Too Many Requests with a Retry-After header.
//
// If l fails, for example because Redis is down, the request is let through.
// The limiter protects the service, but its outage shouldn't become the
// service's outage. That's "failing open"; a login endpoint, where letting
// floods through is worse than refusing everyone, might fail closed instead.
func Middleware(l Limiter, log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			res, err := l.Allow(r.Context(), ClientKey(r))
			if err != nil {
				log.Debug("rate limiter unavailable; allowing request", "err", err)
				next.ServeHTTP(w, r)
				return
			}

			h := w.Header()
			h.Set("X-RateLimit-Limit", strconv.Itoa(res.Limit))
			h.Set("X-RateLimit-Remaining", strconv.Itoa(res.Remaining))
			if !res.Allowed {
				secs := max(1, int(math.Ceil(res.RetryAfter.Seconds())))
				h.Set("Retry-After", strconv.Itoa(secs))
				httpx.WriteError(w, http.StatusTooManyRequests, "rate_limited",
					fmt.Sprintf("too many requests; try again in %s", pluralSeconds(secs)))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ClientKey identifies the client behind r for rate limiting: its IP address,
// or for IPv6 its /64 network, because one IPv6 user typically controls a
// whole /64 and could otherwise use a fresh address for every request.
//
// It uses the connection's address and ignores headers like X-Forwarded-For,
// which any client can set to dodge its limit. Behind a load balancer you
// would read that header, but only the part written by your own proxy.
func ClientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap() // an IPv4 client on an IPv6 socket shows up as ::ffff:a.b.c.d
	if addr.Is6() {
		if p, err := addr.WithZone("").Prefix(64); err == nil {
			return p.String()
		}
	}
	return addr.String()
}

func pluralSeconds(n int) string {
	if n == 1 {
		return "1 second"
	}
	return strconv.Itoa(n) + " seconds"
}
