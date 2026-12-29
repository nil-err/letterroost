import assert from 'node:assert/strict'
import { afterEach, describe, it } from 'node:test'
import {
  api,
  ApiError,
  setReauthHandler,
  setReauthUpdatedListener,
  setSessionExpiredListener,
} from './api.ts'

const originalFetch = globalThis.fetch

function jsonResponse(status: number, body: Record<string, unknown>, headers?: Record<string, string>): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...(headers || {}) },
  })
}

afterEach(() => {
  globalThis.fetch = originalFetch
  setReauthHandler(null)
  setReauthUpdatedListener(null)
  setSessionExpiredListener(null)
})

describe('api dual-key error parsing and 403 reauth_required replay', () => {
  it('intercepts 403 reauth_required, updates reauth_expires_at, and replays original write once', async () => {
    const calls: string[] = []
    let attempt = 0
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      calls.push(`${init?.method || 'GET'} ${url}`)
      if (url === './api/mcp/tokens' && attempt === 0) {
        attempt++
        return jsonResponse(403, {
          code: 'reauth_required',
          error: 'reauth_required',
          message: 'password verification required',
          details: { reauth_window_seconds: 600 },
        })
      }
      if (url === './api/mcp/tokens' && attempt === 1) {
        attempt++
        return jsonResponse(201, {
          token: { id: 'tok_1', name: 'CLI', token_prefix: 'lr_pat_12345678', scopes: ['read'], account_scopes: [], enabled: true, status: 'active', rate_limit_per_hour: 20, rate_limit_per_day: 50, max_recipients_per_message: 20, created_at: '2026-12-30T00:00:00Z' },
          plaintext_token: 'lr_pat_secret',
        })
      }
      throw new Error(`unexpected fetch: ${url}`)
    }) as typeof fetch

    let updatedExpiry: string | null = null
    let challengeWindow = 0
    setReauthUpdatedListener((exp) => {
      updatedExpiry = exp
    })
    setReauthHandler(async (info) => {
      challengeWindow = info.windowSeconds
      return {
        reauthed: true,
        reauth_expires_at: '2026-12-30T04:10:00Z',
        reauth_window_seconds: 600,
      }
    })

    const res = await api.createMCPToken({ name: 'CLI', scopes: ['read'] })
    assert.equal(res.plaintext_token, 'lr_pat_secret')
    assert.equal(challengeWindow, 600)
    assert.equal(updatedExpiry, '2026-12-30T04:10:00Z')
    assert.deepEqual(calls, ['POST ./api/mcp/tokens', 'POST ./api/mcp/tokens'])
  })

  it('does not loop infinitely if replayed request still returns 403 reauth_required', async () => {
    let reauthCalls = 0
    let fetchCalls = 0
    globalThis.fetch = (async () => {
      fetchCalls++
      return jsonResponse(403, {
        code: 'reauth_required',
        error: 'reauth_required',
        message: 'password verification required',
        details: { reauth_window_seconds: 600 },
      })
    }) as typeof fetch

    setReauthHandler(async () => {
      reauthCalls++
      return {
        reauthed: true,
        reauth_expires_at: '2026-12-30T04:10:00Z',
        reauth_window_seconds: 600,
      }
    })

    await assert.rejects(
      () => api.revokeSession('ses_other'),
      (err: unknown) => err instanceof ApiError && err.status === 403 && err.isReauthRequired,
    )
    assert.equal(reauthCalls, 1)
    assert.equal(fetchCalls, 2)
  })

  it('throws reauth_cancelled cleanly when user dismisses Reauth modal without clearing session', async () => {
    let expiredCalled = false
    setSessionExpiredListener(() => {
      expiredCalled = true
    })
    setReauthHandler(async () => null)

    globalThis.fetch = (async () =>
      jsonResponse(403, {
        code: 'reauth_required',
        error: 'reauth_required',
        message: 'password verification required',
        details: { reauth_window_seconds: 600 },
      })) as typeof fetch

    await assert.rejects(
      () => api.revokeAllSessions(),
      (err: unknown) => err instanceof ApiError && err.isReauthCancelled,
    )
    assert.equal(expiredCalled, false)
  })

  it('distinguishes 401 totp_required / totp_invalid from 401 session_expired', async () => {
    let expiredCount = 0
    setSessionExpiredListener(() => {
      expiredCount++
    })

    // 1. Login 401 totp_required MUST NOT trigger sessionExpiredListener
    globalThis.fetch = (async () =>
      jsonResponse(401, {
        code: 'totp_required',
        error: 'totp_required',
        message: 'totp code is required',
        totp_required: true,
        details: { totp_required: true },
      })) as typeof fetch

    await assert.rejects(
      () => api.login('admin', 'secret'),
      (err: unknown) =>
        err instanceof ApiError &&
        err.status === 401 &&
        err.code === 'totp_required' &&
        err.totpRequired === true &&
        err.isSessionExpired === false,
    )
    assert.equal(expiredCount, 0)

    // 2. TOTP confirm 401 totp_invalid MUST NOT trigger sessionExpiredListener
    globalThis.fetch = (async () =>
      jsonResponse(401, {
        code: 'totp_invalid',
        error: 'totp_invalid',
        message: 'invalid totp code',
        totp_required: true,
        details: { totp_required: true },
      })) as typeof fetch

    await assert.rejects(
      () => api.confirmTOTP('enr_1', '000000'),
      (err: unknown) =>
        err instanceof ApiError &&
        err.code === 'totp_invalid' &&
        err.isSessionExpired === false,
    )
    assert.equal(expiredCount, 0)

    // 3. Protected endpoint 401 session_expired MUST trigger sessionExpiredListener
    globalThis.fetch = (async () =>
      jsonResponse(401, {
        code: 'session_expired',
        error: 'session_expired',
        message: 'unauthorized',
        authenticated: false,
        details: { reason: 'expired' },
      })) as typeof fetch

    await assert.rejects(
      () => api.listSessions(),
      (err: unknown) =>
        err instanceof ApiError &&
        err.code === 'session_expired' &&
        err.isSessionExpired === true,
    )
    assert.equal(expiredCount, 1)
  })

  it('parses 429 rate_limited retry_after_seconds from details or Retry-After header', async () => {
    globalThis.fetch = (async () =>
      jsonResponse(
        429,
        {
          code: 'rate_limited',
          error: 'rate_limited',
          message: 'too many failed login attempts',
          details: { retry_after_seconds: 185 },
        },
        { 'Retry-After': '185' },
      )) as typeof fetch

    await assert.rejects(
      () => api.reauth('wrong'),
      (err: unknown) =>
        err instanceof ApiError &&
        err.status === 429 &&
        err.code === 'rate_limited' &&
        err.retryAfterSeconds === 185,
    )
  })

  it('sends strictly recovery_code or totp_code on login, never both', async () => {
    const bodies: Record<string, unknown>[] = []
    globalThis.fetch = (async (_input: RequestInfo | URL, init?: RequestInit) => {
      bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
      return jsonResponse(200, { authenticated: true, username: 'admin', totp_enabled: true })
    }) as typeof fetch

    await api.login('admin', 'pass', { recovery_code: 'ABCD-EFGH-IJKL' })
    await api.login('admin', 'pass', { totp_code: '123456' })

    assert.deepEqual(bodies[0], { username: 'admin', password: 'pass', recovery_code: 'ABCD-EFGH-IJKL' })
    assert.deepEqual(bodies[1], { username: 'admin', password: 'pass', totp_code: '123456' })
  })
})
