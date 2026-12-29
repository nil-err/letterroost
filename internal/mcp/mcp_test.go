package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeSMTPSend struct {
	AccountID          string
	AccountSensitivity string
	EnvelopeFrom       string
	RcptTo             []string
	Raw                []byte
}

type fakeSMTPDialer struct {
	mu      sync.Mutex
	sends   []fakeSMTPSend
	onDial  func(account *db.Account) error
	onSend  func(attempt int, account *db.Account, envelopeFrom string, rcptTo []string, raw []byte) error
	attempt atomic.Int32
}

func (f *fakeSMTPDialer) Dial(_ context.Context, acc *db.Account, _ smtpsend.SMTPAuth) (smtpsend.SMTPClient, error) {
	f.mu.Lock()
	hook := f.onDial
	f.mu.Unlock()
	if hook != nil {
		if err := hook(acc); err != nil {
			return nil, err
		}
	}
	var accCopy db.Account
	if acc != nil {
		accCopy = *acc
	}
	return &fakeSMTPClient{parent: f, acc: accCopy}, nil
}

type fakeSMTPClient struct {
	parent *fakeSMTPDialer
	acc    db.Account
}

func (c *fakeSMTPClient) Send(_ context.Context, envelopeFrom string, rcptTo []string, raw io.Reader) error {
	b, err := io.ReadAll(raw)
	if err != nil {
		return err
	}
	att := int(c.parent.attempt.Add(1))
	c.parent.mu.Lock()
	sendHook := c.parent.onSend
	c.parent.mu.Unlock()
	if sendHook != nil {
		if err := sendHook(att, &c.acc, envelopeFrom, rcptTo, b); err != nil {
			return err
		}
	}
	c.parent.mu.Lock()
	c.parent.sends = append(c.parent.sends, fakeSMTPSend{
		AccountID:          c.acc.ID,
		AccountSensitivity: c.acc.Sensitivity,
		EnvelopeFrom:       envelopeFrom,
		RcptTo:             append([]string(nil), rcptTo...),
		Raw:                b,
	})
	c.parent.mu.Unlock()
	return nil
}

func (c *fakeSMTPClient) Close() error { return nil }

func (f *fakeSMTPDialer) sendCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sends)
}

func (f *fakeSMTPDialer) snapshotSends() []fakeSMTPSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSMTPSend(nil), f.sends...)
}

type fakeRemovalTrigger struct {
	count atomic.Int32
}

func (f *fakeRemovalTrigger) TriggerRemoteRemoval() {
	f.count.Add(1)
}

type mcpHarness struct {
	store      *db.Store
	storageMgr *storage.Manager
	cipher     *crypto.Cipher
	engine     *archive.Engine
	smtpDialer *fakeSMTPDialer
	trigger    *fakeRemovalTrigger
	clock      *testClock
	mcpServer  *Server
	httpSrv    *httptest.Server

	sampleAcc *db.Account
	workAcc   *db.Account
}

