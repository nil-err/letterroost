package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/imapsync"
	"github.com/nil-err/letterroost/internal/mcp"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
	"github.com/nil-err/letterroost/internal/webhook"
)

func buildMultipartCIDEmail(t *testing.T, subject string, pngBytes, pdfBytes []byte) []byte {
	t.Helper()
	return []byte(strings.Join([]string{
		"Message-ID: <wave2-" + strings.ReplaceAll(strings.ToLower(subject), " ", "-") + "@example.com>",
		"From: Billing <billing@example.com>",
		"To: Owner <owner@example.com>",
		"Subject: " + subject,
		"Date: Tue, 08 Dec 2026 09:00:00 +0000",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="W2MIXED"`,
		"",
		"--W2MIXED",
		`Content-Type: multipart/related; boundary="W2REL"`,
		"",
		"--W2REL",
		"Content-Type: text/html; charset=utf-8",
		"",
		`<html><body><p>Receipt body</p><img src="cid:logo@example.com" alt="logo"><img src="cid:evil-svg@example.com" alt="svg"><img src="cid:missing@example.com" alt="missing"></body></html>`,
		"--W2REL",
		`Content-Type: image/png; name="logo.png"`,
		`Content-Disposition: inline; filename="logo.png"`,
		`Content-ID: <logo@example.com>`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(pngBytes),
		"--W2REL",
		`Content-Type: image/svg+xml; name="bad.svg"`,
		`Content-Disposition: inline; filename="bad.svg"`,
		`Content-ID: <evil-svg@example.com>`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString([]byte(`<svg onload="alert(1)"></svg>`)),
		"--W2REL--",
		"--W2MIXED",
		`Content-Type: application/pdf; name="invoice-dec.pdf"`,
		`Content-Disposition: attachment; filename="invoice-dec.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(pdfBytes),
		"--W2MIXED--",
	}, "\r\n"))
}

