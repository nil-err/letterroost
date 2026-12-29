package db

type migration struct {
	Version int
	Name    string
	SQL     string
}

var migrations = []migration{
	{
		Version: 1,
		Name:    "initial_schema",
		SQL: `
CREATE TABLE IF NOT EXISTS accounts (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	email TEXT NOT NULL DEFAULT '',
	provider_type TEXT NOT NULL DEFAULT 'generic',
	imap_host TEXT NOT NULL DEFAULT '',
	imap_port INTEGER NOT NULL DEFAULT 993,
	smtp_host TEXT NOT NULL DEFAULT '',
	smtp_port INTEGER NOT NULL DEFAULT 465,
	auth_type TEXT NOT NULL DEFAULT 'password',
	encrypted_credentials TEXT NOT NULL DEFAULT '',
	sensitivity TEXT NOT NULL DEFAULT 'personal' CHECK (sensitivity IN ('personal', 'work')),
	archive_trigger TEXT NOT NULL DEFAULT 'manual' CHECK (archive_trigger IN ('manual', 'auto')),
	remote_remove_mode TEXT NOT NULL DEFAULT 'expunge' CHECK (remote_remove_mode IN ('remove_inbox_label', 'expunge', 'move_trash')),
	allow_custom_from INTEGER NOT NULL DEFAULT 0,
	allowed_from_domains_json TEXT NOT NULL DEFAULT '[]',
	uidvalidity INTEGER NOT NULL DEFAULT 0,
	last_uid INTEGER NOT NULL DEFAULT 0,
	sent_uidvalidity INTEGER NOT NULL DEFAULT 0,
	sent_last_uid INTEGER NOT NULL DEFAULT 0,
	sync_status TEXT NOT NULL DEFAULT 'idle',
	last_sync_at TEXT,
	last_error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS account_identities (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	email TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	reply_to TEXT NOT NULL DEFAULT '',
	signature TEXT NOT NULL DEFAULT '',
	is_default INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	UNIQUE(account_id, email)
);
CREATE INDEX IF NOT EXISTS idx_account_identities_account_id ON account_identities(account_id);

CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	message_id_header TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	in_reply_to TEXT NOT NULL DEFAULT '',
	references_json TEXT NOT NULL DEFAULT '[]',
	delivered_to TEXT NOT NULL DEFAULT '',
	from_json TEXT NOT NULL DEFAULT '[]',
	from_text TEXT NOT NULL DEFAULT '',
	to_json TEXT NOT NULL DEFAULT '[]',
	to_text TEXT NOT NULL DEFAULT '',
	cc_json TEXT NOT NULL DEFAULT '[]',
	bcc_json TEXT NOT NULL DEFAULT '[]',
	subject TEXT NOT NULL DEFAULT '',
	snippet TEXT NOT NULL DEFAULT '',
	text_body TEXT NOT NULL DEFAULT '',
	html_body TEXT NOT NULL DEFAULT '',
	date_utc TEXT NOT NULL,
	received_at TEXT NOT NULL,
	is_sent INTEGER NOT NULL DEFAULT 0,
	is_read INTEGER NOT NULL DEFAULT 0,
	is_starred INTEGER NOT NULL DEFAULT 0,
	archive_rel_path TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	raw_size INTEGER NOT NULL,
	parse_warning TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL CHECK (state IN (
		'DISCOVERED',
		'FETCHED_TEMP',
		'ARCHIVED_LOCAL',
		'ARCHIVE_REQUESTED',
		'REMOTE_REMOVING',
		'REMOTE_REMOVED',
		'REMOTE_REMOVE_FAILED'
	)),
	inbox_active INTEGER NOT NULL DEFAULT 1,
	imap_mailbox TEXT NOT NULL DEFAULT '',
	imap_uidvalidity INTEGER NOT NULL DEFAULT 0,
	imap_uid INTEGER NOT NULL DEFAULT 0,
	remote_removed_at TEXT,
	remote_remove_error TEXT NOT NULL DEFAULT '',
	remote_remove_attempts INTEGER NOT NULL DEFAULT 0,
	remote_remove_claim_token TEXT NOT NULL DEFAULT '',
	remote_remove_claimed_until TEXT,
	next_retry_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

-- Three-level deduplication & operational indexes.
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_imap_cursor
	ON messages(account_id, imap_mailbox, imap_uidvalidity, imap_uid)
	WHERE imap_uid > 0 AND imap_mailbox != '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_account_sha256
	ON messages(account_id, content_sha256);
CREATE INDEX IF NOT EXISTS idx_messages_content_sha256
	ON messages(content_sha256);
CREATE INDEX IF NOT EXISTS idx_messages_message_id_header
	ON messages(message_id_header)
	WHERE message_id_header != '';
CREATE INDEX IF NOT EXISTS idx_messages_account_date
	ON messages(account_id, date_utc DESC);
CREATE INDEX IF NOT EXISTS idx_messages_inbox_date
	ON messages(inbox_active, date_utc DESC);
CREATE INDEX IF NOT EXISTS idx_messages_state_retry
	ON messages(state, next_retry_at);
CREATE INDEX IF NOT EXISTS idx_messages_state_claim
	ON messages(state, remote_remove_claimed_until);
CREATE INDEX IF NOT EXISTS idx_messages_thread_id
	ON messages(thread_id)
	WHERE thread_id != '';

-- FTS5 trigram full-text search index synchronized via triggers.
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	subject,
	from_text,
	to_text,
	text_body,
	content='messages',
	content_rowid='rowid',
	tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, subject, from_text, to_text, text_body)
	VALUES (new.rowid, new.subject, new.from_text, new.to_text, new.text_body);
END;

CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, subject, from_text, to_text, text_body)
	VALUES ('delete', old.rowid, old.subject, old.from_text, old.to_text, old.text_body);
END;

CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF subject, from_text, to_text, text_body ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, subject, from_text, to_text, text_body)
	VALUES ('delete', old.rowid, old.subject, old.from_text, old.to_text, old.text_body);
	INSERT INTO messages_fts(rowid, subject, from_text, to_text, text_body)
	VALUES (new.rowid, new.subject, new.from_text, new.to_text, new.text_body);
END;

CREATE TABLE IF NOT EXISTS attachments (
	id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	part_id TEXT NOT NULL DEFAULT '',
	filename TEXT NOT NULL DEFAULT '',
	content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	size INTEGER NOT NULL DEFAULT 0,
	content_id TEXT NOT NULL DEFAULT '',
	is_inline INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_attachments_message_id ON attachments(message_id);

CREATE TABLE IF NOT EXISTS folders (
	id TEXT PRIMARY KEY,
	path TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL CHECK (kind IN ('system', 'collection', 'legacy')),
	parent_path TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS folder_items (
	folder_id TEXT NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
	message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	collection_rel_path TEXT NOT NULL DEFAULT '',
	copied_at TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (folder_id, message_id)
);
CREATE INDEX IF NOT EXISTS idx_folder_items_message_id ON folder_items(message_id);

CREATE TABLE IF NOT EXISTS triage_rules (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	priority INTEGER NOT NULL DEFAULT 100,
	account_id TEXT NOT NULL DEFAULT '',
	match_from TEXT NOT NULL DEFAULT '',
	match_to TEXT NOT NULL DEFAULT '',
	match_subject TEXT NOT NULL DEFAULT '',
	action_copy_folder_path TEXT NOT NULL DEFAULT '',
	action_auto_archive INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_triage_rules_enabled_priority ON triage_rules(enabled, priority);

CREATE TABLE IF NOT EXISTS drafts (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	from_address TEXT NOT NULL DEFAULT '',
	from_name TEXT NOT NULL DEFAULT '',
	to_json TEXT NOT NULL DEFAULT '[]',
	cc_json TEXT NOT NULL DEFAULT '[]',
	bcc_json TEXT NOT NULL DEFAULT '[]',
	subject TEXT NOT NULL DEFAULT '',
	text_body TEXT NOT NULL DEFAULT '',
	html_body TEXT NOT NULL DEFAULT '',
	reply_to_message_id TEXT NOT NULL DEFAULT '',
	approval_token_hash TEXT NOT NULL DEFAULT '',
	approval_expires_at TEXT,
	created_by TEXT NOT NULL DEFAULT 'web',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_drafts_account_id ON drafts(account_id);

CREATE TABLE IF NOT EXISTS webhook_subscriptions (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	url TEXT NOT NULL,
	encrypted_secret TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	events_json TEXT NOT NULL DEFAULT '["mail.received"]',
	account_filter_json TEXT NOT NULL DEFAULT '[]',
	body_mode TEXT NOT NULL DEFAULT 'snippet_200' CHECK (body_mode IN ('full', 'snippet_200', 'metadata_only')),
	include_work_accounts INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS webhook_deliveries (
	id TEXT PRIMARY KEY,
	subscription_id TEXT NOT NULL REFERENCES webhook_subscriptions(id) ON DELETE CASCADE,
	event_id TEXT NOT NULL,
	event_type TEXT NOT NULL,
	message_id TEXT NOT NULL DEFAULT '',
	account_id TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivering', 'delivered', 'failed', 'dead_letter')),
	attempts INTEGER NOT NULL DEFAULT 0,
	last_status_code INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	next_retry_at TEXT,
	delivered_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_status_retry ON webhook_deliveries(status, next_retry_at);
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_subscription ON webhook_deliveries(subscription_id, created_at DESC);

CREATE TABLE IF NOT EXISTS mcp_tokens (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	scopes_json TEXT NOT NULL DEFAULT '["read","organize","draft"]',
	account_scopes_json TEXT NOT NULL DEFAULT '[]',
	enabled INTEGER NOT NULL DEFAULT 1,
	rate_limit_per_hour INTEGER NOT NULL DEFAULT 20,
	rate_limit_per_day INTEGER NOT NULL DEFAULT 100,
	last_used_at TEXT,
	expires_at TEXT,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS mcp_audit_logs (
	id TEXT PRIMARY KEY,
	token_id TEXT NOT NULL DEFAULT '',
	tool_name TEXT NOT NULL,
	account_id TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	args_summary_json TEXT NOT NULL DEFAULT '{}',
	outcome TEXT NOT NULL,
	error_message TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mcp_audit_logs_created_at ON mcp_audit_logs(created_at DESC);
`,
	},
	{
		Version: 2,
		Name:    "oauth_states_and_settings",
		SQL: `
CREATE TABLE IF NOT EXISTS oauth_states (
	state TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	provider TEXT NOT NULL CHECK (provider IN ('google', 'microsoft')),
	code_verifier TEXT NOT NULL,
	redirect_uri TEXT NOT NULL,
	return_base_url TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_oauth_states_account_id ON oauth_states(account_id);
CREATE INDEX IF NOT EXISTS idx_oauth_states_expires_at ON oauth_states(expires_at);

CREATE TABLE IF NOT EXISTS app_settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

ALTER TABLE accounts ADD COLUMN remote_binding_gen INTEGER NOT NULL DEFAULT 1;
ALTER TABLE messages ADD COLUMN remote_msg_id TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN remote_binding_gen INTEGER NOT NULL DEFAULT 1;
`,
	},
	{
		Version: 3,
		Name:    "m2_drafts_attachments_send_idempotency",
		SQL: `
ALTER TABLE accounts ADD COLUMN append_sent_imap INTEGER NOT NULL DEFAULT 0;
ALTER TABLE messages ADD COLUMN x_original_to TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN envelope_to TEXT NOT NULL DEFAULT '';

ALTER TABLE drafts ADD COLUMN reply_to TEXT NOT NULL DEFAULT '';
ALTER TABLE drafts ADD COLUMN mode TEXT NOT NULL DEFAULT 'compose';
ALTER TABLE drafts ADD COLUMN in_reply_to TEXT NOT NULL DEFAULT '';
ALTER TABLE drafts ADD COLUMN references_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE drafts ADD COLUMN forward_source_message_id TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS draft_attachments (
	id TEXT PRIMARY KEY,
	draft_id TEXT NOT NULL REFERENCES drafts(id) ON DELETE CASCADE,
	filename TEXT NOT NULL,
	content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	size INTEGER NOT NULL DEFAULT 0,
	storage_rel_path TEXT NOT NULL DEFAULT '',
	source_message_id TEXT NOT NULL DEFAULT '',
	source_attachment_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_draft_attachments_draft_id ON draft_attachments(draft_id);

CREATE TABLE IF NOT EXISTS send_idempotency (
	idempotency_key TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	draft_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL CHECK (status IN ('sending', 'delivered_pending_archive', 'delivery_uncertain', 'sent', 'failed')),
	message_id TEXT NOT NULL DEFAULT '',
	from_address TEXT NOT NULL DEFAULT '',
	message_id_header TEXT NOT NULL DEFAULT '',
	pending_archive_tmp_path TEXT NOT NULL DEFAULT '',
	pending_bcc_json TEXT NOT NULL DEFAULT '[]',
	pending_date_utc TEXT NOT NULL DEFAULT '',
	error_message TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_send_idempotency_created_at ON send_idempotency(created_at);
`,
	},
	{
		Version: 4,
		Name:    "m3_webhooks_mcp_approvals",
		SQL: `
ALTER TABLE webhook_subscriptions ADD COLUMN account_exclude_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE webhook_subscriptions ADD COLUMN folder_filter_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE webhook_subscriptions ADD COLUMN keyword_filter TEXT NOT NULL DEFAULT '';
ALTER TABLE webhook_subscriptions ADD COLUMN work_body_mode TEXT NOT NULL DEFAULT 'metadata_only';

ALTER TABLE webhook_deliveries ADD COLUMN claim_token TEXT NOT NULL DEFAULT '';
ALTER TABLE webhook_deliveries ADD COLUMN claimed_until TEXT;
ALTER TABLE webhook_deliveries ADD COLUMN last_response_body TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_status_claim ON webhook_deliveries(status, claimed_until);
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_created_at ON webhook_deliveries(created_at DESC);

ALTER TABLE mcp_tokens ADD COLUMN token_prefix TEXT NOT NULL DEFAULT '';
ALTER TABLE mcp_tokens ADD COLUMN revoked_at TEXT;
ALTER TABLE mcp_tokens ADD COLUMN max_recipients_per_message INTEGER NOT NULL DEFAULT 20;
CREATE INDEX IF NOT EXISTS idx_mcp_tokens_prefix ON mcp_tokens(token_prefix);

ALTER TABLE drafts ADD COLUMN approval_content_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE drafts ADD COLUMN approval_approved_at TEXT;

ALTER TABLE draft_attachments ADD COLUMN content_sha256 TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS mcp_send_quota_events (
	idempotency_key TEXT PRIMARY KEY,
	token_id TEXT NOT NULL,
	draft_id TEXT NOT NULL DEFAULT '',
	account_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL CHECK (status IN ('reserved', 'committed', 'released')),
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mcp_send_quota_token_status_created ON mcp_send_quota_events(token_id, status, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_mcp_audit_logs_token_tool_time ON mcp_audit_logs(token_id, tool_name, outcome, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_mcp_audit_logs_token_created ON mcp_audit_logs(token_id, created_at DESC);
`,
	},
	{
		Version: 5,
		Name:    "m5_webhook_scmax_channel",
		SQL: `
ALTER TABLE webhook_subscriptions ADD COLUMN target_type TEXT NOT NULL DEFAULT 'generic' CHECK (target_type IN ('generic', 'scmax'));
ALTER TABLE webhook_subscriptions ADD COLUMN scmax_tags_json TEXT NOT NULL DEFAULT '[]';
`,
	},
	{
		Version: 6,
		Name:    "client_device_grants",
		SQL: `
CREATE TABLE client_grants (
 id TEXT PRIMARY KEY NOT NULL, registration TEXT NOT NULL,
 account TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
 scopes TEXT NOT NULL, access_hash TEXT NOT NULL UNIQUE, refresh_hash TEXT NOT NULL UNIQUE,
 access_until INTEGER NOT NULL, idle_until INTEGER NOT NULL, hard_until INTEGER NOT NULL,
 last_access INTEGER NOT NULL, UNIQUE(id,account)
);
CREATE TABLE client_used_refresh (
 hash TEXT PRIMARY KEY NOT NULL, device TEXT NOT NULL REFERENCES client_grants(id) ON DELETE CASCADE
);
CREATE INDEX client_used_device ON client_used_refresh(device);
CREATE TABLE client_cursors (
 hash TEXT PRIMARY KEY NOT NULL, device TEXT NOT NULL, account TEXT NOT NULL,
 seq INTEGER NOT NULL, expires INTEGER NOT NULL,
 FOREIGN KEY(device,account) REFERENCES client_grants(id,account) ON DELETE CASCADE
);
CREATE INDEX client_cursor_device ON client_cursors(device,account);
CREATE INDEX client_cursor_expiry ON client_cursors(expires);
`,
	},
	{
		Version: 7,
		Name:    "web_authenticator",
		SQL: `
CREATE TABLE web_authenticator (
 id INTEGER PRIMARY KEY CHECK(id=1), sealed TEXT NOT NULL
);
INSERT INTO web_authenticator VALUES(1,'fresh');
CREATE TRIGGER web_authenticator_no_reset BEFORE UPDATE ON web_authenticator
 WHEN NEW.sealed='fresh' BEGIN SELECT RAISE(ABORT,'cannot reset authenticator'); END;
`,
	},
	{
		Version: 8,
		Name:    "draft_send_lookup",
		SQL: `
CREATE INDEX idx_send_idempotency_active_draft ON send_idempotency(draft_id)
WHERE draft_id != '' AND status != 'failed';
`,
	},
	{
		Version: 9,
		Name:    "web_session_revocation",
		SQL: `
CREATE TABLE web_session_revoked (
 jti TEXT PRIMARY KEY NOT NULL,
 expires_at INTEGER NOT NULL
);
CREATE INDEX web_session_revoked_expiry ON web_session_revoked(expires_at);
`,
	},
	{
		Version: 10,
		Name:    "message_text_body_derived",
		SQL: `
ALTER TABLE messages ADD COLUMN text_body_derived INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		Version: 11,
		Name:    "slim_external_fts_drop_legacy_clear_html_and_att_sha256",
		SQL: `
DROP INDEX IF EXISTS client_cursor_expiry;
DROP INDEX IF EXISTS client_cursor_device;
DROP TABLE IF EXISTS client_cursors;
DROP INDEX IF EXISTS client_used_device;
DROP TABLE IF EXISTS client_used_refresh;
DROP TABLE IF EXISTS client_grants;
DROP TABLE IF EXISTS app_settings;

ALTER TABLE attachments ADD COLUMN content_sha256 TEXT NOT NULL DEFAULT '';

UPDATE messages SET html_body = '' WHERE html_body != '';

DROP TRIGGER IF EXISTS messages_ai;
DROP TRIGGER IF EXISTS messages_ad;
DROP TRIGGER IF EXISTS messages_au;
DROP TABLE IF EXISTS messages_fts;

CREATE VIRTUAL TABLE messages_fts USING fts5(
	subject,
	from_text,
	to_text,
	text_body,
	content='messages',
	content_rowid='rowid',
	tokenize='trigram'
);

CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, subject, from_text, to_text, text_body)
	VALUES (new.rowid, new.subject, new.from_text, new.to_text, new.text_body);
END;

CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, subject, from_text, to_text, text_body)
	VALUES ('delete', old.rowid, old.subject, old.from_text, old.to_text, old.text_body);
