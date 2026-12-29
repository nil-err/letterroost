package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/storage"
)

// P0-3 Regression: Account with archived messages MUST NOT cascade-delete DB records;
// DELETE returns 409 Conflict, POST /disable clears credentials while preserving messages, FTS5, and folder_items.
// Empty accounts (0 messages) CAN be physically deleted.
func TestP03DeleteAccountBlockedWithHistoryAndDisablePreservesArchives(t *testing.T) {
	ctx := context.Background()
	h := newTestAPIHarness(t, nil)
	client := newAuthedClient(t, h)

	// Create two accounts: one with archived history + Collect link, one empty.
	resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
		"name":          "QQMail",
		"email":         "owner@qq.test",
		"provider_type": "qqmail",
		"auth_type":     "password",
		"password":      "qq-secret-pass",
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create QQMail: %d %s", resp.StatusCode, string(raw))
	}
	var accResp struct {
		Account accountDTO `json:"account"`
	}
	_ = json.Unmarshal(raw, &accResp)
	accWithHistory := accResp.Account.ID

	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
		"name":          "EmptyAcc",
		"email":         "empty@example.test",
		"provider_type": "generic",
		"imap_host":     "imap.empty.test",
		"auth_type":     "password",
		"password":      "empty-pass",
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create EmptyAcc: %d %s", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &accResp)
	emptyAccID := accResp.Account.ID

	// Ingest a message and copy it to Collect.
	ing, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: accWithHistory,
		Raw: strings.NewReader(
			"Message-ID: <p03@qq.test>\r\nFrom: bank@example.com\r\nTo: owner@qq.test\r\nSubject: 重要历史账单保留测试\r\nDate: Tue, 08 Dec 2026 09:00:00 +0000\r\n\r\n包含不可丢失的历史正文关键字 ArchivePreservedToken。\r\n",
		),
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}
	if _, err := h.engine.CopyToFolder(ctx, ing.Message.ID, "Collect", "must keep"); err != nil {
		t.Fatalf("CopyToFolder: %v", err)
	}

	// 1) Hard DELETE on account with archived messages MUST be rejected with 409 Conflict.
	resp, raw = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/accounts/"+accWithHistory, nil, h.server.URL)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict deleting account with history, got %d: %s", resp.StatusCode, string(raw))
	}

	// 2) POST /api/accounts/{id}/disable stops sync, clears credentials, sets sync_status=disabled,
	//    and keeps messages + FTS5 + folder_items completely intact!
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+accWithHistory+"/disable", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /disable failed: %d %s", resp.StatusCode, string(raw))
	}
	reloadedAcc, err := db.GetAccountByID(ctx, h.store.DB(), accWithHistory)
	if err != nil {
		t.Fatalf("account shell must still exist after disable: %v", err)
	}
	if reloadedAcc.SyncStatus != "disabled" || reloadedAcc.EncryptedCredentials != "" {
		t.Fatalf("expected disabled status and empty credentials, got status=%q hasCreds=%v",
			reloadedAcc.SyncStatus, reloadedAcc.EncryptedCredentials != "")
	}

	// Verify messages, FTS5 full-text index, and folder_items all survived untouched!
	if _, err := db.GetMessageByID(ctx, h.store.DB(), ing.Message.ID); err != nil {
		t.Fatalf("archived message lost after disable: %v", err)
	}
	ftsRes, err := db.SearchMessages(ctx, h.store.DB(), db.SearchFilter{Query: "ArchivePreservedToken"})
	if err != nil || len(ftsRes) != 1 || ftsRes[0].ID != ing.Message.ID {
		t.Fatalf("FTS5 search record lost after disable: len=%d err=%v", len(ftsRes), err)
	}
	fls, err := db.ListFoldersForMessage(ctx, h.store.DB(), ing.Message.ID)
	if err != nil || len(fls) != 1 || fls[0].Path != "Collect" {
		t.Fatalf("folder_items link lost after disable: %+v err=%v", fls, err)
	}

	// 3) Empty account (0 messages) CAN be physically deleted cleanly.
	resp, raw = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/accounts/"+emptyAccID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 deleting empty account, got %d: %s", resp.StatusCode, string(raw))
	}
	if _, err := db.GetAccountByID(ctx, h.store.DB(), emptyAccID); err != db.ErrNotFound {
		t.Fatalf("expected empty account deleted, got err=%v", err)
	}
}

