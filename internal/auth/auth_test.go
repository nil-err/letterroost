package auth

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestArgon2idPasswordHashAndVerify(t *testing.T) {
	// Use smaller memory in unit test for speed while testing exact PHC format & verification.
	params := Argon2Params{
		Memory:      16 * 1024,
		Iterations:  2,
		Parallelism: 1,
		SaltLength:  16,
		KeyLength:   32,
	}
	h1, err := HashPasswordWithParams("correct-horse-battery-staple", params)
	if err != nil {
		t.Fatalf("HashPasswordWithParams: %v", err)
	}
	h2, err := HashPasswordWithParams("correct-horse-battery-staple", params)
	if err != nil {
		t.Fatalf("HashPasswordWithParams 2: %v", err)
	}
	if !strings.HasPrefix(h1, "$argon2id$v=19$m=16384,t=2,p=1$") {
		t.Fatalf("unexpected PHC string: %q", h1)
	}
	if h1 == h2 {
		t.Fatal("expected random salt to produce distinct hashes for identical passwords")
	}

	ok, err := VerifyPassword("correct-horse-battery-staple", h1)
	if err != nil || !ok {
		t.Fatalf("expected valid password to verify: ok=%v err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong-password", h1)
	if err != nil || ok {
		t.Fatalf("expected wrong password to fail verification: ok=%v err=%v", ok, err)
	}
	if _, err := VerifyPassword("anything", "$bcrypt$bad$format"); err == nil {
		t.Fatal("expected error for invalid hash format")
	}
	if _, err := HashPassword(""); err == nil {
		t.Fatal("expected error for empty password")
	}
}

func TestTOTPGenerateAndVerifyRFC6238(t *testing.T) {
	// RFC 6238 Appendix B SHA1 test secret: ASCII "12345678901234567890" -> Base32 "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

	// RFC 6238 test vector: T=59s -> 287082 (last 6 digits of 94287082)
	code, err := GenerateTOTP(rfcSecret, time.Unix(59, 0).UTC())
	if err != nil {
		t.Fatalf("GenerateTOTP RFC vector: %v", err)
	}
	if code != "287082" {
		t.Fatalf("expected RFC 6238 code 287082, got %q", code)
	}

	// Formatting tolerance (lowercase, spaces, missing padding).
	now := time.Date(2026, 12, 8, 12, 0, 15, 0, time.UTC)
	secretWithSpaces := "gezd gnbv gy3t qojq gezd gnbv gy3t qojq"
	curCode, err := GenerateTOTP(secretWithSpaces, now)
	if err != nil {
		t.Fatalf("GenerateTOTP formatted secret: %v", err)
	}
	if !VerifyTOTP(rfcSecret, curCode, now) {
		t.Fatal("expected current step TOTP to verify")
	}
	// ±1 step (±30s) skew must succeed.
	if !VerifyTOTP(rfcSecret, curCode, now.Add(30*time.Second)) {
		t.Fatal("expected +30s skew TOTP to verify")
	}
	if !VerifyTOTP(rfcSecret, curCode, now.Add(-30*time.Second)) {
		t.Fatal("expected -30s skew TOTP to verify")
	}
	// ±2 steps (±60s) must fail.
	if VerifyTOTP(rfcSecret, curCode, now.Add(60*time.Second)) {
		t.Fatal("expected +60s TOTP to be rejected")
	}
	if VerifyTOTP(rfcSecret, "000000", now) && curCode != "000000" {
		t.Fatal("expected wrong TOTP code to be rejected")
	}
	if VerifyTOTP(rfcSecret, "12345", now) {
		t.Fatal("expected 5-digit TOTP code to be rejected")
	}
}

func TestSessionCookieSignVerifyTamperExpiryAndSecureFlag(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	mgr, err := NewSessionManager(
		[]byte("super-secret-session-signing-key-32b"),
		WithSessionTTL(1*time.Hour),
		WithSessionClock(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}

	tok, claims, err := mgr.Sign("admin")
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if claims.Username != "admin" {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	got, err := mgr.Verify(tok)
	if err != nil || got.Username != "admin" {
		t.Fatalf("Verify valid token failed: got=%+v err=%v", got, err)
	}

	// Tampered payload or signature must fail.
	parts := strings.Split(tok, ".")
	tampered := parts[0] + "X." + parts[1]
	if _, err := mgr.Verify(tampered); err != ErrSessionInvalid {
		t.Fatalf("expected ErrSessionInvalid for tampered token, got %v", err)
	}

	// Different secret must fail.
	otherMgr, _ := NewSessionManager([]byte("different-secret-session-key-32bytes"), WithSessionClock(func() time.Time { return now }))
	if _, err := otherMgr.Verify(tok); err != ErrSessionInvalid {
		t.Fatalf("expected ErrSessionInvalid with wrong secret, got %v", err)
	}

	// Expired token must fail with ErrSessionExpired.
	now = now.Add(61 * time.Minute)
	if _, err := mgr.Verify(tok); err != ErrSessionExpired {
		t.Fatalf("expected ErrSessionExpired after TTL, got %v", err)
	}

	// Cookie attributes: plain HTTP -> Secure=false; X-Forwarded-Proto: https -> Secure=true; TLS -> Secure=true.
	checkCookie := func(name string, req *http.Request, wantSecure bool) {
		t.Helper()
		rr := httptest.NewRecorder()
		mgr.SetCookie(rr, req, tok)
		cookies := rr.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("%s: expected 1 cookie, got %d", name, len(cookies))
		}
		c := cookies[0]
		if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure != wantSecure {
			t.Fatalf("%s: unexpected cookie attrs: HttpOnly=%v SameSite=%v Secure=%v (wantSecure=%v)",
				name, c.HttpOnly, c.SameSite, c.Secure, wantSecure)
		}
	}

	plainReq := httptest.NewRequest(http.MethodPost, "http://192.0.2.3/api/auth/login", nil)
	checkCookie("plain-http", plainReq, false)

	xfpReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/login", nil)
	xfpReq.RemoteAddr = "127.0.0.1:54321"
	xfpReq.Header.Set("X-Forwarded-Proto", "https")
	checkCookie("xfp-https-trusted-loopback", xfpReq, true)

	// Untrusted remote peer spoofing X-Forwarded-Proto MUST be ignored (Secure=false).
	spoofedXFPReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/login", nil)
	spoofedXFPReq.RemoteAddr = "198.51.100.25:54321"
	spoofedXFPReq.Header.Set("X-Forwarded-Proto", "https")
	checkCookie("xfp-https-untrusted-peer-ignored", spoofedXFPReq, false)

	// Explicitly configured trusted proxy CIDR is honored.
	prefixes, err := ParseTrustedProxies("172.18.0.0/16")
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	proxyMgr, err := NewSessionManager(
		[]byte("super-secret-session-signing-key-32b"),
		WithSessionTTL(1*time.Hour),
		WithSessionClock(func() time.Time { return now }),
		WithTrustedProxies(prefixes),
	)
	if err != nil {
		t.Fatalf("NewSessionManager proxyMgr: %v", err)
	}
	dockerProxyReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/login", nil)
	dockerProxyReq.RemoteAddr = "172.18.0.1:44444"
	dockerProxyReq.Header.Set("X-Forwarded-Proto", "https")
	rrProxy := httptest.NewRecorder()
	proxyMgr.SetCookie(rrProxy, dockerProxyReq, tok)
	if cookies := rrProxy.Result().Cookies(); len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("expected Secure=true for explicitly trusted proxy CIDR, got %+v", cookies)
	}

	tlsReq := httptest.NewRequest(http.MethodPost, "https://mailhub.example.test/api/auth/login", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	checkCookie("direct-tls", tlsReq, true)
}

func TestLoginSlidingWindowRateLimiter(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	lim := NewLoginLimiter(3, 5*time.Minute, func() time.Time { return now })

	for i := 0; i < 3; i++ {
		if ok, _ := lim.Allow("192.0.2.1"); !ok {
			t.Fatalf("attempt %d should be allowed", i)
		}
		lim.RecordFailure("192.0.2.1")
		now = now.Add(30 * time.Second)
	}

	// 4th attempt within window must be blocked.
	ok, retry := lim.Allow("192.0.2.1")
	if ok || retry <= 0 {
		t.Fatalf("expected 4th attempt to be blocked with positive retryAfter, got ok=%v retry=%v", ok, retry)
	}
	// Different IP stays unaffected.
	if okOther, _ := lim.Allow("192.0.2.2"); !okOther {
		t.Fatal("other IP should not be blocked")
	}

	// Advance past first failure's 5m window -> sliding window frees 1 slot.
	now = now.Add(4 * time.Minute)
	if ok, _ := lim.Allow("192.0.2.1"); !ok {
		t.Fatal("expected sliding window to allow after oldest failure expired")
	}

	// Reset clears failures immediately.
	lim.RecordFailure("192.0.2.1")
	lim.Reset("192.0.2.1")
	if ok, _ := lim.Allow("192.0.2.1"); !ok {
		t.Fatal("expected Allow=true after Reset")
	}
}

func TestCSRFMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mw := CSRFMiddleware("https://mail.example.org:8443")(okHandler)

	cases := []struct {
		name       string
		method     string
		host       string
		remoteAddr string
		headers    map[string]string
		wantStatus int
	}{
		{
			name:       "GET always allowed",
			method:     http.MethodGet,
			host:       "192.0.2.3",
			wantStatus: http.StatusOK,
		},
		{
			name:   "POST same-origin HTTP allowed",
			method: http.MethodPost,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Origin": "http://192.0.2.3",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "POST configured public HTTPS origin allowed behind trusted loopback proxy",
			method:     http.MethodPost,
			host:       "127.0.0.1:18420",
			remoteAddr: "127.0.0.1:50000",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"X-Forwarded-Host":  "mail.example.org:8443",
				"Origin":            "https://mail.example.org:8443",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "POST spoofed X-Forwarded-Host from untrusted peer rejected 403",
			method:     http.MethodPost,
			host:       "127.0.0.1:18420",
			remoteAddr: "198.51.100.77:50000",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"X-Forwarded-Host":  "evil.example.net",
				"Origin":            "https://evil.example.net",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "POST cross-origin Origin rejected 403",
			method: http.MethodPost,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Origin": "https://evil.example.net",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "DELETE cross-origin Referer rejected 403",
			method: http.MethodDelete,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Referer": "https://evil.example.net/steal",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "POST Sec-Fetch-Site same-origin allowed",
			method: http.MethodPost,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Sec-Fetch-Site": "same-origin",
				"Content-Type":   "application/json",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:   "POST Sec-Fetch-Site same-site rejected 403",
			method: http.MethodPost,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Sec-Fetch-Site": "same-site",
				"Content-Type":   "application/json",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "POST Sec-Fetch-Site cross-site rejected 403",
			method: http.MethodPost,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Sec-Fetch-Site": "cross-site",
				"Content-Type":   "application/json",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "POST bare form submission without Origin rejected 403",
			method: http.MethodPost,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Content-Type": "application/x-www-form-urlencoded",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "POST API JSON client without Origin allowed",
			method: http.MethodPost,
			host:   "192.0.2.3",
			headers: map[string]string{
				"Content-Type": "application/json",
			},
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://"+tc.host+"/api/messages/1/archive", nil)
			req.Host = tc.host
			if tc.remoteAddr != "" {
				req.RemoteAddr = tc.remoteAddr
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rr := httptest.NewRecorder()
			mw.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", rr.Code, tc.wantStatus, rr.Body.String())
			}
		})
	}
}