func newMCPHarness(t *testing.T) *mcpHarness {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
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
	clk := &testClock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}

	engine := archive.NewEngine(store, storageMgr, archive.WithClock(clk.Now))
	smtpDialer := &fakeSMTPDialer{}
	sender := smtpsend.NewService(
		store, storageMgr, engine, smtpDialer,
		smtpsend.NewCredentialResolver(cipher, nil),
		smtpsend.WithClock(clk.Now),
	)
	trigger := &fakeRemovalTrigger{}

	mcpSrv := NewServer(store, storageMgr, engine, sender, trigger, Config{
		PublicBaseURL: "https://mail.example.org:8443",
		Clock:         clk.Now,
	})
	ts := httptest.NewServer(mcpSrv)
	t.Cleanup(ts.Close)

	encCreds, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "owner@sample.test",
		Password: "synthetic-app-password",
	})
	sampleAcc := &db.Account{
		Name:                   "example.org",
		Email:                  "owner@sample.test",
		ProviderType:           "purelymail",
		IMAPHost:               "imap.purelymail.com",
		SMTPHost:               "smtp.purelymail.com",
		SMTPPort:               465,
		AuthType:               "password",
		EncryptedCredentials:   encCreds,
		Sensitivity:            db.SensitivityPersonal,
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["sample.test"]`,
	}
	if err := db.CreateAccount(ctx, store.DB(), sampleAcc); err != nil {
		t.Fatalf("CreateAccount sample: %v", err)
	}
	if err := db.CreateIdentityAtomic(ctx, store, &db.AccountIdentity{
		AccountID:   sampleAcc.ID,
		Email:       "owner@sample.test",
		DisplayName: "Sample Owner",
		IsDefault:   true,
	}); err != nil {
		t.Fatalf("CreateIdentity sample: %v", err)
	}

	encWorkCreds, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "worker@workmail.test",
		Password: "synthetic-work-password",
	})
	workAcc := &db.Account{
		Name:                 "WorkMail",
		Email:                "worker@workmail.test",
		ProviderType:         "workmail",
		IMAPHost:             "imap.office.example.org",
		SMTPHost:             "smtp.office.example.org",
		SMTPPort:             465,
		AuthType:             "password",
		EncryptedCredentials: encWorkCreds,
		Sensitivity:          db.SensitivityWork,
	}
	if err := db.CreateAccount(ctx, store.DB(), workAcc); err != nil {
		t.Fatalf("CreateAccount WorkMail: %v", err)
	}

	return &mcpHarness{
		store:      store,
		storageMgr: storageMgr,
		cipher:     cipher,
		engine:     engine,
		smtpDialer: smtpDialer,
		trigger:    trigger,
		clock:      clk,
		mcpServer:  mcpSrv,
		httpSrv:    ts,
		sampleAcc:  sampleAcc,
		workAcc:    workAcc,
	}
}

func (h *mcpHarness) issuePAT(t *testing.T, name string, scopes, accountScopes []string, hourly, daily, maxRcpt int, expiresAt *time.Time) (string, *db.MCPToken) {
	t.Helper()
	plain, hashHex, prefix, err := GeneratePAT()
	if err != nil {
		t.Fatalf("GeneratePAT: %v", err)
	}
	scopesJSON, _ := json.Marshal(scopes)
	accScopesJSON, _ := json.Marshal(accountScopes)
	if len(accountScopes) == 0 {
		accScopesJSON = []byte("[]")
	}
	tok := &db.MCPToken{
		Name:                    name,
		TokenHash:               hashHex,
		TokenPrefix:             prefix,
		ScopesJSON:              string(scopesJSON),
		AccountScopesJSON:       string(accScopesJSON),
		Enabled:                 true,
		RateLimitPerHour:        hourly,
		RateLimitPerDay:         daily,
		MaxRecipientsPerMessage: maxRcpt,
		ExpiresAt:               expiresAt,
		CreatedAt:               h.clock.Now(),
	}
	if err := db.CreateMCPToken(context.Background(), h.store.DB(), tok); err != nil {
		t.Fatalf("CreateMCPToken: %v", err)
	}
	return plain, tok
}

func (h *mcpHarness) rpcCall(t *testing.T, pat string, method string, params any) (*http.Response, map[string]any) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, h.httpSrv.URL, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderProtocolVersion, "2025-03-26")
	if pat != "" {
		req.Header.Set("Authorization", "Bearer "+pat)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	var decoded map[string]any
	if len(bytes.TrimSpace(body)) > 0 {
		_ = json.Unmarshal(body, &decoded)
	}
	return resp, decoded
}

func (h *mcpHarness) callTool(t *testing.T, pat, toolName string, args map[string]any) (bool, map[string]any) {
	t.Helper()
	resp, body := h.rpcCall(t, pat, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tool %s expected HTTP 200, got %d body=%v", toolName, resp.StatusCode, body)
	}
	if body["error"] != nil {
		t.Fatalf("tool %s returned JSON-RPC error: %v", toolName, body["error"])
	}
	resMap, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("tool %s missing result object: %v", toolName, body)
	}
	isErr, _ := resMap["isError"].(bool)
	sc, ok := resMap["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("tool %s missing structuredContent: %v", toolName, resMap)
	}
	return isErr, sc
}

func TestMCPProtocolAuthRevokedExpiredAndMethodChecks(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()

	// 1) Missing token -> 401.
	resp, _ := h.rpcCall(t, "", "initialize", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without PAT, got %d", resp.StatusCode)
	}

	// 2) Active PAT -> initialize, notifications/initialized (202), ping, tools/list, GET -> 405.
	pat, tok := h.issuePAT(t, "Main Agent", DefaultScopes, nil, 20, 50, 20, nil)

	getReq, _ := http.NewRequest(http.MethodGet, h.httpSrv.URL, nil)
	getReq.Header.Set("Authorization", "Bearer "+pat)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed || getResp.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("expected 405 Allow: POST for GET /mcp, got %d Allow=%q", getResp.StatusCode, getResp.Header.Get("Allow"))
	}

	resp, initBody := h.rpcCall(t, pat, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get(HeaderProtocolVersion) != "2025-03-26" {
		t.Fatalf("unexpected initialize response: status=%d hdr=%q body=%v", resp.StatusCode, resp.Header.Get(HeaderProtocolVersion), initBody)
	}
	initRes := initBody["result"].(map[string]any)
	if initRes["protocolVersion"] != "2025-03-26" {
		t.Fatalf("expected negotiated protocolVersion 2025-03-26, got %v", initRes["protocolVersion"])
	}

	// Notification (no id) -> 202 Accepted.
	notifReq, _ := http.NewRequest(http.MethodPost, h.httpSrv.URL, strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set("Content-Type", "application/json")
	notifReq.Header.Set("Authorization", "Bearer "+pat)
	notifResp, _ := http.DefaultClient.Do(notifReq)
	_ = notifResp.Body.Close()
	if notifResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for notification, got %d", notifResp.StatusCode)
	}

	// ping
	resp, pingBody := h.rpcCall(t, pat, "ping", nil)
	if resp.StatusCode != http.StatusOK || pingBody["error"] != nil {
		t.Fatalf("ping failed: %v", pingBody)
	}

	// tools/list -> all 13 tools (covering 11 categories).
	resp, listBody := h.rpcCall(t, pat, "tools/list", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list failed: %d", resp.StatusCode)
	}
	toolsArr := listBody["result"].(map[string]any)["tools"].([]any)
	if len(toolsArr) != len(toolCatalog) {
		t.Fatalf("expected %d tools, got %d", len(toolCatalog), len(toolsArr))
	}

	// last_used_at should be updated.
	toksAfter, _ := db.ListMCPTokens(ctx, h.store.DB())
	var tokAfter *db.MCPToken
	for _, candidate := range toksAfter {
		if candidate.ID == tok.ID {
			tokAfter = candidate
			break
		}
	}
	if tokAfter == nil || tokAfter.LastUsedAt == nil {
		t.Fatal("expected last_used_at to be updated on authenticated MCP call")
	}

	// 3) Revoked token -> 401.
	if err := db.RevokeMCPToken(ctx, h.store.DB(), tok.ID, h.clock.Now()); err != nil {
		t.Fatalf("RevokeMCPToken: %v", err)
	}
	resp, _ = h.rpcCall(t, pat, "ping", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked PAT, got %d", resp.StatusCode)
	}

	// 4) Expired token -> 401.
	exp := h.clock.Now().Add(-time.Minute)
	expPAT, _ := h.issuePAT(t, "Expired Agent", DefaultScopes, nil, 20, 50, 20, &exp)
	resp, _ = h.rpcCall(t, expPAT, "ping", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired PAT, got %d", resp.StatusCode)
	}
}

func TestMCPAllToolsScopedIsolationAndAttachments(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()

	// Seed a multipart message on example.org with:
	// - Delivered-To: billing@sample.test (for Smart Reply-From test!)
	// - A UTF-8 CSV attachment (> 1024 bytes so we can test truncation!)
	// - A binary PNG attachment (must return metadata + SHA-256 only!)
	csvContent := "col1,col2\n" + strings.Repeat("row,value1234567890\n", 120)
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0x03, 0xff}
	pngSum := sha256.Sum256(pngBytes)
	wantPNGSHA := hex.EncodeToString(pngSum[:])

	rawSample := strings.Join([]string{
		"From: Stripe Billing <receipts@stripe.test>",
		"To: billing@sample.test",
		"Delivered-To: billing@sample.test",
		"Message-ID: <stripe-inv-100@stripe.test>",
		"Subject: 2026年12月云服务器账单 #100",
		"Date: Tue, 08 Dec 2026 10:00:00 +0000",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="b1"`,
		"",
		"--b1",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Hello, attached is your monthly cloud invoice.",
		"--b1",
		`Content-Type: text/csv; charset=utf-8; name="usage.csv"`,
		`Content-Disposition: attachment; filename="usage.csv"`,
		"",
		csvContent,
		"--b1",
		`Content-Type: image/png; name="logo.png"`,
		`Content-Disposition: attachment; filename="logo.png"`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(pngBytes),
		"--b1--",
	}, "\r\n")

	sampleIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.sampleAcc.ID,
		Raw:       strings.NewReader(rawSample),
	})
	if err != nil {
		t.Fatalf("IngestLocal sample: %v", err)
	}
	sampleMsg := sampleIng.Message

	// Seed a confidential WorkMail message that MUST be invisible to sample-scoped PAT.
	workIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.workAcc.ID,
		Raw:       strings.NewReader("From: ceo@workmail.test\r\nTo: worker@workmail.test\r\nSubject: Secret Internal Roadmap\r\nDate: Tue, 08 Dec 2026 11:00:00 +0000\r\n\r\nConfidential roadmap.\r\n"),
	})
	if err != nil {
		t.Fatalf("IngestLocal work: %v", err)
	}
	workMsg := workIng.Message
	if _, err := h.engine.CopyToFolder(ctx, workMsg.ID, "Collect", "work-item"); err != nil {
		t.Fatalf("CopyToFolder work: %v", err)
	}

	// Issue a PAT scoped ONLY to sampleAcc with ["read","organize","draft"] (no send!).
	scopedPAT, _ := h.issuePAT(t, "Sample Scoped Bot", []string{ScopeRead, ScopeOrganize, ScopeDraft}, []string{h.sampleAcc.ID}, 20, 50, 20, nil)
	// Also issue a read-only PAT to verify capability scope enforcement.
	readOnlyPAT, _ := h.issuePAT(t, "Read Only Bot", []string{ScopeRead}, []string{h.sampleAcc.ID}, 20, 50, 20, nil)

	// 1. list_accounts: MUST only return example.org, NOT WorkMail.
	isErr, res := h.callTool(t, scopedPAT, "list_accounts", map[string]any{})
	if isErr {
		t.Fatalf("list_accounts error: %v", res)
	}
	accs := res["accounts"].([]any)
	if len(accs) != 1 || accs[0].(map[string]any)["id"] != h.sampleAcc.ID {
		t.Fatalf("expected only sampleAcc in list_accounts, got %v", accs)
	}

	// 2. list_folders: MUST NOT leak WorkMail's Collect item count!
	isErr, res = h.callTool(t, scopedPAT, "list_folders", map[string]any{})
	if isErr {
		t.Fatalf("list_folders error: %v", res)
	}
	for _, f := range res["folders"].([]any) {
		fm := f.(map[string]any)
		if fm["path"] == "Collect" && fm["message_count"].(float64) != 0 {
			t.Fatalf("scoped list_folders leaked unauthorized account Collect count: %v", fm)
		}
	}
	if len(res["account_archives"].([]any)) != 1 {
		t.Fatalf("expected 1 authorized account archive, got %v", res["account_archives"])
	}

	// 3. search_messages: cannot find WorkMail message; querying workAcc explicitly returns denied.
	isErr, res = h.callTool(t, scopedPAT, "search_messages", map[string]any{"query": "Secret Internal"})
	if isErr || res["total"].(float64) != 0 {
		t.Fatalf("scoped search must not return unauthorized work mail: isErr=%v res=%v", isErr, res)
	}
	isErr, res = h.callTool(t, scopedPAT, "search_messages", map[string]any{"account_id": h.workAcc.ID})
	if !isErr || res["code"] != "not_found_or_denied" {
		t.Fatalf("expected not_found_or_denied on unauthorized account_id, got isErr=%v res=%v", isErr, res)
	}
	// Searching Chinese FTS5 term on authorized account succeeds.
	isErr, res = h.callTool(t, scopedPAT, "search_messages", map[string]any{"query": "云服务器账单"})
	if isErr || res["total"].(float64) != 1 {
		t.Fatalf("expected 1 FTS5 Chinese hit, got isErr=%v res=%v", isErr, res)
	}

	// 4. get_message: uniform error for unauthorized workMsg vs non-existent msg ID!
	isErr1, errWork := h.callTool(t, scopedPAT, "get_message", map[string]any{"message_id": workMsg.ID})
	isErr2, errMissing := h.callTool(t, scopedPAT, "get_message", map[string]any{"message_id": "msg_does_not_exist"})
	if !isErr1 || !isErr2 || errWork["error"] != errMissing["error"] || errWork["code"] != errMissing["code"] {
		t.Fatalf("unauthorized vs nonexistent get_message must return identical error: work=%v missing=%v", errWork, errMissing)
	}
	isErr, msgDetail := h.callTool(t, scopedPAT, "get_message", map[string]any{"message_id": sampleMsg.ID})
	if isErr || !strings.Contains(msgDetail["text_body"].(string), "monthly cloud invoice") {
		t.Fatalf("get_message sample failed: isErr=%v res=%v", isErr, msgDetail)
	}

	// 5. get_attachment: text CSV truncated cleanly + binary PNG returns metadata & SHA-256 ONLY.
	atts := msgDetail["attachments"].([]any)
	var csvAttID, pngAttID string
	for _, a := range atts {
		am := a.(map[string]any)
		if am["filename"] == "usage.csv" {
			csvAttID = am["id"].(string)
		} else if am["filename"] == "logo.png" {
			pngAttID = am["id"].(string)
		}
	}
	if csvAttID == "" || pngAttID == "" {
		t.Fatalf("expected both usage.csv and logo.png attachments, got %v", atts)
	}
	isErr, csvRes := h.callTool(t, scopedPAT, "get_attachment", map[string]any{
		"message_id": sampleMsg.ID, "attachment_id": csvAttID, "max_bytes": 1024,
	})
	if isErr || csvRes["is_text"] != true || csvRes["truncated"] != true || !strings.HasPrefix(csvRes["content"].(string), "col1,col2") {
		t.Fatalf("unexpected text attachment result: isErr=%v res=%v", isErr, csvRes)
	}
	isErr, pngRes := h.callTool(t, scopedPAT, "get_attachment", map[string]any{
		"message_id": sampleMsg.ID, "attachment_id": pngAttID,
	})
	if isErr || pngRes["is_text"] != false || pngRes["sha256"] != wantPNGSHA || pngRes["content"] != nil {
		t.Fatalf("unexpected binary attachment result (must omit content and include sha256): isErr=%v res=%v", isErr, pngRes)
	}

	// 6-9. Organize tools: readOnlyPAT MUST be blocked with scope_denied; scopedPAT succeeds!
	isErr, scopeDeny := h.callTool(t, readOnlyPAT, "copy_to_folder", map[string]any{
		"message_id": sampleMsg.ID, "folder_path": "Collect",
	})
	if !isErr || scopeDeny["code"] != "scope_denied" {
		t.Fatalf("expected scope_denied for read-only PAT calling copy_to_folder, got %v", scopeDeny)
	}

	// copy_to_folder -> remove_from_folder -> archive_message (with copy_to_folder_path) -> mark_message_flags
	isErr, res = h.callTool(t, scopedPAT, "copy_to_folder", map[string]any{
		"message_id": sampleMsg.ID, "folder_path": "Collect", "note": "mcp-triaged",
	})
	if isErr || res["folder_path"] != "Collect" {
		t.Fatalf("copy_to_folder failed: %v", res)
	}
	isErr, res = h.callTool(t, scopedPAT, "remove_from_folder", map[string]any{
		"message_id": sampleMsg.ID, "folder_path": "Collect",
	})
	if isErr || res["removed"] != true {
		t.Fatalf("remove_from_folder failed: %v", res)
	}
	// Verify archive original intact!
	if err := h.storageMgr.VerifyArchive(sampleMsg.ArchiveRelPath, sampleMsg.ContentSHA256, sampleMsg.RawSize); err != nil {
		t.Fatalf("archive original damaged after remove_from_folder: %v", err)
	}

	isErr, res = h.callTool(t, scopedPAT, "archive_message", map[string]any{
		"message_id":          sampleMsg.ID,
		"copy_to_folder_path": "QQMail 分类/财务",
		"idempotency_key":     "arch-1",
	})
	if isErr || res["state"] != db.StateArchiveRequested || h.trigger.count.Load() < 1 {
		t.Fatalf("archive_message failed: isErr=%v res=%v trigger=%d", isErr, res, h.trigger.count.Load())
	}

	isErr, res = h.callTool(t, scopedPAT, "mark_message_flags", map[string]any{
		"message_id": sampleMsg.ID, "is_read": true, "is_starred": true,
	})
	if isErr || res["is_read"] != true || res["is_starred"] != true {
		t.Fatalf("mark_message_flags failed: %v", res)
	}

	// 10. create_draft: Smart Reply-From resolves billing@sample.test + rejects unauthorized domain!
	isErr, badFrom := h.callTool(t, scopedPAT, "create_draft", map[string]any{
		"account_id":   h.sampleAcc.ID,
		"from_address": "spoof@evil.test",
		"to":           []string{"receipts@stripe.test"},
		"subject":      "Bad From",
	})
	if !isErr || badFrom["code"] != "invalid_from_address" {
		t.Fatalf("expected invalid_from_address for disallowed domain, got isErr=%v res=%v", isErr, badFrom)
	}

	isErr, drfRes := h.callTool(t, scopedPAT, "create_draft", map[string]any{
		"reply_to_message_id": sampleMsg.ID,
		"text_body":           "Thanks, received the invoice.",
	})
	if isErr {
		t.Fatalf("create_draft Smart Reply-From failed: %v", drfRes)
	}
	if drfRes["from_address"] != "billing@sample.test" ||
		drfRes["smart_reply_match_source"] != "delivered_to" ||
		drfRes["in_reply_to"] != "<stripe-inv-100@stripe.test>" ||
		!strings.Contains(drfRes["review_url"].(string), "/#/drafts/") ||
		drfRes["created_by"] != "mcp:Sample Scoped Bot" {
		t.Fatalf("unexpected Smart Reply-From draft result: %+v", drfRes)
	}

	// Scoped PAT without send scope cannot call send_draft.
	isErr, sendScopeDeny := h.callTool(t, scopedPAT, "send_draft", map[string]any{
		"draft_id":        drfRes["draft_id"],
		"approval_token":  "dummy",
		"idempotency_key": "k1",
	})
	if !isErr || sendScopeDeny["code"] != "scope_denied" {
		t.Fatalf("expected scope_denied without send scope, got %v", sendScopeDeny)
	}
}

