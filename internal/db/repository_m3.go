package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrDeliveryInProgress is returned when attempting to replay a webhook delivery with an active lease.
var ErrDeliveryInProgress = errors.New("webhook delivery is currently in progress")

// ErrMCPSendQuotaExceeded is returned when an MCP token's hourly or daily send quota is exhausted.
var ErrMCPSendQuotaExceeded = errors.New("mcp send quota exceeded")

// MCPSendQuotaExceededError carries structured window/usage/limit details when ErrMCPSendQuotaExceeded triggers.
type MCPSendQuotaExceededError struct {
	Window string // "hour" or "day"
	Used   int
	Limit  int
}

func (e *MCPSendQuotaExceededError) Error() string {
	return fmt.Sprintf("mcp send %s quota exceeded (%d/%d)", e.Window, e.Used, e.Limit)
}

func (e *MCPSendQuotaExceededError) Unwrap() error {
	return ErrMCPSendQuotaExceeded
}

// ---------- Webhook Subscriptions CRUD (M3) ----------

func GetWebhookSubscriptionByID(ctx context.Context, q DBTX, id string) (*WebhookSubscription, error) {
	row := q.QueryRowContext(ctx, `
SELECT `+webhookSubscriptionSelectCols+`
FROM webhook_subscriptions
WHERE id = ?`, id)
	return scanWebhookSubscription(row)
}

