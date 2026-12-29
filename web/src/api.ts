import type {
  AccountDTO,
  AccountIdentityDTO,
  AccountTestResponse,
  AuthMe,
  BatchFlagsRequest,
  BatchFlagsResponse,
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
  ReauthResponse,
  RuleDryRunResponse,
  RuleReplayResponse,
  SendResultResponse,
  SessionDTO,
  TOTPDisableResponse,
  TOTPRecoveryResponse,
  TOTPStartResponse,
  TOTPStatusResponse,
  TriageRuleDTO,
  WebhookDeliveryDTO,
  WebhookDeliveryListResponse,
  WebhookHistoryReplayResponse,
  WebhookSubscriptionDTO,
  WebhookTargetType,
} from './types'

export interface ApiErrorExtra {
  code?: string
  details?: Record<string, unknown>
  totp_required?: boolean
  retry_after_seconds?: number
}

export class ApiError extends Error {
  status: number
  code: string
  details?: Record<string, unknown>
  totpRequired?: boolean
  retryAfterSeconds?: number

  constructor(status: number, message: string, extra?: ApiErrorExtra) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = extra?.code || ''
    this.details = extra?.details
    this.totpRequired = extra?.totp_required
    this.retryAfterSeconds = extra?.retry_after_seconds
  }

  get isReauthRequired(): boolean {
    return this.status === 403 && this.code === 'reauth_required'
  }

  get isReauthCancelled(): boolean {
    return this.code === 'reauth_cancelled'
  }

  get isSessionExpired(): boolean {
    if (this.status !== 401) return false
    if (
      this.code === 'totp_required' ||
      this.code === 'totp_invalid' ||
      this.code === 'invalid_credentials'
    ) {
      return false
    }
    return this.code === 'session_expired' || this.code === 'session_required' || !this.totpRequired
  }
}

export interface ReauthChallengeInfo {
  windowSeconds: number
  message: string
}

export type ReauthHandler = (info: ReauthChallengeInfo) => Promise<ReauthResponse | null>

let reauthHandler: ReauthHandler | null = null
let reauthUpdatedListener: ((expiresAt: string | null) => void) | null = null
let sessionExpiredListener: ((err: ApiError) => void) | null = null
let inflightReauth: Promise<ReauthResponse | null> | null = null

export function setReauthHandler(handler: ReauthHandler | null): void {
  reauthHandler = handler
}

export function setReauthUpdatedListener(listener: ((expiresAt: string | null) => void) | null): void {
  reauthUpdatedListener = listener
}

export function setSessionExpiredListener(listener: ((err: ApiError) => void) | null): void {
  sessionExpiredListener = listener
}

const KNOWN_CODE_MESSAGES: Record<string, string> = {
  invalid_credentials: '用户名或密码不正确',
  totp_required: '请输入 6 位动态验证码或一次性恢复码',
  totp_invalid: '动态码或恢复码无效、已使用，请等待下一组后重试',
  session_expired: '当前登录会话已失效，请重新登录',
  session_required: '请先登录工作台',
  reauth_required: '此敏感操作需要先验证当前管理员密码（10 分钟内有效）',
  cross_site_request: '跨站或来源校验未通过，请刷新页面后重试',
  credential_not_allowed: '当前凭据无权访问此接口',
  rate_limited: '尝试次数过多，请稍后再试',
  totp_unavailable: '服务端未启用或暂不可用两步验证',
}

function asObject(value: unknown): Record<string, unknown> | undefined {
  return value && typeof value === 'object' && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : undefined
}

function parseRetryAfter(data: Record<string, unknown>, details: Record<string, unknown> | undefined, res: Response): number | undefined {
  if (typeof details?.retry_after_seconds === 'number' && Number.isFinite(details.retry_after_seconds)) {
    return Math.max(1, Math.ceil(details.retry_after_seconds))
  }
  if (typeof data.retry_after_seconds === 'number' && Number.isFinite(data.retry_after_seconds)) {
    return Math.max(1, Math.ceil(data.retry_after_seconds))
  }
  const header = res.headers?.get?.('Retry-After')
  if (header) {
    const parsed = Number(header)
    if (Number.isFinite(parsed) && parsed > 0) {
      return Math.ceil(parsed)
    }
  }
  return undefined
}

export function parseApiError(status: number, data: Record<string, unknown>, res: Response): ApiError {
  const details = asObject(data.details)
  const rawCode = typeof data.code === 'string' && data.code.trim() ? data.code.trim() : ''
  const rawError = typeof data.error === 'string' && data.error.trim() ? data.error.trim() : ''
  const rawMessage = typeof data.message === 'string' && data.message.trim() ? data.message.trim() : ''

  const code = rawCode || (rawError && /^[a-z0-9_]+$/.test(rawError) ? rawError : '')
  const totpRequired =
    Boolean(data.totp_required) ||
    Boolean(details?.totp_required) ||
    code === 'totp_required' ||
    code === 'totp_invalid'
  const retryAfterSeconds = parseRetryAfter(data, details, res)

  let message = KNOWN_CODE_MESSAGES[code] || ''
  if (!message) {
    if (rawMessage && rawMessage !== code) {
      message = rawMessage
    } else if (rawError && rawError !== code) {
      message = rawError
    } else if (rawMessage) {
      message = rawMessage
    } else if (rawError) {
      message = rawError
    } else {
      message = `请求失败 (HTTP ${status})`
    }
  }

  return new ApiError(status, message, {
    code,
    details,
    totp_required: totpRequired,
    retry_after_seconds: retryAfterSeconds,
  })
}

