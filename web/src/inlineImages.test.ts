import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  buildAllowedInlineImageSrcs,
  createInlineExpansionBudget,
  evaluateEmailImageSrc,
  extractAllowedInlineAttachmentSrcs,
} from './inlineImages.ts'

describe('Inline image allowlist and expansion budget (P1-5 / P1-6)', () => {
  it('only allows exact raster attachment URLs belonging to the current message and strips arbitrary ./api/ URLs', () => {
    const allowed = buildAllowedInlineImageSrcs('msg_1', [
      { id: 'att_png', content_type: 'image/png' },
      { id: 'att_svg', content_type: 'image/svg+xml' },
      { id: 'att_pdf', content_type: 'application/pdf' },
    ])
    const validSrc = './api/messages/msg_1/attachments/att_png?inline=1'
    assert.equal(allowed.size, 1)
    assert.equal(allowed.has(validSrc), true)

    const hostileHTML = `
      <img src="${validSrc}">
      <img src="./api/messages/msg_other/attachments/att_png?inline=1">
      <img src="./api/messages/msg_1/attachments/att_svg?inline=1">
      <img src="./api/auth/logout">
      <img src="./api/accounts">
      <img src="/api/messages/msg_1/raw">
    `
    const toFetch = extractAllowedInlineAttachmentSrcs(hostileHTML, allowed)
    assert.deepEqual(toFetch, [validSrc])

    const tinyDataURI = 'data:image/png;base64,iVBORw0KGgo='
    const budget = createInlineExpansionBudget()

    assert.deepEqual(
      evaluateEmailImageSrc(validSrc, {
        allowRemoteImages: false,
        allowedInlineSrcs: allowed,
        inlineImageMap: { [validSrc]: tinyDataURI },
        budget,
      }),
      { action: 'replace', src: tinyDataURI },
    )

    for (const hostileSrc of [
      './api/messages/msg_other/attachments/att_png?inline=1',
      './api/messages/msg_1/attachments/att_svg?inline=1',
      './api/auth/logout',
      './api/accounts',
      '/api/messages/msg_1/raw',
      'cid:unresolved@example.com',
    ]) {
      assert.deepEqual(
        evaluateEmailImageSrc(hostileSrc, {
          allowRemoteImages: true,
          allowedInlineSrcs: allowed,
          inlineImageMap: { [hostileSrc]: tinyDataURI },
          budget,
        }),
        { action: 'strip', reason: 'disallowed_src' },
      )
    }
  })

  it('enforces cumulative expanded byte budget when a large cid inline image is referenced repeatedly', () => {
    const allowed = buildAllowedInlineImageSrcs('msg_big', [
      { id: 'att_big', content_type: 'image/png' },
    ])
    const bigSrc = './api/messages/msg_big/attachments/att_big?inline=1'
    // Simulate a 300-char data URI with a 700-byte total budget (allows at most 2 expansions).
    const bigDataURI = 'data:image/png;base64,' + 'A'.repeat(278)
    assert.equal(bigDataURI.length, 300)

    const budget = createInlineExpansionBudget(700, 24)
    const decisions = Array.from({ length: 5 }, () =>
      evaluateEmailImageSrc(bigSrc, {
        allowRemoteImages: false,
        allowedInlineSrcs: allowed,
        inlineImageMap: { [bigSrc]: bigDataURI },
        budget,
      }),
    )

    assert.equal(decisions[0].action, 'replace')
    assert.equal(decisions[1].action, 'replace')
    assert.deepEqual(decisions[2], { action: 'strip', reason: 'budget_exceeded' })
    assert.deepEqual(decisions[3], { action: 'strip', reason: 'budget_exceeded' })
    assert.deepEqual(decisions[4], { action: 'strip', reason: 'budget_exceeded' })
    assert.equal(budget.replacements, 2)
    assert.equal(budget.totalBytes, 600)
    assert.ok(budget.totalBytes <= budget.maxTotalBytes)
  })
})
