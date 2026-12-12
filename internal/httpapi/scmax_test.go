package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/webhook"
)

func TestSCMaxWebhookAPI(t *testing.T) {
	const (
		firstKey  = "scx-12345-AbCdEfGhIjKlMnOpQrStUvWx"
		secondKey = "scx-67890-YzAbCdEfGhIjKlMnOpQrSt"
	)
	ctx := context.Background()
	var status atomic.Int32
	status.Store(http.StatusOK)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/67890/v1/send" || r.Header.Get("Authorization") != "Bearer "+secondKey ||
			r.Header.Get(webhook.HeaderSignature256) != "" {
			t.Error("test push did not use the newly configured SCMax endpoint and credential")
		}
		var body struct {
			Title string `json:"title"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Title != "[LetterRoost] 测试推送：SCMax 演示" {
			t.Errorf("unexpected test push: %+v err=%v", body, err)
		}
		w.Header().Set("X-Request-ID", "request-123")
		w.WriteHeader(int(status.Load()))
		_, _ = fmt.Fprintf(w, `{"pushid":"42","readkey":"syntheticReadToken","message":"Bearer %s"}`, secondKey)
	}))
	defer receiver.Close()

	h := newTestAPIHarnessWithWebhookConfig(t, nil, webhook.Config{SCMaxEndpointBuilder: func(uid string) string {
		return receiver.URL + "/" + uid + "/v1/send"
	}})
	client := newAuthedClient(t, h)
	base := h.server.URL + "/api/webhooks"
	request := func(method, endpoint string, input any, expectedStatus int) []byte {
		t.Helper()
		resp, body := doJSON(t, client, method, endpoint, input, h.server.URL)
		if resp.StatusCode != expectedStatus {
			t.Fatalf("%s %s: got %d, expected %d: %s", method, endpoint, resp.StatusCode, expectedStatus, body)
		}
		for _, credential := range []string{firstKey, secondKey, "syntheticReadToken"} {
			if strings.Contains(string(body), credential) {
				t.Fatalf("%s %s disclosed a SCMax credential", method, endpoint)
			}
		}
		return body
	}
	type result struct {
		Webhook webhookSubscriptionDTO `json:"webhook"`
		Secret  string                 `json:"secret"`
	}
	readResult := func(raw []byte) result {
		t.Helper()
		var out result
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, input := range []map[string]any{
		{"name": "invalid", "target_type": "unknown"},
		{"name": "invalid", "target_type": "scmax", "secret": "SCTsynthetic"},
		{"name": "invalid", "target_type": "scmax"},
		{"name": "invalid", "target_type": "scmax", "secret": " " + firstKey},
		{"name": "invalid", "target_type": "scmax", "secret": firstKey, "rotate_secret": true},
	} {
		request(http.MethodPost, base, input, http.StatusBadRequest)
	}
	created := readResult(request(http.MethodPost, base, map[string]any{
		"name": "SCMax 演示", "target_type": "scmax", "secret": firstKey,
		"url": "http://169.254.169.254/untrusted", "scmax_tags": []string{" one ", "one", "", strings.Repeat("长", 40)},
	}, http.StatusCreated))
	sub := created.Webhook
	if created.Secret != "" || sub.TargetType != db.WebhookTargetTypeSCMax || !sub.HasSecret ||
		sub.URL != "https://12345.max.ft07.com/v1/send" || !slices.Equal(sub.SCMaxTags, []string{"one", strings.Repeat("长", 32)}) {
		t.Fatalf("unexpected create response: %+v", sub)
	}
	subURL := base + "/" + sub.ID
	loadStored := func() *db.WebhookSubscription {
		t.Helper()
		stored, err := db.GetWebhookSubscriptionByID(ctx, h.store.DB(), sub.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	encrypted := loadStored().EncryptedSecret
	decrypted, err := h.cipher.DecryptString(encrypted)
	if err != nil || encrypted == firstKey || decrypted != firstKey {
		t.Fatal("SCMax SendKey was not stored encrypted")
	}
	request(http.MethodPut, subURL, map[string]any{"rotate_secret": true}, http.StatusBadRequest)
	request(http.MethodPut, subURL, map[string]any{"target_type": "generic"}, http.StatusBadRequest)
	request(http.MethodPut, subURL, map[string]any{"secret": "sctp12345tlegacy"}, http.StatusBadRequest)
	edited := readResult(request(http.MethodPut, subURL, map[string]any{
		"enabled": false, "url": receiver.URL, "secret": "",
	}, http.StatusOK))
	if edited.Secret != "" || edited.Webhook.TargetType != sub.TargetType || edited.Webhook.URL != sub.URL ||
		edited.Webhook.Enabled || loadStored().EncryptedSecret != encrypted {
		t.Fatalf("partial SCMax edit changed the channel, URL or credential: %+v", edited.Webhook)
	}
	updated := readResult(request(http.MethodPut, subURL, map[string]any{
		"target_type": "scmax", "secret": secondKey, "scmax_tags": []string{},
	}, http.StatusOK))
	if updated.Secret != "" || updated.Webhook.URL != "https://67890.max.ft07.com/v1/send" || len(updated.Webhook.SCMaxTags) != 0 {
		t.Fatalf("unexpected SCMax credential replacement response: %+v", updated.Webhook)
	}
	list := request(http.MethodGet, base, nil, http.StatusOK)
	if !strings.Contains(string(list), `"supported_target_types":["generic","scmax"]`) {
		t.Fatalf("list did not advertise SCMax: %s", list)
	}
	for _, expectedStatus := range []string{db.DeliveryStatusDelivered, db.DeliveryStatusDeadLetter} {
		if expectedStatus == db.DeliveryStatusDeadLetter {
			status.Store(http.StatusServiceUnavailable)
		}
		body := request(http.MethodPost, subURL+"/test", map[string]any{}, http.StatusOK)
		var out struct {
			Delivery webhookDeliveryDTO `json:"delivery"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.Delivery.Status != expectedStatus ||
			out.Delivery.Attempts != 1 || out.Delivery.NextRetryAt != nil || !strings.Contains(out.Delivery.LastResponseBody, "request-123") {
			t.Fatalf("unexpected test delivery: %+v err=%v", out.Delivery, err)
		}
	}
	request(http.MethodPut, subURL, map[string]any{
		"target_type": "generic", "url": receiver.URL, "secret": secondKey,
	}, http.StatusBadRequest)
	generic := readResult(request(http.MethodPut, subURL, map[string]any{
		"target_type": "generic", "url": receiver.URL + "/hook",
	}, http.StatusOK))
	decrypted, err = h.cipher.DecryptString(loadStored().EncryptedSecret)
	if generic.Webhook.TargetType != db.WebhookTargetTypeGeneric || !strings.HasPrefix(generic.Secret, "whsec_") ||
		generic.Webhook.URL != receiver.URL+"/hook" || err != nil || decrypted != generic.Secret {
		t.Fatalf("generic channel did not receive a fresh HMAC credential: %+v", generic.Webhook)
	}
	request(http.MethodPut, subURL, map[string]any{"target_type": "scmax"}, http.StatusBadRequest)
	switched := readResult(request(http.MethodPut, subURL, map[string]any{
		"target_type": "scmax", "secret": firstKey,
	}, http.StatusOK))
	if switched.Secret != "" || switched.Webhook.TargetType != db.WebhookTargetTypeSCMax || switched.Webhook.URL != sub.URL {
		t.Fatalf("generic -> SCMax switch failed: %+v", switched.Webhook)
	}
}
