package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mcp"
	"github.com/nil-err/letterroost/internal/webhook"
)

func TestWebhookManagementRESTAPIAndReplay(t *testing.T) {
	h := newComposeTestHarness(t, 0)
	client := newAuthedClient(t, h.testAPIHarness)

	var recvFail atomic.Bool
	var lastSig, lastTS, lastEventID, lastEventType string
	var lastBody []byte
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastSig = r.Header.Get(webhook.HeaderSignature256)
		lastTS = r.Header.Get(webhook.HeaderTimestamp)
		lastEventID = r.Header.Get(webhook.HeaderEventID)
		lastEventType = r.Header.Get(webhook.HeaderEventType)
		lastBody = b
		if recvFail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("receiver down"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer receiver.Close()

	// 1) SSRF rejection on cloud metadata URL (AWS & Alibaba Cloud IMDS) & non-HTTP scheme.
	for _, badURL := range []string{"http://169.254.169.254/latest/meta-data", "http://100.100.100.200/latest/meta-data", "file:///etc/passwd"} {
		resp, _ := doJSON(t, client, http.MethodPost, h.server.URL+"/api/webhooks", map[string]any{
			"name": "Bad Hook",
			"url":  badURL,
		}, h.server.URL)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for blocked url %q, got %d", badURL, resp.StatusCode)
		}
	}

	// Verify strict default policy (AllowPrivateNetworks=false) rejects private/loopback targets via API.
	allowPrivFalse := false
	strictH := newTestAPIHarnessWithWebhookConfig(t, nil, webhook.Config{AllowPrivateNetworks: &allowPrivFalse})
	strictClient := newAuthedClient(t, strictH)
	for _, privURL := range []string{"http://127.0.0.1:8080/hook", "http://192.168.1.5/hook", "http://100.100.100.200/latest/meta-data"} {
		resp, _ := doJSON(t, strictClient, http.MethodPost, strictH.server.URL+"/api/webhooks", map[string]any{
			"name": "Strict Blocked",
			"url":  privURL,
		}, strictH.server.URL)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected strict default policy to reject %q with 400, got %d", privURL, resp.StatusCode)
		}
	}

	// 2) Create webhook -> returns one-time plaintext secret, default include_work_accounts=false & work_body_mode=metadata_only.
	resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/webhooks", map[string]any{
		"name":           "Agent Hook",
		"url":            receiver.URL + "/events",
		"events":         []string{"mail.received", "mail.sent"},
		"keyword_filter": "invoice",
		"body_mode":      "snippet_200",
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create webhook status=%d body=%s", resp.StatusCode, string(raw))
	}
	var createOut struct {
		Webhook webhookSubscriptionDTO `json:"webhook"`
		Secret  string                 `json:"secret"`
	}
	if err := json.Unmarshal(raw, &createOut); err != nil {
		t.Fatalf("unmarshal create webhook: %v", err)
	}
	if !strings.HasPrefix(createOut.Secret, "whsec_") || !createOut.Webhook.HasSecret ||
		createOut.Webhook.IncludeWorkAccounts || createOut.Webhook.WorkBodyMode != db.WebhookBodyModeMetadataOnly {
		t.Fatalf("unexpected created webhook: %+v", createOut)
	}
	subID := createOut.Webhook.ID

	// 3) GET /api/webhooks MUST NOT leak plaintext secret!
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/webhooks", nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list webhooks status=%d", resp.StatusCode)
	}
	if strings.Contains(string(raw), createOut.Secret) {
		t.Fatalf("GET /api/webhooks leaked plaintext secret!")
	}

	// 4) POST /api/webhooks/:id/test -> delivers signed webhook.test event & verifies HMAC-SHA256!
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/webhooks/"+subID+"/test", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("test webhook status=%d body=%s", resp.StatusCode, string(raw))
	}
	tsInt, _ := strconv.ParseInt(lastTS, 10, 64)
	if lastEventType != webhook.EventWebhookTest || !webhook.VerifySignature(createOut.Secret, tsInt, lastBody, lastSig) {
		t.Fatalf("test webhook HMAC signature failed: type=%q sig=%q", lastEventType, lastSig)
	}

	// 5) Rotate secret via PUT, then trigger failing test -> dead_letter, query deliveries, recover receiver & replay!
	resp, raw = doJSON(t, client, http.MethodPut, h.server.URL+"/api/webhooks/"+subID, map[string]any{
		"name":           "Agent Hook Updated",
		"rotate_secret":  true,
		"keyword_filter": "invoice",
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update webhook status=%d body=%s", resp.StatusCode, string(raw))
	}
	var updOut struct {
		Webhook webhookSubscriptionDTO `json:"webhook"`
		Secret  string                 `json:"secret"`
	}
	_ = json.Unmarshal(raw, &updOut)
	if updOut.Secret == "" || updOut.Secret == createOut.Secret {
		t.Fatalf("expected rotated secret, got %q", updOut.Secret)
	}

	recvFail.Store(true)
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/webhooks/"+subID+"/test", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("failing test webhook status=%d body=%s", resp.StatusCode, string(raw))
	}
	var failDelOut struct {
		Delivery webhookDeliveryDTO `json:"delivery"`
	}
	_ = json.Unmarshal(raw, &failDelOut)
	if failDelOut.Delivery.Status != db.DeliveryStatusDeadLetter || failDelOut.Delivery.LastStatusCode != http.StatusInternalServerError {
		t.Fatalf("expected dead_letter delivery, got %+v", failDelOut.Delivery)
	}

	// Filter deliveries by status=dead_letter.
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/webhooks/deliveries?status=dead_letter&subscription_id="+subID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list deliveries status=%d", resp.StatusCode)
	}
	var delList struct {
		Deliveries []webhookDeliveryDTO `json:"deliveries"`
		Total      int                  `json:"total"`
	}
	_ = json.Unmarshal(raw, &delList)
	if delList.Total != 1 || delList.Deliveries[0].ID != failDelOut.Delivery.ID {
		t.Fatalf("unexpected dead_letter list: %+v", delList)
	}

	// Recover receiver and replay delivery -> preserves event_id and signs with rotated secret!
	recvFail.Store(false)
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/webhooks/deliveries/"+failDelOut.Delivery.ID+"/replay", map[string]any{}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replay delivery status=%d body=%s", resp.StatusCode, string(raw))
	}
	var replayOut struct {
		Delivery webhookDeliveryDTO `json:"delivery"`
	}
	_ = json.Unmarshal(raw, &replayOut)
	if replayOut.Delivery.Status != db.DeliveryStatusDelivered || replayOut.Delivery.EventID != failDelOut.Delivery.EventID {
		t.Fatalf("expected delivered replay with same event_id, got %+v", replayOut.Delivery)
	}
	tsInt2, _ := strconv.ParseInt(lastTS, 10, 64)
	if lastEventID != failDelOut.Delivery.EventID || !webhook.VerifySignature(updOut.Secret, tsInt2, lastBody, lastSig) {
		t.Fatalf("replayed webhook must keep event_id and use rotated secret")
	}

	// 6) Delete webhook subscription.
	resp, _ = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/webhooks/"+subID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete webhook status=%d", resp.StatusCode)
	}
}

