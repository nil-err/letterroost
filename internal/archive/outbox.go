package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/storage"
)

const (
	EventMailReceived     = "mail.received"
	EventMailArchived     = "mail.archived"
	EventMailCollected    = "mail.collected"
	EventMailSent         = "mail.sent"
	EventAccountAuthError = "account.auth_error"

	// WebhookSchemaVersion is the current backward-compatible Webhook Envelope version (v2).
	WebhookSchemaVersion = 2

	// DefaultAuthErrorAlertCooldown suppresses repeat account.auth_error Outbox alerts
	// while an account remains continuously in auth_error.
	DefaultAuthErrorAlertCooldown = 24 * time.Hour
)

// RecordAccountAuthErrorTx marks accountID as auth_error with reason inside q and enqueues an
// account.auth_error Outbox alert only when transitioning from a non-auth_error status or when
// at least cooldown has elapsed since the last account.auth_error alert for this account.
func RecordAccountAuthErrorTx(
	ctx context.Context,
	q db.DBTX,
	accountID string,
	reason string,
	now time.Time,
	cooldown time.Duration,
) (bool, error) {
	acc, err := db.GetAccountByID(ctx, q, accountID)
	if err != nil {
		return false, err
	}
	wasAuthError := strings.EqualFold(strings.TrimSpace(acc.SyncStatus), "auth_error")
	if err := db.UpdateAccountStatus(ctx, q, acc.ID, "auth_error", reason); err != nil {
		return false, err
	}

	shouldAlert := !wasAuthError
	if wasAuthError {
		if cooldown <= 0 {
			cooldown = DefaultAuthErrorAlertCooldown
		}
		lastAlertAt, err := db.LastAccountWebhookDeliveryTime(ctx, q, EventAccountAuthError, acc.ID)
		if err != nil {
			return false, err
		}
		if lastAlertAt == nil || !now.UTC().Before(lastAlertAt.Add(cooldown)) {
			shouldAlert = true
		}
	}
	if !shouldAlert {
		return false, nil
	}
	if err := EnqueueAccountAuthErrorTx(ctx, q, acc, reason, now.UTC()); err != nil {
		return false, err
	}
	return true, nil
}

type webhookAccountEventPayload struct {
	SchemaVersion int                   `json:"schema_version"`
	EventID       string                `json:"event_id"`
	EventType     string                `json:"event_type"`
	OccurredAt    string                `json:"occurred_at"`
	Account       webhookAccountPayload `json:"account"`
	Error         string                `json:"error"`
}

// EnqueueAccountAuthErrorTx fans out an account.auth_error Outbox event into webhook_deliveries
// inside the active DB transaction. Error strings must already be sanitized (no secrets/tokens).
func EnqueueAccountAuthErrorTx(
	ctx context.Context,
	q db.DBTX,
	account *db.Account,
	reason string,
	now time.Time,
) error {
	subs, err := db.ListEnabledWebhookSubscriptions(ctx, q)
	if err != nil {
		return fmt.Errorf("list enabled webhook subscriptions: %w", err)
	}
	if len(subs) == 0 {
		return nil
	}

	for _, sub := range subs {
		if !SubscriptionMatchesEvent(sub, EventAccountAuthError) {
			continue
		}
		matched, _ := SubscriptionMatchesAccount(sub, account)
		if !matched {
			continue
		}

		eventID := "evt_" + uuid.NewString()
		payload := webhookAccountEventPayload{
			SchemaVersion: WebhookSchemaVersion,
			EventID:       eventID,
			EventType:     EventAccountAuthError,
			OccurredAt:    now.UTC().Format(time.RFC3339),
			Account: webhookAccountPayload{
				ID:          account.ID,
				Name:        account.Name,
				Address:     account.Email,
				Sensitivity: account.Sensitivity,
			},
			Error: TruncateRunes(strings.TrimSpace(reason), 500),
		}
		rawJSON, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal account.auth_error payload: %w", err)
		}

		retryAt := now.UTC()
		delivery := &db.WebhookDelivery{
			SubscriptionID: sub.ID,
			EventID:        eventID,
			EventType:      EventAccountAuthError,
			AccountID:      account.ID,
			PayloadJSON:    string(rawJSON),
			Status:         db.DeliveryStatusPending,
			NextRetryAt:    &retryAt,
			CreatedAt:      now.UTC(),
			UpdatedAt:      now.UTC(),
		}
		if err := db.InsertWebhookDelivery(ctx, q, delivery); err != nil {
			return fmt.Errorf("enqueue account.auth_error delivery: %w", err)
		}
	}
	return nil
}

