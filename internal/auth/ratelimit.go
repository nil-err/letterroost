package auth

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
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

// ParseTrustedProxies parses a comma-separated list of IP addresses or CIDR prefixes
// authorized to supply X-Forwarded-* proxy headers in addition to loopback peers.
func ParseTrustedProxies(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		if strings.Contains(token, "/") {
			p, err := netip.ParsePrefix(token)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", token, err)
			}
			if p.Addr().Zone() != "" {
				return nil, fmt.Errorf("zone-scoped trusted proxy CIDR %q is not allowed", token)
			}
			out = append(out, p.Masked())
			continue
		}
		addr, err := netip.ParseAddr(token)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy IP %q: %w", token, err)
		}
		if addr.Zone() != "" {
			return nil, fmt.Errorf("zone-scoped trusted proxy IP %q is not allowed", token)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// IsTrustedProxy reports whether r.RemoteAddr is a loopback peer or matches one of the
// explicitly configured trusted proxy CIDRs.
func IsTrustedProxy(r *http.Request, trusted ...netip.Prefix) bool {
	if r == nil {
		return false
	}
	host := remoteAddrHost(r.RemoteAddr)
	if host == "" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return true
	}
	for _, prefix := range trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// TrustedForwardedHost returns the first X-Forwarded-Host value only when r arrived from a trusted proxy.
func TrustedForwardedHost(r *http.Request, trusted ...netip.Prefix) string {
	if !IsTrustedProxy(r, trusted...) {
		return ""
	}
	xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if xfh == "" {
		return ""
	}
	return strings.TrimSpace(strings.Split(xfh, ",")[0])
}

func remoteAddrHost(remoteAddr string) string {
	raw := strings.TrimSpace(remoteAddr)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return strings.TrimSpace(host)
	}
	return strings.Trim(raw, "[]")
}

// ClientIP extracts the caller IP, trusting X-Forwarded-For / X-Real-IP only when
// the immediate TCP peer is a loopback reverse proxy.
func ClientIP(r *http.Request) string {
	return ClientIPFrom(r)
}

// ClientIPFrom extracts the caller IP, trusting X-Forwarded-For / X-Real-IP only when
// the immediate TCP peer is a loopback address or explicitly listed in trusted.
func ClientIPFrom(r *http.Request, trusted ...netip.Prefix) string {
	host := remoteAddrHost(r.RemoteAddr)
	if IsTrustedProxy(r, trusted...) {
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
