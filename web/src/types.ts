export interface AuthMe {
  authenticated: boolean
  username: string
  user?: {
    id: string
    username: string
  }
  session_id?: string
  platform?: 'web' | 'ios' | 'macos' | string
  session_kind?: 'web' | 'mobile' | 'native' | string
  device_label?: string
  totp_enabled: boolean
  recovery_code_used?: boolean
  remaining_recovery_codes?: number
  reauth_expires_at?: string | null
  expires_at?: string
  absolute_expires_at?: string
}

export interface ReauthResponse {
  reauthed: true
  reauth_expires_at: string
  reauth_window_seconds: number
}

export interface SessionDTO {
  id: string
  session_kind: 'web' | 'mobile' | string
  platform: 'web' | 'ios' | 'macos' | string
  device_label: string
  created_at: string
  last_seen_at: string | null
  expires_at: string
  absolute_expires_at: string
  is_current: boolean
}

export interface TOTPStatusResponse {
  enabled: boolean
  confirmed_at: string | null
  remaining_recovery_codes: number
}

export interface TOTPStartResponse {
  enrollment_id: string
  secret_base32: string
  otpauth_uri: string
  expires_at: string
}

export interface TOTPRecoveryResponse {
  enabled: boolean
  recovery_codes: string[]
}

export interface TOTPDisableResponse {
  enabled: false
}

export interface BatchFlagFailure {
  id: string
  error: string
}

export interface BatchFlagsRequest {
  message_ids: string[]
  is_read?: boolean
  is_starred?: boolean
  collect?: boolean
}

export interface BatchFlagsResponse {
  updated: string[]
  failed: BatchFlagFailure[]
}

export interface QuickFilterState {
  unreadOnly: boolean
  starredOnly: boolean
  hasAttachment: boolean
}

export interface EmailAddress {
  name?: string
  address: string
}

export interface FolderRef {
  id: string
  path: string
  kind: string
}

export interface NavFolder {
  id: string
  path: string
  name: string
  parent_path: string
  kind: 'system' | 'collection' | 'legacy' | string
  count: number
}

export interface NavAccountMonth {
  year: string
  month: string
  ym: string
  count: number
}

export interface NavAccount {
  id: string
  name: string
  email: string
  provider_type: string
  sensitivity: 'personal' | 'work' | string
  sync_status: string
  last_sync_at?: string
  last_error: string
  inbox_count: number
  unread_count: number
  sent_count: number
  total_count: number
  months: NavAccountMonth[]
}

export interface UnifiedNavCounts {
  inbox: number
  inbox_unread: number
  starred: number
  drafts: number
  sent: number
  all: number
  legacy_temp: number
}

export interface NavTreeResponse {
  unified: UnifiedNavCounts
  folders: NavFolder[]
  accounts: NavAccount[]
}

export interface MessageSummary {
  id: string
  account_id: string
  account_name: string
  account_provider: string
  account_sensitivity: string
  thread_id: string
  from_text: string
  from: EmailAddress[]
  to_text: string
  subject: string
  snippet: string
  date_utc: string
  is_sent: boolean
  is_read: boolean
  is_starred: boolean
  state: string
  inbox_active: boolean
  has_attachments: boolean
  attachment_count: number
  folders: FolderRef[]
  remote_remove_error?: string
}

export interface MessageListResponse {
  items: MessageSummary[]
  total: number
  limit: number
  offset: number
}

export interface AttachmentMeta {
  id: string
  part_id: string
  filename: string
  content_type: string
  size: number
  content_id?: string
  is_inline: boolean
}

export interface ThreadItem {
  id: string
  from_text: string
  subject: string
  snippet: string
  date_utc: string
  is_sent: boolean
  is_read: boolean
  is_current: boolean
}