type webhookEventPayload struct {
	SchemaVersion int                   `json:"schema_version"`
	EventID       string                `json:"event_id"`
	EventType     string                `json:"event_type"`
	OccurredAt    string                `json:"occurred_at"`
	Replay        bool                  `json:"replay,omitempty"`
	Account       webhookAccountPayload `json:"account"`
	Message       WebhookMessagePayload `json:"message"`
}

type webhookAccountPayload struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Address     string `json:"address"`
	Sensitivity string `json:"sensitivity"`
}

type webhookAttachmentPayload struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
}

type WebhookMessagePayload struct {
	SchemaVersion     int                        `json:"schema_version"`
	ID                string                     `json:"id"`
	MessageID         string                     `json:"message_id,omitempty"`
	ThreadID          string                     `json:"thread_id,omitempty"`
	DeliveredTo       string                     `json:"delivered_to,omitempty"`
	From              string                     `json:"from"`
	To                string                     `json:"to"`
	Subject           string                     `json:"subject"`
	Date              string                     `json:"date"`
	Snippet           string                     `json:"snippet,omitempty"`
	TextBody          string                     `json:"text_body,omitempty"`
	TextBodyTruncated bool                       `json:"text_body_truncated,omitempty"`
	ArchivePath       string                     `json:"archive_path"`
	Folders           []string                   `json:"folders"`
	State             string                     `json:"state"`
	BodyMode          string                     `json:"body_mode"`
	HasAttachments    bool                       `json:"has_attachments"`
	AttachmentCount   int                        `json:"attachment_count"`
	Attachments       []webhookAttachmentPayload `json:"attachments,omitempty"`
}

func buildWebhookAttachmentPayloads(atts []*db.Attachment) []webhookAttachmentPayload {
	if len(atts) == 0 {
		return nil
	}
	out := make([]webhookAttachmentPayload, 0, len(atts))
	for _, a := range atts {
		if a == nil {
			continue
		}
		out = append(out, webhookAttachmentPayload{
			ID:          a.ID,
			Filename:    a.Filename,
			ContentType: a.ContentType,
			Size:        a.Size,
			SHA256:      a.ContentSHA256,
		})
	}
	return out
}

// BackfillWebhookDigests streams legacy MIME parts from the immutable archive.
// The v11 migration intentionally left old digests empty.
func BackfillWebhookDigests(ctx context.Context, q db.DBTX, files *storage.Manager, msg *db.Message, atts []*db.Attachment) error {
	for _, a := range atts {
		if a == nil || a.ContentSHA256 != "" {
			continue
		}
		f, err := files.OpenArchive(msg.ArchiveRelPath)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = mimeparse.ExtractPart(f, a.PartID, h)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("hash archived attachment: %w", err)
		}
		digest := hex.EncodeToString(h.Sum(nil))
		if err := db.UpdateAttachmentSHA256(ctx, q, a.ID, digest); err != nil {
			return err
		}
		a.ContentSHA256 = digest
	}
	return nil
}

func (e *Engine) marshalWebhookEvent(ctx context.Context, q db.DBTX, eventID, eventType string, replay bool,
	account *db.Account, msg *db.Message, folders []string, atts []*db.Attachment, mode string, now time.Time) ([]byte, error) {
	if mode != db.WebhookBodyModeMetadataOnly {
		if err := BackfillWebhookDigests(ctx, q, e.storage, msg, atts); err != nil {
			return nil, err
		}
	}
	payload := buildWebhookEventPayload(eventID, eventType, replay, account, msg, folders, atts, mode, now)
	if mode == db.WebhookBodyModeFull && msg.TextBodyDerived {
		// Derived does not imply truncated. Compare with the uncapped extraction
		// because UTF-8 boundary handling and whitespace trimming can shorten the prefix.
		key := mimeparse.ArchiveCacheKey(msg.ArchiveRelPath, msg.ContentSHA256)
		html, err := mimeparse.DefaultHTMLBodyCache().GetOrLoad(key, func() (string, error) {
			f, err := e.storage.OpenArchive(msg.ArchiveRelPath)
			if err != nil {
				return "", err
			}
			defer f.Close()
			return mimeparse.ParseHTMLBody(f), nil
		})
		payload.Message.TextBodyTruncated = err != nil || len(mimeparse.HTMLToPlainText(html)) > len(msg.TextBody)
	}
	raw, err := json.Marshal(payload)
	// Account for JSON escaping and the entire envelope. An empty text_body
	// also makes older consumers fetch the original when the event is too large.
	if len(raw) > 2<<20 && payload.Message.TextBody != "" {
		payload.Message.TextBody = ""
		payload.Message.TextBodyTruncated = true
		return json.Marshal(payload)
	}
	return raw, err
}

