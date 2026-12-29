package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
)

const syntheticSCMaxKey = "scx-12345-AbCdEfGhIjKlMnOpQrStUvWx"

func TestSCMaxEndpointAndCredentialRedaction(t *testing.T) {
	endpoint, err := SCMaxEndpoint(syntheticSCMaxKey)
	if err != nil || endpoint != "https://12345.max.ft07.com/v1/send" {
		t.Fatalf("endpoint=%q err=%v", endpoint, err)
	}
	for _, key := range []string{
		"", "SCTlegacy", "sctp12345tlegacy", "SCX-12345-Token", "scx-12345-",
		"scx-１２-Token", "scx-12-To_ken", "scx-12-To\x00ken", " " + syntheticSCMaxKey, syntheticSCMaxKey + "\n",
	} {
		endpoint, err := SCMaxEndpoint(key)
		if endpoint != "" || err == nil || (key != "" && strings.Contains(err.Error(), key)) {
			t.Fatalf("accepted invalid SendKey or disclosed input: endpoint=%q err=%v", endpoint, err)
		}
	}
	fakeBearer := "fixture-" + t.Name()
	raw := `{"readkey":"private value, even with punctuation","other":"Bearer ` + fakeBearer + `","sendkey":"differentKey"}` +
		" /?readkey=uriSecret&sendkey=urlSecret " + syntheticSCMaxKey +
		" %raw scx%2D12345%2DAbCdEfGhIjKlMnOpQrStUvWx %73cx-5678-A987"
	safe := redactDeliveryDiagnostic(raw, syntheticSCMaxKey)
	for _, credential := range []string{"private value", fakeBearer, "differentKey", "uriSecret", "urlSecret", "AbCdEf", "A987"} {
		if strings.Contains(safe, credential) {
			t.Fatalf("credential survived redaction: %s", safe)
		}
	}
}

