package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

// One data directory is reopened the way a process restart reopens it. The
// session signing key and master key stay fixed; only configuration changes.
type sessionFixture struct {
	t        *testing.T
	dir      string
	store    *db.Store
	files    *storage.Manager
	cipher   *crypto.Cipher
	sessions *auth.SessionManager
	hash     func() string
	totp     string
	now      time.Time
	// firstHash stays fixed across restarts, like a real deployment's environment.
	firstHash string
}

func newSessionFixture(t *testing.T) *sessionFixture {
	t.Helper()
	f := &sessionFixture{t: t, dir: t.TempDir(), now: time.Unix(1800000000, 0)}
	var err error
	if f.files, err = storage.NewManager(f.dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.files.Close() })
	if f.store, err = db.Open(t.Context(), filepath.Join(f.dir, "db", "mailhub.sqlite")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	if f.cipher, err = crypto.New([]byte(strings.Repeat("k", 32))); err != nil {
		t.Fatal(err)
	}
	if f.sessions, err = auth.NewSessionManager([]byte(strings.Repeat("s", 32)), auth.WithSessionClock(func() time.Time { return f.now })); err != nil {
		t.Fatal(err)
	}
	// The configured hash is fixed, as it is in a real deployment's environment.
	f.firstHash = testPasswordHash(t, "first-password")
	f.hash = func() string { return f.firstHash }
	return f
}