func buildWebhookEventPayload(
	eventID, eventType string,
	replay bool,
	account *db.Account,
	msg *db.Message,
	folders []string,
	atts []*db.Attachment,
	effectiveBodyMode string,
	now time.Time,
) webhookEventPayload {
	if folders == nil {
		folders = []string{}
	}
	payload := webhookEventPayload{
		SchemaVersion: WebhookSchemaVersion,
		EventID:       eventID,
		EventType:     eventType,
		OccurredAt:    now.UTC().Format(time.RFC3339),
		Replay:        replay,
		Account: webhookAccountPayload{
			ID:          account.ID,
			Name:        account.Name,
			Address:     account.Email,
			Sensitivity: account.Sensitivity,
		},
		Message: WebhookMessagePayload{
			SchemaVersion:   WebhookSchemaVersion,
			ID:              msg.ID,
			MessageID:       msg.MessageIDHeader,
			ThreadID:        msg.ThreadID,
			DeliveredTo:     msg.DeliveredTo,
			From:            msg.FromText,
			To:              msg.ToText,
			Subject:         msg.Subject,
			Date:            msg.DateUTC.UTC().Format(time.RFC3339),
			ArchivePath:     msg.ArchiveRelPath,
			Folders:         folders,
			State:           msg.State,
			BodyMode:        effectiveBodyMode,
			HasAttachments:  len(atts) > 0,
			AttachmentCount: len(atts),
		},
	}

	// Work-account / metadata_only guardrail: NEVER leak attachment filenames when effectiveBodyMode is metadata_only.
	includeAttachmentDetails := effectiveBodyMode != db.WebhookBodyModeMetadataOnly &&
		!(account.Sensitivity == db.SensitivityWork && effectiveBodyMode == db.WebhookBodyModeMetadataOnly)
	if includeAttachmentDetails && len(atts) > 0 {
		payload.Message.Attachments = buildWebhookAttachmentPayloads(atts)
	}

	switch effectiveBodyMode {
	case db.WebhookBodyModeFull:
		payload.Message.Snippet = msg.Snippet
		payload.Message.TextBody = msg.TextBody
	case db.WebhookBodyModeSnippet200:
		payload.Message.Snippet = TruncateRunes(msg.Snippet, 200)
	case db.WebhookBodyModeMetadataOnly:
		// Intentionally omit Snippet, TextBody, and Attachments for work/redacted subscriptions.
	default:
		payload.Message.Snippet = TruncateRunes(msg.Snippet, 200)
	}
	return payload
}

// DeterministicReplayEventID derives a stable idempotency event_id for historical replays so
// repeated replay invocations never enqueue duplicate deliveries for the same (subscription, event, message).
func DeterministicReplayEventID(subscriptionID, eventType, messageID string) string {
	sum := sha256.Sum256([]byte("replay:v2|" + strings.TrimSpace(subscriptionID) + "|" + strings.TrimSpace(eventType) + "|" + strings.TrimSpace(messageID)))
	return "evt_rpl_" + hex.EncodeToString(sum[:16])
}

// EnqueueReplayWebhookEventTx evaluates sub's full policy against (account, msg, folders) and enqueues a
// single Envelope v2 delivery with replay=true and deterministic event_id if not already present.
func (e *Engine) EnqueueReplayWebhookEventTx(
	ctx context.Context,
	q db.DBTX,
	sub *db.WebhookSubscription,
	eventType string,
	account *db.Account,
	msg *db.Message,
	folders []string,
	atts []*db.Attachment,
	now time.Time,
) (bool, error) {
	if sub == nil || !sub.Enabled || account == nil || msg == nil {
		return false, nil
	}
	if !SubscriptionMatchesEvent(sub, eventType) {
		return false, nil
	}
	matched, explicitAccountMatch := SubscriptionMatchesAccount(sub, account)
	if !matched {
		return false, nil
	}
	effectiveBodyMode, allowed := EffectiveWebhookBodyMode(sub, account, explicitAccountMatch)
	if !allowed {
		return false, nil
	}
	if !SubscriptionMatchesFolders(sub, folders) {
		return false, nil
	}
	if !SubscriptionMatchesKeywordFields(sub, msg.Subject, msg.FromText, msg.ToText) {
		return false, nil
	}

	eventID := DeterministicReplayEventID(sub.ID, eventType, msg.ID)
	exists, err := db.WebhookDeliveryExistsByEventID(ctx, q, sub.ID, eventID)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}

	rawJSON, err := e.marshalWebhookEvent(ctx, q, eventID, eventType, true, account, msg, folders, atts, effectiveBodyMode, now)
	if err != nil {
		return false, fmt.Errorf("marshal replay webhook payload: %w", err)
	}
	retryAt := now.UTC()
	delivery := &db.WebhookDelivery{
		SubscriptionID: sub.ID,
		EventID:        eventID,
		EventType:      eventType,
		MessageID:      msg.ID,
		AccountID:      account.ID,
		PayloadJSON:    string(rawJSON),
		Status:         db.DeliveryStatusPending,
		NextRetryAt:    &retryAt,
		CreatedAt:      now.UTC(),
		UpdatedAt:      now.UTC(),
	}
	if err := db.InsertWebhookDelivery(ctx, q, delivery); err != nil {
		return false, fmt.Errorf("enqueue replay webhook delivery: %w", err)
	}
	return true, nil
}