func TestTrustedProxyHelpers(t *testing.T) {
	prefixes, err := ParseTrustedProxies("172.18.0.0/16, 10.1.2.3")
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	if _, err := ParseTrustedProxies("not-an-ip"); err == nil {
		t.Fatal("expected error for invalid trusted proxy entry")
	}

	mkReq := func(remoteAddr string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://backend:8080/api/auth/login", nil)
		r.RemoteAddr = remoteAddr
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		r.Header.Set("X-Forwarded-Host", "mail.example.org")
		r.Header.Set("X-Forwarded-Proto", "https")
		return r
	}

	// Loopback always trusted.
	loopReq := mkReq("127.0.0.1:12345")
	if !IsTrustedProxy(loopReq) || !IsHTTPSRequest(loopReq) || TrustedForwardedHost(loopReq) != "mail.example.org" || ClientIP(loopReq) != "203.0.113.9" {
		t.Fatalf("expected loopback peer to be trusted")
	}

	// Non-loopback private peer is NOT trusted unless explicitly listed.
	privReq := mkReq("172.18.0.5:12345")
	if IsTrustedProxy(privReq) || IsHTTPSRequest(privReq) || TrustedForwardedHost(privReq) != "" || ClientIP(privReq) != "172.18.0.5" {
		t.Fatalf("expected unconfigured private peer to be untrusted")
	}
	if !IsTrustedProxy(privReq, prefixes...) || !IsHTTPSRequestFrom(privReq, prefixes...) ||
		TrustedForwardedHost(privReq, prefixes...) != "mail.example.org" || ClientIPFrom(privReq, prefixes...) != "203.0.113.9" {
		t.Fatalf("expected configured private CIDR peer to be trusted")
	}

	// Public peer is untrusted.
	pubReq := mkReq("198.51.100.42:12345")
	if IsTrustedProxy(pubReq, prefixes...) || IsHTTPSRequestFrom(pubReq, prefixes...) || TrustedForwardedHost(pubReq, prefixes...) != "" {
		t.Fatalf("expected public peer to be untrusted")
	}
}