// P0-4 Regression: PUT /api/accounts/:id MUST forbid changing email/imap_host/provider_type
// when archived messages exist (409 Conflict), and MUST bump remote_binding_gen + reset cursors when empty.
func TestP04AccountIdentityRebindForbiddenWithHistoryAndBumpsGenWhenEmpty(t *testing.T) {
	ctx := context.Background()
	h := newTestAPIHarness(t, nil)
	client := newAuthedClient(t, h)

	resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
		"name":          "WorkBox",
		"email":         "old@workmail.test",
		"provider_type": "workmail",
		"imap_host":     "imap.office.example.org",
		"auth_type":     "password",
		"password":      "pass-1",
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create WorkBox: %d %s", resp.StatusCode, string(raw))
	}
	var accResp struct {
		Account accountDTO `json:"account"`
	}
	_ = json.Unmarshal(raw, &accResp)
	accID := accResp.Account.ID

	// Before any messages exist: rebinding email is allowed AND bumps remote_binding_gen (1 -> 2) + resets cursors + clears old creds.
	accDB, _ := db.GetAccountByID(ctx, h.store.DB(), accID)
	accDB.UIDValidity = 555
	accDB.LastUID = 99
	_ = db.UpdateAccount(ctx, h.store.DB(), accDB)

	resp, raw = doJSON(t, client, http.MethodPut, h.server.URL+"/api/accounts/"+accID, map[string]any{
		"email": "rebound@workmail.test",
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected empty account rebind 200, got %d: %s", resp.StatusCode, string(raw))
	}
	accAfterEmptyRebind, _ := db.GetAccountByID(ctx, h.store.DB(), accID)
	if accAfterEmptyRebind.RemoteBindingGen != 2 || accAfterEmptyRebind.LastUID != 0 || accAfterEmptyRebind.UIDValidity != 0 || accAfterEmptyRebind.EncryptedCredentials != "" {
		t.Fatalf("empty rebind did not bump gen / reset cursors / clear stale creds: gen=%d uid=%d uv=%d creds=%q",
			accAfterEmptyRebind.RemoteBindingGen, accAfterEmptyRebind.LastUID, accAfterEmptyRebind.UIDValidity, accAfterEmptyRebind.EncryptedCredentials)
	}

	// Now ingest a message into WorkBox.
	if _, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: accID,
		Raw:       strings.NewReader("Message-ID: <p04@corp.test>\r\nFrom: a@corp.test\r\nTo: rebound@workmail.test\r\nSubject: History\r\nDate: Tue, 08 Dec 2026 09:00:00 +0000\r\n\r\nHello\r\n"),
	}); err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}

	// Attempting to change email, imap_host, OR provider_type MUST fail with 409 Conflict!
	for _, attempt := range []map[string]any{
		{"email": "different@other.test"},
		{"imap_host": "imap.other.test"},
		{"provider_type": "qqmail"},
	} {
		resp, raw = doJSON(t, client, http.MethodPut, h.server.URL+"/api/accounts/"+accID, attempt, h.server.URL)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 Conflict for identity change %v, got %d: %s", attempt, resp.StatusCode, string(raw))
		}
	}

	// Non-identity update (e.g. archive_trigger + password rotation) still succeeds.
	resp, raw = doJSON(t, client, http.MethodPut, h.server.URL+"/api/accounts/"+accID, map[string]any{
		"archive_trigger": "auto",
		"password":        "rotated-pass-2",
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected non-identity PUT to succeed, got %d: %s", resp.StatusCode, string(raw))
	}
}