// enqueueWebhookEventsTx fans out a domain event into webhook_deliveries inside the active DB transaction.
// Work accounts (sensitivity=work) are skipped by default unless explicitly opted in on the subscription.
func (e *Engine) enqueueWebhookEventsTx(
	ctx context.Context,
	q db.DBTX,
	eventType string,
	account *db.Account,
	msg *db.Message,
	folders []string,
	now time.Time,
) error {
	subs, err := db.ListEnabledWebhookSubscriptions(ctx, q)
	if err != nil {
		return fmt.Errorf("list enabled webhook subscriptions: %w", err)
	}
	if len(subs) == 0 {
		return nil
	}

	if folders == nil {
		folders = []string{}
	}
	atts, err := db.ListAttachmentsByMessage(ctx, q, msg.ID)
	if err != nil {
		return fmt.Errorf("list attachments for webhook payload: %w", err)
	}

	for _, sub := range subs {
		if !SubscriptionMatchesEvent(sub, eventType) {
			continue
		}
		matched, explicitAccountMatch := SubscriptionMatchesAccount(sub, account)
		if !matched {
			continue
		}

		// Work-account safety gate:
		//  - sensitivity=work accounts are excluded by default unless explicitly opted in (include_work_accounts=true)
		//    or explicitly named in account_filter (in which case forced to metadata_only when include_work_accounts=false).
		//  - Even when include_work_accounts=true, work_body_mode defaults to metadata_only so work email bodies
		//    and attachment filenames are never leaked unless the owner explicitly overrides work_body_mode.
		effectiveBodyMode, allowed := EffectiveWebhookBodyMode(sub, account, explicitAccountMatch)
		if !allowed {
			continue
		}

		if !SubscriptionMatchesFolders(sub, folders) {
			continue
		}
		if !SubscriptionMatchesKeywordFields(sub, msg.Subject, msg.FromText, msg.ToText) {
			continue
		}

		eventID := "evt_" + uuid.NewString()
		rawJSON, err := e.marshalWebhookEvent(ctx, q, eventID, eventType, false, account, msg, folders, atts, effectiveBodyMode, now)
		if err != nil {
			return fmt.Errorf("marshal webhook payload: %w", err)
		}

		retryAt := now.UTC()
		delivery := &db.WebhookDelivery{
			SubscriptionID: sub.ID,
			EventID:        eventID,
			EventType:      eventType,
			MessageID:      msg.ID,
			AccountID:      account.ID,
			PayloadJSON:    string(rawJSON),
			Status:         db.DeliveryStatusPending,
			NextRetryAt:    &retryAt,
			CreatedAt:      now.UTC(),
			UpdatedAt:      now.UTC(),
		}
		if err := db.InsertWebhookDelivery(ctx, q, delivery); err != nil {
			return fmt.Errorf("enqueue webhook delivery: %w", err)
		}
	}
	return nil
}

// SubscriptionMatchesEvent checks whether sub subscribes to eventType (or "*").
func SubscriptionMatchesEvent(sub *db.WebhookSubscription, eventType string) bool {
	if sub == nil {
		return false
	}
	var events []string
	if err := json.Unmarshal([]byte(sub.EventsJSON), &events); err != nil {
		return false
	}
	for _, ev := range events {
		if ev == "*" || ev == eventType {
			return true
		}
	}
	return false
}