func testPasswordHash(t *testing.T, password string) string {
	t.Helper()
	hash, err := auth.HashPasswordWithParams(password, auth.Argon2Params{Memory: 8192, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func (f *sessionFixture) open() *Server {
	f.t.Helper()
	s, err := NewServer(f.store, f.files, f.cipher, archive.NewEngine(f.store, f.files), nil, nil, f.sessions, nil,
		Config{AdminPasswordHash: f.hash(), AdminTOTPSecret: f.totp, Clock: func() time.Time { return f.now }})
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// call sends a request with an explicit cookie so a copied token can be
// replayed after the browser that owned it has logged out.
func (f *sessionFixture) call(s *Server, method, path, cookie, body string, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, "https://web.invalid"+path, strings.NewReader(body))
	r.Header.Set("Origin", "https://web.invalid")
	r.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		r.Header.Set("Cookie", cookie)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	return w
}

func (f *sessionFixture) login(s *Server, password string) string {
	f.t.Helper()
	b, _ := json.Marshal(loginRequest{"admin", password, ""})
	w := f.call(s, "POST", "/api/auth/login", "", string(b), 200)
	return w.Result().Cookies()[0].Name + "=" + w.Result().Cookies()[0].Value
}

// mobileSession mirrors the iOS client: authorize with the browser cookie,
// then exchange the one-time code for an independent session.
func (f *sessionFixture) mobileSession(s *Server, browser string) string {
	f.t.Helper()
	verifier := strings.Repeat("A", 43)
	challenge := mobileChallenge(verifier)
	w := f.call(s, "GET", "/api/mobile/authorize?state="+strings.Repeat("0123456789abcdef", 2)+"&code_challenge="+challenge, browser, "", 302)
	loc := w.Header().Get("Location")
	start := strings.Index(loc, "code=") + 5
	code := loc[start:]
	if end := strings.Index(code, "&"); end >= 0 {
		code = code[:end]
	}
	b, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier})
	w = f.call(s, "POST", "/api/mobile/exchange", "", string(b), 200)
	c := w.Result().Cookies()[0]
	return c.Name + "=" + c.Value
}

func mobileChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestSessionSurvivesOrdinaryRestart(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	ios := f.mobileSession(s, web)
	s = f.open()
	f.call(s, "GET", "/api/auth/me", web, "", 200)
	f.call(s, "GET", "/api/auth/me", ios, "", 200)
	// Advancing the clock and restarting again keeps both sessions valid.
	f.now = f.now.Add(24 * time.Hour)
	s = f.open()
	f.call(s, "GET", "/api/auth/me", web, "", 200)
	f.call(s, "GET", "/api/auth/me", ios, "", 200)
}

func TestPasswordChangeRevokesSessions(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	ios := f.mobileSession(s, web)
	f.firstHash = testPasswordHash(t, "second-password")
	s = f.open()
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	f.call(s, "GET", "/api/accounts", web, "", 401)
	b, _ := json.Marshal(loginRequest{"admin", "first-password", ""})
	f.call(s, "POST", "/api/auth/login", "", string(b), 401)
	fresh := f.login(s, "second-password")
	f.call(s, "GET", "/api/auth/me", fresh, "", 200)
	// The revocation is stored, not held in process memory.
	s = f.open()
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	f.call(s, "GET", "/api/auth/me", fresh, "", 200)
}

func TestLogoutRevokesCopiedCookie(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	ios := f.mobileSession(s, web)
	other := f.login(s, "first-password")
	f.call(s, "POST", "/api/auth/logout", web, "{}", 200)
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/accounts", web, "", 401)
	// Logging out one device leaves the other sessions alone.
	f.call(s, "GET", "/api/auth/me", ios, "", 200)
	f.call(s, "GET", "/api/auth/me", other, "", 200)
	f.call(s, "POST", "/api/auth/logout", ios, "{}", 200)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	s = f.open()
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	f.call(s, "GET", "/api/auth/me", other, "", 200)
	// A logged-out token cannot be used to log out another session.
	f.call(s, "POST", "/api/auth/logout", other, "{}", 200)
	f.call(s, "POST", "/api/auth/logout", web, "{}", 200)
	f.call(s, "GET", "/api/auth/me", other, "", 401)
}

func TestRestoreSnapshotThenRevokeSessions(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	ios := f.mobileSession(s, web)
	snapshot := filepath.Join(t.TempDir(), "mailhub.sqlite")
	if _, err := db.BackupDatabase(t.Context(), db.BackupOptions{DataDir: f.dir, OutputPath: snapshot}); err != nil {
		t.Fatal(err)
	}
	// Restore the old snapshot into a fresh directory. The password is
	// unchanged, which is the case the offline command exists for: the
	// server cannot tell a restored snapshot from an ordinary restart.
	restored := t.TempDir()
	if err := os.MkdirAll(filepath.Join(restored, "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(restored, "db", "mailhub.sqlite"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := storage.NewManager(restored)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	store, err := db.Open(t.Context(), filepath.Join(restored, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	open := func() *Server {
		t.Helper()
		s, err := NewServer(store, files, f.cipher, archive.NewEngine(store, files), nil, nil, f.sessions, nil,
			Config{AdminPasswordHash: f.hash(), AdminTOTPSecret: f.totp, Clock: func() time.Time { return f.now }})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Without the revocation step the restored snapshot revives the old token.
	s = open()
	f.call(s, "GET", "/api/auth/me", web, "", 200)
	_ = store.Close()

	// Restore a clean quiescent snapshot copy (no WAL/SHM sidecars), revoke offline, then start.
	restoredDB := filepath.Join(restored, "db", "mailhub.sqlite")
	_ = os.Remove(restoredDB + "-wal")
	_ = os.Remove(restoredDB + "-shm")
	if err := os.WriteFile(restoredDB, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.RevokeOfflineSessions(t.Context(), restoredDB, f.cipher, "admin"); err != nil {
		t.Fatal(err)
	}
	store, err = db.Open(t.Context(), restoredDB)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var live int
	if err := store.DB().QueryRow("SELECT count(*) FROM sessions WHERE revoked_at IS NULL").Scan(&live); err != nil || live != 0 {
		t.Fatal("offline revoke left live rows", err)
	}
	s = open()
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	s = open()
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	f.login(s, "first-password")
}

func TestAuthenticatorRebindRevokesAllSessions(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	ios := f.mobileSession(s, web)
	// Bind an authenticator through the security settings page.
	page := func(cookie string, form url.Values, want int) string {
		t.Helper()
		r := httptest.NewRequest("POST", "https://web.invalid/api/auth/security", strings.NewReader(form.Encode()))
		r.Header.Set("Origin", "https://web.invalid")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("security got %d want %d: %s", w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	csrf := func() string {
		t.Helper()
		r := httptest.NewRequest("GET", "https://web.invalid/api/auth/security", nil)
		r.Header.Set("Cookie", web)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
		if m == nil {
			t.Fatal("missing csrf")
		}
		return m[1]
	}
	token := csrf()
	body := page(web, url.Values{"action": {"start"}, "csrf": {token}, "password": {"first-password"}}, 200)
	id := regexp.MustCompile(`name="id" value="([^"]+)"`).FindStringSubmatch(body)
	secret := regexp.MustCompile(`<code>([A-Z2-7]{32})</code>`).FindStringSubmatch(body)
	if id == nil || secret == nil {
		t.Fatal("missing enrollment fields")
	}
	code, err := auth.GenerateTOTP(secret[1], f.now)
	if err != nil {
		t.Fatal(err)
	}
	page(web, url.Values{"action": {"confirm"}, "csrf": {token}, "id": {id[1]}, "new_code": {code}}, 200)
	// Every earlier session, Web and iOS alike, is invalid at once.
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	s = f.open()
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
}

// legacyFactorState is the authenticator state a v0.2.0 instance wrote: no
// password fingerprint, because that release did not record one.
func legacyFactorState(t *testing.T, f *sessionFixture, secret string) {
	t.Helper()
	plain, err := json.Marshal(map[string]any{"Epoch": "LEGACYEPOCH000000000000", "Secret": secret, "LastStep": 0})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := f.cipher.EncryptBound(plain, crypto.AuthenticatorPurpose("admin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE web_authenticator SET sealed=? WHERE id=1", sealed); err != nil {
		t.Fatal(err)
	}
}

// loginTOTP performs a two-factor login and returns the session cookie.
func (f *sessionFixture) loginTOTP(s *Server, password, totp string) string {
	f.t.Helper()
	code, err := auth.GenerateTOTP(totp, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	b, _ := json.Marshal(loginRequest{"admin", password, code})
	w := f.call(s, "POST", "/api/auth/login", "", string(b), 200)
	return w.Result().Cookies()[0].Name + "=" + w.Result().Cookies()[0].Value
}

// A v0.2.0 instance that upgrades and enables TOTP in the same start must
// come up on the first try. The start used to persist the new factor first
// and then record the fingerprint against the already replaced ciphertext.
func TestUpgradeEnablesTOTPInFirstStart(t *testing.T) {
	f := newSessionFixture(t)
	legacyFactorState(t, f, "")
	totp := "JBSWY3DPEHPK3PXP"
	f.totp = totp
	s := f.open()
	// The factor is enabled, so a password alone no longer logs in.
	b, _ := json.Marshal(loginRequest{"admin", "first-password", ""})
	f.call(s, "POST", "/api/auth/login", "", string(b), 401)
	fresh := f.loginTOTP(s, "first-password", totp)
	f.call(s, "GET", "/api/auth/me", fresh, "", 200)
	// The fingerprint is recorded, so a later password change is detected.
	f.firstHash = testPasswordHash(t, "second-password")
	s = f.open()
	f.call(s, "GET", "/api/auth/me", fresh, "", 401)
}

// Enabling TOTP and changing the password in the same start is one state
// change, not two writes against the same old ciphertext.
func TestUpgradeEnablesTOTPAndChangesPasswordInFirstStart(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	ios := f.mobileSession(s, web)
	f.totp = "JBSWY3DPEHPK3PXP"
	f.firstHash = testPasswordHash(t, "second-password")
	s = f.open()
	f.call(s, "GET", "/api/auth/me", web, "", 401)
	f.call(s, "GET", "/api/auth/me", ios, "", 401)
	f.loginTOTP(s, "second-password", f.totp)
}
