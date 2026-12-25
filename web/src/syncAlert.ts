import type { NavAccount } from './types'

export interface SyncIssueSummary {
  code: string
  badge: string
  summary: string
  stage?: string
  severity: 'auth' | 'error'
}

const ALLOWED_STAGES = [
  'dial/auth',
  'select INBOX',
  'search INBOX',
  'fetch INBOX',
  'list mailboxes',
  'select Sent',
  'search Sent',
  'fetch Sent',
  'idle INBOX',
  'noop',
  'resolve credentials',
] as const

export function getSyncErrorAccounts(accounts: readonly NavAccount[] | undefined): NavAccount[] {
  if (!accounts || accounts.length === 0) return []
  return accounts
    .filter((acc) => acc.sync_status === 'auth_error' || acc.sync_status === 'error')
    .sort((a, b) => {
      if (a.sync_status !== b.sync_status) {
        return a.sync_status === 'auth_error' ? -1 : 1
      }
      return a.name.localeCompare(b.name)
    })
}

function extractAllowlistedStage(lastError?: string): string | undefined {
  const raw = (lastError || '').trim()
  if (!raw) return undefined
  for (const stage of ALLOWED_STAGES) {
    if (raw.startsWith(`${stage}:`)) {
      return stage
    }
  }
  return undefined
}

export function describeSyncIssue(syncStatus: string, lastError?: string): SyncIssueSummary {
  const stage = extractAllowlistedStage(lastError)
  const detail = (lastError || '').toLowerCase()

  if (detail.includes('imap_unsafe_login') || detail.includes('unsafe login')) {
    return {
      code: 'imap_unsafe_login',
      badge: '策略拒绝',
      summary: '邮箱策略拒绝登录，请检查客户端授权或安全设置',
      stage,
      severity: 'auth',
    }
  }
  if (detail.includes('oauth_missing_refresh_token')) {
    return {
      code: 'oauth_missing_refresh_token',
      badge: '认证失效',
      summary: '缺少 OAuth 刷新凭据，请前往设置重新授权',
      stage,
      severity: 'auth',
    }
  }
  if (detail.includes('oauth_provider_unconfigured') || detail.includes('oauth_provider_unsupported')) {
    return {
      code: detail.includes('oauth_provider_unconfigured')
        ? 'oauth_provider_unconfigured'
        : 'oauth_provider_unsupported',
      badge: '认证配置异常',
      summary: 'OAuth 授权服务未完成配置，请前往设置检查',
      stage,
      severity: 'auth',
    }
  }
  if (
    detail.includes('oauth_refresh_failed') ||
    detail.includes('invalid_grant') ||
    detail.includes('oauth')
  ) {
    return {
      code: 'oauth_refresh_failed',
      badge: '认证失效',
      summary: 'OAuth 授权已失效，请前往设置重新授权',
      stage,
      severity: 'auth',
    }
  }
  if (
    syncStatus === 'auth_error' ||
    detail.includes('auth_failed') ||
    detail.includes('xoauth2') ||
    detail.includes('auth failed') ||
    detail.includes('authentication') ||
    detail.includes('login failed') ||
    detail.includes('invalid credentials') ||
    detail.includes('unauthorized')
  ) {
    return {
      code: 'auth_failed',
      badge: '认证失效',
      summary: '认证已失效，请前往设置重新授权或更新密码',
      stage,
      severity: 'auth',
    }
  }
  if (
    detail.includes('timeout:') ||
    detail.includes('timeout') ||
    detail.includes('deadline exceeded') ||
    detail.includes('timed out')
  ) {
    return {
      code: 'timeout',
      badge: '连接超时',
      summary: '连接上游邮箱超时，系统将自动退避重试',
      stage,
      severity: 'error',
    }
  }
  if (
    detail.includes('eof:') ||
    detail.includes('eof') ||
    detail.includes('closed') ||
    detail.includes('broken pipe') ||
    detail.includes('connection reset')
  ) {
    return {
      code: 'eof',
      badge: '连接中断',
      summary: '上游连接意外中断，可点击立即重试',
      stage,
      severity: 'error',
    }
  }
  if (detail.includes('tls:') || detail.includes('x509:') || detail.includes('certificate')) {
    return {
      code: 'tls',
      badge: '证书异常',
      summary: 'TLS 证书校验失败，请检查邮箱主机与端口设置',
      stage,
      severity: 'error',
    }
  }
  if (detail.includes('network:')) {
    return {
      code: 'network',
      badge: '网络异常',
      summary: '无法连接上游邮箱服务器，请检查网络或主机配置',
      stage,
      severity: 'error',
    }
  }
  if (detail.includes('imap_no') || detail.includes('imap no') || stage === 'select INBOX') {
    return {
      code: 'imap_no',
      badge: '无法打开收件箱',
      summary: '服务端拒绝执行 IMAP 命令，请检查邮箱 IMAP 设置',
      stage,
      severity: 'error',
    }
  }
  if (detail.includes('imap_bad')) {
    return {
      code: 'imap_bad',
      badge: '协议异常',
      summary: '上游邮箱返回 IMAP 协议错误，请检查服务兼容性或重试',
      stage,
      severity: 'error',
    }
  }
  if (detail.includes('imap_bye')) {
    return {
      code: 'imap_bye',
      badge: '会话中断',
      summary: '上游邮箱主动关闭会话，系统将自动重连',
      stage,
      severity: 'error',
    }
  }
  if (detail.includes('truncated_fetch')) {
    return {
      code: 'truncated_fetch',
      badge: '拉取中断',
      summary: '拉取邮件内容不完整，系统将在下次同步重试',
      stage,
      severity: 'error',
    }
  }
  return {
    code: 'unknown',
    badge: '同步异常',
    summary: '邮箱同步失败，可点击立即重试或前往设置查看',
    stage,
    severity: 'error',
  }
}

// formatSafeSyncDiagnostic builds a display label strictly from allowlisted server error
// classes and stages, never echoing arbitrary raw last_error text into the UI.
export function formatSafeSyncDiagnostic(syncStatus: string, lastError?: string): string {
  const issue = describeSyncIssue(syncStatus, lastError)
  if (issue.stage) {
    return `错误分类：${issue.code} · 阶段：${issue.stage}`
  }
  return `错误分类：${issue.code}`
}
