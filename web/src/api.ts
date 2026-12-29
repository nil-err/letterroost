import type {
  AccountDTO,
  AccountIdentityDTO,
  AccountTestResponse,
  AuthMe,
  ComposeContextResponse,
  DraftApprovalResult,
  DraftAttachmentDTO,
  DraftDTO,
  MCPAuditLogListResponse,
  MCPTokenDTO,
  MCPTokenListResponse,
  MessageDetail,
  MessageListResponse,
  NavFolder,
  NavTreeResponse,
  OAuthProviderReadiness,
  OAuthStartResponse,
  RuleDryRunResponse,
  RuleReplayResponse,
  SendResultResponse,
  TriageRuleDTO,
  WebhookDeliveryDTO,
  WebhookDeliveryListResponse,
  WebhookHistoryReplayResponse,
  WebhookSubscriptionDTO,
  WebhookTargetType,
} from './types'

export class ApiError extends Error {
  status: number
  totpRequired?: boolean
  retryAfterSeconds?: number

  constructor(status: number, message: string, extra?: { totp_required?: boolean; retry_after_seconds?: number }) {
    super(message)
    this.status = status
    this.totpRequired = extra?.totp_required
    this.retryAfterSeconds = extra?.retry_after_seconds
  }
}

async function apiFetch<T>(relPath: string, init?: RequestInit): Promise<T> {
  // Strictly relative ./api/... URL so both root (/) and reverse-proxy (/mail/) work identically.
  const url = `./api/${relPath.replace(/^\/+/, '')}`
  const headers = new Headers(init?.headers)
  if (!headers.has('Accept')) {
    headers.set('Accept', 'application/json')
  }
  if (init?.body && !(init.body instanceof FormData) && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }

  const res = await fetch(url, {
    credentials: 'same-origin',
    ...init,
    headers,
  })

  const text = await res.text()
  let data: Record<string, unknown> = {}
  if (text) {
    try {
      data = JSON.parse(text) as Record<string, unknown>
    } catch {
      data = { error: text }
    }
  }

  if (!res.ok) {
    const msg = typeof data.error === 'string' && data.error ? data.error : `请求失败 (HTTP ${res.status})`
    throw new ApiError(res.status, msg, {
      totp_required: Boolean(data.totp_required),
      retry_after_seconds: typeof data.retry_after_seconds === 'number' ? data.retry_after_seconds : undefined,
    })
  }

  return data as T
}

