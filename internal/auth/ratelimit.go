package auth

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMaxLoginFailures = 5
	DefaultLoginWindow      = 5 * time.Minute
)

// LoginLimiter implements a thread-safe sliding-window rate limiter for failed login attempts.
type LoginLimiter struct {
	mu          sync.Mutex
	maxFailures int
	window      time.Duration
	now         func() time.Time
	attempts    map[string][]time.Time
}

// NewLoginLimiter creates a sliding-window login failure limiter.
func NewLoginLimiter(maxFailures int, window time.Duration, clock func() time.Time) *LoginLimiter {
	if maxFailures <= 0 {
		maxFailures = DefaultMaxLoginFailures
	}
	if window <= 0 {
		window = DefaultLoginWindow
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &LoginLimiter{
		maxFailures: maxFailures,
		window:      window,
		now:         clock,
		attempts:    make(map[string][]time.Time),
	}
}

// Allow reports whether key is currently permitted to attempt login.
// If blocked, retryAfter indicates how long until the oldest failure leaves the window.
func (l *LoginLimiter) Allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now().UTC()
	cutoff := now.Add(-l.window)
	l.pruneKeyLocked(key, cutoff)

	ts := l.attempts[key]
	if len(ts) < l.maxFailures {
		return true, 0
	}
	retryAfter := ts[0].Add(l.window).Sub(now)
	if retryAfter < 0 {
		retryAfter = 0
	}
	return false, retryAfter
}

// RecordFailure records a failed login attempt for key.
func (l *LoginLimiter) RecordFailure(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now().UTC()
	cutoff := now.Add(-l.window)
	l.pruneKeyLocked(key, cutoff)
	l.attempts[key] = append(l.attempts[key], now)

	// Periodic map bound maintenance to avoid unbounded memory growth under spray attacks.
	if len(l.attempts) > 1024 {
		for k := range l.attempts {
			l.pruneKeyLocked(k, cutoff)
		}
	}
}

// Reset clears failure history for key after a successful login.
func (l *LoginLimiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

func (l *LoginLimiter) pruneKeyLocked(key string, cutoff time.Time) {
	ts := l.attempts[key]
	if len(ts) == 0 {
		return
	}
	keep := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.attempts, key)
	} else {
		l.attempts[key] = keep
	}
}

// ClientIP extracts the caller IP, trusting X-Forwarded-For / X-Real-IP only when
// the immediate TCP peer is a loopback or private reverse proxy (e.g. local Caddy).
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	if host == "" {
		return "unknown"
	}
	return host
}
