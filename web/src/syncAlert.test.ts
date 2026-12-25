import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { describeSyncIssue, formatSafeSyncDiagnostic, getSyncErrorAccounts } from './syncAlert.ts'
import type { NavAccount } from './types.ts'

function makeAccount(overrides: Partial<NavAccount>): NavAccount {
  return {
    id: 'acc_1',
    name: 'TestBox',
    email: 'user@example.org',
    provider_type: 'generic',
    sensitivity: 'personal',
    sync_status: 'ok',
    last_error: '',
    inbox_count: 0,
    unread_count: 0,
    sent_count: 0,
    total_count: 0,
    months: [],
    ...overrides,
  }
}

describe('Web sync error alert helpers (LR-06)', () => {
  it('filters error and auth_error accounts with auth_error prioritized first', () => {
    const accounts: NavAccount[] = [
      makeAccount({ id: 'a1', name: 'Healthy', sync_status: 'ok' }),
      makeAccount({ id: 'a2', name: 'Zeta', sync_status: 'error', last_error: 'eof: IMAP connection closed unexpectedly' }),
      makeAccount({ id: 'a3', name: 'Alpha', sync_status: 'auth_error', last_error: 'oauth_refresh_failed: invalid_grant (http 400)' }),
      makeAccount({ id: 'a4', name: 'Disabled', sync_status: 'disabled' }),
      makeAccount({ id: 'a5', name: 'Syncing', sync_status: 'syncing' }),
    ]

    const result = getSyncErrorAccounts(accounts)
    assert.deepEqual(
      result.map((a) => a.id),
      ['a3', 'a2'],
    )
  })

  it('classifies unsafe login, auth_error, timeout, eof, tls, and select inbox into allowlisted codes and Chinese labels', () => {
    const unsafe = describeSyncIssue('auth_error', 'select INBOX: imap_unsafe_login: mailbox policy rejected login (unsafe login)')
    assert.equal(unsafe.severity, 'auth')
    assert.equal(unsafe.code, 'imap_unsafe_login')
    assert.equal(unsafe.stage, 'select INBOX')
    assert.equal(unsafe.badge, '策略拒绝')

    const oauth = describeSyncIssue('auth_error', 'oauth_refresh_failed: invalid_grant (http 400)')
    assert.equal(oauth.severity, 'auth')
    assert.equal(oauth.code, 'oauth_refresh_failed')
    assert.equal(oauth.badge, '认证失效')

    const timeout = describeSyncIssue('error', 'select INBOX: timeout: IMAP operation timed out')
    assert.equal(timeout.severity, 'error')
    assert.equal(timeout.code, 'timeout')
    assert.equal(timeout.stage, 'select INBOX')
    assert.equal(timeout.badge, '连接超时')

    const eof = describeSyncIssue('error', 'dial/auth: eof: IMAP connection closed unexpectedly')
    assert.equal(eof.severity, 'error')
    assert.equal(eof.code, 'eof')
    assert.equal(eof.stage, 'dial/auth')
    assert.equal(eof.badge, '连接中断')

    const tls = describeSyncIssue('error', 'dial/auth: tls: TLS handshake or certificate verification failed')
    assert.equal(tls.severity, 'error')
    assert.equal(tls.code, 'tls')
    assert.equal(tls.badge, '证书异常')

    const sel = describeSyncIssue('error', 'select INBOX: imap_no: IMAP server rejected command (NO)')
    assert.equal(sel.severity, 'error')
    assert.equal(sel.code, 'imap_no')
    assert.equal(sel.badge, '无法打开收件箱')
  })

  it('never echoes arbitrary raw last_error containing Basic Auth, URL userinfo, or JSON-quoted secrets', () => {
    const dangerousPayloads = [
      'Authorization: Basic YWRtaW46c3VwZXJzZWNyZXQ= failed login',
      'dial failed for https://alice:TopSecretPass99@proxy.example.org:8443/token',
      'upstream returned {"access_token":"eyJ_secret_jwt_123","client_secret":"cs_secret_456","password":"json_pw_789"}',
      'untrusted_stage_secret_token_000: something failed',
    ]

    const forbidden = [
      'YWRtaW46c3VwZXJzZWNyZXQ=',
      'TopSecretPass99',
      'alice:TopSecretPass99',
      'eyJ_secret_jwt_123',
      'cs_secret_456',
      'json_pw_789',
      'untrusted_stage_secret_token_000',
    ]

    for (const raw of dangerousPayloads) {
      const issue = describeSyncIssue('error', raw)
      const diag = formatSafeSyncDiagnostic('error', raw)
      const combined = `${issue.code}|${issue.badge}|${issue.summary}|${issue.stage || ''}|${diag}`
      for (const secret of forbidden) {
        assert.ok(!combined.includes(secret), `leaked secret ${secret} in ${combined}`)
      }
      assert.ok(diag.startsWith('错误分类：'), `expected controlled diagnostic prefix, got ${diag}`)
    }
  })
})