func ListWebhookSubscriptions(ctx context.Context, q DBTX) ([]*WebhookSubscription, error) {
	rows, err := q.QueryContext(ctx, `
SELECT `+webhookSubscriptionSelectCols+`
FROM webhook_subscriptions
ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list all webhook subscriptions: %w", err)
	}
	defer rows.Close()

	var out []*WebhookSubscription
	for rows.Next() {
		sub, err := scanWebhookSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func UpdateWebhookSubscription(ctx context.Context, q DBTX, sub *WebhookSubscription) error {
	setWebhookTargetDefaults(sub)
	sub.UpdatedAt = time.Now().UTC()
	if sub.EventsJSON == "" {
		sub.EventsJSON = `["mail.received"]`
	}
	if sub.AccountFilterJSON == "" {
		sub.AccountFilterJSON = `[]`
	}
	if sub.AccountExcludeJSON == "" {
		sub.AccountExcludeJSON = `[]`
	}
	if sub.FolderFilterJSON == "" {
		sub.FolderFilterJSON = `[]`
	}
	if sub.BodyMode == "" {
		sub.BodyMode = WebhookBodyModeSnippet200
	}
	if sub.WorkBodyMode == "" {
		sub.WorkBodyMode = WebhookBodyModeMetadataOnly
	}

	res, err := q.ExecContext(ctx, `
UPDATE webhook_subscriptions
SET name = ?, url = ?, encrypted_secret = ?, enabled = ?, events_json = ?,
    account_filter_json = ?, account_exclude_json = ?, folder_filter_json = ?, keyword_filter = ?,
    body_mode = ?, include_work_accounts = ?, work_body_mode = ?, target_type = ?, scmax_tags_json = ?, updated_at = ?
WHERE id = ?`,
		sub.Name, sub.URL, sub.EncryptedSecret, boolToInt(sub.Enabled), sub.EventsJSON,
		sub.AccountFilterJSON, sub.AccountExcludeJSON, sub.FolderFilterJSON, sub.KeywordFilter,
		sub.BodyMode, boolToInt(sub.IncludeWorkAccounts), sub.WorkBodyMode, sub.TargetType, sub.SCMaxTagsJSON, FormatTime(sub.UpdatedAt),
		sub.ID,
	)
	if err != nil {
		return fmt.Errorf("update webhook subscription %q: %w", sub.ID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func DeleteWebhookSubscription(ctx context.Context, q DBTX, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM webhook_subscriptions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete webhook subscription %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- Webhook Deliveries Queries & Lease CAS (M3) ----------

func GetWebhookDeliveryByID(ctx context.Context, q DBTX, id string) (*WebhookDelivery, error) {
	row := q.QueryRowContext(ctx, `
SELECT `+webhookDeliverySelectCols+`
FROM webhook_deliveries
WHERE id = ?`, id)
	return scanWebhookDelivery(row)
}

func buildWebhookDeliveryWhere(f WebhookDeliveryFilter) (string, []any) {
	var clauses []string
	var args []any
	if s := strings.TrimSpace(f.SubscriptionID); s != "" {
		clauses = append(clauses, `subscription_id = ?`)
		args = append(args, s)
	}
	if st := strings.TrimSpace(f.Status); st != "" {
		clauses = append(clauses, `status = ?`)
		args = append(args, st)
	}
	if ev := strings.TrimSpace(f.EventType); ev != "" {
		clauses = append(clauses, `event_type = ?`)
		args = append(args, ev)
	}
	if len(clauses) == 0 {
		return "", args
	}
	return ` WHERE ` + strings.Join(clauses, " AND "), args
}

func QueryWebhookDeliveries(ctx context.Context, q DBTX, f WebhookDeliveryFilter) ([]*WebhookDelivery, error) {
	whereSQL, args := buildWebhookDeliveryWhere(f)
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	query := `SELECT ` + webhookDeliverySelectCols + ` FROM webhook_deliveries` + whereSQL +
		` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query webhook deliveries: %w", err)
	}
	defer rows.Close()

	var out []*WebhookDelivery
	for rows.Next() {
		d, err := scanWebhookDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func CountWebhookDeliveries(ctx context.Context, q DBTX, f WebhookDeliveryFilter) (int, error) {
	whereSQL, args := buildWebhookDeliveryWhere(f)
	var total int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_deliveries`+whereSQL, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count webhook deliveries: %w", err)
	}
	return total, nil
}

// LastAccountWebhookDeliveryTime returns the creation time of the most recent webhook delivery
// for (eventType, accountID), or (nil, nil) if none exists.
func LastAccountWebhookDeliveryTime(ctx context.Context, q DBTX, eventType, accountID string) (*time.Time, error) {
	var ts sql.NullString
	err := q.QueryRowContext(ctx, `
SELECT MAX(created_at)
FROM webhook_deliveries
WHERE event_type = ? AND account_id = ?`,
		eventType, accountID,
	).Scan(&ts)
	if err != nil {
		return nil, fmt.Errorf("query last webhook delivery time for %q/%q: %w", eventType, accountID, err)
	}
	return parseNullTime(ts)
}

// ClaimDueWebhookDeliveries atomically claims up to limit due pending/failed/expired-lease deliveries
// under a fresh lease token + claimed_until timestamp to prevent duplicate concurrent delivery.
func ClaimDueWebhookDeliveries(ctx context.Context, s *Store, now time.Time, lease time.Duration, limit int) ([]*WebhookDelivery, error) {
	if limit <= 0 {
		limit = 20
	}
	if lease <= 0 {
		lease = time.Minute
	}
	nowUTC := now.UTC()
	nowStr := FormatTime(nowUTC)
	claimedUntilStr := FormatTime(nowUTC.Add(lease))

	var claimed []*WebhookDelivery
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
SELECT id
FROM webhook_deliveries
WHERE (status IN (?, ?) AND (next_retry_at IS NULL OR next_retry_at <= ?))
   OR (status = ? AND (claimed_until IS NULL OR claimed_until <= ?))
ORDER BY created_at ASC, id ASC
LIMIT ?`,
			DeliveryStatusPending, DeliveryStatusFailed, nowStr,
			DeliveryStatusDelivering, nowStr,
			limit,
		)
		if err != nil {
			return fmt.Errorf("select due webhook deliveries: %w", err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, id := range ids {
			token := "whclm_" + uuid.NewString()
			res, err := tx.ExecContext(ctx, `
UPDATE webhook_deliveries
SET status = ?, claim_token = ?, claimed_until = ?, updated_at = ?
WHERE id = ?
  AND (
    (status IN (?, ?) AND (next_retry_at IS NULL OR next_retry_at <= ?))
    OR (status = ? AND (claimed_until IS NULL OR claimed_until <= ?))
  )`,
				DeliveryStatusDelivering, token, claimedUntilStr, nowStr,
				id,
				DeliveryStatusPending, DeliveryStatusFailed, nowStr,
				DeliveryStatusDelivering, nowStr,
			)
			if err != nil {
				return fmt.Errorf("claim webhook delivery %q: %w", id, err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				continue
			}
			d, err := GetWebhookDeliveryByID(ctx, tx, id)
			if err != nil {
				return err
			}
			claimed = append(claimed, d)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// ClaimWebhookDeliveryByID atomically claims one specific delivery (pending, failed, or expired lease)
// for immediate dispatch (used by SendTestEvent and ReplayDelivery).
func ClaimWebhookDeliveryByID(ctx context.Context, s *Store, id string, now time.Time, lease time.Duration) (*WebhookDelivery, bool, error) {
	if lease <= 0 {
		lease = time.Minute
	}
	nowUTC := now.UTC()
	nowStr := FormatTime(nowUTC)
	claimedUntilStr := FormatTime(nowUTC.Add(lease))
	token := "whclm_" + uuid.NewString()

	var claimed *WebhookDelivery
	var ok bool
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
UPDATE webhook_deliveries
SET status = ?, claim_token = ?, claimed_until = ?, updated_at = ?
WHERE id = ?
  AND (
    status IN (?, ?)
    OR (status = ? AND (claimed_until IS NULL OR claimed_until <= ?))
  )`,
			DeliveryStatusDelivering, token, claimedUntilStr, nowStr,
			id,
			DeliveryStatusPending, DeliveryStatusFailed,
			DeliveryStatusDelivering, nowStr,
		)
		if err != nil {
			return fmt.Errorf("claim webhook delivery by id %q: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		d, err := GetWebhookDeliveryByID(ctx, tx, id)
		if err != nil {
			return err
		}
		claimed = d
		ok = true
		return nil
	})
	return claimed, ok, err
}

// MarkWebhookDeliveryDelivered atomically finalizes a claimed delivery as delivered via CAS on claim_token.
func MarkWebhookDeliveryDelivered(ctx context.Context, q DBTX, id, claimToken string, statusCode int, responseBody string, now time.Time) (bool, error) {
	nowStr := FormatTime(now.UTC())
	res, err := q.ExecContext(ctx, `
UPDATE webhook_deliveries
SET status = ?, attempts = attempts + 1, last_status_code = ?, last_error = '',
    last_response_body = ?, claim_token = '', claimed_until = NULL,
    next_retry_at = NULL, delivered_at = ?, updated_at = ?
WHERE id = ? AND status = ? AND claim_token = ?`,
		DeliveryStatusDelivered, statusCode, responseBody, nowStr, nowStr,
		id, DeliveryStatusDelivering, claimToken,
	)
	if err != nil {
		return false, fmt.Errorf("mark webhook delivery delivered %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// MarkWebhookDeliveryFailedOrDead atomically records a failed attempt via CAS on claim_token,
// transitioning to either 'failed' (with nextRetryAt) or 'dead_letter' (with NULL next_retry_at).
func MarkWebhookDeliveryFailedOrDead(
	ctx context.Context,
	q DBTX,
	id, claimToken, nextStatus string,
	statusCode int,
	errMsg, responseBody string,
	nextRetryAt *time.Time,
	now time.Time,
) (bool, error) {
	nowStr := FormatTime(now.UTC())
	res, err := q.ExecContext(ctx, `
UPDATE webhook_deliveries
SET status = ?, attempts = attempts + 1, last_status_code = ?, last_error = ?,
    last_response_body = ?, claim_token = '', claimed_until = NULL,
    next_retry_at = ?, updated_at = ?
WHERE id = ? AND status = ? AND claim_token = ?`,
		nextStatus, statusCode, errMsg, responseBody,
		nullableTimeString(nextRetryAt), nowStr,
		id, DeliveryStatusDelivering, claimToken,
	)
	if err != nil {
		return false, fmt.Errorf("mark webhook delivery %s %q: %w", nextStatus, id, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ResetWebhookDeliveryForReplay resets a delivery to pending with attempts=0 while preserving
// its immutable event_id, event_type, and payload_json for consumer idempotency.
func ResetWebhookDeliveryForReplay(ctx context.Context, s *Store, id string, now time.Time) (*WebhookDelivery, error) {
	nowUTC := now.UTC()
	nowStr := FormatTime(nowUTC)
	var out *WebhookDelivery
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		cur, err := GetWebhookDeliveryByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if cur.Status == DeliveryStatusDelivering && cur.ClaimedUntil != nil && cur.ClaimedUntil.After(nowUTC) {
			return ErrDeliveryInProgress
		}
		res, err := tx.ExecContext(ctx, `
UPDATE webhook_deliveries
SET status = ?, attempts = 0, last_status_code = 0, last_error = '', last_response_body = '',
    claim_token = '', claimed_until = NULL, next_retry_at = ?, delivered_at = NULL, updated_at = ?
WHERE id = ?
  AND (status != ? OR claimed_until IS NULL OR claimed_until <= ?)`,
			DeliveryStatusPending, nowStr, nowStr,
			id, DeliveryStatusDelivering, nowStr,
		)
		if err != nil {
			return fmt.Errorf("reset webhook delivery %q for replay: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrDeliveryInProgress
		}
		out, err = GetWebhookDeliveryByID(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------- Draft MCP Approval CAS (M3) ----------

// SetDraftApproval stores a hashed one-time approval token bound to the draft's exact content digest and expiry.
func SetDraftApproval(ctx context.Context, q DBTX, draftID, tokenHash, contentDigest string, expiresAt, approvedAt time.Time) error {
	exp := expiresAt.UTC()
	app := approvedAt.UTC()
	res, err := q.ExecContext(ctx, `
UPDATE drafts
SET approval_token_hash = ?, approval_expires_at = ?,
    approval_content_digest = ?, approval_approved_at = ?
WHERE id = ?`,
		tokenHash, FormatTime(exp), contentDigest, FormatTime(app), draftID,
	)
	if err != nil {
		return fmt.Errorf("set draft approval %q: %w", draftID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearDraftApproval revokes any active MCP send approval token on draftID.
func ClearDraftApproval(ctx context.Context, q DBTX, draftID string) error {
	_, err := q.ExecContext(ctx, `
UPDATE drafts
SET approval_token_hash = '', approval_expires_at = NULL,
    approval_content_digest = '', approval_approved_at = NULL
WHERE id = ?`, draftID)
	return err
}

// ConsumeDraftApproval atomically verifies and single-use consumes an approval token via CAS on
// (id, approval_token_hash, approval_content_digest, approval_expires_at > now).
func ConsumeDraftApproval(ctx context.Context, q DBTX, draftID, tokenHash, contentDigest string, now time.Time) (bool, error) {
	if draftID == "" || tokenHash == "" || contentDigest == "" {
		return false, nil
	}
	res, err := q.ExecContext(ctx, `
UPDATE drafts
SET approval_token_hash = '', approval_expires_at = NULL,
    approval_content_digest = '', approval_approved_at = NULL
WHERE id = ?
  AND approval_token_hash = ?
  AND approval_content_digest = ?
  AND approval_expires_at IS NOT NULL
  AND approval_expires_at > ?`,
		draftID, tokenHash, contentDigest, FormatTime(now.UTC()),
	)
	if err != nil {
		return false, fmt.Errorf("consume draft approval %q: %w", draftID, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ---------- MCP Tokens CRUD (M3) ----------

const mcpTokenSelectCols = `
	id, name, token_hash, token_prefix, scopes_json, account_scopes_json,
	enabled, rate_limit_per_hour, rate_limit_per_day, max_recipients_per_message,
	last_used_at, expires_at, revoked_at, created_at`

func scanMCPToken(row interface{ Scan(...any) error }) (*MCPToken, error) {
	var t MCPToken
	var enabled int
	var lastUsed, expiresAt, revokedAt sql.NullString
	var createdAt string
	if err := row.Scan(
		&t.ID, &t.Name, &t.TokenHash, &t.TokenPrefix, &t.ScopesJSON, &t.AccountScopesJSON,
		&enabled, &t.RateLimitPerHour, &t.RateLimitPerDay, &t.MaxRecipientsPerMessage,
		&lastUsed, &expiresAt, &revokedAt, &createdAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t.Enabled = enabled != 0
	var err error
	if t.LastUsedAt, err = parseNullTime(lastUsed); err != nil {
		return nil, err
	}
	if t.ExpiresAt, err = parseNullTime(expiresAt); err != nil {
		return nil, err
	}
	if t.RevokedAt, err = parseNullTime(revokedAt); err != nil {
		return nil, err
	}
	if t.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	return &t, nil
}

func CreateMCPToken(ctx context.Context, q DBTX, tok *MCPToken) error {
	now := time.Now().UTC()
	if tok.ID == "" {
		tok.ID = "mcptok_" + uuid.NewString()
	}
	if tok.ScopesJSON == "" {
		tok.ScopesJSON = `["read","organize","draft"]`
	}
	if tok.AccountScopesJSON == "" {
		tok.AccountScopesJSON = `[]`
	}
	if tok.RateLimitPerHour <= 0 {
		tok.RateLimitPerHour = 20
	}
	if tok.RateLimitPerDay <= 0 {
		tok.RateLimitPerDay = 50
	}
	if tok.MaxRecipientsPerMessage <= 0 {
		tok.MaxRecipientsPerMessage = 20
	}
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = now
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO mcp_tokens (
	id, name, token_hash, token_prefix, scopes_json, account_scopes_json,
	enabled, rate_limit_per_hour, rate_limit_per_day, max_recipients_per_message,
	last_used_at, expires_at, revoked_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tok.ID, tok.Name, tok.TokenHash, tok.TokenPrefix, tok.ScopesJSON, tok.AccountScopesJSON,
		boolToInt(tok.Enabled), tok.RateLimitPerHour, tok.RateLimitPerDay, tok.MaxRecipientsPerMessage,
		nullableTimeString(tok.LastUsedAt), nullableTimeString(tok.ExpiresAt), nullableTimeString(tok.RevokedAt),
		FormatTime(tok.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("create mcp token %q: %w", tok.Name, err)
	}
	return nil
}

// ListMCPTokensByPrefix fetches candidate PAT rows matching the non-secret token_prefix
// (plus any legacy v3 rows with empty token_prefix). Callers MUST compare full SHA-256 hashes
// in constant time using crypto/subtle.ConstantTimeCompare.
func ListMCPTokensByPrefix(ctx context.Context, q DBTX, prefix string) ([]*MCPToken, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `
SELECT `+mcpTokenSelectCols+`
FROM mcp_tokens
WHERE token_prefix = ? OR token_prefix = ''
ORDER BY created_at DESC, id DESC`, prefix)
	if err != nil {
		return nil, fmt.Errorf("list mcp tokens by prefix: %w", err)
	}
	defer rows.Close()

	var out []*MCPToken
	for rows.Next() {
		tok, err := scanMCPToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	return out, rows.Err()
}

func ListMCPTokens(ctx context.Context, q DBTX) ([]*MCPToken, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+mcpTokenSelectCols+` FROM mcp_tokens ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list mcp tokens: %w", err)
	}
	defer rows.Close()

	var out []*MCPToken
	for rows.Next() {
		tok, err := scanMCPToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	return out, rows.Err()
}

func TouchMCPTokenLastUsed(ctx context.Context, q DBTX, id string, usedAt time.Time) error {
	_, err := q.ExecContext(ctx, `UPDATE mcp_tokens SET last_used_at = ? WHERE id = ? AND (last_used_at IS NULL OR last_used_at <= ?)`, FormatTime(usedAt.UTC()), id, FormatTime(usedAt.Add(-time.Minute)))
	return err
}

func RevokeMCPToken(ctx context.Context, q DBTX, id string, revokedAt time.Time) error {
	res, err := q.ExecContext(ctx, `
UPDATE mcp_tokens
SET enabled = 0, revoked_at = COALESCE(revoked_at, ?)
WHERE id = ?`, FormatTime(revokedAt.UTC()), id)
	if err != nil {
		return fmt.Errorf("revoke mcp token %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func DeleteMCPToken(ctx context.Context, q DBTX, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM mcp_tokens WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete mcp token %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- MCP Audit Logs (M3) ----------

func InsertMCPAuditLog(ctx context.Context, q DBTX, logEntry *MCPAuditLog) error {
	if logEntry.ID == "" {
		logEntry.ID = "mcplog_" + uuid.NewString()
	}
	if logEntry.ArgsSummaryJSON == "" {
		logEntry.ArgsSummaryJSON = "{}"
	}
	if logEntry.CreatedAt.IsZero() {
		logEntry.CreatedAt = time.Now().UTC()
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO mcp_audit_logs (
	id, token_id, tool_name, account_id, message_id, args_summary_json, outcome, error_message, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		logEntry.ID, logEntry.TokenID, logEntry.ToolName, logEntry.AccountID, logEntry.MessageID,
		logEntry.ArgsSummaryJSON, logEntry.Outcome, logEntry.ErrorMessage, FormatTime(logEntry.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert mcp audit log: %w", err)
	}
	return nil
}

func buildMCPAuditWhere(f MCPAuditLogFilter) (string, []any) {
	var clauses []string
	var args []any
	if v := strings.TrimSpace(f.TokenID); v != "" {
		clauses = append(clauses, `token_id = ?`)
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.ToolName); v != "" {
		clauses = append(clauses, `tool_name = ?`)
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.AccountID); v != "" {
		clauses = append(clauses, `account_id = ?`)
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Outcome); v != "" {
		clauses = append(clauses, `outcome = ?`)
		args = append(args, v)
	}
	if len(clauses) == 0 {
		return "", args
	}
	return ` WHERE ` + strings.Join(clauses, " AND "), args
}

func QueryMCPAuditLogs(ctx context.Context, q DBTX, f MCPAuditLogFilter) ([]*MCPAuditLog, error) {
	whereSQL, args := buildMCPAuditWhere(f)
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	query := `
SELECT id, token_id, tool_name, account_id, message_id, args_summary_json, outcome, error_message, created_at
FROM mcp_audit_logs` + whereSQL + ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query mcp audit logs: %w", err)
	}
	defer rows.Close()

	var out []*MCPAuditLog
	for rows.Next() {
		var l MCPAuditLog
		var ts string
		if err := rows.Scan(
			&l.ID, &l.TokenID, &l.ToolName, &l.AccountID, &l.MessageID,
			&l.ArgsSummaryJSON, &l.Outcome, &l.ErrorMessage, &ts,
		); err != nil {
			return nil, err
		}
		if l.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, &l)
	}
	return out, rows.Err()
}

func CountMCPAuditLogs(ctx context.Context, q DBTX, f MCPAuditLogFilter) (int, error) {
	whereSQL, args := buildMCPAuditWhere(f)
	var total int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_audit_logs`+whereSQL, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count mcp audit logs: %w", err)
	}
	return total, nil
}

// ---------- MCP Persistent Send Quota Events (Decoupled from Audit Logs) ----------

// CountMCPSendQuotaUsage returns active ('reserved' + 'committed') sends for tokenID in rolling 1h and 24h windows.
func CountMCPSendQuotaUsage(ctx context.Context, q DBTX, tokenID string, now time.Time) (hourly int, daily int, err error) {
	nowUTC := now.UTC()
	hourSince := FormatTime(nowUTC.Add(-time.Hour))
	daySince := FormatTime(nowUTC.Add(-24 * time.Hour))

	if err = q.QueryRowContext(ctx, `
SELECT
	COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
	COUNT(*)
FROM mcp_send_quota_events
WHERE token_id = ?
  AND status IN (?, ?)
  AND created_at >= ?`,
		hourSince, tokenID, MCPSendQuotaReserved, MCPSendQuotaCommitted, daySince,
	).Scan(&hourly, &daily); err != nil {
		return 0, 0, fmt.Errorf("count mcp send quota usage: %w", err)
	}
	return hourly, daily, nil
}

// ReserveMCPSendQuotaTx atomically verifies hourly and daily rate limits and reserves a quota slot
// inside the caller's active SQLite transaction. Call CommitMCPSendQuota once SMTP delivery succeeds
// or enters an irreversible post-DATA state, and ReleaseMCPSendQuota ONLY on definitive pre-DATA failures.
func ReserveMCPSendQuotaTx(
	ctx context.Context,
	q DBTX,
	idempotencyKey, tokenID, draftID, accountID string,
	hourLimit, dayLimit int,
	now time.Time,
) (hourlyUsed int, dailyUsed int, err error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" || strings.TrimSpace(tokenID) == "" {
		return 0, 0, errors.New("idempotency_key and token_id are required for quota reservation")
	}
	nowUTC := now.UTC()
	nowStr := FormatTime(nowUTC)

	var existingStatus, existingTokenID string
	scanErr := q.QueryRowContext(ctx, `
SELECT status, token_id
FROM mcp_send_quota_events
WHERE idempotency_key = ?`, idempotencyKey).Scan(&existingStatus, &existingTokenID)
	if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return 0, 0, fmt.Errorf("lookup mcp send quota event: %w", scanErr)
	}

	if scanErr == nil {
		if existingTokenID != tokenID {
			return 0, 0, errors.New("quota idempotency_key belongs to another token")
		}
		if existingStatus == MCPSendQuotaReserved || existingStatus == MCPSendQuotaCommitted {
			hourlyUsed, dailyUsed, err = CountMCPSendQuotaUsage(ctx, q, tokenID, nowUTC)
			return hourlyUsed, dailyUsed, err
		}
	}

	hourlyUsed, dailyUsed, err = CountMCPSendQuotaUsage(ctx, q, tokenID, nowUTC)
	if err != nil {
		return 0, 0, err
	}
	if hourLimit > 0 && hourlyUsed >= hourLimit {
		return hourlyUsed, dailyUsed, &MCPSendQuotaExceededError{Window: "hour", Used: hourlyUsed, Limit: hourLimit}
	}
	if dayLimit > 0 && dailyUsed >= dayLimit {
		return hourlyUsed, dailyUsed, &MCPSendQuotaExceededError{Window: "day", Used: dailyUsed, Limit: dayLimit}
	}

	if scanErr == nil && existingStatus == MCPSendQuotaReleased {
		if _, err := q.ExecContext(ctx, `
UPDATE mcp_send_quota_events
SET draft_id = ?, account_id = ?, status = ?, created_at = ?, updated_at = ?
WHERE idempotency_key = ? AND token_id = ? AND status = ?`,
			draftID, accountID, MCPSendQuotaReserved, nowStr, nowStr,
			idempotencyKey, tokenID, MCPSendQuotaReleased,
		); err != nil {
			return 0, 0, fmt.Errorf("re-reserve mcp send quota: %w", err)
		}
	} else {
		if _, err := q.ExecContext(ctx, `
INSERT INTO mcp_send_quota_events (
	idempotency_key, token_id, draft_id, account_id, status, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			idempotencyKey, tokenID, draftID, accountID, MCPSendQuotaReserved, nowStr, nowStr,
		); err != nil {
			return 0, 0, fmt.Errorf("insert mcp send quota reservation: %w", err)
		}
	}
	return hourlyUsed + 1, dailyUsed + 1, nil
}

// CommitMCPSendQuota permanently marks a reserved send quota event as committed after SMTP delivery
// (including delivered_pending_archive and delivery_uncertain outcomes).
func CommitMCPSendQuota(ctx context.Context, q DBTX, idempotencyKey string, now time.Time) error {
	if strings.TrimSpace(idempotencyKey) == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `
UPDATE mcp_send_quota_events
SET status = ?, updated_at = ?
WHERE idempotency_key = ? AND status IN (?, ?)`,
		MCPSendQuotaCommitted, FormatTime(now.UTC()), idempotencyKey,
		MCPSendQuotaReserved, MCPSendQuotaCommitted,
	)
	if err != nil {
		return fmt.Errorf("commit mcp send quota %q: %w", idempotencyKey, err)
	}
	return nil
}

// ReleaseMCPSendQuota releases a reserved send quota slot ONLY if it has not been committed yet
// (used exclusively when SMTP delivery definitively failed prior to DATA submission).
func ReleaseMCPSendQuota(ctx context.Context, q DBTX, idempotencyKey string, now time.Time) error {
	if strings.TrimSpace(idempotencyKey) == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `
UPDATE mcp_send_quota_events
SET status = ?, updated_at = ?
WHERE idempotency_key = ? AND status = ?`,
		MCPSendQuotaReleased, FormatTime(now.UTC()), idempotencyKey, MCPSendQuotaReserved,
	)
	if err != nil {
		return fmt.Errorf("release mcp send quota %q: %w", idempotencyKey, err)
	}
	return nil
}

// ---------- Account-Scoped Navigation Aggregations (MCP Isolation) ----------

func inPlaceholders(items []string) (string, []any) {
	ph := make([]string, len(items))
	args := make([]any, len(items))
	for i, item := range items {
		ph[i] = "?"
		args[i] = item
	}
	return strings.Join(ph, ","), args
}

// GetUnifiedNavCountsScoped returns unified message/draft counts restricted strictly to allowedAccountIDs
// (or all accounts when allowedAccountIDs is empty).
func GetUnifiedNavCountsScoped(ctx context.Context, q DBTX, allowedAccountIDs []string) (*UnifiedNavCounts, error) {
	if len(allowedAccountIDs) == 0 {
		return GetUnifiedNavCounts(ctx, q)
	}
	ph, args := inPlaceholders(allowedAccountIDs)
	var c UnifiedNavCounts
	err := q.QueryRowContext(ctx, `
SELECT
	COALESCE(SUM(CASE WHEN inbox_active = 1 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN inbox_active = 1 AND is_read = 0 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN is_starred = 1 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN is_sent = 1 THEN 1 ELSE 0 END), 0),
	COUNT(*),
	COALESCE(SUM(CASE WHEN archive_rel_path LIKE 'archive/_legacy_temp/%' THEN 1 ELSE 0 END), 0)
FROM messages
WHERE account_id IN (`+ph+`)`, args...).Scan(&c.Inbox, &c.InboxUnread, &c.Starred, &c.Sent, &c.All, &c.LegacyTemp)
	if err != nil {
		return nil, fmt.Errorf("query scoped unified nav counts: %w", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drafts WHERE account_id IN (`+ph+`)`, args...).Scan(&c.Drafts); err != nil {
		return nil, fmt.Errorf("query scoped drafts count: %w", err)
	}
	return &c, nil
}

// ListFoldersWithCountsScoped returns all folders with message counts computed ONLY across allowedAccountIDs
// (preventing unauthorized account message count leakage to scoped MCP PATs).
func ListFoldersWithCountsScoped(ctx context.Context, q DBTX, allowedAccountIDs []string) ([]*FolderWithCount, error) {
	if len(allowedAccountIDs) == 0 {
		return ListFoldersWithCounts(ctx, q)
	}
	ph, args := inPlaceholders(allowedAccountIDs)
	rows, err := q.QueryContext(ctx, `
SELECT fl.id, fl.path, fl.kind, fl.parent_path, fl.created_at,
       COUNT(CASE WHEN m.account_id IN (`+ph+`) THEN fi.message_id END)
FROM folders fl
LEFT JOIN folder_items fi ON fi.folder_id = fl.id
LEFT JOIN messages m ON m.id = fi.message_id
GROUP BY fl.id, fl.path, fl.kind, fl.parent_path, fl.created_at
ORDER BY fl.path ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped folders with counts: %w", err)
	}
	defer rows.Close()

	var out []*FolderWithCount
	for rows.Next() {
		var f FolderWithCount
		var ts string
		if err := rows.Scan(&f.ID, &f.Path, &f.Kind, &f.ParentPath, &ts, &f.MessageCount); err != nil {
			return nil, err
		}
		if f.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, &f)
	}
	return out, rows.Err()
}

// ListAccountMonthCountsScoped returns monthly archive counts restricted strictly to allowedAccountIDs.
func ListAccountMonthCountsScoped(ctx context.Context, q DBTX, allowedAccountIDs []string) ([]AccountMonthCount, error) {
	if len(allowedAccountIDs) == 0 {
		return ListAccountMonthCounts(ctx, q)
	}
	ph, args := inPlaceholders(allowedAccountIDs)
	rows, err := q.QueryContext(ctx, `
SELECT account_id, substr(date_utc, 1, 7) AS ym, COUNT(*)
FROM messages
WHERE archive_rel_path NOT LIKE 'archive/_legacy_temp/%'
  AND account_id IN (`+ph+`)
GROUP BY account_id, ym
ORDER BY account_id ASC, ym DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped account month counts: %w", err)
	}
	defer rows.Close()

	var out []AccountMonthCount
	for rows.Next() {
		var r AccountMonthCount
		if err := rows.Scan(&r.AccountID, &r.YearMonth, &r.Count); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// WebhookDeliveryExistsByEventID reports whether subscriptionID already has a delivery record
// for eventID, enabling idempotent historical replay without duplicate deliveries.
func WebhookDeliveryExistsByEventID(ctx context.Context, q DBTX, subscriptionID, eventID string) (bool, error) {
	if strings.TrimSpace(subscriptionID) == "" || strings.TrimSpace(eventID) == "" {
		return false, nil
	}
	var one int
	err := q.QueryRowContext(ctx, `
SELECT 1 FROM webhook_deliveries
WHERE subscription_id = ? AND event_id = ?
LIMIT 1`, subscriptionID, eventID).Scan(&one)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("check webhook delivery event_id: %w", err)
	}
	return true, nil
}

// ListRecentMessagesWindow returns up to limit non-sent messages with date_utc >= since,
// optionally scoped to accountID, ordered newest first.
func ListRecentMessagesWindow(ctx context.Context, q DBTX, accountID string, since time.Time, limit int) ([]*Message, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 5000 {
		limit = 5000
	}
	var (
		rows *sql.Rows
		err  error
	)
	sinceStr := FormatTime(since.UTC())
	if acc := strings.TrimSpace(accountID); acc != "" {
		rows, err = q.QueryContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.account_id = ? AND m.date_utc >= ? AND m.is_sent = 0
ORDER BY m.date_utc DESC, m.id DESC
LIMIT ?`, acc, sinceStr, limit)
	} else {
		rows, err = q.QueryContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.date_utc >= ? AND m.is_sent = 0
ORDER BY m.date_utc DESC, m.id DESC
LIMIT ?`, sinceStr, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list recent messages window: %w", err)
	}
	defer rows.Close()

	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MessageFolderMembership records a folder path, kind, and copied_at timestamp for a message.
type MessageFolderMembership struct {
	FolderID   string
	FolderPath string
	Kind       string
	CopiedAt   time.Time
}

// ListFolderMembershipsForMessage returns all folder memberships (with copied_at) for messageID.
func ListFolderMembershipsForMessage(ctx context.Context, q DBTX, messageID string) ([]MessageFolderMembership, error) {
	rows, err := q.QueryContext(ctx, `
SELECT fl.id, fl.path, fl.kind, fi.copied_at
FROM folder_items fi
INNER JOIN folders fl ON fl.id = fi.folder_id
WHERE fi.message_id = ?
ORDER BY fl.path ASC`, messageID)
	if err != nil {
		return nil, fmt.Errorf("list folder memberships for %q: %w", messageID, err)
	}
	defer rows.Close()

	var out []MessageFolderMembership
	for rows.Next() {
		var item MessageFolderMembership
		var copiedAt string
		if err := rows.Scan(&item.FolderID, &item.FolderPath, &item.Kind, &copiedAt); err != nil {
			return nil, err
		}
		if item.CopiedAt, err = ParseTime(copiedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// WebhookReplayCandidate keeps large message bodies out of the scan.
type WebhookReplayCandidate struct {
	ID, AccountID, Subject, FromText, ToText, EventTime string
}

// ListRecentMessagesForWebhookReplay pages by event timestamp and message ID.
func ListRecentMessagesForWebhookReplay(ctx context.Context, q DBTX, eventType string, since time.Time,
	accountIDs []string, beforeTime, beforeID string, limit int) ([]WebhookReplayCandidate, error) {
	if len(accountIDs) == 0 {
		return nil, nil
	}
	var eventTime, join, condition string
	var args []any
	switch eventType {
	case "mail.received":
		eventTime = "m.received_at"
	case "mail.archived":
		eventTime = "m.remote_removed_at"
		condition = " AND m.state = ?"
		args = append(args, StateRemoteRemoved)
	case "mail.collected":
		eventTime = "c.latest_copied_at"
		join = ` INNER JOIN (
			SELECT fi.message_id, MAX(fi.copied_at) AS latest_copied_at
			FROM folder_items fi INNER JOIN folders fl ON fl.id = fi.folder_id
			WHERE fl.kind = ? AND fi.copied_at >= ? GROUP BY fi.message_id
		) c ON c.message_id = m.id`
		args = append(args, FolderKindCollection, FormatTime(since))
	default:
		return nil, fmt.Errorf("unsupported replay event_type %q", eventType)
	}
	ph, ids := inPlaceholders(accountIDs)
	query := `SELECT m.id,m.account_id,m.subject,m.from_text,m.to_text,` + eventTime + `
		FROM messages m` + join + ` WHERE m.is_sent = 0` + condition + ` AND m.account_id IN (` + ph + `) AND ` + eventTime + ` >= ?`
	args = append(args, ids...)
	args = append(args, FormatTime(since))
	if beforeTime != "" {
		query += " AND (" + eventTime + ",m.id) < (?,?)"
		args = append(args, beforeTime, beforeID)
	}
	query += " ORDER BY " + eventTime + " DESC,m.id DESC LIMIT ?"
	rows, err := q.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebhookReplayCandidate
	for rows.Next() {
		var m WebhookReplayCandidate
		if err := rows.Scan(&m.ID, &m.AccountID, &m.Subject, &m.FromText, &m.ToText, &m.EventTime); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
