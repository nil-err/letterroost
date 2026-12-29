package webhook

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrInvalidURL is returned when a webhook target URL is malformed or uses a disallowed scheme.
	ErrInvalidURL = errors.New("invalid webhook url")
	// ErrBlockedURL is returned when a webhook target URL resolves to a blocked SSRF destination.
	ErrBlockedURL = errors.New("webhook target blocked by SSRF policy")
)

// SSRFPolicy governs outbound webhook target restrictions.
// Private/loopback webhook delivery is disabled by default (opt-in via MAILHUB_WEBHOOK_ALLOW_PRIVATE=true),
// while cloud instance metadata endpoints (169.254.169.254, 100.100.100.200, link-local, AWS IPv6 IMDS)
// and non-HTTP schemes are ALWAYS blocked.
type SSRFPolicy struct {
	AllowPrivateNetworks bool
}

// DefaultSSRFPolicy blocks private/loopback networks as well as cloud metadata & link-local addresses.
func DefaultSSRFPolicy() SSRFPolicy {
	return SSRFPolicy{AllowPrivateNetworks: false}
}

var (
	prefixThisNetwork   = netip.MustParsePrefix("0.0.0.0/8")
	prefixLinkLocalV4   = netip.MustParsePrefix("169.254.0.0/16")
	prefixAlibabaIMDSV4 = netip.MustParsePrefix("100.100.100.200/32")
	prefixLinkLocalV6   = netip.MustParsePrefix("fe80::/10")
	prefixAWSIMDSV6     = netip.MustParsePrefix("fd00:ec2::254/128")
	prefixMulticastV4   = netip.MustParsePrefix("224.0.0.0/4")
	prefixMulticastV6   = netip.MustParsePrefix("ff00::/8")
	prefixReservedV4    = netip.MustParsePrefix("240.0.0.0/4")
	prefixLoopbackV4    = netip.MustParsePrefix("127.0.0.0/8")
	prefixPrivate10     = netip.MustParsePrefix("10.0.0.0/8")
	prefixPrivate172    = netip.MustParsePrefix("172.16.0.0/12")
	prefixPrivate192    = netip.MustParsePrefix("192.168.0.0/16")
	prefixCGNAT         = netip.MustParsePrefix("100.64.0.0/10")
	prefixUniqueLocalV6 = netip.MustParsePrefix("fc00::/7")
)

var blockedMetadataHosts = map[string]struct{}{
	"metadata.google.internal":   {},
	"metadata.goog":              {},
	"metadata.azure.com":         {},
	"instance-data":              {},
	"instance-data.ec2.internal": {},
}

// ValidateURL validates a webhook URL's scheme, syntax, hostname, and (if IP literal) IP policy.
func ValidateURL(raw string, policy SSRFPolicy) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: url must not be empty", ErrInvalidURL)
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return nil, fmt.Errorf("%w: url contains forbidden control characters", ErrInvalidURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: scheme %q is not allowed (only http/https)", ErrInvalidURL, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: embedded userinfo is not allowed", ErrInvalidURL)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrInvalidURL)
	}
	if portStr := u.Port(); portStr != "" {
		p, perr := strconv.Atoi(portStr)
		if perr != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("%w: invalid port %q", ErrInvalidURL, portStr)
		}
	}

	lowHost := strings.TrimSuffix(strings.ToLower(host), ".")
	if _, blocked := blockedMetadataHosts[lowHost]; blocked {
		return nil, fmt.Errorf("%w: metadata host %q is forbidden", ErrBlockedURL, host)
	}
	if !policy.AllowPrivateNetworks && (lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost")) {
		return nil, fmt.Errorf("%w: localhost is forbidden when private networks are disabled", ErrBlockedURL)
	}

	if strings.Contains(host, "%") {
		return nil, fmt.Errorf("%w: zone-scoped IPv6 host %q is forbidden", ErrBlockedURL, host)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if err := ValidateIP(ip, policy); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// ValidateIP enforces SSRF restrictions on a resolved IP address.
func ValidateIP(addr netip.Addr, policy SSRFPolicy) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid ip", ErrBlockedURL)
	}
	// Explicitly reject all zone-scoped IPv6 addresses (e.g. fe80::1%eth0): Go's netip.Prefix.Contains
	// returns false whenever an IPv6 address carries a zone identifier, which would bypass prefix checks.
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zone-scoped IPv6 address %q is forbidden", ErrBlockedURL, addr.String())
	}
	ip := addr.Unmap()
	if ip.Zone() != "" {
		return fmt.Errorf("%w: zone-scoped IPv6 address %q is forbidden", ErrBlockedURL, ip.String())
	}

	// Always block unspecified, link-local / cloud IMDS, multicast, and reserved ranges.
	if ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		prefixThisNetwork.Contains(ip) ||
		prefixLinkLocalV4.Contains(ip) ||
		prefixAlibabaIMDSV4.Contains(ip) ||
		prefixLinkLocalV6.Contains(ip) ||
		prefixAWSIMDSV6.Contains(ip) ||
		prefixMulticastV4.Contains(ip) ||
		prefixMulticastV6.Contains(ip) ||
		prefixReservedV4.Contains(ip) {
		return fmt.Errorf("%w: ip %s is in a forbidden link-local/metadata/reserved range", ErrBlockedURL, ip.String())
	}

	if !policy.AllowPrivateNetworks {
		if ip.IsLoopback() ||
			prefixLoopbackV4.Contains(ip) ||
			prefixPrivate10.Contains(ip) ||
			prefixPrivate172.Contains(ip) ||
			prefixPrivate192.Contains(ip) ||
			prefixCGNAT.Contains(ip) ||
			prefixUniqueLocalV6.Contains(ip) {
			return fmt.Errorf("%w: private/loopback ip %s is forbidden by policy", ErrBlockedURL, ip.String())
		}
	}

	return nil
}