export interface MessageDetail {
  id: string
  account_id: string
  account_name: string
  account_email: string
  account_provider: string
  account_sensitivity: string
  remote_remove_mode: string
  message_id_header: string
  thread_id: string
  delivered_to: string
  from_text: string
  from: EmailAddress[]
  to_text: string
  to: EmailAddress[]
  cc: EmailAddress[]
  subject: string
  snippet: string
  text_body: string
  sanitized_html: string
  date_utc: string
  received_at: string
  is_sent: boolean
  is_read: boolean
  is_starred: boolean
  state: string
  inbox_active: boolean
  archive_rel_path: string
  raw_size: number
  parse_warning?: string
  remote_removed_at?: string
  remote_remove_error?: string
  attachments: AttachmentMeta[]
  folders: FolderRef[]
  thread: ThreadItem[]
}

export interface AccountIdentityDTO {
  id: string
  account_id: string
  email: string
  display_name: string
  reply_to: string
  signature: string
  is_default: boolean
  created_at: string
}

export interface AccountDTO {
  id: string
  name: string
  email: string
  provider_type: string
  imap_host: string
  imap_port: number
  smtp_host: string
  smtp_port: number
  auth_type: 'password' | 'oauth2'
  sensitivity: 'personal' | 'work'
  archive_trigger: 'manual' | 'auto'
  remote_remove_mode: 'remove_inbox_label' | 'expunge' | 'move_trash'
  allow_custom_from: boolean
  allowed_from_domains: string[]
  append_sent_imap: boolean
  identities: AccountIdentityDTO[]
  has_credentials: boolean
  oauth_connected: boolean
  oauth_provider?: string
  oauth_expiry?: string
  message_count: number
  skipped_count: number
  sync_status: string
  last_sync_at?: string
  last_error: string
  created_at: string
  updated_at: string
}

export interface ReplyFromSuggestion {
  address: string
  display_name: string
  reply_to: string
  signature: string
  identity_id?: string
  match_source: string
  is_custom: boolean
}

export interface ForwardAttachmentInfo {
  id: string
  part_id: string
  filename: string
  content_type: string
  size: number
  is_inline: boolean
}

export interface ComposeContextResponse {
  mode: 'reply' | 'reply_all' | 'forward'
  account_id: string
  account_name: string
  account_email: string
  account_sensitivity: 'personal' | 'work' | string
  allow_custom_from: boolean
  allowed_from_domains: string[]
  suggested_from: ReplyFromSuggestion
  identities: AccountIdentityDTO[]
  to: EmailAddress[]
  cc: EmailAddress[]
  subject: string
  in_reply_to: string
  references: string[]
  text_body: string
  reply_to_message_id: string
  forward_source_message_id: string
  forward_attachments: ForwardAttachmentInfo[]
}

export interface DraftAttachmentDTO {
  id: string
  draft_id: string
  filename: string
  content_type: string
  size: number
  is_forwarded: boolean
  source_message_id?: string
  source_attachment_id?: string
  created_at: string
}

export interface DraftDTO {
  id: string
  account_id: string
  account_name: string
  account_email: string
  account_sensitivity: 'personal' | 'work' | string
  from_address: string
  from_name: string
  reply_to: string
  mode: 'compose' | 'reply' | 'reply_all' | 'forward' | string
  to: EmailAddress[]
  cc: EmailAddress[]
  bcc: EmailAddress[]
  subject: string
  text_body: string
  html_body: string
  reply_to_message_id: string
  in_reply_to: string
  references: string[]
  forward_source_message_id: string
  attachments: DraftAttachmentDTO[]
  content_digest: string
  created_by: string
  mcp_approval_active?: boolean
  mcp_approval_expires_at?: string
  created_at: string
  updated_at: string
}

export interface SendResultResponse {
  sent: boolean
  deduplicated: boolean
  from_address: string
  message_id_header: string
  message: MessageSummary
}

export interface TriageRuleDTO {
  id: string
  name: string
  enabled: boolean
  priority: number
  account_id: string
  match_from: string
  match_to: string
  match_subject: string
  action_copy_folder_path: string
  action_auto_archive: boolean
  created_at: string
}

export interface OAuthStartResponse {
  auth_url: string
  state: string
  provider: string
  redirect_uri: string
}

export interface OAuthProviderReadiness {
  configured: boolean
  redirect_uri: string
}

