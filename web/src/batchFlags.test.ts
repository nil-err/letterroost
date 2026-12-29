import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  applyBatchFlagsToDetail,
  applyBatchFlagsToList,
  batchFlagPayloadForAction,
  summarizeBatchFlagsResult,
} from './batchFlags.ts'
import type { MessageDetail, MessageSummary } from './types.ts'

function makeMsg(id: string, is_read: boolean, is_starred: boolean): MessageSummary {
  return {
    id,
    account_id: 'acc_1',
    account_name: 'Personal',
    account_provider: 'google',
    account_sensitivity: 'personal',
    thread_id: 'thr_1',
    from_text: 'Alice <alice@example.com>',
    from: [{ name: 'Alice', address: 'alice@example.com' }],
    to_text: 'user@example.com',
    subject: `Subject ${id}`,
    snippet: 'snippet',
    date_utc: '2026-12-30T00:00:00Z',
    is_sent: false,
    is_read,
    is_starred,
    state: 'ARCHIVED_REMOTE_PRESENT',
    inbox_active: true,
    has_attachments: false,
    attachment_count: 0,
    folders: [],
  }
}

describe('Batch flags helpers', () => {
  it('maps each batch action to exact backend /api/messages/batch-flags payload', () => {
    assert.deepEqual(batchFlagPayloadForAction('mark_read'), { is_read: true })
    assert.deepEqual(batchFlagPayloadForAction('mark_unread'), { is_read: false })
    assert.deepEqual(batchFlagPayloadForAction('star'), { is_starred: true })
    assert.deepEqual(batchFlagPayloadForAction('unstar'), { is_starred: false })
  })

  it('applies updated flags only to succeeded IDs in list and detail', () => {
    const list = [makeMsg('m1', false, false), makeMsg('m2', false, false)]
    const updated = applyBatchFlagsToList(list, new Set(['m1']), { is_read: true })
    assert.equal(updated[0].is_read, true)
    assert.equal(updated[1].is_read, false)

    const detail = {
      ...makeMsg('m1', false, false),
      account_email: 'user@example.com',
      remote_remove_mode: 'remove_inbox_label',
      message_id_header: '<m1@example.com>',
      delivered_to: '',
      to: [],
      cc: [],
      text_body: 'body',
      sanitized_html: '',
      received_at: '2026-12-30T00:00:00Z',
      archive_rel_path: '2026/12/m1.eml',
      raw_size: 120,
      attachments: [],
      thread: [],
    } satisfies MessageDetail

    const nextDetail = applyBatchFlagsToDetail(detail, new Set(['m1']), { is_starred: true })
    assert.equal(nextDetail?.is_starred, true)
    assert.equal(nextDetail?.is_read, false)
  })

  it('never swallows partial or total failures and preserves failed IDs', () => {
    const okSummary = summarizeBatchFlagsResult('mark_read', {
      updated: ['m1', 'm2'],
      failed: [],
    })
    assert.equal(okSummary.isError, false)
    assert.equal(okSummary.failedIds.size, 0)
    assert.match(okSummary.message, /已标已读 2 封邮件/)

    const partial = summarizeBatchFlagsResult('star', {
      updated: ['m1'],
      failed: [{ id: 'm2', error: 'message not found' }],
    })
    assert.equal(partial.isError, true)
    assert.deepEqual([...partial.failedIds], ['m2'])
    assert.match(partial.message, /已标星标 1 封/)
    assert.match(partial.message, /1 封失败/)
    assert.match(partial.message, /message not found/)

    const allFail = summarizeBatchFlagsResult('unstar', {
      updated: [],
      failed: [{ id: 'm9', error: 'message not found' }],
    })
    assert.equal(allFail.isError, true)
    assert.deepEqual([...allFail.failedIds], ['m9'])
    assert.match(allFail.message, /批量取消星标失败/)
  })
})