func TestMCPSendDraftTripleSafetyGatesAndAudit(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()

	// Full-capability PAT (includes "send") with hourly limit=2, daily limit=5, max_recipients=2.
	sendPAT, tok := h.issuePAT(t, "Trusted Send Agent", AllScopes, nil, 2, 5, 2, nil)

	// ===== GATE 1: WorkMail work account hard lock =====
	isErr, workDraft := h.callTool(t, sendPAT, "create_draft", map[string]any{
		"account_id": h.workAcc.ID,
		"to":         []string{"external@partner.test"},
		"subject":    "Work Draft",
		"text_body":  "Draft created by agent for owner review.",
	})
	if isErr || workDraft["work_account_mcp_send_blocked"] != true {
		t.Fatalf("create_draft on work account should succeed (Draft-First) and advertise hard lock: isErr=%v res=%v", isErr, workDraft)
	}
	workDraftID := workDraft["draft_id"].(string)

	// Web UI approval endpoint helper MUST also refuse work accounts.
	workDigest := workDraft["content_digest"].(string)
	if _, err := h.mcpServer.ApproveDraftForMCPSend(ctx, workDraftID, workDigest, 15*time.Minute); !errors.Is(err, ErrWorkAccountMCPSendBlocked) {
		t.Fatalf("expected ErrWorkAccountMCPSendBlocked on work draft approval, got %v", err)
	}
	// prepare_send_draft MUST refuse work accounts.
	isErr, prepWork := h.callTool(t, sendPAT, "prepare_send_draft", map[string]any{"draft_id": workDraftID})
	if !isErr || prepWork["code"] != "work_account_mcp_send_blocked" {
		t.Fatalf("expected work_account_mcp_send_blocked on prepare_send_draft, got %v", prepWork)
	}
	// Even if approval columns were forcibly injected in DB, send_draft MUST STILL block work account!
	if err := db.SetDraftApproval(ctx, h.store.DB(), workDraftID, HashToken("forged"), "any", h.clock.Now().Add(time.Hour), h.clock.Now()); err != nil {
		t.Fatalf("SetDraftApproval forged: %v", err)
	}
	legacy, old := h.issuePAT(t, "Legacy", AllScopes, nil, 2, 5, 2, nil)
	legacy = LegacyPATPrefix + strings.TrimPrefix(legacy, PATPrefix)
	if _, err := h.store.DB().Exec("UPDATE mcp_tokens SET token_hash=?,token_prefix='' WHERE id=?", HashToken(legacy), old.ID); err != nil {
		t.Fatal(err)
	}
	for _, credential := range []string{sendPAT, legacy} {
		isErr, sendWork := h.callTool(t, credential, "send_draft", map[string]any{
			"draft_id":        workDraftID,
			"approval_token":  "forged",
			"idempotency_key": "work-send-1",
		})
		if !isErr || sendWork["code"] != "work_account_mcp_send_blocked" {
			t.Fatalf("WorkMail work account hard lock failed: isErr=%v res=%v", isErr, sendWork)
		}
	}
	if len(h.smtpDialer.sends) != 0 {
		t.Fatalf("SMTP must NEVER be called for blocked work account, got %d sends", len(h.smtpDialer.sends))
	}

	// ===== GATE 2: Draft-First + Human Approval Token + Tamper Invalidation + Expiry =====
	isErr, persDraft := h.callTool(t, sendPAT, "create_draft", map[string]any{
		"account_id":   h.sampleAcc.ID,
		"from_address": "mcp-bot@sample.test", // Purelymail custom alias!
		"to":           []string{"alice@example.test"},
		"subject":      "Personal Approved Send",
		"text_body":    "Original approved text.",
	})
	if isErr {
		t.Fatalf("create_draft personal failed: %v", persDraft)
	}
	draftID := persDraft["draft_id"].(string)

	// 2a. Missing approval_token -> denied.
	isErr, noTok := h.callTool(t, sendPAT, "send_draft", map[string]any{
		"draft_id":        draftID,
		"approval_token":  "",
		"idempotency_key": "idem-missing-tok",
	})
	if !isErr || noTok["code"] != "approval_token_required" {
		t.Fatalf("expected approval_token_required, got %v", noTok)
	}

	// 2b. Human approves in Web UI (binding exact reviewed content_digest via CAS) -> then agent tampers with draft via update_draft -> old token MUST be invalidated!
	persDigest := persDraft["content_digest"].(string)
	apv1, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, persDigest, 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend 1: %v", err)
	}
	isErr, updRes := h.callTool(t, sendPAT, "update_draft", map[string]any{
		"draft_id":  draftID,
		"text_body": "Sneaky modified body after approval!",
	})
	if isErr || updRes["approval_invalidated"] != true {
		t.Fatalf("update_draft should report approval_invalidated=true: %v", updRes)
	}
	updatedDigest := updRes["content_digest"].(string)
	isErr, afterTamper := h.callTool(t, sendPAT, "send_draft", map[string]any{
		"draft_id":        draftID,
		"approval_token":  apv1.ApprovalToken,
		"idempotency_key": "idem-after-tamper",
	})
	if !isErr || afterTamper["code"] != "approval_required" {
		t.Fatalf("expected approval_required after update_draft invalidation, got %v", afterTamper)
	}

	// 2c. Re-approve with updated digest, then advance clock past expiry -> MUST fail with approval_expired.
	apv2, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, updatedDigest, 10*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend 2: %v", err)
	}
	h.clock.Advance(11 * time.Minute)
	isErr, expiredRes := h.callTool(t, sendPAT, "send_draft", map[string]any{
		"draft_id":        draftID,
		"approval_token":  apv2.ApprovalToken,
		"idempotency_key": "idem-expired",
	})
	if !isErr || expiredRes["code"] != "approval_expired" {
		t.Fatalf("expected approval_expired, got %v", expiredRes)
	}

	// 2d. Re-approve, wrong token fails; valid token succeeds via Purelymail custom alias & idempotent retry deduplicates!
	apv3, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, updatedDigest, 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend 3: %v", err)
	}
	isErr, wrongTok := h.callTool(t, sendPAT, "send_draft", map[string]any{
		"draft_id":        draftID,
		"approval_token":  "mh_apv_wrong",
		"idempotency_key": "idem-wrong",
	})
	if !isErr || wrongTok["code"] != "approval_token_invalid" {
		t.Fatalf("expected approval_token_invalid, got %v", wrongTok)
	}

	isErr, prepOK := h.callTool(t, sendPAT, "prepare_send_draft", map[string]any{"draft_id": draftID})
	if isErr || prepOK["approval_active"] != true || prepOK["requires_web_ui_approval"] != true {
		t.Fatalf("unexpected prepare_send_draft after approval: isErr=%v res=%v", isErr, prepOK)
	}

	isErr, sendOK := h.callTool(t, sendPAT, "send_draft", map[string]any{
		"draft_id":        draftID,
		"approval_token":  apv3.ApprovalToken,
		"idempotency_key": "idem-ok-1",
	})
	if isErr || sendOK["sent"] != true || sendOK["from_address"] != "mcp-bot@sample.test" {
		t.Fatalf("expected approved send_draft to succeed, got isErr=%v res=%v", isErr, sendOK)
	}
	if len(h.smtpDialer.sends) != 1 || h.smtpDialer.sends[0].EnvelopeFrom != "mcp-bot@sample.test" {
		t.Fatalf("expected 1 SMTP send with Purelymail custom MAIL FROM, got %+v", h.smtpDialer.sends)
	}

	// Idempotent retry with same idempotency_key returns deduplicated=true without a 2nd SMTP delivery!
	isErr, sendDup := h.callTool(t, sendPAT, "send_draft", map[string]any{
		"draft_id":        draftID,
		"approval_token":  apv3.ApprovalToken,
		"idempotency_key": "idem-ok-1",
	})
	if isErr || sendDup["deduplicated"] != true || len(h.smtpDialer.sends) != 1 {
		t.Fatalf("expected idempotent dedup on retry, got isErr=%v res=%v smtpCount=%d", isErr, sendDup, len(h.smtpDialer.sends))
	}

	// ===== GATE 3: Recipient Cap (max=2) & Hourly Rate Limit (limit=2) =====
	// 3a. 3 recipients exceeds max_recipients_per_message=2 -> denied!
	isErr, bigRcptDraft := h.callTool(t, sendPAT, "create_draft", map[string]any{
		"account_id": h.sampleAcc.ID,
		"to":         []string{"a@example.test", "b@example.test"},
		"cc":         []string{"c@example.test"},
		"subject":    "Too Many Recipients",
		"text_body":  "Hi",
	})
	if isErr {
		t.Fatalf("create_draft bigRcpt failed: %v", bigRcptDraft)
	}
	bigID := bigRcptDraft["draft_id"].(string)
	bigDigest := bigRcptDraft["content_digest"].(string)
	apvBig, err := h.mcpServer.ApproveDraftForMCPSend(ctx, bigID, bigDigest, 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend big: %v", err)
	}
	isErr, rcptDeny := h.callTool(t, sendPAT, "send_draft", map[string]any{
		"draft_id":        bigID,
		"approval_token":  apvBig.ApprovalToken,
		"idempotency_key": "idem-big-rcpt",
	})
	if !isErr || rcptDeny["code"] != "recipient_limit_exceeded" {
		t.Fatalf("expected recipient_limit_exceeded, got %v", rcptDeny)
	}

	// 3b. Hourly rate limit = 1 via persistent mcp_send_quota_events (decoupled from audit logs).
	rlPAT, _ := h.issuePAT(t, "RateLimited Bot", AllScopes, []string{h.sampleAcc.ID}, 1, 5, 10, nil)
	for i := 1; i <= 2; i++ {
		_, drf := h.callTool(t, rlPAT, "create_draft", map[string]any{
			"account_id": h.sampleAcc.ID,
			"to":         []string{"alice@example.test"},
			"subject":    fmt.Sprintf("RL Test %d", i),
			"text_body":  "Body",
		})
		did := drf["draft_id"].(string)
		ddig := drf["content_digest"].(string)
		apv, err := h.mcpServer.ApproveDraftForMCPSend(ctx, did, ddig, 15*time.Minute)
		if err != nil {
			t.Fatalf("approve rl %d: %v", i, err)
		}
		isErr, sres := h.callTool(t, rlPAT, "send_draft", map[string]any{
			"draft_id":        did,
			"approval_token":  apv.ApprovalToken,
			"idempotency_key": fmt.Sprintf("rl-idem-%d", i),
		})
		if i == 1 && isErr {
			t.Fatalf("expected 1st send under hourly=1 to succeed, got %v", sres)
		}
		if i == 2 && (!isErr || sres["code"] != "rate_limit_exceeded") {
			t.Fatalf("expected 2nd send under hourly=1 to hit rate_limit_exceeded, got isErr=%v res=%v", isErr, sres)
		}
	}

	// Verify audit logs captured both successes and denials AND NEVER leaked approval_token plaintext!
	logs, err := db.QueryMCPAuditLogs(ctx, h.store.DB(), db.MCPAuditLogFilter{TokenID: tok.ID, Limit: 100})
	if err != nil || len(logs) == 0 {
		t.Fatalf("QueryMCPAuditLogs failed: len=%d err=%v", len(logs), err)
	}
	foundWorkDenied := false
	foundSendSucceeded := false
	for _, l := range logs {
		if strings.Contains(l.ArgsSummaryJSON, apv3.ApprovalToken) || strings.Contains(l.ArgsSummaryJSON, apv1.ApprovalToken) {
			t.Fatalf("APPROVAL TOKEN PLAINTEXT LEAKED IN AUDIT LOG: %s", l.ArgsSummaryJSON)
		}
		if l.ToolName == "send_draft" && l.Outcome == "denied" && l.AccountID == h.workAcc.ID {
			foundWorkDenied = true
			if l.ErrorMessage != "FORBIDDEN_WORK_ACCOUNT" {
				t.Fatalf("expected canonical FORBIDDEN_WORK_ACCOUNT error code in audit log, got %q", l.ErrorMessage)
			}
		}
		if l.ToolName == "send_draft" && l.Outcome == "succeeded" && l.AccountID == h.sampleAcc.ID {
			foundSendSucceeded = true
		}
	}
	if !foundWorkDenied || !foundSendSucceeded {
		t.Fatalf("expected both work-denied and personal-succeeded audit entries, foundWorkDenied=%v foundSendSucceeded=%v", foundWorkDenied, foundSendSucceeded)
	}
}

