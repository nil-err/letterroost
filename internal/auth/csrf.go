package auth

import (
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// CSRFMiddleware protects state-changing endpoints against Cross-Site Request Forgery
// using Origin/Referer exact-origin verification and Fetch Metadata / Content-Type checks.
func CSRFMiddleware(allowedBaseURLs ...string) func(http.Handler) http.Handler {
	extraOrigins := make(map[string]struct{}, len(allowedBaseURLs))
	for _, raw := range allowedBaseURLs {
		if origin := normalizeOrigin(raw); origin != "" {
			extraOrigins[origin] = struct{}{}
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				next.ServeHTTP(w, r)
				return
			}

			if !CheckCSRF(r, extraOrigins) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"csrf validation failed"}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// CheckCSRF evaluates Origin, Referer, Sec-Fetch-Site, and Content-Type for a write request.
func CheckCSRF(r *http.Request, extraOrigins map[string]struct{}) bool {
	allowed := requestAllowedOrigins(r, extraOrigins)

	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		norm := normalizeOrigin(origin)
		if norm == "" {
			return false
		}
		_, ok := allowed[norm]
		return ok
	}

	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		norm := normalizeOrigin(referer)
		if norm == "" {
			return false
		}
		_, ok := allowed[norm]
		return ok
	}

	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		if sfs != "same-origin" && sfs != "same-site" {
			return false
		}
		return true
	}

	// No Origin, Referer, or Sec-Fetch-Site: block browser-forgeable simple form media types,
	// while allowing non-simple API requests (application/json or explicit X-Requested-With).
	if strings.TrimSpace(r.Header.Get("X-Requested-With")) != "" {
		return true
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err == nil && strings.EqualFold(mediaType, "application/json") {
			return true
		}
		return false
	}
	// Empty body write without Origin/Referer/Sec-Fetch-Site is rejected unless explicitly same-origin.
	return false
}

func requestAllowedOrigins(r *http.Request, extra map[string]struct{}) map[string]struct{} {
	allowed := make(map[string]struct{}, len(extra)+4)
	for k := range extra {
		allowed[k] = struct{}{}
	}
	scheme := "http"
	if IsHTTPSRequest(r) {
		scheme = "https"
	}
	addHost := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		if o := normalizeOrigin(scheme + "://" + h); o != "" {
			allowed[o] = struct{}{}
		}
	}
	addHost(r.Host)
	if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
		addHost(strings.TrimSpace(strings.Split(xfh, ",")[0]))
	}
	return allowed
}

func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "null") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	if scheme == "http" && strings.HasSuffix(host, ":80") {
		host = strings.TrimSuffix(host, ":80")
	} else if scheme == "https" && strings.HasSuffix(host, ":443") {
		host = strings.TrimSuffix(host, ":443")
	}
	return scheme + "://" + host
}