func TestWave2OnDemandHTMLCIDRewriteETagAndFallback(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()

	acc := &db.Account{
		Name:         "Personal",
		Email:        "owner@example.com",
		ProviderType: "purelymail",
		IMAPHost:     "imap.purelymail.com",
		IMAPPort:     993,
		SMTPHost:     "smtp.purelymail.com",
		SMTPPort:     465,
		AuthType:     "password",
		Sensitivity:  db.SensitivityPersonal,
	}
	if err := db.CreateAccount(ctx, h.store.DB(), acc); err != nil {
		t.Fatal(err)
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-content")
	pdfBytes := []byte("%PDF-1.7\nfake-invoice-bytes")
	raw := buildMultipartCIDEmail(t, "Wave2 CID Receipt", pngBytes, pdfBytes)

	ing, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       bytes.NewReader(raw),
	})
	if err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}

	// Verify Migration v11 contract: html_body is NOT persisted into SQLite.
	dbMsg, err := db.GetMessageByID(ctx, h.store.DB(), ing.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dbMsg.HTMLBody != "" {
		t.Fatalf("expected empty html_body in SQLite after v11, got len=%d", len(dbMsg.HTMLBody))
	}

	cli := newAuthedClient(t, h)

	// GET /api/messages/{id} must load HTML on demand from .eml and rewrite safe raster cid: only.
	resp, err := cli.Get(h.server.URL + "/api/messages/" + ing.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET message status=%d", resp.StatusCode)
	}
	var detailResp struct {
		Message struct {
			SanitizedHTML string `json:"sanitized_html"`
			TextBody      string `json:"text_body"`
			Attachments   []struct {
				ID          string `json:"id"`
				Filename    string `json:"filename"`
				ContentType string `json:"content_type"`
				ContentID   string `json:"content_id"`
			} `json:"attachments"`
		} `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detailResp); err != nil {
		t.Fatal(err)
	}

	var logoAttID, pdfAttID string
	for _, a := range detailResp.Message.Attachments {
		if a.Filename == "logo.png" {
			logoAttID = a.ID
		}
		if a.Filename == "invoice-dec.pdf" {
			pdfAttID = a.ID
		}
	}
	if logoAttID == "" || pdfAttID == "" {
		t.Fatalf("expected logo.png and invoice-dec.pdf in attachments, got %+v", detailResp.Message.Attachments)
	}
	wantInlineSrc := "./api/messages/" + ing.Message.ID + "/attachments/" + logoAttID + "?inline=1"
	if !strings.Contains(detailResp.Message.SanitizedHTML, wantInlineSrc) {
		t.Fatalf("expected rewritten cid src %q in sanitized_html:\n%s", wantInlineSrc, detailResp.Message.SanitizedHTML)
	}
	if strings.Contains(detailResp.Message.SanitizedHTML, "cid:") {
		t.Fatalf("no unresolved or unsafe cid: should remain in sanitized_html:\n%s", detailResp.Message.SanitizedHTML)
	}

	// Verify immutable ETag & 304 Not Modified on /raw and /attachments/{attId}.
	rawResp, err := cli.Get(h.server.URL + "/api/messages/" + ing.Message.ID + "/raw")
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	rawETag := rawResp.Header.Get("ETag")
	if rawResp.StatusCode != 200 || rawETag == "" || !strings.Contains(rawResp.Header.Get("Cache-Control"), "immutable") || !bytes.Equal(rawBody, raw) {
		t.Fatalf("/raw unexpected status=%d etag=%q cc=%q", rawResp.StatusCode, rawETag, rawResp.Header.Get("Cache-Control"))
	}
	req304, _ := http.NewRequest(http.MethodGet, h.server.URL+"/api/messages/"+ing.Message.ID+"/raw", nil)
	req304.Header.Set("If-None-Match", rawETag)
	resp304, err := cli.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on /raw with matching ETag, got %d", resp304.StatusCode)
	}

	attURL := h.server.URL + "/api/messages/" + ing.Message.ID + "/attachments/" + logoAttID + "?inline=1"
	attResp, err := cli.Get(attURL)
	if err != nil {
		t.Fatal(err)
	}
	attBytes, _ := io.ReadAll(attResp.Body)
	attResp.Body.Close()
	attETag := attResp.Header.Get("ETag")
	if attResp.StatusCode != 200 || attETag == "" || !strings.Contains(attResp.Header.Get("Cache-Control"), "immutable") || !bytes.Equal(attBytes, pngBytes) {
		t.Fatalf("attachment unexpected status=%d etag=%q cc=%q len=%d", attResp.StatusCode, attETag, attResp.Header.Get("Cache-Control"), len(attBytes))
	}
	att304Req, _ := http.NewRequest(http.MethodGet, attURL, nil)
	att304Req.Header.Set("If-None-Match", attETag)
	att304Resp, err := cli.Do(att304Req)
	if err != nil {
		t.Fatal(err)
	}
	att304Resp.Body.Close()
	if att304Resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on attachment with matching ETag, got %d", att304Resp.StatusCode)
	}

	// Graceful fallback to text_body if .eml file is unavailable (uncached message).
	ing2, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       bytes.NewReader(buildMultipartCIDEmail(t, "Missing Archive Fallback", pngBytes, pdfBytes)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.storageMgr.DataDir(), ing2.Message.ArchiveRelPath)); err != nil {
		t.Fatal(err)
	}
	fbResp, err := cli.Get(h.server.URL + "/api/messages/" + ing2.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer fbResp.Body.Close()
	if fbResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 graceful fallback when .eml missing, got %d", fbResp.StatusCode)
	}
	var fbDetail struct {
		Message struct {
			SanitizedHTML string `json:"sanitized_html"`
			TextBody      string `json:"text_body"`
		} `json:"message"`
	}
	if err := json.NewDecoder(fbResp.Body).Decode(&fbDetail); err != nil {
		t.Fatal(err)
	}
	if fbDetail.Message.SanitizedHTML != "" || !strings.Contains(fbDetail.Message.TextBody, "Receipt body") {
		t.Fatalf("unexpected fallback detail: %+v", fbDetail.Message)
	}
}

func TestWave2WebhookEnvelopeV2AndWorkRedaction(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()

	personalAcc := &db.Account{Name: "Personal", Email: "p@example.com", ProviderType: "purelymail", Sensitivity: db.SensitivityPersonal}
	workAcc := &db.Account{Name: "Work", Email: "w@corp.example", ProviderType: "imap", Sensitivity: db.SensitivityWork}
	if err := db.CreateAccount(ctx, h.store.DB(), personalAcc); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAccount(ctx, h.store.DB(), workAcc); err != nil {
		t.Fatal(err)
	}

	encSec, _ := h.cipher.EncryptString("test-hmac-secret-12345")
	sub := &db.WebhookSubscription{
		Name:                "All With Work Metadata",
		URL:                 "https://receiver.example.test/hook",
		EncryptedSecret:     encSec,
		Enabled:             true,
		EventsJSON:          `["mail.received"]`,
		BodyMode:            db.WebhookBodyModeSnippet200,
		IncludeWorkAccounts: true,
		WorkBodyMode:        db.WebhookBodyModeMetadataOnly,
	}
	if err := db.CreateWebhookSubscription(ctx, h.store.DB(), sub); err != nil {
		t.Fatal(err)
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\npixel")
	pdfBytes := []byte("%PDF-1.7\nconfidential-payroll")
	pdfSum := sha256.Sum256(pdfBytes)
	wantPDFSHA := hex.EncodeToString(pdfSum[:])

	pIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: personalAcc.ID,
		Raw:       bytes.NewReader(buildMultipartCIDEmail(t, "Personal Bill", pngBytes, pdfBytes)),
	})
	if err != nil {
		t.Fatal(err)
	}
	wIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID: workAcc.ID,
		Raw:       bytes.NewReader(buildMultipartCIDEmail(t, "Work Confidential", pngBytes, pdfBytes)),
	})
	if err != nil {
		t.Fatal(err)
	}

	deliveries, err := db.QueryWebhookDeliveries(ctx, h.store.DB(), db.WebhookDeliveryFilter{SubscriptionID: sub.ID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 2 {
		t.Fatalf("expected 2 deliveries, got %d", len(deliveries))
	}

	for _, d := range deliveries {
		var root map[string]any
		if err := json.Unmarshal([]byte(d.PayloadJSON), &root); err != nil {
			t.Fatal(err)
		}
		if int(root["schema_version"].(float64)) != 2 {
			t.Fatalf("expected top-level schema_version=2, got %v", root["schema_version"])
		}
		msgObj := root["message"].(map[string]any)
		if int(msgObj["schema_version"].(float64)) != 2 {
			t.Fatalf("expected message.schema_version=2, got %v", msgObj["schema_version"])
		}
		if msgObj["has_attachments"] != true {
			t.Fatalf("expected has_attachments=true for %s", d.MessageID)
		}
		if int(msgObj["attachment_count"].(float64)) < 1 {
			t.Fatalf("expected attachment_count>=1 for %s", d.MessageID)
		}
		if d.MessageID == pIng.Message.ID {
			atts, ok := msgObj["attachments"].([]any)
			if !ok || len(atts) < 1 {
				t.Fatalf("expected personal webhook attachments list, got %v", msgObj["attachments"])
			}
			foundPDF := false
			for _, rawAtt := range atts {
				m := rawAtt.(map[string]any)
				if m["filename"] == "invoice-dec.pdf" && m["sha256"] == wantPDFSHA {
					foundPDF = true
				}
			}
			if !foundPDF {
				t.Fatalf("expected invoice-dec.pdf with sha256=%s in personal webhook attachments: %v", wantPDFSHA, atts)
			}
		} else if d.MessageID == wIng.Message.ID {
			if _, exists := msgObj["attachments"]; exists {
				t.Fatalf("WORK GUARDRAIL VIOLATION: work metadata_only webhook leaked attachments: %v", msgObj["attachments"])
			}
			if strings.Contains(d.PayloadJSON, "invoice-dec.pdf") {
				t.Fatalf("WORK GUARDRAIL VIOLATION: work metadata_only webhook leaked filename in JSON: %s", d.PayloadJSON)
			}
		}
	}
}

func TestWave2ScopedPATIntegrationEndpointsAndWorkIsolation(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()

	personalAcc := &db.Account{Name: "Personal", Email: "p@example.com", ProviderType: "purelymail", Sensitivity: db.SensitivityPersonal}
	otherPersonalAcc := &db.Account{Name: "Other", Email: "other@example.com", ProviderType: "purelymail", Sensitivity: db.SensitivityPersonal}
	workAcc := &db.Account{Name: "Work", Email: "w@corp.example", ProviderType: "imap", Sensitivity: db.SensitivityWork}
	for _, a := range []*db.Account{personalAcc, otherPersonalAcc, workAcc} {
		if err := db.CreateAccount(ctx, h.store.DB(), a); err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\npixel")
	pdfBytes := []byte("%PDF-1.7\nstatement-2026-12")
	pdfSum := sha256.Sum256(pdfBytes)
	wantPDFSHA := hex.EncodeToString(pdfSum[:])

	pIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{AccountID: personalAcc.ID, Raw: bytes.NewReader(buildMultipartCIDEmail(t, "Bank Statement", pngBytes, pdfBytes))})
	if err != nil {
		t.Fatal(err)
	}
	oIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{AccountID: otherPersonalAcc.ID, Raw: bytes.NewReader(buildMultipartCIDEmail(t, "Other Account Mail", pngBytes, pdfBytes))})
	if err != nil {
		t.Fatal(err)
	}
	wIng, err := h.engine.IngestLocal(ctx, archive.IngestRequest{AccountID: workAcc.ID, Raw: bytes.NewReader(buildMultipartCIDEmail(t, "Work Secret Mail", pngBytes, pdfBytes))})
	if err != nil {
		t.Fatal(err)
	}

	createPAT := func(name string, scopes, accScopes []string) string {
		plain, hash, prefix, err := mcp.GeneratePAT()
		if err != nil {
			t.Fatal(err)
		}
		scJSON, _ := json.Marshal(scopes)
		acJSON, _ := json.Marshal(accScopes)
		if err := db.CreateMCPToken(ctx, h.store.DB(), &db.MCPToken{
			Name:              name,
			TokenPrefix:       prefix,
			TokenHash:         hash,
			ScopesJSON:        string(scJSON),
			AccountScopesJSON: string(acJSON),
			Enabled:           true,
		}); err != nil {
			t.Fatal(err)
		}
		return plain
	}

	readPersonalPAT := createPAT("ledger-bridge", []string{"read"}, []string{personalAcc.ID})
	draftOnlyPAT := createPAT("draft-only", []string{"draft"}, []string{personalAcc.ID})
	unrestrictedPAT := createPAT("all-personal", []string{"read"}, []string{})
	explicitWorkPAT := createPAT("explicit-work", []string{"read"}, []string{workAcc.ID})

	// 1. Browser cookie must NOT grant access to /api/integration/* (must return 401).
	cli := newAuthedClient(t, h)
	cookieResp, err := cli.Get(h.server.URL + "/api/integration/messages/" + pIng.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	cookieResp.Body.Close()
	if cookieResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for cookie-only integration request, got %d", cookieResp.StatusCode)
	}

	doPAT := func(pat, path string, headers map[string]string) *http.Response {
		req, err := http.NewRequest(http.MethodGet, h.server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+pat)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 2. Missing read scope -> 403.
	r403 := doPAT(draftOnlyPAT, "/api/integration/messages/"+pIng.Message.ID, nil)
	r403.Body.Close()
	if r403.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for missing read scope, got %d", r403.StatusCode)
	}

	// 3. Out-of-scope account -> 404.
	r404 := doPAT(readPersonalPAT, "/api/integration/messages/"+oIng.Message.ID, nil)
	r404.Body.Close()
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unauthorized account, got %d", r404.StatusCode)
	}

	// 4. Authorized personal message read + attachment download with X-LetterRoost-SHA256.
	rOK := doPAT(readPersonalPAT, "/api/integration/messages/"+pIng.Message.ID, nil)
	var msgResp struct {
		Message struct {
			ID            string `json:"id"`
			TextBody      string `json:"text_body"`
			SanitizedHTML string `json:"sanitized_html"`
			Attachments   []struct {
				ID       string `json:"id"`
				Filename string `json:"filename"`
				SHA256   string `json:"sha256"`
			} `json:"attachments"`
		} `json:"message"`
	}
	if err := json.NewDecoder(rOK.Body).Decode(&msgResp); err != nil {
		t.Fatal(err)
	}
	rOK.Body.Close()
	if rOK.StatusCode != http.StatusOK || !strings.Contains(msgResp.Message.TextBody, "Receipt body") {
		t.Fatalf("integration get message failed: status=%d body=%+v", rOK.StatusCode, msgResp.Message)
	}
	var pdfAttID string
	for _, a := range msgResp.Message.Attachments {
		if a.Filename == "invoice-dec.pdf" {
			pdfAttID = a.ID
			if a.SHA256 != wantPDFSHA {
				t.Fatalf("attachment sha256 mismatch: got %q want %q", a.SHA256, wantPDFSHA)
			}
		}
	}
	if pdfAttID == "" {
		t.Fatalf("missing invoice-dec.pdf in integration message response")
	}

	// Simulate legacy pre-v11 attachment with empty content_sha256 to verify lazy backfill.
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE attachments SET content_sha256 = '' WHERE id = ?`, pdfAttID); err != nil {
		t.Fatal(err)
	}
	attResp := doPAT(readPersonalPAT, "/api/integration/messages/"+pIng.Message.ID+"/attachments/"+pdfAttID, nil)
	gotPDF, _ := io.ReadAll(attResp.Body)
	attResp.Body.Close()
	if attResp.StatusCode != http.StatusOK ||
		attResp.Header.Get("X-LetterRoost-SHA256") != wantPDFSHA ||
		!strings.Contains(attResp.Header.Get("Content-Disposition"), "invoice-dec.pdf") ||
		!bytes.Equal(gotPDF, pdfBytes) {
		t.Fatalf("integration attachment failed: status=%d sha=%q disp=%q len=%d",
			attResp.StatusCode, attResp.Header.Get("X-LetterRoost-SHA256"), attResp.Header.Get("Content-Disposition"), len(gotPDF))
	}

	// 5. Work-account isolation:
	//   - Unrestricted PAT cannot read work message -> 404.
	rWorkUnres := doPAT(unrestrictedPAT, "/api/integration/messages/"+wIng.Message.ID, nil)
	rWorkUnres.Body.Close()
	if rWorkUnres.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unrestricted PAT on work account, got %d", rWorkUnres.StatusCode)
	}
	//   - Explicitly scoped work PAT receives redacted metadata-only (no body, no attachment names)
	//     and is strictly blocked (403) from downloading work attachments.
	rWorkMeta := doPAT(explicitWorkPAT, "/api/integration/messages/"+wIng.Message.ID, nil)
	var workResp struct {
		Message struct {
			BodyRedacted    bool   `json:"body_redacted"`
			TextBody        string `json:"text_body"`
			SanitizedHTML   string `json:"sanitized_html"`
			HasAttachments  bool   `json:"has_attachments"`
			AttachmentCount int    `json:"attachment_count"`
			Attachments     []any  `json:"attachments"`
		} `json:"message"`
	}
	if err := json.NewDecoder(rWorkMeta.Body).Decode(&workResp); err != nil {
		t.Fatal(err)
	}
	rWorkMeta.Body.Close()
	if rWorkMeta.StatusCode != http.StatusOK || !workResp.Message.BodyRedacted ||
		workResp.Message.TextBody != "" || workResp.Message.SanitizedHTML != "" ||
		!workResp.Message.HasAttachments || len(workResp.Message.Attachments) != 0 {
		t.Fatalf("work account integration redaction failed: status=%d msg=%+v", rWorkMeta.StatusCode, workResp.Message)
	}
	wAtts, _ := db.ListAttachmentsByMessage(ctx, h.store.DB(), wIng.Message.ID)
	rWorkAtt := doPAT(explicitWorkPAT, "/api/integration/messages/"+wIng.Message.ID+"/attachments/"+wAtts[0].ID, nil)
	rWorkAtt.Body.Close()
	if rWorkAtt.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for work attachment download via integration API, got %d", rWorkAtt.StatusCode)
	}

	// 6. Verify audit logs recorded integration calls.
	logs, err := db.QueryMCPAuditLogs(ctx, h.store.DB(), db.MCPAuditLogFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) < 5 {
		t.Fatalf("expected integration calls recorded in mcp_audit_logs, got %d", len(logs))
	}
}

