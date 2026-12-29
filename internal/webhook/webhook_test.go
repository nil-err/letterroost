package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func setupWebhookTestEnv(t *testing.T) (*db.Store, *storage.Manager, *crypto.Cipher, *archive.Engine, *fakeClock) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()

	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	mgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	keyB64, err := crypto.GenerateKeyBase64()
	if err != nil {
		t.Fatalf("GenerateKeyBase64: %v", err)
	}
	cipher, err := crypto.NewFromString(keyB64)
	if err != nil {
		t.Fatalf("crypto.NewFromString: %v", err)
	}

	clk := &fakeClock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	eng := archive.NewEngine(store, mgr, archive.WithClock(clk.Now))
	return store, mgr, cipher, eng, clk
}

func boolPtr(v bool) *bool { return &v }

func TestSSRFPolicyAndRedirectBlocking(t *testing.T) {
	if DefaultSSRFPolicy().AllowPrivateNetworks {
		t.Fatal("DefaultSSRFPolicy must disable private network delivery by default")
	}
	homelabPolicy := SSRFPolicy{AllowPrivateNetworks: true}
	strictPolicy := SSRFPolicy{AllowPrivateNetworks: false}

	// Always blocked regardless of AllowPrivateNetworks.
	alwaysBlocked := []string{
		"",
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"ftp://example.com/file",
		"http://" + url.UserPassword("demo", "synthetic").String() + "@example.com/hook",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"https://100.100.100.200/latest/meta-data/",
		"https://169.254.0.1/imds",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://metadata.goog/computeMetadata/v1/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://[fe80::1]/link-local",
		"http://[fe80::1%25eth0]/hook",
		"http://[fe80::1%25lo0]:8080/hook",
		"http://[::1%25eth0]/hook",
		"http://[::ffff:169.254.169.254%25eth0]/hook",
		"http://0.0.0.0:8080/hook",
		"http://[::]/hook",
		"http://224.0.0.1/multicast",
	}
	for _, raw := range alwaysBlocked {
		if _, err := ValidateURL(raw, homelabPolicy); err == nil {
			t.Fatalf("expected homelab SSRF policy to reject %q", raw)
		}
		if _, err := ValidateURL(raw, strictPolicy); err == nil {
			t.Fatalf("expected strict SSRF policy to reject %q", raw)
		}
	}

	// P0-3: ValidateIP AND dialer MUST explicitly reject zone-scoped IPv6 addresses regardless of AllowPrivateNetworks.
	for _, zoned := range []string{"fe80::1%eth0", "fe80::1%lo0", "::1%eth0", "2001:db8::1%eth0"} {
		addr := netip.MustParseAddr(zoned)
		if err := ValidateIP(addr, homelabPolicy); !errors.Is(err, ErrBlockedURL) {
			t.Fatalf("expected ValidateIP(homelab) to block zoned IPv6 %q, got %v", zoned, err)
		}
		if err := ValidateIP(addr, strictPolicy); !errors.Is(err, ErrBlockedURL) {
			t.Fatalf("expected ValidateIP(strict) to block zoned IPv6 %q, got %v", zoned, err)
		}
	}
	safeClient := NewSafeHTTPClient(2*time.Second, homelabPolicy)
	for _, zonedURL := range []string{"http://[fe80::1%25eth0]/hook", "http://[::1%25lo0]:8080/hook"} {
		req, err := http.NewRequest(http.MethodPost, zonedURL, strings.NewReader("{}"))
		if err != nil {
			continue
		}
		resp, derr := safeClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if derr == nil || !errors.Is(derr, ErrBlockedURL) {
			t.Fatalf("expected safe HTTP client dialer to reject zoned IPv6 URL %q with ErrBlockedURL, got %v", zonedURL, derr)
		}
	}

	// Homelab private/loopback targets allowed when AllowPrivateNetworks=true, blocked when false.
	homelabAllowed := []string{
		"http://127.0.0.1:18420/hook",
		"http://10.0.0.2:8080/agent-hook",
		"http://10.0.0.3:9000/webhook",
		"http://192.168.1.50/hook",
		"http://[::1]:8080/hook",
	}
	for _, raw := range homelabAllowed {
		if _, err := ValidateURL(raw, homelabPolicy); err != nil {
			t.Fatalf("expected homelab policy to allow %q, got %v", raw, err)
		}
		if _, err := ValidateURL(raw, strictPolicy); err == nil {
			t.Fatalf("expected strict policy to reject private target %q", raw)
		}
	}

	// Verify HTTP redirect is NEVER followed by the safe HTTP client.
	redirectHits := int32(0)
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&redirectHits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer redirector.Close()

	store, _, cipher, _, clk := setupWebhookTestEnv(t)
	ctx := context.Background()
	encSec, _ := cipher.EncryptString("whsec_redirect_test")
	sub := &db.WebhookSubscription{
		Name:            "redirect-sub",
		URL:             redirector.URL,
		EncryptedSecret: encSec,
		Enabled:         true,
		EventsJSON:      `["mail.received"]`,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatalf("CreateWebhookSubscription: %v", err)
	}

	w := NewWorker(store, cipher, Config{Clock: clk.Now, AllowPrivateNetworks: boolPtr(true)})
	del, err := w.SendTestEvent(ctx, sub.ID)
	if err != nil {
		t.Fatalf("SendTestEvent: %v", err)
	}
	if atomic.LoadInt32(&redirectHits) != 0 {
		t.Fatalf("redirect target MUST NOT be requested, got %d hits", redirectHits)
	}
	if del.Status != db.DeliveryStatusDeadLetter || del.LastStatusCode != http.StatusFound || !strings.Contains(del.LastError, "redirect") {
		t.Fatalf("expected dead_letter 302 redirect rejection, got %+v", del)
	}
}