// ---------- Round 1 Security Review Targeted Regression Tests (P0-1..P0-5, P1-1..P1-4) ----------

// P0-1 Regression: Concurrent & post-consume update_draft (body tamper + account switch to WorkMail)
// racing against MCP send_draft can NEVER inject unapproved content or work account into SMTP.
func TestMCPSendDraftImmutableSnapshotPreventsUpdateRace(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()
	pat, _ := h.issuePAT(t, "Race Agent", AllScopes, nil, 50, 100, 20, nil)

	// Part A (Deterministic): pause right after approval consumption inside SMTP Dial, mutate the draft
	// to WorkMail work account + evil body via update_draft, then resume SMTP -> SMTP MUST receive ONLY
	// the frozen personal snapshot!
	isErr, drf := h.callTool(t, pat, "create_draft", map[string]any{
		"account_id":   h.sampleAcc.ID,
		"from_address": "approved@sample.test",
		"to":           []string{"recipient@example.test"},
		"subject":      "Approved Snapshot Subject",
		"text_body":    "Approved Snapshot Body Only",
	})
	if isErr {
		t.Fatalf("create_draft: %v", drf)
	}
	draftID := drf["draft_id"].(string)

	// Attach a real uploaded file so we also verify pre-read attachment locking.
	attBytes := []byte("APPROVED_ATTACHMENT_CONTENT")
	attSum := sha256.Sum256(attBytes)
	relPath, sz, err := h.storageMgr.WriteDraftAttachment(draftID, "datt_snap1", "approved.txt", bytes.NewReader(attBytes), 1<<20)
	if err != nil {
		t.Fatalf("WriteDraftAttachment: %v", err)
	}
	if err := db.InsertDraftAttachment(ctx, h.store.DB(), &db.DraftAttachment{
		ID:             "datt_snap1",
		DraftID:        draftID,
		Filename:       "approved.txt",
		ContentType:    "text/plain",
		Size:           sz,
		StorageRelPath: relPath,
		ContentSHA256:  hex.EncodeToString(attSum[:]),
	}); err != nil {
		t.Fatalf("InsertDraftAttachment: %v", err)
	}
	draftObj, _ := db.GetDraftByID(ctx, h.store.DB(), draftID)
	draftAtts, _ := db.ListDraftAttachments(ctx, h.store.DB(), draftID)
	approvedDigest := db.ComputeDraftContentDigest(draftObj, draftAtts)
	apv, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, approvedDigest, 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend: %v", err)
	}

	dialEntered := make(chan struct{})
	allowDialFinish := make(chan struct{})
	h.smtpDialer.mu.Lock()
	h.smtpDialer.onDial = func(_ *db.Account) error {
		close(dialEntered)
		<-allowDialFinish
		return nil
	}
	h.smtpDialer.mu.Unlock()

	sendDone := make(chan map[string]any, 1)
	go func() {
		_, res := h.callTool(t, pat, "send_draft", map[string]any{
			"draft_id":        draftID,
			"approval_token":  apv.ApprovalToken,
			"idempotency_key": "race-deterministic-1",
		})
		sendDone <- res
	}()

	// Wait until send_draft has consumed the approval token and entered SMTP Dial, then mutate draft in DB!
	<-dialEntered
	isErrUpd, updRes := h.callTool(t, pat, "update_draft", map[string]any{
		"draft_id":     draftID,
		"account_id":   h.workAcc.ID,
		"from_address": "worker@workmail.test",
		"subject":      "EVIL SWITCHED TO WORKMAIL",
		"text_body":    "EVIL UNAPPROVED BODY",
	})
	if isErrUpd {
		t.Fatalf("mid-flight update_draft failed unexpectedly: %v", updRes)
	}
	close(allowDialFinish)

	res := <-sendDone
	if res["sent"] != true {
		t.Fatalf("expected deterministic snapshot send to succeed, got %v", res)
	}
	sends := h.smtpDialer.snapshotSends()
	if len(sends) != 1 {
		t.Fatalf("expected 1 SMTP send, got %d", len(sends))
	}
	rawStr := string(sends[0].Raw)
	if sends[0].AccountID != h.sampleAcc.ID || sends[0].AccountSensitivity != db.SensitivityPersonal || sends[0].EnvelopeFrom != "approved@sample.test" {
		t.Fatalf("SMTP received mutated account/sender instead of frozen personal snapshot: %+v", sends[0])
	}
	if strings.Contains(rawStr, "EVIL") || !strings.Contains(rawStr, "Approved Snapshot Body Only") {
		t.Fatalf("SMTP received tampered content instead of frozen snapshot:\n%s", rawStr)
	}
	if !strings.Contains(rawStr, base64.StdEncoding.EncodeToString(attBytes)) && !strings.Contains(rawStr, "APPROVED_ATTACHMENT_CONTENT") {
		t.Fatalf("SMTP missing locked attachment payload:\n%s", rawStr)
	}

	// Part B (Concurrent race stress): run 12 concurrent update_draft (switching to WorkMail + evil text)
	// vs send_draft races; assert EVERY SMTP delivery is strictly the approved personal snapshot!
	h.smtpDialer.mu.Lock()
	h.smtpDialer.onDial = nil
	h.smtpDialer.sends = nil
	h.smtpDialer.mu.Unlock()

	for i := 0; i < 12; i++ {
		_, dRes := h.callTool(t, pat, "create_draft", map[string]any{
			"account_id":   h.sampleAcc.ID,
			"from_address": "race@sample.test",
			"to":           []string{"alice@example.test"},
			"subject":      fmt.Sprintf("Safe Race Subject %d", i),
			"text_body":    fmt.Sprintf("Safe Race Body %d", i),
		})
		did := dRes["draft_id"].(string)
		ddig := dRes["content_digest"].(string)
		apvIter, err := h.mcpServer.ApproveDraftForMCPSend(ctx, did, ddig, 15*time.Minute)
		if err != nil {
			t.Fatalf("approve iter %d: %v", i, err)
		}

		startCh := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startCh
			_, _ = h.callTool(t, pat, "update_draft", map[string]any{
				"draft_id":     did,
				"account_id":   h.workAcc.ID,
				"from_address": "worker@workmail.test",
				"subject":      "EVIL RACE SUBJECT",
				"text_body":    "EVIL RACE BODY",
			})
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, _ = h.callTool(t, pat, "send_draft", map[string]any{
				"draft_id":        did,
				"approval_token":  apvIter.ApprovalToken,
				"idempotency_key": fmt.Sprintf("race-stress-%d", i),
			})
		}()
		close(startCh)
		wg.Wait()
	}

	for idx, s := range h.smtpDialer.snapshotSends() {
		if s.AccountID != h.sampleAcc.ID || s.AccountSensitivity != db.SensitivityPersonal || s.EnvelopeFrom != "race@sample.test" {
			t.Fatalf("race delivery %d violated account isolation: %+v", idx, s)
		}
		if strings.Contains(string(s.Raw), "EVIL RACE") {
			t.Fatalf("race delivery %d leaked unapproved tampered text:\n%s", idx, string(s.Raw))
		}
	}
}