func TestMCPTokensApprovalEndpointAndMountedMCPE2E(t *testing.T) {
	h := newComposeTestHarness(t, 0)
	ctx := context.Background()
	client := newAuthedClient(t, h.testAPIHarness)

	// Seed Purelymail personal account + WorkMail work account.
	encPers, _ := h.cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "owner@sample.test", Password: "pw1"})
	persAcc := &db.Account{
		Name:                   "example.org",
		Email:                  "owner@sample.test",
		ProviderType:           "purelymail",
		SMTPHost:               "smtp.purelymail.com",
		SMTPPort:               465,
		EncryptedCredentials:   encPers,
		Sensitivity:            db.SensitivityPersonal,
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["sample.test"]`,
	}
	if err := db.CreateAccount(ctx, h.store.DB(), persAcc); err != nil {
		t.Fatalf("CreateAccount pers: %v", err)
	}
	encWork, _ := h.cipher.EncryptCredentials(&crypto.AccountCredentials{Username: "worker@workmail.test", Password: "pw2"})
	workAcc := &db.Account{
		Name:                 "WorkMail",
		Email:                "worker@workmail.test",
		ProviderType:         "workmail",
		SMTPHost:             "smtp.office.example.org",
		SMTPPort:             465,
		EncryptedCredentials: encWork,
		Sensitivity:          db.SensitivityWork,
	}
	if err := db.CreateAccount(ctx, h.store.DB(), workAcc); err != nil {
		t.Fatalf("CreateAccount work: %v", err)
	}

	// 1) CSRF protection on /api/mcp/tokens rejects cross-origin browser requests.
	resp, _ := doJSON(t, client, http.MethodPost, h.server.URL+"/api/mcp/tokens", map[string]any{
		"name": "Bad Origin",
	}, "https://evil.example")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF on cross-origin POST /api/mcp/tokens, got %d", resp.StatusCode)
	}

	// 2) Create default PAT -> scopes default to ["read","organize","draft"] (no send!).
	resp, raw := doJSON(t, client, http.MethodPost, h.server.URL+"/api/mcp/tokens", map[string]any{
		"name": "Default Assistant",
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create default PAT status=%d body=%s", resp.StatusCode, string(raw))
	}
	var defTok struct {
		Token          mcpTokenDTO `json:"token"`
		PlaintextToken string      `json:"plaintext_token"`
	}
	_ = json.Unmarshal(raw, &defTok)
	if !strings.HasPrefix(defTok.PlaintextToken, mcp.PATPrefix) {
		t.Fatalf("expected mh_pat_ prefix, got %q", defTok.PlaintextToken)
	}
	for _, sc := range defTok.Token.Scopes {
		if sc == mcp.ScopeSend {
			t.Fatalf("default PAT must NOT include send scope: %v", defTok.Token.Scopes)
		}
	}

	// 3) Create full-scope PAT (explicitly includes send) for E2E approval flow.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/mcp/tokens", map[string]any{
		"name":   "Send Approved Agent",
		"scopes": []string{"read", "organize", "draft", "send"},
	}, h.server.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create send PAT status=%d body=%s", resp.StatusCode, string(raw))
	}
	var sendTok struct {
		Token          mcpTokenDTO `json:"token"`
		PlaintextToken string      `json:"plaintext_token"`
	}
	_ = json.Unmarshal(raw, &sendTok)

	// GET /api/mcp/tokens MUST NEVER leak plaintext_token or token_hash!
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/mcp/tokens", nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list mcp tokens status=%d", resp.StatusCode)
	}
	if strings.Contains(string(raw), sendTok.PlaintextToken) || strings.Contains(string(raw), mcp.HashToken(sendTok.PlaintextToken)) {
		t.Fatal("GET /api/mcp/tokens leaked plaintext token or hash!")
	}

	// Helper to call mounted /mcp with Bearer PAT (no cookies, foreign Origin to prove CSRF exemption!).
	mcpCall := func(pat, toolName string, args map[string]any) (int, bool, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": args,
			},
		})
		req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://external-mcp-client.example")
		req.Header.Set("Authorization", "Bearer "+pat)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			return r.StatusCode, true, nil
		}
		var rpc map[string]any
		_ = json.Unmarshal(b, &rpc)
		res := rpc["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		return r.StatusCode, isErr, res["structuredContent"].(map[string]any)
	}

	// 4) MCP creates drafts on both personal & WorkMail work accounts.
	code, isErr, persDrf := mcpCall(sendTok.PlaintextToken, "create_draft", map[string]any{
		"account_id":   persAcc.ID,
		"from_address": "agent@sample.test",
		"to":           []string{"dest@example.test"},
		"subject":      "E2E Approved Draft",
		"text_body":    "Hello via Web UI approval!",
	})
	if code != http.StatusOK || isErr {
		t.Fatalf("MCP create_draft personal failed: code=%d res=%v", code, persDrf)
	}
	persDraftID := persDrf["draft_id"].(string)

	code, isErr, workDrf := mcpCall(sendTok.PlaintextToken, "create_draft", map[string]any{
		"account_id": workAcc.ID,
		"to":         []string{"external@partner.test"},
		"subject":    "Work Draft",
		"text_body":  "Work body",
	})
	if code != http.StatusOK || isErr {
		t.Fatalf("MCP create_draft work failed: code=%d res=%v", code, workDrf)
	}
	workDraftID := workDrf["draft_id"].(string)

	// 5) Web UI approve endpoint requires expected_content_digest (400 if omitted) & blocks WorkMail work draft (403 Forbidden)!
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts/"+persDraftID+"/approve-mcp-send", map[string]any{"ttl_minutes": 15}, h.server.URL)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when expected_content_digest is missing, got %d body=%s", resp.StatusCode, string(raw))
	}

	workDigest := workDrf["content_digest"].(string)
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts/"+workDraftID+"/approve-mcp-send", map[string]any{
		"expected_content_digest": workDigest,
	}, h.server.URL)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on approve-mcp-send for work draft, got %d body=%s", resp.StatusCode, string(raw))
	}

	// 5b) P0-2 CAS check: GET /api/drafts/:id exposes content_digest; stale/mismatched digest returns 409 Conflict!
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/drafts/"+persDraftID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get draft before approve status=%d", resp.StatusCode)
	}
	var preGet struct {
		Draft draftDTO `json:"draft"`
	}
	_ = json.Unmarshal(raw, &preGet)
	if preGet.Draft.ContentDigest == "" || preGet.Draft.ContentDigest != persDrf["content_digest"].(string) {
		t.Fatalf("expected GET /api/drafts/:id content_digest %q, got %q", persDrf["content_digest"], preGet.Draft.ContentDigest)
	}
	staleDigest := preGet.Draft.ContentDigest

	// Simulate background modification (e.g. MCP update_draft) right after owner loaded the draft.
	code, isErr, updPers := mcpCall(sendTok.PlaintextToken, "update_draft", map[string]any{
		"draft_id":  persDraftID,
		"text_body": "Modified after owner loaded draft!",
	})
	if code != http.StatusOK || isErr {
		t.Fatalf("MCP update_draft failed: code=%d res=%v", code, updPers)
	}
	// Attempting to approve using the stale digest MUST return 409 Conflict!
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts/"+persDraftID+"/approve-mcp-send", map[string]any{
		"expected_content_digest": staleDigest,
		"ttl_minutes":             15,
	}, h.server.URL)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "draft_content_mismatch") {
		t.Fatalf("expected 409 draft_content_mismatch on stale digest, got %d body=%s", resp.StatusCode, string(raw))
	}

	// Reload fresh draft digest and approve -> 200 OK!
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/drafts/"+persDraftID, nil, h.server.URL)
	_ = json.Unmarshal(raw, &preGet)
	freshDigest := preGet.Draft.ContentDigest
	if freshDigest == "" || freshDigest == staleDigest {
		t.Fatalf("expected fresh content_digest to differ from stale digest")
	}

	// 6) Web UI approves personal draft with matching expected_content_digest -> returns one-time approval_token -> GET /api/drafts/:id reflects mcp_approval_active=true.
	resp, raw = doJSON(t, client, http.MethodPost, h.server.URL+"/api/drafts/"+persDraftID+"/approve-mcp-send", map[string]any{
		"expected_content_digest": freshDigest,
		"ttl_minutes":             15,
	}, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve personal draft status=%d body=%s", resp.StatusCode, string(raw))
	}
	var apvOut mcp.DraftApprovalResult
	_ = json.Unmarshal(raw, &apvOut)
	if !strings.HasPrefix(apvOut.ApprovalToken, mcp.ApprovalTokenPrefix) {
		t.Fatalf("unexpected approval_token: %+v", apvOut)
	}

	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/drafts/"+persDraftID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get draft status=%d", resp.StatusCode)
	}
	var getDrf struct {
		Draft draftDTO `json:"draft"`
	}
	_ = json.Unmarshal(raw, &getDrf)
	if !getDrf.Draft.MCPApprovalActive || !strings.HasPrefix(getDrf.Draft.CreatedBy, "mcp:") {
		t.Fatalf("expected mcp_approval_active=true and mcp created_by, got %+v", getDrf.Draft)
	}

	// 7) MCP send_draft succeeds with Web UI approval_token!
	code, isErr, sendRes := mcpCall(sendTok.PlaintextToken, "send_draft", map[string]any{
		"draft_id":        persDraftID,
		"approval_token":  apvOut.ApprovalToken,
		"idempotency_key": "http-e2e-send-1",
	})
	if code != http.StatusOK || isErr || sendRes["sent"] != true {
		t.Fatalf("MCP send_draft failed: code=%d isErr=%v res=%v", code, isErr, sendRes)
	}
	if len(h.dialer.sends) != 1 || h.dialer.sends[0].EnvelopeFrom != "agent@sample.test" {
		t.Fatalf("expected 1 SMTP delivery from agent@sample.test, got %+v", h.dialer.sends)
	}

	// 8) GET /api/mcp/audit-logs contains enriched audit trail without leaking approval_token!
	resp, raw = doJSON(t, client, http.MethodGet, h.server.URL+"/api/mcp/audit-logs?token_id="+sendTok.Token.ID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list audit logs status=%d", resp.StatusCode)
	}
	if strings.Contains(string(raw), apvOut.ApprovalToken) {
		t.Fatal("GET /api/mcp/audit-logs leaked plaintext approval_token!")
	}
	var auditOut struct {
		Logs  []mcpAuditLogDTO `json:"logs"`
		Total int              `json:"total"`
	}
	_ = json.Unmarshal(raw, &auditOut)
	if auditOut.Total < 3 || auditOut.Logs[0].TokenName != "Send Approved Agent" {
		t.Fatalf("unexpected audit logs: %+v", auditOut)
	}

	// 9) DELETE /api/mcp/tokens/:id revokes PAT -> immediate 401 on /mcp!
	resp, _ = doJSON(t, client, http.MethodDelete, h.server.URL+"/api/mcp/tokens/"+sendTok.Token.ID, nil, h.server.URL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke PAT status=%d", resp.StatusCode)
	}
	code, _, _ = mcpCall(sendTok.PlaintextToken, "list_accounts", map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /mcp after PAT revocation, got %d", code)
	}
}
