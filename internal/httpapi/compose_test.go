package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
	"github.com/nil-err/letterroost/internal/webhook"
)

type capturedSend struct {
	EnvelopeFrom string
	RcptTo       []string
	Raw          []byte
}

type mockSMTPDialer struct {
	mu       sync.Mutex
	sends    []capturedSend
	failNext error
}

func (m *mockSMTPDialer) Dial(_ context.Context, _ *db.Account, _ smtpsend.SMTPAuth) (smtpsend.SMTPClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNext != nil {
		err := m.failNext
		m.failNext = nil
		return nil, err
	}
	return &mockSMTPClient{parent: m}, nil
}

type mockSMTPClient struct {
	parent *mockSMTPDialer
}

func (c *mockSMTPClient) Send(_ context.Context, envelopeFrom string, rcptTo []string, raw io.Reader) error {
	b, err := io.ReadAll(raw)
	if err != nil {
		return err
	}
	c.parent.mu.Lock()
	c.parent.sends = append(c.parent.sends, capturedSend{
		EnvelopeFrom: envelopeFrom,
		RcptTo:       append([]string(nil), rcptTo...),
		Raw:          b,
	})
	c.parent.mu.Unlock()
	return nil
}

func (c *mockSMTPClient) Close() error { return nil }

type composeTestHarness struct {
	*testAPIHarness
	dataDir string
	dialer  *mockSMTPDialer
}