// SubscriptionMatchesAccount evaluates account_exclude_json, account_filter_json, and work-account default exclusion.
func SubscriptionMatchesAccount(sub *db.WebhookSubscription, account *db.Account) (matched bool, explicit bool) {
	if sub == nil || account == nil {
		return false, false
	}
	// Exclude list always takes precedence over allowlist.
	var excludes []string
	if strings.TrimSpace(sub.AccountExcludeJSON) != "" {
		if err := json.Unmarshal([]byte(sub.AccountExcludeJSON), &excludes); err == nil {
			for _, ex := range excludes {
				ex = strings.TrimSpace(ex)
				if ex == "" {
					continue
				}
				if ex == account.ID || strings.EqualFold(ex, account.Name) || strings.EqualFold(ex, account.Email) {
					return false, false
				}
			}
		}
	}

	var filters []string
	if err := json.Unmarshal([]byte(sub.AccountFilterJSON), &filters); err != nil {
		filters = nil
	}
	if len(filters) == 0 {
		// Empty filter matches all personal accounts, and work accounts only when IncludeWorkAccounts=true.
		if account.Sensitivity == db.SensitivityWork && !sub.IncludeWorkAccounts {
			return false, false
		}
		return true, false
	}
	for _, f := range filters {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if f == account.ID || strings.EqualFold(f, account.Name) || strings.EqualFold(f, account.Email) {
			return true, true
		}
	}
	return false, false
}

// EffectiveWebhookBodyMode resolves whether account is permitted for sub and which body redaction mode applies.
func EffectiveWebhookBodyMode(sub *db.WebhookSubscription, account *db.Account, explicitAccountMatch bool) (string, bool) {
	if sub == nil || account == nil {
		return "", false
	}
	if account.Sensitivity == db.SensitivityWork {
		if !sub.IncludeWorkAccounts {
			if !explicitAccountMatch {
				return "", false
			}
			return db.WebhookBodyModeMetadataOnly, true
		}
		mode := strings.TrimSpace(sub.WorkBodyMode)
		if mode == "" {
			mode = db.WebhookBodyModeMetadataOnly
		}
		return mode, true
	}
	mode := strings.TrimSpace(sub.BodyMode)
	if mode == "" {
		mode = db.WebhookBodyModeSnippet200
	}
	return mode, true
}

// SubscriptionHasFolderFilter reports whether sub restricts deliveries to specific collection folders.
func SubscriptionHasFolderFilter(sub *db.WebhookSubscription) bool {
	if sub == nil {
		return false
	}
	raw := strings.TrimSpace(sub.FolderFilterJSON)
	if raw == "" || raw == "[]" {
		return false
	}
	var allowed []string
	if err := json.Unmarshal([]byte(raw), &allowed); err != nil {
		return true // fail closed if malformed
	}
	for _, a := range allowed {
		if strings.TrimSpace(a) != "" {
			return true
		}
	}
	return false
}

// SubscriptionMatchesFolders checks whether any folder path in folders matches sub.FolderFilterJSON.
func SubscriptionMatchesFolders(sub *db.WebhookSubscription, folders []string) bool {
	if sub == nil {
		return false
	}
	if strings.TrimSpace(sub.FolderFilterJSON) == "" || strings.TrimSpace(sub.FolderFilterJSON) == "[]" {
		return true
	}
	var allowed []string
	if err := json.Unmarshal([]byte(sub.FolderFilterJSON), &allowed); err != nil {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	cleanAllowed := make([]string, 0, len(allowed))
	for _, a := range allowed {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if cleaned, err := db.CleanFolderPath(a); err == nil {
			cleanAllowed = append(cleanAllowed, cleaned)
		} else {
			cleanAllowed = append(cleanAllowed, a)
		}
	}
	if len(cleanAllowed) == 0 {
		return true
	}
	for _, fp := range folders {
		fpClean := strings.TrimSpace(fp)
		for _, want := range cleanAllowed {
			if fpClean == want || strings.HasPrefix(fpClean, want+"/") {
				return true
			}
		}
	}
	return false
}

// SubscriptionMatchesKeywordFields checks whether subject/fromText/toText match sub.KeywordFilter (OR semantics).
func SubscriptionMatchesKeywordFields(sub *db.WebhookSubscription, subject, fromText, toText string) bool {
	if sub == nil {
		return false
	}
	raw := strings.TrimSpace(sub.KeywordFilter)
	if raw == "" {
		return true
	}
	haystack := strings.ToLower(subject + "\n" + fromText + "\n" + toText)
	// Support comma/Chinese-comma/newline separated OR keywords.
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == '\n' || r == ';' || r == '；'
	})
	hasAny := false
	for _, p := range parts {
		kw := strings.ToLower(strings.TrimSpace(p))
		if kw == "" {
			continue
		}
		hasAny = true
		if strings.Contains(haystack, kw) {
			return true
		}
	}
	return !hasAny
}

// TruncateRunes truncates s to at most max Unicode runes.
func TruncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
