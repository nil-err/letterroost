package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mcp"
)

const reauthBody = `{"password":"first-password"}`
const nativeBody = `{"username":"admin","password":"first-password","platform":"ios"}`

func apiCall(s *Server, method, path, cookie, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://web.invalid"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != "" {
		r.Header.Set("Cookie", cookie)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func response(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != status {
		t.Fatalf("status %d expected %d, code %v, decode %v", w.Code, status, v["code"], err)
	}
	return v
}

func nativeLogin(t *testing.T, s *Server) string {
	t.Helper()
	w := apiCall(s, "POST", "/api/mobile/auth/login", "", "", nativeBody)
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || len(w.Result().Cookies()) != 0 {
		t.Fatal("native response headers")
	}
	body := response(t, w, 200)
	token := body["token"].(string)
	if !strings.HasPrefix(token, "lr_app_") || len(token) != 50 || body["reauth_expires_at"] != nil {
		t.Fatal("invalid native session")
	}
	return token
}

func TestV12AbsoluteExpiryAndThrottle(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	start := f.now
	token := nativeLogin(t, s)
	web := f.login(s, "first-password")
	if !strings.HasPrefix(web, "mailhub_session=lr_web_") {
		t.Fatal("web prefix")
	}
	for _, d := range []int{0, 6, 12, 13, 14, 29, 58, 87, 89} {
		f.now = start.Add(time.Duration(d) * day)
		if d < 14 {
			f.call(s, "GET", "/api/auth/me", web, "", 200)
		} else {
			f.call(s, "GET", "/api/auth/me", web, "", 401)
		}
		body := response(t, apiCall(s, "GET", "/api/auth/me", "", token, ""), 200)
		if d == 89 && body["expires_at"] != body["absolute_expires_at"] {
			t.Fatal("sliding exceeded absolute")
		}
		if d == 0 {
			f.now = start.Add(6*time.Hour - time.Second)
			next := response(t, apiCall(s, "GET", "/api/auth/me", "", token, ""), 200)
			if next["expires_at"] != body["expires_at"] {
				t.Fatal("early renewal")
			}
		}
	}
	next := response(t, apiCall(s, "POST", "/api/mobile/auth/refresh", "", token, ""), 200)
	if next["expires_at"] != start.Add(90*day).UTC().Format(time.RFC3339) || next["expires_at"] != next["absolute_expires_at"] {
		t.Fatal("rotation extended day 90")
	}
	response(t, apiCall(s, "GET", "/api/auth/me", "", token, ""), 401)
	token = next["token"].(string)
	f.now = start.Add(90 * day)
	response(t, apiCall(s, "POST", "/api/mobile/auth/refresh", "", token, ""), 401)
	for range 2 {
		response(t, apiCall(s, "POST", "/api/mobile/auth/logout", "", token, ""), 200)
	}
}

func TestV12CredentialIsolationAndErrors(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	token := nativeLogin(t, s)
	for _, path := range []string{"/mcp", "/api/integration/messages/1"} {
		if response(t, apiCall(s, "GET", path, web, token, ""), 403)["code"] != "credential_not_allowed" {
			t.Fatal(path)
		}
	}
	for _, bad := range []string{"unknown", "lr_app_bad", strings.TrimPrefix(web, "mailhub_session="), "mh_pat_" + strings.Repeat("1", 64), "lr_pat_" + strings.Repeat("2", 64)} {
		response(t, apiCall(s, "GET", "/api/auth/me", web, bad, ""), 401)
	}
	response(t, apiCall(s, "GET", "/api/auth/me", "mailhub_session="+token, "", ""), 401)
	r := httptest.NewRequest("POST", "https://web.invalid/api/mobile/auth/login", strings.NewReader(nativeBody))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://other.invalid")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	response(t, w, 403)
	for _, accept := range []string{"", "application/problem+json", "application/problem+json;q=0"} {
		r := httptest.NewRequest("POST", "https://web.invalid/api/mcp/tokens", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Accept", accept)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		body := response(t, w, 403)
		if body["code"] != "reauth_required" || body["details"].(map[string]any)["reauth_window_seconds"] != float64(600) || body["error"] != body["code"] || w.Header().Get("Vary") != "Accept" {
			t.Fatal("reauth error contract")
		}
		if accept == "application/problem+json" {
			if w.Header().Get("Content-Type") != accept || body["status"] != float64(403) || body["request_id"] == nil || body["type"] == nil || body["title"] == nil || body["detail"] != body["message"] {
				t.Fatal("problem response")
			}
		} else if body["type"] != nil || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Fatal("default error changed")
		}
	}
	response(t, apiCall(s, "POST", "/api/auth/reauth", "", token, reauthBody), 200)
	response(t, apiCall(s, "POST", "/api/mcp/tokens", "", token, `{"name":"fixture"}`), 201)
	f.call(s, "POST", "/api/accounts", web, "{}", 403)
	f.now = f.now.Add(601 * time.Second)
	for _, path := range []string{"/api/mcp/tokens", "/api/accounts", "/api/webhooks", "/api/auth/totp/start", "/api/auth/sessions/revoke-all"} {
		response(t, apiCall(s, "POST", path, "", token, "{}"), 403)
	}
}

func TestV12RevokeConcurrentWrites(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	token := nativeLogin(t, s)
	id := response(t, apiCall(s, "GET", "/api/auth/me", "", token, ""), 200)["session_id"].(string)
	path := "/api/auth/sessions/" + id
	f.call(s, "DELETE", path, web, "", 403)
	f.call(s, "POST", "/api/auth/reauth", web, reauthBody, 200)
	response(t, apiCall(s, "POST", "/api/auth/reauth", "", token, reauthBody), 200)
	race := func(token, method, path string) {
		start := make(chan struct{})
		done := make(chan int, 4)
		for range 4 {
			go func() { <-start; done <- apiCall(s, "POST", "/api/mcp/tokens", "", token, `{"name":"test"}`).Code }()
		}
		close(start)
		f.call(s, method, path, web, "{}", 200)
		for range 4 {
			if code := <-done; code != 401 && code != 201 {
				t.Fatalf("racing write %d", code)
			}
		}
		response(t, apiCall(s, "POST", "/api/mcp/tokens", "", token, `{"name":"test"}`), 401)
	}
	race(token, "DELETE", path)
	f.call(s, "GET", "/api/auth/me", web, "", 200)
	token = nativeLogin(t, s)
	response(t, apiCall(s, "POST", "/api/auth/reauth", "", token, reauthBody), 200)
	race(token, "POST", "/api/auth/sessions/revoke-all")
	f.call(s, "GET", "/api/auth/me", web, "", 401)
}

func TestV12EnrollmentRecoveryAndReplay(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	web := f.login(s, "first-password")
	other := nativeLogin(t, s)
	f.call(s, "POST", "/api/auth/reauth", web, reauthBody, 200)
	post := func(action, body string, want int) map[string]any {
		return response(t, f.call(s, "POST", "/api/auth/totp/"+action, web, body, want), want)
	}
	start := post("start", "{}", 200)
	secret := start["secret_base32"].(string)
	otp := func() string {
		v, err := auth.GenerateTOTP(secret, f.now)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	codes := post("confirm", fmt.Sprintf(`{"enrollment_id":%q,"totp_code":%q}`, start["enrollment_id"], otp()), 200)["recovery_codes"].([]any)
	if len(codes) != 8 {
		t.Fatal("expected eight codes")
	}
	response(t, apiCall(s, "GET", "/api/auth/me", "", other, ""), 401)
	login := func(extra string, want int) map[string]any {
		return response(t, apiCall(s, "POST", "/api/mobile/auth/login", "", "", strings.TrimSuffix(nativeBody, "}")+extra+"}"), want)
	}
	wrong := response(t, apiCall(s, "POST", "/api/mobile/auth/login", "", "", strings.Replace(nativeBody, "first-password", "wrong", 1)), 401)
	if wrong["totp_required"] != nil || wrong["code"] != "invalid_credentials" {
		t.Fatal("factor disclosed")
	}
	if login("", 401)["code"] != "totp_required" || login(fmt.Sprintf(`,"totp_code":%q`, otp()), 401)["code"] != "totp_invalid" {
		t.Fatal("challenge or replay")
	}
	recoverWith := fmt.Sprintf(`,"recovery_code":%q`, strings.ToLower(strings.ReplaceAll(codes[0].(string), "-", "")))
	result := login(recoverWith, 200)
	if result["totp_enabled"] != true || result["remaining_recovery_codes"] != float64(7) || result["recovery_code_used"] != true {
		t.Fatal("recovery disabled TOTP")
	}
	login(recoverWith, 401)
	f.now = f.now.Add(time.Minute)
	next := post("recovery-codes", fmt.Sprintf(`{"totp_code":%q}`, otp()), 200)["recovery_codes"].([]any)
	login(fmt.Sprintf(`,"recovery_code":%q`, codes[1]), 401)
	post("disable", fmt.Sprintf(`{"recovery_code":%q}`, next[0]), 200)
	response(t, apiCall(s, "GET", "/api/auth/me", "", result["token"].(string), ""), 401)
	login("", 200)
}

func TestV12UpgradeLegacyCookiePKCEAndPAT(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	q := f.store.DB()
	// v12 is strictly additive. Remove only its empty tables in this disposable fixture.
	if _, err := q.Exec("DROP TABLE sessions; DROP TABLE totp_recovery_codes; DROP TABLE auth_audit_logs; DELETE FROM schema_migrations WHERE version=12"); err != nil {
		t.Fatal(err)
	}
	state, _ := s.factor.read()
	sign := func() string {
		raw, _, err := s.sessions.SignEpoch("admin", state.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		return "mailhub_session=" + raw
	}
	old, other := sign(), sign()
	loggedOut, jti, _ := s.sessions.SignEpoch("admin", state.Epoch)
	if err := db.RevokeSession(t.Context(), q, jti.Nonce, time.Unix(jti.ExpiresAt, 0)); err != nil {
		t.Fatal(err)
	}
	pats := []string{"mh_pat_" + strings.Repeat("a", 64), "mh_pat_" + strings.Repeat("b", 64)}
	for i, raw := range pats {
		prefix := raw[:15]
		if i == 1 {
			prefix = ""
		}
		if err := db.CreateMCPToken(t.Context(), q, &db.MCPToken{Name: fmt.Sprint(i), TokenHash: mcp.HashToken(raw), TokenPrefix: prefix, ScopesJSON: `["read"]`, AccountScopesJSON: "[]", Enabled: true, CreatedAt: f.now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var integrity, sealed string
	var issues int
	if q.QueryRow("PRAGMA integrity_check").Scan(&integrity) != nil || integrity != "ok" || q.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&issues) != nil || issues != 0 || q.QueryRow("SELECT sealed FROM web_authenticator").Scan(&sealed) != nil || sealed != state.sealed {
		t.Fatal("migration integrity")
	}
	s = f.open()
	f.call(s, "GET", "/api/auth/me", "mailhub_session="+loggedOut, "", 401)
	f.call(s, "GET", "/api/auth/me", old, "", 200)
	ios := f.mobileSession(s, old)
	if !strings.HasPrefix(ios, "mailhub_session=lr_web_") {
		t.Fatal("PKCE cookie")
	}
	for _, raw := range pats {
		r := httptest.NewRequest("GET", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		if _, ok := s.mcpServer.AuthenticatePAT(r); !ok {
			t.Fatal("legacy PAT rejected")
		}
	}
	list := response(t, f.call(s, "GET", "/api/mcp/tokens", old, "", 200), 200)
	if len(list["tokens"].([]any)) != 2 || !strings.Contains(fmt.Sprint(list), "mh_pat_***") {
		t.Fatal("legacy list")
	}
	w := f.call(s, "POST", "/api/auth/reauth", old, reauthBody, 200)
	upgraded := w.Result().Cookies()[0]
	if upgraded.MaxAge != 7*86400 || !strings.HasPrefix(upgraded.Value, "lr_web_") {
		t.Fatal("upgrade cookie")
	}
	f.call(s, "GET", "/api/auth/me", old, "", 401)
	f.call(s, "POST", "/api/auth/sessions/revoke-all", upgraded.Name+"="+upgraded.Value, "{}", 200)
	for _, cookie := range []string{ios, other} {
		f.call(s, "GET", "/api/auth/me", cookie, "", 401)
	}
}

func TestV12BatchFlags(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	token := nativeLogin(t, s)
	web := f.login(s, "first-password")
	acc := &db.Account{Name: "Demo", Email: "demo@example.invalid"}
	if err := db.CreateAccount(t.Context(), f.store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 3 {
		raw := buildMultipartCIDEmail(t, fmt.Sprintf("receipt %d", i), []byte("png"), []byte("pdf"))
		ing, err := s.archive.IngestLocal(t.Context(), archive.IngestRequest{AccountID: acc.ID, Raw: bytes.NewReader(raw)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ing.Message.ID)
	}
	const path = "/api/messages/batch-flags"
	bad := []string{`{"message_ids":[],"is_read":true}`, `{"message_ids":["x"]}`}
	many := []string{}
	for i := range 201 {
		many = append(many, fmt.Sprint(i))
	}
	raw, _ := json.Marshal(many)
	bad = append(bad, `{"is_read":true,"message_ids":`+string(raw)+"}")
	for _, body := range bad {
		response(t, apiCall(s, "POST", path, "", token, body), 400)
	}
	response(t, apiCall(s, "POST", path, web, "", "{}"), 403)
	f.call(s, "POST", path, "", "{}", 401)
	body := fmt.Sprintf(`{"message_ids":[" %s ",%q,"missing"],"is_starred":true,"collect":true}`, ids[0], ids[0])
	result := response(t, apiCall(s, "POST", path, "", token, body), 200)
	if len(result["updated"].([]any)) != 1 || len(result["failed"].([]any)) != 1 {
		t.Fatal("batch partial result")
	}
	response(t, apiCall(s, "POST", path, "", token, body), 200)
	folders, err := db.ListFoldersForMessage(t.Context(), f.store.DB(), ids[0])
	if err != nil || len(folders) != 1 || folders[0].Path != "Collect" {
		t.Fatal("duplicate collect", err)
	}
	response(t, apiCall(s, "POST", path, "", token, fmt.Sprintf(`{"message_ids":[%q],"collect":false}`, ids[0])), 200)
	folders, err = db.ListFoldersForMessage(t.Context(), f.store.DB(), ids[0])
	if err != nil || len(folders) != 0 {
		t.Fatal("remove collect", err)
	}
	f.call(s, "POST", path, web, fmt.Sprintf(`{"message_ids":[%q],"is_read":true}`, ids[0]), 200)
	msg, err := db.GetMessageByID(t.Context(), f.store.DB(), ids[0])
	if err != nil || !msg.IsStarred || !msg.IsRead {
		t.Fatal("partial update")
	}
	for _, value := range []string{"1", "true"} {
		result = response(t, apiCall(s, "GET", "/api/messages?view=inbox&limit=1&offset=1&has_attachment=true&q=receipt&account_id="+acc.ID+"&unread_only="+value, "", token, ""), 200)
		if result["total"] != float64(2) || len(result["items"].([]any)) != 1 {
			t.Fatalf("unread total %v", result["total"])
		}
	}
}

func TestV12SessionListWebThrottleAndPAT(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	start := f.now
	login := f.call(s, "POST", "/api/auth/login", "", `{"username":"admin","password":"first-password"}`, 200)
	cookie := login.Result().Cookies()[0]
	if cookie.MaxAge != 14*86400 || !cookie.HttpOnly || !cookie.Secure {
		t.Fatal("cookie attributes")
	}
	web := cookie.Name + "=" + cookie.Value
	ios := f.mobileSession(s, web)
	token := nativeLogin(t, s)
	list := f.call(s, "GET", "/api/auth/sessions", web, "", 200)
	items := response(t, list, 200)["sessions"].([]any)
	if len(items) != 3 || strings.Contains(list.Body.String(), "token_hash") || strings.Contains(list.Body.String(), token) {
		t.Fatal("session listing")
	}
	var pkce bool
	for _, v := range items {
		row := v.(map[string]any)
		if row["platform"] == "ios" && row["session_kind"] == "web" && row["is_current"] == false {
			pkce = true
		}
	}
	if !pkce {
		t.Fatal("missing legacy iOS session")
	}
	for _, elapsed := range []time.Duration{14 * time.Minute, 15 * time.Minute} {
		f.now = start.Add(elapsed)
		me := response(t, f.call(s, "GET", "/api/auth/me", web, "", 200), 200)
		end := start.Add(7 * day)
		if elapsed >= 15*time.Minute {
			end = end.Add(elapsed)
		}
		if me["expires_at"] != end.UTC().Format(time.RFC3339) {
			t.Fatal("web throttle")
		}
	}
	f.call(s, "POST", "/api/auth/reauth", web, reauthBody, 200)
	create := response(t, f.call(s, "POST", "/api/mcp/tokens", web, `{"name":"automation"}`, 201), 201)
	raw := create["plaintext_token"].(string)
	dto := create["token"].(map[string]any)
	if !strings.HasPrefix(raw, "lr_pat_") || dto["token_prefix"] != raw[:15] || dto["legacy_format"] != false {
		t.Fatal("new token metadata")
	}
	first := f.now
	for _, sec := range []int{0, 59, 60} {
		f.now = first.Add(time.Duration(sec) * time.Second)
		r := httptest.NewRequest("GET", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		if _, ok := s.mcpServer.AuthenticatePAT(r); !ok {
			t.Fatal("new PAT rejected")
		}
		var used string
		want := first
		if sec == 60 {
			want = f.now
		}
		if err := f.store.DB().QueryRow("SELECT last_used_at FROM mcp_tokens WHERE id=?", dto["id"]).Scan(&used); err != nil || used != db.FormatTime(want) {
			t.Fatal("PAT last use throttle", err)
		}
	}
	f.call(s, "DELETE", "/api/mcp/tokens/"+dto["id"].(string), web, "", 200)
	var events string
	if err := f.store.DB().QueryRow("SELECT group_concat(event||actor_id||session_id||target_id||user_agent||ip||error_code) FROM auth_audit_logs").Scan(&events); err != nil || !strings.Contains(events, "token_create") || !strings.Contains(events, "token_revoke") {
		t.Fatal("missing audit", err)
	}
	for _, secret := range []string{raw, token, cookie.Value, "first-password"} {
		if strings.Contains(events, secret) {
			t.Fatal("audit leaked credential")
		}
	}
	f.call(s, "POST", "/api/auth/logout", ios, "{}", 200)
}

func TestV12LoginFailureRollsBackFactor(t *testing.T) {
	f := newSessionFixture(t)
	f.totp = randomBase32()
	s := f.open()
	otp, err := auth.GenerateTOTP(f.totp, f.now)
	if err != nil {
		t.Fatal(err)
	}
	login := strings.TrimSuffix(nativeBody, "}") + fmt.Sprintf(`,"totp_code":%q}`, otp)
	if _, err = f.store.DB().Exec("CREATE TRIGGER fail_issue BEFORE INSERT ON sessions BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	response(t, apiCall(s, "POST", "/api/mobile/auth/login", "", "", login), 503)
	if _, err = f.store.DB().Exec("DROP TRIGGER fail_issue"); err != nil {
		t.Fatal(err)
	}
	response(t, apiCall(s, "POST", "/api/mobile/auth/login", "", "", login), 200)
	response(t, apiCall(s, "POST", "/api/mobile/auth/login", "", "", login), 401)
}

func TestV12ManualSyncWithoutReauth(t *testing.T) {
	f := newSessionFixture(t)
	s := f.open()
	acc := &db.Account{Name: "Demo", Email: "demo@example.invalid", SyncStatus: "idle"}
	if err := db.CreateAccount(t.Context(), f.store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	path := "/api/accounts/" + acc.ID
	web := f.login(s, "first-password")
	for _, cookie := range []string{web, f.mobileSession(s, web)} {
		f.call(s, "POST", path+"/sync", cookie, "{}", 202)
		for _, op := range []struct{ method, path string }{
			{"POST", "/api/accounts"},
			{"PUT", path},
			{"DELETE", path},
		} {
			w := f.call(s, op.method, op.path, cookie, "{}", 403)
			if response(t, w, 403)["code"] != "reauth_required" {
				t.Fatalf("%s %s did not require reauthentication", op.method, op.path)
			}
		}
	}
}
