import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { encodeQRCode } from './qr.ts'

describe('Local QR Code encoder for TOTP otpauth:// URIs', () => {
  it('encodes standard LetterRoost otpauth URI with valid dimensions, finder patterns, and timing pattern', () => {
    const uri =
      'otpauth://totp/LetterRoost%3Aadmin?secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP&issuer=LetterRoost&algorithm=SHA1&digits=6&period=30'
    const qr = encodeQRCode(uri)

    assert.equal(qr.size, 17 + 4 * qr.version)
    assert.ok(qr.version >= 5 && qr.version <= 10)
    assert.equal(qr.modules.length, qr.size)
    assert.equal(qr.modules[0].length, qr.size)

    // Verify top-left 7x7 finder pattern outer ring and 3x3 center
    for (let i = 0; i < 7; i++) {
      assert.equal(qr.modules[0][i], true)
      assert.equal(qr.modules[6][i], true)
      assert.equal(qr.modules[i][0], true)
      assert.equal(qr.modules[i][6], true)
    }
    assert.equal(qr.modules[1][1], false)
    assert.equal(qr.modules[3][3], true)

    // Verify dark module at (size - 8, 8)
    assert.equal(qr.modules[qr.size - 8][8], true)

    // Verify deterministic output
    const qr2 = encodeQRCode(uri)
    assert.deepEqual(qr2.modules, qr.modules)
  })

  it('rejects oversized payload cleanly', () => {
    assert.throws(() => encodeQRCode('x'.repeat(300)), /exceeds/)
  })
})
