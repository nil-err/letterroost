package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenPragmasAndMigrationIdempotency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "sub dir", "mailhub.sqlite")

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open file db: %v", err)
	}
	defer store.Close()

	// Verify WAL, foreign_keys, busy_timeout, synchronous PRAGMAs.
	var journalMode string
	if err := store.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("pragma journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", journalMode)
	}

	var fk int
	if err := store.DB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("pragma foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}

	var busy int
	if err := store.DB().QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatalf("pragma busy_timeout: %v", err)
	}
	if busy != 5000 {
		t.Fatalf("expected busy_timeout=5000, got %d", busy)
	}

	// Re-running Migrate must be completely idempotent.
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	migs, err := store.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("AppliedMigrations: %v", err)
	}
	if len(migs) != len(migrations) {
		t.Fatalf("expected %d migrations, got %d", len(migrations), len(migs))
	}

	// Re-opening existing DB file must also succeed idempotently.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	store2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer store2.Close()

	// Verify all required tables exist.
	requiredTables := []string{
		"schema_migrations", "accounts", "account_identities", "messages", "messages_fts",
		"attachments", "folders", "folder_items", "triage_rules", "drafts",
		"webhook_subscriptions", "webhook_deliveries", "mcp_tokens", "mcp_audit_logs",
	}
	for _, tbl := range requiredTables {
		var name string
		err := store2.DB().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE name = ?`, tbl).Scan(&name)
		if err != nil {
			t.Fatalf("expected table %q to exist: %v", tbl, err)
		}
	}
}

func TestAccountsIdentitiesFoldersAndDedupCRUD(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	acc := &Account{
		Name:                   "example.org",
		Email:                  "owner@sample.test",
		ProviderType:           "purelymail",
		IMAPHost:               "imap.purelymail.com",
		SMTPHost:               "smtp.purelymail.com",
		Sensitivity:            SensitivityPersonal,
		ArchiveTrigger:         ArchiveTriggerManual,
		RemoteRemoveMode:       RemoteRemoveModeExpunge,
		AllowCustomFrom:        true,
		AllowedFromDomainsJSON: `["sample.test"]`,
	}
	if err := CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	gotAcc, err := GetAccountByName(ctx, store.DB(), "example.org")
	if err != nil {
		t.Fatalf("GetAccountByName: %v", err)
	}
	if !gotAcc.AllowCustomFrom || gotAcc.RemoteRemoveMode != RemoteRemoveModeExpunge {
		t.Fatalf("unexpected account fields: %+v", gotAcc)
	}

	// Update account.
	gotAcc.LastUID = 42
	if err := UpdateAccount(ctx, store.DB(), gotAcc); err != nil {
		t.Fatalf("UpdateAccount: %v", err)
	}
	gotAcc2, err := GetAccountByID(ctx, store.DB(), gotAcc.ID)
	if err != nil || gotAcc2.LastUID != 42 {
		t.Fatalf("expected LastUID=42, got %+v, err=%v", gotAcc2, err)
	}

	// Account identities CRUD.
	idn1 := &AccountIdentity{AccountID: acc.ID, Email: "owner@sample.test", DisplayName: "Owner", IsDefault: true}
	idn2 := &AccountIdentity{AccountID: acc.ID, Email: "billing@sample.test", DisplayName: "Billing Alias"}
	if err := CreateIdentity(ctx, store.DB(), idn1); err != nil {
		t.Fatalf("CreateIdentity 1: %v", err)
	}
	if err := CreateIdentity(ctx, store.DB(), idn2); err != nil {
		t.Fatalf("CreateIdentity 2: %v", err)
	}
	identities, err := ListIdentitiesByAccount(ctx, store.DB(), acc.ID)
	if err != nil || len(identities) != 2 || !identities[0].IsDefault {
		t.Fatalf("unexpected identities: %+v, err=%v", identities, err)
	}
	if err := DeleteIdentityForAccount(ctx, store.DB(), acc.ID, idn2.ID); err != nil {
		t.Fatalf("DeleteIdentityForAccount: %v", err)
	}

	// Nested folders & folder_items CRUD.
	leaf, err := EnsureFolder(ctx, store.DB(), "School 分类/学术论文", FolderKindCollection)
	if err != nil {
		t.Fatalf("EnsureFolder nested: %v", err)
	}
	if leaf.ParentPath != "School 分类" {
		t.Fatalf("expected parent path 'School 分类', got %q", leaf.ParentPath)
	}
	if _, err := GetFolderByPath(ctx, store.DB(), "School 分类"); err != nil {
		t.Fatalf("expected auto-created parent folder: %v", err)
	}
	if _, err := CleanFolderPath("../escape"); err == nil {
		t.Fatal("expected error for traversal folder path")
	}

	// Insert message + attachment + 3-level dedup checks.
	msg := &Message{
		AccountID:       acc.ID,
		MessageIDHeader: "<inv-2026-001@stripe.test>",
		Subject:         "Synthetic Invoice #2026-001",
		FromText:        "Stripe Billing <receipts@stripe.test>",
		ToText:          "billing@sample.test",
		TextBody:        "Thank you for your synthetic test payment.",
		DateUTC:         time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		ArchiveRelPath:  "example.org/2026/2026-12/20261201T100000Z_deadbeef.eml",
		ContentSHA256:   strings.Repeat("a", 64),
		RawSize:         1024,
		State:           StateArchivedLocal,
		InboxActive:     true,
		IMAPMailbox:     "INBOX",
		IMAPUIDValidity: 1001,
		IMAPUID:         55,
	}
	if err := InsertMessage(ctx, store.DB(), msg); err != nil {
		t.Fatalf("InsertMessage: %v", err)
	}
	if err := InsertAttachments(ctx, store.DB(), msg.ID, []*Attachment{
		{PartID: "2", Filename: "invoice.pdf", ContentType: "application/pdf", Size: 2048},
	}); err != nil {
		t.Fatalf("InsertAttachments: %v", err)
	}

	// Level 1: IMAP cursor dedup.
	if found, err := FindMessageByIMAPCursor(ctx, store.DB(), acc.ID, "INBOX", 1001, 55); err != nil || found.ID != msg.ID {
		t.Fatalf("FindMessageByIMAPCursor failed: %+v, err=%v", found, err)
	}
	// Level 2: Account + SHA-256 dedup.
	if found, err := FindMessageByAccountSHA256(ctx, store.DB(), acc.ID, msg.ContentSHA256); err != nil || found.ID != msg.ID {
		t.Fatalf("FindMessageByAccountSHA256 failed: %+v, err=%v", found, err)
	}
	// Level 3: Message-ID header dedup.
	if found, err := FindMessageByMessageIDHeader(ctx, store.DB(), acc.ID, "<inv-2026-001@stripe.test>"); err != nil || found.ID != msg.ID {
		t.Fatalf("FindMessageByMessageIDHeader failed: %+v, err=%v", found, err)
	}

	// Link message to collection folder.
	fi := &FolderItem{
		FolderID:          leaf.ID,
		MessageID:         msg.ID,
		CollectionRelPath: "collections/School 分类/学术论文/20261201T100000Z_deadbeef.eml",
		Note:              "test link",
	}
	if err := UpsertFolderItem(ctx, store.DB(), fi); err != nil {
		t.Fatalf("UpsertFolderItem: %v", err)
	}
	folders, err := ListFoldersForMessage(ctx, store.DB(), msg.ID)
	if err != nil || len(folders) != 1 || folders[0].Path != "School 分类/学术论文" {
		t.Fatalf("ListFoldersForMessage unexpected: %+v, err=%v", folders, err)
	}

	// Remove folder item must leave message intact.
	if err := DeleteFolderItem(ctx, store.DB(), leaf.ID, msg.ID); err != nil {
		t.Fatalf("DeleteFolderItem: %v", err)
	}
	if _, err := GetFolderItem(ctx, store.DB(), leaf.ID, msg.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteFolderItem, got %v", err)
	}
	if _, err := GetMessageByID(ctx, store.DB(), msg.ID); err != nil {
		t.Fatalf("message should still exist after DeleteFolderItem: %v", err)
	}
}

func TestFTS5TrigramAndShortQueryFallback(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	acc := &Account{Name: "QQMail", Email: "tester@example.com"}
	if err := CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	msgs := []*Message{
		{
			AccountID:      acc.ID,
			Subject:        "2026年Q4差旅报销审批通知",
			FromText:       "财务中心 <finance@corp.test>",
			ToText:         "tester@example.com",
			TextBody:       "您的珠海横琴差旅报销单号 EXP-2026-9981 已审批通过。",
			DateUTC:        time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC),
			ArchiveRelPath: "QQMail/2026/2026-12/m1.eml",
			ContentSHA256:  strings.Repeat("1", 64),
			RawSize:        512,
			State:          StateArchivedLocal,
			InboxActive:    true,
		},
		{
			AccountID:      acc.ID,
			Subject:        "Kubernetes Cluster Upgrade Checklist",
			FromText:       "Infra Bot <ops-bot@cloud.test>",
			ToText:         "tester@example.com",
			TextBody:       "AI agent alert: ARM64 node maintenance scheduled for Sunday.",
			DateUTC:        time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC),
			ArchiveRelPath: "QQMail/2026/2026-12/m2.eml",
			ContentSHA256:  strings.Repeat("2", 64),
			RawSize:        640,
			State:          StateArchivedLocal,
			InboxActive:    true,
		},
	}
	for _, m := range msgs {
		if err := InsertMessage(ctx, store.DB(), m); err != nil {
			t.Fatalf("InsertMessage: %v", err)
		}
	}

	// >= 3 Chinese chars -> FTS5 trigram substring match.
	res, err := SearchMessages(ctx, store.DB(), SearchFilter{Query: "报销审批"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[0].ID {
		t.Fatalf("Chinese trigram search failed: len=%d err=%v", len(res), err)
	}
	// Summary projection must omit large text_body and html_body overflow columns while GetMessageByID retains them.
	if res[0].TextBody != "" || res[0].HTMLBody != "" {
		t.Fatalf("expected SearchMessages to omit text_body/html_body, got text=%q html=%q", res[0].TextBody, res[0].HTMLBody)
	}
	fullMsg, err := GetMessageByID(ctx, store.DB(), msgs[0].ID)
	if err != nil || fullMsg.TextBody == "" {
		t.Fatalf("expected GetMessageByID to return full TextBody, got %+v err=%v", fullMsg, err)
	}

	// >= 3 English chars + punctuation (hyphens, @) -> FTS5 trigram literal match.
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "EXP-2026-9981"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[0].ID {
		t.Fatalf("Token with hyphen search failed: len=%d err=%v", len(res), err)
	}
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "ops-bot@cloud.test"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[1].ID {
		t.Fatalf("Email address trigram search failed: len=%d err=%v", len(res), err)
	}
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "kubernetes"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[1].ID {
		t.Fatalf("Case-insensitive English trigram search failed: len=%d err=%v", len(res), err)
	}

	// 2-character Chinese short query -> automatic LIKE fallback.
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "报销"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[0].ID {
		t.Fatalf("2-char Chinese fallback search failed: len=%d err=%v", len(res), err)
	}

	// 2-character English short query -> automatic LIKE fallback (case-insensitive).
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "ai"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[1].ID {
		t.Fatalf("2-char English fallback search failed: len=%d err=%v", len(res), err)
	}

	// Hybrid query: >= 3 char trigram term + 2-char fallback term.
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "ARM64 ai"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[1].ID {
		t.Fatalf("Hybrid search failed: len=%d err=%v", len(res), err)
	}

	// Verify UPDATE trigger keeps FTS5 index in sync.
	if _, err := store.DB().ExecContext(ctx, `UPDATE messages SET subject = ?, text_body = ? WHERE id = ?`,
		"Updated PostgreSQL Migration Notes", "Now discussing SQLite WAL mode.", msgs[1].ID); err != nil {
		t.Fatalf("update message content: %v", err)
	}
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "Kubernetes"})
	if err != nil || len(res) != 0 {
		t.Fatalf("expected old FTS term removed after update, got len=%d err=%v", len(res), err)
	}
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "SQLite"})
	if err != nil || len(res) != 1 || res[0].ID != msgs[1].ID {
		t.Fatalf("expected new FTS term indexed after update, got len=%d err=%v", len(res), err)
	}

	// Verify DELETE trigger removes entry from FTS5 index.
	if _, err := store.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, msgs[0].ID); err != nil {
		t.Fatalf("delete message: %v", err)
	}
	res, err = SearchMessages(ctx, store.DB(), SearchFilter{Query: "报销审批"})
	if err != nil || len(res) != 0 {
		t.Fatalf("expected deleted message removed from FTS5, got len=%d err=%v", len(res), err)
	}
}

func sha256File(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestOpenReadOnlyZeroModificationAndSchemaCheck(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1) Missing DB file must fail without creating any file.
	missingPath := filepath.Join(tmpDir, "missing.sqlite")
	if _, err := OpenReadOnly(ctx, missingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for missing DB, got %v", err)
	}
	if _, err := os.Stat(missingPath); !os.IsNotExist(err) {
		t.Fatalf("OpenReadOnly must not create missing file")
	}

	// 2) Valid DB file: SHA-256 must be byte-identical before and after OpenReadOnly + queries.
	validPath := filepath.Join(tmpDir, "valid.sqlite")
	rw, err := Open(ctx, validPath)
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	acc := &Account{Name: "Google", Email: "owner@gmail.test"}
	if err := CreateAccount(ctx, rw.DB(), acc); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("Close rw: %v", err)
	}

	beforeSHA := sha256File(t, validPath)
	ro, err := OpenReadOnly(ctx, validPath)
	if err != nil {
		t.Fatalf("OpenReadOnly valid: %v", err)
	}
	gotAcc, err := GetAccountByName(ctx, ro.DB(), "Google")
	if err != nil || gotAcc.ID != acc.ID {
		t.Fatalf("read from OpenReadOnly failed: acc=%+v err=%v", gotAcc, err)
	}
	// Writes and migrations must be rejected on read-only handle.
	if err := CreateAccount(ctx, ro.DB(), &Account{Name: "Forbidden"}); err == nil {
		t.Fatal("expected write to fail on OpenReadOnly")
	}
	if err := ro.Migrate(ctx); err == nil {
		t.Fatal("expected Migrate to fail on OpenReadOnly")
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("Close ro: %v", err)
	}
	afterSHA := sha256File(t, validPath)
	if beforeSHA != afterSHA {
		t.Fatalf("OpenReadOnly mutated sqlite bytes: before=%s after=%s", beforeSHA, afterSHA)
	}

	// 3) Existing SQLite file with incompatible schema (e.g. non-LetterRoost DB) must return ErrIncompatibleSchema without mutating bytes.
	incompatPath := filepath.Join(tmpDir, "foreign.sqlite")
	rawSQL, err := sql.Open("sqlite", incompatPath)
	if err != nil {
		t.Fatalf("open foreign sqlite: %v", err)
	}
	if _, err := rawSQL.ExecContext(ctx, `CREATE TABLE unrelated (id INTEGER PRIMARY KEY, val TEXT)`); err != nil {
		t.Fatalf("create unrelated table: %v", err)
	}
	_ = rawSQL.Close()

	incompatBefore := sha256File(t, incompatPath)
	if _, err := OpenReadOnly(ctx, incompatPath); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("expected ErrIncompatibleSchema, got %v", err)
	}
	incompatAfter := sha256File(t, incompatPath)
	if incompatBefore != incompatAfter {
		t.Fatalf("OpenReadOnly mutated incompatible sqlite file: before=%s after=%s", incompatBefore, incompatAfter)
	}
}

func TestMigrationV1ToV2UpgradeAndNewTables(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v1_to_v2.sqlite")

	// 1) Construct a real v1 database by executing ONLY migration 1.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw v1 sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, migrations[0].SQL); err != nil {
		t.Fatalf("apply v1 sql: %v", err)
	}
	nowStr := FormatTime(time.Now().UTC())
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (1, ?, ?)`, migrations[0].Name, nowStr); err != nil {
		t.Fatalf("record v1 migration: %v", err)
	}
	// Seed v1 data (account + message) that MUST survive upgrade untouched.
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO accounts (id, name, email, created_at, updated_at)
VALUES ('acc_v1', 'Google', 'user@example.com', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed v1 account: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO messages (id, account_id, subject, text_body, date_utc, received_at, archive_rel_path, content_sha256, raw_size, state, created_at, updated_at)
VALUES ('msg_v1', 'acc_v1', 'Legacy V1 Subject', 'Preserved across migration', ?, ?, 'archive/Google/2026/2026-12/v1.eml', ?, 128, 'ARCHIVED_LOCAL', ?, ?)`,
		nowStr, nowStr, strings.Repeat("c", 64), nowStr, nowStr); err != nil {
		t.Fatalf("seed v1 message: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v1 db: %v", err)
	}

	// Verify OpenReadOnly rejects v1 DB before upgrade.
	if _, err := OpenReadOnly(ctx, dbPath); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("expected ErrIncompatibleSchema for un-upgraded v1 db, got %v", err)
	}

	// 2) Open via db.Open -> must upgrade v1 -> v2 cleanly and preserve all v1 data.
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (v1->v2 upgrade): %v", err)
	}
	defer store.Close()

	migs, err := store.AppliedMigrations(ctx)
	if err != nil || len(migs) != len(migrations) || migs[0].Version != 1 || migs[1].Version != 2 {
		t.Fatalf("expected migrations [1..%d], got %+v err=%v", len(migrations), migs, err)
	}

	// Re-running Migrate must be completely idempotent.
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("idempotent re-migrate failed: %v", err)
	}

	// Verify v1 rows survived intact and received v2 defaults.
	acc, err := GetAccountByID(ctx, store.DB(), "acc_v1")
	if err != nil || acc.Email != "user@example.com" || acc.RemoteBindingGen != 1 {
		t.Fatalf("v1 account lost or bad defaults after upgrade: %+v err=%v", acc, err)
	}
	msg, err := GetMessageByID(ctx, store.DB(), "msg_v1")
	if err != nil || msg.Subject != "Legacy V1 Subject" || msg.RemoteBindingGen != 1 || msg.RemoteMsgID != "" {
		t.Fatalf("v1 message lost or bad defaults after upgrade: %+v err=%v", msg, err)
	}

	// 3) Exercise v2 oauth_states (create + single-use consume with return_base_url) and app_settings.
	st := &OAuthState{
		State:         "state_xyz_123",
		AccountID:     acc.ID,
		Provider:      "google",
		CodeVerifier:  "verifier_abc",
		RedirectURI:   "https://mailhub.example.test/api/oauth/google/callback",
		ReturnBaseURL: "https://intranet.example.org/mail",
		ExpiresAt:     time.Now().UTC().Add(15 * time.Minute),
	}
	if err := CreateOAuthState(ctx, store.DB(), st); err != nil {
		t.Fatalf("CreateOAuthState: %v", err)
	}
	consumed, err := ConsumeOAuthState(ctx, store, "state_xyz_123")
	if err != nil || consumed.AccountID != acc.ID || consumed.CodeVerifier != "verifier_abc" || consumed.ReturnBaseURL != "https://intranet.example.org/mail" {
		t.Fatalf("ConsumeOAuthState failed: %+v err=%v", consumed, err)
	}
	// Second consume must fail with ErrNotFound (single-use).
	if _, err := ConsumeOAuthState(ctx, store, "state_xyz_123"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on replay of oauth state, got %v", err)
	}
}

func TestMigrationV2ToV3UpgradeAndM2Tables(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v2_to_v3.sqlite")

	// 1) Construct a real v2 database by executing ONLY migrations 1 and 2.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw v2 sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	nowStr := FormatTime(time.Now().UTC())
	for _, mig := range migrations[:2] {
		if _, err := rawDB.ExecContext(ctx, mig.SQL); err != nil {
			t.Fatalf("apply v%d sql: %v", mig.Version, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, mig.Version, mig.Name, nowStr); err != nil {
			t.Fatalf("record v%d migration: %v", mig.Version, err)
		}
	}
	// Seed v2 account, message, and draft rows that MUST survive v2 -> v3 upgrade intact.
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO accounts (id, name, email, provider_type, allow_custom_from, allowed_from_domains_json, created_at, updated_at)
VALUES ('acc_v2', 'example.org', 'owner@sample.test', 'purelymail', 1, '["sample.test"]', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed v2 account: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO messages (id, account_id, message_id_header, subject, text_body, date_utc, received_at, is_sent, archive_rel_path, content_sha256, raw_size, state, inbox_active, created_at, updated_at)
VALUES ('msg_v2', 'acc_v2', '<v2-sent@sample.test>', 'V2 Sent', 'Body', ?, ?, 1, 'archive/example.org/Sent/2026/2026-12/v2.eml', ?, 99, 'REMOTE_REMOVED', 0, ?, ?)`,
		nowStr, nowStr, strings.Repeat("d", 64), nowStr, nowStr); err != nil {
		t.Fatalf("seed v2 message: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO drafts (id, account_id, from_address, to_json, subject, text_body, created_at, updated_at)
VALUES ('drf_v2', 'acc_v2', 'billing@sample.test', '[{"address":"dest@example.com"}]', 'V2 Draft', 'Draft body', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed v2 draft: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v2 db: %v", err)
	}

	// OpenReadOnly must reject un-upgraded v2 DB.
	if _, err := OpenReadOnly(ctx, dbPath); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("expected ErrIncompatibleSchema for v2 db before upgrade, got %v", err)
	}

	// 2) Open via db.Open -> must upgrade v2 -> v3 cleanly and remain idempotent.
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (v2->v3 upgrade): %v", err)
	}
	defer store.Close()

	migs, err := store.AppliedMigrations(ctx)
	if err != nil || len(migs) != len(migrations) || migs[2].Version != 3 {
		t.Fatalf("expected migrations [1..%d], got %+v err=%v", len(migrations), migs, err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("idempotent re-migrate failed: %v", err)
	}

	// Verify v2 data survived with expected v3 defaults.
	acc, err := GetAccountByID(ctx, store.DB(), "acc_v2")
	if err != nil || acc.AppendSentIMAP || !acc.AllowCustomFrom {
		t.Fatalf("v2 account unexpected after upgrade: %+v err=%v", acc, err)
	}
	msg, err := GetMessageByID(ctx, store.DB(), "msg_v2")
	if err != nil || msg.XOriginalTo != "" || msg.EnvelopeTo != "" {
		t.Fatalf("v2 message unexpected after upgrade: %+v err=%v", msg, err)
	}
	drf, err := GetDraftByID(ctx, store.DB(), "drf_v2")
	if err != nil || drf.Mode != DraftModeCompose || drf.ReferencesJSON != "[]" || drf.ReplyTo != "" {
		t.Fatalf("v2 draft unexpected after upgrade: %+v err=%v", drf, err)
	}

	// 3) Exercise atomic identity default switching, draft attachments cascade, cursor backfill, and send_idempotency CAS.
	id1 := &AccountIdentity{AccountID: acc.ID, Email: "owner@sample.test", DisplayName: "Owner", IsDefault: true}
	id2 := &AccountIdentity{AccountID: acc.ID, Email: "billing@sample.test", DisplayName: "Billing", IsDefault: true}
	if err := CreateIdentityAtomic(ctx, store, id1); err != nil {
		t.Fatalf("CreateIdentityAtomic 1: %v", err)
	}
	if err := CreateIdentityAtomic(ctx, store, id2); err != nil {
		t.Fatalf("CreateIdentityAtomic 2: %v", err)
	}
	idns, err := ListIdentitiesByAccount(ctx, store.DB(), acc.ID)
	if err != nil || len(idns) != 2 {
		t.Fatalf("ListIdentitiesByAccount: %+v err=%v", idns, err)
	}
	defCount := 0
	for _, x := range idns {
		if x.IsDefault {
			defCount++
			if x.ID != id2.ID {
				t.Fatalf("expected id2 to be sole default, got %s", x.ID)
			}
		}
	}
	if defCount != 1 {
		t.Fatalf("expected exactly 1 default identity, got %d", defCount)
	}

	// Draft attachment + cascade delete.
	datt := &DraftAttachment{
		DraftID:        drf.ID,
		Filename:       "report.pdf",
		ContentType:    "application/pdf",
		Size:           1024,
		StorageRelPath: "drafts/drf_v2/datt_1_report.pdf",
	}
	if err := InsertDraftAttachment(ctx, store.DB(), datt); err != nil {
		t.Fatalf("InsertDraftAttachment: %v", err)
	}
	if atts, err := ListDraftAttachments(ctx, store.DB(), drf.ID); err != nil || len(atts) != 1 {
		t.Fatalf("ListDraftAttachments: %+v err=%v", atts, err)
	}
	if counts, err := GetUnifiedNavCounts(ctx, store.DB()); err != nil || counts.Drafts != 1 {
		t.Fatalf("expected unified drafts count=1, got %+v err=%v", counts, err)
	}
	if err := DeleteDraft(ctx, store.DB(), drf.ID); err != nil {
		t.Fatalf("DeleteDraft: %v", err)
	}
	if atts, err := ListDraftAttachments(ctx, store.DB(), drf.ID); err != nil || len(atts) != 0 {
		t.Fatalf("expected draft attachments cascade-deleted, got %d err=%v", len(atts), err)
	}

	// IMAP cursor backfill on local Sent message.
	ok, err := BackfillMessageIMAPCursor(ctx, store.DB(), msg.ID, "Sent", 777, 88)
	if err != nil || !ok {
		t.Fatalf("BackfillMessageIMAPCursor failed: ok=%v err=%v", ok, err)
	}
	msgAfter, _ := GetMessageByID(ctx, store.DB(), msg.ID)
	if msgAfter.IMAPMailbox != "Sent" || msgAfter.IMAPUIDValidity != 777 || msgAfter.IMAPUID != 88 {
		t.Fatalf("unexpected backfilled cursor: %+v", msgAfter)
	}

	// Send idempotency CAS lifecycle: claim -> conflict -> fail -> reclaim -> complete -> dedup.
	now := time.Now().UTC()
	rec, claimed, err := ClaimSendIdempotency(ctx, store, "idem-1", acc.ID, "drf_x", now)
	if err != nil || !claimed || rec != nil {
		t.Fatalf("first claim failed: rec=%+v claimed=%v err=%v", rec, claimed, err)
	}
	rec, claimed, err = ClaimSendIdempotency(ctx, store, "idem-1", acc.ID, "drf_x", now)
	if err != nil || claimed || rec == nil || rec.Status != SendIdempotencySending {
		t.Fatalf("concurrent claim should observe sending: rec=%+v claimed=%v err=%v", rec, claimed, err)
	}
	if err := FailSendIdempotency(ctx, store.DB(), "idem-1", "smtp timeout", now); err != nil {
		t.Fatalf("FailSendIdempotency: %v", err)
	}
	rec, claimed, err = ClaimSendIdempotency(ctx, store, "idem-1", acc.ID, "drf_x", now)
	if err != nil || !claimed || rec != nil {
		t.Fatalf("reclaim after failure failed: rec=%+v claimed=%v err=%v", rec, claimed, err)
	}
	if err := CompleteSendIdempotency(ctx, store.DB(), "idem-1", msg.ID, now); err != nil {
		t.Fatalf("CompleteSendIdempotency: %v", err)
	}
	rec, claimed, err = ClaimSendIdempotency(ctx, store, "idem-1", acc.ID, "drf_x", now)
	if err != nil || claimed || rec == nil || rec.Status != SendIdempotencySent || rec.MessageID != msg.ID {
		t.Fatalf("completed idempotency should return sent record: rec=%+v claimed=%v err=%v", rec, claimed, err)
	}

	// Irreversible post-DATA states ('delivered_pending_archive' and 'delivery_uncertain') MUST NEVER
	// be downgraded by FailSendIdempotency or reclaimed by ClaimSendIdempotency.
	if _, claimed, err := ClaimSendIdempotency(ctx, store, "idem-pending", acc.ID, "drf_p", now); err != nil || !claimed {
		t.Fatalf("claim idem-pending failed: claimed=%v err=%v", claimed, err)
	}
	if err := MarkSendDeliveredPendingArchive(ctx, store.DB(), "idem-pending", "owner@sample.test", "<m1@sample.test>", "/tmp/staged.eml", `[{"address":"b@test.example"}]`, now, now); err != nil {
		t.Fatalf("MarkSendDeliveredPendingArchive: %v", err)
	}
	if err := FailSendIdempotency(ctx, store.DB(), "idem-pending", "must not downgrade", now); err != nil {
		t.Fatalf("FailSendIdempotency no-op: %v", err)
	}
	rec, claimed, err = ClaimSendIdempotency(ctx, store, "idem-pending", acc.ID, "drf_p", now)
	if err != nil || claimed || rec == nil || rec.Status != SendIdempotencyDeliveredPendingArchive || rec.PendingArchiveTmpPath != "/tmp/staged.eml" {
		t.Fatalf("delivered_pending_archive must remain irreversible: rec=%+v claimed=%v err=%v", rec, claimed, err)
	}

	if _, claimed, err := ClaimSendIdempotency(ctx, store, "idem-uncertain", acc.ID, "", now); err != nil || !claimed {
		t.Fatalf("claim idem-uncertain failed: claimed=%v err=%v", claimed, err)
	}
	if err := MarkSendDeliveryUncertain(ctx, store.DB(), "idem-uncertain", "owner@sample.test", "<m2@sample.test>", "EOF during DATA close", now); err != nil {
		t.Fatalf("MarkSendDeliveryUncertain: %v", err)
	}
	if err := FailSendIdempotency(ctx, store.DB(), "idem-uncertain", "must not downgrade", now); err != nil {
		t.Fatalf("FailSendIdempotency no-op on uncertain: %v", err)
	}
	rec, claimed, err = ClaimSendIdempotency(ctx, store, "idem-uncertain", acc.ID, "", now)
	if err != nil || claimed || rec == nil || rec.Status != SendIdempotencyDeliveryUncertain {
		t.Fatalf("delivery_uncertain must remain irreversible: rec=%+v claimed=%v err=%v", rec, claimed, err)
	}
}