async function requestReauth(info: ReauthChallengeInfo): Promise<ReauthResponse | null> {
  if (!reauthHandler) return null
  if (!inflightReauth) {
    inflightReauth = reauthHandler(info).finally(() => {
      inflightReauth = null
    })
  }
  return inflightReauth
}

interface InternalFetchOptions {
  replayed?: boolean
  skipReauth?: boolean
  skipSessionExpired?: boolean
}

export async function apiFetch<T>(
  relPath: string,
  init?: RequestInit,
  internal?: InternalFetchOptions,
): Promise<T> {
  const cleanPath = relPath.replace(/^\/+/, '')
  // Strictly relative ./api/... URL so both root (/) and reverse-proxy (/mail/) work identically.
  const url = `./api/${cleanPath}`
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
      const parsed = JSON.parse(text) as unknown
      data = asObject(parsed) ?? { error: text }
    } catch {
      data = { error: text }
    }
  }

  if (!res.ok) {
    const err = parseApiError(res.status, data, res)

    if (
      err.isReauthRequired &&
      !internal?.replayed &&
      !internal?.skipReauth &&
      cleanPath !== 'auth/reauth' &&
      reauthHandler
    ) {
      const winRaw = err.details?.reauth_window_seconds
      const windowSeconds = typeof winRaw === 'number' && winRaw > 0 ? winRaw : 600
      const reauthRes = await requestReauth({
        windowSeconds,
        message: err.message,
      })
      if (!reauthRes) {
        throw new ApiError(403, '已取消安全复验', { code: 'reauth_cancelled' })
      }
      reauthUpdatedListener?.(reauthRes.reauth_expires_at)
      return apiFetch<T>(relPath, init, { ...internal, replayed: true })
    }

    if (
      err.isSessionExpired &&
      !internal?.skipSessionExpired &&
      cleanPath !== 'auth/login' &&
      cleanPath !== 'auth/me' &&
      cleanPath !== 'auth/logout'
    ) {
      sessionExpiredListener?.(err)
    }

    throw err
  }

  return data as T
}

export const api = {
  // Auth
  me: () => apiFetch<AuthMe>('auth/me', undefined, { skipSessionExpired: true }),
  login: (
    username: string,
    password: string,
    secondFactor?: string | { totp_code?: string; recovery_code?: string },
  ) => {
    const payload: Record<string, string> = { username, password }
    if (typeof secondFactor === 'string') {
      if (secondFactor.trim()) {
        payload.totp_code = secondFactor.trim()
      }
    } else if (secondFactor) {
      if (secondFactor.recovery_code?.trim()) {
        payload.recovery_code = secondFactor.recovery_code.trim()
      } else if (secondFactor.totp_code?.trim()) {
        payload.totp_code = secondFactor.totp_code.trim()
      }
    }
    return apiFetch<AuthMe>(
      'auth/login',
      {
        method: 'POST',
        body: JSON.stringify(payload),
      },
      { skipReauth: true, skipSessionExpired: true },
    )
  },
  logout: () =>
    apiFetch<{ ok: boolean; revoked?: boolean }>(
      'auth/logout',
      { method: 'POST', body: '{}' },
      { skipReauth: true, skipSessionExpired: true },
    ),
  reauth: async (password: string) => {
    const res = await apiFetch<ReauthResponse>(
      'auth/reauth',
      {
        method: 'POST',
        body: JSON.stringify({ password }),
      },
      { skipReauth: true },
    )
    reauthUpdatedListener?.(res.reauth_expires_at)
    return res
  },

  // Active Sessions
  listSessions: () => apiFetch<{ sessions: SessionDTO[] }>('auth/sessions'),
  revokeSession: (id: string) =>
    apiFetch<{ revoked: boolean }>(`auth/sessions/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  revokeAllSessions: () =>
    apiFetch<{ revoked: boolean }>('auth/sessions/revoke-all', {
      method: 'POST',
      body: '{}',
    }),

  // TOTP & Recovery Codes
  getTOTPStatus: () => apiFetch<TOTPStatusResponse>('auth/totp'),
  startTOTP: (oldCode?: string) => {
    const body: Record<string, string> = {}
    if (oldCode && oldCode.trim()) {
      body.old_code = oldCode.trim()
    }
    return apiFetch<TOTPStartResponse>('auth/totp/start', {
      method: 'POST',
      body: JSON.stringify(body),
    })
  },
  confirmTOTP: (enrollmentId: string, totpCode: string) =>
    apiFetch<TOTPRecoveryResponse>('auth/totp/confirm', {
      method: 'POST',
      body: JSON.stringify({
        enrollment_id: enrollmentId,
        totp_code: totpCode.trim(),
      }),
    }),
  disableTOTP: (opts: { totp_code?: string; recovery_code?: string }) => {
    const body: Record<string, string> = {}
    if (opts.recovery_code?.trim()) {
      body.recovery_code = opts.recovery_code.trim()
    } else if (opts.totp_code?.trim()) {
      body.totp_code = opts.totp_code.trim()
    }
    return apiFetch<TOTPDisableResponse>('auth/totp/disable', {
      method: 'POST',
      body: JSON.stringify(body),
    })
  },
  regenerateRecoveryCodes: (totpCode: string) =>
    apiFetch<TOTPRecoveryResponse>('auth/totp/recovery-codes', {
      method: 'POST',
      body: JSON.stringify({ totp_code: totpCode.trim() }),
    }),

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
  batchFlags: (payload: BatchFlagsRequest) =>
    apiFetch<BatchFlagsResponse>('messages/batch-flags', {
      method: 'POST',
      body: JSON.stringify(payload),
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
