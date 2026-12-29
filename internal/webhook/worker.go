package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

const (
	DefaultRequestTimeout       = 10 * time.Second
	DefaultPollInterval         = 2 * time.Second
	DefaultClaimLease           = 2 * time.Minute
	DefaultMaxResponseBodyBytes = 1024
)

// DefaultRetryBackoffs defines the exponential retry schedule for failed deliveries (6 retries -> dead_letter).
var DefaultRetryBackoffs = []time.Duration{
	5 * time.Second,
	30 * time.Second,
	2 * time.Minute,
	10 * time.Minute,
	1 * time.Hour,
	3 * time.Hour,
}

// Config configures the background Outbox webhook delivery worker.
type Config struct {
	Storage       *storage.Manager
	PublicBaseURL string
	// SCMaxEndpointBuilder overrides the endpoint for tests.
	SCMaxEndpointBuilder func(uid string) string
	AllowPrivateNetworks *bool
	RequestTimeout       time.Duration
	PollInterval         time.Duration
	ClaimLease           time.Duration
	RetryBackoffs        []time.Duration
	MaxRetries           *int
	HTTPClient           *http.Client
	Clock                func() time.Time
	Logger               *slog.Logger
}

// BatchReport summarizes one pass of ProcessDue.
type BatchReport struct {
	Claimed    int
	Delivered  int
	Retried    int
	DeadLetter int
	StaleSkip  int
}

// Worker drains the webhook outbox with lease claims, retries, dead-letter
// transitions, replay and test dispatch for both webhook target types.
type Worker struct {
	storage              *storage.Manager
	publicBaseURL        string
	scmaxEndpointBuilder func(string) string
	store                *db.Store
	cipher               *crypto.Cipher
	policy               SSRFPolicy
	client               *http.Client
	pollEvery            time.Duration
	claimLease           time.Duration
	backoffs             []time.Duration
	maxRetries           int
	now                  func() time.Time
	logger               *slog.Logger

	triggerCh chan struct{}

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewWorker creates a Webhook Outbox delivery worker.
func NewWorker(store *db.Store, cipher *crypto.Cipher, cfg Config) *Worker {
	policy := DefaultSSRFPolicy()
	if cfg.AllowPrivateNetworks != nil {
		policy.AllowPrivateNetworks = *cfg.AllowPrivateNetworks
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	lease := cfg.ClaimLease
	if lease <= 0 {
		lease = DefaultClaimLease
	}
	backoffs := cfg.RetryBackoffs
	if len(backoffs) == 0 {
		backoffs = append([]time.Duration(nil), DefaultRetryBackoffs...)
	}
	maxRetries := len(backoffs)
	if cfg.MaxRetries != nil && *cfg.MaxRetries >= 0 {
		maxRetries = *cfg.MaxRetries
	}
	client := cfg.HTTPClient
	if client == nil {
		client = NewSafeHTTPClient(timeout, policy)
	}
	endpointBuilder := cfg.SCMaxEndpointBuilder
	if endpointBuilder == nil {
		endpointBuilder = scmaxEndpointForUID
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &Worker{
		storage:              cfg.Storage,
		publicBaseURL:        cfg.PublicBaseURL,
		scmaxEndpointBuilder: endpointBuilder,
		store:                store,
		cipher:               cipher,
		policy:               policy,
		client:               client,
		pollEvery:            poll,
		claimLease:           lease,
		backoffs:             backoffs,
		maxRetries:           maxRetries,
		now:                  clock,
		logger:               logger,
		triggerCh:            make(chan struct{}, 1),
	}
}

// SSRFPolicy returns the worker's active SSRF policy.
func (w *Worker) SSRFPolicy() SSRFPolicy {
	return w.policy
}

// ValidateSubscriptionURL validates a webhook target URL under the worker's SSRF policy.
func (w *Worker) ValidateSubscriptionURL(rawURL string) error {
	_, err := ValidateURL(rawURL, w.policy)
	return err
}

// Start launches the background Outbox delivery loop until Stop() is called or parent ctx is canceled.
func (w *Worker) Start(parentCtx context.Context) {
	w.mu.Lock()
	if w.started {
		w.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	w.cancel = cancel
	w.started = true
	w.wg.Add(1)
	w.mu.Unlock()

	go func() {
		defer w.wg.Done()
		w.runLoop(ctx)
	}()
}

// Stop gracefully stops the background Outbox delivery loop and waits for any in-flight batch to finish.
func (w *Worker) Stop() {
	w.mu.Lock()
	if !w.started {
		w.mu.Unlock()
		return
	}
	cancel := w.cancel
	w.started = false
	w.cancel = nil
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
}

// Trigger signals the background loop to check for due deliveries immediately (non-blocking).
func (w *Worker) Trigger() {
	select {
	case w.triggerCh <- struct{}{}:
	default:
	}
}

func (w *Worker) runLoop(ctx context.Context) {
	ticker := time.NewTicker(w.pollEvery)
	defer ticker.Stop()

	// Drain any pending backlog immediately on startup.
	w.drainOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.triggerCh:
			w.drainOnce(ctx)
		case <-ticker.C:
			w.drainOnce(ctx)
		}
	}
}

func (w *Worker) drainOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	for {
		rep, err := w.ProcessDue(ctx, 25)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				w.logger.Warn("webhook outbox batch failed", "error_type", fmt.Sprintf("%T", err))
			}
			return
		}
		if rep == nil || rep.Claimed < 25 || ctx.Err() != nil {
			return
		}
	}
}