func newComposeTestHarness(t *testing.T, maxAttBytes int64) *composeTestHarness {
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
	engine := archive.NewEngine(store, storageMgr)

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	pass := "test-compose-pass!"
	passHash, _ := auth.HashPasswordWithParams(pass, auth.Argon2Params{
		Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	totpSecret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	sessions, _ := auth.NewSessionManager([]byte("compose-session-secret-32-bytes!!"), auth.WithSessionClock(func() time.Time { return now }))
	limiter := auth.NewLoginLimiter(5, 5*time.Minute, func() time.Time { return now })

	dialer := &mockSMTPDialer{}
	sender := smtpsend.NewService(store, storageMgr, engine, dialer, smtpsend.NewCredentialResolver(cipher, nil),
		smtpsend.WithClock(func() time.Time { return now }))

	allowPrivate := true
	apiSrv, err := NewServer(store, storageMgr, cipher, engine, nil, nil, sessions, limiter, Config{
		AdminUser:               "admin",
		AdminPasswordHash:       passHash,
		AdminTOTPSecret:         totpSecret,
		Clock:                   func() time.Time { return now },
		Sender:                  sender,
		WebhookWorker:           webhook.NewWorker(store, cipher, webhook.Config{Clock: func() time.Time { return now }, AllowPrivateNetworks: &allowPrivate}),
		MaxDraftAttachmentBytes: maxAttBytes,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(ts.Close)

	return &composeTestHarness{
		testAPIHarness: &testAPIHarness{
			server:     ts,
			store:      store,
			storageMgr: storageMgr,
			cipher:     cipher,
			engine:     engine,
			totpSecret: totpSecret,
			password:   pass,
			now:        now,
		},
		dataDir: dataDir,
		dialer:  dialer,
	}
}

func uploadMultipartFile(t *testing.T, client *http.Client, endpoint, origin, filename string, data []byte, ifMatch ...string) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("write multipart file: %v", err)
	}
	_ = mw.Close()

	req, err := http.NewRequest(http.MethodPost, endpoint, &buf)
	if err != nil {
		t.Fatalf("NewRequest multipart: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if len(ifMatch) != 0 {
		req.Header.Set("If-Match", ifMatch[0])
	}
	req.Header.Set("Accept", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("multipart POST failed: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, raw
}

func TestHTTPAPIM2IdentitiesDraftsAttachmentsComposeContextAndSend(t *testing.T) {
	ctx := context.Background()
	h := newComposeTestHarness(t, 256) // 256-byte limit to easily test 413 enforcement
	client := newAuthedClient(t, h.testAPIHarness)

	// 1) Create Purelymail account with allow_custom_from & allowed_from_domains.
	resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
		"name":                 "example.org",
		"email":                "owner@example.org",
		"provider_type":        "purelymail",
		"auth_type":            "password",
		"password":             "purely-pass",
		"allow_custom_from":    true,
		"allowed_from_domains": []string{"@Example.org"},
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create purelymail account: %d %s", resp.StatusCode, string(raw))
	}
	var accWrap struct {
		Account accountDTO `json:"account"`
	}
	_ = json.Unmarshal(raw, &accWrap)
	accID := accWrap.Account.ID
	if !accWrap.Account.AllowCustomFrom || len(accWrap.Account.AllowedFromDomains) != 1 || accWrap.Account.AllowedFromDomains[0] != "example.org" {
		t.Fatalf("expected normalized allowed_from_domains=[example.org], got %+v", accWrap.Account)
	}

	// 2) Auth & CSRF guard on new M2 endpoints.
	anon := &http.Client{}
	unauthResp, _ := doJSON(t, anon, http.MethodGet, h.server.URL+"/api/drafts", nil, h.server.URL)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated GET /api/drafts, got %d", unauthResp.StatusCode)
	}
	csrfResp, _ := doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts", map[string]any{"account_id": accID}, "https://evil.example.net")
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF on cross-origin POST /api/drafts, got %d", csrfResp.StatusCode)
	}

	// 3) Identities CRUD (GET/POST/PUT/DELETE) + single-default invariant + CRLF reject.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+accID+"/identities", map[string]any{
		"email":        "owner@example.org",
		"display_name": "Demo Primary",
		"signature":    "Regards,\nHan",
		"is_default":   true,
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create identity 1: %d %s", resp.StatusCode, string(raw))
	}
	var idn1Wrap struct {
		Identity identityDTO `json:"identity"`
	}
	_ = json.Unmarshal(raw, &idn1Wrap)

	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+accID+"/identities", map[string]any{
		"email":        "billing@example.org",
		"display_name": "Billing Alias",
		"reply_to":     "finance@example.org",
		"is_default":   true,
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create identity 2: %d %s", resp.StatusCode, string(raw))
	}
	var idn2Wrap struct {
		Identity identityDTO `json:"identity"`
	}
	_ = json.Unmarshal(raw, &idn2Wrap)

	// Duplicate identity email must return 409 Conflict.
	resp, _ = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+accID+"/identities", map[string]any{
		"email": "billing@example.org",
	}, h.server.URL)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate identity, got %d", resp.StatusCode)
	}
	// CRLF in display_name must return 400.
	resp, _ = doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts/"+accID+"/identities", map[string]any{
		"email":        "bad@example.org",
		"display_name": "Bad\r\nHeader",
	}, h.server.URL)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on CRLF identity display_name, got %d", resp.StatusCode)
	}

	// Switch default back to idn1 via PUT and verify GET lists both with only idn1 default.
	resp, raw = doJSON(t, client, http.MethodPut, h.server.URL+"/api/accounts/"+accID+"/identities/"+idn1Wrap.Identity.ID, map[string]any{
		"email":        "owner@example.org",
		"display_name": "Demo Updated",
		"signature":    "Updated Sig",
		"is_default":   true,
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update identity 1: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/accounts/"+accID+"/identities", nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list identities: %d %s", resp.StatusCode, string(raw))
	}
	var idnList struct {
		Identities []identityDTO `json:"identities"`
	}
	_ = json.Unmarshal(raw, &idnList)
	if len(idnList.Identities) != 2 || idnList.Identities[0].ID != idn1Wrap.Identity.ID || !idnList.Identities[0].IsDefault || idnList.Identities[1].IsDefault {
		t.Fatalf("unexpected identities after default switch: %+v", idnList.Identities)
	}

	// 4) Ingest a received email with Delivered-To: shop@example.org + an attachment, then test PUT /api/accounts/:id
	//    updating SMTP & custom-from settings (must succeed even though archived message exists!).
	origComposed, err := smtpsend.ComposeMIME(smtpsend.ComposeInput{
		From:        mimeparse.Address{Name: "Shop", Address: "orders@shop.test"},
		To:          []mimeparse.Address{{Address: "shop@example.org"}, {Address: "teammate@shop.test"}},
		Subject:     "Order #8848",
		TextBody:    "Your order receipt is attached.",
		MessageID:   "<order-8848@shop.test>",
		Attachments: []smtpsend.AttachmentPayload{{Filename: "receipt.txt", ContentType: "text/plain", Data: []byte("RECEIPT-8848")}},
	})
	if err != nil {
		t.Fatalf("compose orig: %v", err)
	}
	origIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: accID,
		Raw:       bytes.NewReader(append([]byte("Delivered-To: shop@example.org\r\n"), origComposed.Raw...)),
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}
	origAtts, _ := db.ListAttachmentsByMessage(ctx, h.store.DB(), origIng.Message.ID)

	// PUT /api/accounts/:id updates allow_custom_from, allowed_from_domains, smtp_host, smtp_port without touching locked IMAP fields.
	resp, raw = doJSON(t, client, http.MethodPut, h.server.URL+"/api/accounts/"+accID, map[string]any{
		"allow_custom_from":    true,
		"allowed_from_domains": []string{"example.org", "alias.example.org"},
		"smtp_host":            "smtp.purelymail.com",
		"smtp_port":            465,
		"append_sent_imap":     false,
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/accounts/:id non-identity update failed: %d %s", resp.StatusCode, string(raw))
	}

	// 5) Test GET /api/messages/:id/compose-context?mode=reply_all & POST /api/messages/:id/reply-context.
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/messages/"+origIng.Message.ID+"/compose-context?mode=reply_all", nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("compose-context reply_all: %d %s", resp.StatusCode, string(raw))
	}
	var ccResp composeContextResponse
	_ = json.Unmarshal(raw, &ccResp)
	if ccResp.SuggestedFrom.Address != "shop@example.org" || ccResp.SuggestedFrom.MatchSource != "delivered_to" {
		t.Fatalf("unexpected Smart Reply-From in compose-context: %+v", ccResp.SuggestedFrom)
	}
	if ccResp.Subject != "Re: Order #8848" || ccResp.InReplyTo != "<order-8848@shop.test>" {
		t.Fatalf("unexpected compose-context subject/in_reply_to: %q / %q", ccResp.Subject, ccResp.InReplyTo)
	}

	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/messages/"+origIng.Message.ID+"/reply-context", map[string]string{"mode": "forward"}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST reply-context forward: %d %s", resp.StatusCode, string(raw))
	}
	var fwdResp composeContextResponse
	_ = json.Unmarshal(raw, &fwdResp)
	if fwdResp.Subject != "Fwd: Order #8848" || len(fwdResp.ForwardAttachments) != 1 || fwdResp.ForwardAttachments[0].ID != origAtts[0].ID {
		t.Fatalf("unexpected forward context: %+v", fwdResp)
	}

	// 6) Drafts CRUD + Attachments upload + 413 oversized limit + delete attachment + nav drafts count.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts", map[string]any{
		"account_id":                accID,
		"from_address":              "amazon@example.org",
		"from_name":                 "Demo Amazon",
		"mode":                      "forward",
		"to":                        []string{"dest@example.com"},
		"bcc":                       []string{"secret@hidden.test"},
		"subject":                   "Fwd: Order #8848",
		"text_body":                 "Forwarding receipt + note.",
		"forward_source_message_id": origIng.Message.ID,
		"forward_attachment_ids":    []string{origAtts[0].ID},
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/drafts: %d %s", resp.StatusCode, string(raw))
	}
	var drfWrap struct {
		Draft draftDTO `json:"draft"`
	}
	_ = json.Unmarshal(raw, &drfWrap)
	draftID := drfWrap.Draft.ID
	if len(drfWrap.Draft.Attachments) != 1 || !drfWrap.Draft.Attachments[0].IsForwarded {
		t.Fatalf("expected 1 forwarded attachment on draft, got %+v", drfWrap.Draft.Attachments)
	}

	// Verify GET /api/nav/tree reports unified.drafts == 1.
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/nav/tree", nil, h.server.URL)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"drafts":1`) {
		t.Fatalf("expected unified.drafts=1 in nav/tree, got %d %s", resp.StatusCode, string(raw))
	}

	// Upload a valid attachment (<= 256 bytes) AND an oversized attachment (> 256 bytes -> 413).
	resp, raw = uploadMultipartFile(t, client, h.server.URL+"/api/drafts/"+draftID+"/attachments", h.server.URL, "note.txt", []byte("small note"), fmt.Sprintf("%q", drfWrap.Draft.ContentDigest))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload draft attachment: %d %s", resp.StatusCode, string(raw))
	}
	var attWrap struct {
		Attachment    draftAttachmentDTO `json:"attachment"`
		ContentDigest string             `json:"content_digest"`
	}
	_ = json.Unmarshal(raw, &attWrap)

	bigResp, _ := uploadMultipartFile(t, client, h.server.URL+"/api/drafts/"+draftID+"/attachments", h.server.URL, "big.bin", bytes.Repeat([]byte("X"), 400), fmt.Sprintf("%q", attWrap.ContentDigest))
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized attachment, got %d", bigResp.StatusCode)
	}

	// Upload and delete a second attachment to verify DELETE /api/drafts/:id/attachments/:attId.
	resp, raw = uploadMultipartFile(t, client, h.server.URL+"/api/drafts/"+draftID+"/attachments", h.server.URL, "temp.txt", []byte("to delete"), fmt.Sprintf("%q", attWrap.ContentDigest))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload temp attachment: %d %s", resp.StatusCode, string(raw))
	}
	var tempAttWrap struct {
		Attachment    draftAttachmentDTO `json:"attachment"`
		ContentDigest string             `json:"content_digest"`
	}
	_ = json.Unmarshal(raw, &tempAttWrap)
	resp, _ = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/drafts/"+draftID+"/attachments/"+tempAttWrap.Attachment.ID, nil, h.server.URL, fmt.Sprintf("%q", tempAttWrap.ContentDigest))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete draft attachment: %d", resp.StatusCode)
	}

	// 7) Send draft via POST /api/drafts/:id/send with idempotency_key.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts/"+draftID+"/send", map[string]any{
		"idempotency_key": "http-idem-1",
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/drafts/:id/send: %d %s", resp.StatusCode, string(raw))
	}
	var sendResp struct {
		Sent         bool              `json:"sent"`
		Deduplicated bool              `json:"deduplicated"`
		FromAddress  string            `json:"from_address"`
		Message      messageSummaryDTO `json:"message"`
	}
	_ = json.Unmarshal(raw, &sendResp)
	if !sendResp.Sent || sendResp.Deduplicated || sendResp.FromAddress != "amazon@example.org" || !sendResp.Message.IsSent || sendResp.Message.AttachmentCount != 2 {
		t.Fatalf("unexpected send draft response: %+v", sendResp)
	}

	// Draft & temp attachment dir must be cleaned up!
	if _, err := os.Stat(filepath.Join(h.dataDir, "drafts", draftID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected draft temp dir removed after send, got err=%v", err)
	}

	// Re-sending SAME draft with SAME idempotency_key returns 200 deduplicated=true and ZERO duplicate SMTP send!
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts/"+draftID+"/send", map[string]any{
		"idempotency_key": "http-idem-1",
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent replay failed: %d %s", resp.StatusCode, string(raw))
	}
	var replayResp struct {
		Deduplicated bool              `json:"deduplicated"`
		Message      messageSummaryDTO `json:"message"`
	}
	_ = json.Unmarshal(raw, &replayResp)
	if !replayResp.Deduplicated || replayResp.Message.ID != sendResp.Message.ID {
		t.Fatalf("expected deduplicated replay of %s, got %+v", sendResp.Message.ID, replayResp)
	}

	// 8) Direct send via POST /api/send: rejects unauthorized domain (400), succeeds on allowed alias (200).
	resp, _ = doJSON(t, client, http.MethodPost, h.server.URL+"/api/send", map[string]any{
		"account_id":   accID,
		"from_address": "spoof@unauthorized.test",
		"to":           []string{"dest@example.com"},
		"subject":      "Bad Domain",
		"text_body":    "Nope",
	}, h.server.URL)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unauthorized custom domain, got %d", resp.StatusCode)
	}

	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/send", map[string]any{
		"account_id":      accID,
		"from_address":    "direct@alias.example.org",
		"to":              []string{"dest@example.com"},
		"subject":         "Direct Send OK",
		"text_body":       "Hello directly!",
		"idempotency_key": "direct-idem-1",
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/send failed: %d %s", resp.StatusCode, string(raw))
	}

	h.dialer.mu.Lock()
	totalSends := len(h.dialer.sends)
	firstSend := h.dialer.sends[0]
	h.dialer.mu.Unlock()
	if totalSends != 2 {
		t.Fatalf("expected exactly 2 SMTP deliveries (1 draft + 1 direct, 0 duplicates), got %d", totalSends)
	}
	if firstSend.EnvelopeFrom != "amazon@example.org" || strings.Contains(strings.ToLower(string(firstSend.Raw)), "secret@hidden.test") {
		t.Fatalf("first SMTP wire capture invalid: from=%q", firstSend.EnvelopeFrom)
	}

	// 9) Delete identity cleanup check.
	resp, _ = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/accounts/"+accID+"/identities/"+idn2Wrap.Identity.ID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE identity failed: %d", resp.StatusCode)
	}
}

