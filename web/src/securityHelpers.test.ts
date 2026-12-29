import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  formatCountdownMMSS,
  getRemainingSeconds,
  isLegacyTokenPrefix,
  platformDisplayName,
  sortSessionsForDisplay,
} from './securityHelpers.ts'
import type { SessionDTO } from './types.ts'

describe('Security center helper utilities', () => {
  it('formats countdowns cleanly with leading zeros', () => {
    assert.equal(formatCountdownMMSS(600), '10:00')
    assert.equal(formatCountdownMMSS(522), '08:42')
    assert.equal(formatCountdownMMSS(9), '00:09')
    assert.equal(formatCountdownMMSS(-5), '00:00')
  })

  it('computes remaining seconds from ISO timestamp safely', () => {
    const now = Date.parse('2026-12-30T04:00:00Z')
    assert.equal(getRemainingSeconds('2026-12-30T04:08:30Z', now), 510)
    assert.equal(getRemainingSeconds('2026-12-30T03:59:00Z', now), 0)
    assert.equal(getRemainingSeconds(null, now), 0)
    assert.equal(getRemainingSeconds('invalid', now), 0)
  })

  it('identifies legacy mh_pat_ tokens vs new lr_pat_ tokens accurately', () => {
    assert.equal(isLegacyTokenPrefix({ token_prefix: 'lr_pat_a1b2c3d4', legacy_format: false }), false)
    assert.equal(isLegacyTokenPrefix({ token_prefix: 'mh_pat_a1b2c3d4', legacy_format: true }), true)
    assert.equal(isLegacyTokenPrefix({ token_prefix: 'mh_pat_***' }), true)
    assert.equal(isLegacyTokenPrefix({ token_prefix: 'lr_pat_99887766' }), false)
  })

  it('sorts active sessions with current device first and most recent activity next', () => {
    const list: SessionDTO[] = [
      {
        id: 'ses_old_ios',
        session_kind: 'mobile',
        platform: 'ios',
        device_label: 'iPhone',
        created_at: '2026-12-20T00:00:00Z',
        last_seen_at: '2026-12-25T10:00:00Z',
        expires_at: '2027-01-24T10:00:00Z',
        absolute_expires_at: '2027-03-20T00:00:00Z',
        is_current: false,
      },
      {
        id: 'ses_new_mac',
        session_kind: 'mobile',
        platform: 'macos',
        device_label: 'MacBook Pro',
        created_at: '2026-12-28T00:00:00Z',
        last_seen_at: '2026-12-30T02:00:00Z',
        expires_at: '2027-01-29T02:00:00Z',
        absolute_expires_at: '2027-03-28T00:00:00Z',
        is_current: false,
      },
      {
        id: 'ses_cur_web',
        session_kind: 'web',
        platform: 'web',
        device_label: 'Chrome',
        created_at: '2026-12-29T00:00:00Z',
        last_seen_at: '2026-12-30T01:00:00Z',
        expires_at: '2027-01-06T01:00:00Z',
        absolute_expires_at: '2027-01-12T00:00:00Z',
        is_current: true,
      },
    ]

    const sorted = sortSessionsForDisplay(list)
    assert.deepEqual(
      sorted.map((s) => s.id),
      ['ses_cur_web', 'ses_new_mac', 'ses_old_ios'],
    )
    assert.equal(platformDisplayName('ios'), 'iOS')
    assert.equal(platformDisplayName('macos'), 'macOS')
    assert.equal(platformDisplayName('web'), 'Web')
  })
})