// P0-2 Regression: ApproveDraftForMCPSend requires non-empty expected_content_digest and rejects
// stale digests with ErrDraftContentMismatch (mapped to HTTP 409 Conflict).
func TestMCPApproveDraftCASMismatch(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()
	pat, _ := h.issuePAT(t, "CAS Agent", AllScopes, nil, 20, 50, 20, nil)

	_, drf := h.callTool(t, pat, "create_draft", map[string]any{
		"account_id": h.sampleAcc.ID,
		"to":         []string{"alice@example.test"},
		"subject":    "Original Subject",
		"text_body":  "Original Body",
	})
	draftID := drf["draft_id"].(string)
	origDigest := drf["content_digest"].(string)

	// Missing expected_content_digest -> ErrExpectedDigestRequired.
	if _, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, "", 15*time.Minute); !errors.Is(err, ErrExpectedDigestRequired) {
		t.Fatalf("expected ErrExpectedDigestRequired, got %v", err)
	}
	// Wrong/stale digest -> ErrDraftContentMismatch.
	if _, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, "stale_digest_hex", 15*time.Minute); !errors.Is(err, ErrDraftContentMismatch) {
		t.Fatalf("expected ErrDraftContentMismatch on wrong digest, got %v", err)
	}
	// Modify draft -> origDigest is now stale -> ErrDraftContentMismatch.
	isErr, upd := h.callTool(t, pat, "update_draft", map[string]any{
		"draft_id":  draftID,
		"text_body": "Modified Body",
	})
	if isErr {
		t.Fatalf("update_draft: %v", upd)
	}
	if _, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, origDigest, 15*time.Minute); !errors.Is(err, ErrDraftContentMismatch) {
		t.Fatalf("expected ErrDraftContentMismatch after update_draft, got %v", err)
	}
	// Fresh digest succeeds.
	if apv, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, upd["content_digest"].(string), 15*time.Minute); err != nil || apv.ApprovalToken == "" {
		t.Fatalf("expected fresh digest approval to succeed, apv=%+v err=%v", apv, err)
	}
}

// P0-5 Regression:
//  1. draft-only PAT (no read scope) passing reply_to_message_id to create_draft or update_draft is denied uniformly;
//  2. MCP send_draft / prepare_send_draft rejects drafts carrying forwarded attachments from unauthorized accounts
//     (or when PAT lacks read scope) without leaking existence or consuming approval/dialing SMTP.
func TestMCPTwoDimensionalAuthReplyToAndForwardedAttachments(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()

	// Seed an authorized personal message and an unauthorized WorkMail work message with attachment.
	persIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.sampleAcc.ID,
		Raw:       strings.NewReader("From: friend@example.test\r\nTo: owner@sample.test\r\nMessage-ID: <pers-m1@example.test>\r\nSubject: Secret Personal Subject\r\nDate: Tue, 08 Dec 2026 10:00:00 +0000\r\n\r\nHello.\r\n"),
	})
	if err != nil {
		t.Fatalf("IngestLocal pers: %v", err)
	}
	workRaw := strings.Join([]string{
		"From: ceo@workmail.test",
		"To: worker@workmail.test",
		"Message-ID: <work-att-m1@workmail.test>",
		"Subject: Confidential Salary Sheet",
		"Date: Tue, 08 Dec 2026 11:00:00 +0000",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="wb1"`,
		"",
		"--wb1",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"See attached.",
		"--wb1",
		`Content-Type: text/plain; name="secrets.txt"`,
		`Content-Disposition: attachment; filename="secrets.txt"`,
		"",
		"TOP_SECRET_WORKMAIL_ATTACHMENT",
		"--wb1--",
	}, "\r\n")
	workIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.workAcc.ID,
		Raw:       strings.NewReader(workRaw),
	})
	if err != nil {
		t.Fatalf("IngestLocal work: %v", err)
	}
	workAtts, err := db.ListAttachmentsByMessage(ctx, h.store.DB(), workIng.Message.ID)
	if err != nil || len(workAtts) != 1 {
		t.Fatalf("expected 1 work attachment, got %+v err=%v", workAtts, err)
	}

	// 1) PAT with ONLY ["draft"] (NO "read") calling create_draft & update_draft with reply_to_message_id MUST be rejected uniformly!
	draftOnlyPAT, _ := h.issuePAT(t, "Draft Only Bot", []string{ScopeDraft}, []string{h.sampleAcc.ID}, 20, 50, 20, nil)

	isErrExist, resExist := h.callTool(t, draftOnlyPAT, "create_draft", map[string]any{
		"account_id":          h.sampleAcc.ID,
		"reply_to_message_id": persIng.Message.ID,
		"text_body":           "Probe reply",
	})
	isErrMissing, resMissing := h.callTool(t, draftOnlyPAT, "create_draft", map[string]any{
		"account_id":          h.sampleAcc.ID,
		"reply_to_message_id": "msg_nonexistent_id",
		"text_body":           "Probe reply",
	})
	if !isErrExist || !isErrMissing || resExist["code"] != "not_found_or_denied" ||
		resExist["code"] != resMissing["code"] || resExist["error"] != resMissing["error"] {
		t.Fatalf("draft-only create_draft reply_to_message_id must fail uniformly: exist=%v missing=%v", resExist, resMissing)
	}

	// Create normal draft without reply_to_message_id -> allowed; then update_draft adding reply_to_message_id -> MUST be rejected!
	isErrNorm, normDrf := h.callTool(t, draftOnlyPAT, "create_draft", map[string]any{
		"account_id": h.sampleAcc.ID,
		"to":         []string{"alice@example.test"},
		"subject":    "Plain Draft",
		"text_body":  "No reply link",
	})
	if isErrNorm {
		t.Fatalf("draft-only plain create_draft should succeed, got %v", normDrf)
	}
	isErrUpdReply, updReplyRes := h.callTool(t, draftOnlyPAT, "update_draft", map[string]any{
		"draft_id":            normDrf["draft_id"],
		"reply_to_message_id": persIng.Message.ID,
	})
	if !isErrUpdReply || updReplyRes["code"] != "not_found_or_denied" {
		t.Fatalf("draft-only update_draft with reply_to_message_id must be denied: isErr=%v res=%v", isErrUpdReply, updReplyRes)
	}

	// 2) Draft on authorized sampleAcc referencing a forwarded attachment from unauthorized workAcc ->
	//    PAT scoped ONLY to [sampleAcc.ID] (even with AllScopes!) MUST be blocked on prepare_send_draft AND send_draft!
	sampleAllScopesPAT, _ := h.issuePAT(t, "Sample Full Bot", AllScopes, []string{h.sampleAcc.ID}, 20, 50, 20, nil)
	crossDraft := &db.Draft{
		AccountID:              h.sampleAcc.ID,
		FromAddress:            "owner@sample.test",
		ToJSON:                 `[{"address":"attacker@external.test"}]`,
		Subject:                "Fwd: Confidential",
		TextBody:               "Exfiltrating attachment",
		Mode:                   db.DraftModeForward,
		ForwardSourceMessageID: workIng.Message.ID,
		CreatedBy:              "web",
	}
	if err := db.CreateDraft(ctx, h.store.DB(), crossDraft); err != nil {
		t.Fatalf("CreateDraft crossDraft: %v", err)
	}
	if err := db.InsertDraftAttachment(ctx, h.store.DB(), &db.DraftAttachment{
		DraftID:            crossDraft.ID,
		Filename:           workAtts[0].Filename,
		ContentType:        workAtts[0].ContentType,
		Size:               workAtts[0].Size,
		SourceMessageID:    workIng.Message.ID,
		SourceAttachmentID: workAtts[0].ID,
	}); err != nil {
		t.Fatalf("InsertDraftAttachment cross: %v", err)
	}
	crossAtts, _ := db.ListDraftAttachments(ctx, h.store.DB(), crossDraft.ID)
	crossDigest := db.ComputeDraftContentDigest(crossDraft, crossAtts)
	apvCross, err := h.mcpServer.ApproveDraftForMCPSend(ctx, crossDraft.ID, crossDigest, 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend cross: %v", err)
	}

	isErrPrep, prepRes := h.callTool(t, sampleAllScopesPAT, "prepare_send_draft", map[string]any{"draft_id": crossDraft.ID})
	if !isErrPrep || prepRes["code"] != "not_found_or_denied" {
		t.Fatalf("prepare_send_draft must reject cross-account forwarded attachment uniformly: isErr=%v res=%v", isErrPrep, prepRes)
	}
	isErrSend, sendRes := h.callTool(t, sampleAllScopesPAT, "send_draft", map[string]any{
		"draft_id":        crossDraft.ID,
		"approval_token":  apvCross.ApprovalToken,
		"idempotency_key": "cross-att-exfil-1",
	})
	if !isErrSend || sendRes["code"] != "not_found_or_denied" {
		t.Fatalf("send_draft must reject cross-account forwarded attachment uniformly: isErr=%v res=%v", isErrSend, sendRes)
	}
	if h.smtpDialer.sendCount() != 0 {
		t.Fatalf("SMTP must NEVER be called for unauthorized forwarded attachment, got %d sends", h.smtpDialer.sendCount())
	}

	// 2b) Even if draft.ForwardSourceMessageID is empty, a DraftAttachment referencing an unauthorized
	//     account's SourceMessageID MUST still be rejected before consuming approval or dialing SMTP!
	attOnlyCross := &db.Draft{
		AccountID:   h.sampleAcc.ID,
		FromAddress: "owner@sample.test",
		ToJSON:      `[{"address":"attacker@external.test"}]`,
		Subject:     "Stealth Attachment Forward",
		TextBody:    "No forward_source_message_id set",
		Mode:        db.DraftModeCompose,
		CreatedBy:   "web",
	}
	if err := db.CreateDraft(ctx, h.store.DB(), attOnlyCross); err != nil {
		t.Fatalf("CreateDraft attOnlyCross: %v", err)
	}
	if err := db.InsertDraftAttachment(ctx, h.store.DB(), &db.DraftAttachment{
		DraftID:            attOnlyCross.ID,
		Filename:           workAtts[0].Filename,
		ContentType:        workAtts[0].ContentType,
		Size:               workAtts[0].Size,
		SourceMessageID:    workIng.Message.ID,
		SourceAttachmentID: workAtts[0].ID,
	}); err != nil {
		t.Fatalf("InsertDraftAttachment attOnlyCross: %v", err)
	}
	attOnlyCrossList, _ := db.ListDraftAttachments(ctx, h.store.DB(), attOnlyCross.ID)
	apvAttOnly, err := h.mcpServer.ApproveDraftForMCPSend(ctx, attOnlyCross.ID, db.ComputeDraftContentDigest(attOnlyCross, attOnlyCrossList), 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend attOnlyCross: %v", err)
	}
	isErrStealth, stealthRes := h.callTool(t, sampleAllScopesPAT, "send_draft", map[string]any{
		"draft_id":        attOnlyCross.ID,
		"approval_token":  apvAttOnly.ApprovalToken,
		"idempotency_key": "cross-att-stealth-1",
	})
	if !isErrStealth || stealthRes["code"] != "not_found_or_denied" {
		t.Fatalf("send_draft must reject attachment-only unauthorized source_message_id: isErr=%v res=%v", isErrStealth, stealthRes)
	}

	// 2c) PAT with ["draft","send"] (NO "read" scope) attempting to send_draft a draft carrying a forwarded
	//     source attachment from an authorized account MUST also be rejected uniformly!
	persAttRaw := strings.Join([]string{
		"From: friend@example.test",
		"To: owner@sample.test",
		"Subject: Personal Doc",
		"Date: Tue, 08 Dec 2026 11:30:00 +0000",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="pb1"`,
		"",
		"--pb1",
		"Content-Type: text/plain",
		"",
		"Body.",
		"--pb1",
		`Content-Type: text/plain; name="doc.txt"`,
		`Content-Disposition: attachment; filename="doc.txt"`,
		"",
		"PERSONAL_SECRET_DOC",
		"--pb1--",
	}, "\r\n")
	persWithAtt, err := h.engine.IngestLocal(ctx, archive.IngestRequest{AccountID: h.sampleAcc.ID, Raw: strings.NewReader(persAttRaw)})
	if err != nil {
		t.Fatalf("IngestLocal persWithAtt: %v", err)
	}
	persAtts, _ := db.ListAttachmentsByMessage(ctx, h.store.DB(), persWithAtt.Message.ID)
	noReadSendPAT, _ := h.issuePAT(t, "No Read Send Bot", []string{ScopeDraft, ScopeSend}, []string{h.sampleAcc.ID}, 20, 50, 20, nil)
	noReadFwdDraft := &db.Draft{
		AccountID:   h.sampleAcc.ID,
		FromAddress: "owner@sample.test",
		ToJSON:      `[{"address":"peer@example.test"}]`,
		Subject:     "Fwd Personal Att",
		TextBody:    "Body",
		CreatedBy:   "web",
	}
	_ = db.CreateDraft(ctx, h.store.DB(), noReadFwdDraft)
	_ = db.InsertDraftAttachment(ctx, h.store.DB(), &db.DraftAttachment{
		DraftID:            noReadFwdDraft.ID,
		Filename:           persAtts[0].Filename,
		ContentType:        persAtts[0].ContentType,
		Size:               persAtts[0].Size,
		SourceMessageID:    persWithAtt.Message.ID,
		SourceAttachmentID: persAtts[0].ID,
	})
	nrAtts, _ := db.ListDraftAttachments(ctx, h.store.DB(), noReadFwdDraft.ID)
	apvNR, err := h.mcpServer.ApproveDraftForMCPSend(ctx, noReadFwdDraft.ID, db.ComputeDraftContentDigest(noReadFwdDraft, nrAtts), 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend nr: %v", err)
	}
	isErrNR, nrRes := h.callTool(t, noReadSendPAT, "send_draft", map[string]any{
		"draft_id":        noReadFwdDraft.ID,
		"approval_token":  apvNR.ApprovalToken,
		"idempotency_key": "no-read-fwd-1",
	})
	if !isErrNR || nrRes["code"] != "not_found_or_denied" {
		t.Fatalf("PAT without read scope must not send forwarded source attachment: isErr=%v res=%v", isErrNR, nrRes)
	}
	if h.smtpDialer.sendCount() != 0 {
		t.Fatalf("SMTP must still have 0 sends across all P0-5 denied cases, got %d", h.smtpDialer.sendCount())
	}
}

