package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
)

func TestMobileWebSession(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	for _, id := range []string{"personal", "work"} {
		if err := db.CreateAccount(t.Context(), h.store.DB(), &db.Account{ID: id, Name: id, Email: id + "@example.invalid", Sensitivity: id}); err != nil {
			t.Fatal(err)
		}
	}
	browser := newAuthedClient(t, h)
	base, _ := url.Parse(h.server.URL)
	browserCookie := browser.Jar.Cookies(base)[0]
	const host = "mail.example.invalid"
	const other = "second.example.invalid"
	request := func(method, path, body, external, origin, site string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:41234"
		req.Host = "backend.example.invalid"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", external)
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Sec-Fetch-Site", site)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.server.Config.Handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("got status %d, want %d", w.Code, want)
		}
		if want >= 400 && (w.Header().Get("Set-Cookie") != "" || w.Header().Get("Location") != "") {
			t.Fatal("unexpected credentials or redirect")
		}
		return w
	}
	verifier := strings.Repeat("A", 43)
	hash := sha256.Sum256([]byte(verifier))
	const state = "0123456789abcdef0123456789abcdef"
	authorize := "/api/mobile/authorize?state=" + state + "&code_challenge=" + base64.RawURLEncoding.EncodeToString(hash[:])
	const exchange = "/api/mobile/exchange"
	for _, extra := range []string{"=", "&state=" + state, "&code_challenge=extra"} {
		request("GET", authorize+extra, "", host, "", "none", browserCookie, 400)
	}
	request("GET", authorize, "", host, "", "cross-site", browserCookie, 403)
	request("GET", authorize, "", host, "https://"+other, "", browserCookie, 403)
	request("HEAD", authorize, "", host, "", "", browserCookie, 403)
	for _, external := range []string{host, other} {
		w := request("GET", authorize+"&client_version=2&redirect_uri=https://other.example.invalid", "", external, "", "none", browserCookie, 302)
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || loc.Scheme != "letterroost-ios" || loc.Host != "oauth" || loc.Path != "/callback" || len(loc.Query()) != 2 || loc.Query().Get("state") != state || loc.Query().Get("code") == "" || w.Header().Get("Cache-Control") != "no-store" || w.Body.Len() != 0 {
			t.Fatal("invalid callback")
		}
		payload, _ := json.Marshal(map[string]string{"code": loc.Query().Get("code"), "code_verifier": verifier, "client_version": "2"})
		body := string(payload)
		origin := "https://" + external
		request("POST", exchange, body, "foreign.example.invalid", "", "", nil, 400)
		request("POST", exchange, body, external, "https://backend.example.invalid", "", nil, 403)
		request("POST", exchange, body, external, origin, "cross-site", nil, 403)
		request("POST", exchange, body+"{}", external, origin, "", nil, 400)
		request("POST", exchange, strings.Replace(body, verifier, strings.Repeat("B", 43), 1), external, origin, "", nil, 400)
		w = request("POST", exchange, body, external, origin, "", nil, 200)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].Domain != "" || cookies[0].Name != browserCookie.Name || cookies[0].Value == browserCookie.Value || strings.TrimSpace(w.Body.String()) != `{"authenticated":true}` {
			t.Fatal("expected independent Web session")
		}
		request("POST", exchange, body, external, origin, "", nil, 400)
		request("GET", "/api/auth/me", "", external, origin, "", cookies[0], 200)
		accounts := request("GET", "/api/accounts", "", external, origin, "", cookies[0], 200)
		for _, id := range []string{"personal", "work"} {
			if !strings.Contains(accounts.Body.String(), id+"@example.invalid") {
				t.Fatal("missing account", id)
			}
		}
		request("POST", "/api/auth/logout", "{}", external, "https://foreign.example.invalid", "", cookies[0], 403)
		request("POST", "/api/auth/logout", "{}", external, origin, "", cookies[0], 200)
	}

	// Untrusted non-loopback peer spoofing X-Forwarded-Host/Proto must not be accepted as the external HTTPS origin.
	spoofReq := httptest.NewRequest("GET", authorize, nil)
	spoofReq.RemoteAddr = "198.51.100.9:41234"
	spoofReq.Host = "backend.example.invalid"
	spoofReq.Header.Set("X-Forwarded-Proto", "https")
	spoofReq.Header.Set("X-Forwarded-Host", host)
	spoofReq.Header.Set("Origin", "https://"+host)
	spoofReq.AddCookie(browserCookie)
	spoofW := httptest.NewRecorder()
	h.server.Config.Handler.ServeHTTP(spoofW, spoofReq)
	if spoofW.Code != http.StatusForbidden {
		t.Fatalf("expected untrusted peer spoofing X-Forwarded-Host to get 403, got %d", spoofW.Code)
	}
}

func TestMobileLogin(t *testing.T) {
	sessions, err := auth.NewSessionManager([]byte(strings.Repeat("x", 32)))
	if err != nil {
		t.Fatal(err)
	}
	s := Server{sessions: sessions, cfg: Config{StaticFS: fstest.MapFS{"index.html": {Data: []byte("<html><head></head></html>")}}}}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/mobile/authorize?state=abcdefgh12345678&code_challenge="+strings.Repeat("A", 43), nil)
	s.mobileAuthorize(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `<base href="../../" data-mobile-login>`) || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" {
		t.Fatal("expected ordinary login without authorization")
	}
}

func TestMobileRedeemOnce(t *testing.T) {
	var codes mobileCodes
	now := time.Now()
	grant := mobileGrant{claims: auth.SessionClaims{Username: "admin"}, origin: "https://example.invalid", challenge: sha256.Sum256([]byte("verifier")), expires: now.Add(time.Minute)}
	code := codes.issue(grant, now)
	if _, ok := codes.redeem(code, "verifier", grant.origin, grant.expires); ok {
		t.Fatal("accepted expired grant")
	}
	code = codes.issue(grant, now)
	result := make(chan bool, 2)
	for range 2 {
		go func() { _, ok := codes.redeem(code, "verifier", grant.origin, now); result <- ok }()
	}
	if (<-result) == (<-result) {
		t.Fatal("want exactly one successful exchange")
	}
}

func TestMobileSessionLifetime(t *testing.T) {
	now := time.Now()
	sessions, err := auth.NewSessionManager([]byte(strings.Repeat("x", 32)), auth.WithSessionClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	_, parent, err := sessions.Sign("admin")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	r := httptest.NewRequest("POST", "https://example.invalid/api/mobile/exchange", nil)
	w := httptest.NewRecorder()
	if err := sessions.ReissueCookie(w, r, *parent); err != nil {
		t.Fatal(err)
	}
	cookie := w.Result().Cookies()[0]
	if cookie.MaxAge != int(parent.ExpiresAt-now.Unix()) {
		t.Fatal("extended cookie lifetime")
	}
	child, err := sessions.Verify(cookie.Value)
	if err != nil || child.Nonce == parent.Nonce || child.ExpiresAt != parent.ExpiresAt || child.Username != parent.Username {
		t.Fatal("invalid session inheritance")
	}
	now = time.Unix(parent.ExpiresAt, 0)
	if err := sessions.ReissueCookie(httptest.NewRecorder(), r, *parent); err == nil {
		t.Fatal("reissued an expired session")
	}
}