export interface AccountTestResponse {
  ok: boolean
  imap: {
    ok: boolean
    latency_ms: number
    messages?: number
    error?: string
  }
  smtp: {
    tested: boolean
    ok: boolean
    latency_ms?: number
    error?: string
  }
}

export interface RuleDryRunSample {
  id: string
  account_id: string
  account_name?: string
  from_text: string
  subject: string
  date_utc: string
}

export interface RuleDryRunResponse {
  days: number
  total_scanned: number
  matched_count: number
  samples: RuleDryRunSample[]
}

export interface RuleReplayResponse {
  rule_id: string
  days: number
  total_scanned: number
  matched_count: number
  applied_count: number
  failed_count: number
  copied_count: number
  already_linked: number
  archived_count: number
  webhooks_enqueued: number
  truncated_count: number
}

export interface WebhookHistoryReplayResponse {
  subscription_id: string
  event_type: string
  days: number
  total_scanned: number
  matched_count: number
  enqueued_count: number
  dedup_skipped: number
  truncated: boolean
  next_cursor: string
}

export type WebhookTargetType = 'generic' | 'scmax'

export interface WebhookSubscriptionDTO {
  target_type: WebhookTargetType
  scmax_tags: string[]
  id: string
  name: string
  url: string
  has_secret: boolean
  enabled: boolean
  events: string[]
  account_filter: string[]
  account_exclude: string[]
  folder_filter: string[]
  keyword_filter: string
  body_mode: 'full' | 'snippet_200' | 'metadata_only' | string
  include_work_accounts: boolean
  work_body_mode: 'full' | 'snippet_200' | 'metadata_only' | string
  created_at: string
  updated_at: string
}

export interface WebhookDeliveryDTO {
  id: string
  subscription_id: string
  subscription_name?: string
  event_id: string
  event_type: string
  message_id?: string
  account_id?: string
  account_name?: string
  status: 'pending' | 'delivering' | 'delivered' | 'failed' | 'dead_letter' | string
  attempts: number
  last_status_code: number
  last_error?: string
  last_response_body?: string
  next_retry_at?: string
  delivered_at?: string
  created_at: string
  updated_at: string
}

export interface WebhookDeliveryListResponse {
  deliveries: WebhookDeliveryDTO[]
  total: number
  limit: number
  offset: number
}

export interface MCPSecurityPolicy {
  work_accounts_block_mcp_send: boolean
  draft_first_default: boolean
  require_human_approval_token: boolean
}

export interface MCPTokenDTO {
  id: string
  name: string
  token_prefix: string
  legacy_format?: boolean
  scopes: string[]
  account_scopes: string[]
  enabled: boolean
  status: 'active' | 'revoked' | 'expired' | string
  rate_limit_per_hour: number
  rate_limit_per_day: number
  max_recipients_per_message: number
  last_used_at?: string
  expires_at?: string
  revoked_at?: string
  created_at: string
}

export interface MCPTokenListResponse {
  tokens: MCPTokenDTO[]
  mcp_endpoint_path: string
  available_scopes: string[]
  default_scopes: string[]
  security_policy: MCPSecurityPolicy
}

export interface MCPAuditLogDTO {
  id: string
  token_id: string
  token_name?: string
  tool_name: string
  account_id?: string
  account_name?: string
  message_id?: string
  args_summary_json: string
  outcome: 'succeeded' | 'denied' | 'error' | 'deduplicated' | string
  error_message?: string
  created_at: string
}

export interface MCPAuditLogListResponse {
  logs: MCPAuditLogDTO[]
  total: number
  limit: number
  offset: number
}

export interface DraftApprovalResult {
  draft_id: string
  approval_token: string
  expires_at: string
  content_digest: string
}

export type ActiveSelection =
  | { kind: 'view'; view: 'inbox' | 'starred' | 'drafts' | 'sent' | 'all' | 'legacy_temp'; label: string }
  | { kind: 'folder'; folderPath: string; label: string }
  | { kind: 'account'; accountId: string; accountName: string; month?: string; label: string }
  | { kind: 'sent'; accountId?: string; accountName?: string; label: string }