func TestAccountHistoryLocksLoginAndIMAPButAllowsReconnect(t *testing.T) {
	ctx := context.Background()
	h := newComposeTestHarness(t, 256)
	client := newAuthedClient(t, h.testAPIHarness)
	resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/accounts", map[string]any{
		"name": "Archive", "email": "owner@example.invalid", "username": "archive-login",
		"password": "fixture-old", "imap_host": "imap.example.invalid", "imap_port": 993,
		"smtp_host": "smtp.example.invalid", "smtp_port": 465,
	}, h.server.URL)
	var created struct{ Account accountDTO }
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(raw, &created) != nil {
		t.Fatalf("create account: status %d %s", resp.StatusCode, raw)
	}
	id := created.Account.ID
	if _, err := h.engine.IngestLocal(ctx, archive.IngestRequest{AccountID: id, Raw: strings.NewReader("From: sender@example.invalid\r\nTo: owner@example.invalid\r\nSubject: Fixture\r\n\r\nBody\r\n")}); err != nil {
		t.Fatal(err)
	}
	endpoint := h.server.URL + "/api/accounts/" + id
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{"imap-port", map[string]any{"imap_port": 1993}},
		{"smtp-host", map[string]any{"smtp_host": "other.invalid"}},
		{"username", map[string]any{"username": "other-login", "password": "fixture-new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := doJSON(t, client, http.MethodPut, endpoint, tc.payload, h.server.URL)
			if resp.StatusCode != http.StatusConflict {
				t.Fatalf("status %d, want 409", resp.StatusCode)
			}
		})
	}
	resp, raw = doJSON(t, client, http.MethodPut, endpoint, map[string]any{"password": "fixture-rotated"}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rotate password: %d %s", resp.StatusCode, raw)
	}
	account, err := db.GetAccountByID(ctx, h.store.DB(), id)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := h.cipher.DecryptCredentials(account.EncryptedCredentials)
	if err != nil || creds.Username != "archive-login" || creds.Password != "fixture-rotated" ||
		account.IMAPPort != 993 || account.SMTPPort != 465 {
		t.Fatal("password-only rotation changed the login or ports")
	}
	resp, _ = doJSON(t, client, http.MethodPost, endpoint+"/disable", map[string]any{}, h.server.URL)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	account, _ = db.GetAccountByID(ctx, h.store.DB(), id)
	creds, err = h.cipher.DecryptCredentials(account.EncryptedCredentials)
	if err != nil || creds.Username != "archive-login" || creds.HasPassword() || creds.HasOAuthToken() {
		t.Fatal("expected only login binding")
	}
	resp, _ = doJSON(t, client, http.MethodPut, endpoint, map[string]any{"password": "fixture-new", "smtp_port": 2465}, h.server.URL)
	account, _ = db.GetAccountByID(ctx, h.store.DB(), id)
	creds, err = h.cipher.DecryptCredentials(account.EncryptedCredentials)
	if resp.StatusCode != 200 || err != nil || creds.Username != "archive-login" || account.SyncStatus != "idle" || account.SMTPPort != 2465 {
		t.Fatal("reconnect failed")
	}
	resp, _ = doJSON(t, client, http.MethodPut, endpoint, map[string]any{"auth_type": "oauth2"}, h.server.URL)
	account, _ = db.GetAccountByID(ctx, h.store.DB(), id)
	if resp.StatusCode != 200 || account.AuthType != "oauth2" || account.EncryptedCredentials != "" {
		t.Fatal("upgrade failed")
	}
}