// ProcessDue claims up to limit due pending/failed/expired-lease webhook deliveries and delivers them.
func (w *Worker) ProcessDue(ctx context.Context, limit int) (*BatchReport, error) {
	now := w.now().UTC()
	claimed, err := db.ClaimDueWebhookDeliveries(ctx, w.store, now, w.claimLease, limit)
	if err != nil {
		return nil, err
	}
	rep := &BatchReport{Claimed: len(claimed)}
	for _, d := range claimed {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		outcome, derr := w.deliverClaimed(ctx, d, false)
		if derr != nil {
			return rep, derr
		}
		switch outcome {
		case db.DeliveryStatusDelivered:
			rep.Delivered++
		case db.DeliveryStatusFailed:
			rep.Retried++
		case db.DeliveryStatusDeadLetter:
			rep.DeadLetter++
		default:
			rep.StaleSkip++
		}
	}
	return rep, nil
}

// ReplayDelivery resets a delivery (preserving its event_id and payload_json) and immediately executes
// one delivery attempt under a lease claim, returning the refreshed WebhookDelivery record.
func (w *Worker) ReplayDelivery(ctx context.Context, deliveryID string) (*db.WebhookDelivery, error) {
	if _, err := db.ResetWebhookDeliveryForReplay(ctx, w.store, deliveryID, w.now().UTC()); err != nil {
		return nil, err
	}
	claimed, ok, err := db.ClaimWebhookDeliveryByID(ctx, w.store, deliveryID, w.now().UTC(), w.claimLease)
	if err != nil {
		return nil, err
	}
	if ok && claimed != nil {
		if _, err := w.deliverClaimed(ctx, claimed, false); err != nil {
			return nil, err
		}
	}
	w.Trigger()
	return db.GetWebhookDeliveryByID(ctx, w.store.DB(), deliveryID)
}

type testEventPayload struct {
	EventID          string `json:"event_id"`
	EventType        string `json:"event_type"`
	OccurredAt       string `json:"occurred_at"`
	SubscriptionID   string `json:"subscription_id"`
	SubscriptionName string `json:"subscription_name"`
	Message          string `json:"message"`
}

