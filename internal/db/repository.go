package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullableTimeString(t *time.Time) sql.NullString {
	if t == nil || t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: FormatTime(*t), Valid: true}
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := ParseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ---------- Accounts ----------

// CreateAccount inserts a new account record.
func CreateAccount(ctx context.Context, q DBTX, a *Account) error {
	now := time.Now().UTC()
	if a.ID == "" {
		a.ID = "acc_" + uuid.NewString()
	}
	if a.ProviderType == "" {
		a.ProviderType = "generic"
	}
	if a.IMAPPort == 0 {
		a.IMAPPort = 993
	}
	if a.SMTPPort == 0 {
		a.SMTPPort = 465
	}
	if a.AuthType == "" {
		a.AuthType = "password"
	}
	if a.Sensitivity == "" {
		a.Sensitivity = SensitivityPersonal
	}
	if a.ArchiveTrigger == "" {
		a.ArchiveTrigger = ArchiveTriggerManual
	}
	if a.RemoteRemoveMode == "" {
		a.RemoteRemoveMode = RemoteRemoveModeExpunge
	}
	if a.AllowedFromDomainsJSON == "" {
		a.AllowedFromDomainsJSON = "[]"
	}
	if a.SyncStatus == "" {
		a.SyncStatus = "idle"
	}
	if a.RemoteBindingGen <= 0 {
		a.RemoteBindingGen = 1
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = now
	}

	_, err := q.ExecContext(ctx, `
INSERT INTO accounts (
	id, name, email, provider_type, imap_host, imap_port, smtp_host, smtp_port,
	auth_type, encrypted_credentials, sensitivity, archive_trigger, remote_remove_mode,
	allow_custom_from, allowed_from_domains_json, append_sent_imap,
	uidvalidity, last_uid, sent_uidvalidity, sent_last_uid, remote_binding_gen,
	sync_status, last_sync_at, last_error, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Name, a.Email, a.ProviderType, a.IMAPHost, a.IMAPPort, a.SMTPHost, a.SMTPPort,
		a.AuthType, a.EncryptedCredentials, a.Sensitivity, a.ArchiveTrigger, a.RemoteRemoveMode,
		boolToInt(a.AllowCustomFrom), a.AllowedFromDomainsJSON, boolToInt(a.AppendSentIMAP),
		a.UIDValidity, a.LastUID, a.SentUIDValidity, a.SentLastUID, a.RemoteBindingGen,
		a.SyncStatus, nullableTimeString(a.LastSyncAt), a.LastError,
		FormatTime(a.CreatedAt), FormatTime(a.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("create account %q: %w", a.Name, err)
	}
	return nil
}

// EnsureAccount returns an existing account by name or creates a skeleton record without credentials.
func EnsureAccount(ctx context.Context, q DBTX, skeleton *Account) (*Account, error) {
	existing, err := GetAccountByName(ctx, q, skeleton.Name)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	cp := *skeleton
	if err := CreateAccount(ctx, q, &cp); err != nil {
		return nil, err
	}
	return &cp, nil
}

const accountSelectCols = `
	id, name, email, provider_type, imap_host, imap_port, smtp_host, smtp_port,
	auth_type, encrypted_credentials, sensitivity, archive_trigger, remote_remove_mode,
	allow_custom_from, allowed_from_domains_json, append_sent_imap,
	uidvalidity, last_uid, sent_uidvalidity, sent_last_uid, remote_binding_gen,
	sync_status, last_sync_at, last_error, created_at, updated_at`

func scanAccount(row interface{ Scan(...any) error }) (*Account, error) {
	var a Account
	var allowCustom, appendSent int
	var lastSync sql.NullString
	var createdAt, updatedAt string
	err := row.Scan(
		&a.ID, &a.Name, &a.Email, &a.ProviderType, &a.IMAPHost, &a.IMAPPort, &a.SMTPHost, &a.SMTPPort,
		&a.AuthType, &a.EncryptedCredentials, &a.Sensitivity, &a.ArchiveTrigger, &a.RemoteRemoveMode,
		&allowCustom, &a.AllowedFromDomainsJSON, &appendSent,
		&a.UIDValidity, &a.LastUID, &a.SentUIDValidity, &a.SentLastUID, &a.RemoteBindingGen,
		&a.SyncStatus, &lastSync, &a.LastError, &createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	a.AllowCustomFrom = allowCustom != 0
	a.AppendSentIMAP = appendSent != 0
	if a.LastSyncAt, err = parseNullTime(lastSync); err != nil {
		return nil, err
	}
	if a.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	if a.UpdatedAt, err = ParseTime(updatedAt); err != nil {
		return nil, err
	}
	return &a, nil
}

func GetAccountByID(ctx context.Context, q DBTX, id string) (*Account, error) {
	row := q.QueryRowContext(ctx, `SELECT `+accountSelectCols+` FROM accounts WHERE id = ?`, id)
	return scanAccount(row)
}

func GetAccountByName(ctx context.Context, q DBTX, name string) (*Account, error) {
	row := q.QueryRowContext(ctx, `SELECT `+accountSelectCols+` FROM accounts WHERE name = ?`, name)
	return scanAccount(row)
}

func ListAccounts(ctx context.Context, q DBTX) ([]*Account, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+accountSelectCols+` FROM accounts ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer rows.Close()

	var out []*Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func UpdateAccount(ctx context.Context, q DBTX, a *Account) error {
	a.UpdatedAt = time.Now().UTC()
	if a.RemoteBindingGen <= 0 {
		a.RemoteBindingGen = 1
	}
	res, err := q.ExecContext(ctx, `
UPDATE accounts SET
	name = ?, email = ?, provider_type = ?, imap_host = ?, imap_port = ?, smtp_host = ?, smtp_port = ?,
	auth_type = ?, encrypted_credentials = ?, sensitivity = ?, archive_trigger = ?, remote_remove_mode = ?,
	allow_custom_from = ?, allowed_from_domains_json = ?, append_sent_imap = ?,
	uidvalidity = ?, last_uid = ?, sent_uidvalidity = ?, sent_last_uid = ?, remote_binding_gen = ?,
	sync_status = ?, last_sync_at = ?, last_error = ?, updated_at = ?
WHERE id = ?`,
		a.Name, a.Email, a.ProviderType, a.IMAPHost, a.IMAPPort, a.SMTPHost, a.SMTPPort,
		a.AuthType, a.EncryptedCredentials, a.Sensitivity, a.ArchiveTrigger, a.RemoteRemoveMode,
		boolToInt(a.AllowCustomFrom), a.AllowedFromDomainsJSON, boolToInt(a.AppendSentIMAP),
		a.UIDValidity, a.LastUID, a.SentUIDValidity, a.SentLastUID, a.RemoteBindingGen,
		a.SyncStatus, nullableTimeString(a.LastSyncAt), a.LastError, FormatTime(a.UpdatedAt),
		a.ID,
	)
	if err != nil {
		return fmt.Errorf("update account %q: %w", a.ID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- Account Identities ----------

func CreateIdentity(ctx context.Context, q DBTX, idn *AccountIdentity) error {
	if idn.ID == "" {
		idn.ID = "idn_" + uuid.NewString()
	}
	if idn.CreatedAt.IsZero() {
		idn.CreatedAt = time.Now().UTC()
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO account_identities (id, account_id, email, display_name, reply_to, signature, is_default, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		idn.ID, idn.AccountID, idn.Email, idn.DisplayName, idn.ReplyTo, idn.Signature,
		boolToInt(idn.IsDefault), FormatTime(idn.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("create identity %q: %w", idn.Email, err)
	}
	return nil
}

func ListIdentitiesByAccount(ctx context.Context, q DBTX, accountID string) ([]*AccountIdentity, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, account_id, email, display_name, reply_to, signature, is_default, created_at
FROM account_identities
WHERE account_id = ?
ORDER BY is_default DESC, email ASC`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list identities: %w", err)
	}
	defer rows.Close()

	var out []*AccountIdentity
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
		out = append(out, &idn)
	}
	return out, rows.Err()
}

func DeleteIdentity(ctx context.Context, q DBTX, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM account_identities WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete identity %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- Messages & Attachments ----------

// messageSummarySelectCols omits large text_body and html_body overflow columns
// for message listing and summary search queries.
const messageSummarySelectCols = `
	m.id, m.account_id, m.message_id_header, m.thread_id, m.in_reply_to, m.references_json,
	m.delivered_to, m.x_original_to, m.envelope_to, m.from_json, m.from_text, m.to_json, m.to_text, m.cc_json, m.bcc_json,
	m.subject, m.snippet, m.date_utc, m.received_at,
	m.is_sent, m.is_read, m.is_starred, m.archive_rel_path, m.content_sha256, m.raw_size,
	m.parse_warning, m.state, m.inbox_active, m.imap_mailbox, m.imap_uidvalidity, m.imap_uid,
	m.remote_msg_id, m.remote_binding_gen,
	m.remote_removed_at, m.remote_remove_error, m.remote_remove_attempts,
	m.remote_remove_claim_token, m.remote_remove_claimed_until, m.next_retry_at,
	m.created_at, m.updated_at`

const messageSelectCols = `
	m.id, m.account_id, m.message_id_header, m.thread_id, m.in_reply_to, m.references_json,
	m.delivered_to, m.x_original_to, m.envelope_to, m.from_json, m.from_text, m.to_json, m.to_text, m.cc_json, m.bcc_json,
	m.subject, m.snippet, m.text_body, m.text_body_derived, m.html_body, m.date_utc, m.received_at,
	m.is_sent, m.is_read, m.is_starred, m.archive_rel_path, m.content_sha256, m.raw_size,
	m.parse_warning, m.state, m.inbox_active, m.imap_mailbox, m.imap_uidvalidity, m.imap_uid,
	m.remote_msg_id, m.remote_binding_gen,
	m.remote_removed_at, m.remote_remove_error, m.remote_remove_attempts,
	m.remote_remove_claim_token, m.remote_remove_claimed_until, m.next_retry_at,
	m.created_at, m.updated_at`

func scanMessageSummary(row interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var dateUTC, receivedAt, createdAt, updatedAt string
	var isSent, isRead, isStarred, inboxActive int
	var remoteRemovedAt, claimedUntil, nextRetryAt sql.NullString

	err := row.Scan(
		&m.ID, &m.AccountID, &m.MessageIDHeader, &m.ThreadID, &m.InReplyTo, &m.ReferencesJSON,
		&m.DeliveredTo, &m.XOriginalTo, &m.EnvelopeTo, &m.FromJSON, &m.FromText, &m.ToJSON, &m.ToText, &m.CCJSON, &m.BCCJSON,
		&m.Subject, &m.Snippet, &dateUTC, &receivedAt,
		&isSent, &isRead, &isStarred, &m.ArchiveRelPath, &m.ContentSHA256, &m.RawSize,
		&m.ParseWarning, &m.State, &inboxActive, &m.IMAPMailbox, &m.IMAPUIDValidity, &m.IMAPUID,
		&m.RemoteMsgID, &m.RemoteBindingGen,
		&remoteRemovedAt, &m.RemoteRemoveError, &m.RemoteRemoveAttempts,
		&m.RemoteRemoveClaimToken, &claimedUntil, &nextRetryAt,
		&createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return finalizeScannedMessage(&m, dateUTC, receivedAt, createdAt, updatedAt,
		isSent, isRead, isStarred, inboxActive, remoteRemovedAt, claimedUntil, nextRetryAt)
}

func scanMessage(row interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var dateUTC, receivedAt, createdAt, updatedAt string
	var textBodyDerived, isSent, isRead, isStarred, inboxActive int
	var remoteRemovedAt, claimedUntil, nextRetryAt sql.NullString

	err := row.Scan(
		&m.ID, &m.AccountID, &m.MessageIDHeader, &m.ThreadID, &m.InReplyTo, &m.ReferencesJSON,
		&m.DeliveredTo, &m.XOriginalTo, &m.EnvelopeTo, &m.FromJSON, &m.FromText, &m.ToJSON, &m.ToText, &m.CCJSON, &m.BCCJSON,
		&m.Subject, &m.Snippet, &m.TextBody, &textBodyDerived, &m.HTMLBody, &dateUTC, &receivedAt,
		&isSent, &isRead, &isStarred, &m.ArchiveRelPath, &m.ContentSHA256, &m.RawSize,
		&m.ParseWarning, &m.State, &inboxActive, &m.IMAPMailbox, &m.IMAPUIDValidity, &m.IMAPUID,
		&m.RemoteMsgID, &m.RemoteBindingGen,
		&remoteRemovedAt, &m.RemoteRemoveError, &m.RemoteRemoveAttempts,
		&m.RemoteRemoveClaimToken, &claimedUntil, &nextRetryAt,
		&createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	m.TextBodyDerived = textBodyDerived != 0
	return finalizeScannedMessage(&m, dateUTC, receivedAt, createdAt, updatedAt,
		isSent, isRead, isStarred, inboxActive, remoteRemovedAt, claimedUntil, nextRetryAt)
}

func finalizeScannedMessage(
	m *Message,
	dateUTC, receivedAt, createdAt, updatedAt string,
	isSent, isRead, isStarred, inboxActive int,
	remoteRemovedAt, claimedUntil, nextRetryAt sql.NullString,
) (*Message, error) {
	var err error
	m.IsSent = isSent != 0
	m.IsRead = isRead != 0
	m.IsStarred = isStarred != 0
	m.InboxActive = inboxActive != 0
	if m.DateUTC, err = ParseTime(dateUTC); err != nil {
		return nil, err
	}
	if m.ReceivedAt, err = ParseTime(receivedAt); err != nil {
		return nil, err
	}
	if m.RemoteRemovedAt, err = parseNullTime(remoteRemovedAt); err != nil {
		return nil, err
	}
	if m.RemoteRemoveClaimedUntil, err = parseNullTime(claimedUntil); err != nil {
		return nil, err
	}
	if m.NextRetryAt, err = parseNullTime(nextRetryAt); err != nil {
		return nil, err
	}
	if m.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	if m.UpdatedAt, err = ParseTime(updatedAt); err != nil {
		return nil, err
	}
	return m, nil
}

func InsertMessage(ctx context.Context, q DBTX, m *Message) error {
	now := time.Now().UTC()
	if m.ID == "" {
		m.ID = "msg_" + uuid.NewString()
	}
	if m.ReferencesJSON == "" {
		m.ReferencesJSON = "[]"
	}
	if m.FromJSON == "" {
		m.FromJSON = "[]"
	}
	if m.ToJSON == "" {
		m.ToJSON = "[]"
	}
	if m.CCJSON == "" {
		m.CCJSON = "[]"
	}
	if m.BCCJSON == "" {
		m.BCCJSON = "[]"
	}
	if m.DateUTC.IsZero() {
		m.DateUTC = now
	}
	if m.ReceivedAt.IsZero() {
		m.ReceivedAt = now
	}
	if m.State == "" {
		m.State = StateArchivedLocal
	}
	if m.RemoteBindingGen <= 0 {
		m.RemoteBindingGen = 1
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = now
	}

	_, err := q.ExecContext(ctx, `
INSERT INTO messages (
	id, account_id, message_id_header, thread_id, in_reply_to, references_json,
	delivered_to, x_original_to, envelope_to, from_json, from_text, to_json, to_text, cc_json, bcc_json,
	subject, snippet, text_body, text_body_derived, html_body, date_utc, received_at,
	is_sent, is_read, is_starred, archive_rel_path, content_sha256, raw_size,
	parse_warning, state, inbox_active, imap_mailbox, imap_uidvalidity, imap_uid,
	remote_msg_id, remote_binding_gen,
	remote_removed_at, remote_remove_error, remote_remove_attempts,
	remote_remove_claim_token, remote_remove_claimed_until, next_retry_at,
	created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.AccountID, m.MessageIDHeader, m.ThreadID, m.InReplyTo, m.ReferencesJSON,
		m.DeliveredTo, m.XOriginalTo, m.EnvelopeTo, m.FromJSON, m.FromText, m.ToJSON, m.ToText, m.CCJSON, m.BCCJSON,
		m.Subject, m.Snippet, m.TextBody, boolToInt(m.TextBodyDerived), m.HTMLBody, FormatTime(m.DateUTC), FormatTime(m.ReceivedAt),
		boolToInt(m.IsSent), boolToInt(m.IsRead), boolToInt(m.IsStarred), m.ArchiveRelPath, m.ContentSHA256, m.RawSize,
		m.ParseWarning, m.State, boolToInt(m.InboxActive), m.IMAPMailbox, m.IMAPUIDValidity, m.IMAPUID,
		m.RemoteMsgID, m.RemoteBindingGen,
		nullableTimeString(m.RemoteRemovedAt), m.RemoteRemoveError, m.RemoteRemoveAttempts,
		m.RemoteRemoveClaimToken, nullableTimeString(m.RemoteRemoveClaimedUntil), nullableTimeString(m.NextRetryAt),
		FormatTime(m.CreatedAt), FormatTime(m.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert message %q: %w", m.ID, err)
	}
	return nil
}

func InsertAttachments(ctx context.Context, q DBTX, messageID string, atts []*Attachment) error {
	for _, att := range atts {
		if att.ID == "" {
			att.ID = "att_" + uuid.NewString()
		}
		att.MessageID = messageID
		if att.ContentType == "" {
			att.ContentType = "application/octet-stream"
		}
		_, err := q.ExecContext(ctx, `
INSERT INTO attachments (id, message_id, part_id, filename, content_type, size, content_id, is_inline)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			att.ID, att.MessageID, att.PartID, att.Filename, att.ContentType, att.Size, att.ContentID, boolToInt(att.IsInline),
		)
		if err != nil {
			return fmt.Errorf("insert attachment %q: %w", att.Filename, err)
		}
	}
	return nil
}

func ListAttachmentsByMessage(ctx context.Context, q DBTX, messageID string) ([]*Attachment, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, message_id, part_id, filename, content_type, size, content_id, is_inline
FROM attachments
WHERE message_id = ?
ORDER BY part_id ASC, id ASC`, messageID)
	if err != nil {
		return nil, fmt.Errorf("list attachments: %w", err)
	}
	defer rows.Close()

	var out []*Attachment
	for rows.Next() {
		var a Attachment
		var isInline int
		if err := rows.Scan(&a.ID, &a.MessageID, &a.PartID, &a.Filename, &a.ContentType, &a.Size, &a.ContentID, &isInline); err != nil {
			return nil, err
		}
		a.IsInline = isInline != 0
		out = append(out, &a)
	}
	return out, rows.Err()
}

func GetMessageByID(ctx context.Context, q DBTX, id string) (*Message, error) {
	row := q.QueryRowContext(ctx, `SELECT `+messageSelectCols+` FROM messages m WHERE m.id = ?`, id)
	return scanMessage(row)
}

// Level-1 dedup: IMAP sync cursor (account_id, imap_mailbox, imap_uidvalidity, imap_uid).
func FindMessageByIMAPCursor(ctx context.Context, q DBTX, accountID, mailbox string, uidValidity, uid int64) (*Message, error) {
	if accountID == "" || mailbox == "" || uid <= 0 {
		return nil, ErrNotFound
	}
	row := q.QueryRowContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.account_id = ? AND m.imap_mailbox = ? AND m.imap_uidvalidity = ? AND m.imap_uid = ?
LIMIT 1`, accountID, mailbox, uidValidity, uid)
	return scanMessage(row)
}

// Level-2 dedup: exact content SHA-256 within the same account.
func FindMessageByAccountSHA256(ctx context.Context, q DBTX, accountID, sha256 string) (*Message, error) {
	if accountID == "" || sha256 == "" {
		return nil, ErrNotFound
	}
	row := q.QueryRowContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.account_id = ? AND m.content_sha256 = ?
LIMIT 1`, accountID, sha256)
	return scanMessage(row)
}

// Cross-account content SHA-256 lookup (used when matching shared collections like Collect).
func FindMessageBySHA256(ctx context.Context, q DBTX, sha256 string) (*Message, error) {
	if sha256 == "" {
		return nil, ErrNotFound
	}
	row := q.QueryRowContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.content_sha256 = ?
ORDER BY m.created_at ASC
LIMIT 1`, sha256)
	return scanMessage(row)
}

// Level-3 dedup: RFC 5322 Message-ID header (scoped by accountID when non-empty, else global).
func FindMessageByMessageIDHeader(ctx context.Context, q DBTX, accountID, messageIDHeader string) (*Message, error) {
	if strings.TrimSpace(messageIDHeader) == "" {
		return nil, ErrNotFound
	}
	if accountID != "" {
		row := q.QueryRowContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.account_id = ? AND m.message_id_header = ?
ORDER BY m.created_at ASC
LIMIT 1`, accountID, messageIDHeader)
		return scanMessage(row)
	}
	row := q.QueryRowContext(ctx, `
SELECT `+messageSelectCols+`
FROM messages m
WHERE m.message_id_header = ?
ORDER BY m.created_at ASC
LIMIT 1`, messageIDHeader)
	return scanMessage(row)
}

// BackfillRemoteMsgID only fills an empty ID for the same remote binding and UID.
func BackfillRemoteMsgID(ctx context.Context, q DBTX, m *Message, remoteID string) error {
	res, err := q.ExecContext(ctx, `
UPDATE messages SET remote_msg_id = ?, updated_at = ?
WHERE id = ? AND account_id = ? AND remote_binding_gen = ? AND trim(remote_msg_id) = ''
  AND imap_mailbox = ? AND imap_uidvalidity = ? AND imap_uid = ?`,
		remoteID, FormatTime(time.Now()), m.ID, m.AccountID, m.RemoteBindingGen,
		m.IMAPMailbox, m.IMAPUIDValidity, m.IMAPUID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func UpdateMessageFlags(ctx context.Context, q DBTX, id string, isRead, isStarred bool) error {
	res, err := q.ExecContext(ctx, `
UPDATE messages SET is_read = ?, is_starred = ?, updated_at = ? WHERE id = ?`,
		boolToInt(isRead), boolToInt(isStarred), FormatTime(time.Now()), id,
	)
	if err != nil {
		return fmt.Errorf("update message flags: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func UpdateMessageContent(ctx context.Context, q DBTX, id, subject, textBody string) error {
	res, err := q.ExecContext(ctx, `
UPDATE messages SET subject = ?, text_body = ?, updated_at = ? WHERE id = ?`,
		subject, textBody, FormatTime(time.Now()), id,
	)
	if err != nil {
		return fmt.Errorf("update message content: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListDateReparseCandidates returns archived messages whose parse_warning contains "unparseable Date header".
func ListDateReparseCandidates(ctx context.Context, q DBTX) ([]DateReparseCandidate, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, archive_rel_path, content_sha256, raw_size, date_utc, parse_warning
FROM messages
WHERE parse_warning LIKE '%unparseable Date header%'
ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list date reparse candidates: %w", err)
	}
	defer rows.Close()

	var out []DateReparseCandidate
	for rows.Next() {
		var c DateReparseCandidate
		if err := rows.Scan(
			&c.ID,
			&c.ArchiveRelPath,
			&c.ContentSHA256,
			&c.RawSize,
			&c.DateUTCRaw,
			&c.ParseWarning,
		); err != nil {
			return nil, fmt.Errorf("scan date reparse candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListHTMLOnlyBackfillCandidates returns historical messages whose text_body is empty
// while html_body is non-empty, ordered deterministically by id.
func ListHTMLOnlyBackfillCandidates(ctx context.Context, q DBTX) ([]FTSBackfillCandidate, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, archive_rel_path, content_sha256, raw_size, snippet
FROM messages
WHERE text_body = '' AND html_body != ''
ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list html-only backfill candidates: %w", err)
	}
	defer rows.Close()

	var out []FTSBackfillCandidate
	for rows.Next() {
		var c FTSBackfillCandidate
		if err := rows.Scan(&c.ID, &c.ArchiveRelPath, &c.ContentSHA256, &c.RawSize, &c.Snippet); err != nil {
			return nil, fmt.Errorf("scan html-only backfill candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateMessageTextBodyAndSnippet updates text_body, text_body_derived (and snippet when
// snippet is non-empty), triggering messages_au to synchronize messages_fts.
func UpdateMessageTextBodyAndSnippet(ctx context.Context, q DBTX, id, textBody, snippet string, textBodyDerived bool, updatedAt time.Time) error {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	res, err := q.ExecContext(ctx, `
UPDATE messages
SET text_body = ?,
    text_body_derived = ?,
    snippet = CASE WHEN ? != '' THEN ? ELSE snippet END,
    updated_at = ?
WHERE id = ?`,
		textBody, boolToInt(textBodyDerived), snippet, snippet, FormatTime(updatedAt), id,
	)
	if err != nil {
		return fmt.Errorf("update message text_body %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RebuildMessagesFTS executes SQLite FTS5 'rebuild' on messages_fts so the external-content
// trigram index matches messages completely.
func RebuildMessagesFTS(ctx context.Context, q DBTX) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO messages_fts(messages_fts) VALUES ('rebuild')`); err != nil {
		return fmt.Errorf("rebuild messages_fts: %w", err)
	}
	return nil
}

// UpdateMessageDateAndWarning updates only date_utc, parse_warning, and updated_at for a message,
// avoiding unnecessary FTS5 trigger churn on subject/from/to/body columns.
func UpdateMessageDateAndWarning(ctx context.Context, q DBTX, id string, dateUTC time.Time, parseWarning string, updatedAt time.Time) error {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	res, err := q.ExecContext(ctx, `
UPDATE messages
SET date_utc = ?, parse_warning = ?, updated_at = ?
WHERE id = ?`,
		FormatTime(dateUTC), parseWarning, FormatTime(updatedAt), id,
	)
	if err != nil {
		return fmt.Errorf("update message date and warning %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func DeleteMessage(ctx context.Context, q DBTX, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete message: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func quoteFTS5Literal(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func buildSearchWhere(f SearchFilter) (string, []any) {
	var (
		clauses []string
		args    []any
	)

	if f.AccountID != "" {
		clauses = append(clauses, `m.account_id = ?`)
		args = append(args, f.AccountID)
	}
	if len(f.AllowedAccountIDs) > 0 {
		placeholders := make([]string, len(f.AllowedAccountIDs))
		for i, aid := range f.AllowedAccountIDs {
			placeholders[i] = "?"
			args = append(args, aid)
		}
		clauses = append(clauses, `m.account_id IN (`+strings.Join(placeholders, ",")+`)`)
	}
	if f.AccountName != "" {
		clauses = append(clauses, `EXISTS (
			SELECT 1 FROM accounts acc
			WHERE acc.id = m.account_id
			  AND (LOWER(acc.name) = LOWER(?) OR LOWER(acc.email) = LOWER(?) OR acc.id = ?)
		)`)
		args = append(args, f.AccountName, f.AccountName, f.AccountName)
	}
	if f.From != "" {
		pat := "%" + escapeLike(strings.TrimSpace(f.From)) + "%"
		clauses = append(clauses, `LOWER(m.from_text) LIKE LOWER(?) ESCAPE '\'`)
		args = append(args, pat)
	}
	if f.To != "" {
		pat := "%" + escapeLike(strings.TrimSpace(f.To)) + "%"
		clauses = append(clauses, `(LOWER(m.to_text) LIKE LOWER(?) ESCAPE '\' OR LOWER(m.delivered_to) LIKE LOWER(?) ESCAPE '\')`)
		args = append(args, pat, pat)
	}
	if f.State != "" {
		clauses = append(clauses, `m.state = ?`)
		args = append(args, f.State)
	}
	if f.InboxOnly {
		clauses = append(clauses, `m.inbox_active = 1`)
	}
	if f.StarredOnly {
		clauses = append(clauses, `m.is_starred = 1`)
	}
	if f.SentOnly {
		clauses = append(clauses, `m.is_sent = 1`)
	} else if f.IsSent != nil {
		clauses = append(clauses, `m.is_sent = ?`)
		args = append(args, boolToInt(*f.IsSent))
	}
	if f.LegacyTempOnly {
		clauses = append(clauses, `m.archive_rel_path LIKE 'archive/_legacy_temp/%'`)
	} else if f.ExcludeLegacyTemp {
		clauses = append(clauses, `m.archive_rel_path NOT LIKE 'archive/_legacy_temp/%'`)
	}
	if f.HasAttachment {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM attachments a WHERE a.message_id = m.id)`)
	}
	if f.FolderPath != "" {
		clauses = append(clauses, `EXISTS (
			SELECT 1 FROM folder_items fi
			JOIN folders fl ON fl.id = fi.folder_id
			WHERE fi.message_id = m.id AND fl.path = ?
		)`)
		args = append(args, f.FolderPath)
	}
	if f.Month != "" {
		if tStart, err := time.Parse("2006-01", strings.TrimSpace(f.Month)); err == nil {
			tEnd := tStart.AddDate(0, 1, 0)
			clauses = append(clauses, `m.date_utc >= ? AND m.date_utc < ?`)
			args = append(args, FormatTime(tStart), FormatTime(tEnd))
		}
	}
	if f.After != nil && !f.After.IsZero() {
		clauses = append(clauses, `m.date_utc >= ?`)
		args = append(args, FormatTime(*f.After))
	}
	if f.Before != nil && !f.Before.IsZero() {
		clauses = append(clauses, `m.date_utc < ?`)
		args = append(args, FormatTime(*f.Before))
	}

	if trimmed := strings.TrimSpace(f.Query); trimmed != "" {
		terms := strings.Fields(trimmed)
		var ftsTerms []string
		var shortTerms []string
		for _, term := range terms {
			if utf8.RuneCountInString(term) >= 3 {
				ftsTerms = append(ftsTerms, quoteFTS5Literal(term))
			} else {
				shortTerms = append(shortTerms, term)
			}
		}
		if len(ftsTerms) > 0 {
			clauses = append(clauses, `m.rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)`)
			args = append(args, strings.Join(ftsTerms, " "))
		}
		for _, st := range shortTerms {
			pat := "%" + escapeLike(st) + "%"
			clauses = append(clauses, `(
				LOWER(m.subject) LIKE LOWER(?) ESCAPE '\' OR
				LOWER(m.from_text) LIKE LOWER(?) ESCAPE '\' OR
				LOWER(m.to_text) LIKE LOWER(?) ESCAPE '\' OR
				LOWER(m.text_body) LIKE LOWER(?) ESCAPE '\'
			)`)
			args = append(args, pat, pat, pat, pat)
		}
	}

	if len(clauses) == 0 {
		return "", args
	}
	return ` WHERE ` + strings.Join(clauses, " AND "), args
}

// SearchMessages performs hybrid search: terms with >= 3 Unicode characters use SQLite FTS5
// trigram matching, while 1–2 character short queries automatically fall back to LIKE substring matching.
// It projects summary columns only (omitting text_body and html_body) to avoid reading large overflow pages.
func SearchMessages(ctx context.Context, q DBTX, f SearchFilter) ([]*Message, error) {
	whereSQL, args := buildSearchWhere(f)
	query := `SELECT ` + messageSummarySelectCols + ` FROM messages m` + whereSQL + ` ORDER BY m.date_utc DESC, m.id DESC`

	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	query += ` LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	defer rows.Close()

	var out []*Message
	for rows.Next() {
		m, err := scanMessageSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CountSearchMessages returns the total number of messages matching f (ignoring Limit/Offset).
func CountSearchMessages(ctx context.Context, q DBTX, f SearchFilter) (int, error) {
	whereSQL, args := buildSearchWhere(f)
	var total int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages m`+whereSQL, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count search messages: %w", err)
	}
	return total, nil
}

// ---------- Folders & Folder Items ----------

// CleanFolderPath normalizes a logical folder path using forward slashes and rejects traversal.
func CleanFolderPath(p string) (string, error) {
	p = strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	p = strings.Trim(p, "/")
	if p == "" {
		return "", errors.New("folder path must not be empty")
	}
	parts := strings.Split(p, "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid folder path segment in %q", p)
		}
		cleaned = append(cleaned, seg)
	}
	return strings.Join(cleaned, "/"), nil
}

// EnsureFolder idempotently creates a folder (and any missing parent folders) by normalized path.
func EnsureFolder(ctx context.Context, q DBTX, rawPath, kind string) (*Folder, error) {
	cleanPath, err := CleanFolderPath(rawPath)
	if err != nil {
		return nil, err
	}
	if kind == "" {
		kind = FolderKindCollection
	}

	if existing, err := GetFolderByPath(ctx, q, cleanPath); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	parent := path.Dir(cleanPath)
	if parent == "." {
		parent = ""
	}
	if parent != "" {
		if _, err := EnsureFolder(ctx, q, parent, kind); err != nil {
			return nil, err
		}
	}

	f := &Folder{
		ID:         "fld_" + uuid.NewString(),
		Path:       cleanPath,
		Kind:       kind,
		ParentPath: parent,
		CreatedAt:  time.Now().UTC(),
	}
	_, err = q.ExecContext(ctx, `
INSERT INTO folders (id, path, kind, parent_path, created_at)
VALUES (?, ?, ?, ?, ?)`,
		f.ID, f.Path, f.Kind, f.ParentPath, FormatTime(f.CreatedAt),
	)
	if err != nil {
		// Handle concurrent creation race gracefully.
		if existing, gerr := GetFolderByPath(ctx, q, cleanPath); gerr == nil {
			return existing, nil
		}
		return nil, fmt.Errorf("create folder %q: %w", cleanPath, err)
	}
	return f, nil
}

func GetFolderByPath(ctx context.Context, q DBTX, rawPath string) (*Folder, error) {
	cleanPath, err := CleanFolderPath(rawPath)
	if err != nil {
		return nil, err
	}
	row := q.QueryRowContext(ctx, `SELECT id, path, kind, parent_path, created_at FROM folders WHERE path = ?`, cleanPath)
	var f Folder
	var ts string
	if err := row.Scan(&f.ID, &f.Path, &f.Kind, &f.ParentPath, &ts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if f.CreatedAt, err = ParseTime(ts); err != nil {
		return nil, err
	}
	return &f, nil
}

func ListFolders(ctx context.Context, q DBTX) ([]*Folder, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, path, kind, parent_path, created_at FROM folders ORDER BY path ASC`)
	if err != nil {
		return nil, fmt.Errorf("list folders: %w", err)
	}
	defer rows.Close()

	var out []*Folder
	for rows.Next() {
		var f Folder
		var ts string
		if err := rows.Scan(&f.ID, &f.Path, &f.Kind, &f.ParentPath, &ts); err != nil {
			return nil, err
		}
		var err error
		if f.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, &f)
	}
	return out, rows.Err()
}

func UpsertFolderItem(ctx context.Context, q DBTX, item *FolderItem) error {
	if item.CopiedAt.IsZero() {
		item.CopiedAt = time.Now().UTC()
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO folder_items (folder_id, message_id, collection_rel_path, copied_at, note)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(folder_id, message_id) DO UPDATE SET
	collection_rel_path = excluded.collection_rel_path,
	note = CASE WHEN excluded.note != '' THEN excluded.note ELSE folder_items.note END`,
		item.FolderID, item.MessageID, item.CollectionRelPath, FormatTime(item.CopiedAt), item.Note,
	)
	if err != nil {
		return fmt.Errorf("upsert folder_item: %w", err)
	}
	return nil
}

func GetFolderItem(ctx context.Context, q DBTX, folderID, messageID string) (*FolderItem, error) {
	row := q.QueryRowContext(ctx, `
SELECT folder_id, message_id, collection_rel_path, copied_at, note
FROM folder_items
WHERE folder_id = ? AND message_id = ?`, folderID, messageID)
	var item FolderItem
	var ts string
	if err := row.Scan(&item.FolderID, &item.MessageID, &item.CollectionRelPath, &ts, &item.Note); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var err error
	if item.CopiedAt, err = ParseTime(ts); err != nil {
		return nil, err
	}
	return &item, nil
}

func DeleteFolderItem(ctx context.Context, q DBTX, folderID, messageID string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM folder_items WHERE folder_id = ? AND message_id = ?`, folderID, messageID)
	if err != nil {
		return fmt.Errorf("delete folder_item: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func ListFoldersForMessage(ctx context.Context, q DBTX, messageID string) ([]*Folder, error) {
	rows, err := q.QueryContext(ctx, `
SELECT fl.id, fl.path, fl.kind, fl.parent_path, fl.created_at
FROM folder_items fi
JOIN folders fl ON fl.id = fi.folder_id
WHERE fi.message_id = ?
ORDER BY fl.path ASC`, messageID)
	if err != nil {
		return nil, fmt.Errorf("list folders for message: %w", err)
	}
	defer rows.Close()

	var out []*Folder
	for rows.Next() {
		var f Folder
		var ts string
		if err := rows.Scan(&f.ID, &f.Path, &f.Kind, &f.ParentPath, &ts); err != nil {
			return nil, err
		}
		var err error
		if f.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, &f)
	}
	return out, rows.Err()
}

// ---------- Triage Rules ----------

func CreateTriageRule(ctx context.Context, q DBTX, r *TriageRule) error {
	if r.ID == "" {
		r.ID = "rule_" + uuid.NewString()
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO triage_rules (
	id, name, enabled, priority, account_id, match_from, match_to, match_subject,
	action_copy_folder_path, action_auto_archive, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, boolToInt(r.Enabled), r.Priority, r.AccountID,
		r.MatchFrom, r.MatchTo, r.MatchSubject,
		r.ActionCopyFolderPath, boolToInt(r.ActionAutoArchive), FormatTime(r.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("create triage rule %q: %w", r.Name, err)
	}
	return nil
}

func ListEnabledTriageRules(ctx context.Context, q DBTX, accountID string) ([]*TriageRule, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, name, enabled, priority, account_id, match_from, match_to, match_subject,
       action_copy_folder_path, action_auto_archive, created_at
FROM triage_rules
WHERE enabled = 1 AND (account_id = '' OR account_id = ?)
ORDER BY priority ASC, created_at ASC`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list enabled triage rules: %w", err)
	}
	defer rows.Close()

	var out []*TriageRule
	for rows.Next() {
		var r TriageRule
		var enabled, autoArch int
		var ts string
		if err := rows.Scan(
			&r.ID, &r.Name, &enabled, &r.Priority, &r.AccountID,
			&r.MatchFrom, &r.MatchTo, &r.MatchSubject,
			&r.ActionCopyFolderPath, &autoArch, &ts,
		); err != nil {
			return nil, err
		}
		r.Enabled = enabled != 0
		r.ActionAutoArchive = autoArch != 0
		var err error
		if r.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// ---------- Webhook Subscriptions & Outbox Deliveries ----------

const webhookSubscriptionSelectCols = `
	id, name, url, encrypted_secret, enabled, events_json,
	account_filter_json, account_exclude_json, folder_filter_json, keyword_filter,
	body_mode, include_work_accounts, work_body_mode, target_type, scmax_tags_json, created_at, updated_at`

func scanWebhookSubscription(row interface{ Scan(...any) error }) (*WebhookSubscription, error) {
	var sub WebhookSubscription
	var enabled, includeWork int
	var createdAt, updatedAt string
	if err := row.Scan(
		&sub.ID, &sub.Name, &sub.URL, &sub.EncryptedSecret, &enabled,
		&sub.EventsJSON, &sub.AccountFilterJSON, &sub.AccountExcludeJSON,
		&sub.FolderFilterJSON, &sub.KeywordFilter,
		&sub.BodyMode, &includeWork, &sub.WorkBodyMode, &sub.TargetType, &sub.SCMaxTagsJSON,
		&createdAt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	sub.Enabled = enabled != 0
	sub.IncludeWorkAccounts = includeWork != 0
	setWebhookTargetDefaults(&sub)
	if sub.WorkBodyMode == "" {
		sub.WorkBodyMode = WebhookBodyModeMetadataOnly
	}
	var err error
	if sub.CreatedAt, err = ParseTime(createdAt); err != nil {
		return nil, err
	}
	if sub.UpdatedAt, err = ParseTime(updatedAt); err != nil {
		return nil, err
	}
	return &sub, nil
}

const webhookDeliverySelectCols = `
	id, subscription_id, event_id, event_type, message_id, account_id, payload_json,
	status, attempts, last_status_code, last_error, last_response_body,
	claim_token, claimed_until, next_retry_at, delivered_at, created_at, updated_at`

func scanWebhookDelivery(row interface{ Scan(...any) error }) (*WebhookDelivery, error) {
	var d WebhookDelivery
	var claimedUntil, nextRetry, delivered sql.NullString
	var createdAt, updatedAt string
	if err := row.Scan(
		&d.ID, &d.SubscriptionID, &d.EventID, &d.EventType, &d.MessageID, &d.AccountID, &d.PayloadJSON,
		&d.Status, &d.Attempts, &d.LastStatusCode, &d.LastError, &d.LastResponseBody,
		&d.ClaimToken, &claimedUntil, &nextRetry, &delivered,
		&createdAt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var err error
	if d.ClaimedUntil, err = parseNullTime(claimedUntil); err != nil {
		return nil, err
	}
	if d.NextRetryAt, err = parseNullTime(nextRetry); err != nil {
		return nil, err
	}
	if d.DeliveredAt, err = parseNullTime(delivered); err != nil {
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

func setWebhookTargetDefaults(sub *WebhookSubscription) {
	if sub.TargetType == "" {
		sub.TargetType = WebhookTargetTypeGeneric
	}
	if sub.SCMaxTagsJSON == "" {
		sub.SCMaxTagsJSON = `[]`
	}
}

func CreateWebhookSubscription(ctx context.Context, q DBTX, sub *WebhookSubscription) error {
	setWebhookTargetDefaults(sub)
	now := time.Now().UTC()
	if sub.ID == "" {
		sub.ID = "whsub_" + uuid.NewString()
	}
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
	if sub.CreatedAt.IsZero() {
		sub.CreatedAt = now
	}
	if sub.UpdatedAt.IsZero() {
		sub.UpdatedAt = now
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO webhook_subscriptions (
	id, name, url, encrypted_secret, enabled, events_json,
	account_filter_json, account_exclude_json, folder_filter_json, keyword_filter,
	body_mode, include_work_accounts, work_body_mode, target_type, scmax_tags_json, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sub.ID, sub.Name, sub.URL, sub.EncryptedSecret, boolToInt(sub.Enabled),
		sub.EventsJSON, sub.AccountFilterJSON, sub.AccountExcludeJSON, sub.FolderFilterJSON, sub.KeywordFilter,
		sub.BodyMode, boolToInt(sub.IncludeWorkAccounts), sub.WorkBodyMode, sub.TargetType, sub.SCMaxTagsJSON,
		FormatTime(sub.CreatedAt), FormatTime(sub.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("create webhook subscription %q: %w", sub.Name, err)
	}
	return nil
}

func ListEnabledWebhookSubscriptions(ctx context.Context, q DBTX) ([]*WebhookSubscription, error) {
	rows, err := q.QueryContext(ctx, `
SELECT `+webhookSubscriptionSelectCols+`
FROM webhook_subscriptions
WHERE enabled = 1
ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list webhook subscriptions: %w", err)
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

func InsertWebhookDelivery(ctx context.Context, q DBTX, d *WebhookDelivery) error {
	now := time.Now().UTC()
	if d.ID == "" {
		d.ID = "whdel_" + uuid.NewString()
	}
	if d.EventID == "" {
		d.EventID = "evt_" + uuid.NewString()
	}
	if d.Status == "" {
		d.Status = DeliveryStatusPending
	}
	if d.NextRetryAt == nil {
		t := now
		d.NextRetryAt = &t
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	if d.UpdatedAt.IsZero() {
		d.UpdatedAt = now
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO webhook_deliveries (
	id, subscription_id, event_id, event_type, message_id, account_id, payload_json,
	status, attempts, last_status_code, last_error, last_response_body,
	claim_token, claimed_until, next_retry_at, delivered_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.SubscriptionID, d.EventID, d.EventType, d.MessageID, d.AccountID, d.PayloadJSON,
		d.Status, d.Attempts, d.LastStatusCode, d.LastError, d.LastResponseBody,
		d.ClaimToken, nullableTimeString(d.ClaimedUntil),
		nullableTimeString(d.NextRetryAt), nullableTimeString(d.DeliveredAt),
		FormatTime(d.CreatedAt), FormatTime(d.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert webhook delivery: %w", err)
	}
	return nil
}

func ListWebhookDeliveries(ctx context.Context, q DBTX, eventType string) ([]*WebhookDelivery, error) {
	query := `SELECT ` + webhookDeliverySelectCols + ` FROM webhook_deliveries`
	var args []any
	if eventType != "" {
		query += ` WHERE event_type = ?`
		args = append(args, eventType)
	}
	query += ` ORDER BY created_at ASC, rowid ASC`

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list webhook deliveries: %w", err)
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