END;

CREATE TRIGGER messages_au AFTER UPDATE OF subject, from_text, to_text, text_body ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, subject, from_text, to_text, text_body)
	VALUES ('delete', old.rowid, old.subject, old.from_text, old.to_text, old.text_body);
	INSERT INTO messages_fts(rowid, subject, from_text, to_text, text_body)
	VALUES (new.rowid, new.subject, new.from_text, new.to_text, new.text_body);
END;

INSERT INTO messages_fts(messages_fts) VALUES ('rebuild');
`,
	},
	{
		Version: 12,
		Name:    "stateful_sessions_reauth_recovery_audit",
		SQL: `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	session_kind TEXT NOT NULL CHECK (session_kind IN ('web', 'mobile')),
	token_hash TEXT NOT NULL UNIQUE,
	token_prefix TEXT NOT NULL DEFAULT '',
	username TEXT NOT NULL,
	epoch TEXT NOT NULL DEFAULT '',
	platform TEXT NOT NULL CHECK (platform IN ('web', 'ios', 'macos')),
	device_label TEXT NOT NULL DEFAULT '',
	created_ip TEXT NOT NULL DEFAULT '',
	user_agent TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	last_seen_at TEXT,
	expires_at TEXT NOT NULL,
	absolute_expires_at TEXT NOT NULL,
	reauthed_at TEXT,
	revoked_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_sessions_active_user
	ON sessions(username, created_at DESC)
	WHERE revoked_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_sessions_expires
	ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS totp_recovery_codes (
	id TEXT PRIMARY KEY,
	username TEXT NOT NULL,
	code_hash TEXT NOT NULL UNIQUE,
	used_at TEXT,
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_totp_recovery_active
	ON totp_recovery_codes(username)
	WHERE used_at IS NULL;

CREATE TABLE IF NOT EXISTS auth_audit_logs (
	id TEXT PRIMARY KEY,
	occurred_at TEXT NOT NULL,
	actor_kind TEXT NOT NULL,
	actor_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	event TEXT NOT NULL,
	target_type TEXT NOT NULL DEFAULT '',
	target_id TEXT NOT NULL DEFAULT '',
	outcome TEXT NOT NULL,
	error_code TEXT NOT NULL DEFAULT '',
	ip TEXT NOT NULL DEFAULT '',
	user_agent TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_auth_audit_occurred
	ON auth_audit_logs(occurred_at DESC);
`,
	},
}