// SendTestEvent inserts a synthetic webhook.test delivery and immediately posts it to the subscription
// to verify connectivity and HMAC-SHA256 signature verification. Test events never enter multi-hour retry loops.
func (w *Worker) SendTestEvent(ctx context.Context, subscriptionID string) (*db.WebhookDelivery, error) {
	sub, err := db.GetWebhookSubscriptionByID(ctx, w.store.DB(), subscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.TargetType != db.WebhookTargetTypeSCMax {
		if err := w.ValidateSubscriptionURL(sub.URL); err != nil {
			return nil, err
		}
	}

	now := w.now().UTC()
	eventID := "evt_test_" + uuid.NewString()
	payload := testEventPayload{
		EventID:          eventID,
		EventType:        EventWebhookTest,
		OccurredAt:       now.Format(time.RFC3339),
		SubscriptionID:   sub.ID,
		SubscriptionName: sub.Name,
		Message:          "LetterRoost webhook connectivity and HMAC-SHA256 signature test",
	}
	if sub.TargetType == db.WebhookTargetTypeSCMax {
		payload.Message = "LetterRoost SCMax connectivity test"
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal test webhook payload: %w", err)
	}

	// Insert the test event with its lease so the polling worker cannot claim it first.
	claimedUntil := now.Add(w.claimLease)
	delivery := &db.WebhookDelivery{
		SubscriptionID: sub.ID,
		EventID:        eventID,
		EventType:      EventWebhookTest,
		PayloadJSON:    string(rawJSON),
		Status:         db.DeliveryStatusDelivering,
		ClaimToken:     "whclm_" + uuid.NewString(),
		ClaimedUntil:   &claimedUntil,
		NextRetryAt:    &now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := db.InsertWebhookDelivery(ctx, w.store.DB(), delivery); err != nil {
		return nil, err
	}

	if _, err := w.deliverClaimed(ctx, delivery, true); err != nil {
		return nil, err
	}
	return db.GetWebhookDeliveryByID(ctx, w.store.DB(), delivery.ID)
}

func (w *Worker) deliverClaimed(ctx context.Context, d *db.WebhookDelivery, singleShot bool) (string, error) {
	sub, err := db.GetWebhookSubscriptionByID(ctx, w.store.DB(), d.SubscriptionID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	if !sub.Enabled && !singleShot {
		updated, merr := db.MarkWebhookDeliveryFailedOrDead(
			ctx, w.store.DB(), d.ID, d.ClaimToken,
			db.DeliveryStatusDeadLetter, 0, "subscription is disabled", "", nil, w.now().UTC(),
		)
		if merr != nil {
			return "", merr
		}
		if !updated {
			return "", nil
		}
		return db.DeliveryStatusDeadLetter, nil
	}

	singleShot = singleShot || d.EventType == EventWebhookTest
	isSCMax := sub.TargetType == db.WebhookTargetTypeSCMax
	if !isSCMax {
		if err := w.ValidateSubscriptionURL(sub.URL); err != nil {
			return w.settleFailure(ctx, d, 0, err.Error(), "", true, 0)
		}
	}

	var secret string
	if strings.TrimSpace(sub.EncryptedSecret) != "" {
		if w.cipher == nil {
			return w.settleFailure(ctx, d, 0, "webhook secret cipher not configured", "", singleShot, 0)
		}
		dec, derr := w.cipher.DecryptString(sub.EncryptedSecret)
		if derr != nil {
			return w.settleFailure(ctx, d, 0, "failed to decrypt webhook secret", "", singleShot, 0)
		}
		secret = dec
	}

	// Re-enforce latest account sensitivity & subscription redaction/filter policy BEFORE HMAC signing
	// (protects legacy v3 outbox backlogs, retried deliveries, and replays after policy tightening).
	rawBody, blockReason, perr := w.prepareDeliveryPayload(ctx, sub, d)
	if perr != nil {
		return w.settleFailure(ctx, d, 0, redactDeliveryDiagnostic(perr.Error(), secret), "", singleShot, 0)
	}
	if blockReason != "" {
		updated, merr := db.MarkWebhookDeliveryFailedOrDead(
			ctx, w.store.DB(), d.ID, d.ClaimToken,
			db.DeliveryStatusDeadLetter, 0, blockReason, "", nil, w.now().UTC(),
		)
		if merr != nil {
			return "", merr
		}
		if !updated {
			return "", nil
		}
		return db.DeliveryStatusDeadLetter, nil
	}

	targetURL := sub.URL
	if isSCMax {
		uid, err := scmaxUID(secret)
		if err != nil {
			return w.settleFailure(ctx, d, 0, err.Error(), "", true, 0)
		}
		targetURL = w.scmaxEndpointBuilder(uid)
		if err := w.ValidateSubscriptionURL(targetURL); err != nil {
			return w.settleFailure(ctx, d, 0, "invalid SCMax endpoint", "", true, 0)
		}
		rawBody, err = buildSCMaxRequest(ctx, sub, d.EventType, rawBody, w.publicBaseURL)
		if err != nil {
			return w.settleFailure(ctx, d, 0, err.Error(), "", true, 0)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
	if err != nil {
		return w.settleFailure(ctx, d, 0, fmt.Sprintf("build request: %v", err), "", singleShot, 0)
	}
	req.Header.Set("User-Agent", "MailHub-Webhook/1.0")
	client := w.client
	diagnosticKey := ""
	if isSCMax {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Authorization", "Bearer "+secret)
		diagnosticKey = secret
		// Also block redirects if the worker received a custom client.
		scmaxClient := *client
		scmaxClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &scmaxClient
	} else {
		ts := w.now().Unix()
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(HeaderEventID, d.EventID)
		req.Header.Set(HeaderEventType, d.EventType)
		req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
		req.Header.Set(HeaderSignature256, SignPayload(secret, ts, rawBody))
	}

	resp, err := client.Do(req)
	if err != nil {
		return w.settleFailure(ctx, d, 0, redactDeliveryDiagnostic(err.Error(), diagnosticKey), "", singleShot, 0)
	}
	const responseReadLimit = 64 * 1024
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, responseReadLimit+1))
	_ = resp.Body.Close()
	respSnippet := "receiver response omitted (incomplete or too large)"
	validBody := readErr == nil && len(body) <= responseReadLimit
	if validBody {
		respSnippet = redactDeliveryDiagnostic(string(body), diagnosticKey)
	}

	delivered := resp.StatusCode >= 200 && resp.StatusCode <= 299
	errMsg := fmt.Sprintf("webhook receiver returned HTTP %d", resp.StatusCode)
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		errMsg += " (redirects are blocked)"
	}
	forceDeadLetter := singleShot
	var retryAfter time.Duration
	if isSCMax {
		delivered, forceDeadLetter, errMsg, respSnippet = summarizeSCMaxResponse(resp, body, validBody, respSnippet, secret)
		forceDeadLetter = forceDeadLetter || singleShot
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), w.now().UTC())
		}
	}
	respSnippet = truncateUTF8(respSnippet, DefaultMaxResponseBodyBytes)
	if delivered {
		updated, err := db.MarkWebhookDeliveryDelivered(ctx, w.store.DB(), d.ID, d.ClaimToken, resp.StatusCode, respSnippet, w.now().UTC())
		if err != nil || !updated {
			return "", err
		}
		return db.DeliveryStatusDelivered, nil
	}
	return w.settleFailure(ctx, d, resp.StatusCode, errMsg, respSnippet, forceDeadLetter, retryAfter)
}

