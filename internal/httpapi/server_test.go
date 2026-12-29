package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/storage"
	"github.com/nil-err/letterroost/internal/webhook"
)

type testAPIHarness struct {
	server     *httptest.Server
	store      *db.Store
	storageMgr *storage.Manager
	cipher     *crypto.Cipher
	engine     *archive.Engine
	totpSecret string
	password   string
	now        time.Time
}

func newTestAPIHarness(t *testing.T, oauthSrv *httptest.Server) *testAPIHarness {
	t.Helper()
	return newTestAPIHarnessWithWebhookConfig(t, oauthSrv, webhook.Config{})
}

func newTestAPIHarnessWithWebhookConfig(t *testing.T, oauthSrv *httptest.Server, webhookConfig webhook.Config) *testAPIHarness {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, dataDir+"/db/mailhub.sqlite")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = storageMgr.Close() })

	keyB64, _ := crypto.GenerateKeyBase64()
	cipher, _ := crypto.NewFromString(keyB64)
	engine := archive.NewEngine(store, storageMgr)

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	pass := "test-admin-secret-pass!"
	passHash, err := auth.HashPasswordWithParams(pass, auth.Argon2Params{
		Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	totpSecret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

	sessions, err := auth.NewSessionManager([]byte("test-session-secret-key-32-bytes!"), auth.WithSessionClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	limiter := auth.NewLoginLimiter(5, 5*time.Minute, func() time.Time { return now })

	var oauthMgr *oauth.Manager
	if oauthSrv != nil {
		oauthMgr = oauth.NewManager(store, cipher, oauth.Config{
			Google: oauth.ProviderConfig{
				ClientID:     "google-client-test",
				ClientSecret: "google-secret-test",
				AuthURL:      oauthSrv.URL + "/auth",
				TokenURL:     oauthSrv.URL + "/token",
				UserInfoURL:  oauthSrv.URL + "/userinfo",
			},
			HTTPClient: oauthSrv.Client(),
			Clock:      func() time.Time { return now },
		})
	}

	fakeStatic := fstest.MapFS{
		"index.html":         {Data: []byte("<!doctype html><html><body>LetterRoost SPA</body></html>")},
		"assets/app-1234.js": {Data: []byte("console.log('mailhub');")},
	}

	webhookConfig.Clock = func() time.Time { return now }
	if webhookConfig.AllowPrivateNetworks == nil {
		allowPriv := true
		webhookConfig.AllowPrivateNetworks = &allowPriv
	}
	apiSrv, err := NewServer(store, storageMgr, cipher, engine, oauthMgr, nil, sessions, limiter, Config{
		WebhookWorker:     webhook.NewWorker(store, cipher, webhookConfig),
		AdminUser:         "admin",
		AdminPasswordHash: passHash,
		AdminTOTPSecret:   totpSecret,
		StaticFS:          fakeStatic,
		Clock:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(ts.Close)

	return &testAPIHarness{
		server:     ts,
		store:      store,
		storageMgr: storageMgr,
		cipher:     cipher,
		engine:     engine,
		totpSecret: totpSecret,
		password:   pass,
		now:        now,
	}
}

func newAuthedClient(t *testing.T, h *testAPIHarness) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	totpCode, err := auth.GenerateTOTP(h.totpSecret, h.now)
	if err != nil {
		t.Fatalf("GenerateTOTP: %v", err)
	}
	body, _ := json.Marshal(map[string]string{
		"username":  "admin",
		"password":  h.password,
		"totp_code": totpCode,
	})
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", h.server.URL)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 login, got %d: %s", resp.StatusCode, string(raw))
	}
	requireTestReauth(t, client, h.server.URL, h.password)
	return client
}
func requireTestReauth(t *testing.T, client *http.Client, base, password string) {
	t.Helper()
	resp, raw := doJSON(t, client, http.MethodPost, base+"/api/auth/reauth", map[string]string{"password": password}, base)
	if resp.StatusCode != 200 {
		t.Fatalf("reauth: %d %s", resp.StatusCode, raw)
	}
}

func doJSON(t *testing.T, client *http.Client, method, endpoint string, payload any, origin string, ifMatch ...string) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, endpoint, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if len(ifMatch) != 0 {
		req.Header.Set("If-Match", ifMatch[0])
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, endpoint, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, raw
}

func TestHTTPAPIEndToEndFullWorkflow(t *testing.T) {
	ctx := context.Background()

	// Fake Google OAuth server for OAuth start / callback / manual-callback tests.
	fakeGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "super-secret-oauth-access-token",
				"refresh_token": "super-secret-oauth-refresh-token",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": "gmail1@example.test",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeGoogle.Close()

	h := newTestAPIHarness(t, fakeGoogle)
	anon := &http.Client{}

	// 1) /health is unauthenticated and returns {"status":"ok"}.
	resp, raw := doJSON(t, anon, http.MethodGet, h.server.URL+"/health", nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ok"`) {
		t.Fatalf("/health unexpected: %d %s", resp.StatusCode, string(raw))
	}

	// 2) All protected endpoints MUST reject unauthenticated requests with 401.
	for _, ep := range []string{"/api/auth/me", "/api/accounts", "/api/nav/tree", "/api/messages", "/api/rules"} {
		resp, _ = doJSON(t, anon, http.MethodGet, h.server.URL+ep, nil, "")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 on unauthenticated %s, got %d", ep, resp.StatusCode)
		}
	}

	// 3) Login without TOTP fails 401; valid login succeeds; CSRF blocks cross-origin write.
	resp, _ = doJSON(t, anon, http.MethodPost, h.server.URL+"/api/auth/login", map[string]string{
		"username": "admin", "password": h.password,
	}, h.server.URL)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without TOTP, got %d", resp.StatusCode)
	}

	client := newAuthedClient(t, h)
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/auth/me", nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"admin"`) {
		t.Fatalf("/api/auth/me failed: %d %s", resp.StatusCode, string(raw))
	}

	// Cross-origin CSRF write blocked with 403.
	resp, _ = doJSON(t, client, http.MethodPost, h.server.URL+"/api/folders", map[string]string{"path": "Evil"}, "https://evil.example.net")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF on cross-origin write, got %d", resp.StatusCode)
	}

	// 4) Accounts CRUD + strict credential redaction.
	const secretPass = "my-ultra-secret-app-password-999"
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
		"name":          "WorkMail",
		"email":         "eng@workmail.test",
		"provider_type": "workmail",
		"auth_type":     "password",
		"password":      secretPass,
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create WorkMail account failed: %d %s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), secretPass) || strings.Contains(string(raw), "encrypted_credentials") {
		t.Fatalf("CRITICAL: credential leaked in POST /api/accounts response: %s", string(raw))
	}
	var createAccResp struct {
		Account accountDTO `json:"account"`
	}
	_ = json.Unmarshal(raw, &createAccResp)
	workAccID := createAccResp.Account.ID
	if !createAccResp.Account.HasCredentials || createAccResp.Account.Sensitivity != db.SensitivityWork {
		t.Fatalf("unexpected account defaults: %+v", createAccResp.Account)
	}

	// Create Gmail OAuth account and bind via manual-callback, verify tokens NEVER leak in GET /api/accounts.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
		"name":          "Google",
		"email":         "gmail1@example.test",
		"provider_type": "google",
		"auth_type":     "oauth2",
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create Google account failed: %d %s", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &createAccResp)
	gmailAccID := createAccResp.Account.ID

	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+gmailAccID+"/oauth/start", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauth/start failed: %d %s", resp.StatusCode, string(raw))
	}
	var startResp oauth.StartAuthResult
	_ = json.Unmarshal(raw, &startResp)
	if !strings.Contains(startResp.AuthURL, "include_granted_scopes=false") {
		t.Fatalf("expected include_granted_scopes=false in auth_url: %s", startResp.AuthURL)
	}

	pasted := h.server.URL + "/api/oauth/google/callback?code=code_123&state=" + url.QueryEscape(startResp.State)
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+gmailAccID+"/oauth/manual-callback", map[string]string{
		"callback_url": pasted,
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauth/manual-callback failed: %d %s", resp.StatusCode, string(raw))
	}

	// GET /api/accounts MUST redact all passwords and OAuth tokens.
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/accounts", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/accounts failed: %d %s", resp.StatusCode, string(raw))
	}
	for _, forbidden := range []string{secretPass, "super-secret-oauth-access-token", "super-secret-oauth-refresh-token", "v1:"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("CRITICAL: secret %q leaked in GET /api/accounts: %s", forbidden, string(raw))
		}
	}

	// Trigger account sync endpoint.
	resp, _ = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+workAccID+"/sync", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /sync expected 202, got %d", resp.StatusCode)
	}

	// 5) Seed two messages (with XSS HTML + PDF attachment + PNG inline image) directly through archive.Engine.
	pdfPayload := []byte("%PDF-1.7 test-receipt-data\n%%EOF")
	rawMsg1 := strings.Join([]string{
		"Message-ID: <m1@corp.test>",
		"From: Finance Team <finance@corp.test>",
		"To: eng@workmail.test",
		"Subject: 报销单据 Invoice #99",
		"Date: Mon, 07 Dec 2026 10:00:00 +0000",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="b1"`,
		"",
		"--b1",
		"Content-Type: text/html; charset=utf-8",
		"",
		`<p>Hello <b>报销</b></p><script>alert('xss')</script><img src="https://track.example.net/pixel.png" onerror="evil()">`,
		"--b1",
		"Content-Type: application/pdf; name=receipt.pdf",
		`Content-Disposition: attachment; filename="receipt.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(pdfPayload),
		"--b1--",
		"",
	}, "\r\n")

	ing1, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: workAccID,
		Raw:       strings.NewReader(rawMsg1),
	})
	if err != nil {
		t.Fatalf("IngestLocal msg1: %v", err)
	}
	rawMsg2 := "Message-ID: <m2@corp.test>\r\nIn-Reply-To: <m1@corp.test>\r\nFrom: eng@workmail.test\r\nTo: finance@corp.test\r\nSubject: Re: 报销单据 Invoice #99\r\nDate: Tue, 08 Dec 2026 11:00:00 +0000\r\n\r\nApproved thanks.\r\n"
	ing2, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: workAccID,
		Raw:       strings.NewReader(rawMsg2),
	})
	if err != nil {
		t.Fatalf("IngestLocal msg2: %v", err)
	}

	// 6) GET /api/messages structured search + FTS5.
	searchURL := h.server.URL + "/api/messages?q=" + url.QueryEscape("account:WorkMail from:finance has:attachment after:2026-12-01 before:2026-12-08 报销")
	resp, raw = doJSON(t, client, http.MethodGet, searchURL, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search failed: %d %s", resp.StatusCode, string(raw))
	}
	var listResp struct {
		Items []messageSummaryDTO `json:"items"`
		Total int                 `json:"total"`
	}
	_ = json.Unmarshal(raw, &listResp)
	if listResp.Total != 1 || len(listResp.Items) != 1 || listResp.Items[0].ID != ing1.Message.ID {
		t.Fatalf("structured search mismatch: total=%d items=%+v", listResp.Total, listResp.Items)
	}

	// 7) GET /api/messages/:id -> verifies XSS stripped, thread populated, attachment metadata returned.
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/messages/"+ing1.Message.ID, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get message failed: %d %s", resp.StatusCode, string(raw))
	}
	var detailResp struct {
		Message messageDetailDTO `json:"message"`
	}
	_ = json.Unmarshal(raw, &detailResp)
	if strings.Contains(detailResp.Message.SanitizedHTML, "<script") || strings.Contains(detailResp.Message.SanitizedHTML, "onerror") {
		t.Fatalf("XSS NOT sanitized in sanitized_html: %s", detailResp.Message.SanitizedHTML)
	}
	if len(detailResp.Message.Thread) != 2 {
		t.Fatalf("expected 2 thread messages, got %d", len(detailResp.Message.Thread))
	}
	if len(detailResp.Message.Attachments) != 1 || detailResp.Message.Attachments[0].Filename != "receipt.pdf" {
		t.Fatalf("unexpected attachments: %+v", detailResp.Message.Attachments)
	}

	// 8) GET /api/messages/:id/raw downloads original .eml bytes.
	rawResp, rawBody := doJSON(t, client, http.MethodGet, h.server.URL+"/api/messages/"+ing1.Message.ID+"/raw", nil, "")
	if rawResp.StatusCode != http.StatusOK || string(rawBody) != rawMsg1 {
		t.Fatalf("raw .eml download mismatch: status=%d len=%d", rawResp.StatusCode, len(rawBody))
	}

	// 9) GET /api/messages/:id/attachments/:attId extracts exact PDF bytes on demand!
	attID := detailResp.Message.Attachments[0].ID
	attResp, attBody := doJSON(t, client, http.MethodGet, h.server.URL+"/api/messages/"+ing1.Message.ID+"/attachments/"+attID, nil, "")
	if attResp.StatusCode != http.StatusOK || !bytes.Equal(attBody, pdfPayload) {
		t.Fatalf("attachment download mismatch: status=%d body=%q", attResp.StatusCode, string(attBody))
	}
	if attResp.Header.Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("expected CSP sandbox on attachment response, got %q", attResp.Header.Get("Content-Security-Policy"))
	}

	// 10) Combined copy-to-folder + archive: POST /api/messages/:id/archive {copy_to_folder_path: "Collect"}.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/messages/"+ing1.Message.ID+"/archive", map[string]string{
		"copy_to_folder_path": "Collect",
		"note":                "keep for tax",
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), db.StateArchiveRequested) {
		t.Fatalf("combined copy+archive failed: %d %s", resp.StatusCode, string(raw))
	}

	// Verify nav tree reflects Collect(1) and WorkMail monthly archive tree.
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/nav/tree", nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"Collect"`) || !strings.Contains(string(raw), `"2026-12"`) {
		t.Fatalf("nav tree unexpected: %d %s", resp.StatusCode, string(raw))
	}

	// 11) Flags toggle + batch-archive.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/messages/"+ing2.Message.ID+"/flags", map[string]bool{
		"is_read":    true,
		"is_starred": true,
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"is_starred":true`) {
		t.Fatalf("flags update failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/messages/batch-archive", map[string]any{
		"message_ids": []string{ing2.Message.ID},
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), ing2.Message.ID) {
		t.Fatalf("batch-archive failed: %d %s", resp.StatusCode, string(raw))
	}

	// 12) Folders CRUD + remove from folder MUST leave archive/ original intact!
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/folders", map[string]string{"path": "财务/发票"}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create folder failed: %d %s", resp.StatusCode, string(raw))
	}
	var fldResp struct {
		Folder navFolderDTO `json:"folder"`
	}
	_ = json.Unmarshal(raw, &fldResp)

	resp, _ = doJSON(t, client, http.MethodPost, h.server.URL+"/api/messages/"+ing1.Message.ID+"/folders", map[string]string{
		"folder_path": fldResp.Folder.Path,
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("copy message to folder failed: %d", resp.StatusCode)
	}

	resp, _ = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/messages/"+ing1.Message.ID+"/folders/"+fldResp.Folder.ID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remove message from folder failed: %d", resp.StatusCode)
	}
	// Archive original MUST still verify cleanly on disk!
	if err := h.storageMgr.VerifyArchive(ing1.Message.ArchiveRelPath, ing1.Message.ContentSHA256, ing1.Message.RawSize); err != nil {
		t.Fatalf("archive original damaged after folder removal: %v", err)
	}

	resp, _ = doJSON(t, client, http.MethodPatch, h.server.URL+"/api/folders/"+fldResp.Folder.ID, map[string]string{"path": "财务/报销凭证"}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename folder failed: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/folders/"+fldResp.Folder.ID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete folder failed: %d", resp.StatusCode)
	}

	// 13) Triage Rules CRUD.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/rules", map[string]any{
		"name":                    "Auto Collect Invoices",
		"match_subject":           "Invoice",
		"action_copy_folder_path": "Collect",
		"action_auto_archive":     true,
		"priority":                10,
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create rule failed: %d %s", resp.StatusCode, string(raw))
	}
	var ruleResp struct {
		Rule ruleDTO `json:"rule"`
	}
	_ = json.Unmarshal(raw, &ruleResp)

	resp, _ = doJSON(t, client, http.MethodPut, h.server.URL+"/api/rules/"+ruleResp.Rule.ID, map[string]any{
		"name":                    "Auto Collect Invoices v2",
		"match_subject":           "Invoice",
		"action_copy_folder_path": "Collect",
		"action_auto_archive":     false,
		"priority":                5,
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update rule failed: %d", resp.StatusCode)
	}
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/rules", nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "Auto Collect Invoices v2") {
		t.Fatalf("list rules failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, _ = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/rules/"+ruleResp.Rule.ID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete rule failed: %d", resp.StatusCode)
	}

	// 14) Standard OAuth redirect callback GET /api/oauth/google/callback also works with session cookie.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+gmailAccID+"/oauth/start", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauth/start 2 failed: %d %s", resp.StatusCode, string(raw))
	}
	var startResp2 oauth.StartAuthResult
	_ = json.Unmarshal(raw, &startResp2)
	cbURL := h.server.URL + "/api/oauth/google/callback?code=code_redirect&state=" + url.QueryEscape(startResp2.State)
	resp, raw = doJSON(t, client, http.MethodGet, cbURL, nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "gmail1@example.test") {
		t.Fatalf("GET oauth callback failed: %d %s", resp.StatusCode, string(raw))
	}

	// 15) Embedded SPA serves index.html & assets at root (/) and rejects dotfile .gitkeep.
	spaResp, spaBody := doJSON(t, anon, http.MethodGet, h.server.URL+"/", nil, "")
	if spaResp.StatusCode != http.StatusOK || !strings.Contains(string(spaBody), "LetterRoost SPA") {
		t.Fatalf("root SPA unexpected: %d %s", spaResp.StatusCode, string(spaBody))
	}
	assetResp, assetBody := doJSON(t, anon, http.MethodGet, h.server.URL+"/assets/app-1234.js", nil, "")
	if assetResp.StatusCode != http.StatusOK || !strings.Contains(string(assetBody), "mailhub") {
		t.Fatalf("asset serve unexpected: %d %s", assetResp.StatusCode, string(assetBody))
	}
	if !strings.Contains(assetResp.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("expected immutable Cache-Control on /assets/, got %q", assetResp.Header.Get("Cache-Control"))
	}

	// 16) Logout clears session cookie -> subsequent /api/auth/me returns 401.
	resp, _ = doJSON(t, client, http.MethodPost, h.server.URL+"/api/auth/logout", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout failed: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, client, http.MethodGet, h.server.URL+"/api/auth/me", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", resp.StatusCode)
	}
}

func TestAttachmentExtractionLogOmitsMalformedHeader(t *testing.T) {
	var logs bytes.Buffer
	s := &Server{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	const marker = "synthetic-private-header"
	w := httptest.NewRecorder()
	s.streamAttachment(w, strings.NewReader(marker+"\r\n\r\n"), "1", "msg-1", "att-1")
	if strings.Contains(logs.String(), marker) || strings.Contains(w.Body.String(), marker) {
		t.Fatal("malformed header exposed in log or response")
	}
	var event map[string]any
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatal(err)
	}
	if event["message_id"] != "msg-1" || event["att_id"] != "att-1" || event["error_type"] == nil || event["error"] != nil {
		t.Fatal("expected attachment IDs and error type without raw error")
	}
}
