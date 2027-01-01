// Package web holds the response format and the network-level middleware.
package web

import (
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/CathalByrneGit/corncrake-sdk/tenant"
)

type envelope struct {
	Status   int            `json:"status"`
	Data     any            `json:"data,omitempty"`
	Count    *int           `json:"count,omitempty"`
	Errors   []tenant.Issue `json:"errors,omitempty"`
	Warnings []tenant.Issue `json:"warnings,omitempty"`
}

func write(w http.ResponseWriter, e envelope) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(e.Status)
	if err := json.NewEncoder(w).Encode(e); err != nil {
		slog.Warn("response not sent", "err", err)
	}
}

// Data writes a successful response.
func Data(w http.ResponseWriter, status int, data any) {
	write(w, envelope{Status: status, Data: data})
}

// List writes a successful response with a count.
func List(w http.ResponseWriter, data any, count int) {
	write(w, envelope{Status: http.StatusOK, Data: data, Count: &count})
}

// Errors writes a refusal.
func Errors(w http.ResponseWriter, status int, errs, warnings []tenant.Issue) {
	write(w, envelope{Status: status, Errors: errs, Warnings: warnings})
}

// Error writes a refusal with one reason.
func Error(w http.ResponseWriter, status int, code, message string) {
	Errors(w, status, []tenant.Issue{{Code: code, Message: message}}, nil)
}

// Unavailable reports a database failure as what it is. It is never turned into
// "not found" or an empty list, which would read as "no return was filed".
func Unavailable(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("store unavailable", "err", err, "path", r.URL.Path)
	w.Header().Set("Retry-After", "30")
	Error(w, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "The service cannot reach its records at the moment. Nothing was changed. Try again shortly.")
}

// Proxies are the load balancers whose forwarding headers can be believed.
type Proxies []netip.Prefix

// ParseProxies reads a comma-separated list of addresses or CIDR ranges.
func ParseProxies(s string) (Proxies, error) {
	var out Proxies
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		if a, err := netip.ParseAddr(f); err == nil {
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, err
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func (p Proxies) trusts(a netip.Addr) bool {
	for _, x := range p {
		if x.Contains(a.Unmap()) {
			return true
		}
	}
	return false
}

// Client works out who is really calling. Forwarding headers count only when the
// connection itself comes from a trusted proxy; anyone else could invent them.
func (p Proxies) Client(r *http.Request) (ip string, https bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !p.trusts(peer) {
		return host, r.TLS != nil
	}
	https = r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	ip = host
	// Read from the right: each proxy appends, so the left is what the caller wrote.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		ip = a.Unmap().String()
		if !p.trusts(a) {
			break
		}
	}
	return ip, https
}

// RequireHTTPS refuses requests that did not arrive over HTTPS.
func RequireHTTPS(p Proxies) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, https := p.Client(r); !https {
				Error(w, http.StatusBadRequest, "HTTPS_REQUIRED", "This API requires HTTPS.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimit allows each client address a burst, refilled at perSecond.
func RateLimit(p Proxies, perSecond, burst float64) func(http.Handler) http.Handler {
	type bucket struct {
		tokens float64
		seen   time.Time
	}
	var mu sync.Mutex
	buckets := map[string]*bucket{}
	swept := time.Now()
	allow := func(ip string) bool {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		full := time.Duration(burst / perSecond * float64(time.Second))
		if now.Sub(swept) > time.Minute {
			for k, b := range buckets {
				if now.Sub(b.seen) > full { // refilled, so the same as new
					delete(buckets, k)
				}
			}
			swept = now
		}
		b := buckets[ip]
		if b == nil {
			b = &bucket{tokens: burst, seen: now}
			buckets[ip] = b
		}
		b.tokens = min(burst, b.tokens+now.Sub(b.seen).Seconds()*perSecond)
		b.seen = now
		if b.tokens < 1 {
			return false
		}
		b.tokens--
		return true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ip, _ := p.Client(r); !allow(ip) {
				w.Header().Set("Retry-After", "1")
				Error(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many requests. Slow down and try again.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