func TestDraftAttachmentMutationsRejectUnreviewedContent(t *testing.T) {
	ctx := context.Background()
	h := newComposeTestHarness(t, 256)
	client := newAuthedClient(t, h.testAPIHarness)
	account := &db.Account{Name: "Approval", Email: "owner@example.invalid", Sensitivity: db.SensitivityPersonal}
	if err := db.CreateAccount(ctx, h.store.DB(), account); err != nil {
		t.Fatal(err)
	}
	d := &db.Draft{AccountID: account.ID, Subject: "Original", TextBody: "Reviewed",
		ToJSON: mimeparse.FormatAddressesJSON([]mimeparse.Address{{Address: "recipient@example.invalid"}})}
	if err := db.CreateDraft(ctx, h.store.DB(), d); err != nil {
		t.Fatal(err)
	}
	endpoint := h.server.URL + "/api/drafts/" + d.ID
	getDraft := func() draftDTO {
		t.Helper()
		resp, raw := doJSON(t, client, http.MethodGet, endpoint, nil, h.server.URL)
		var wrapper struct{ Draft draftDTO }
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &wrapper) != nil || wrapper.Draft.ContentDigest == "" {
			t.Fatalf("load draft: %d %s", resp.StatusCode, raw)
		}
		return wrapper.Draft
	}
	first := getDraft()
	resp, raw := uploadMultipartFile(t, client, endpoint+"/attachments", h.server.URL, "first.txt", []byte("fixture"), fmt.Sprintf("%q", first.ContentDigest))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("fresh upload: %d %s", resp.StatusCode, raw)
	}
	reviewed := getDraft()
	resp, raw = doJSON(t, client, http.MethodPut, endpoint, map[string]any{"subject": "Changed", "text_body": "Unreviewed", "to": []string{"other@example.invalid"}}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("change draft: %d %s", resp.StatusCode, raw)
	}
	current := getDraft()

	t.Run("upload", func(t *testing.T) {
		resp, raw := uploadMultipartFile(t, client, endpoint+"/attachments", h.server.URL, "stale.txt", []byte("fixture"), fmt.Sprintf("%q", reviewed.ContentDigest))
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("stale upload: %d %s", resp.StatusCode, raw)
		}
	})
	remove := func(digest string) (int, []byte) {
		t.Helper()
		resp, raw := doJSON(t, client, http.MethodDelete, endpoint+"/attachments/"+reviewed.Attachments[0].ID, nil, h.server.URL, fmt.Sprintf("%q", digest))
		return resp.StatusCode, raw
	}
	t.Run("delete", func(t *testing.T) {
		if code, raw := remove(reviewed.ContentDigest); code != http.StatusConflict {
			t.Fatalf("stale delete: %d %s", code, raw)
		}
	})
	resp, _ = doJSON(t, client, http.MethodPut, endpoint, map[string]any{"text_body": "Stale editor"}, h.server.URL, fmt.Sprintf("%q", reviewed.ContentDigest))
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale save status: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, client, http.MethodPost, endpoint+"/approve-mcp-send", map[string]any{"expected_content_digest": reviewed.ContentDigest}, h.server.URL)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale approval status: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, client, http.MethodPost, endpoint+"/send", map[string]any{"expected_content_digest": reviewed.ContentDigest}, h.server.URL)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale send status: %d", resp.StatusCode)
	}
	if after := getDraft(); after.ContentDigest != current.ContentDigest {
		t.Fatal("a stale mutation changed the draft")
	}
	if code, raw := remove(current.ContentDigest); code != http.StatusOK {
		t.Fatalf("reviewed delete: %d %s", code, raw)
	}
	approved := getDraft()
	resp, raw = doJSON(t, client, http.MethodPost, endpoint+"/approve-mcp-send", map[string]any{"expected_content_digest": approved.ContentDigest}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve refreshed draft: %d %s", resp.StatusCode, raw)
	}
}
