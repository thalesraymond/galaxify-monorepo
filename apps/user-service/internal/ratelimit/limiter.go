// Package ratelimit provides bounded in-process IP token-bucket rate limiting.
package ratelimit

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

const defaultMaxEntries = 10_000

type bucket struct {
	tokens   float64
	lastSeen time.Time
}

// IPLimiter is a bounded in-memory token-bucket rate limiter keyed by client IP.
type IPLimiter struct {
	mu           sync.Mutex
	ratePerSec   float64
	burst        float64
	maxEntries   int
	buckets      map[string]*bucket
	now          func() time.Time
}

// NewIPLimiter constructs a token-bucket limiter allowing ratePerMinute requests
// per minute with the given burst size, capped at maxEntries tracked IPs.
func NewIPLimiter(ratePerMinute float64, burst, maxEntries int) *IPLimiter {
	if maxEntries <= 0 {
		maxEntries = defaultMaxEntries
	}
	if burst < 1 {
		burst = 1
	}
	return &IPLimiter{
		ratePerSec: ratePerMinute / 60.0,
		burst:      float64(burst),
		maxEntries: maxEntries,
		buckets:    make(map[string]*bucket),
		now:        time.Now,
	}
}

// Allow consumes one token for ip if available. When denied, retryAfter returns
// the number of seconds until at least one token is available (>= 1).
func (l *IPLimiter) Allow(ip string) (allowed bool, retryAfter int) {
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	b, exists := l.buckets[ip]
	if !exists {
		if len(l.buckets) >= l.maxEntries {
			l.evictStaleLocked(now)
		}
		b = &bucket{
			tokens:   l.burst,
			lastSeen: now,
		}
		l.buckets[ip] = b
	} else {
		elapsed := now.Sub(b.lastSeen).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(l.burst, b.tokens+elapsed*l.ratePerSec)
		}
		b.lastSeen = now
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}

	needed := 1.0 - b.tokens
	secs := int(math.Ceil(needed / l.ratePerSec))
	if secs < 1 {
		secs = 1
	}
	return false, secs
}

func (l *IPLimiter) evictStaleLocked(now time.Time) {
	// First pass: remove buckets that have refilled to full capacity (idle).
	for k, b := range l.buckets {
		elapsed := now.Sub(b.lastSeen).Seconds()
		if b.tokens+elapsed*l.ratePerSec >= l.burst {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) < l.maxEntries {
		return
	}
	// Fallback: evict the oldest seen entry to keep map size strictly bounded.
	var oldestKey string
	var oldestTime time.Time
	first := true
	for k, b := range l.buckets {
		if first || b.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = b.lastSeen
			first = false
		}
	}
	if !first {
		delete(l.buckets, oldestKey)
	}
}

// Middleware enforces the IP rate limit before delegating to next.
func (l *IPLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if l == nil {
			next.ServeHTTP(w, r)
			return
		}
		ip := clientIP(r)
		if ok, retryAfter := l.Allow(ip); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			sharedhttp.WriteError(w, http.StatusTooManyRequests, "USER_RATE_LIMITED", "Too many requests")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Wrap is a convenience adapter for http.HandlerFunc routes.
func (l *IPLimiter) Wrap(next http.HandlerFunc) http.Handler {
	return l.Middleware(next)
}

func clientIP(r *http.Request) string {
	addr := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
		return host
	}
	if addr != "" {
		return addr
	}
	return "unknown"
}