func TestSCMaxFormattingAndLimits(t *testing.T) {
	const publicURL = "https://1.1.1.1/mailhub/"
	ctx := context.Background()
	sub := &db.WebhookSubscription{Name: "演示", SCMaxTagsJSON: `[""," 标签 ","标签","LetterRoost","one","two","three","four","five","six","seven","eight","nine"]`}
	var event scmaxEvent
	event.Account.Name = "个人"
	event.Account.Address = "owner@example.test"
	event.OccurredAt = "2026-12-08T12:00:00Z"
	event.Error = "授权已过期"
	event.Message.From = "sender@example.test"
	event.Message.To = "recipient@example.test"
	event.Message.Folders = []string{"发票"}
	event.Message.Subject = strings.Repeat("题", 110)
	event.Message.Snippet = strings.Repeat("摘", 220)
	event.Message.TextBody = strings.Repeat("正文😀", 10000)
	event.Message.BodyMode = db.WebhookBodyModeFull
	render := func(eventType, baseURL string) scmaxRequest {
		t.Helper()
		var payload any = event
		if eventType == EventWebhookTest {
			payload = testEventPayload{OccurredAt: event.OccurredAt, Message: "SCMax test message"}
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body, err := buildSCMaxRequest(ctx, sub, eventType, raw, baseURL)
		if err != nil {
			t.Fatal(err)
		}
		var result scmaxRequest
		if err := json.Unmarshal(body, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	out := render(archive.EventMailReceived, publicURL)
	if utf8.RuneCountInString(out.Title) != 100 || !strings.HasSuffix(out.Title, "…") ||
		utf8.RuneCountInString(out.Short) != 200 || !strings.HasSuffix(out.Short, "…") {
		t.Fatalf("bad title or short: %q / %q", out.Title, out.Short)
	}
	button := "\n\n[打开 LetterRoost](https://1.1.1.1/mailhub/?sc.button=1&sc.style=primary&sc.icon=external-link)"
	if len(out.Desp) > scmaxMaxDespBytes || !utf8.ValidString(out.Desp) || !strings.HasSuffix(out.Desp, scmaxTruncatedNote+button) {
		t.Fatalf("description failed byte budget or lost its button: %d bytes", len(out.Desp))
	}
	if len(out.Tags) != 10 || strings.Join(out.Tags[:4], ",") != "LetterRoost,个人,已收信,标签" {
		t.Fatalf("unexpected tags: %v", out.Tags)
	}
	if tags := CleanSCMaxTags([]string{strings.Repeat("标", 35), strings.Repeat("标", 32)}); len(tags) != 1 || utf8.RuneCountInString(tags[0]) != 32 {
		t.Fatalf("tags were not truncated and deduplicated: %v", tags)
	}
	event.Message.BodyMode = db.WebhookBodyModeSnippet200
	event.Message.Subject = ""
	out = render(archive.EventMailArchived, "")
	if out.Title != "[个人·已归档] (无主题)" ||
		strings.Count(out.Desp, "摘") != 201 || strings.Contains(out.Desp, "正文") {
		t.Fatalf("unexpected archived snippet: %+v", out)
	}
	event.Message.BodyMode = db.WebhookBodyModeMetadataOnly
	for eventType, title := range map[string]string{
		archive.EventMailCollected: "[个人·已分拣] (无主题)",
		archive.EventMailSent:      "[个人·已发送] (无主题)",
	} {
		out = render(eventType, "")
		if out.Title != title || strings.Contains(out.Desp+out.Short, "摘") ||
			!strings.Contains(out.Desp, "发票") || !strings.Contains(out.Short, "sender@example.test") {
			t.Fatalf("unexpected metadata-only push for %s: %+v", eventType, out)
		}
	}
	out = render(archive.EventAccountAuthError, publicURL)
	if out.Title != "[LetterRoost 认证异常] 个人" || !strings.Contains(out.Desp, "授权已过期") ||
		!strings.HasSuffix(out.Desp, "[检查 LetterRoost 账号设置](https://1.1.1.1/mailhub/?sc.button=1&sc.style=danger&sc.icon=bell#/settings)") {
		t.Fatalf("unexpected auth notification: %+v", out)
	}
	for _, base := range []string{
		"http://127.0.0.1", "https://[::1]", "https://mail.internal", "http://localhost", "https://mail.invalid",
	} {
		if out := render(archive.EventAccountAuthError, base); !strings.Contains(out.Desp, "sc.button") {
			t.Fatalf("missing local button for %q", base)
		}
	}
	for _, base := range []string{"file:///tmp", "https://user@localhost", "https:///missing", "javascript:alert(1)"} {
		if out := render(archive.EventAccountAuthError, base); strings.Contains(out.Desp, "sc.button") {
			t.Fatalf("emitted button for %q", base)
		}
	}
	if out := render(EventWebhookTest, publicURL); out.Title != "[LetterRoost] 测试推送：演示" || strings.Contains(out.Desp, "sc.button") {
		t.Fatalf("unexpected test notification: %+v", out)
	}
}

func TestSCMaxOutboxRetryAndPolicyReplay(t *testing.T) {
	ctx := context.Background()
	store, _, cipher, engine, clock := setupWebhookTestEnv(t)
	var unwantedHits atomic.Int32
	unwanted := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		unwantedHits.Add(1)
	}))
	defer unwanted.Close()

	var status atomic.Int32
	requests := make(chan scmaxRequest, 16)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/send" ||
			r.Header.Get("Authorization") != "Bearer "+syntheticSCMaxKey ||
			r.Header.Get(HeaderSignature256) != "" || r.Header.Get(HeaderEventID) != "" ||
			r.Header.Get("Content-Type") != "application/json; charset=utf-8" ||
			r.Header.Get("User-Agent") != "MailHub-Webhook/1.0" {
			t.Error("unexpected SCMax endpoint, authentication or headers")
		}
		var request scmaxRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		requests <- request
		w.Header().Set("X-Request-ID", "synthetic-request")
		switch code := int(status.Load()); code {
		case http.StatusTooManyRequests:
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(code)
		case http.StatusServiceUnavailable:
			w.WriteHeader(code)
		case http.StatusTemporaryRedirect:
			w.Header().Set("Location", unwanted.URL)
			w.WriteHeader(code)
		case http.StatusForbidden:
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{"code":"host_mismatch","message":"denied Bearer %s","readkey":"syntheticReadKey"}`, syntheticSCMaxKey)
		case http.StatusOK:
			// A 200 with no identifier cannot be counted as an accepted delivery.
			_, _ = fmt.Fprint(w, `{"pushid":" ","message_id":""}`)
		default:
			_, _ = fmt.Fprintf(w, `{"message_id":"42","sendkey":%q}`, syntheticSCMaxKey)
		}
	}))
	defer receiver.Close()
	worker := NewWorker(store, cipher, Config{
		AllowPrivateNetworks: boolPtr(true),
		Clock:                clock.Now, HTTPClient: receiver.Client(), SCMaxEndpointBuilder: func(uid string) string {
			if uid != "12345" {
				t.Errorf("incorrect SendKey UID: %q", uid)
			}
			return receiver.URL + "/v1/send"
		},
	})
	encrypted, err := cipher.EncryptString(syntheticSCMaxKey)
	if err != nil {
		t.Fatal(err)
	}
	sub := &db.WebhookSubscription{
		Name: "工作邮件通知", URL: unwanted.URL, Enabled: true, EncryptedSecret: encrypted, TargetType: db.WebhookTargetTypeSCMax,
		EventsJSON: `["mail.received"]`, KeywordFilter: "invoice", WorkBodyMode: db.WebhookBodyModeFull, IncludeWorkAccounts: true,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatal(err)
	}
	account := &db.Account{Name: "工作", Email: "work@example.test", Sensitivity: db.SensitivityWork}
	if err := db.CreateAccount(ctx, store.DB(), account); err != nil {
		t.Fatal(err)
	}
	ingest := func(subject, marker string) {
		t.Helper()
		if _, err := engine.IngestLocal(ctx, archive.IngestRequest{
			AccountID: account.ID, Raw: strings.NewReader("Subject: " + subject + "\r\nFrom: vendor@example.test\r\n\r\n" + marker + "\r\n"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ingest("Unrelated", "excluded by keyword")
	const privateMarker = "synthetic confidential invoice body"
	ingest("Invoice", privateMarker)
	deliveries, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventMailReceived, Limit: 200})
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("expected one matching Outbox delivery, got %d, err=%v", len(deliveries), err)
	}
	id := deliveries[0].ID
	process := func(code int, expectedStatus string) *db.WebhookDelivery {
		t.Helper()
		status.Store(int32(code))
		if batch, err := worker.ProcessDue(ctx, 10); err != nil || batch.Claimed != 1 {
			t.Fatalf("unexpected batch=%+v err=%v", batch, err)
		}
		d, err := db.GetWebhookDeliveryByID(ctx, store.DB(), id)
		if err != nil || d.Status != expectedStatus {
			t.Fatalf("expected %s: %+v err=%v", expectedStatus, d, err)
		}
		return d
	}
	takeRequest := func() scmaxRequest {
		t.Helper()
		select {
		case request := <-requests:
			return request
		default:
			t.Fatal("SCMax server received no request")
			return scmaxRequest{}
		}
	}
	d := process(http.StatusTooManyRequests, db.DeliveryStatusFailed)
	if d.NextRetryAt == nil || !d.NextRetryAt.Equal(clock.Now().Add(90*time.Second)) {
		t.Fatalf("429 did not respect Retry-After: %v", d.NextRetryAt)
	}
	if req := takeRequest(); !strings.Contains(req.Desp, privateMarker) {
		t.Fatalf("precondition: initial delivery lacked full work body: %+v", req)
	}
	if batch, err := worker.ProcessDue(ctx, 10); err != nil || batch.Claimed != 0 {
		t.Fatalf("delivery claimed before Retry-After: %+v err=%v", batch, err)
	}
	clock.Advance(90 * time.Second)
	d = process(http.StatusOK, db.DeliveryStatusFailed)
	if d.LastStatusCode != 200 || !strings.Contains(d.LastError, "missing valid pushid") {
		t.Fatalf("200 without identifier did not produce an actionable error: %+v", d)
	}
	takeRequest()
	clock.Advance(d.NextRetryAt.Sub(clock.Now()))
	d = process(http.StatusTemporaryRedirect, db.DeliveryStatusFailed)
	takeRequest()
	clock.Advance(d.NextRetryAt.Sub(clock.Now()))
	d = process(http.StatusServiceUnavailable, db.DeliveryStatusFailed)
	takeRequest()
	clock.Advance(d.NextRetryAt.Sub(clock.Now()))
	d = process(http.StatusForbidden, db.DeliveryStatusDeadLetter)
	takeRequest()
	if d.NextRetryAt != nil || !strings.Contains(d.LastError, "HTTP 403 (X-Request-ID: synthetic-request)") ||
		!strings.Contains(d.LastError, "host_mismatch") || strings.Contains(d.LastError+d.LastResponseBody, syntheticSCMaxKey) ||
		strings.Contains(d.LastResponseBody, "syntheticReadKey") {
		t.Fatalf("bad terminal diagnostics: %+v", d)
	}
	sub.WorkBodyMode = db.WebhookBodyModeMetadataOnly
	if err := db.UpdateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatal(err)
	}
	status.Store(0)
	replayed, err := worker.ReplayDelivery(ctx, id)
	if err != nil || replayed.EventID != d.EventID || replayed.Status != db.DeliveryStatusDelivered ||
		strings.Contains(replayed.LastResponseBody, syntheticSCMaxKey) || !strings.Contains(replayed.LastResponseBody, "synthetic-request") {
		t.Fatalf("unexpected replay: %+v err=%v", replayed, err)
	}
	if req := takeRequest(); strings.Contains(req.Short+req.Desp, privateMarker) || !strings.Contains(req.Desp, "vendor@example.test") {
		t.Fatalf("replay failed to apply live work-account redaction: %+v", req)
	}
	if unwantedHits.Load() != 0 {
		t.Fatal("request reached stored or redirected URL")
	}
}

func TestSCMaxRetryAfterHTTPDate(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for _, layout := range []string{http.TimeFormat, time.RFC1123} {
		if delay := parseRetryAfter(now.Add(time.Minute).Format(layout), now); delay != time.Minute {
			t.Fatalf("HTTP-date Retry-After parsed as %v", delay)
		}
	}
	for _, value := range []string{"", "-30", "later", now.Add(-time.Minute).Format(http.TimeFormat)} {
		if delay := parseRetryAfter(value, now); delay != 0 {
			t.Fatalf("invalid or expired Retry-After %q: %v", value, delay)
		}
	}
}

func TestSCMaxPermanentHTTPFailures(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
		resp := &http.Response{StatusCode: status, Header: http.Header{"X-Request-Id": {"trace-id"}}}
		body := `{"code":42,"error":"synthetic failure"}`
		delivered, terminal, diagnostic, snippet := summarizeSCMaxResponse(resp, []byte(body), true, body, "")
		if delivered || !terminal || !strings.Contains(diagnostic, fmt.Sprintf("HTTP %d", status)) ||
			!strings.Contains(diagnostic, "code=42: synthetic failure") || !strings.Contains(snippet, "X-Request-ID: trace-id") {
			t.Fatalf("HTTP %d was not classified as terminal with diagnostics: %q / %q", status, diagnostic, snippet)
		}
	}
}