// prepareDeliveryPayload re-evaluates the latest account sensitivity and subscription policy
// immediately prior to HMAC signing, stripping or blocking bodies whenever the current policy
// is stricter than when the Outbox record was enqueued (e.g. v3->v4 upgrade backlogs, retries, replays).
// Always preserves the original d.EventID for consumer idempotency. Fails closed on malformed payloads.
func (w *Worker) prepareDeliveryPayload(ctx context.Context, sub *db.WebhookSubscription, d *db.WebhookDelivery) ([]byte, string, error) {
	if d.EventType == EventWebhookTest {
		return []byte(d.PayloadJSON), "", nil
	}

	var root map[string]any
	if err := json.Unmarshal([]byte(d.PayloadJSON), &root); err != nil || root == nil {
		return nil, "blocked: malformed webhook payload cannot be verified against current policy", nil
	}

	if !archive.SubscriptionMatchesEvent(sub, d.EventType) {
		return nil, "skipped: event_type excluded by current subscription policy", nil
	}

	// Reject unexpected top-level body fields that could bypass message-level redaction.
	for _, forbiddenTop := range []string{"text_body", "html_body", "body", "snippet", "raw"} {
		if _, exists := root[forbiddenTop]; exists {
			return nil, "blocked: unexpected top-level body field in webhook payload", nil
		}
	}

	var payloadAcctMap map[string]any
	var payloadAcctID string
	if rawAcct, hasAcct := root["account"]; hasAcct && rawAcct != nil {
		m, ok := rawAcct.(map[string]any)
		if !ok {
			return nil, "blocked: malformed account section in webhook payload", nil
		}
		payloadAcctMap = m
		if idStr, ok := m["id"].(string); ok {
			payloadAcctID = strings.TrimSpace(idStr)
		}
	}

	accountID := strings.TrimSpace(d.AccountID)
	if accountID != "" && payloadAcctID != "" && accountID != payloadAcctID {
		return nil, "blocked: inconsistent account_id between delivery record and payload", nil
	}
	if accountID == "" {
		accountID = payloadAcctID
	}
	if accountID == "" {
		return nil, "blocked: missing account_id; cannot verify current work-account policy", nil
	}

	account, err := db.GetAccountByID(ctx, w.store.DB(), accountID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, "blocked: account not found; cannot verify current work-account policy", nil
		}
		return nil, "", fmt.Errorf("load account for webhook policy check: %w", err)
	}

	// Refresh account sensitivity metadata from live DB record.
	if payloadAcctMap == nil {
		payloadAcctMap = map[string]any{
			"id":      account.ID,
			"name":    account.Name,
			"address": account.Email,
		}
		root["account"] = payloadAcctMap
	}
	payloadAcctMap["sensitivity"] = account.Sensitivity

	matched, explicitMatch := archive.SubscriptionMatchesAccount(sub, account)
	effectiveBodyMode, allowed := archive.EffectiveWebhookBodyMode(sub, account, explicitMatch)
	if !matched || !allowed {
		if account.Sensitivity == db.SensitivityWork {
			return nil, "skipped: work account excluded by current subscription policy", nil
		}
		return nil, "skipped: account excluded by current subscription policy", nil
	}

	if d.EventType == archive.EventAccountAuthError {
		if d.EventID != "" {
			root["event_id"] = d.EventID
		}
		out, merr := json.Marshal(root)
		if merr != nil {
			return nil, "", fmt.Errorf("marshal sanitized account.auth_error payload: %w", merr)
		}
		return out, "", nil
	}

	msgObj, ok := root["message"].(map[string]any)
	if !ok || msgObj == nil {
		return nil, "blocked: malformed webhook message payload cannot be verified against current policy", nil
	}

	// Re-evaluate folder filter against current subscription.
	if archive.SubscriptionHasFolderFilter(sub) {
		rawFolders, hasFolders := msgObj["folders"]
		if !hasFolders {
			return nil, "blocked: missing folders in webhook payload for folder_filter verification", nil
		}
		folders, valid := parseStringSliceAny(rawFolders)
		if !valid {
			return nil, "blocked: malformed folders in webhook payload for folder_filter verification", nil
		}
		if !archive.SubscriptionMatchesFolders(sub, folders) {
			return nil, "skipped: folder excluded by current subscription policy", nil
		}
	}

	// Re-evaluate keyword filter against current subscription.
	if strings.TrimSpace(sub.KeywordFilter) != "" {
		subj, ok1 := stringFieldOrEmpty(msgObj, "subject")
		from, ok2 := stringFieldOrEmpty(msgObj, "from")
		to, ok3 := stringFieldOrEmpty(msgObj, "to")
		if !ok1 || !ok2 || !ok3 {
			return nil, "blocked: malformed message metadata for keyword_filter verification", nil
		}
		if !archive.SubscriptionMatchesKeywordFields(sub, subj, from, to) {
			return nil, "skipped: keyword filter excluded by current subscription policy", nil
		}
	}

	// Re-apply body redaction strictly under current effectiveBodyMode (never leak body/snippet).
	delete(msgObj, "html_body")
	delete(msgObj, "body")
	delete(msgObj, "raw")
	if effectiveBodyMode != db.WebhookBodyModeFull {
		delete(msgObj, "text_body_truncated")
	}
	switch effectiveBodyMode {
	case db.WebhookBodyModeFull:
		msgObj["body_mode"] = db.WebhookBodyModeFull
	case db.WebhookBodyModeSnippet200:
		delete(msgObj, "text_body")
		if snip, ok := msgObj["snippet"].(string); ok && snip != "" {
			msgObj["snippet"] = archive.TruncateRunes(snip, 200)
		} else {
			delete(msgObj, "snippet")
		}
		msgObj["body_mode"] = db.WebhookBodyModeSnippet200
	case db.WebhookBodyModeMetadataOnly:
		delete(msgObj, "snippet")
		delete(msgObj, "text_body")
		delete(msgObj, "attachments")
		msgObj["body_mode"] = db.WebhookBodyModeMetadataOnly
	default:
		// Fail closed to metadata_only for any unrecognized body mode.
		delete(msgObj, "snippet")
		delete(msgObj, "text_body")
		delete(msgObj, "attachments")
		msgObj["body_mode"] = db.WebhookBodyModeMetadataOnly
	}

	// A retry can carry an old v11 payload even after the database was
	// backfilled. Only enrich attachments still present after redaction.
	items, _ := msgObj["attachments"].([]any)
	for _, item := range items {
		att, ok := item.(map[string]any)
		if !ok || w.storage == nil || d.MessageID == "" || (att["sha256"] != nil && att["sha256"] != "") {
			continue
		}
		id, _ := att["id"].(string)
		if id == "" {
			continue
		}
		msg, err := db.GetMessageByID(ctx, w.store.DB(), d.MessageID)
		if err != nil {
			return nil, "", err
		}
		if msg.AccountID != account.ID || msgObj["id"] != msg.ID {
			return nil, "blocked: inconsistent archived message identity", nil
		}
		part, err := db.GetAttachmentByID(ctx, w.store.DB(), msg.ID, id)
		if err != nil {
			return nil, "", err
		}
		if err := archive.BackfillWebhookDigests(ctx, w.store.DB(), w.storage, msg, []*db.Attachment{part}); err != nil {
			return nil, "", err
		}
		att["sha256"] = part.ContentSHA256
	}

	if d.EventID != "" {
		root["event_id"] = d.EventID
	}
	out, merr := json.Marshal(root)
	if merr != nil {
		return nil, "", fmt.Errorf("marshal sanitized webhook payload: %w", merr)
	}
	return out, "", nil
}