func TestMigrationV3ToV5UpgradeAndM3Repositories(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v3_to_v5.sqlite")

	// 1) Build a genuine v3 database by executing ONLY migrations 1, 2, 3.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw v3 sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
CREATE TABLE schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	nowStr := FormatTime(time.Now().UTC())
	for _, mig := range migrations[:3] {
		if _, err := rawDB.ExecContext(ctx, mig.SQL); err != nil {
			t.Fatalf("apply v%d sql: %v", mig.Version, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, mig.Version, mig.Name, nowStr); err != nil {
			t.Fatalf("record v%d migration: %v", mig.Version, err)
		}
	}
	// Seed v3 account, draft, webhook subscription, webhook delivery, and mcp token rows.
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO accounts (id, name, email, sensitivity, created_at, updated_at)
VALUES ('acc_v3', 'Google', 'v3@example.test', 'personal', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed v3 account: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO drafts (id, account_id, from_address, to_json, subject, text_body, created_by, created_at, updated_at)
VALUES ('drf_v3', 'acc_v3', 'v3@example.test', '[{"address":"rcpt@example.test"}]', 'V3 Draft', 'Hello', 'web', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed v3 draft: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO webhook_subscriptions (id, name, url, encrypted_secret, enabled, events_json, account_filter_json, body_mode, include_work_accounts, created_at, updated_at)
VALUES ('whsub_v3', 'Legacy Hook', 'http://127.0.0.1:9999/hook', 'v1:dummy', 1, '["mail.received"]', '[]', 'snippet_200', 0, ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed v3 webhook_subscription: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO webhook_deliveries (id, subscription_id, event_id, event_type, payload_json, status, created_at, updated_at)
VALUES ('whdel_v3', 'whsub_v3', 'evt_v3', 'mail.received', '{"ok":true}', 'pending', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed v3 webhook_delivery: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
INSERT INTO mcp_tokens (id, name, token_hash, scopes_json, account_scopes_json, enabled, created_at)
VALUES ('mcptok_v3', 'Legacy PAT', 'deadbeefv3hash', '["read"]', '[]', 1, ?)`, nowStr); err != nil {
		t.Fatalf("seed v3 mcp_token: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v3 db: %v", err)
	}

	// OpenReadOnly must reject un-upgraded v3 DB.
	if _, err := OpenReadOnly(ctx, dbPath); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("expected ErrIncompatibleSchema for v3 db before upgrade, got %v", err)
	}

	// 2) Upgrade v3 -> v5 via db.Open and verify idempotency.
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open (v3->v5 upgrade): %v", err)
	}
	defer store.Close()

	migs, err := store.AppliedMigrations(ctx)
	if err != nil || len(migs) != len(migrations) || migs[3].Version != 4 || migs[4].Version != 5 || migs[4].Name != "m5_webhook_scmax_channel" {
		t.Fatalf("expected migrations [1..latest], got %+v err=%v", migs, err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("idempotent v5 re-migrate failed: %v", err)
	}

	// Verify v3 rows survived with safe defaults.
	sub, err := GetWebhookSubscriptionByID(ctx, store.DB(), "whsub_v3")
	if err != nil || sub.WorkBodyMode != WebhookBodyModeMetadataOnly || sub.AccountExcludeJSON != "[]" || sub.FolderFilterJSON != "[]" ||
		sub.TargetType != WebhookTargetTypeGeneric || sub.SCMaxTagsJSON != "[]" {
		t.Fatalf("v3 webhook subscription unexpected after upgrade: %+v err=%v", sub, err)
	}
	del, err := GetWebhookDeliveryByID(ctx, store.DB(), "whdel_v3")
	if err != nil || del.EventID != "evt_v3" || del.ClaimToken != "" || del.LastResponseBody != "" {
		t.Fatalf("v3 webhook delivery unexpected after upgrade: %+v err=%v", del, err)
	}
	tokens, err := ListMCPTokens(ctx, store.DB())
	if err != nil || len(tokens) != 1 || tokens[0].ID != "mcptok_v3" || tokens[0].MaxRecipientsPerMessage != 20 || tokens[0].RevokedAt != nil {
		t.Fatalf("v3 mcp token unexpected after upgrade: %+v err=%v", tokens, err)
	}

	// 3) Verify Draft approval CAS & automatic invalidation on UpdateDraft and attachment change.
	baseNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if err := SetDraftApproval(ctx, store.DB(), "drf_v3", "hash_abc", "digest_1", baseNow.Add(15*time.Minute), baseNow); err != nil {
		t.Fatalf("SetDraftApproval: %v", err)
	}
	// Wrong digest must fail CAS.
	if ok, err := ConsumeDraftApproval(ctx, store.DB(), "drf_v3", "hash_abc", "digest_wrong", baseNow); err != nil || ok {
		t.Fatalf("expected wrong digest CAS failure, ok=%v err=%v", ok, err)
	}
	// Expired timestamp must fail CAS.
	if ok, err := ConsumeDraftApproval(ctx, store.DB(), "drf_v3", "hash_abc", "digest_1", baseNow.Add(16*time.Minute)); err != nil || ok {
		t.Fatalf("expected expired approval CAS failure, ok=%v err=%v", ok, err)
	}
	// UpdateDraft must immediately clear approval token!
	drf, _ := GetDraftByID(ctx, store.DB(), "drf_v3")
	drf.Subject = "Modified After Approval"
	if err := UpdateDraft(ctx, store.DB(), drf); err != nil {
		t.Fatalf("UpdateDraft: %v", err)
	}
	drfAfter, _ := GetDraftByID(ctx, store.DB(), "drf_v3")
	if drfAfter.ApprovalTokenHash != "" || drfAfter.ApprovalContentDigest != "" || drfAfter.ApprovalExpiresAt != nil {
		t.Fatalf("expected UpdateDraft to clear approval fields, got %+v", drfAfter)
	}
	// Re-approve, then insert attachment -> must also clear approval!
	if err := SetDraftApproval(ctx, store.DB(), "drf_v3", "hash_def", "digest_2", baseNow.Add(15*time.Minute), baseNow); err != nil {
		t.Fatalf("SetDraftApproval 2: %v", err)
	}
	if err := InsertDraftAttachment(ctx, store.DB(), &DraftAttachment{
		DraftID: "drf_v3", Filename: "extra.txt", ContentType: "text/plain", Size: 5, StorageRelPath: "drafts/drf_v3/extra.txt", ContentSHA256: "abc123sha256",
	}); err != nil {
		t.Fatalf("InsertDraftAttachment: %v", err)
	}
	if atts, err := ListDraftAttachments(ctx, store.DB(), "drf_v3"); err != nil || len(atts) != 1 || atts[0].ContentSHA256 != "abc123sha256" {
		t.Fatalf("expected content_sha256 round-trip after v3->v5 upgrade, got %+v err=%v", atts, err)
	}
	drfAfterAtt, _ := GetDraftByID(ctx, store.DB(), "drf_v3")
	if drfAfterAtt.ApprovalTokenHash != "" || drfAfterAtt.ApprovalContentDigest != "" {
		t.Fatalf("expected InsertDraftAttachment to clear approval fields, got %+v", drfAfterAtt)
	}
	// Re-approve and single-use consume via CAS.
	if err := SetDraftApproval(ctx, store.DB(), "drf_v3", "hash_xyz", "digest_3", baseNow.Add(15*time.Minute), baseNow); err != nil {
		t.Fatalf("SetDraftApproval 3: %v", err)
	}
	if ok, err := ConsumeDraftApproval(ctx, store.DB(), "drf_v3", "hash_xyz", "digest_3", baseNow.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("expected valid approval CAS consume to succeed, ok=%v err=%v", ok, err)
	}
	// Replay of same approval token must fail (single-use).
	if ok, err := ConsumeDraftApproval(ctx, store.DB(), "drf_v3", "hash_xyz", "digest_3", baseNow.Add(2*time.Minute)); err != nil || ok {
		t.Fatalf("expected second consume of single-use approval to fail, ok=%v err=%v", ok, err)
	}

	// 4) Verify Webhook delivery lease claim, conflict on active lease replay, failure -> dead_letter, and replay preserving event_id.
	claimed, err := ClaimDueWebhookDeliveries(ctx, store, baseNow, time.Minute, 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != "whdel_v3" || claimed[0].ClaimToken == "" {
		t.Fatalf("ClaimDueWebhookDeliveries unexpected: %+v err=%v", claimed, err)
	}
	if _, err := ResetWebhookDeliveryForReplay(ctx, store, "whdel_v3", baseNow.Add(10*time.Second)); !errors.Is(err, ErrDeliveryInProgress) {
		t.Fatalf("expected ErrDeliveryInProgress while lease active, got %v", err)
	}
	if ok, err := MarkWebhookDeliveryFailedOrDead(ctx, store.DB(), "whdel_v3", claimed[0].ClaimToken, DeliveryStatusDeadLetter, 502, "bad gateway", "upstream down", nil, baseNow.Add(15*time.Second)); err != nil || !ok {
		t.Fatalf("MarkWebhookDeliveryFailedOrDead: ok=%v err=%v", ok, err)
	}
	replayed, err := ResetWebhookDeliveryForReplay(ctx, store, "whdel_v3", baseNow.Add(20*time.Second))
	if err != nil || replayed.Status != DeliveryStatusPending || replayed.Attempts != 0 || replayed.EventID != "evt_v3" {
		t.Fatalf("ResetWebhookDeliveryForReplay unexpected: %+v err=%v", replayed, err)
	}

	// 5) Verify MCP Token prefix lookup (including legacy empty-prefix rows), revocation, and persistent send quota events.
	if cands, err := ListMCPTokensByPrefix(ctx, store.DB(), "mh_pat_12345678"); err != nil || len(cands) != 1 || cands[0].ID != "mcptok_v3" {
		t.Fatalf("ListMCPTokensByPrefix should include legacy empty-prefix row: %+v err=%v", cands, err)
	}
	if err := InsertMCPAuditLog(ctx, store.DB(), &MCPAuditLog{
		TokenID: "mcptok_v3", ToolName: "send_draft", AccountID: "acc_v3", Outcome: "succeeded", CreatedAt: baseNow.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("InsertMCPAuditLog: %v", err)
	}
	// Persistent mcp_send_quota_events: atomic reserve, exceed check, release frees slot, commit is irreversible.
	if err := store.WithTx(ctx, func(tx *sql.Tx) error {
		h, d, err := ReserveMCPSendQuotaTx(ctx, tx, "mcp:mcptok_v3:q1", "mcptok_v3", "drf_v3", "acc_v3", 1, 2, baseNow)
		if err != nil || h != 1 || d != 1 {
			return fmt.Errorf("reserve q1 unexpected h=%d d=%d err=%w", h, d, err)
		}
		if _, _, err := ReserveMCPSendQuotaTx(ctx, tx, "mcp:mcptok_v3:q2", "mcptok_v3", "drf_v3", "acc_v3", 1, 2, baseNow); !errors.Is(err, ErrMCPSendQuotaExceeded) {
			return fmt.Errorf("expected ErrMCPSendQuotaExceeded on q2, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("ReserveMCPSendQuotaTx: %v", err)
	}
	if err := ReleaseMCPSendQuota(ctx, store.DB(), "mcp:mcptok_v3:q1", baseNow.Add(time.Second)); err != nil {
		t.Fatalf("ReleaseMCPSendQuota: %v", err)
	}
	if h, d, err := CountMCPSendQuotaUsage(ctx, store.DB(), "mcptok_v3", baseNow.Add(2*time.Second)); err != nil || h != 0 || d != 0 {
		t.Fatalf("expected released quota usage 0/0, got %d/%d err=%v", h, d, err)
	}
	if err := store.WithTx(ctx, func(tx *sql.Tx) error {
		_, _, err := ReserveMCPSendQuotaTx(ctx, tx, "mcp:mcptok_v3:q1", "mcptok_v3", "drf_v3", "acc_v3", 1, 2, baseNow.Add(3*time.Second))
		return err
	}); err != nil {
		t.Fatalf("re-reserve q1 after release: %v", err)
	}
	if err := CommitMCPSendQuota(ctx, store.DB(), "mcp:mcptok_v3:q1", baseNow.Add(4*time.Second)); err != nil {
		t.Fatalf("CommitMCPSendQuota: %v", err)
	}
	// Release after commit MUST be a no-op!
	if err := ReleaseMCPSendQuota(ctx, store.DB(), "mcp:mcptok_v3:q1", baseNow.Add(5*time.Second)); err != nil {
		t.Fatalf("ReleaseMCPSendQuota after commit: %v", err)
	}
	if h, d, err := CountMCPSendQuotaUsage(ctx, store.DB(), "mcptok_v3", baseNow.Add(6*time.Second)); err != nil || h != 1 || d != 1 {
		t.Fatalf("committed quota must remain counted 1/1, got %d/%d err=%v", h, d, err)
	}
	if err := RevokeMCPToken(ctx, store.DB(), "mcptok_v3", baseNow); err != nil {
		t.Fatalf("RevokeMCPToken: %v", err)
	}
	tokensAfter, _ := ListMCPTokens(ctx, store.DB())
	if len(tokensAfter) != 1 || tokensAfter[0].Enabled || tokensAfter[0].RevokedAt == nil {
		t.Fatalf("expected token revoked, got %+v", tokensAfter)
	}
}

func TestMigrationV5ToV6ClientGrants(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v5.sqlite")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := legacy.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,name TEXT NOT NULL,applied_at TEXT NOT NULL)")
	stamp := FormatTime(time.Now())
	for _, m := range migrations[:5] {
		exec(m.SQL)
		exec("INSERT INTO schema_migrations VALUES(?,?,?)", m.Version, m.Name, stamp)
	}
	exec("INSERT INTO accounts(id,name,created_at,updated_at) VALUES('legacy','legacy',?,?)", stamp, stamp)
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	if ro, err := OpenReadOnly(ctx, path); !errors.Is(err, ErrIncompatibleSchema) {
		if ro != nil {
			ro.Close()
		}
		t.Fatalf("v5 readonly preflight: %v", err)
	}
	for range 2 {
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		var name string
		var legacyTables, triggers int
		err = s.DB().QueryRow(`SELECT name,
 (SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('client_grants','client_used_refresh','client_cursors','app_settings')),
 (SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'client_%')
 FROM schema_migrations WHERE version=6 AND EXISTS(SELECT 1 FROM accounts WHERE id='legacy')`).Scan(&name, &legacyTables, &triggers)
		if err != nil || name != "client_device_grants" || legacyTables != 0 || triggers != 0 {
			t.Fatalf("v5->latest upgrade: %s legacyTables=%d triggers=%d err=%v", name, legacyTables, triggers, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrationV10ToV11SlimmingAndExternalFTS(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v10.sqlite")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := legacy.Exec(query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	exec("CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,name TEXT NOT NULL,applied_at TEXT NOT NULL)")
	stamp := FormatTime(time.Now().UTC())
	for _, m := range migrations {
		if m.Version > 10 {
			break
		}
		exec(m.SQL)
		exec("INSERT INTO schema_migrations VALUES(?,?,?)", m.Version, m.Name, stamp)
	}
	// Deliberately simulate an older DB whose messages_fts stored duplicate content
	// (creating messages_fts_content) so v11 must convert it to external content.
	exec("DROP TRIGGER IF EXISTS messages_ai; DROP TRIGGER IF EXISTS messages_ad; DROP TRIGGER IF EXISTS messages_au; DROP TABLE IF EXISTS messages_fts;")
	exec("CREATE VIRTUAL TABLE messages_fts USING fts5(subject, from_text, to_text, text_body, tokenize='trigram')")
	exec("INSERT INTO accounts(id,name,created_at,updated_at) VALUES('acc_v10','Legacy',?,?)", stamp, stamp)
	exec(`INSERT INTO messages(id,account_id,subject,from_text,to_text,text_body,html_body,date_utc,received_at,archive_rel_path,content_sha256,raw_size,state,inbox_active,created_at,updated_at)
		VALUES('msg_v10_1','acc_v10','Invoice V10','alice@example.com','bob@example.com','Invoice body 9988','<html><body>huge html payload</body></html>',?,?,'raw/2026/01/m1.eml','sha_v10_1',512,'ARCHIVED_LOCAL',1,?,?)`,
		stamp, stamp, stamp, stamp)
	exec(`INSERT INTO messages(id,account_id,subject,from_text,to_text,text_body,html_body,date_utc,received_at,archive_rel_path,content_sha256,raw_size,state,inbox_active,created_at,updated_at)
		VALUES('msg_v10_htmlonly','acc_v10','HTML Only','alice@example.com','bob@example.com','','<p>only html</p>',?,?,'raw/2026/01/m2.eml','sha_v10_2',256,'ARCHIVED_LOCAL',1,?,?)`,
		stamp, stamp, stamp, stamp)
	exec(`INSERT INTO attachments(id,message_id,part_id,filename,content_type,size,content_id,is_inline)
		VALUES('att_v10_1','msg_v10_1','1.2','invoice.pdf','application/pdf',1024,'',0)`)
	exec("INSERT INTO app_settings(key,value,updated_at) VALUES('legacy_k','v',?)", stamp)

	var contentShadowBefore int
	if err := legacy.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='messages_fts_content'").Scan(&contentShadowBefore); err != nil {
		t.Fatal(err)
	}
	if contentShadowBefore != 1 {
		t.Fatalf("expected messages_fts_content before v11 migration, got %d", contentShadowBefore)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	// Open twice to verify v10->v11 upgrade and idempotency.
	for i := range 2 {
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatalf("open #%d: %v", i+1, err)
		}
		var droppedCount, contentShadowAfter int
		if err := s.DB().QueryRow(`SELECT
			(SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('client_grants','client_used_refresh','client_cursors','app_settings')),
			(SELECT count(*) FROM sqlite_master WHERE type='table' AND name='messages_fts_content')`).Scan(&droppedCount, &contentShadowAfter); err != nil {
			t.Fatal(err)
		}
		if droppedCount != 0 {
			t.Fatalf("expected legacy tables dropped, found %d", droppedCount)
		}
		if contentShadowAfter != 0 {
			t.Fatalf("expected external-content FTS5 without messages_fts_content shadow table, got %d", contentShadowAfter)
		}
		var htmlNonEmpty int
		if err := s.DB().QueryRow(`SELECT count(*) FROM messages WHERE html_body != ''`).Scan(&htmlNonEmpty); err != nil {
			t.Fatal(err)
		}
		if htmlNonEmpty != 0 {
			t.Fatalf("expected all messages.html_body cleared, found %d non-empty", htmlNonEmpty)
		}
		atts, err := ListAttachmentsByMessage(ctx, s.DB(), "msg_v10_1")
		wantSHA := ""
		if i == 1 {
			wantSHA = "deadbeef"
		}
		if err != nil || len(atts) != 1 || atts[0].ContentSHA256 != wantSHA {
			t.Fatalf("ListAttachmentsByMessage after v11 (iter %d): atts=%+v err=%v", i, atts, err)
		}
		if err := UpdateAttachmentSHA256(ctx, s.DB(), "att_v10_1", "deadbeef"); err != nil {
			t.Fatalf("UpdateAttachmentSHA256: %v", err)
		}
		// FTS5 search must find existing row rebuilt into external-content index.
		items, err := SearchMessages(ctx, s.DB(), SearchFilter{Query: "9988"})
		if err != nil || len(items) != 1 || items[0].ID != "msg_v10_1" {
			t.Fatalf("FTS search after v11: items=%+v err=%v", items, err)
		}
		// HTML-only backfill candidates must still be discoverable via archive_rel_path even with html_body cleared.
		cands, err := ListHTMLOnlyBackfillCandidates(ctx, s.DB())
		if err != nil || len(cands) != 1 || cands[0].ID != "msg_v10_htmlonly" {
			t.Fatalf("ListHTMLOnlyBackfillCandidates after v11: cands=%+v err=%v", cands, err)
		}
		if err := RebuildMessagesFTS(ctx, s.DB()); err != nil {
			t.Fatalf("RebuildMessagesFTS: %v", err)
		}
		// Verify merged nav aggregates match individual queries.
		agg, err := GetNavMessageAggregates(ctx, s.DB())
		if err != nil {
			t.Fatalf("GetNavMessageAggregates: %v", err)
		}
		if agg.Unified.Inbox != 2 || agg.AccountCounts["acc_v10"].TotalCount != 2 {
			t.Fatalf("unexpected nav aggregates: %+v", agg)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