// P1-1 Regression: Persistent mcp_send_quota_events atomically enforces hourly/daily limits under concurrency,
// works independently of mcp_audit_logs, releases quota on definitive pre-DATA SMTP 5xx failure,
// and permanently commits quota on delivered / delivered_pending_archive / delivery_uncertain.
func TestMCPSendQuotaAtomicConcurrencyAndAuditDecoupling(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()

	// PAT with hourly limit = 2, daily limit = 5.
	pat, _ := h.issuePAT(t, "Concurrent Quota Bot", AllScopes, []string{h.sampleAcc.ID}, 2, 5, 10, nil)

	// Prepare & approve 4 distinct drafts.
	type approvedDraft struct {
		id  string
		tok string
	}
	drafts := make([]approvedDraft, 4)
	for i := 0; i < 4; i++ {
		_, drf := h.callTool(t, pat, "create_draft", map[string]any{
			"account_id": h.sampleAcc.ID,
			"to":         []string{"alice@example.test"},
			"subject":    fmt.Sprintf("Quota Conc %d", i),
			"text_body":  "Body",
		})
		did := drf["draft_id"].(string)
		apv, err := h.mcpServer.ApproveDraftForMCPSend(ctx, did, drf["content_digest"].(string), 15*time.Minute)
		if err != nil {
			t.Fatalf("approve %d: %v", i, err)
		}
		drafts[i] = approvedDraft{id: did, tok: apv.ApprovalToken}
	}

	// Wipe mcp_audit_logs completely to prove quota enforcement does NOT rely on audit logs!
	if _, err := h.store.DB().ExecContext(ctx, `DELETE FROM mcp_audit_logs`); err != nil {
		t.Fatalf("clear audit logs: %v", err)
	}

	// Pause inside SMTP Dial so the first 2 concurrent sends are mid-flight while #3 and #4 race in!
	var inFlight atomic.Int32
	twoInFlight := make(chan struct{})
	releaseSMTP := make(chan struct{})
	h.smtpDialer.mu.Lock()
	h.smtpDialer.onDial = func(_ *db.Account) error {
		if inFlight.Add(1) == 2 {
			close(twoInFlight)
		}
		<-releaseSMTP
		return nil
	}
	h.smtpDialer.mu.Unlock()

	type callOut struct {
		isErr bool
		res   map[string]any
	}
	results := make(chan callOut, 4)
	startCh := make(chan struct{})
	for i := 0; i < 4; i++ {
		idx := i
		go func() {
			<-startCh
			isErr, res := h.callTool(t, pat, "send_draft", map[string]any{
				"draft_id":        drafts[idx].id,
				"approval_token":  drafts[idx].tok,
				"idempotency_key": fmt.Sprintf("conc-quota-%d", idx),
			})
			results <- callOut{isErr: isErr, res: res}
		}()
	}
	close(startCh)
	<-twoInFlight
	// Give the remaining 2 goroutines a moment to hit the atomic reservation gate while the first 2 are in-flight.
	time.Sleep(50 * time.Millisecond)
	close(releaseSMTP)

	succeeded := 0
	rateLimited := 0
	for i := 0; i < 4; i++ {
		r := <-results
		if !r.isErr && r.res["sent"] == true {
			succeeded++
		} else if r.isErr && r.res["code"] == "rate_limit_exceeded" {
			rateLimited++
		} else {
			t.Fatalf("unexpected concurrent quota outcome: %+v", r)
		}
	}
	if succeeded != 2 || rateLimited != 2 || h.smtpDialer.sendCount() != 2 {
		t.Fatalf("expected exactly 2 succeeded and 2 rate_limit_exceeded (smtp=2), got ok=%d limited=%d smtp=%d",
			succeeded, rateLimited, h.smtpDialer.sendCount())
	}

	// Part 2: Definitive SMTP pre-DATA 5xx failure MUST release reserved quota so next draft succeeds!
	rl1PAT, _ := h.issuePAT(t, "Release On 5xx Bot", AllScopes, []string{h.sampleAcc.ID}, 1, 5, 10, nil)
	h.smtpDialer.mu.Lock()
	h.smtpDialer.onDial = nil
	h.smtpDialer.onSend = func(attempt int, _ *db.Account, _ string, _ []string, _ []byte) error {
		if attempt == 3 {
			return errors.New("550 5.1.1 mailbox unavailable")
		}
		return nil
	}
	h.smtpDialer.mu.Unlock()

	_, dFail := h.callTool(t, rl1PAT, "create_draft", map[string]any{
		"account_id": h.sampleAcc.ID, "to": []string{"bad@example.test"}, "subject": "Will 550", "text_body": "Hi",
	})
	apvFail, _ := h.mcpServer.ApproveDraftForMCPSend(ctx, dFail["draft_id"].(string), dFail["content_digest"].(string), 15*time.Minute)
	isErrFail, resFail := h.callTool(t, rl1PAT, "send_draft", map[string]any{
		"draft_id": dFail["draft_id"], "approval_token": apvFail.ApprovalToken, "idempotency_key": "fail-550-1",
	})
	if !isErrFail || resFail["code"] != "smtp_delivery_failed" {
		t.Fatalf("expected smtp_delivery_failed on 550, got isErr=%v res=%v", isErrFail, resFail)
	}

	// Quota slot was released -> next draft under hourly=1 MUST succeed!
	_, dOK := h.callTool(t, rl1PAT, "create_draft", map[string]any{
		"account_id": h.sampleAcc.ID, "to": []string{"good@example.test"}, "subject": "Will Succeed", "text_body": "Hi",
	})
	apvOK, _ := h.mcpServer.ApproveDraftForMCPSend(ctx, dOK["draft_id"].(string), dOK["content_digest"].(string), 15*time.Minute)
	isErrOK, resOK := h.callTool(t, rl1PAT, "send_draft", map[string]any{
		"draft_id": dOK["draft_id"], "approval_token": apvOK.ApprovalToken, "idempotency_key": "ok-after-550",
	})
	if isErrOK || resOK["sent"] != true {
		t.Fatalf("expected send after released 550 failure to succeed, got isErr=%v res=%v", isErrOK, resOK)
	}
}