// NewSafeHTTPClient builds an http.Client that enforces SSRFPolicy on DNS resolution at dial time
// (preventing DNS-rebinding TOCTOU) and refuses to follow HTTP redirects.
func NewSafeHTTPClient(timeout time.Duration, policy SSRFPolicy) *http.Client {
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	baseDialer := &net.Dialer{
		Timeout:   minDuration(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 nil, // Do not honor untrusted proxy redirects for SSRF-checked targets.
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid dial address %q", ErrBlockedURL, addr)
			}
			lowHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
			if _, blocked := blockedMetadataHosts[lowHost]; blocked {
				return nil, fmt.Errorf("%w: metadata host %q is forbidden", ErrBlockedURL, host)
			}
			if !policy.AllowPrivateNetworks && (lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost")) {
				return nil, fmt.Errorf("%w: localhost is forbidden when private networks are disabled", ErrBlockedURL)
			}

			if strings.Contains(host, "%") {
				return nil, fmt.Errorf("%w: zone-scoped IPv6 host %q is forbidden", ErrBlockedURL, host)
			}

			// IP literal fast path.
			if parsed, perr := netip.ParseAddr(host); perr == nil {
				if verr := ValidateIP(parsed, policy); verr != nil {
					return nil, verr
				}
				return baseDialer.DialContext(ctx, network, net.JoinHostPort(parsed.Unmap().String(), port))
			}

			// Resolve host and validate ALL returned IPs before dialing the first validated IP.
			ips, rerr := net.DefaultResolver.LookupIPAddr(ctx, host)
			if rerr != nil {
				return nil, fmt.Errorf("resolve webhook host %q: %w", host, rerr)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("%w: host %q resolved to no addresses", ErrBlockedURL, host)
			}
			validIPs := make([]string, 0, len(ips))
			for _, ipAddr := range ips {
				if ipAddr.Zone != "" {
					return nil, fmt.Errorf("%w: resolved zone-scoped IPv6 address for %q is forbidden", ErrBlockedURL, host)
				}
				parsed, ok := netip.AddrFromSlice(ipAddr.IP)
				if !ok {
					return nil, fmt.Errorf("%w: invalid resolved ip for %q", ErrBlockedURL, host)
				}
				if verr := ValidateIP(parsed.WithZone(ipAddr.Zone), policy); verr != nil {
					return nil, verr
				}
				validIPs = append(validIPs, parsed.Unmap().String())
			}

			var lastErr error
			for _, targetIP := range validIPs {
				conn, derr := baseDialer.DialContext(ctx, network, net.JoinHostPort(targetIP, port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			return nil, lastErr
		},
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			// Strictly forbid following redirects to prevent redirect-based SSRF to internal/metadata URLs.
			return http.ErrUseLastResponse
		},
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