// P1-2 Regression: Dual-entry OAuth flows:
//  1. Without MAILHUB_PUBLIC_BASE_URL, /mail/ prefix is preserved in redirect_uri & return link.
//  2. With MAILHUB_PUBLIC_BASE_URL, intranet /mail/ start -> cookie-free public callback succeeds (no 401),
//     returns safe link to intranet /mail/ entry, and rejects replayed/expired states & cross-origin return_base_url.
func TestP12DualEntryOAuthPrefixAndCookieFreePublicCallback(t *testing.T) {
	ctx := context.Background()

	fakeGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "synthetic-p12-access",
				"refresh_token": "fixture-refresh-" + t.Name(),
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"email": "g-p12@example.test"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeGoogle.Close()

	// --- Scenario A: No MAILHUB_PUBLIC_BASE_URL, Caddy /mail/ prefix preserved ---
	hNoPublic := newTestAPIHarness(t, fakeGoogle)
	clientA := newAuthedClient(t, hNoPublic)

	resp, raw := doJSON(t, clientA, http.MethodPost, hNoPublic.server.URL+"/api/accounts", map[string]any{
		"name": "Google-Prefix", "email": "g-p12@example.test", "provider_type": "google", "auth_type": "oauth2",
	}, hNoPublic.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create Google-Prefix: %d %s", resp.StatusCode, string(raw))
	}
	var accResp struct {
		Account accountDTO `json:"account"`
	}
	_ = json.Unmarshal(raw, &accResp)
	accA := accResp.Account.ID

	// Evil cross-origin return_base_url MUST be rejected 400!
	resp, _ = doJSON(t, clientA, http.MethodPost, hNoPublic.server.URL+"/api/accounts/"+accA+"/oauth/start", map[string]string{
		"return_base_url": "https://evil.example.net/mail",
	}, hNoPublic.server.URL)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for cross-origin return_base_url, got %d", resp.StatusCode)
	}

	// Same-origin /mail prefix MUST be preserved in redirect_uri!
	prefixedBase := hNoPublic.server.URL + "/mail"
	resp, raw = doJSON(t, clientA, http.MethodPost, hNoPublic.server.URL+"/api/accounts/"+accA+"/oauth/start", map[string]string{
		"return_base_url": prefixedBase,
	}, hNoPublic.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauth/start prefixed failed: %d %s", resp.StatusCode, string(raw))
	}
	var startA oauth.StartAuthResult
	_ = json.Unmarshal(raw, &startA)
	wantRedirectA := prefixedBase + "/api/oauth/google/callback"
	if startA.RedirectURI != wantRedirectA {
		t.Fatalf("P1-2 prefix lost: got redirect_uri=%q want=%q", startA.RedirectURI, wantRedirectA)
	}

	// Callback without Accept: application/json renders HTML link pointing back to /mail/#/settings?oauth=ok.
	anonClient := &http.Client{}
	cbReq, _ := http.NewRequest(http.MethodGet, hNoPublic.server.URL+"/api/oauth/google/callback?code=c1&state="+url.QueryEscape(startA.State), nil)
	cbResp, err := anonClient.Do(cbReq)
	if err != nil {
		t.Fatalf("callback A request: %v", err)
	}
	cbHTMLBytes := make([]byte, 4096)
	n, _ := cbResp.Body.Read(cbHTMLBytes)
	_ = cbResp.Body.Close()
	cbHTML := string(cbHTMLBytes[:n])
	if cbResp.StatusCode != http.StatusOK || !strings.Contains(cbHTML, prefixedBase+"/#/settings?oauth=ok") {
		t.Fatalf("callback A unexpected: status=%d html=%s", cbResp.StatusCode, cbHTML)
	}

	// Replay of consumed state MUST be rejected 400!
	replayResp, _ := doJSON(t, anonClient, http.MethodGet, hNoPublic.server.URL+"/api/oauth/google/callback?code=c1&state="+url.QueryEscape(startA.State), nil, "")
	if replayResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on replayed oauth state, got %d", replayResp.StatusCode)
	}

	// --- Scenario B: With MAILHUB_PUBLIC_BASE_URL, intranet /mail/ start -> cookie-free public callback ---
	dataDir := t.TempDir()
	store, _ := db.Open(ctx, dataDir+"/db/mailhub.sqlite")
	defer store.Close()
	storageMgr, _ := storage.NewManager(dataDir)
	defer storageMgr.Close()
	keyB64, _ := crypto.GenerateKeyBase64()
	cipher, _ := crypto.NewFromString(keyB64)
	engine := archive.NewEngine(store, storageMgr)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	passHash, _ := auth.HashPasswordWithParams("pass123!", auth.Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	sessions, _ := auth.NewSessionManager([]byte("p12-session-secret-key-32-bytes!!"), auth.WithSessionClock(func() time.Time { return now }))

	const publicBase = "https://mail.example.org:8443"
	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{
		PublicBaseURL: publicBase,
		Google: oauth.ProviderConfig{
			ClientID:     "google-id-p12",
			ClientSecret: "google-secret-p12",
			AuthURL:      fakeGoogle.URL + "/auth",
			TokenURL:     fakeGoogle.URL + "/token",
			UserInfoURL:  fakeGoogle.URL + "/userinfo",
		},
		HTTPClient: fakeGoogle.Client(),
		Clock:      func() time.Time { return now },
	})
	apiSrv, err := NewServer(store, storageMgr, cipher, engine, oauthMgr, nil, sessions, nil, Config{
		AdminUser:         "admin",
		AdminPasswordHash: passHash,
		PublicBaseURL:     publicBase,
		Clock:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer B: %v", err)
	}
	tsB := httptest.NewServer(apiSrv.Handler())
	defer tsB.Close()

	// Authenticate on intranet origin tsB.
	hB := &testAPIHarness{server: tsB, password: "pass123!", now: now}
	// Login without TOTP on hB:
	factor, _ := apiSrv.factor.read()
	tok, _, _ := sessions.SignEpoch("admin", factor.Epoch)
	authedReq := func(method, urlStr string, body string) *http.Response {
		req, _ := http.NewRequest(method, urlStr, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", hB.server.URL)
		req.AddCookie(&http.Cookie{Name: sessions.CookieName(), Value: tok})
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, urlStr, err)
		}
		return r
	}

	reauth := authedReq("POST", tsB.URL+"/api/auth/reauth", `{"password":"pass123!"}`)
	reauth.Body.Close()
	if reauth.StatusCode != 200 {
		t.Fatalf("reauth %d", reauth.StatusCode)
	}
	tok = reauth.Cookies()[0].Value
	rCreate := authedReq(http.MethodPost, tsB.URL+"/api/accounts", `{"name":"Google-Dual","email":"g-p12@example.test","provider_type":"google","auth_type":"oauth2"}`)
	var accBResp struct {
		Account accountDTO `json:"account"`
	}
	_ = json.NewDecoder(rCreate.Body).Decode(&accBResp)
	_ = rCreate.Body.Close()

	intranetReturn := tsB.URL + "/mail"
	rStart := authedReq(http.MethodPost, tsB.URL+"/api/accounts/"+accBResp.Account.ID+"/oauth/start", `{"return_base_url":"`+intranetReturn+`"}`)
	var startB oauth.StartAuthResult
	_ = json.NewDecoder(rStart.Body).Decode(&startB)
	_ = rStart.Body.Close()

	if startB.RedirectURI != publicBase+"/api/oauth/google/callback" {
		t.Fatalf("expected public redirect_uri %q, got %q", publicBase+"/api/oauth/google/callback", startB.RedirectURI)
	}

	// Simulate Google redirecting browser to public callback domain WITH ZERO SESSION COOKIE!
	pubCBReq, _ := http.NewRequest(http.MethodGet, tsB.URL+"/api/oauth/google/callback?code=c_pub&state="+url.QueryEscape(startB.State), nil)
	pubCBResp, err := anonClient.Do(pubCBReq)
	if err != nil {
		t.Fatalf("public callback without cookie: %v", err)
	}
	buf := make([]byte, 4096)
	bn, _ := pubCBResp.Body.Read(buf)
	_ = pubCBResp.Body.Close()
	pubHTML := string(buf[:bn])
	if pubCBResp.StatusCode != http.StatusOK {
		t.Fatalf("P1-2: cookie-free public OAuth callback MUST NOT return 401; got %d: %s", pubCBResp.StatusCode, pubHTML)
	}
	if !strings.Contains(pubHTML, intranetReturn+"/#/settings?oauth=ok") {
		t.Fatalf("expected callback to link back to intranet %q, got %s", intranetReturn, pubHTML)
	}

	// Verify expired state is strictly rejected (400 Bad Request).
	_ = db.CreateOAuthState(ctx, store.DB(), &db.OAuthState{
		State:        "expired_state_tok",
		AccountID:    accBResp.Account.ID,
		Provider:     "google",
		CodeVerifier: "v",
		RedirectURI:  publicBase + "/api/oauth/google/callback",
		ExpiresAt:    now.Add(-1 * time.Minute),
		CreatedAt:    now.Add(-16 * time.Minute),
	})
	expResp, _ := doJSON(t, anonClient, http.MethodGet, tsB.URL+"/api/oauth/google/callback?code=c_exp&state=expired_state_tok", nil, "")
	if expResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for expired oauth state, got %d", expResp.StatusCode)
	}
}

