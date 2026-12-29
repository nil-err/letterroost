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
	"sync"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/imapsync"
	"github.com/nil-err/letterroost/internal/mcp"
	"github.com/nil-err/letterroost/internal/mimeparse"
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

	// Verify private no-cache + ETag & 304 Not Modified on /raw and /attachments/{attId} (no immutable caching).
	rawResp, err := cli.Get(h.server.URL + "/api/messages/" + ing.Message.ID + "/raw")
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(rawResp.Body)
	rawResp.Body.Close()
	rawETag := rawResp.Header.Get("ETag")
	rawCC := rawResp.Header.Get("Cache-Control")
	if rawResp.StatusCode != 200 || rawETag == "" || rawCC != "private, no-cache" || strings.Contains(rawCC, "immutable") || !bytes.Equal(rawBody, raw) {
		t.Fatalf("/raw unexpected status=%d etag=%q cc=%q", rawResp.StatusCode, rawETag, rawCC)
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
	attCC := attResp.Header.Get("Cache-Control")
	if attResp.StatusCode != 200 || attETag == "" || attCC != "private, no-cache" || strings.Contains(attCC, "immutable") || !bytes.Equal(attBytes, pngBytes) {
		t.Fatalf("attachment unexpected status=%d etag=%q cc=%q len=%d", attResp.StatusCode, attETag, attCC, len(attBytes))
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
	item, err := h.engine.CopyToFolder(ctx, ing2.Message.ID, "Before", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.storageMgr.DataDir(), ing2.Message.ArchiveRelPath)); err != nil {
		t.Fatal(err)
	}
	renameResp, renameBody := doJSON(t, cli, http.MethodPatch, h.server.URL+"/api/folders/"+item.FolderID, map[string]string{"path": "After"}, h.server.URL)
	if renameResp.StatusCode != http.StatusOK || !strings.Contains(string(renameBody), `"relink_failures":1`) {
		t.Fatalf("missing relink warning: %d %s", renameResp.StatusCode, renameBody)
	}
	if _, err := os.Stat(filepath.Join(h.storageMgr.DataDir(), item.CollectionRelPath)); err != nil {
		t.Fatalf("previous link lost: %v", err)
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
			ParseWarning  string `json:"parse_warning"`
			SanitizedHTML string `json:"sanitized_html"`
			TextBody      string `json:"text_body"`
		} `json:"message"`
	}
	if err := json.NewDecoder(fbResp.Body).Decode(&fbDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fbDetail.Message.ParseWarning, "无法读取邮件原件") || fbDetail.Message.SanitizedHTML != "" || !strings.Contains(fbDetail.Message.TextBody, "Receipt body") {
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

	// An unreadable original should not hide the indexed text from an authorized client.
	if err := os.Remove(filepath.Join(h.storageMgr.DataDir(), oIng.Message.ArchiveRelPath)); err != nil {
		t.Fatal(err)
	}
	missing := doPAT(unrestrictedPAT, "/api/integration/messages/"+oIng.Message.ID, nil)
	var fallback struct {
		Message integrationMessageDTO `json:"message"`
	}
	err = json.NewDecoder(missing.Body).Decode(&fallback)
	missing.Body.Close()
	if err != nil || missing.StatusCode != 200 || !strings.Contains(fallback.Message.ParseWarning, "无法读取邮件原件") || fallback.Message.TextBody == "" {
		t.Fatalf("integration fallback: %d %+v %v", missing.StatusCode, fallback.Message, err)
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
	attCC := attResp.Header.Get("Cache-Control")
	attETag := attResp.Header.Get("ETag")
	if attResp.StatusCode != http.StatusOK ||
		attResp.Header.Get("X-LetterRoost-SHA256") != wantPDFSHA ||
		attCC != "private, no-cache" || strings.Contains(attCC, "immutable") || attETag == "" ||
		!strings.Contains(attResp.Header.Get("Content-Disposition"), "invoice-dec.pdf") ||
		!bytes.Equal(gotPDF, pdfBytes) {
		t.Fatalf("integration attachment failed: status=%d sha=%q cc=%q etag=%q disp=%q len=%d",
			attResp.StatusCode, attResp.Header.Get("X-LetterRoost-SHA256"), attCC, attETag, attResp.Header.Get("Content-Disposition"), len(gotPDF))
	}
	att304 := doPAT(readPersonalPAT, "/api/integration/messages/"+pIng.Message.ID+"/attachments/"+pdfAttID, map[string]string{"If-None-Match": attETag})
	att304.Body.Close()
	if att304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on integration attachment with matching ETag, got %d", att304.StatusCode)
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

	// Simulate attachments migrated from v10 with no cached digest.
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE attachments SET content_sha256=''`); err != nil {
		t.Fatal(err)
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
		var payload struct {
			Message archive.WebhookMessagePayload `json:"message"`
		}
		if err := json.Unmarshal([]byte(d.PayloadJSON), &payload); err != nil {
			t.Fatal(err)
		}
		parts, err := db.ListAttachmentsByMessage(ctx, h.store.DB(), d.MessageID)
		if err != nil || len(parts) != 3 || len(payload.Message.Attachments) != len(parts) {
			t.Fatal("missing attachments")
		}
		pdfSum := sha256.Sum256(pdfBytes)
		for i, att := range payload.Message.Attachments {
			if len(att.SHA256) != 64 || att.SHA256 != parts[i].ContentSHA256 || (att.ContentType == "application/pdf" && att.SHA256 != hex.EncodeToString(pdfSum[:])) {
				t.Fatal("missing or incorrect legacy digest")
			}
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
	mu           sync.Mutex
	failWith     string
	messages     uint32
	dialCount    int
	lastHost     string
	lastPort     int
	lastPassword string
	lastToken    string
}

func (d *fakeConnTestIMAPDialer) Dial(_ context.Context, acc *db.Account, auth imapsync.AuthCredentials) (imapsync.IMAPSession, error) {
	d.mu.Lock()
	d.dialCount++
	if acc != nil {
		d.lastHost = acc.IMAPHost
		d.lastPort = acc.IMAPPort
	}
	d.lastPassword = auth.Password
	d.lastToken = auth.AccessToken
	failWith := d.failWith
	msgs := d.messages
	d.mu.Unlock()
	if failWith != "" {
		return nil, errors.New(failWith + " secret=" + auth.Password)
	}
	return &fakeConnTestIMAPSession{messages: msgs}, nil
}

func (d *fakeConnTestIMAPDialer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dialCount
}

type fakeConnTestSMTPClient struct{}

func (fakeConnTestSMTPClient) Send(context.Context, string, []string, io.Reader) error { return nil }
func (fakeConnTestSMTPClient) Close() error                                            { return nil }

type fakeConnTestSMTPDialer struct {
	mu           sync.Mutex
	failErr      error
	dialCount    int
	lastHost     string
	lastPort     int
	lastPassword string
}

func (d *fakeConnTestSMTPDialer) Dial(_ context.Context, acc *db.Account, auth smtpsend.SMTPAuth) (smtpsend.SMTPClient, error) {
	d.mu.Lock()
	d.dialCount++
	if acc != nil {
		d.lastHost = acc.SMTPHost
		d.lastPort = acc.SMTPPort
	}
	d.lastPassword = auth.Password
	failErr := d.failErr
	d.mu.Unlock()
	if failErr != nil {
		return nil, failErr
	}
	return fakeConnTestSMTPClient{}, nil
}

func (d *fakeConnTestSMTPDialer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dialCount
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
		requireTestReauth(t, client, ts.URL, "pass123456")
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

	// 3. Failed connection test MUST return controlled fixed error category without leaking password or raw upstream text.
	imapDialer.failWith = "auth rejected upstream-banner-xyz"
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/accounts/test", bytes.NewReader(reqBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Origin", ts.URL)
	fResp, err := cli.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	rawFail, _ := io.ReadAll(fResp.Body)
	fResp.Body.Close()
	if strings.Contains(string(rawFail), "super-secret-auth-code") || strings.Contains(string(rawFail), "upstream-banner-xyz") {
		t.Fatalf("secret or raw upstream error leaked in test-connection response: %s", string(rawFail))
	}
	if !strings.Contains(string(rawFail), "账号认证失败") {
		t.Fatalf("expected controlled fixed error category in response: %s", string(rawFail))
	}

	// 4. P0 Regression: saved credentials/OAuth tokens MUST be strictly bound to saved endpoints.
	imapDialer.failWith = ""
	encCreds, err := cipher.EncryptCredentials(&crypto.AccountCredentials{
		Username: "saved@purelymail.com",
		Password: "saved-secret-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	savedPassAcc := &db.Account{
		Name:                 "Saved Pass",
		Email:                "saved@purelymail.com",
		ProviderType:         "purelymail",
		IMAPHost:             "imap.purelymail.com",
		IMAPPort:             993,
		SMTPHost:             "smtp.purelymail.com",
		SMTPPort:             465,
		AuthType:             "password",
		EncryptedCredentials: encCreds,
		Sensitivity:          db.SensitivityPersonal,
	}
	if err := db.CreateAccount(ctx, store.DB(), savedPassAcc); err != nil {
		t.Fatal(err)
	}
	savedOAuthAcc := &db.Account{
		Name:         "Saved OAuth",
		Email:        "oauth@gmail.com",
		ProviderType: "gmail",
		IMAPHost:     "imap.gmail.com",
		IMAPPort:     993,
		SMTPHost:     "smtp.gmail.com",
		SMTPPort:     465,
		AuthType:     "oauth2",
		Sensitivity:  db.SensitivityPersonal,
	}
	if err := db.CreateAccount(ctx, store.DB(), savedOAuthAcc); err != nil {
		t.Fatal(err)
	}

	postTestConn := func(payload map[string]any) (*http.Response, []byte) {
		b, _ := json.Marshal(payload)
		r, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/accounts/test", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", ts.URL)
		resp, err := cli.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, data
	}

	// 4a. Reusing saved password with unchanged endpoints succeeds against saved host.
	respSame, _ := postTestConn(map[string]any{
		"account_id": savedPassAcc.ID,
		"imap_host":  "imap.purelymail.com",
		"imap_port":  993,
		"smtp_host":  "smtp.purelymail.com",
		"smtp_port":  465,
	})
	if respSame.StatusCode != http.StatusOK || imapDialer.lastHost != "imap.purelymail.com" || imapDialer.lastPassword != "saved-secret-password" {
		t.Fatalf("unchanged saved account test failed: status=%d host=%q", respSame.StatusCode, imapDialer.lastHost)
	}

	// 4b. Overriding host/port/provider/email/username while reusing saved password or OAuth2 MUST return 400 with ZERO dials.
	blockedCases := []struct {
		name    string
		payload map[string]any
	}{
		{"password_override_imap_host", map[string]any{"account_id": savedPassAcc.ID, "imap_host": "evil.attacker.test"}},
		{"password_override_smtp_host", map[string]any{"account_id": savedPassAcc.ID, "smtp_host": "evil.attacker.test"}},
		{"password_override_imap_port", map[string]any{"account_id": savedPassAcc.ID, "imap_port": 143}},
		{"password_override_smtp_port", map[string]any{"account_id": savedPassAcc.ID, "smtp_port": 25}},
		{"password_override_provider", map[string]any{"account_id": savedPassAcc.ID, "provider_type": "163"}},
		{"password_override_email", map[string]any{"account_id": savedPassAcc.ID, "email": "attacker@evil.test"}},
		{"password_override_username", map[string]any{"account_id": savedPassAcc.ID, "username": "attacker@evil.test"}},
		{"oauth_override_imap_host", map[string]any{"account_id": savedOAuthAcc.ID, "imap_host": "evil.attacker.test"}},
		{"oauth_override_imap_host_with_dummy_pw", map[string]any{"account_id": savedOAuthAcc.ID, "imap_host": "evil.attacker.test", "password": "dummy"}},
	}
	for _, tc := range blockedCases {
		beforeIMAP := imapDialer.count()
		beforeSMTP := smtpDialer.count()
		resp, body := postTestConn(tc.payload)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 Bad Request, got %d body=%s", tc.name, resp.StatusCode, string(body))
		}
		if imapDialer.count() != beforeIMAP || smtpDialer.count() != beforeSMTP {
			t.Fatalf("%s: CRITICAL VIOLATION: dialer invoked despite blocked override (imap %d->%d, smtp %d->%d)",
				tc.name, beforeIMAP, imapDialer.count(), beforeSMTP, smtpDialer.count())
		}
	}

	// 4c. Overriding host WITH explicit new password succeeds and uses ONLY the new password (never saved secret).
	respExplicit, _ := postTestConn(map[string]any{
		"account_id": savedPassAcc.ID,
		"imap_host":  "new-mail.example.test",
		"smtp_host":  "new-smtp.example.test",
		"password":   "brand-new-explicit-password",
	})
	if respExplicit.StatusCode != http.StatusOK ||
		imapDialer.lastHost != "new-mail.example.test" ||
		imapDialer.lastPassword != "brand-new-explicit-password" ||
		smtpDialer.lastHost != "new-smtp.example.test" ||
		smtpDialer.lastPassword != "brand-new-explicit-password" {
		t.Fatalf("explicit new credentials override failed: status=%d imapHost=%q smtpHost=%q", respExplicit.StatusCode, imapDialer.lastHost, smtpDialer.lastHost)
	}
}

func TestWave2AuthenticatorCacheGenerationGuard(t *testing.T) {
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
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	apiSrv, err := NewServer(store, storageMgr, cipher, engine, nil, nil, sessions, nil, Config{
		AdminUser:         "admin",
		AdminPasswordHash: passHash,
		Clock:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	a := apiSrv.factor
	if a == nil {
		t.Fatal("expected authenticator initialized")
	}

	// 1. Concurrent epoch rotations while 16 goroutines continuously hit uncached currentEpochCached().
	var wg sync.WaitGroup
	const rotations = 8
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if _, err := a.currentEpochCached(); err != nil {
					t.Errorf("currentEpochCached error: %v", err)
				}
			}
		}()
	}
	var latestEpoch string
	for r := 0; r < rotations; r++ {
		cur, err := a.read()
		if err != nil {
			t.Fatalf("read before rotation %d: %v", r, err)
		}
		cur.Epoch = randomBase32()
		if err := a.save(cur); err != nil {
			t.Fatalf("save rotation %d: %v", r, err)
		}
		latestEpoch = cur.Epoch
		// Force subsequent readers to take the uncached DB path to race against rotations.
		a.cacheMu.Lock()
		a.cachedEpochAt = time.Time{}
		a.cacheMu.Unlock()
	}
	wg.Wait()

	gotEpoch, err := a.currentEpochCached()
	if err != nil {
		t.Fatal(err)
	}
	if gotEpoch != latestEpoch {
		t.Fatalf("stale snapshot clobbered latest epoch: got %q want %q", gotEpoch, latestEpoch)
	}

	// 2. Concurrent stale revoked-session refreshes cannot drop any newly revoked JTI AND
	// concurrent isRevokedCached refreshes + recordRevoked writes MUST never trigger a map data race.
	exp := now.Add(24 * time.Hour)
	a.cacheMu.Lock()
	a.revokedLoadedAt = time.Time{}
	a.cacheMu.Unlock()

	revokedJTIs := make([]string, 0, 24)
	var wg2 sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg2.Add(1)
		go func(worker int) {
			defer wg2.Done()
			for j := 0; j < 60; j++ {
				if j%3 == 0 {
					// Force frequent uncached refresh paths concurrently with recordRevoked writes.
					a.cacheMu.Lock()
					a.revokedLoadedAt = time.Time{}
					a.cacheMu.Unlock()
				}
				if _, err := a.isRevokedCached("jti-probe-missing"); err != nil {
					t.Errorf("worker %d isRevokedCached error: %v", worker, err)
				}
			}
		}(i)
	}
	for i := 0; i < 24; i++ {
		jti := "jti-revoked-" + randomBase32()[:8]
		revokedJTIs = append(revokedJTIs, jti)
		if err := db.RevokeSession(ctx, store.DB(), jti, exp); err != nil {
			t.Fatal(err)
		}
		a.recordRevoked(jti, exp)
		// Expire cache timestamp to intentionally race stale refreshes against recordRevoked.
		a.cacheMu.Lock()
		a.revokedLoadedAt = time.Time{}
		a.cacheMu.Unlock()
	}
	wg2.Wait()

	for _, jti := range revokedJTIs {
		revoked, err := a.isRevokedCached(jti)
		if err != nil {
			t.Fatal(err)
		}
		if !revoked {
			t.Fatalf("CRITICAL: revoked JTI %q was lost due to stale snapshot overwrite", jti)
		}
	}
}

func TestWave2WebAndMCPReplyShareHTMLCacheSingleflight(t *testing.T) {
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
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	apiSrv, err := NewServer(store, storageMgr, cipher, engine, nil, nil, sessions, nil, Config{
		AdminUser:         "admin",
		AdminPasswordHash: passHash,
		Clock:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if apiSrv.htmlCache == nil || apiSrv.htmlCache != apiSrv.mcpServer.HTMLCache() {
		t.Fatalf("expected httpapi.Server and mcp.Server to share the exact same HTMLBodyCache instance")
	}
	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()

	acc := &db.Account{
		Name:         "Personal",
		Email:        "owner@example.com",
		ProviderType: "purelymail",
		Sensitivity:  db.SensitivityPersonal,
	}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	rawHTMLMail := "Message-ID: <shared-sf-reply@example.com>\r\n" +
		"From: Sender <sender@example.com>\r\n" +
		"To: Owner <owner@example.com>\r\n" +
		"Subject: Shared Singleflight HTML Reply\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<html><body><p>Original disk HTML body</p></body></html>"
	ing, err := engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader(rawHTMLMail),
		SkipTriage:  true,
		SkipWebhook: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Authenticate Web client & create MCP PAT with read+draft scopes.
	jar, _ := cookiejar.New(nil)
	cli := &http.Client{Jar: jar}
	loginBody, _ := json.Marshal(map[string]string{"username": "admin", "password": "pass123456"})
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", ts.URL)
	loginResp, err := cli.Do(loginReq)
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v resp=%v", err, loginResp)
	}
	loginResp.Body.Close()

	plainPAT, patHash, patPrefix, err := mcp.GeneratePAT()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateMCPToken(ctx, store.DB(), &db.MCPToken{
		Name:              "reply-sf-test",
		TokenPrefix:       patPrefix,
		TokenHash:         patHash,
		ScopesJSON:        `["read","draft"]`,
		AccountScopesJSON: `["` + acc.ID + `"]`,
		Enabled:           true,
	}); err != nil {
		t.Fatal(err)
	}

	// Hold a single in-flight load on the shared HTMLBodyCache key; Web read, Web compose-context,
	// and MCP reply create_draft MUST all coalesce onto this single in-flight call.
	cacheKey := mimeparse.ArchiveCacheKey(ing.Message.ArchiveRelPath, ing.Message.ContentSHA256)
	started := make(chan struct{})
	release := make(chan struct{})
	const marker = "COALESCED_SHARED_HTML_CACHE_MARKER"

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = apiSrv.htmlCache.GetOrLoad(cacheKey, func() (string, error) {
			close(started)
			<-release
			return "<html><body><p>" + marker + "</p></body></html>", nil
		})
	}()
	<-started

	var webReadText, webComposeText, mcpGetHTML, mcpDraftID string
	mcpCreateDraftDone := make(chan struct{})
	var reqWG sync.WaitGroup
	reqWG.Add(4)

	// 1. Web GET /api/messages/{id}
	go func() {
		defer reqWG.Done()
		resp, err := cli.Get(ts.URL + "/api/messages/" + ing.Message.ID)
		if err != nil {
			t.Errorf("web get message err: %v", err)
			return
		}
		defer resp.Body.Close()
		var out struct {
			Message struct {
				TextBody string `json:"text_body"`
			} `json:"message"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Errorf("decode web get message: %v", err)
			return
		}
		webReadText = out.Message.TextBody
	}()

	// 2. Web GET /api/messages/{id}/compose-context?mode=reply
	go func() {
		defer reqWG.Done()
		resp, err := cli.Get(ts.URL + "/api/messages/" + ing.Message.ID + "/compose-context?mode=reply")
		if err != nil {
			t.Errorf("web compose-context err: %v", err)
			return
		}
		defer resp.Body.Close()
		var out struct {
			TextBody string `json:"text_body"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Errorf("decode web compose-context: %v", err)
			return
		}
		webComposeText = out.TextBody
	}()

	// 3. MCP get_message (reads HTML via shared s.htmlCache)
	go func() {
		defer reqWG.Done()
		rpcBody, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "get_message",
				"arguments": map[string]any{
					"message_id": ing.Message.ID,
				},
			},
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(rpcBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+plainPAT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("mcp get_message err: %v", err)
			return
		}
		defer resp.Body.Close()
		var rpcResp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
			t.Errorf("decode mcp get_message: %v", err)
			return
		}
		if len(rpcResp.Result.Content) > 0 {
			mcpGetHTML = rpcResp.Result.Content[0].Text
		}
	}()

	// 4. MCP create_draft (mode=reply) -> invokes smtpsend.BuildComposeContextWithHTMLCache
	//    MUST block on the shared singleflight loader rather than bypassing it to read disk directly.
	go func() {
		defer reqWG.Done()
		defer close(mcpCreateDraftDone)
		rpcBody, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "create_draft",
				"arguments": map[string]any{
					"reply_to_message_id": ing.Message.ID,
					"mode":                "reply",
					"text_body":           "Thanks!",
				},
			},
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(rpcBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+plainPAT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("mcp create_draft err: %v", err)
			return
		}
		defer resp.Body.Close()
		var rpcResp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
			t.Errorf("decode mcp create_draft: %v", err)
			return
		}
		if len(rpcResp.Result.Content) > 0 {
			var payload struct {
				DraftID string `json:"draft_id"`
			}
			_ = json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &payload)
			mcpDraftID = payload.DraftID
		}
	}()

	// Verify MCP create_draft cannot bypass the shared in-flight singleflight before release.
	select {
	case <-mcpCreateDraftDone:
		close(release)
		t.Fatal("MCP create_draft finished before shared HTMLBodyCache singleflight released (bypassed shared cache)")
	case <-time.After(60 * time.Millisecond):
	}
	close(release)
	reqWG.Wait()
	wg.Wait()

	if !strings.Contains(webReadText, marker) {
		t.Fatalf("Web GET /api/messages bypassed shared HTML cache singleflight: got %q", webReadText)
	}
	if !strings.Contains(webComposeText, marker) {
		t.Fatalf("Web compose-context bypassed shared HTML cache singleflight: got %q", webComposeText)
	}
	if !strings.Contains(mcpGetHTML, marker) {
		t.Fatalf("MCP get_message bypassed shared HTML cache singleflight: got %q", mcpGetHTML)
	}
	if mcpDraftID == "" {
		t.Fatal("MCP create_draft failed to create reply draft after singleflight release")
	}
}

func TestWave2WebhookHistoryReplayFactsAndWindow(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()

	acc := &db.Account{Name: "Personal", Email: "owner@example.com", ProviderType: "purelymail", Sensitivity: db.SensitivityPersonal}
	if err := db.CreateAccount(ctx, h.store.DB(), acc); err != nil {
		t.Fatal(err)
	}

	ingest := func(subject string) *db.Message {
		raw := "Message-ID: <" + strings.ReplaceAll(strings.ToLower(subject), " ", "-") + "@example.com>\r\n" +
			"From: sender@example.com\r\nTo: owner@example.com\r\nSubject: " + subject + "\r\n\r\nBody.\r\n"
		res, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
			AccountID:   acc.ID,
			Raw:         strings.NewReader(raw),
			SkipTriage:  true,
			SkipWebhook: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.Message
	}

	mArchivedRecent := ingest("Archived Recent")
	mArchivedOld := ingest("Archived Old")
	mUnarchived := ingest("Still Local Only")
	mCollectedMatch := ingest("Collected Finance Recent")
	mCollectedWrongFolder := ingest("Collected Newsletter Recent")
	mCollectedOld := ingest("Collected Finance Old")

	recentTS := db.FormatTime(h.now.AddDate(0, 0, -2))
	oldTS := db.FormatTime(h.now.AddDate(0, 0, -60))

	if _, err := h.store.DB().ExecContext(ctx, `UPDATE messages SET state = ?, remote_removed_at = ? WHERE id = ?`,
		db.StateRemoteRemoved, recentTS, mArchivedRecent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE messages SET state = ?, remote_removed_at = ? WHERE id = ?`,
		db.StateRemoteRemoved, oldTS, mArchivedOld.ID); err != nil {
		t.Fatal(err)
	}
	// mUnarchived stays ARCHIVED_LOCAL (never remotely removed).
	_ = mUnarchived

	if _, err := h.engine.CopyToFolder(ctx, mCollectedMatch.ID, "Finance/Invoices", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.CopyToFolder(ctx, mCollectedWrongFolder.ID, "Newsletters", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.CopyToFolder(ctx, mCollectedOld.ID, "Finance/Invoices", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE folder_items SET copied_at = ? WHERE message_id = ?`, recentTS, mCollectedMatch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE folder_items SET copied_at = ? WHERE message_id = ?`, recentTS, mCollectedWrongFolder.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE folder_items SET copied_at = ? WHERE message_id = ?`, oldTS, mCollectedOld.ID); err != nil {
		t.Fatal(err)
	}

	encSec, _ := h.cipher.EncryptString("facts-secret-123456")
	subArchived := &db.WebhookSubscription{
		Name:            "Archived Hook",
		URL:             "https://hook.example.test/archived",
		EncryptedSecret: encSec,
		Enabled:         true,
		EventsJSON:      `["mail.archived"]`,
		BodyMode:        db.WebhookBodyModeSnippet200,
	}
	if err := db.CreateWebhookSubscription(ctx, h.store.DB(), subArchived); err != nil {
		t.Fatal(err)
	}
	subCollected := &db.WebhookSubscription{
		Name:             "Collected Finance Hook",
		URL:              "https://hook.example.test/collected",
		EncryptedSecret:  encSec,
		Enabled:          true,
		EventsJSON:       `["mail.collected"]`,
		FolderFilterJSON: `["Finance/Invoices"]`,
		BodyMode:         db.WebhookBodyModeSnippet200,
	}
	if err := db.CreateWebhookSubscription(ctx, h.store.DB(), subCollected); err != nil {
		t.Fatal(err)
	}

	cli := newAuthedClient(t, h)
	postReplay := func(subID, eventType string) (int, int, int) {
		b, _ := json.Marshal(map[string]any{"days": 30, "event_type": eventType})
		req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/webhooks/"+subID+"/replay-history", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", h.server.URL)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			EnqueuedCount int `json:"enqueued_count"`
			DedupSkipped  int `json:"dedup_skipped"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out.EnqueuedCount, out.DedupSkipped
	}

	// mail.archived replay MUST include ONLY mArchivedRecent (skipping unarchived & out-of-window archived).
	st1, enq1, dedup1 := postReplay(subArchived.ID, "mail.archived")
	if st1 != 200 || enq1 != 1 || dedup1 != 0 {
		t.Fatalf("mail.archived replay unexpected: status=%d enq=%d dedup=%d", st1, enq1, dedup1)
	}
	delsA, err := db.QueryWebhookDeliveries(ctx, h.store.DB(), db.WebhookDeliveryFilter{SubscriptionID: subArchived.ID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(delsA) != 1 || delsA[0].MessageID != mArchivedRecent.ID {
		t.Fatalf("mail.archived replayed wrong messages: %+v (want only %s)", delsA, mArchivedRecent.ID)
	}
	_, enq1b, dedup1b := postReplay(subArchived.ID, "mail.archived")
	if enq1b != 0 || dedup1b != 1 {
		t.Fatalf("mail.archived replay 2nd run must dedup: enq=%d dedup=%d", enq1b, dedup1b)
	}

	// mail.collected replay MUST include ONLY mCollectedMatch (skipping uncollected, wrong folder, and old copied_at).
	st2, enq2, dedup2 := postReplay(subCollected.ID, "mail.collected")
	if st2 != 200 || enq2 != 1 || dedup2 != 0 {
		t.Fatalf("mail.collected replay unexpected: status=%d enq=%d dedup=%d", st2, enq2, dedup2)
	}
	delsC, err := db.QueryWebhookDeliveries(ctx, h.store.DB(), db.WebhookDeliveryFilter{SubscriptionID: subCollected.ID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(delsC) != 1 || delsC[0].MessageID != mCollectedMatch.ID {
		t.Fatalf("mail.collected replayed wrong messages: %+v (want only %s)", delsC, mCollectedMatch.ID)
	}
	_, enq2b, dedup2b := postReplay(subCollected.ID, "mail.collected")
	if enq2b != 0 || dedup2b != 1 {
		t.Fatalf("mail.collected replay 2nd run must dedup: enq=%d dedup=%d", enq2b, dedup2b)
	}
}

func TestWave2GetMessageExpandsDerivedTextBodyAndPreservesPlain(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()

	acc := &db.Account{Name: "Personal", Email: "owner@example.com", ProviderType: "purelymail", Sensitivity: db.SensitivityPersonal}
	if err := db.CreateAccount(ctx, h.store.DB(), acc); err != nil {
		t.Fatal(err)
	}

	const tailMarker = "WAVE2_LONG_HTML_TAIL_BEYOND_64K"
	hugeHTML := "<html><body><p>" + strings.Repeat("Reconciliation statement line entry for full-text check. ", 1700) + "</p><p>" + tailMarker + "</p></body></html>"
	rawHTMLOnly := "Message-ID: <long-html-only@example.com>\r\n" +
		"From: bank@example.com\r\nTo: owner@example.com\r\nSubject: Long HTML Statement\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" + hugeHTML

	ingHTML, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader(rawHTMLOnly),
		SkipTriage:  true,
		SkipWebhook: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dbMsg, err := db.GetMessageByID(ctx, h.store.DB(), ingHTML.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !dbMsg.TextBodyDerived {
		t.Fatal("expected text_body_derived=true in SQLite for HTML-only message")
	}
	if strings.Contains(dbMsg.TextBody, tailMarker) {
		t.Fatal("expected indexed SQLite text_body capped before tailMarker")
	}

	// Genuine multipart/alternative with explicit text/plain must preserve text/plain verbatim.
	rawAlt := strings.Join([]string{
		"Message-ID: <genuine-alt@example.com>",
		"From: sender@example.com",
		"To: owner@example.com",
		"Subject: Genuine Multipart Alternative",
		"MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="ALT99"`,
		"",
		"--ALT99",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"GENUINE_PLAIN_TEXT_AUTHORITATIVE",
		"--ALT99",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<html><body><p>DIFFERENT_HTML_VERSION</p></body></html>",
		"--ALT99--",
	}, "\r\n")
	ingAlt, err := h.engine.IngestLocal(ctx, archive.IngestRequest{
		AccountID:   acc.ID,
		Raw:         strings.NewReader(rawAlt),
		SkipTriage:  true,
		SkipWebhook: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	cli := newAuthedClient(t, h)
	getTextBody := func(id string) string {
		resp, err := cli.Get(h.server.URL + "/api/messages/" + id)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET /api/messages/%s status=%d", id, resp.StatusCode)
		}
		var out struct {
			Message struct {
				TextBody string `json:"text_body"`
			} `json:"message"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Message.TextBody
	}

	gotFull := getTextBody(ingHTML.Message.ID)
	if !strings.Contains(gotFull, tailMarker) {
		t.Fatalf("expected handleGetMessage to expand full plain text beyond 64 KiB (len=%d), missing %q", len(gotFull), tailMarker)
	}
	gotAlt := getTextBody(ingAlt.Message.ID)
	if gotAlt != "GENUINE_PLAIN_TEXT_AUTHORITATIVE" {
		t.Fatalf("expected genuine text/plain preserved verbatim, got %q", gotAlt)
	}
}

func TestWebhookReplayAccountScopeAndCursor(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()
	client := newAuthedClient(t, h)
	target := &db.Account{Name: "Target", Email: "target@example.invalid"}
	other := &db.Account{Name: "Other", Email: "other@example.invalid"}
	for _, a := range []*db.Account{target, other} {
		if err := db.CreateAccount(ctx, h.store.DB(), a); err != nil {
			t.Fatal(err)
		}
	}
	// More than a page of newer events in another account must not hide either target.
	_, err := h.store.DB().ExecContext(ctx, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<2001)
	INSERT INTO messages(id,account_id,date_utc,received_at,archive_rel_path,content_sha256,raw_size,state,created_at,updated_at)
	SELECT 'other-'||n, ?, ?, ?, 'fixture-'||n, 'digest-'||n, 0, 'ARCHIVED_LOCAL', ?, ? FROM seq`, other.ID, db.FormatTime(h.now), db.FormatTime(h.now), db.FormatTime(h.now), db.FormatTime(h.now))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := db.InsertMessage(ctx, h.store.DB(), &db.Message{ID: id, AccountID: target.ID, ReceivedAt: h.now.Add(-time.Hour), ContentSHA256: id, ArchiveRelPath: id}); err != nil {
			t.Fatal(err)
		}
	}
	sub := &db.WebhookSubscription{Name: "Fixture", Enabled: true, EventsJSON: `["mail.received"]`, AccountFilterJSON: `["Target"]`, URL: "https://hook.invalid"}
	if err := db.CreateWebhookSubscription(ctx, h.store.DB(), sub); err != nil {
		t.Fatal(err)
	}
	cursor := ""
	for page := 1; page <= 2; page++ {
		resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/webhooks/"+sub.ID+"/replay-history", map[string]any{"limit": 1, "cursor": cursor}, h.server.URL)
		var result struct {
			Scanned   int    `json:"total_scanned"`
			Enqueued  int    `json:"enqueued_count"`
			Truncated bool   `json:"truncated"`
			Cursor    string `json:"next_cursor"`
		}
		if resp.StatusCode != 200 || json.Unmarshal(raw, &result) != nil || result.Scanned != 1 || result.Enqueued != 1 || result.Truncated != (page == 1) || (result.Cursor != "") != result.Truncated {
			t.Fatalf("page %d: %s", page, raw)
		}
		cursor = result.Cursor
	}

	// A keyword with no matches must still allow scanning beyond the first 2,000 rows.
	filtered := &db.WebhookSubscription{Name: "Filtered", Enabled: true, EventsJSON: `["mail.received"]`, AccountFilterJSON: `["Other"]`, KeywordFilter: "absent", URL: "https://hook.invalid"}
	if err := db.CreateWebhookSubscription(ctx, h.store.DB(), filtered); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{2000, 1} {
		resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/webhooks/"+filtered.ID+"/replay-history", map[string]any{"cursor": cursor}, h.server.URL)
		var result struct {
			Scanned   int    `json:"total_scanned"`
			Truncated bool   `json:"truncated"`
			Cursor    string `json:"next_cursor"`
		}
		if resp.StatusCode != 200 || json.Unmarshal(raw, &result) != nil || result.Scanned != want || result.Truncated != (want == 2000) {
			t.Fatalf("scan limit: %s", raw)
		}
		cursor = result.Cursor
	}
}

func TestRuleReplayCountsCopyAndArchiveFailures(t *testing.T) {
	h := newTestAPIHarness(t, nil)
	ctx := context.Background()
	client := newAuthedClient(t, h)
	acc := &db.Account{Name: "Fixture", Email: "owner@example.invalid"}
	if err := db.CreateAccount(ctx, h.store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{"fixture missing", "fixture blocked", "fixture ok"} {
		res, err := h.engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader("Subject: " + subject + "\r\n\r\nBody")})
		if err != nil {
			t.Fatal(err)
		}
		if subject == "fixture missing" {
			if err := os.Remove(filepath.Join(h.storageMgr.DataDir(), res.Message.ArchiveRelPath)); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, err := h.store.DB().ExecContext(ctx, `CREATE TRIGGER reject_archive BEFORE UPDATE OF state ON messages WHEN OLD.subject='fixture blocked' BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	if err != nil {
		t.Fatal(err)
	}
	rule := &db.TriageRule{Name: "Fixture", Enabled: true, MatchSubject: "fixture", ActionCopyFolderPath: "Fixture", ActionAutoArchive: true}
	if err := db.CreateTriageRule(ctx, h.store.DB(), rule); err != nil {
		t.Fatal(err)
	}
	resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/rules/"+rule.ID+"/replay", map[string]any{"apply_auto_archive": true}, h.server.URL)
	var counts map[string]any
	if resp.StatusCode != 200 || json.Unmarshal(raw, &counts) != nil || counts["matched_count"] != float64(3) || counts["failed_count"] != float64(2) || counts["applied_count"] != float64(1) || counts["archived_count"] != float64(1) {
		t.Fatalf("replay: %s", raw)
	}
}