export const api = {
  // Auth
  me: () => apiFetch<AuthMe>('auth/me'),
  login: (username: string, password: string, totp_code: string) =>
    apiFetch<AuthMe>('auth/login', {
      method: 'POST',
      body: JSON.stringify({ username, password, totp_code }),
    }),
  logout: () => apiFetch<{ ok: boolean }>('auth/logout', { method: 'POST', body: '{}' }),

  // Nav
  navTree: () => apiFetch<NavTreeResponse>('nav/tree'),

  // Messages
  listMessages: (params: Record<string, string | number | boolean | undefined>) => {
    const q = new URLSearchParams()
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== '' && v !== false) {
        q.set(k, String(v))
      }
    }
    const qs = q.toString()
    return apiFetch<MessageListResponse>(qs ? `messages?${qs}` : 'messages')
  },
  getMessage: (id: string) => apiFetch<{ message: MessageDetail }>(`messages/${encodeURIComponent(id)}`),
  rawUrl: (id: string) => `./api/messages/${encodeURIComponent(id)}/raw`,
  attachmentUrl: (msgId: string, attId: string, inline = false) =>
    `./api/messages/${encodeURIComponent(msgId)}/attachments/${encodeURIComponent(attId)}${inline ? '?inline=1' : ''}`,
  archiveMessage: (id: string, copy_to_folder_path?: string, note?: string) =>
    apiFetch<{ id: string; state: string; inbox_active: boolean }>(`messages/${encodeURIComponent(id)}/archive`, {
      method: 'POST',
      body: JSON.stringify({ copy_to_folder_path: copy_to_folder_path || '', note: note || '' }),
    }),
  batchArchive: (message_ids: string[], copy_to_folder_path?: string) =>
    apiFetch<{ archived: string[]; failed: { id: string; error: string }[] }>('messages/batch-archive', {
      method: 'POST',
      body: JSON.stringify({ message_ids, copy_to_folder_path: copy_to_folder_path || '' }),
    }),
  updateFlags: (id: string, flags: { is_read?: boolean; is_starred?: boolean }) =>
    apiFetch<{ id: string; is_read: boolean; is_starred: boolean }>(`messages/${encodeURIComponent(id)}/flags`, {
      method: 'POST',
      body: JSON.stringify(flags),
    }),

  // Folders
  createFolder: (path: string) =>
    apiFetch<{ folder: NavFolder }>('folders', {
      method: 'POST',
      body: JSON.stringify({ path }),
    }),
  renameFolder: (id: string, path: string) =>
    apiFetch<{ folder: NavFolder }>(`folders/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify({ path }),
    }),
  deleteFolder: (id: string) =>
    apiFetch<{ deleted: boolean }>(`folders/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  copyToFolder: (msgId: string, folder_path: string, note?: string) =>
    apiFetch<{ folder_id: string; folder_path: string }>(`messages/${encodeURIComponent(msgId)}/folders`, {
      method: 'POST',
      body: JSON.stringify({ folder_path, note: note || '' }),
    }),
  removeFromFolder: (msgId: string, folderId: string) =>
    apiFetch<{ removed: boolean }>(`messages/${encodeURIComponent(msgId)}/folders/${encodeURIComponent(folderId)}`, {
      method: 'DELETE',
    }),

  // Accounts & OAuth
  listAccounts: () =>
    apiFetch<{ accounts: AccountDTO[]; oauth_providers?: Record<string, OAuthProviderReadiness> }>('accounts'),
  createAccount: (payload: Record<string, unknown>) =>
    apiFetch<{ account: AccountDTO }>('accounts', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  testAccount: (payload: Record<string, unknown>) =>
    apiFetch<AccountTestResponse>('accounts/test', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateAccount: (id: string, payload: Record<string, unknown>) =>
    apiFetch<{ account: AccountDTO }>(`accounts/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify(payload),
    }),
  deleteAccount: (id: string) =>
    apiFetch<{ deleted: boolean }>(`accounts/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  disableAccount: (id: string) =>
    apiFetch<{ disabled: boolean; account: AccountDTO }>(`accounts/${encodeURIComponent(id)}/disable`, {
      method: 'POST',
      body: '{}',
    }),
  syncAccount: (id: string) =>
    apiFetch<{ queued: boolean }>(`accounts/${encodeURIComponent(id)}/sync`, {
      method: 'POST',
      body: '{}',
    }),
  startOAuth: (id: string, provider?: string, redirect_uri?: string, return_base_url?: string) =>
    apiFetch<OAuthStartResponse>(`accounts/${encodeURIComponent(id)}/oauth/start`, {
      method: 'POST',
      body: JSON.stringify({
        provider: provider || '',
        redirect_uri: redirect_uri || '',
        return_base_url: return_base_url || '',
      }),
    }),
  manualOAuthCallback: (id: string, callback_url: string) =>
    apiFetch<{ account?: AccountDTO }>(`accounts/${encodeURIComponent(id)}/oauth/manual-callback`, {
      method: 'POST',
      body: JSON.stringify({ callback_url }),
    }),

  // Triage Rules
  listRules: () => apiFetch<{ rules: TriageRuleDTO[] }>('rules'),
  createRule: (payload: Record<string, unknown>) =>
    apiFetch<{ rule: TriageRuleDTO }>('rules', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateRule: (id: string, payload: Record<string, unknown>) =>
    apiFetch<{ rule: TriageRuleDTO }>(`rules/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify(payload),
    }),
  deleteRule: (id: string) =>
    apiFetch<{ deleted: boolean }>(`rules/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  dryRunRule: (payload: Record<string, unknown>, id?: string) =>
    apiFetch<RuleDryRunResponse>(id ? `rules/${encodeURIComponent(id)}/dry-run` : 'rules/dry-run', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  replayRule: (id: string, payload: { days?: number; limit?: number; apply_auto_archive?: boolean; emit_webhooks?: boolean }) =>
    apiFetch<RuleReplayResponse>(`rules/${encodeURIComponent(id)}/replay`, {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  // Account Identities (M2)
  listIdentities: (accountId: string) =>
    apiFetch<{ identities: AccountIdentityDTO[] }>(`accounts/${encodeURIComponent(accountId)}/identities`),
  createIdentity: (accountId: string, payload: Record<string, unknown>) =>
    apiFetch<{ identity: AccountIdentityDTO }>(`accounts/${encodeURIComponent(accountId)}/identities`, {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateIdentity: (accountId: string, identityId: string, payload: Record<string, unknown>) =>
    apiFetch<{ identity: AccountIdentityDTO }>(
      `accounts/${encodeURIComponent(accountId)}/identities/${encodeURIComponent(identityId)}`,
      {
        method: 'PUT',
        body: JSON.stringify(payload),
      },
    ),
  deleteIdentity: (accountId: string, identityId: string) =>
    apiFetch<{ deleted: boolean }>(
      `accounts/${encodeURIComponent(accountId)}/identities/${encodeURIComponent(identityId)}`,
      {
        method: 'DELETE',
      },
    ),

  // Compose Context, Drafts & SMTP Send (M2)
  getComposeContext: (messageId: string, mode: 'reply' | 'reply_all' | 'forward') =>
    apiFetch<ComposeContextResponse>(
      `messages/${encodeURIComponent(messageId)}/compose-context?mode=${encodeURIComponent(mode)}`,
    ),
  listDrafts: (accountId?: string) => {
    const qs = accountId ? `?account_id=${encodeURIComponent(accountId)}` : ''
    return apiFetch<{ drafts: DraftDTO[] }>(`drafts${qs}`)
  },
  getDraft: (id: string) => apiFetch<{ draft: DraftDTO }>(`drafts/${encodeURIComponent(id)}`),
  createDraft: (payload: Record<string, unknown>) =>
    apiFetch<{ draft: DraftDTO }>('drafts', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateDraft: (id: string, payload: Record<string, unknown>, digest: string) =>
    apiFetch<{ draft: DraftDTO }>(`drafts/${encodeURIComponent(id)}`, {
      method: 'PUT',
      headers: { 'If-Match': JSON.stringify(digest) },
      body: JSON.stringify(payload),
    }),
  deleteDraft: (id: string) =>
    apiFetch<{ deleted: boolean }>(`drafts/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  uploadDraftAttachment: (draftId: string, file: File, digest: string) => {
    const fd = new FormData()
    fd.append('file', file, file.name)
    return apiFetch<{ attachment: DraftAttachmentDTO; content_digest: string }>(`drafts/${encodeURIComponent(draftId)}/attachments`, {
      method: 'POST',
      headers: { 'If-Match': JSON.stringify(digest) },
      body: fd,
    })
  },
  deleteDraftAttachment: (draftId: string, attId: string, digest: string) =>
    apiFetch<{ deleted: boolean; content_digest: string }>(
      `drafts/${encodeURIComponent(draftId)}/attachments/${encodeURIComponent(attId)}`,
      {
        method: 'DELETE',
        headers: { 'If-Match': JSON.stringify(digest) },
      },
    ),
  sendDraft: (draftId: string, idempotencyKey: string, digest: string) =>
    apiFetch<SendResultResponse>(`drafts/${encodeURIComponent(draftId)}/send`, {
      method: 'POST',
      body: JSON.stringify({ idempotency_key: idempotencyKey, expected_content_digest: digest }),
    }),
  approveDraftMCPSend: (draftId: string, expectedContentDigest: string, ttlMinutes = 15) =>
    apiFetch<DraftApprovalResult>(`drafts/${encodeURIComponent(draftId)}/approve-mcp-send`, {
      method: 'POST',
      body: JSON.stringify({
        expected_content_digest: expectedContentDigest,
        ttl_minutes: ttlMinutes,
      }),
    }),
  sendDirect: (payload: Record<string, unknown>) =>
    apiFetch<SendResultResponse>('send', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  // Webhooks & Outbox Deliveries (M3)
  listWebhooks: () =>
    apiFetch<{ webhooks: WebhookSubscriptionDTO[]; supported_events: string[]; supported_target_types?: WebhookTargetType[] }>('webhooks'),
  createWebhook: (payload: Record<string, unknown>) =>
    apiFetch<{ webhook: WebhookSubscriptionDTO; secret?: string }>('webhooks', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateWebhook: (id: string, payload: Record<string, unknown>) =>
    apiFetch<{ webhook: WebhookSubscriptionDTO; secret?: string }>(`webhooks/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify(payload),
    }),
  deleteWebhook: (id: string) =>
    apiFetch<{ deleted: boolean; id: string }>(`webhooks/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  testWebhook: (id: string) =>
    apiFetch<{ delivery: WebhookDeliveryDTO }>(`webhooks/${encodeURIComponent(id)}/test`, {
      method: 'POST',
      body: '{}',
    }),
  replayWebhookHistory: (id: string, payload: { days?: number; event_type?: string; limit?: number; cursor?: string }) =>
    apiFetch<WebhookHistoryReplayResponse>(`webhooks/${encodeURIComponent(id)}/replay-history`, {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  listWebhookDeliveries: (params: Record<string, string | number | undefined>) => {
    const q = new URLSearchParams()
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== '') {
        q.set(k, String(v))
      }
    }
    const qs = q.toString()
    return apiFetch<WebhookDeliveryListResponse>(qs ? `webhooks/deliveries?${qs}` : 'webhooks/deliveries')
  },
  replayWebhookDelivery: (id: string) =>
    apiFetch<{ delivery: WebhookDeliveryDTO }>(`webhooks/deliveries/${encodeURIComponent(id)}/replay`, {
      method: 'POST',
      body: '{}',
    }),

  // MCP Scoped PATs & Audit Logs (M3)
  listMCPTokens: () => apiFetch<MCPTokenListResponse>('mcp/tokens'),
  createMCPToken: (payload: Record<string, unknown>) =>
    apiFetch<{ token: MCPTokenDTO; plaintext_token: string }>('mcp/tokens', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  revokeMCPToken: (id: string, purge = false) =>
    apiFetch<{ revoked: boolean; deleted: boolean; id: string }>(
      `mcp/tokens/${encodeURIComponent(id)}${purge ? '?purge=1' : ''}`,
      {
        method: 'DELETE',
      },
    ),
  listMCPAuditLogs: (params: Record<string, string | number | undefined>) => {
    const q = new URLSearchParams()
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== '') {
        q.set(k, String(v))
      }
    }
    const qs = q.toString()
    return apiFetch<MCPAuditLogListResponse>(qs ? `mcp/audit-logs?${qs}` : 'mcp/audit-logs')
  },
}
