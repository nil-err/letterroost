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

// ---------- Account Identities Extensions (M2) ----------

func GetIdentityByID(ctx context.Context, q DBTX, accountID, id string) (*AccountIdentity, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, account_id, email, display_name, reply_to, signature, is_default, created_at
FROM account_identities
WHERE account_id = ? AND id = ?`, accountID, id)
	var idn AccountIdentity
	var isDef int
	var ts string
	if err := row.Scan(&idn.ID, &idn.AccountID, &idn.Email, &idn.DisplayName, &idn.ReplyTo, &idn.Signature, &isDef, &ts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	idn.IsDefault = isDef != 0
	var err error
	if idn.CreatedAt, err = ParseTime(ts); err != nil {
		return nil, err
	}
	return &idn, nil
}

// CreateIdentityAtomic inserts a new account identity, atomically clearing other is_default
// flags on the same account when idn.IsDefault is true.
func CreateIdentityAtomic(ctx context.Context, s *Store, idn *AccountIdentity) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if idn.IsDefault {
			if _, err := tx.ExecContext(ctx, `UPDATE account_identities SET is_default = 0 WHERE account_id = ?`, idn.AccountID); err != nil {
				return fmt.Errorf("clear previous default identity: %w", err)
			}
		}
		return CreateIdentity(ctx, tx, idn)
	})
}

// UpdateIdentityAtomic updates an existing identity scoped strictly to account_id,
// atomically clearing other is_default flags on that account when idn.IsDefault is true.
func UpdateIdentityAtomic(ctx context.Context, s *Store, idn *AccountIdentity) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if idn.IsDefault {
			if _, err := tx.ExecContext(ctx, `UPDATE account_identities SET is_default = 0 WHERE account_id = ? AND id != ?`, idn.AccountID, idn.ID); err != nil {
				return fmt.Errorf("clear previous default identity: %w", err)
			}
		}
		res, err := tx.ExecContext(ctx, `
UPDATE account_identities
SET email = ?, display_name = ?, reply_to = ?, signature = ?, is_default = ?
WHERE account_id = ? AND id = ?`,
			idn.Email, idn.DisplayName, idn.ReplyTo, idn.Signature, boolToInt(idn.IsDefault),
			idn.AccountID, idn.ID,
		)
		if err != nil {
			return fmt.Errorf("update identity %q: %w", idn.ID, err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// DeleteIdentityForAccount deletes an identity scoped strictly to accountID.
func DeleteIdentityForAccount(ctx context.Context, q DBTX, accountID, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM account_identities WHERE account_id = ? AND id = ?`, accountID, id)
	if err != nil {
		return fmt.Errorf("delete identity %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAllIdentitiesByAccounts loads all identities grouped by account_id.
func ListAllIdentitiesByAccounts(ctx context.Context, q DBTX) (map[string][]*AccountIdentity, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, account_id, email, display_name, reply_to, signature, is_default, created_at
FROM account_identities
ORDER BY account_id ASC, is_default DESC, email ASC`)
	if err != nil {
		return nil, fmt.Errorf("list all identities: %w", err)
	}
	defer rows.Close()

	out := make(map[string][]*AccountIdentity)
	for rows.Next() {
		var idn AccountIdentity
		var isDef int
		var ts string
		if err := rows.Scan(&idn.ID, &idn.AccountID, &idn.Email, &idn.DisplayName, &idn.ReplyTo, &idn.Signature, &isDef, &ts); err != nil {
			return nil, err
		}
		idn.IsDefault = isDef != 0
		var err error
		if idn.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out[idn.AccountID] = append(out[idn.AccountID], &idn)
	}
	return out, rows.Err()
}

// ---------- Message Sent/Inbox Dedup & IMAP Cursor Backfill (M2) ----------

// FindMessageByMessageIDHeaderScoped matches a message within accountID by Message-ID header
// filtered by isSent (1 for Sent reflow dedup, 0 for INBOX dedup) so self-sent emails do not
// collide between INBOX and Sent folders.
func FindMessageByMessageIDHeaderScoped(ctx context.Context, q DBTX, accountID, messageIDHeader string, isSent bool) (*Message, error) {
	if accountID == "" || strings.TrimSpace(messageIDHeader) == "" {
		return nil, ErrNotFound
	}
	row := q.QueryRowContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.account_id = ? AND m.message_id_header = ? AND m.is_sent = ?
ORDER BY m.created_at ASC
LIMIT 1`, accountID, messageIDHeader, boolToInt(isSent))
	return scanMessage(row)
}

// BackfillMessageIMAPCursor populates imap_mailbox/imap_uidvalidity/imap_uid onto an existing
// message (typically a locally-archived SMTP Sent record) when IMAP read-only sync later
// observes the provider's remote Sent copy.
func BackfillMessageIMAPCursor(ctx context.Context, q DBTX, id, mailbox string, uidValidity, uid int64) (bool, error) {
	if id == "" || mailbox == "" || uid <= 0 {
		return false, nil
	}
	res, err := q.ExecContext(ctx, `
UPDATE messages
SET imap_mailbox = ?, imap_uidvalidity = ?, imap_uid = ?, updated_at = ?
WHERE id = ? AND (imap_uid = 0 OR imap_mailbox = '')`,
		mailbox, uidValidity, uid, FormatTime(time.Now()), id,
	)
	if err != nil {
		return false, fmt.Errorf("backfill imap cursor for message %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---------- Drafts CRUD (M2) ----------

const draftSelectCols = `
	id, account_id, from_address, from_name, reply_to, mode,
	to_json, cc_json, bcc_json, subject, text_body, html_body,
	reply_to_message_id, in_reply_to, references_json, forward_source_message_id,
	approval_token_hash, approval_expires_at, approval_content_digest, approval_approved_at,
	created_by, created_at, updated_at`

func scanDraft(row interface{ Scan(...any) error }) (*Draft, error) {
	var d Draft
	var approvalExp, approvalApproved sql.NullString
	var createdAt, updatedAt string
	err := row.Scan(
		&d.ID, &d.AccountID, &d.FromAddress, &d.FromName, &d.ReplyTo, &d.Mode,
		&d.ToJSON, &d.CCJSON, &d.BCCJSON, &d.Subject, &d.TextBody, &d.HTMLBody,
		&d.ReplyToMessageID, &d.InReplyTo, &d.ReferencesJSON, &d.ForwardSourceMessageID,
		&d.ApprovalTokenHash, &approvalExp, &d.ApprovalContentDigest, &approvalApproved,
		&d.CreatedBy, &createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if d.ApprovalExpiresAt, err = parseNullTime(approvalExp); err != nil {
		return nil, err
	}
	if d.ApprovalApprovedAt, err = parseNullTime(approvalApproved); err != nil {
		return nil, err
	}
	if d.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	if d.UpdatedAt, err = ParseTime(updatedAt); err != nil {
		return nil, err
	}
	return &d, nil
}

func CreateDraft(ctx context.Context, q DBTX, d *Draft) error {
	now := time.Now().UTC()
	if d.ID == "" {
		d.ID = "drf_" + uuid.NewString()
	}
	if d.Mode == "" {
		d.Mode = DraftModeCompose
	}
	if d.ToJSON == "" {
		d.ToJSON = "[]"
	}
	if d.CCJSON == "" {
		d.CCJSON = "[]"
	}
	if d.BCCJSON == "" {
		d.BCCJSON = "[]"
	}
	if d.ReferencesJSON == "" {
		d.ReferencesJSON = "[]"
	}
	if d.CreatedBy == "" {
		d.CreatedBy = "web"
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	if d.UpdatedAt.IsZero() {
		d.UpdatedAt = now
	}

	_, err := q.ExecContext(ctx, `
INSERT INTO drafts (
	id, account_id, from_address, from_name, reply_to, mode,
	to_json, cc_json, bcc_json, subject, text_body, html_body,
	reply_to_message_id, in_reply_to, references_json, forward_source_message_id,
	approval_token_hash, approval_expires_at, approval_content_digest, approval_approved_at,
	created_by, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.AccountID, d.FromAddress, d.FromName, d.ReplyTo, d.Mode,
		d.ToJSON, d.CCJSON, d.BCCJSON, d.Subject, d.TextBody, d.HTMLBody,
		d.ReplyToMessageID, d.InReplyTo, d.ReferencesJSON, d.ForwardSourceMessageID,
		d.ApprovalTokenHash, nullableTimeString(d.ApprovalExpiresAt), d.ApprovalContentDigest, nullableTimeString(d.ApprovalApprovedAt),
		d.CreatedBy, FormatTime(d.CreatedAt), FormatTime(d.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("create draft %q: %w", d.ID, err)
	}
	return nil
}

func GetDraftByID(ctx context.Context, q DBTX, id string) (*Draft, error) {
	row := q.QueryRowContext(ctx, `SELECT `+draftSelectCols+` FROM drafts WHERE id = ?`, id)
	return scanDraft(row)
}

func ListDrafts(ctx context.Context, q DBTX, accountID string) ([]*Draft, error) {
	query := `SELECT ` + draftSelectCols + ` FROM drafts`
	var args []any
	if strings.TrimSpace(accountID) != "" {
		query += ` WHERE account_id = ?`
		args = append(args, strings.TrimSpace(accountID))
	}
	query += ` ORDER BY updated_at DESC, id DESC`

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list drafts: %w", err)
	}
	defer rows.Close()

	var out []*Draft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func UpdateDraft(ctx context.Context, q DBTX, d *Draft) error {
	d.UpdatedAt = time.Now().UTC()
	if d.Mode == "" {
		d.Mode = DraftModeCompose
	}
	if d.ToJSON == "" {
		d.ToJSON = "[]"
	}
	if d.CCJSON == "" {
		d.CCJSON = "[]"
	}
	if d.BCCJSON == "" {
		d.BCCJSON = "[]"
	}
	if d.ReferencesJSON == "" {
		d.ReferencesJSON = "[]"
	}
	// Security invariant: any draft content modification MUST invalidate any prior MCP send approval token.
	d.ApprovalTokenHash = ""
	d.ApprovalExpiresAt = nil
	d.ApprovalContentDigest = ""
	d.ApprovalApprovedAt = nil

	res, err := q.ExecContext(ctx, `
UPDATE drafts
SET account_id = ?, from_address = ?, from_name = ?, reply_to = ?, mode = ?,
    to_json = ?, cc_json = ?, bcc_json = ?, subject = ?, text_body = ?, html_body = ?,
    reply_to_message_id = ?, in_reply_to = ?, references_json = ?, forward_source_message_id = ?,
    approval_token_hash = '', approval_expires_at = NULL,
    approval_content_digest = '', approval_approved_at = NULL,
    updated_at = ?
WHERE id = ?`,
		d.AccountID, d.FromAddress, d.FromName, d.ReplyTo, d.Mode,
		d.ToJSON, d.CCJSON, d.BCCJSON, d.Subject, d.TextBody, d.HTMLBody,
		d.ReplyToMessageID, d.InReplyTo, d.ReferencesJSON, d.ForwardSourceMessageID,
		FormatTime(d.UpdatedAt), d.ID,
	)
	if err != nil {
		return fmt.Errorf("update draft %q: %w", d.ID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func DeleteDraft(ctx context.Context, q DBTX, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM drafts WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete draft %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func CountDrafts(ctx context.Context, q DBTX) (int, error) {
	var cnt int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drafts`).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count drafts: %w", err)
	}
	return cnt, nil
}

// ---------- Draft Attachments CRUD (M2) ----------

func InsertDraftAttachment(ctx context.Context, q DBTX, att *DraftAttachment) error {
	if att.ID == "" {
		att.ID = "datt_" + uuid.NewString()
	}
	if att.ContentType == "" {
		att.ContentType = "application/octet-stream"
	}
	if att.CreatedAt.IsZero() {
		att.CreatedAt = time.Now().UTC()
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO draft_attachments (
	id, draft_id, filename, content_type, size,
	storage_rel_path, source_message_id, source_attachment_id, content_sha256, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		att.ID, att.DraftID, att.Filename, att.ContentType, att.Size,
		att.StorageRelPath, att.SourceMessageID, att.SourceAttachmentID, att.ContentSHA256, FormatTime(att.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert draft attachment %q: %w", att.Filename, err)
	}
	// Adding an attachment modifies the draft payload, so invalidate any active MCP send approval.
	if err := ClearDraftApproval(ctx, q, att.DraftID); err != nil {
		return fmt.Errorf("invalidate draft approval on attachment insert: %w", err)
	}
	return nil
}

func GetDraftAttachmentByID(ctx context.Context, q DBTX, draftID, attID string) (*DraftAttachment, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, draft_id, filename, content_type, size,
       storage_rel_path, source_message_id, source_attachment_id, content_sha256, created_at
FROM draft_attachments
WHERE draft_id = ? AND id = ?`, draftID, attID)
	var a DraftAttachment
	var ts string
	if err := row.Scan(
		&a.ID, &a.DraftID, &a.Filename, &a.ContentType, &a.Size,
		&a.StorageRelPath, &a.SourceMessageID, &a.SourceAttachmentID, &a.ContentSHA256, &ts,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var err error
	if a.CreatedAt, err = ParseTime(ts); err != nil {
		return nil, err
	}
	return &a, nil
}

func ListDraftAttachments(ctx context.Context, q DBTX, draftID string) ([]*DraftAttachment, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, draft_id, filename, content_type, size,
       storage_rel_path, source_message_id, source_attachment_id, content_sha256, created_at
FROM draft_attachments
WHERE draft_id = ?
ORDER BY created_at ASC, id ASC`, draftID)
	if err != nil {
		return nil, fmt.Errorf("list draft attachments: %w", err)
	}
	defer rows.Close()

	var out []*DraftAttachment
	for rows.Next() {
		var a DraftAttachment
		var ts string
		if err := rows.Scan(
			&a.ID, &a.DraftID, &a.Filename, &a.ContentType, &a.Size,
			&a.StorageRelPath, &a.SourceMessageID, &a.SourceAttachmentID, &a.ContentSHA256, &ts,
		); err != nil {
			return nil, err
		}
		var err error
		if a.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

func ListDraftAttachmentsByDraftIDs(ctx context.Context, q DBTX, draftIDs []string) (map[string][]*DraftAttachment, error) {
	out := make(map[string][]*DraftAttachment, len(draftIDs))
	if len(draftIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(draftIDs))
	args := make([]any, len(draftIDs))
	for i, id := range draftIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `
SELECT id, draft_id, filename, content_type, size,
       storage_rel_path, source_message_id, source_attachment_id, content_sha256, created_at
FROM draft_attachments
WHERE draft_id IN (`+strings.Join(placeholders, ",")+`)
ORDER BY created_at ASC, id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a DraftAttachment
		var ts string
		if err := rows.Scan(
			&a.ID, &a.DraftID, &a.Filename, &a.ContentType, &a.Size,
			&a.StorageRelPath, &a.SourceMessageID, &a.SourceAttachmentID, &a.ContentSHA256, &ts,
		); err != nil {
			return nil, err
		}
		var err error
		if a.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out[a.DraftID] = append(out[a.DraftID], &a)
	}
	return out, rows.Err()
}

func DeleteDraftAttachment(ctx context.Context, q DBTX, draftID, attID string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM draft_attachments WHERE draft_id = ? AND id = ?`, draftID, attID)
	if err != nil {
		return fmt.Errorf("delete draft attachment %q: %w", attID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	// Removing an attachment modifies the draft payload, so invalidate any active MCP send approval.
	if err := ClearDraftApproval(ctx, q, draftID); err != nil {
		return fmt.Errorf("invalidate draft approval on attachment delete: %w", err)
	}
	return nil
}

// ---------- Send Idempotency (M2) ----------

func GetSendIdempotency(ctx context.Context, q DBTX, key string) (*SendIdempotencyRecord, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, ErrNotFound
	}
	row := q.QueryRowContext(ctx, `
SELECT idempotency_key, account_id, draft_id, status, message_id,
       from_address, message_id_header, pending_archive_tmp_path, pending_bcc_json, pending_date_utc,
       error_message, created_at, updated_at
FROM send_idempotency
WHERE idempotency_key = ?`, key)
	var rec SendIdempotencyRecord
	var pendingDateStr, createdAt, updatedAt string
	if err := row.Scan(
		&rec.IdempotencyKey, &rec.AccountID, &rec.DraftID, &rec.Status, &rec.MessageID,
		&rec.FromAddress, &rec.MessageIDHeader, &rec.PendingArchiveTmpPath, &rec.PendingBCCJSON, &pendingDateStr,
		&rec.ErrorMessage, &createdAt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var err error
	if pendingDateStr != "" {
		if rec.PendingDateUTC, err = ParseTime(pendingDateStr); err != nil {
			return nil, err
		}
	}
	if rec.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	if rec.UpdatedAt, err = ParseTime(updatedAt); err != nil {
		return nil, err
	}
	return &rec, nil
}

// GetActiveDraftSend finds the delivery state even when the caller changes keys
// or the sent draft has already been deleted. Old databases can contain more
// than one delivery for a draft. Prefer recovering a pending archive.
func GetActiveDraftSend(ctx context.Context, q DBTX, draftID string) (*SendIdempotencyRecord, error) {
	var key string
	err := q.QueryRowContext(ctx, `
SELECT idempotency_key FROM send_idempotency
WHERE draft_id = ? AND draft_id != '' AND status != 'failed'
ORDER BY CASE status WHEN 'delivered_pending_archive' THEN 0 WHEN 'sent' THEN 1 ELSE 2 END,
         created_at, idempotency_key
LIMIT 1`, draftID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return GetSendIdempotency(ctx, q, key)
}

// ClaimSendIdempotency atomically claims key in 'sending' state.
// If key is already 'sending', 'delivered_pending_archive', 'delivery_uncertain', or 'sent',
// it returns (existing, false, nil) without modifying state — preventing duplicate SMTP delivery.
// ONLY a definitively pre-DATA 'failed' record may transition 'failed' -> 'sending' via CAS.
func ClaimSendIdempotency(ctx context.Context, s *Store, key, accountID, draftID string, now time.Time) (*SendIdempotencyRecord, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, true, nil
	}
	var existing *SendIdempotencyRecord
	var claimed bool
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if draftID != "" {
			rec, err := GetActiveDraftSend(ctx, tx, draftID)
			if err == nil {
				existing = rec
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
		}

		rec, err := GetSendIdempotency(ctx, tx, key)
		if err == nil {
			if rec.Status == SendIdempotencyFailed && rec.AccountID == accountID && rec.DraftID == draftID {
				res, uerr := tx.ExecContext(ctx, `
UPDATE send_idempotency
SET account_id = ?, draft_id = ?, status = ?, message_id = '',
    from_address = '', message_id_header = '', pending_archive_tmp_path = '',
    pending_bcc_json = '[]', pending_date_utc = '', error_message = '', updated_at = ?
WHERE idempotency_key = ? AND status = ?`,
					accountID, draftID, SendIdempotencySending, FormatTime(now),
					key, SendIdempotencyFailed,
				)
				if uerr != nil {
					return uerr
				}
				if n, _ := res.RowsAffected(); n == 1 {
					claimed = true
					return nil
				}
				rec, err = GetSendIdempotency(ctx, tx, key)
				if err != nil {
					return err
				}
			}
			existing = rec
			claimed = false
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}

		_, err = tx.ExecContext(ctx, `
INSERT INTO send_idempotency (
	idempotency_key, account_id, draft_id, status, message_id,
	from_address, message_id_header, pending_archive_tmp_path, pending_bcc_json, pending_date_utc,
	error_message, created_at, updated_at
) VALUES (?, ?, ?, ?, '', '', '', '', '[]', '', '', ?, ?)`,
			key, accountID, draftID, SendIdempotencySending, FormatTime(now), FormatTime(now),
		)
		if err != nil {
			return fmt.Errorf("insert send idempotency %q: %w", key, err)
		}
		claimed = true
		return nil
	})
	return existing, claimed, err
}

// MarkSendDeliveredPendingArchive irreversibly advances a 'sending' idempotency key to
// 'delivered_pending_archive' immediately after SMTP DATA succeeds (250 OK), persisting
// the staged .eml path and metadata required to complete local Sent archival without re-sending SMTP.
func MarkSendDeliveredPendingArchive(
	ctx context.Context,
	q DBTX,
	key, fromAddress, messageIDHeader, tmpPath, bccJSON string,
	dateUTC, now time.Time,
) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	if strings.TrimSpace(bccJSON) == "" {
		bccJSON = "[]"
	}
	dateStr := ""
	if !dateUTC.IsZero() {
		dateStr = FormatTime(dateUTC)
	}
	_, err := q.ExecContext(ctx, `
UPDATE send_idempotency
SET status = ?, from_address = ?, message_id_header = ?, pending_archive_tmp_path = ?,
    pending_bcc_json = ?, pending_date_utc = ?, error_message = '', updated_at = ?
WHERE idempotency_key = ? AND status = ?`,
		SendIdempotencyDeliveredPendingArchive,
		fromAddress, messageIDHeader, tmpPath, bccJSON, dateStr, FormatTime(now),
		key, SendIdempotencySending,
	)
	return err
}

// UpdateSendPendingArchiveError records the latest local Sent archive failure message while
// strictly preserving the irreversible 'delivered_pending_archive' status.
func UpdateSendPendingArchiveError(ctx context.Context, q DBTX, key, errMsg string, now time.Time) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `
UPDATE send_idempotency
SET error_message = ?, updated_at = ?
WHERE idempotency_key = ? AND status = ?`,
		errMsg, FormatTime(now), key, SendIdempotencyDeliveredPendingArchive,
	)
	return err
}

// MarkSendDeliveryUncertain irreversibly transitions a 'sending' idempotency key to
// 'delivery_uncertain' when SMTP DATA finalization encounters an ambiguous I/O error
// (e.g. EOF/timeout before 250 OK) so automatic retries never risk duplicate delivery.
func MarkSendDeliveryUncertain(ctx context.Context, q DBTX, key, fromAddress, messageIDHeader, errMsg string, now time.Time) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `
UPDATE send_idempotency
SET status = ?, from_address = ?, message_id_header = ?, pending_archive_tmp_path = '',
    error_message = ?, updated_at = ?
WHERE idempotency_key = ? AND status = ?`,
		SendIdempotencyDeliveryUncertain,
		fromAddress, messageIDHeader, errMsg, FormatTime(now),
		key, SendIdempotencySending,
	)
	return err
}

func CompleteSendIdempotency(ctx context.Context, q DBTX, key, messageID string, now time.Time) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `
UPDATE send_idempotency
SET status = ?, message_id = ?, pending_archive_tmp_path = '', error_message = '', updated_at = ?
WHERE idempotency_key = ? AND status IN (?, ?)`,
		SendIdempotencySent, messageID, FormatTime(now),
		key, SendIdempotencySending, SendIdempotencyDeliveredPendingArchive,
	)
	return err
}

func FailSendIdempotency(ctx context.Context, q DBTX, key, errMsg string, now time.Time) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `
UPDATE send_idempotency
SET status = ?, error_message = ?, updated_at = ?
WHERE idempotency_key = ? AND status = ?`,
		SendIdempotencyFailed, errMsg, FormatTime(now), key, SendIdempotencySending,
	)
	return err
}
