import type { NavAccount } from './types'

export interface SyncIssueSummary {
  badge: string
  summary: string
  severity: 'auth' | 'error'
}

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

export function describeSyncIssue(syncStatus: string, lastError?: string): SyncIssueSummary {
  const detail = (lastError || '').toLowerCase()

  if (detail.includes('unsafe login')) {
    return {
      badge: '策略拒绝',
      summary: '邮箱策略拒绝登录，请检查客户端授权或安全设置',
      severity: 'auth',
    }
  }
  if (
    syncStatus === 'auth_error' ||
    detail.includes('oauth') ||
    detail.includes('invalid_grant') ||
    detail.includes('xoauth2') ||
    detail.includes('auth failed') ||
    detail.includes('authentication') ||
    detail.includes('login failed') ||
    detail.includes('invalid credentials') ||
    detail.includes('unauthorized')
  ) {
    return {
      badge: '认证失效',
      summary: '认证已失效，请前往设置重新授权或更新密码',
      severity: 'auth',
    }
  }
  if (detail.includes('timeout') || detail.includes('deadline exceeded') || detail.includes('timed out')) {
    return {
      badge: '连接超时',
      summary: '连接上游邮箱超时，系统将自动退避重试',
      severity: 'error',
    }
  }
  if (
    detail.includes('eof') ||
    detail.includes('closed') ||
    detail.includes('broken pipe') ||
    detail.includes('connection reset')
  ) {
    return {
      badge: '连接中断',
      summary: '上游连接意外中断，可点击立即重试',
      severity: 'error',
    }
  }
  if (detail.includes('tls:') || detail.includes('x509:') || detail.includes('certificate')) {
    return {
      badge: '证书异常',
      summary: 'TLS 证书校验失败，请检查邮箱主机与端口设置',
      severity: 'error',
    }
  }
  if (detail.includes('select inbox') || detail.includes('imap no')) {
    return {
      badge: '无法打开收件箱',
      summary: '服务端拒绝读取收件箱，请检查邮箱 IMAP 设置',
      severity: 'error',
    }
  }
  return {
    badge: '同步异常',
    summary: '邮箱同步失败，可点击立即重试或前往设置查看',
    severity: 'error',
  }
}

export function sanitizeSyncDetail(lastError?: string, maxLen = 160): string {
  const raw = (lastError || '').trim()
  if (!raw) return ''
  const redacted = raw
    .replace(/\bBearer\s+[A-Za-z0-9._~+/=-]+/gi, 'Bearer [REDACTED]')
    .replace(/(password|pass|token|secret)\s*[:=]\s*\S+/gi, '$1=[REDACTED]')
    .replace(/\s+/g, ' ')
    .trim()
  if (redacted.length <= maxLen) return redacted
  return `${redacted.slice(0, maxLen - 1)}…`
}