// Regression:
//  1. GET /api/messages?view=sent&account_id=<id> strictly returns only is_sent=1 messages of that account
//     (excluding other accounts' sent messages and same-account received/inbox messages).
//  2. Combining view=sent&account_id=<id> with keyword & structured q= preserves both AccountID and SentOnly.
//  3. GET /api/nav/tree reports per-account sent_count (including 0-sent accounts) whose sum equals unified.sent.
func TestSentByAccountFilterSearchAndNavTreeCounts(t *testing.T) {
	ctx := context.Background()
	h := newTestAPIHarness(t, nil)
	client := newAuthedClient(t, h)

	createAcc := func(name, email, imapHost string) string {
		t.Helper()
		resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
			"name":          name,
			"email":         email,
			"provider_type": "generic",
			"imap_host":     imapHost,
			"auth_type":     "password",
			"password":      "synthetic-test-pass",
		}, h.server.URL)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create account %s: %d %s", name, resp.StatusCode, string(raw))
		}
		var out struct {
			Account accountDTO `json:"account"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal account %s: %v", name, err)
		}
		return out.Account.ID
	}

	accPersonal := createAcc("Personal A", "alice@example.test", "imap.personal.test")
	accWork := createAcc("Work B", "bob@corp.example.test", "imap.work.test")
	accArchive := createAcc("Archive C", "carol@example.test", "imap.archive.test")

	ingestMsg := func(accountID string, isSent bool, raw string) string {
		t.Helper()
		res, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
			AccountID: accountID,
			IsSent:    isSent,
			Raw:       strings.NewReader(raw),
		})
		if err != nil {
			t.Fatalf("IngestLocal (account=%s isSent=%v): %v", accountID, isSent, err)
		}
		return res.Message.ID
	}

	// Personal A: 1 received inbox message + 2 sent messages.
	_ = ingestMsg(accPersonal, false, strings.Join([]string{
		"Message-ID: <inbox-a1@example.test>",
		"From: partner@example.test",
		"To: alice@example.test",
		"Subject: Inbox BudgetSummaryToken 报销",
		"Date: Tue, 08 Dec 2026 08:00:00 +0000",
		"",
		"Received message with BudgetSummaryToken and 报销.",
		"",
	}, "\r\n"))

	sentA1 := ingestMsg(accPersonal, true, strings.Join([]string{
		"Message-ID: <sent-a1@example.test>",
		"From: alice@example.test",
		"To: partner@example.test",
		"Subject: Quarterly Report Draft",
		"Date: Tue, 08 Dec 2026 09:00:00 +0000",
		"",
		"Outgoing summary with BudgetSummaryToken and 报销单据.",
		"",
	}, "\r\n"))

	sentA2 := ingestMsg(accPersonal, true, strings.Join([]string{
		"Message-ID: <sent-a2@example.test>",
		"From: alice@example.test",
		"To: friend@example.test",
		"Subject: Weekend Dinner Plan",
		"Date: Tue, 08 Dec 2026 10:00:00 +0000",
		"",
		"See you on Saturday evening.",
		"",
	}, "\r\n"))

	// Work B: 1 received inbox message + 1 sent message sharing the same keywords.
	_ = ingestMsg(accWork, false, strings.Join([]string{
		"Message-ID: <inbox-b1@corp.example.test>",
		"From: ops@corp.example.test",
		"To: bob@corp.example.test",
		"Subject: Work Inbox Alert",
		"Date: Tue, 08 Dec 2026 08:30:00 +0000",
		"",
		"Work inbox notice with BudgetSummaryToken.",
		"",
	}, "\r\n"))

	sentB1 := ingestMsg(accWork, true, strings.Join([]string{
		"Message-ID: <sent-b1@corp.example.test>",
		"From: bob@corp.example.test",
		"To: team@corp.example.test",
		"Subject: Work Status Update",
		"Date: Tue, 08 Dec 2026 11:00:00 +0000",
		"",
		"Work outgoing update with BudgetSummaryToken and 报销单据.",
		"",
	}, "\r\n"))

	// Archive C: 1 received message and 0 sent messages.
	_ = ingestMsg(accArchive, false, strings.Join([]string{
		"Message-ID: <inbox-c1@example.test>",
		"From: notices@example.test",
		"To: carol@example.test",
		"Subject: Archive C Notice",
		"Date: Tue, 08 Dec 2026 07:00:00 +0000",
		"",
		"No outgoing messages on this account.",
		"",
	}, "\r\n"))

	// 1) Verify GET /api/nav/tree counts consistency.
	resp, raw := doJSON(t, client, http.MethodGet, h.server.URL+"/api/nav/tree", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/nav/tree failed: %d %s", resp.StatusCode, string(raw))
	}
	var navResp struct {
		Unified  db.UnifiedNavCounts `json:"unified"`
		Accounts []navAccountDTO     `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &navResp); err != nil {
		t.Fatalf("unmarshal nav tree: %v", err)
	}
	if navResp.Unified.Sent != 3 {
		t.Fatalf("expected unified.sent=3, got %d", navResp.Unified.Sent)
	}
	if len(navResp.Accounts) != 3 {
		t.Fatalf("expected 3 accounts in nav tree, got %d", len(navResp.Accounts))
	}
	sentByID := make(map[string]int, len(navResp.Accounts))
	totalByID := make(map[string]int, len(navResp.Accounts))
	sumSent := 0
	for _, acc := range navResp.Accounts {
		sentByID[acc.ID] = acc.SentCount
		totalByID[acc.ID] = acc.TotalCount
		sumSent += acc.SentCount
	}
	if sumSent != navResp.Unified.Sent {
		t.Fatalf("sum(accounts[].sent_count)=%d != unified.sent=%d", sumSent, navResp.Unified.Sent)
	}
	if sentByID[accPersonal] != 2 || sentByID[accWork] != 1 || sentByID[accArchive] != 0 {
		t.Fatalf("unexpected per-account sent_count: %+v", sentByID)
	}
	if totalByID[accPersonal] != 3 || totalByID[accWork] != 2 || totalByID[accArchive] != 1 {
		t.Fatalf("unexpected per-account total_count: %+v", totalByID)
	}

	listIDs := func(query string) (int, []string, []messageSummaryDTO) {
		t.Helper()
		r, b := doJSON(t, client, http.MethodGet, h.server.URL+"/api/messages?"+query, nil, "")
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/messages?%s failed: %d %s", query, r.StatusCode, string(b))
		}
		var out struct {
			Items []messageSummaryDTO `json:"items"`
			Total int                 `json:"total"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("unmarshal list response: %v", err)
		}
		ids := make([]string, len(out.Items))
		for i, item := range out.Items {
			ids[i] = item.ID
		}
		return out.Total, ids, out.Items
	}

	// 2) All Sent across accounts.
	total, ids, items := listIDs("view=sent")
	if total != 3 || len(ids) != 3 {
		t.Fatalf("view=sent expected 3 items, got total=%d ids=%v", total, ids)
	}
	for _, it := range items {
		if !it.IsSent {
			t.Fatalf("view=sent returned non-sent message: %+v", it)
		}
	}

	// 3) Per-account Sent for Personal A -> strictly sentA1 & sentA2 (ordered newest first).
	total, ids, items = listIDs("view=sent&account_id=" + url.QueryEscape(accPersonal))
	if total != 2 || len(ids) != 2 || ids[0] != sentA2 || ids[1] != sentA1 {
		t.Fatalf("view=sent&account_id=PersonalA mismatch: total=%d ids=%v (want [%s %s])", total, ids, sentA2, sentA1)
	}
	for _, it := range items {
		if !it.IsSent || it.AccountID != accPersonal {
			t.Fatalf("unexpected item in Personal A sent view: %+v", it)
		}
	}

	// 4) Per-account Sent for Work B -> strictly sentB1.
	total, ids, _ = listIDs("view=sent&account_id=" + url.QueryEscape(accWork))
	if total != 1 || len(ids) != 1 || ids[0] != sentB1 {
		t.Fatalf("view=sent&account_id=WorkB mismatch: total=%d ids=%v (want [%s])", total, ids, sentB1)
	}

	// 5) Per-account Sent for 0-sent account Archive C -> empty.
	total, ids, _ = listIDs("view=sent&account_id=" + url.QueryEscape(accArchive))
	if total != 0 || len(ids) != 0 {
		t.Fatalf("view=sent&account_id=ArchiveC expected empty, got total=%d ids=%v", total, ids)
	}

	// 6) FTS5 keyword search combined with view=sent&account_id (must not leak inbox or other accounts).
	total, ids, _ = listIDs("view=sent&account_id=" + url.QueryEscape(accPersonal) + "&q=" + url.QueryEscape("BudgetSummaryToken"))
	if total != 1 || len(ids) != 1 || ids[0] != sentA1 {
		t.Fatalf("view=sent&account_id+FTS5 q mismatch: total=%d ids=%v (want [%s])", total, ids, sentA1)
	}

	// 7) Short 2-rune CJK LIKE fallback combined with view=sent&account_id.
	total, ids, _ = listIDs("view=sent&account_id=" + url.QueryEscape(accPersonal) + "&q=" + url.QueryEscape("报销"))
	if total != 1 || len(ids) != 1 || ids[0] != sentA1 {
		t.Fatalf("view=sent&account_id+short CJK q mismatch: total=%d ids=%v (want [%s])", total, ids, sentA1)
	}

	// 8) Structured qualifier to: combined with keyword preserves both AccountID and SentOnly.
	total, ids, _ = listIDs("view=sent&account_id=" + url.QueryEscape(accPersonal) + "&q=" + url.QueryEscape("to:partner@example.test BudgetSummaryToken"))
	if total != 1 || len(ids) != 1 || ids[0] != sentA1 {
		t.Fatalf("view=sent&account_id+structured q mismatch: total=%d ids=%v (want [%s])", total, ids, sentA1)
	}

	// 9) Conflicting account: qualifier in q intersects with account_id instead of overriding it.
	total, ids, _ = listIDs("view=sent&account_id=" + url.QueryEscape(accPersonal) + "&q=" + url.QueryEscape(`account:"Work B"`))
	if total != 0 || len(ids) != 0 {
		t.Fatalf("conflicting account: in q leaked messages: total=%d ids=%v", total, ids)
	}
}
