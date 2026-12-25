import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { describeSyncIssue, getSyncErrorAccounts, sanitizeSyncDetail } from './syncAlert.ts'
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
      makeAccount({ id: 'a2', name: 'Zeta', sync_status: 'error', last_error: 'eof' }),
      makeAccount({ id: 'a3', name: 'Alpha', sync_status: 'auth_error', last_error: 'invalid_grant' }),
      makeAccount({ id: 'a4', name: 'Disabled', sync_status: 'disabled' }),
      makeAccount({ id: 'a5', name: 'Syncing', sync_status: 'syncing' }),
    ]

    const result = getSyncErrorAccounts(accounts)
    assert.deepEqual(
      result.map((a) => a.id),
      ['a3', 'a2'],
    )
  })

  it('classifies unsafe login, auth_error, timeout, eof, tls, and select inbox into human-readable Chinese labels', () => {
    const unsafe = describeSyncIssue('auth_error', 'select INBOX: NO Unsafe Login')
    assert.equal(unsafe.severity, 'auth')
    assert.equal(unsafe.badge, '策略拒绝')

    const oauth = describeSyncIssue('auth_error', 'oauth error invalid_grant')
    assert.equal(oauth.severity, 'auth')
    assert.equal(oauth.badge, '认证失效')

    const timeout = describeSyncIssue('error', 'imap SELECT timed out: context deadline exceeded')
    assert.equal(timeout.severity, 'error')
    assert.equal(timeout.badge, '连接超时')

    const eof = describeSyncIssue('error', 'imap ID failed: EOF')
    assert.equal(eof.severity, 'error')
    assert.equal(eof.badge, '连接中断')

    const tls = describeSyncIssue('error', 'x509: certificate signed by unknown authority')
    assert.equal(tls.severity, 'error')
    assert.equal(tls.badge, '证书异常')

    const sel = describeSyncIssue('error', 'select INBOX: server denied')
    assert.equal(sel.severity, 'error')
    assert.equal(sel.badge, '无法打开收件箱')
  })

  it('redacts accidental tokens or secrets and bounds detail length', () => {
    const cleaned = sanitizeSyncDetail('auth failed Bearer secretToken123 password=mysecretpass\n  extra  spaces')
    assert.ok(!cleaned.includes('secretToken123'))
    assert.ok(!cleaned.includes('mysecretpass'))
    assert.ok(cleaned.includes('Bearer [REDACTED]'))
    assert.ok(cleaned.includes('password=[REDACTED]'))

    const longText = sanitizeSyncDetail('A'.repeat(300), 40)
    assert.equal(longText.length, 40)
    assert.ok(longText.endsWith('…'))
  })
})