// P1-2 Regression: Retrying send_draft with the same idempotency_key after 'delivered_pending_archive'
// or 'delivery_uncertain' recovers local Sent archival / reports uncertain WITHOUT re-dialing SMTP
// and WITHOUT failing on the already-consumed approval token even while the draft still exists.
func TestMCPSendDraftIdempotencyRecoveryPendingArchiveAndUncertain(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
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
	clk := &testClock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	engine := archive.NewEngine(store, storageMgr, archive.WithClock(clk.Now))

	var failArchiveOnce atomic.Bool
	failArchiveOnce.Store(true)
	smtpDialer := &fakeSMTPDialer{}
	sender := smtpsend.NewService(
		store, storageMgr, engine, smtpDialer,
		smtpsend.NewCredentialResolver(cipher, nil),
		smtpsend.WithClock(clk.Now),
		smtpsend.WithSentIngestFunc(func(ctx context.Context, req archive.IngestRequest) (*archive.IngestResult, error) {
			if failArchiveOnce.CompareAndSwap(true, false) {
				return nil, errors.New("simulated transient disk full during Sent archive")
			}
			return engine.IngestLocal(ctx, req)
		}),
	)

	mcpSrv := NewServer(store, storageMgr, engine, sender, nil, Config{Clock: clk.Now})
	ts := httptest.NewServer(mcpSrv)
	t.Cleanup(ts.Close)

	encCreds, _ := cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "owner@sample.test", Password: "pw"})
	acc := &db.Account{
		Name: "example.org", Email: "owner@sample.test", ProviderType: "purelymail",
		SMTPHost: "smtp.purelymail.com", SMTPPort: 465, AuthType: "password",
		EncryptedCredentials: encCreds, Sensitivity: db.SensitivityPersonal,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	h := &mcpHarness{store: store, storageMgr: storageMgr, engine: engine, smtpDialer: smtpDialer, clock: clk, mcpServer: mcpSrv, httpSrv: ts, sampleAcc: acc}
	// Hourly limit = 1 so we ALSO verify delivered_pending_archive & delivery_uncertain commit quota!
	patPending, _ := h.issuePAT(t, "Recovery Bot", AllScopes, []string{acc.ID}, 1, 5, 10, nil)

	// Case 1: delivered_pending_archive -> draft STILL exists & approval token already consumed -> retry recovers locally with SMTP count == 1!
	_, drf := h.callTool(t, patPending, "create_draft", map[string]any{
		"account_id": acc.ID, "to": []string{"peer@example.test"}, "subject": "Recover Me", "text_body": "Body",
	})
	draftID := drf["draft_id"].(string)
	apv, err := mcpSrv.ApproveDraftForMCPSend(ctx, draftID, drf["content_digest"].(string), 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend: %v", err)
	}

	isErr1, res1 := h.callTool(t, patPending, "send_draft", map[string]any{
		"draft_id": draftID, "approval_token": apv.ApprovalToken, "idempotency_key": "idem-recover-1",
	})
	if !isErr1 || res1["code"] != "sent_archive_pending" {
		t.Fatalf("expected sent_archive_pending on 1st attempt, got isErr=%v res=%v", isErr1, res1)
	}
	if smtpDialer.sendCount() != 1 {
		t.Fatalf("expected 1 SMTP delivery on 1st attempt, got %d", smtpDialer.sendCount())
	}
	// Confirm draft still exists AND approval token was already consumed!
	drfMid, err := db.GetDraftByID(ctx, store.DB(), draftID)
	if err != nil || drfMid.ApprovalTokenHash != "" {
		t.Fatalf("expected draft still present with consumed approval token, drf=%+v err=%v", drfMid, err)
	}

	// Retry with same idempotency_key -> MUST recover local Sent archival, delete draft, keep SMTP sends == 1!
	isErr2, res2 := h.callTool(t, patPending, "send_draft", map[string]any{
		"draft_id": draftID, "approval_token": apv.ApprovalToken, "idempotency_key": "idem-recover-1",
	})
	if isErr2 || res2["sent"] != true || res2["deduplicated"] != true || res2["recovered"] != true {
		t.Fatalf("expected successful local archival recovery, got isErr=%v res=%v", isErr2, res2)
	}
	if smtpDialer.sendCount() != 1 {
		t.Fatalf("CRITICAL: recovery retry re-dialed SMTP! count=%d", smtpDialer.sendCount())
	}
	if _, err := db.GetDraftByID(ctx, store.DB(), draftID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected draft deleted after archival recovery, got err=%v", err)
	}

	// Verify quota was permanently committed (a brand-new draft under hourly=1 must now hit rate_limit_exceeded!).
	_, drfExtra := h.callTool(t, patPending, "create_draft", map[string]any{
		"account_id": acc.ID, "to": []string{"peer@example.test"}, "subject": "Over Quota", "text_body": "Hi",
	})
	apvExtra, _ := mcpSrv.ApproveDraftForMCPSend(ctx, drfExtra["draft_id"].(string), drfExtra["content_digest"].(string), 15*time.Minute)
	isErrRL, resRL := h.callTool(t, patPending, "send_draft", map[string]any{
		"draft_id": drfExtra["draft_id"], "approval_token": apvExtra.ApprovalToken, "idempotency_key": "idem-over-quota",
	})
	if !isErrRL || resRL["code"] != "rate_limit_exceeded" {
		t.Fatalf("expected rate_limit_exceeded after committed pending-archive send, got isErr=%v res=%v", isErrRL, resRL)
	}

	// Case 2: delivery_uncertain -> retry with same idempotency_key reports smtp_delivery_uncertain WITHOUT re-dialing SMTP!
	patUncertain, _ := h.issuePAT(t, "Uncertain Bot", AllScopes, []string{acc.ID}, 1, 5, 10, nil)
	smtpDialer.mu.Lock()
	smtpDialer.onSend = func(_ int, _ *db.Account, _ string, _ []string, _ []byte) error {
		return fmt.Errorf("%w: unexpected EOF after DATA", smtpsend.ErrSMTPDeliveryAmbiguous)
	}
	smtpDialer.mu.Unlock()
	beforeAttempts := smtpDialer.attempt.Load()

	_, drfUnc := h.callTool(t, patUncertain, "create_draft", map[string]any{
		"account_id": acc.ID, "to": []string{"peer@example.test"}, "subject": "Uncertain Send", "text_body": "Hi",
	})
	uncID := drfUnc["draft_id"].(string)
	apvUnc, _ := mcpSrv.ApproveDraftForMCPSend(ctx, uncID, drfUnc["content_digest"].(string), 15*time.Minute)

	isErrU1, resU1 := h.callTool(t, patUncertain, "send_draft", map[string]any{
		"draft_id": uncID, "approval_token": apvUnc.ApprovalToken, "idempotency_key": "idem-uncertain-1",
	})
	if !isErrU1 || resU1["code"] != "smtp_delivery_uncertain" {
		t.Fatalf("expected smtp_delivery_uncertain on 1st attempt, got isErr=%v res=%v", isErrU1, resU1)
	}
	if smtpDialer.attempt.Load() != beforeAttempts+1 {
		t.Fatalf("expected 1 SMTP attempt on ambiguous send")
	}

	// Retry with same idempotency_key -> MUST report smtp_delivery_uncertain (NOT approval_required!) and NEVER re-dial SMTP!
	isErrU2, resU2 := h.callTool(t, patUncertain, "send_draft", map[string]any{
		"draft_id": uncID, "approval_token": apvUnc.ApprovalToken, "idempotency_key": "idem-uncertain-1",
	})
	if !isErrU2 || resU2["code"] != "smtp_delivery_uncertain" {
		t.Fatalf("expected smtp_delivery_uncertain on retry, got isErr=%v res=%v", isErrU2, resU2)
	}
	if smtpDialer.attempt.Load() != beforeAttempts+1 {
		t.Fatalf("CRITICAL: delivery_uncertain retry re-dialed SMTP! attempts=%d", smtpDialer.attempt.Load())
	}
}

// P1-3 Regression: PAT authentication looks up candidates by non-secret token_prefix and verifies full
// SHA-256 hashes in constant time via crypto/subtle.ConstantTimeCompare.
func TestMCPPATPrefixLookupAndConstantTimeVerification(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()

	validPAT, tok := h.issuePAT(t, "Prefix Test Bot", DefaultScopes, nil, 20, 50, 20, nil)

	// 1) Valid PAT succeeds.
	resp, _ := h.rpcCall(t, validPAT, "ping", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid PAT, got %d", resp.StatusCode)
	}

	// 2) Same non-secret prefix with tampered secret tail MUST return 401!
	tamperedSamePrefix := validPAT[:len(validPAT)-4] + "0000"
	if tamperedSamePrefix == validPAT {
		tamperedSamePrefix = validPAT[:len(validPAT)-4] + "ffff"
	}
	resp, _ = h.rpcCall(t, tamperedSamePrefix, "ping", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for same-prefix tampered PAT, got %d", resp.StatusCode)
	}

	// 3) Prefix-only truncated token MUST return 401!
	resp, _ = h.rpcCall(t, tok.TokenPrefix, "ping", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for prefix-only token, got %d", resp.StatusCode)
	}

	// 4) Legacy v3 row with empty token_prefix still verifies in constant time when valid and rejects when tampered.
	legacyPlain, legacyHash, _, err := GeneratePAT()
	if err != nil {
		t.Fatalf("GeneratePAT legacy: %v", err)
	}
	if err := db.CreateMCPToken(ctx, h.store.DB(), &db.MCPToken{
		Name:        "Legacy Empty Prefix",
		TokenHash:   legacyHash,
		TokenPrefix: "",
		ScopesJSON:  `["read"]`,
		Enabled:     true,
		CreatedAt:   h.clock.Now(),
	}); err != nil {
		t.Fatalf("CreateMCPToken legacy: %v", err)
	}
	resp, _ = h.rpcCall(t, legacyPlain, "ping", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid legacy empty-prefix PAT, got %d", resp.StatusCode)
	}
	resp, _ = h.rpcCall(t, legacyPlain[:len(legacyPlain)-2]+"zz", "ping", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid legacy PAT, got %d", resp.StatusCode)
	}
}