func parseStringSliceAny(v any) ([]string, bool) {
	if v == nil {
		return []string{}, true
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func stringFieldOrEmpty(m map[string]any, key string) (string, bool) {
	v, exists := m[key]
	if !exists || v == nil {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

func (w *Worker) settleFailure(
	ctx context.Context,
	d *db.WebhookDelivery,
	statusCode int,
	errMsg string,
	respSnippet string,
	forceDeadLetter bool,
	retryAfter time.Duration,
) (string, error) {
	now := w.now().UTC()
	newAttempts := d.Attempts + 1
	nextStatus := db.DeliveryStatusFailed
	var nextRetry *time.Time

	if forceDeadLetter || newAttempts > w.maxRetries {
		nextStatus = db.DeliveryStatusDeadLetter
	} else {
		delay := max(w.backoffForRetry(newAttempts), retryAfter)
		t := now.Add(delay)
		nextRetry = &t
	}

	updated, err := db.MarkWebhookDeliveryFailedOrDead(
		ctx, w.store.DB(), d.ID, d.ClaimToken,
		nextStatus, statusCode, truncateUTF8(redactDeliveryDiagnostic(errMsg, ""), 500), respSnippet, nextRetry, now,
	)
	if err != nil {
		return "", err
	}
	if !updated {
		return "", nil
	}
	return nextStatus, nil
}

func (w *Worker) backoffForRetry(attempt int) time.Duration {
	if len(w.backoffs) == 0 {
		return time.Minute
	}
	idx := attempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(w.backoffs) {
		idx = len(w.backoffs) - 1
	}
	return w.backoffs[idx]
}

func truncateUTF8(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return strings.ToValidUTF8(s, "?")
	}
	b := []byte(s)[:maxBytes]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return strings.ToValidUTF8(string(b), "?")
}