func TestWave2RulesDryRunReplayAndWebhookHistoryReplay(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()

	acc := &db.Account{Name: "Personal", Email: "owner@example.com", ProviderType: "purelymail", Sensitivity: db.SensitivityPersonal}
	if err := db.CreateAccount(ctx, h.store.DB(), acc); err != nil {
		t.Fatal(err)
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\npixel")
	pdfBytes := []byte("%PDF-1.7\nreceipt")
	ing1, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:   acc.ID,
		Raw:         bytes.NewReader(buildMultipartCIDEmail(t, "Monthly Invoice Dec", pngBytes, pdfBytes)),
		SkipTriage:  true,
		SkipWebhook: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:   acc.ID,
		Raw:         bytes.NewReader(buildMultipartCIDEmail(t, "Weekend Newsletter", pngBytes, pdfBytes)),
		SkipTriage:  true,
		SkipWebhook: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	encSec, _ := h.cipher.EncryptString("replay-secret-123456")
	sub := &db.WebhookSubscription{
		Name:            "Ledger Hook",
		URL:             "https://ledger.example.test/webhook",
		EncryptedSecret: encSec,
		Enabled:         true,
		EventsJSON:      `["mail.received","mail.collected"]`,
		BodyMode:        db.WebhookBodyModeSnippet200,
	}
	if err := db.CreateWebhookSubscription(ctx, h.store.DB(), sub); err != nil {
		t.Fatal(err)
	}

	rule := &db.TriageRule{
		Name:                 "Finance Invoices",
		Enabled:              true,
		Priority:             10,
		MatchSubject:         "Invoice",
		ActionCopyFolderPath: "Finance/Invoices",
	}
	if err := db.CreateTriageRule(ctx, h.store.DB(), rule); err != nil {
		t.Fatal(err)
	}

	cli := newAuthedClient(t, h)
	postJSON := func(path string, body any) *http.Response {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, h.server.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", h.server.URL)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Dry-run preview (read-only, matches 1 of 2 messages).
	dryResp := postJSON("/api/rules/"+rule.ID+"/dry-run", map[string]any{"days": 30})
	var dryData struct {
		TotalScanned int `json:"total_scanned"`
		MatchedCount int `json:"matched_count"`
		Samples      []struct {
			ID string `json:"id"`
		} `json:"samples"`
	}
	if err := json.NewDecoder(dryResp.Body).Decode(&dryData); err != nil {
		t.Fatal(err)
	}
	dryResp.Body.Close()
	if dryResp.StatusCode != 200 || dryData.MatchedCount != 1 || len(dryData.Samples) != 1 || dryData.Samples[0].ID != ing1.Message.ID {
		t.Fatalf("unexpected dry-run result: status=%d data=%+v", dryResp.StatusCode, dryData)
	}

	// 2. Rule replay: copies 1 message into Finance/Invoices and enqueues 1 replay=true mail.collected webhook.
	rep1 := postJSON("/api/rules/"+rule.ID+"/replay", map[string]any{"days": 30})
	var rep1Data struct {
		CopiedCount      int `json:"copied_count"`
		AlreadyLinked    int `json:"already_linked"`
		WebhooksEnqueued int `json:"webhooks_enqueued"`
	}
	if err := json.NewDecoder(rep1.Body).Decode(&rep1Data); err != nil {
		t.Fatal(err)
	}
	rep1.Body.Close()
	if rep1.StatusCode != 200 || rep1Data.CopiedCount != 1 || rep1Data.WebhooksEnqueued != 1 {
		t.Fatalf("unexpected first rule replay: status=%d data=%+v", rep1.StatusCode, rep1Data)
	}

	// 3. Re-running rule replay is 100% idempotent (0 new copies, 0 duplicate webhooks).
	rep2 := postJSON("/api/rules/"+rule.ID+"/replay", map[string]any{"days": 30})
	var rep2Data struct {
		CopiedCount      int `json:"copied_count"`
		AlreadyLinked    int `json:"already_linked"`
		WebhooksEnqueued int `json:"webhooks_enqueued"`
	}
	if err := json.NewDecoder(rep2.Body).Decode(&rep2Data); err != nil {
		t.Fatal(err)
	}
	rep2.Body.Close()
	if rep2.StatusCode != 200 || rep2Data.CopiedCount != 0 || rep2Data.AlreadyLinked != 1 || rep2Data.WebhooksEnqueued != 0 {
		t.Fatalf("expected idempotent second rule replay, got status=%d data=%+v", rep2.StatusCode, rep2Data)
	}

	// 4. Webhook historical replay (mail.received) enqueues 2 deliveries with replay=true, and dedups on 2nd run.
	wh1 := postJSON("/api/webhooks/"+sub.ID+"/replay-history", map[string]any{"days": 30, "event_type": "mail.received"})
	var wh1Data struct {
		EnqueuedCount int `json:"enqueued_count"`
		DedupSkipped  int `json:"dedup_skipped"`
	}
	if err := json.NewDecoder(wh1.Body).Decode(&wh1Data); err != nil {
		t.Fatal(err)
	}
	wh1.Body.Close()
	if wh1.StatusCode != 200 || wh1Data.EnqueuedCount != 2 || wh1Data.DedupSkipped != 0 {
		t.Fatalf("unexpected first webhook history replay: status=%d data=%+v", wh1.StatusCode, wh1Data)
	}

	wh2 := postJSON("/api/webhooks/"+sub.ID+"/replay-history", map[string]any{"days": 30, "event_type": "mail.received"})
	var wh2Data struct {
		EnqueuedCount int `json:"enqueued_count"`
		DedupSkipped  int `json:"dedup_skipped"`
	}
	if err := json.NewDecoder(wh2.Body).Decode(&wh2Data); err != nil {
		t.Fatal(err)
	}
	wh2.Body.Close()
	if wh2.StatusCode != 200 || wh2Data.EnqueuedCount != 0 || wh2Data.DedupSkipped != 2 {
		t.Fatalf("expected second webhook history replay fully deduped: status=%d data=%+v", wh2.StatusCode, wh2Data)
	}

	// Verify replay=true flag is present in enqueued delivery JSON.
	dels, err := db.QueryWebhookDeliveries(ctx, h.store.DB(), db.WebhookDeliveryFilter{SubscriptionID: sub.ID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dels {
		var p map[string]any
		if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
			t.Fatal(err)
		}
		if p["replay"] != true {
			t.Fatalf("expected replay=true on replayed delivery %s, got %v", d.ID, p["replay"])
		}
	}
}

type fakeConnTestIMAPSession struct {
	messages uint32
}

func (f *fakeConnTestIMAPSession) HasUIDPlus() bool                                              { return true }
func (f *fakeConnTestIMAPSession) HasMove() bool                                                 { return true }
func (f *fakeConnTestIMAPSession) HasIdle() bool                                                 { return false }
func (f *fakeConnTestIMAPSession) ListMailboxes(context.Context) ([]imapsync.MailboxInfo, error) { return nil, nil }
func (f *fakeConnTestIMAPSession) Select(context.Context, string, bool) (*imapsync.MailboxStatus, error) {
	return &imapsync.MailboxStatus{Name: "INBOX", NumMessages: f.messages}, nil
}
func (f *fakeConnTestIMAPSession) UIDSearchSince(context.Context, uint32) ([]uint32, error) { return nil, nil }
func (f *fakeConnTestIMAPSession) UIDExists(context.Context, uint32) (bool, error)          { return false, nil }
func (f *fakeConnTestIMAPSession) FetchRawPeek(context.Context, uint32, func(imapsync.MessageMeta, io.Reader) error) error {
	return nil
}
func (f *fakeConnTestIMAPSession) StoreDeleted(context.Context, uint32) error { return nil }
func (f *fakeConnTestIMAPSession) UIDExpunge(context.Context, uint32) error   { return nil }
func (f *fakeConnTestIMAPSession) UIDMove(context.Context, uint32, string) error {
	return nil
}
func (f *fakeConnTestIMAPSession) Append(context.Context, string, io.Reader, int64, []string, time.Time) error {
	return nil
}
func (f *fakeConnTestIMAPSession) Idle(context.Context) (<-chan imapsync.IdleEvent, func() error, error) {
	return nil, nil, errors.New("not supported")
}
func (f *fakeConnTestIMAPSession) Noop(context.Context) error  { return nil }
func (f *fakeConnTestIMAPSession) Close() error                { return nil }

type fakeConnTestIMAPDialer struct {
	failWith string
	messages uint32
}

func (d *fakeConnTestIMAPDialer) Dial(_ context.Context, _ *db.Account, auth imapsync.AuthCredentials) (imapsync.IMAPSession, error) {
	if d.failWith != "" {
		return nil, errors.New(d.failWith + " secret=" + auth.Password)
	}
	return &fakeConnTestIMAPSession{messages: d.messages}, nil
}

type fakeConnTestSMTPClient struct{}

func (fakeConnTestSMTPClient) Send(context.Context, string, []string, io.Reader) error { return nil }
func (fakeConnTestSMTPClient) Close() error                                            { return nil }

type fakeConnTestSMTPDialer struct {
	failErr error
}

func (d *fakeConnTestSMTPDialer) Dial(context.Context, *db.Account, smtpsend.SMTPAuth) (smtpsend.SMTPClient, error) {
	if d.failErr != nil {
		return nil, d.failErr
	}
	return fakeConnTestSMTPClient{}, nil
}

func TestWave2AccountTestConnectionAndOAuthReadiness(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	storageMgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer storageMgr.Close()
	keyB64, _ := crypto.GenerateKeyBase64()
	cipher, _ := crypto.NewFromString(keyB64)
	engine := archive.NewEngine(store, storageMgr)
	passHash, _ := auth.HashPasswordWithParams("pass123456", auth.Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	sessions, _ := auth.NewSessionManager([]byte("test-session-secret-key-32-bytes!"))
	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{
		PublicBaseURL: "https://mail.example.test",
		Google:        oauth.ProviderConfig{ClientID: "g-cid", ClientSecret: "g-sec"},
	})

	imapDialer := &fakeConnTestIMAPDialer{messages: 42}
	smtpDialer := &fakeConnTestSMTPDialer{}
	apiSrv, err := NewServer(store, storageMgr, cipher, engine, oauthMgr, nil, sessions, nil, Config{
		AdminUser:         "admin",
		AdminPasswordHash: passHash,
		PublicBaseURL:     "https://mail.example.test",
		IMAPDialer:        imapDialer,
		SMTPDialer:        smtpDialer,
		WebhookWorker:     webhook.NewWorker(store, cipher, webhook.Config{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()

	cli := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar}
		body, _ := json.Marshal(map[string]string{"username": "admin", "password": "pass123456"})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("login status=%d", resp.StatusCode)
		}
		return client
	}()

	// 1. GET /api/accounts reports oauth_providers readiness & redirect_uri.
	accResp, err := cli.Get(ts.URL + "/api/accounts")
	if err != nil {
		t.Fatal(err)
	}
	var accList struct {
		OAuthProviders map[string]struct {
			Configured  bool   `json:"configured"`
			RedirectURI string `json:"redirect_uri"`
		} `json:"oauth_providers"`
	}
	if err := json.NewDecoder(accResp.Body).Decode(&accList); err != nil {
		t.Fatal(err)
	}
	accResp.Body.Close()
	if !accList.OAuthProviders["google"].Configured || accList.OAuthProviders["microsoft"].Configured {
		t.Fatalf("unexpected oauth_providers readiness: %+v", accList.OAuthProviders)
	}
	if accList.OAuthProviders["google"].RedirectURI != "https://mail.example.test/api/oauth/google/callback" {
		t.Fatalf("unexpected google redirect_uri: %q", accList.OAuthProviders["google"].RedirectURI)
	}

	// 2. POST /api/accounts/test with 163 preset succeeds and reports INBOX count + SMTP ok.
	reqBody, _ := json.Marshal(map[string]any{
		"email":         "demo@163.com",
		"provider_type": "163",
		"password":      "super-secret-auth-code",
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/accounts/test", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", ts.URL)
	tResp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tData struct {
		OK   bool `json:"ok"`
		IMAP struct {
			OK       bool   `json:"ok"`
			Messages uint32 `json:"messages"`
		} `json:"imap"`
		SMTP struct {
			Tested bool `json:"tested"`
			OK     bool `json:"ok"`
		} `json:"smtp"`
	}
	if err := json.NewDecoder(tResp.Body).Decode(&tData); err != nil {
		t.Fatal(err)
	}
	tResp.Body.Close()
	if tResp.StatusCode != 200 || !tData.OK || !tData.IMAP.OK || tData.IMAP.Messages != 42 || !tData.SMTP.Tested || !tData.SMTP.OK {
		t.Fatalf("unexpected account test response: status=%d data=%+v", tResp.StatusCode, tData)
	}

	// 3. Failed connection test MUST redact submitted password from error message.
	imapDialer.failWith = "auth rejected"
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/accounts/test", bytes.NewReader(reqBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Origin", ts.URL)
	fResp, err := cli.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	rawFail, _ := io.ReadAll(fResp.Body)
	fResp.Body.Close()
	if strings.Contains(string(rawFail), "super-secret-auth-code") {
		t.Fatalf("password leaked in test-connection error response: %s", string(rawFail))
	}
	if !strings.Contains(string(rawFail), "[REDACTED]") {
		t.Fatalf("expected password redacted in error response: %s", string(rawFail))
	}
}