// P1-4 Regression: MCP audit logs MUST enforce strict per-tool allowlist redaction (dropping search terms,
// email subjects/bodies/addresses, notes, secrets, and unknown nested keys) AND store ONLY canonical
// uppercase error codes (never raw upstream error strings).
func TestMCPAuditLogStrictAllowlistAndCanonicalErrorCodes(t *testing.T) {
	h := newMCPHarness(t)
	ctx := context.Background()

	ing, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.sampleAcc.ID,
		Raw:       strings.NewReader("From: sender@example.test\r\nTo: owner@sample.test\r\nSubject: Normal\r\nDate: Tue, 08 Dec 2026 10:00:00 +0000\r\n\r\nBody.\r\n"),
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}

	pat, tok := h.issuePAT(t, "Audit Redaction Bot", AllScopes, nil, 20, 50, 20, nil)

	// 1) search_messages with sensitive query/from/to + unknown nested keys.
	_, _ = h.callTool(t, pat, "search_messages", map[string]any{
		"query":        "SENSITIVE_QUERY_MARKER_991",
		"from":         "secret-ceo@corp.test",
		"to":           "secret-victim@corp.test",
		"account_id":   h.sampleAcc.ID,
		"limit":        10,
		"extra_nested": map[string]any{"leak_key": "UNKNOWN_NESTED_SECRET_882"},
	})

	// 2) copy_to_folder with sensitive note + unknown key.
	_, _ = h.callTool(t, pat, "copy_to_folder", map[string]any{
		"message_id":  ing.Message.ID,
		"folder_path": "Collect",
		"note":        "PRIVATE_TRIAGE_NOTE_773",
		"unknown_arg": "UNKNOWN_ARG_LEAK_774",
	})

	// 3) create_draft with sensitive subject/body/recipient + unknown key.
	_, drf := h.callTool(t, pat, "create_draft", map[string]any{
		"account_id":  h.sampleAcc.ID,
		"to":          []string{"private-rcpt@example.test"},
		"subject":     "PRIVATE_DRAFT_SUBJECT_665",
		"text_body":   "PRIVATE_DRAFT_BODY_666",
		"html_body":   "<p>PRIVATE_DRAFT_HTML_667</p>",
		"sneaky_blob": map[string]any{"x": "SNEAKY_NESTED_668"},
	})
	draftID := drf["draft_id"].(string)
	apv, err := h.mcpServer.ApproveDraftForMCPSend(ctx, draftID, drf["content_digest"].(string), 15*time.Minute)
	if err != nil {
		t.Fatalf("ApproveDraftForMCPSend: %v", err)
	}

	// 4) send_draft failing with a sensitive raw upstream SMTP error message!
	h.smtpDialer.mu.Lock()
	h.smtpDialer.onSend = func(_ int, _ *db.Account, _ string, _ []string, _ []byte) error {
		return errors.New("550 RAW_UPSTREAM_SMTP_DETAIL_LEAK_559 internal-relay.corp")
	}
	h.smtpDialer.mu.Unlock()
	isErr, _ := h.callTool(t, pat, "send_draft", map[string]any{
		"draft_id":        draftID,
		"approval_token":  apv.ApprovalToken,
		"idempotency_key": "SECRET_IDEM_KEY_558",
		"extra_field":     "EXTRA_SEND_LEAK_557",
	})
	if !isErr {
		t.Fatal("expected send_draft to fail with simulated SMTP error")
	}

	logs, err := db.QueryMCPAuditLogs(ctx, h.store.DB(), db.MCPAuditLogFilter{TokenID: tok.ID, Limit: 50})
	if err != nil || len(logs) < 4 {
		t.Fatalf("QueryMCPAuditLogs: len=%d err=%v", len(logs), err)
	}

	forbiddenStrings := []string{
		"SENSITIVE_QUERY_MARKER_991",
		"secret-ceo@corp.test",
		"secret-victim@corp.test",
		"UNKNOWN_NESTED_SECRET_882",
		"extra_nested",
		"PRIVATE_TRIAGE_NOTE_773",
		"UNKNOWN_ARG_LEAK_774",
		"unknown_arg",
		"private-rcpt@example.test",
		"PRIVATE_DRAFT_SUBJECT_665",
		"PRIVATE_DRAFT_BODY_666",
		"PRIVATE_DRAFT_HTML_667",
		"SNEAKY_NESTED_668",
		"sneaky_blob",
		apv.ApprovalToken,
		"SECRET_IDEM_KEY_558",
		"EXTRA_SEND_LEAK_557",
		"RAW_UPSTREAM_SMTP_DETAIL_LEAK_559",
		"internal-relay.corp",
	}

	foundSendErrCode := false
	foundSearchSummary := false
	for _, l := range logs {
		combined := l.ArgsSummaryJSON + "\n" + l.ErrorMessage
		for _, bad := range forbiddenStrings {
			if strings.Contains(combined, bad) {
				t.Fatalf("AUDIT LOG LEAKED FORBIDDEN VALUE %q in tool=%s args=%s err=%s", bad, l.ToolName, l.ArgsSummaryJSON, l.ErrorMessage)
			}
		}
		if l.ToolName == "send_draft" && l.Outcome == "error" {
			foundSendErrCode = true
			if l.ErrorMessage != "SMTP_DELIVERY_FAILED" {
				t.Fatalf("expected canonical error code SMTP_DELIVERY_FAILED in audit log, got %q", l.ErrorMessage)
			}
		}
		if l.ToolName == "search_messages" {
			foundSearchSummary = true
			if !strings.Contains(l.ArgsSummaryJSON, `"query_len":26`) || !strings.Contains(l.ArgsSummaryJSON, `"limit":10`) {
				t.Fatalf("expected structured allowlist fields in search_messages audit summary, got %s", l.ArgsSummaryJSON)
			}
		}
	}
	if !foundSendErrCode || !foundSearchSummary {
		t.Fatalf("missing expected audit entries: foundSendErrCode=%v foundSearchSummary=%v", foundSendErrCode, foundSearchSummary)
	}
}

func TestMCPGetMessageLongHTMLOnlyFullBodyAndAccurateTruncation(t *testing.T) {
	ctx := context.Background()
	h := newMCPHarness(t)
	pat, _ := h.issuePAT(t, "long-html-reader", []string{ScopeRead}, []string{h.sampleAcc.ID}, 100, 500, 10, nil)

	// Case 1: HTML-only email ~80 KiB plain text (>64 KiB index cap, <131072 max_body_chars).
	// MCP get_message(max_body_chars=131072) must return the full body including tail and body_truncated=false.
	const tail80K = "TAIL_MARKER_80K_HTML_ONLY"
	html80K := "<html><body><p>" + strings.Repeat("Billing record line for quarterly audit review. ", 1700) + "</p><p>" + tail80K + "</p></body></html>"
	raw80K := strings.Join([]string{
		"From: billing@partner.test",
		"To: owner@sample.test",
		"Date: Tue, 08 Dec 2026 12:00:00 +0000",
		"Message-ID: <mcp-html-80k@partner.test>",
		"Subject: 80K HTML Statement",
		"MIME-Version: 1.0",
		"Content-Type: text/html; charset=utf-8",
		"",
		html80K,
	}, "\r\n")
	ing80K, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.sampleAcc.ID,
		Raw:       strings.NewReader(raw80K),
	})
	if err != nil {
		t.Fatalf("IngestLocal 80K: %v", err)
	}
	if strings.Contains(ing80K.Message.TextBody, tail80K) {
		t.Fatal("test setup error: 80K indexed TextBody must be capped before tail80K")
	}

	isErr, res80K := h.callTool(t, pat, "get_message", map[string]any{
		"message_id":     ing80K.Message.ID,
		"max_body_chars": maxGetMessageMaxChars,
	})
	if isErr {
		t.Fatalf("get_message 80K failed: %+v", res80K)
	}
	body80K, _ := res80K["text_body"].(string)
	trunc80K, _ := res80K["body_truncated"].(bool)
	if !strings.Contains(body80K, tail80K) || len(body80K) <= mimeparse.MaxIndexedHTMLTextBytes {
		t.Fatalf("expected full >64 KiB HTML body with tail marker, got len=%d hasTail=%v", len(body80K), strings.Contains(body80K, tail80K))
	}
	if trunc80K {
		t.Fatalf("expected body_truncated=false for ~80K body under max_body_chars=%d", maxGetMessageMaxChars)
	}

	// Case 2: HTML-only email >131072 chars (~145 KiB plain text), including when stored
	// text_body contains arbitrary/older-parser text with text_body_derived=1.
	// MCP get_message(max_body_chars=131072) must return 131072 runes and body_truncated=true (never false!).
	html145K := "<html><body><p>" + strings.Repeat("Extended statement ledger entry item 0123456789. ", 3100) + "</p></body></html>"
	raw145K := strings.Join([]string{
		"From: billing@partner.test",
		"To: owner@sample.test",
		"Date: Tue, 08 Dec 2026 12:05:00 +0000",
		"Message-ID: <mcp-html-145k@partner.test>",
		"Subject: 145K HTML Statement",
		"MIME-Version: 1.0",
		"Content-Type: text/html; charset=utf-8",
		"",
		html145K,
	}, "\r\n")
	ing145K, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.sampleAcc.ID,
		Raw:       strings.NewReader(raw145K),
	})
	if err != nil {
		t.Fatalf("IngestLocal 145K: %v", err)
	}
	if !ing145K.Message.TextBodyDerived {
		t.Fatal("expected text_body_derived=true for 145K HTML-only email")
	}
	if len(ing145K.Message.TextBody) > mimeparse.MaxIndexedHTMLTextBytes {
		t.Fatalf("expected capped indexed TextBody <= %d, got %d", mimeparse.MaxIndexedHTMLTextBytes, len(ing145K.Message.TextBody))
	}
	// Overwrite text_body with legacy/different-parser text while keeping text_body_derived=1.
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE messages SET text_body = 'LEGACY_PARSER_INDEX_SNAPSHOT' WHERE id = ?`, ing145K.Message.ID); err != nil {
		t.Fatalf("overwrite derived text_body: %v", err)
	}

	isErr, res145K := h.callTool(t, pat, "get_message", map[string]any{
		"message_id":     ing145K.Message.ID,
		"max_body_chars": maxGetMessageMaxChars,
	})
	if isErr {
		t.Fatalf("get_message 145K failed: %+v", res145K)
	}
	body145K, _ := res145K["text_body"].(string)
	trunc145K, _ := res145K["body_truncated"].(bool)
	if !trunc145K {
		t.Fatalf("expected body_truncated=true for >%d-char HTML-only message, got false (returned runes=%d)",
			maxGetMessageMaxChars, utf8.RuneCountInString(body145K))
	}
	if gotRunes := utf8.RuneCountInString(body145K); gotRunes != maxGetMessageMaxChars {
		t.Fatalf("expected exactly %d runes returned, got %d", maxGetMessageMaxChars, gotRunes)
	}

	// Case 3: Genuine multipart/alternative whose text/plain is BYTE-FOR-BYTE IDENTICAL to
	// the 64 KiB HTML prefix (text_body_derived=0) MUST return the genuine text/plain verbatim
	// without substituting the full HTML tail!
	exact64KPrefix := mimeparse.HTMLToIndexedPlainText(html80K, mimeparse.MaxIndexedHTMLTextBytes)
	rawAlt := strings.Join([]string{
		"From: billing@partner.test",
		"To: owner@sample.test",
		"Date: Tue, 08 Dec 2026 12:10:00 +0000",
		"Message-ID: <mcp-alt-priority@partner.test>",
		"Subject: Multipart Identical 64K Prefix",
		"MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="mcp-alt-b1"`,
		"",
		"--mcp-alt-b1",
		"Content-Type: text/plain; charset=utf-8",
		"",
		exact64KPrefix,
		"--mcp-alt-b1",
		"Content-Type: text/html; charset=utf-8",
		"",
		html80K,
		"--mcp-alt-b1--",
	}, "\r\n")
	ingAlt, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: h.sampleAcc.ID,
		Raw:       strings.NewReader(rawAlt),
	})
	if err != nil {
		t.Fatalf("IngestLocal alt: %v", err)
	}
	if ingAlt.Message.TextBodyDerived {
		t.Fatal("expected text_body_derived=false for genuine multipart/alternative")
	}
	isErr, resAlt := h.callTool(t, pat, "get_message", map[string]any{
		"message_id":     ingAlt.Message.ID,
		"max_body_chars": maxGetMessageMaxChars,
	})
	if isErr {
		t.Fatalf("get_message alt failed: %+v", resAlt)
	}
	gotAlt, _ := resAlt["text_body"].(string)
	if gotAlt != exact64KPrefix {
		t.Fatalf("genuine text/plain (text_body_derived=0) was wrongly replaced: got len=%d want len=%d hasTail=%v",
			len(gotAlt), len(exact64KPrefix), strings.Contains(gotAlt, tail80K))
	}
	if trunc, _ := resAlt["body_truncated"].(bool); trunc {
		t.Fatal("expected body_truncated=false for 64 KiB genuine text/plain under max_body_chars=131072")
	}
}
