package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/crypto"
)

// ---------- Account Extensions ----------

// DeleteAccount removes an account record from SQLite (callers must verify zero messages first).
func DeleteAccount(ctx context.Context, q DBTX, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete account %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// CountMessagesByAccount returns the total number of archived/active messages owned by accountID.
func CountMessagesByAccount(ctx context.Context, q DBTX, accountID string) (int, error) {
	var cnt int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE account_id = ?`, accountID).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count messages for account %q: %w", accountID, err)
	}
	return cnt, nil
}

// DisableAndClearAccountCredentials stops synchronization and clears stored credentials while
// preserving the account shell, all archived messages, FTS5 entries, attachments, and folder_items.
func DisableAndClearAccountCredentials(ctx context.Context, s *Store, accountID string, cipher *crypto.Cipher) (*Account, error) {
	var out *Account
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		// Retain a non-default login binding, never a password or OAuth token.
		acc, err := GetAccountByID(ctx, tx, accountID)
		if err != nil {
			return err
		}
		binding := ""
		if cipher != nil && acc.AuthType == "password" && acc.EncryptedCredentials != "" {
			if creds, err := cipher.DecryptCredentials(acc.EncryptedCredentials); err == nil && creds.Username != "" && creds.Username != acc.Email {
				binding, err = cipher.EncryptCredentials(&crypto.AccountCredentials{Username: creds.Username})
				if err != nil {
					return err
				}
			}
		}
		res, err := tx.ExecContext(ctx, `
UPDATE accounts
SET encrypted_credentials = ?, sync_status = 'disabled', last_error = '', updated_at = ?
WHERE id = ?`, binding, FormatTime(time.Now()), accountID)
		if err != nil {
			return fmt.Errorf("disable account %q: %w", accountID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_states WHERE account_id = ?`, accountID); err != nil {
			return fmt.Errorf("clear oauth states for disabled account %q: %w", accountID, err)
		}
		out, err = GetAccountByID(ctx, tx, accountID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateAccountSyncState atomically updates only IMAP cursor & sync status columns without clobbering credentials or config.
func UpdateAccountSyncState(ctx context.Context, q DBTX, id string, uidValidity, lastUID, sentUIDValidity, sentLastUID int64, status string, lastSyncAt *time.Time, lastError string) error {
	res, err := q.ExecContext(ctx, `
UPDATE accounts
SET uidvalidity = ?, last_uid = ?, sent_uidvalidity = ?, sent_last_uid = ?,
    sync_status = ?, last_sync_at = ?, last_error = ?, updated_at = ?
WHERE id = ?`,
		uidValidity, lastUID, sentUIDValidity, sentLastUID,
		status, nullableTimeString(lastSyncAt), lastError, FormatTime(time.Now()),
		id,
	)
	if err != nil {
		return fmt.Errorf("update account sync state %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateAccountSyncCursor atomically advances IMAP UID cursors and last_sync_at without
// altering sync_status or last_error (preserving auth_error state across partial progress).
func UpdateAccountSyncCursor(ctx context.Context, q DBTX, id string, uidValidity, lastUID, sentUIDValidity, sentLastUID int64, lastSyncAt *time.Time) error {
	res, err := q.ExecContext(ctx, `
UPDATE accounts
SET uidvalidity = ?, last_uid = ?, sent_uidvalidity = ?, sent_last_uid = ?,
    last_sync_at = ?, updated_at = ?
WHERE id = ?`,
		uidValidity, lastUID, sentUIDValidity, sentLastUID,
		nullableTimeString(lastSyncAt), FormatTime(time.Now()),
		id,
	)
	if err != nil {
		return fmt.Errorf("update account sync cursor %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateAccountStatus atomically updates sync_status and last_error without touching credentials or UID cursors.
func UpdateAccountStatus(ctx context.Context, q DBTX, id, status, lastError string) error {
	res, err := q.ExecContext(ctx, `
UPDATE accounts
SET sync_status = ?, last_error = ?, updated_at = ?
WHERE id = ?`,
		status, lastError, FormatTime(time.Now()), id,
	)
	if err != nil {
		return fmt.Errorf("update account status %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateAccountCredentials atomically updates encrypted credentials (and optionally email / status) without touching UID cursors.
func UpdateAccountCredentials(ctx context.Context, q DBTX, id, email, authType, encryptedCreds, status, lastError string) error {
	res, err := q.ExecContext(ctx, `
UPDATE accounts
SET email = CASE WHEN ? != '' THEN ? ELSE email END,
    auth_type = CASE WHEN ? != '' THEN ? ELSE auth_type END,
    encrypted_credentials = ?,
    sync_status = ?,
    last_error = ?,
    updated_at = ?
WHERE id = ?`,
		email, email,
		authType, authType,
		encryptedCreds, status, lastError, FormatTime(time.Now()), id,
	)
	if err != nil {
		return fmt.Errorf("update account credentials %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- OAuth States (Schema v2) ----------

func CreateOAuthState(ctx context.Context, q DBTX, st *OAuthState) error {
	now := time.Now().UTC()
	if st.CreatedAt.IsZero() {
		st.CreatedAt = now
	}
	_, err := q.ExecContext(ctx, `
INSERT INTO oauth_states (state, account_id, provider, code_verifier, redirect_uri, return_base_url, expires_at, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		st.State, st.AccountID, st.Provider, st.CodeVerifier, st.RedirectURI, st.ReturnBaseURL,
		FormatTime(st.ExpiresAt), FormatTime(st.CreatedAt),
	)
	if err != nil {
		return fmt.Errorf("create oauth state: %w", err)
	}
	return nil
}

// ConsumeOAuthState atomically reads and deletes a single-use OAuth state record.
func ConsumeOAuthState(ctx context.Context, s *Store, state string) (*OAuthState, error) {
	if strings.TrimSpace(state) == "" {
		return nil, ErrNotFound
	}
	var out *OAuthState
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
SELECT state, account_id, provider, code_verifier, redirect_uri, return_base_url, expires_at, created_at
FROM oauth_states
WHERE state = ?`, state)
		var st OAuthState
		var expStr, createdStr string
		if err := row.Scan(&st.State, &st.AccountID, &st.Provider, &st.CodeVerifier, &st.RedirectURI, &st.ReturnBaseURL, &expStr, &createdStr); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var err error
		if st.ExpiresAt, err = ParseTime(expStr); err != nil {
			return err
		}
		if st.CreatedAt, err = ParseTime(createdStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_states WHERE state = ?`, state); err != nil {
			return err
		}
		out = &st
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func DeleteExpiredOAuthStates(ctx context.Context, q DBTX, now time.Time) error {
	_, err := q.ExecContext(ctx, `DELETE FROM oauth_states WHERE expires_at <= ?`, FormatTime(now))
	return err
}

// ---------- Message / Thread / Attachment Extensions ----------

func ListMessagesByThread(ctx context.Context, q DBTX, threadID string) ([]*Message, error) {
	if strings.TrimSpace(threadID) == "" {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `
SELECT `+messageSummarySelectCols+`
FROM messages m
WHERE m.thread_id = ?
ORDER BY m.date_utc ASC, m.id ASC`, threadID)
	if err != nil {
		return nil, fmt.Errorf("list thread messages: %w", err)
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

func GetAttachmentByID(ctx context.Context, q DBTX, messageID, attID string) (*Attachment, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, message_id, part_id, filename, content_type, size, content_id, is_inline, content_sha256
FROM attachments
WHERE message_id = ? AND id = ?`, messageID, attID)
	var a Attachment
	var isInline int
	if err := row.Scan(&a.ID, &a.MessageID, &a.PartID, &a.Filename, &a.ContentType, &a.Size, &a.ContentID, &isInline, &a.ContentSHA256); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	a.IsInline = isInline != 0
	return &a, nil
}

// UpdateAttachmentSHA256 caches a lazily computed attachment SHA-256 digest for legacy pre-v11 rows.
func UpdateAttachmentSHA256(ctx context.Context, q DBTX, attID, sha256Hex string) error {
	if strings.TrimSpace(attID) == "" || strings.TrimSpace(sha256Hex) == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `UPDATE attachments SET content_sha256 = ? WHERE id = ? AND content_sha256 = ''`, sha256Hex, attID)
	return err
}

// CountAttachmentsByMessageIDs returns attachment counts keyed by message_id for batch list rendering.
func CountAttachmentsByMessageIDs(ctx context.Context, q DBTX, msgIDs []string) (map[string]int, error) {
	out := make(map[string]int, len(msgIDs))
	if len(msgIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(msgIDs))
	args := make([]any, len(msgIDs))
	for i, id := range msgIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `
SELECT message_id, COUNT(*)
FROM attachments
WHERE message_id IN (`+strings.Join(placeholders, ",")+`)
GROUP BY message_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var cnt int
		if err := rows.Scan(&id, &cnt); err != nil {
			return nil, err
		}
		out[id] = cnt
	}
	return out, rows.Err()
}

// ListFoldersByMessageIDs batch-loads assigned folders for a page of message IDs.
func ListFoldersByMessageIDs(ctx context.Context, q DBTX, msgIDs []string) (map[string][]*Folder, error) {
	out := make(map[string][]*Folder, len(msgIDs))
	if len(msgIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(msgIDs))
	args := make([]any, len(msgIDs))
	for i, id := range msgIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `
SELECT fi.message_id, fl.id, fl.path, fl.kind, fl.parent_path, fl.created_at
FROM folder_items fi
JOIN folders fl ON fl.id = fi.folder_id
WHERE fi.message_id IN (`+strings.Join(placeholders, ",")+`)
ORDER BY fl.path ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var msgID, ts string
		var f Folder
		if err := rows.Scan(&msgID, &f.ID, &f.Path, &f.Kind, &f.ParentPath, &ts); err != nil {
			return nil, err
		}
		var err error
		if f.CreatedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out[msgID] = append(out[msgID], &f)
	}
	return out, rows.Err()
}

// ---------- Folder Extensions ----------

func GetFolderByID(ctx context.Context, q DBTX, id string) (*Folder, error) {
	row := q.QueryRowContext(ctx, `SELECT id, path, kind, parent_path, created_at FROM folders WHERE id = ?`, id)
	var f Folder
	var ts string
	if err := row.Scan(&f.ID, &f.Path, &f.Kind, &f.ParentPath, &ts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var err error
	if f.CreatedAt, err = ParseTime(ts); err != nil {
		return nil, err
	}
	return &f, nil
}

func ListFolderItemsByFolderPrefix(ctx context.Context, q DBTX, folderPath string) ([]*FolderItem, error) {
	cleanPath, err := CleanFolderPath(folderPath)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `
SELECT fi.folder_id, fi.message_id, fi.collection_rel_path, fi.copied_at, fi.note
FROM folder_items fi
JOIN folders fl ON fl.id = fi.folder_id
WHERE fl.path = ? OR fl.path LIKE ? ESCAPE '\'`,
		cleanPath, escapeLike(cleanPath)+"/%",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*FolderItem
	for rows.Next() {
		var item FolderItem
		var ts string
		if err := rows.Scan(&item.FolderID, &item.MessageID, &item.CollectionRelPath, &ts, &item.Note); err != nil {
			return nil, err
		}
		if item.CopiedAt, err = ParseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, &item)
	}
	return out, rows.Err()
}

// RenameFolder updates a folder's path and cascades path/parent_path updates to descendants.
func RenameFolder(ctx context.Context, s *Store, id, newRawPath string) (*Folder, error) {
	newPath, err := CleanFolderPath(newRawPath)
	if err != nil {
		return nil, err
	}
	var updated *Folder
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		cur, err := GetFolderByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if cur.Path == newPath {
			updated = cur
			return nil
		}
		if strings.HasPrefix(newPath, cur.Path+"/") {
			return fmt.Errorf("cannot move folder %q into its own subtree %q", cur.Path, newPath)
		}
		if _, err := GetFolderByPath(ctx, tx, newPath); err == nil {
			return fmt.Errorf("target folder path %q already exists", newPath)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}

		// Ensure new parent folders exist if renaming into a nested path.
		newParent := path.Dir(newPath)
		if newParent == "." {
			newParent = ""
		}
		if newParent != "" {
			if _, err := EnsureFolder(ctx, tx, newParent, cur.Kind); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `UPDATE folders SET path = ?, parent_path = ? WHERE id = ?`, newPath, newParent, cur.ID); err != nil {
			return fmt.Errorf("rename folder %q: %w", cur.ID, err)
		}

		// Update descendant folders whose path starts with cur.Path + "/".
		rows, err := tx.QueryContext(ctx, `SELECT id, path FROM folders WHERE path LIKE ? ESCAPE '\'`, escapeLike(cur.Path)+"/%")
		if err != nil {
			return err
		}
		type childRec struct {
			id      string
			oldPath string
		}
		var children []childRec
		for rows.Next() {
			var c childRec
			if err := rows.Scan(&c.id, &c.oldPath); err != nil {
				_ = rows.Close()
				return err
			}
			children = append(children, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, c := range children {
			suffix := strings.TrimPrefix(c.oldPath, cur.Path)
			childNewPath := newPath + suffix
			childNewParent := path.Dir(childNewPath)
			if childNewParent == "." {
				childNewParent = ""
			}
			if _, err := tx.ExecContext(ctx, `UPDATE folders SET path = ?, parent_path = ? WHERE id = ?`, childNewPath, childNewParent, c.id); err != nil {
				return err
			}
		}

		updated, err = GetFolderByID(ctx, tx, cur.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// DeleteFolderSubtree deletes a folder and its descendant folders (cascading folder_items) without touching messages.
func DeleteFolderSubtree(ctx context.Context, q DBTX, folderPath string) error {
	cleanPath, err := CleanFolderPath(folderPath)
	if err != nil {
		return err
	}
	res, err := q.ExecContext(ctx, `DELETE FROM folders WHERE path = ? OR path LIKE ? ESCAPE '\'`,
		cleanPath, escapeLike(cleanPath)+"/%",
	)
	if err != nil {
		return fmt.Errorf("delete folder subtree %q: %w", cleanPath, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- Triage Rules Full CRUD ----------

func ListTriageRules(ctx context.Context, q DBTX) ([]*TriageRule, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, name, enabled, priority, account_id, match_from, match_to, match_subject,
       action_copy_folder_path, action_auto_archive, created_at
FROM triage_rules
ORDER BY priority ASC, created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list triage rules: %w", err)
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

func GetTriageRuleByID(ctx context.Context, q DBTX, id string) (*TriageRule, error) {
	row := q.QueryRowContext(ctx, `
SELECT id, name, enabled, priority, account_id, match_from, match_to, match_subject,
       action_copy_folder_path, action_auto_archive, created_at
FROM triage_rules
WHERE id = ?`, id)
	var r TriageRule
	var enabled, autoArch int
	var ts string
	if err := row.Scan(
		&r.ID, &r.Name, &enabled, &r.Priority, &r.AccountID,
		&r.MatchFrom, &r.MatchTo, &r.MatchSubject,
		&r.ActionCopyFolderPath, &autoArch, &ts,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.Enabled = enabled != 0
	r.ActionAutoArchive = autoArch != 0
	var err error
	if r.CreatedAt, err = ParseTime(ts); err != nil {
		return nil, err
	}
	return &r, nil
}

func UpdateTriageRule(ctx context.Context, q DBTX, r *TriageRule) error {
	res, err := q.ExecContext(ctx, `
UPDATE triage_rules
SET name = ?, enabled = ?, priority = ?, account_id = ?,
    match_from = ?, match_to = ?, match_subject = ?,
    action_copy_folder_path = ?, action_auto_archive = ?
WHERE id = ?`,
		r.Name, boolToInt(r.Enabled), r.Priority, r.AccountID,
		r.MatchFrom, r.MatchTo, r.MatchSubject,
		r.ActionCopyFolderPath, boolToInt(r.ActionAutoArchive),
		r.ID,
	)
	if err != nil {
		return fmt.Errorf("update triage rule %q: %w", r.ID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func DeleteTriageRule(ctx context.Context, q DBTX, id string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM triage_rules WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete triage rule %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- Navigation Tree Aggregations ----------

// GetNavMessageAggregates computes unified nav counts, per-account counts, and monthly archive
// counts in a single scan over the messages table (+ drafts count).
func GetNavMessageAggregates(ctx context.Context, q DBTX) (*NavMessageAggregates, error) {
	rows, err := q.QueryContext(ctx, `
SELECT
	account_id,
	substr(date_utc, 1, 7) AS ym,
	CASE WHEN archive_rel_path LIKE 'archive/_legacy_temp/%' THEN 1 ELSE 0 END AS is_legacy,
	COUNT(*) AS total_cnt,
	COALESCE(SUM(CASE WHEN inbox_active = 1 THEN 1 ELSE 0 END), 0) AS inbox_cnt,
	COALESCE(SUM(CASE WHEN inbox_active = 1 AND is_read = 0 THEN 1 ELSE 0 END), 0) AS inbox_unread_cnt,
	COALESCE(SUM(CASE WHEN is_starred = 1 THEN 1 ELSE 0 END), 0) AS starred_cnt,
	COALESCE(SUM(CASE WHEN is_sent = 1 THEN 1 ELSE 0 END), 0) AS sent_cnt
FROM messages
GROUP BY account_id, ym, is_legacy
ORDER BY account_id ASC, ym DESC`)
	if err != nil {
		return nil, fmt.Errorf("query nav message aggregates: %w", err)
	}
	defer rows.Close()

	unified := &UnifiedNavCounts{}
	acctCounts := make(map[string]*AccountCounts)
	var monthCounts []AccountMonthCount

	for rows.Next() {
		var (
			accountID      string
			ym             string
			isLegacy       int
			totalCnt       int
			inboxCnt       int
			inboxUnreadCnt int
			starredCnt     int
			sentCnt        int
		)
		if err := rows.Scan(&accountID, &ym, &isLegacy, &totalCnt, &inboxCnt, &inboxUnreadCnt, &starredCnt, &sentCnt); err != nil {
			return nil, err
		}
		unified.All += totalCnt
		unified.Inbox += inboxCnt
		unified.InboxUnread += inboxUnreadCnt
		unified.Starred += starredCnt
		unified.Sent += sentCnt
		if isLegacy != 0 {
			unified.LegacyTemp += totalCnt
		} else {
			monthCounts = append(monthCounts, AccountMonthCount{
				AccountID: accountID,
				YearMonth: ym,
				Count:     totalCnt,
			})
		}

		ac, ok := acctCounts[accountID]
		if !ok {
			ac = &AccountCounts{AccountID: accountID}
			acctCounts[accountID] = ac
		}
		ac.TotalCount += totalCnt
		ac.InboxCount += inboxCnt
		ac.UnreadCount += inboxUnreadCnt
		ac.SentCount += sentCnt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drafts`).Scan(&unified.Drafts); err != nil {
		return nil, fmt.Errorf("query drafts count: %w", err)
	}

	return &NavMessageAggregates{
		Unified:       unified,
		AccountCounts: acctCounts,
		MonthCounts:   monthCounts,
	}, nil
}

func GetUnifiedNavCounts(ctx context.Context, q DBTX) (*UnifiedNavCounts, error) {
	var c UnifiedNavCounts
	err := q.QueryRowContext(ctx, `
SELECT
	COALESCE(SUM(CASE WHEN inbox_active = 1 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN inbox_active = 1 AND is_read = 0 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN is_starred = 1 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN is_sent = 1 THEN 1 ELSE 0 END), 0),
	COUNT(*),
	COALESCE(SUM(CASE WHEN archive_rel_path LIKE 'archive/_legacy_temp/%' THEN 1 ELSE 0 END), 0)
FROM messages`).Scan(&c.Inbox, &c.InboxUnread, &c.Starred, &c.Sent, &c.All, &c.LegacyTemp)
	if err != nil {
		return nil, fmt.Errorf("query unified nav counts: %w", err)
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drafts`).Scan(&c.Drafts); err != nil {
		return nil, fmt.Errorf("query drafts count: %w", err)
	}
	return &c, nil
}

func ListFoldersWithCounts(ctx context.Context, q DBTX) ([]*FolderWithCount, error) {
	rows, err := q.QueryContext(ctx, `
SELECT fl.id, fl.path, fl.kind, fl.parent_path, fl.created_at, COUNT(fi.message_id)
FROM folders fl
LEFT JOIN folder_items fi ON fi.folder_id = fl.id
GROUP BY fl.id, fl.path, fl.kind, fl.parent_path, fl.created_at
ORDER BY fl.path ASC`)
	if err != nil {
		return nil, fmt.Errorf("list folders with counts: %w", err)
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

func ListAccountCounts(ctx context.Context, q DBTX) (map[string]*AccountCounts, error) {
	rows, err := q.QueryContext(ctx, `
SELECT
	account_id,
	COALESCE(SUM(CASE WHEN inbox_active = 1 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN is_sent = 1 THEN 1 ELSE 0 END), 0),
	COUNT(*),
	COALESCE(SUM(CASE WHEN inbox_active = 1 AND is_read = 0 THEN 1 ELSE 0 END), 0)
FROM messages
GROUP BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("list account counts: %w", err)
	}
	defer rows.Close()

	out := make(map[string]*AccountCounts)
	for rows.Next() {
		var c AccountCounts
		if err := rows.Scan(&c.AccountID, &c.InboxCount, &c.SentCount, &c.TotalCount, &c.UnreadCount); err != nil {
			return nil, err
		}
		out[c.AccountID] = &c
	}
	return out, rows.Err()
}

func ListAccountMonthCounts(ctx context.Context, q DBTX) ([]AccountMonthCount, error) {
	rows, err := q.QueryContext(ctx, `
SELECT account_id, substr(date_utc, 1, 7) AS ym, COUNT(*)
FROM messages
WHERE archive_rel_path NOT LIKE 'archive/_legacy_temp/%'
GROUP BY account_id, ym
ORDER BY account_id ASC, ym DESC`)
	if err != nil {
		return nil, fmt.Errorf("list account month counts: %w", err)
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