func TestWebhookDeliveryHMACSignatureWorkRedactionAndFilters(t *testing.T) {
	store, _, cipher, eng, clk := setupWebhookTestEnv(t)
	ctx := context.Background()

	type receivedReq struct {
		Path      string
		EventID   string
		EventType string
		Timestamp string
		Signature string
		Body      []byte
	}
	var mu sync.Mutex
	var captured []receivedReq

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, receivedReq{
			Path:      r.URL.Path,
			EventID:   r.Header.Get(HeaderEventID),
			EventType: r.Header.Get(HeaderEventType),
			Timestamp: r.Header.Get(HeaderTimestamp),
			Signature: r.Header.Get(HeaderSignature256),
			Body:      body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"received":true}`))
	}))
	defer receiver.Close()

	personalAcc := &db.Account{
		Name:        "QQMail",
		Email:       "me@foxmail.test",
		Sensitivity: db.SensitivityPersonal,
	}
	workAcc := &db.Account{
		Name:        "WorkMail",
		Email:       "worker@workmail.test",
		Sensitivity: db.SensitivityWork,
	}
	if err := db.CreateAccount(ctx, store.DB(), personalAcc); err != nil {
		t.Fatalf("CreateAccount personal: %v", err)
	}
	if err := db.CreateAccount(ctx, store.DB(), workAcc); err != nil {
		t.Fatalf("CreateAccount work: %v", err)
	}

	secretPersonal := "whsec_personal_hmac_secret_12345"
	encPersonal, _ := cipher.EncryptString(secretPersonal)
	secretWork := "whsec_work_hmac_secret_67890"
	encWork, _ := cipher.EncryptString(secretWork)

	// Sub 1: personal default (include_work_accounts=false, keyword_filter="invoice")
	subPersonal := &db.WebhookSubscription{
		Name:                "Personal Invoice Watcher",
		URL:                 receiver.URL + "/personal",
		EncryptedSecret:     encPersonal,
		Enabled:             true,
		EventsJSON:          `["mail.received"]`,
		KeywordFilter:       "invoice, 账单",
		BodyMode:            db.WebhookBodyModeFull,
		IncludeWorkAccounts: false,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subPersonal); err != nil {
		t.Fatalf("create subPersonal: %v", err)
	}

	// Sub 2: includes work accounts, default work_body_mode=metadata_only!
	subWorkMeta := &db.WebhookSubscription{
		Name:                "Work Metadata Watcher",
		URL:                 receiver.URL + "/work-meta",
		EncryptedSecret:     encWork,
		Enabled:             true,
		EventsJSON:          `["mail.received","mail.collected"]`,
		AccountExcludeJSON:  `["` + personalAcc.ID + `"]`,
		BodyMode:            db.WebhookBodyModeFull,
		IncludeWorkAccounts: true,
		WorkBodyMode:        db.WebhookBodyModeMetadataOnly,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subWorkMeta); err != nil {
		t.Fatalf("create subWorkMeta: %v", err)
	}

	// Sub 3: folder_filter=["Collect"] only
	subFolder := &db.WebhookSubscription{
		Name:                "Collect Only Watcher",
		URL:                 receiver.URL + "/collect",
		EncryptedSecret:     encPersonal,
		Enabled:             true,
		EventsJSON:          `["mail.collected"]`,
		FolderFilterJSON:    `["Collect"]`,
		BodyMode:            db.WebhookBodyModeSnippet200,
		IncludeWorkAccounts: false,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subFolder); err != nil {
		t.Fatalf("create subFolder: %v", err)
	}

	// Ingest 1: personal mail NOT matching keyword -> should NOT trigger subPersonal (or subWorkMeta because excluded).
	if _, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: personalAcc.ID,
		Raw:       strings.NewReader("Subject: Weekend Hiking\r\nFrom: friend@example.test\r\n\r\nLet us go hiking.\r\n"),
	}); err != nil {
		t.Fatalf("ingest non-matching personal: %v", err)
	}

	// Ingest 2: personal invoice mail -> matches subPersonal ONLY.
	invRes, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: personalAcc.ID,
		Raw:       strings.NewReader("Subject: Cloud Invoice #42\r\nFrom: billing@cloud.test\r\n\r\nFull invoice body text.\r\n"),
	})
	if err != nil {
		t.Fatalf("ingest invoice personal: %v", err)
	}

	// Ingest 3: WorkMail work mail -> MUST NOT match subPersonal (include_work_accounts=false);
	// matches subWorkMeta, and MUST redact body to metadata_only!
	if _, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: workAcc.ID,
		Raw:       strings.NewReader("Subject: Confidential Invoice Q4\r\nFrom: vp@workmail.test\r\n\r\nTop secret internal numbers.\r\n"),
	}); err != nil {
		t.Fatalf("ingest work mail: %v", err)
	}

	// Copy personal invoice to "OtherFolder" (should NOT trigger subFolder) and to "Collect" (SHOULD trigger subFolder).
	if _, err := eng.CopyToFolder(ctx, invRes.Message.ID, "OtherFolder", ""); err != nil {
		t.Fatalf("CopyToFolder OtherFolder: %v", err)
	}
	if _, err := eng.CopyToFolder(ctx, invRes.Message.ID, "Collect", ""); err != nil {
		t.Fatalf("CopyToFolder Collect: %v", err)
	}

	worker := NewWorker(store, cipher, Config{Clock: clk.Now, AllowPrivateNetworks: boolPtr(true)})
	rep, err := worker.ProcessDue(ctx, 50)
	if err != nil {
		t.Fatalf("ProcessDue: %v", err)
	}
	if rep.Claimed != 3 || rep.Delivered != 3 {
		t.Fatalf("expected 3 deliveries (personal invoice, work meta, collect), got %+v", rep)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("expected 3 HTTP webhook POSTs, got %d", len(captured))
	}

	byPath := make(map[string]receivedReq)
	for _, c := range captured {
		byPath[c.Path] = c
	}

	// Verify personal invoice webhook + HMAC-SHA256 signature.
	pReq, ok := byPath["/personal"]
	if !ok {
		t.Fatal("missing /personal delivery")
	}
	tsInt, err := strconv.ParseInt(pReq.Timestamp, 10, 64)
	if err != nil || tsInt != clk.Now().Unix() {
		t.Fatalf("unexpected timestamp header: %q", pReq.Timestamp)
	}
	if !VerifySignature(secretPersonal, tsInt, pReq.Body, pReq.Signature) {
		t.Fatalf("HMAC-SHA256 verification failed for /personal: sig=%s", pReq.Signature)
	}
	if VerifySignature("wrong-secret", tsInt, pReq.Body, pReq.Signature) {
		t.Fatal("wrong secret unexpectedly verified")
	}
	var pBody struct {
		EventID string `json:"event_id"`
		Message struct {
			Subject  string `json:"subject"`
			TextBody string `json:"text_body"`
			BodyMode string `json:"body_mode"`
		} `json:"message"`
	}
	if err := json.Unmarshal(pReq.Body, &pBody); err != nil {
		t.Fatalf("unmarshal /personal: %v", err)
	}
	if pBody.EventID != pReq.EventID || !strings.Contains(pBody.Message.TextBody, "Full invoice body text") || pBody.Message.BodyMode != db.WebhookBodyModeFull {
		t.Fatalf("unexpected /personal payload: %+v", pBody)
	}

	// Verify work account webhook was redacted to metadata_only (ZERO body/snippet leak!).
	wReq, ok := byPath["/work-meta"]
	if !ok {
		t.Fatal("missing /work-meta delivery")
	}
	wTS, _ := strconv.ParseInt(wReq.Timestamp, 10, 64)
	if !VerifySignature(secretWork, wTS, wReq.Body, wReq.Signature) {
		t.Fatalf("HMAC-SHA256 verification failed for /work-meta")
	}
	if strings.Contains(string(wReq.Body), "Top secret internal numbers") {
		t.Fatalf("WORK EMAIL BODY LEAKED IN WEBHOOK PAYLOAD: %s", string(wReq.Body))
	}
	var wBody struct {
		Account struct {
			Name        string `json:"name"`
			Sensitivity string `json:"sensitivity"`
		} `json:"account"`
		Message struct {
			Subject  string `json:"subject"`
			Snippet  string `json:"snippet"`
			TextBody string `json:"text_body"`
			BodyMode string `json:"body_mode"`
		} `json:"message"`
	}
	_ = json.Unmarshal(wReq.Body, &wBody)
	if wBody.Account.Name != "WorkMail" || wBody.Account.Sensitivity != "work" ||
		wBody.Message.Subject != "Confidential Invoice Q4" ||
		wBody.Message.BodyMode != db.WebhookBodyModeMetadataOnly ||
		wBody.Message.Snippet != "" || wBody.Message.TextBody != "" {
		t.Fatalf("unexpected work metadata_only payload: %+v", wBody)
	}

	// Verify /collect delivery only triggered for Collect folder.
	cReq, ok := byPath["/collect"]
	if !ok || cReq.EventType != archive.EventMailCollected {
		t.Fatalf("expected /collect mail.collected delivery, got %+v", cReq)
	}
}

func TestWebhookExponentialBackoffDeadLetterAndReplay(t *testing.T) {
	store, _, cipher, eng, clk := setupWebhookTestEnv(t)
	ctx := context.Background()

	var failMode atomic.Bool
	failMode.Store(true)
	var mu sync.Mutex
	var seenEventIDs []string

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenEventIDs = append(seenEventIDs, r.Header.Get(HeaderEventID))
		mu.Unlock()
		if failMode.Load() {
			w.WriteHeader(http.StatusBadGateway)
			// Return >1KB response to verify truncation.
			_, _ = w.Write([]byte("upstream error: " + strings.Repeat("X", 2048)))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer receiver.Close()

	acc := &db.Account{Name: "Google", Email: "me@gmail.test", Sensitivity: db.SensitivityPersonal}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	encSec, _ := cipher.EncryptString("whsec_retry_test")
	sub := &db.WebhookSubscription{
		Name:            "Flaky Receiver",
		URL:             receiver.URL,
		EncryptedSecret: encSec,
		Enabled:         true,
		EventsJSON:      `["mail.received"]`,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatalf("CreateWebhookSubscription: %v", err)
	}

	if _, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: acc.ID,
		Raw:       strings.NewReader("Subject: Retry Me\r\nFrom: sender@example.test\r\n\r\nBody.\r\n"),
	}); err != nil {
		t.Fatalf("IngestLocal: %v", err)
	}

	worker := NewWorker(store, cipher, Config{Clock: clk.Now, AllowPrivateNetworks: boolPtr(true)})
	deliveries, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{EventType: archive.EventMailReceived, Limit: 200})
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("expected 1 queued delivery, got %d err=%v", len(deliveries), err)
	}
	delID := deliveries[0].ID
	origEventID := deliveries[0].EventID

	// Walk through initial attempt + all 6 exponential backoff retries: 5s, 30s, 2m, 10m, 1h, 3h.
	expectedDelays := DefaultRetryBackoffs
	for i, wantDelay := range expectedDelays {
		rep, err := worker.ProcessDue(ctx, 10)
		if err != nil {
			t.Fatalf("attempt %d ProcessDue: %v", i+1, err)
		}
		if rep.Claimed != 1 || rep.Retried != 1 {
			t.Fatalf("attempt %d expected Claimed=1 Retried=1, got %+v", i+1, rep)
		}
		cur, err := db.GetWebhookDeliveryByID(ctx, store.DB(), delID)
		if err != nil {
			t.Fatalf("GetWebhookDeliveryByID: %v", err)
		}
		if cur.Status != db.DeliveryStatusFailed || cur.Attempts != i+1 || cur.LastStatusCode != http.StatusBadGateway {
			t.Fatalf("attempt %d unexpected delivery state: %+v", i+1, cur)
		}
		if len(cur.LastResponseBody) > DefaultMaxResponseBodyBytes {
			t.Fatalf("expected truncated response body <= %d bytes, got %d", DefaultMaxResponseBodyBytes, len(cur.LastResponseBody))
		}
		wantNext := clk.Now().Add(wantDelay)
		if cur.NextRetryAt == nil || !cur.NextRetryAt.Equal(wantNext) {
			t.Fatalf("attempt %d expected next_retry_at=%v, got %v", i+1, wantNext, cur.NextRetryAt)
		}

		// Advancing 1s BEFORE backoff deadline must NOT re-claim.
		clk.Advance(wantDelay - time.Second)
		repEarly, err := worker.ProcessDue(ctx, 10)
		if err != nil || repEarly.Claimed != 0 {
			t.Fatalf("attempt %d claimed too early: %+v err=%v", i+1, repEarly, err)
		}
		clk.Advance(time.Second)
	}

	// Final attempt (after 6th backoff) transitions permanently to dead_letter!
	repFinal, err := worker.ProcessDue(ctx, 10)
	if err != nil {
		t.Fatalf("final ProcessDue: %v", err)
	}
	if repFinal.Claimed != 1 || repFinal.DeadLetter != 1 {
		t.Fatalf("expected DeadLetter=1 on final attempt, got %+v", repFinal)
	}
	dead, _ := db.GetWebhookDeliveryByID(ctx, store.DB(), delID)
	if dead.Status != db.DeliveryStatusDeadLetter || dead.Attempts != len(expectedDelays)+1 || dead.NextRetryAt != nil {
		t.Fatalf("expected dead_letter state with attempts=%d, got %+v", len(expectedDelays)+1, dead)
	}

	// Dead-letter deliveries are NOT automatically retried.
	clk.Advance(24 * time.Hour)
	repAfterDead, _ := worker.ProcessDue(ctx, 10)
	if repAfterDead.Claimed != 0 {
		t.Fatalf("dead_letter delivery should not be auto-claimed, got %+v", repAfterDead)
	}

	// Receiver recovers -> ReplayDelivery succeeds and keeps the EXACT SAME X-MailHub-Event-Id!
	failMode.Store(false)
	replayed, err := worker.ReplayDelivery(ctx, delID)
	if err != nil {
		t.Fatalf("ReplayDelivery: %v", err)
	}
	if replayed.Status != db.DeliveryStatusDelivered || replayed.LastStatusCode != http.StatusOK || replayed.DeliveredAt == nil {
		t.Fatalf("expected delivered after replay, got %+v", replayed)
	}
	if replayed.EventID != origEventID {
		t.Fatalf("replay must preserve event_id %q, got %q", origEventID, replayed.EventID)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenEventIDs) != len(expectedDelays)+2 {
		t.Fatalf("expected %d total receiver hits, got %d", len(expectedDelays)+2, len(seenEventIDs))
	}
	for idx, evID := range seenEventIDs {
		if evID != origEventID {
			t.Fatalf("hit %d had mismatched X-MailHub-Event-Id=%q want %q", idx, evID, origEventID)
		}
	}
}

func TestWebhookWorkerBackgroundTriggerAndGracefulStop(t *testing.T) {
	store, _, cipher, _, _ := setupWebhookTestEnv(t)
	ctx := context.Background()

	deliveredCh := make(chan string, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		select {
		case deliveredCh <- r.Header.Get(HeaderEventID):
		default:
		}
	}))
	defer receiver.Close()

	acc := &db.Account{Name: "BG Personal", Email: "bg@example.test", Sensitivity: db.SensitivityPersonal}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	encSec, _ := cipher.EncryptString("whsec_bg_test")
	sub := &db.WebhookSubscription{
		Name:            "BG Sub",
		URL:             receiver.URL,
		EncryptedSecret: encSec,
		Enabled:         true,
		EventsJSON:      `["mail.received"]`,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), sub); err != nil {
		t.Fatalf("CreateWebhookSubscription: %v", err)
	}

	worker := NewWorker(store, cipher, Config{PollInterval: 5 * time.Second, AllowPrivateNetworks: boolPtr(true)})
	worker.Start(ctx)
	t.Cleanup(worker.Stop)

	del := &db.WebhookDelivery{
		SubscriptionID: sub.ID,
		EventID:        "evt_bg_1",
		EventType:      archive.EventMailReceived,
		AccountID:      acc.ID,
		PayloadJSON:    `{"event_id":"evt_bg_1","event_type":"mail.received","account":{"id":"` + acc.ID + `","sensitivity":"personal"},"message":{"id":"msg_bg_1","subject":"Ping","folders":[],"body_mode":"snippet_200"}}`,
		Status:         db.DeliveryStatusPending,
	}
	if err := db.InsertWebhookDelivery(ctx, store.DB(), del); err != nil {
		t.Fatalf("InsertWebhookDelivery: %v", err)
	}
	worker.Trigger()

	select {
	case got := <-deliveredCh:
		if got != "evt_bg_1" {
			t.Fatalf("unexpected event id: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background webhook delivery after Trigger()")
	}

	// Ensure Stop() is idempotent and returns promptly.
	worker.Stop()
	worker.Stop()
	if err := errors.New("ok"); err == nil {
		t.Fatal("unreachable")
	}
}

// TestWebhookPreSignPolicyReenforcementLegacyBacklogAndReplay verifies P0-4:
//  1. Legacy v3 work-email backlog rows containing full text_body/snippet are skipped for subscriptions
//     with include_work_accounts=false and redacted to metadata_only (with valid HMAC & preserved event_id)
//     for upgraded subscriptions with include_work_accounts=true + work_body_mode=metadata_only;
//  2. Dead-lettered full-body deliveries replayed after tightening subscription policy NEVER leak body;
//  3. Malformed / unverifiable payloads fail closed to dead_letter without making any HTTP request.
func TestWebhookPreSignPolicyReenforcementLegacyBacklogAndReplay(t *testing.T) {
	store, _, cipher, eng, clk := setupWebhookTestEnv(t)
	ctx := context.Background()

	type hit struct {
		Path    string
		EventID string
		TS      string
		Sig     string
		Body    []byte
	}
	var mu sync.Mutex
	var hits []hit
	var failTighten atomic.Bool

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, hit{
			Path:    r.URL.Path,
			EventID: r.Header.Get(HeaderEventID),
			TS:      r.Header.Get(HeaderTimestamp),
			Sig:     r.Header.Get(HeaderSignature256),
			Body:    b,
		})
		mu.Unlock()
		if r.URL.Path == "/tighten" && failTighten.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("down"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer receiver.Close()

	workAcc := &db.Account{
		Name:        "WorkMail",
		Email:       "worker@workmail.test",
		Sensitivity: db.SensitivityWork,
	}
	if err := db.CreateAccount(ctx, store.DB(), workAcc); err != nil {
		t.Fatalf("CreateAccount work: %v", err)
	}

	secretExcluded := "whsec_legacy_excl"
	encExcl, _ := cipher.EncryptString(secretExcluded)
	subWorkExcluded := &db.WebhookSubscription{
		Name:                "Upgraded v3 Exclude Work",
		URL:                 receiver.URL + "/excluded",
		EncryptedSecret:     encExcl,
		Enabled:             true,
		EventsJSON:          `["mail.received"]`,
		BodyMode:            db.WebhookBodyModeFull,
		IncludeWorkAccounts: false,
		WorkBodyMode:        db.WebhookBodyModeMetadataOnly,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subWorkExcluded); err != nil {
		t.Fatalf("create subWorkExcluded: %v", err)
	}

	secretMeta := "whsec_legacy_meta"
	encMeta, _ := cipher.EncryptString(secretMeta)
	subWorkMeta := &db.WebhookSubscription{
		Name:                "Upgraded v3 Work MetadataOnly",
		URL:                 receiver.URL + "/meta",
		EncryptedSecret:     encMeta,
		Enabled:             true,
		EventsJSON:          `["mail.received"]`,
		BodyMode:            db.WebhookBodyModeFull,
		IncludeWorkAccounts: true,
		WorkBodyMode:        db.WebhookBodyModeMetadataOnly,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subWorkMeta); err != nil {
		t.Fatalf("create subWorkMeta: %v", err)
	}

	// Simulate legacy v3 outbox backlog containing unredacted work-account email body.
	legacyFullPayload := `{"event_id":"evt_v3_legacy_1","event_type":"mail.received","occurred_at":"2026-12-08T10:00:00Z","account":{"id":"` + workAcc.ID + `","name":"WorkMail","address":"worker@workmail.test","sensitivity":"work"},"message":{"id":"msg_legacy_1","from":"boss@workmail.test","to":"worker@workmail.test","subject":"Legacy Q4 Numbers","snippet":"TOP SECRET LEGACY SNIPPET","text_body":"TOP SECRET LEGACY WORK BODY","folders":[],"body_mode":"full"}}`
	now := clk.Now()

	delExcl := &db.WebhookDelivery{
		SubscriptionID: subWorkExcluded.ID,
		EventID:        "evt_v3_legacy_excl",
		EventType:      archive.EventMailReceived,
		AccountID:      workAcc.ID,
		PayloadJSON:    strings.ReplaceAll(legacyFullPayload, "evt_v3_legacy_1", "evt_v3_legacy_excl"),
		Status:         db.DeliveryStatusPending,
		NextRetryAt:    &now,
	}
	delMeta := &db.WebhookDelivery{
		SubscriptionID: subWorkMeta.ID,
		EventID:        "evt_v3_legacy_meta",
		EventType:      archive.EventMailReceived,
		AccountID:      workAcc.ID,
		PayloadJSON:    strings.ReplaceAll(legacyFullPayload, "evt_v3_legacy_1", "evt_v3_legacy_meta"),
		Status:         db.DeliveryStatusPending,
		NextRetryAt:    &now,
	}
	// Also seed malformed & unverifiable payloads to test fail-closed behavior.
	delMalformed := &db.WebhookDelivery{
		SubscriptionID: subWorkMeta.ID,
		EventID:        "evt_v3_malformed",
		EventType:      archive.EventMailReceived,
		AccountID:      workAcc.ID,
		PayloadJSON:    `{not valid json`,
		Status:         db.DeliveryStatusPending,
		NextRetryAt:    &now,
	}
	delTopBody := &db.WebhookDelivery{
		SubscriptionID: subWorkMeta.ID,
		EventID:        "evt_v3_top_body",
		EventType:      archive.EventMailReceived,
		AccountID:      workAcc.ID,
		PayloadJSON:    `{"event_id":"evt_v3_top_body","account":{"id":"` + workAcc.ID + `"},"text_body":"SMUGGLED SECRET"}`,
		Status:         db.DeliveryStatusPending,
		NextRetryAt:    &now,
	}
	for _, d := range []*db.WebhookDelivery{delExcl, delMeta, delMalformed, delTopBody} {
		if err := db.InsertWebhookDelivery(ctx, store.DB(), d); err != nil {
			t.Fatalf("InsertWebhookDelivery %s: %v", d.EventID, err)
		}
	}

	worker := NewWorker(store, cipher, Config{Clock: clk.Now, MaxRetries: newIntPtr(0), AllowPrivateNetworks: boolPtr(true)})
	rep, err := worker.ProcessDue(ctx, 20)
	if err != nil {
		t.Fatalf("ProcessDue backlog: %v", err)
	}
	if rep.Claimed != 4 || rep.Delivered != 1 || rep.DeadLetter != 3 {
		t.Fatalf("expected Claimed=4 Delivered=1 DeadLetter=3, got %+v", rep)
	}

	// Verify delExcl was skipped (dead_letter) without hitting /excluded!
	exclAfter, _ := db.GetWebhookDeliveryByID(ctx, store.DB(), delExcl.ID)
	if exclAfter.Status != db.DeliveryStatusDeadLetter || !strings.Contains(exclAfter.LastError, "work account excluded") {
		t.Fatalf("expected delExcl skipped to dead_letter, got %+v", exclAfter)
	}
	for _, id := range []string{delMalformed.ID, delTopBody.ID} {
		got, _ := db.GetWebhookDeliveryByID(ctx, store.DB(), id)
		if got.Status != db.DeliveryStatusDeadLetter || !strings.HasPrefix(got.LastError, "blocked:") {
			t.Fatalf("expected malformed delivery %s blocked to dead_letter, got %+v", id, got)
		}
	}

	// Verify ONLY /meta received an HTTP request, HMAC verified, event_id preserved, and ZERO work body/snippet leaked!
	mu.Lock()
	if len(hits) != 1 || hits[0].Path != "/meta" {
		t.Fatalf("expected exactly 1 HTTP hit to /meta, got %d (%+v)", len(hits), hits)
	}
	metaHit := hits[0]
	mu.Unlock()
	if metaHit.EventID != "evt_v3_legacy_meta" {
		t.Fatalf("expected preserved event_id evt_v3_legacy_meta, got %q", metaHit.EventID)
	}
	tsInt, _ := strconv.ParseInt(metaHit.TS, 10, 64)
	if !VerifySignature(secretMeta, tsInt, metaHit.Body, metaHit.Sig) {
		t.Fatalf("redacted legacy webhook HMAC signature failed")
	}
	if strings.Contains(string(metaHit.Body), "TOP SECRET LEGACY") {
		t.Fatalf("LEGACY WORK EMAIL BODY LEAKED AFTER V4 UPGRADE: %s", string(metaHit.Body))
	}
	var parsedMeta struct {
		EventID string `json:"event_id"`
		Message struct {
			BodyMode string `json:"body_mode"`
			Snippet  string `json:"snippet"`
			TextBody string `json:"text_body"`
		} `json:"message"`
	}
	_ = json.Unmarshal(metaHit.Body, &parsedMeta)
	if parsedMeta.EventID != "evt_v3_legacy_meta" || parsedMeta.Message.BodyMode != db.WebhookBodyModeMetadataOnly ||
		parsedMeta.Message.Snippet != "" || parsedMeta.Message.TextBody != "" {
		t.Fatalf("unexpected redacted legacy payload: %+v", parsedMeta)
	}

	// Part 2: Subscription initially allows full work body -> fails to dead_letter -> owner tightens to metadata_only -> replay MUST NOT leak body!
	secretTighten := "whsec_tighten_secret"
	encTighten, _ := cipher.EncryptString(secretTighten)
	subTighten := &db.WebhookSubscription{
		Name:                "Tighten Before Replay",
		URL:                 receiver.URL + "/tighten",
		EncryptedSecret:     encTighten,
		Enabled:             true,
		EventsJSON:          `["mail.received"]`,
		BodyMode:            db.WebhookBodyModeFull,
		IncludeWorkAccounts: true,
		WorkBodyMode:        db.WebhookBodyModeFull,
	}
	if err := db.CreateWebhookSubscription(ctx, store.DB(), subTighten); err != nil {
		t.Fatalf("create subTighten: %v", err)
	}

	failTighten.Store(true)
	if _, err := eng.IngestLocal(ctx, archive.IngestRequest{
		AccountID: workAcc.ID,
		Raw:       strings.NewReader("Subject: Board Deck\r\nFrom: cfo@workmail.test\r\n\r\nHIGHLY CONFIDENTIAL BOARD BODY.\r\n"),
	}); err != nil {
		t.Fatalf("IngestLocal board deck: %v", err)
	}
	// ProcessDue -> subTighten fails (MaxRetries=0 -> dead_letter), subWorkMeta delivers redacted.
	if _, err := worker.ProcessDue(ctx, 20); err != nil {
		t.Fatalf("ProcessDue tighten fail: %v", err)
	}
	deadList, err := db.QueryWebhookDeliveries(ctx, store.DB(), db.WebhookDeliveryFilter{
		SubscriptionID: subTighten.ID,
		Status:         db.DeliveryStatusDeadLetter,
	})
	if err != nil || len(deadList) != 1 {
		t.Fatalf("expected 1 dead_letter delivery for subTighten, got %+v err=%v", deadList, err)
	}
	origDead := deadList[0]
	if !strings.Contains(origDead.PayloadJSON, "HIGHLY CONFIDENTIAL BOARD BODY") {
		t.Fatalf("precondition failed: expected stored outbox payload to contain original full body")
	}

	// Owner tightens subscription from full -> metadata_only, receiver recovers, then owner replays!
	subTighten.WorkBodyMode = db.WebhookBodyModeMetadataOnly
	if err := db.UpdateWebhookSubscription(ctx, store.DB(), subTighten); err != nil {
		t.Fatalf("UpdateWebhookSubscription tighten metadata_only: %v", err)
	}
	failTighten.Store(false)
	mu.Lock()
	hits = nil
	mu.Unlock()

	replayed, err := worker.ReplayDelivery(ctx, origDead.ID)
	if err != nil {
		t.Fatalf("ReplayDelivery after tighten: %v", err)
	}
	if replayed.Status != db.DeliveryStatusDelivered || replayed.EventID != origDead.EventID {
		t.Fatalf("expected delivered replay with same event_id, got %+v", replayed)
	}
	mu.Lock()
	if len(hits) != 1 || hits[0].Path != "/tighten" {
		t.Fatalf("expected 1 replay HTTP hit to /tighten, got %d", len(hits))
	}
	replayHit := hits[0]
	mu.Unlock()
	tsReplay, _ := strconv.ParseInt(replayHit.TS, 10, 64)
	if !VerifySignature(secretTighten, tsReplay, replayHit.Body, replayHit.Sig) {
		t.Fatal("replayed tightened webhook HMAC signature verification failed")
	}
	if replayHit.EventID != origDead.EventID {
		t.Fatalf("expected replayed event_id %q, got %q", origDead.EventID, replayHit.EventID)
	}
	if strings.Contains(string(replayHit.Body), "HIGHLY CONFIDENTIAL BOARD BODY") {
		t.Fatalf("REPLAY LEAKED WORK BODY AFTER POLICY TIGHTENED TO metadata_only: %s", string(replayHit.Body))
	}

	// Further tighten: owner disables include_work_accounts -> replay MUST NOT make any HTTP call!
	subTighten.IncludeWorkAccounts = false
	if err := db.UpdateWebhookSubscription(ctx, store.DB(), subTighten); err != nil {
		t.Fatalf("UpdateWebhookSubscription disable work: %v", err)
	}
	mu.Lock()
	hits = nil
	mu.Unlock()
	replayedBlocked, err := worker.ReplayDelivery(ctx, origDead.ID)
	if err != nil {
		t.Fatalf("ReplayDelivery after disabling work: %v", err)
	}
	if replayedBlocked.Status != db.DeliveryStatusDeadLetter || !strings.Contains(replayedBlocked.LastError, "work account excluded") {
		t.Fatalf("expected replay after disabling work to skip to dead_letter, got %+v", replayedBlocked)
	}
	mu.Lock()
	hitCountAfterDisable := len(hits)
	mu.Unlock()
	if hitCountAfterDisable != 0 {
		t.Fatalf("expected 0 HTTP requests after disabling include_work_accounts, got %d", hitCountAfterDisable)
	}
}

func newIntPtr(v int) *int { return &v }

func TestLegacyDeliveryBackfillsOnlyVisibleParts(t *testing.T) {
	ctx := context.Background()
	store, files, cipher, engine, _ := setupWebhookTestEnv(t)
	worker := NewWorker(store, cipher, Config{Storage: files})
	acc := &db.Account{Name: "Fixture", Email: "owner@example.invalid"}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	res, err := engine.IngestLocal(ctx, archive.IngestRequest{AccountID: acc.ID, Raw: strings.NewReader("Content-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=a.bin\r\n\r\nfixture\r\n--x--\r\n")})
	if err != nil {
		t.Fatal(err)
	}
	parts, err := db.ListAttachmentsByMessage(ctx, store.DB(), res.Message.ID)
	if err != nil || len(parts) != 1 {
		t.Fatal("missing fixture")
	}
	if _, err := store.DB().ExecContext(ctx, `UPDATE attachments SET content_sha256=''`); err != nil {
		t.Fatal(err)
	}
	d := &db.WebhookDelivery{MessageID: res.Message.ID, AccountID: acc.ID, EventType: archive.EventMailReceived, PayloadJSON: `{"message":{"id":"` + res.Message.ID + `","attachments":[{"id":"` + parts[0].ID + `"}]}}`}
	sub := &db.WebhookSubscription{Enabled: true, EventsJSON: `["mail.received"]`, BodyMode: db.WebhookBodyModeMetadataOnly}
	raw, reason, err := worker.prepareDeliveryPayload(ctx, sub, d)
	if err != nil || reason != "" || strings.Contains(string(raw), "attachments") {
		t.Fatal("redaction lost")
	}
	sub.BodyMode = db.WebhookBodyModeFull
	raw, reason, err = worker.prepareDeliveryPayload(ctx, sub, d)
	if err != nil || reason != "" || !strings.Contains(string(raw), `"sha256":"`+parts[0].ContentSHA256+`"`) {
		t.Fatalf("legacy repair failed: %s %v", reason, err)
	}
}
