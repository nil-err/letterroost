package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/clientapi"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

func TestSecurityEnrollment(t *testing.T) {
	dir := t.TempDir()
	files, err := storage.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	store, err := db.Open(context.Background(), dir+"/db/mailhub.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cipher, _ := crypto.New(make([]byte, 32))
	now := time.Unix(1800000000, 0)
	hash, err := auth.HashPasswordWithParams("fixture-password", auth.Argon2Params{Memory: 8192, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{AdminPasswordHash: hash, Clock: func() time.Time { return now }}
	sessions, _ := auth.NewSessionManager(make([]byte, 32), auth.WithSessionClock(cfg.Clock))
	open := func() (*Server, error) {
		return NewServer(store, files, cipher, archive.NewEngine(store, files), nil, nil, sessions, nil, cfg)
	}
	s, err := open()
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	call := func(want int, path, origin, ct, body string) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "https://web.invalid/api/auth/"+path, strings.NewReader(body))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.Header.Set("Content-Type", ct)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s got %d want %d", path, w.Code, want)
		}
		return w
	}
	const origin = "https://web.invalid"
	login := func(want int, code string) *http.Cookie {
		t.Helper()
		b, _ := json.Marshal(loginRequest{"admin", "fixture-password", code})
		w := call(want, "login", origin, "application/json", string(b))
		if want == 200 {
			return w.Result().Cookies()[0]
		}
		return nil
	}
	page := func(want int, form url.Values) string {
		t.Helper()
		w := call(want, "security", origin, "application/x-www-form-urlencoded", form.Encode())
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable")
		}
		return w.Body.String()
	}
	extract := func(body, pattern string) string {
		t.Helper()
		m := regexp.MustCompile(pattern).FindStringSubmatch(body)
		if m == nil {
			t.Fatal("missing form field")
		}
		return m[1]
	}
	code := func(secret string) string {
		v, e := auth.GenerateTOTP(secret, now)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	page(303, nil)
	cookie = login(200, "")
	other := login(200, "")
	// Mount a synthetic client in the same process, with no additional credentials.
	cfg.ClientV1 = &clientapi.Config{Instance: "fixture", ClientName: "fixture", ClientID: "test", RedirectURI: "https://client.example.invalid/return", Accounts: []string{"a"}}
	s, err = open()
	if err != nil {
		t.Fatal(err)
	}
	devices := func(want int) {
		t.Helper()
		req := httptest.NewRequest("GET", "https://web.invalid/client-web/devices", nil)
		req.AddCookie(cookie)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("device access got %d want %d", w.Code, want)
		}
	}
	devices(403)
	csrf := extract(page(200, nil), `name="csrf" value="([^"]+)"`)
	start := url.Values{"action": {"start"}, "csrf": {csrf}, "password": {"wrong"}}
	for _, o := range []string{"", "https://other.invalid"} {
		call(403, "security", o, "application/x-www-form-urlencoded", start.Encode())
	}
	page(403, start)
	start.Set("password", "fixture-password")
	begin := func() (url.Values, string) {
		t.Helper()
		b := page(200, start)
		if !strings.Contains(b, "data:image/png;base64,") {
			t.Fatal("missing local QR")
		}
		return url.Values{"action": {"confirm"}, "csrf": {csrf}, "id": {extract(b, `name="id" value="([^"]+)"`)}}, extract(b, `<code>([A-Z2-7]{32})</code>`)
	}
	f, secret := begin()
	f.Set("new_code", code(secret))
	cookie, other = other, cookie
	page(403, f)
	f.Set("csrf", extract(page(200, nil), `name="csrf" value="([^"]+)"`))
	page(409, f)
	cookie, other = other, cookie
	f.Set("csrf", csrf)
	f.Set("action", "cancel")
	page(200, f)
	f.Set("action", "confirm")
	page(409, f)
	f, secret = begin()
	f.Set("new_code", code(secret))
	call(200, "logout", origin, "application/json", "{}")
	// Logout now revokes the token server-side, so replaying the previous
	// cookie is rejected as unauthenticated before the form is examined.
	page(401, f)
	cookie = login(200, "")
	csrf = extract(page(200, nil), `name="csrf" value="([^"]+)"`)
	start.Set("csrf", csrf)
	f, _ = begin()
	now = now.Add(5 * time.Minute)
	page(409, f)
	f, secret = begin()
	f.Set("new_code", "wrong")
	if strings.Contains(page(400, f), secret) {
		t.Fatal("secret repeated")
	}
	f.Set("new_code", code(secret))
	if !strings.Contains(page(200, f), "验证器已更新") {
		t.Fatal("no success")
	}
	page(401, f)
	devices(401)
	call(401, "me", "", "", "")
	login(401, "")
	login(401, code(secret))
	s, err = open()
	if err != nil {
		t.Fatal(err)
	}
	login(401, code(secret))
	now = now.Add(time.Minute)
	cookie = login(200, code(secret))
	devices(200)
	b := page(200, nil)
	if strings.Contains(b, secret) {
		t.Fatal("current secret exposed")
	}
	csrf = extract(b, `name="csrf" value="([^"]+)"`)
	start.Set("csrf", csrf)
	page(403, start)
	start.Set("old_code", code(secret))
	page(403, start)
	now = now.Add(time.Minute)
	start.Set("old_code", code(secret))
	cancel, _ := begin()
	cancel.Set("action", "cancel")
	page(200, cancel)
	now = now.Add(time.Minute)
	login(200, code(secret))
	now = now.Add(time.Minute)
	start.Set("old_code", code(secret))
	expired, _ := begin()
	now = now.Add(5 * time.Minute)
	page(409, expired)
	login(200, code(secret))
	now = now.Add(time.Minute)
	start.Set("old_code", code(secret))
	f, next := begin()
	f.Set("new_code", code(next))
	if _, err := store.DB().Exec("CREATE TRIGGER reject_change BEFORE UPDATE ON web_authenticator BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	page(503, f)
	if _, err := store.DB().Exec("DROP TRIGGER reject_change"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	login(200, code(secret))
	current, _ := s.factor.read()
	if current.Secret != secret || strings.Contains(current.sealed, secret) {
		t.Fatal("failed switch changed or exposed secret")
	}
	if err := s.factor.save(current); err != nil {
		t.Fatal(err)
	}
	if err := s.factor.save(current); err == nil {
		t.Fatal("stale update")
	}
	now = now.Add(5 * time.Minute)
	start.Set("old_code", "wrong")
	for range 5 {
		page(403, start)
	}
	page(429, start)
	now = now.Add(5 * time.Minute)
	cfg.AdminTOTPSecret = "JBSWY3DPEHPK3PXP"
	s, err = open()
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := s.currentFactor()
	if err != nil || persisted.Secret != secret {
		t.Fatal("stale deployment setting replaced managed state")
	}
	start.Set("old_code", code(secret))
	f, next = begin()
	f.Set("new_code", code(next))
	page(200, f)
	devices(401)
	s, err = open()
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	login(401, code(secret))
	cookie = login(200, code(next))
	devices(200)
	originalCipher := cipher
	cipher, _ = crypto.New([]byte(strings.Repeat("x", 32)))
	if _, err := open(); err == nil {
		t.Fatal("wrong key accepted")
	}
	cipher = originalCipher
	if _, err := cipher.Decrypt(current.sealed); err == nil {
		t.Fatal("authenticator accepted as mail credential")
	}
	if _, err := cipher.DecryptBound(current.sealed, crypto.AuthenticatorPurpose("other")); err == nil {
		t.Fatal("web state accepted for another administrator")
	}
	if _, err := store.DB().Exec("UPDATE web_authenticator SET sealed='damaged'"); err != nil {
		t.Fatal(err)
	}
	login(503, "")
	if _, err := open(); err == nil {
		t.Fatal("corruption fell back to environment")
	}
	if _, err := store.DB().Exec("DELETE FROM web_authenticator"); err != nil {
		t.Fatal(err)
	}
	if _, err := open(); err == nil {
		t.Fatal("missing state fell back to environment")
	}
}

func TestEnvironmentAuthenticatorMigration(t *testing.T) {
	for _, bootstrap := range []bool{true, false} {
		dir := t.TempDir()
		files, err := storage.NewManager(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer files.Close()
		store, err := db.Open(t.Context(), dir+"/db/mailhub.sqlite")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		cipher, _ := crypto.New(make([]byte, 32))
		sessions, _ := auth.NewSessionManager(make([]byte, 32))
		open := func(secret string) *Server {
			t.Helper()
			s, err := NewServer(store, files, cipher, archive.NewEngine(store, files), nil, nil, sessions, nil, Config{AdminTOTPSecret: secret})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		var prior string
		if !bootstrap {
			s := open("")
			f, err := s.currentFactor()
			if err != nil || f.Secret != "" {
				t.Fatal("unexpected factor on empty install")
			}
			prior, _, err = s.sessions.SignEpoch("admin", f.Epoch)
			if err != nil {
				t.Fatal(err)
			}
		}
		const legacy = "JBSWY3DPEHPK3PXP"
		s := open(legacy)
		if prior != "" {
			if _, err := s.sessions.Verify(prior); err == nil {
				t.Fatal("password-only session survived enrollment")
			}
		}
		for _, config := range []string{"", "GEZDGNBVGY3TQOJQ"} {
			f, err := open(config).currentFactor()
			if err != nil || f.Secret != legacy || strings.Contains(f.sealed, legacy) {
				t.Fatal("environment factor missing, overwritten or exposed")
			}
		}
	}
}
