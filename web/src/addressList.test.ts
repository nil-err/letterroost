import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { formatAddress, formatAddressList, parseAddressList } from './addressList.ts'
import { nextLastSavedVersion, shouldClearDirtyAfterSave } from './draftSaveState.ts'
import type { EmailAddress } from './types.ts'

describe('RFC 5322 quote-aware address list formatting and parsing (P0-2)', () => {
  it('formats and round-trips comma-containing display name as exactly 1 recipient', () => {
    const original: EmailAddress[] = [{ name: 'Doe, Jane', address: 'jane@example.com' }]
    const formatted = formatAddressList(original)
    assert.equal(formatted, '"Doe, Jane" <jane@example.com>')

    const parsed = parseAddressList(formatted)
    assert.equal(parsed.length, 1)
    assert.deepEqual(parsed, original)
  })

  it('never splits a display name containing commas and embedded email addresses into extra SMTP recipients', () => {
    const adversarial: EmailAddress[] = [
      { name: 'Support, (fake@evil.test)', address: 'real@company.test' },
    ]
    const formatted = formatAddressList(adversarial)
    assert.equal(formatted, '"Support, (fake@evil.test)" <real@company.test>')

    const parsed = parseAddressList(formatted)
    assert.equal(parsed.length, 1)
    assert.deepEqual(parsed, adversarial)

    // Angle brackets + commas inside quoted display name must also resolve strictly to the real address.
    const spoofedAngle = '"Team <spoof@evil.test>, Ops" <real@company.test>'
    const parsedSpoof = parseAddressList(spoofedAngle)
    assert.equal(parsedSpoof.length, 1)
    assert.deepEqual(parsedSpoof, [
      { name: 'Team <spoof@evil.test>, Ops', address: 'real@company.test' },
    ])
  })

  it('round-trips escaped quotes, backslashes, semicolons, dots, and CJK delimiters across To/Cc/Bcc', () => {
    const to: EmailAddress[] = [
      { name: 'Doe, Jane', address: 'jane@example.com' },
      { name: 'Say "Hi", Boss', address: 'boss@example.com' },
      { name: 'Back\\Slash, Co.', address: 'ops@example.com' },
    ]
    const cc: EmailAddress[] = [
      { name: '王, 小明', address: 'wang@example.org' },
      { name: 'Finance; Payroll', address: 'finance@example.org' },
      { address: 'plain-cc@example.org' },
    ]
    const bcc: EmailAddress[] = [
      { name: 'Audit, Compliance (Internal)', address: 'audit@example.net' },
      { name: "O'Brien", address: 'obrien@example.net' },
    ]

    for (const group of [to, cc, bcc]) {
      const formatted = formatAddressList(group)
      const reparsed = parseAddressList(formatted)
      assert.deepEqual(reparsed, group)
    }

    // Plain ASCII display names without specials do not get unnecessary quotes.
    assert.equal(formatAddress({ name: 'Alice Smith', address: 'alice@example.com' }), 'Alice Smith <alice@example.com>')
    assert.equal(formatAddress({ address: 'bare@example.com' }), 'bare@example.com')
  })

  it('handles mixed ASCII and full-width delimiters outside quotes while preserving them inside quotes', () => {
    const raw = '张三 <zhang@example.com>，"李，四" <li@example.com>；"王；五" <wang@example.com>; solo@example.com'
    const parsed = parseAddressList(raw)
    assert.deepEqual(parsed, [
      { name: '张三', address: 'zhang@example.com' },
      { name: '李，四', address: 'li@example.com' },
      { name: '王；五', address: 'wang@example.com' },
      { address: 'solo@example.com' },
    ])
  })
})

describe('Monotonic editVersionRef draft save settlement (P1-1)', () => {
  it('keeps dirty=true when newer edits arrive while an auto-save request is in flight', () => {
    let editVersion = 1
    let lastSavedVersion = 0

    // Auto-save starts for version 1.
    const savingVersion1 = editVersion
    // User types more text while request 1 is still in flight -> editVersion advances to 2.
    editVersion += 1

    // Request 1 returns: MUST NOT clear dirty!
    lastSavedVersion = nextLastSavedVersion(lastSavedVersion, savingVersion1)
    assert.equal(lastSavedVersion, 1)
    assert.equal(shouldClearDirtyAfterSave(editVersion, savingVersion1), false)

    // Next auto-save starts for version 2 and finishes with no further edits -> MAY clear dirty.
    const savingVersion2 = editVersion
    lastSavedVersion = nextLastSavedVersion(lastSavedVersion, savingVersion2)
    assert.equal(lastSavedVersion, 2)
    assert.equal(shouldClearDirtyAfterSave(editVersion, savingVersion2), true)
  })
})
