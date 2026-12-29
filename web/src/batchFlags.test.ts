import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  applyBatchFlagsToDetail,
  applyBatchFlagsToList,
  batchFlagPayloadForAction,
  clampPageOffset,
  doesFlagChangeAffectView,
  listViewKey,
  resolvePostBatchFlagsPlan,
  summarizeBatchFlagsResult,
  type ListViewIdentity,
} from './batchFlags.ts'
import { EMPTY_QUICK_FILTERS } from './navigation.ts'
import type { ActiveSelection, MessageDetail, MessageSummary } from './types.ts'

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

  it('P1-1: detects when single-message read/star toggles affect active unread or starred filters', () => {
    const inbox: ActiveSelection = { kind: 'view', view: 'inbox', label: '收件箱' }
    const starredView: ActiveSelection = { kind: 'view', view: 'starred', label: '星标邮件' }

    // Unread quick filter active: marking read/unread MUST trigger re-query & total update
    assert.equal(
      doesFlagChangeAffectView(inbox, { ...EMPTY_QUICK_FILTERS, unreadOnly: true }, { is_read: true }),
      true,
    )
    assert.equal(
      doesFlagChangeAffectView(inbox, { ...EMPTY_QUICK_FILTERS, unreadOnly: true }, { is_starred: true }),
      false,
    )

    // Starred quick filter or Starred sidebar view: toggling star MUST trigger re-query
    assert.equal(
      doesFlagChangeAffectView(inbox, { ...EMPTY_QUICK_FILTERS, starredOnly: true }, { is_starred: false }),
      true,
    )
    assert.equal(
      doesFlagChangeAffectView(starredView, EMPTY_QUICK_FILTERS, { is_starred: false }),
      true,
    )

    // Plain inbox without unread/starred filter: no forced list re-query needed
    assert.equal(doesFlagChangeAffectView(inbox, EMPTY_QUICK_FILTERS, { is_read: true }), false)
    assert.equal(doesFlagChangeAffectView(inbox, EMPTY_QUICK_FILTERS, { is_starred: true }), false)
  })

  it('P1-1: clamps out-of-bounds offset back to the last valid page when last page empties', () => {
    // 51 unread -> marked last item on page 2 (offset=50) as read -> total=50 => clamp to 0
    assert.equal(clampPageOffset(50, 50, 50), 0)
    // 101 items, page 3 (offset=100) cleared down to 99 => clamp to page 2 (offset=50)
    assert.equal(clampPageOffset(100, 99, 50), 50)
    // 101 items, page 3 (offset=100) cleared down to 51 => clamp to page 2 (offset=50)
    assert.equal(clampPageOffset(100, 51, 50), 50)
    // All items cleared -> offset resets to 0
    assert.equal(clampPageOffset(50, 0, 50), 0)
    // Valid page remains unchanged
    assert.equal(clampPageOffset(50, 51, 50), 50)
    assert.equal(clampPageOffset(0, 12, 50), 0)
  })

  it('P1-2: drops stale batch-flags settlement on A->B interleaving, A->B->A return, and in-flight selection changes', async () => {
    const viewA: ListViewIdentity = {
      selection: { kind: 'view', view: 'inbox', label: '收件箱' },
      query: '',
      offset: 0,
      quickFilters: { ...EMPTY_QUICK_FILTERS, unreadOnly: true },
    }
    const viewB: ListViewIdentity = {
      selection: { kind: 'folder', folderPath: 'Collect', label: 'Collect' },
      query: 'invoice',
      offset: 0,
      quickFilters: EMPTY_QUICK_FILTERS,
    }

    assert.notEqual(listViewKey(viewA), listViewKey(viewB))

    // Scenario 1: A -> B interleaving while batch-flags is in flight
    let viewGen = 1
    let selectionGen = 1
    const startedViewGen = viewGen
    const startedSelectionGen = selectionGen
    let currentView: ListViewIdentity = viewA
    let currentChecked = new Set<string>(['m1', 'm2'])

    const delayedBatch = new Promise<{ updated: string[]; failed: { id: string; error: string }[] }>(
      (resolve) => {
        setTimeout(() => {
          resolve({ updated: ['m1'], failed: [{ id: 'm2', error: 'message not found' }] })
        }, 10)
      },
    )

    // Switch A -> B: bump viewGen + clear selection immediately, then user selects m9 on B
    viewGen += 1
    selectionGen += 1
    currentView = viewB
    currentChecked = new Set()
    selectionGen += 1
    currentChecked = new Set(['m9'])

    const res = await delayedBatch
    const summary = summarizeBatchFlagsResult('mark_read', res)
    const abPlan = resolvePostBatchFlagsPlan({
      startedViewGen,
      currentViewGen: viewGen,
      startedSelectionGen,
      currentSelectionGen: selectionGen,
      currentView,
      isDraftsView: false,
      failedIds: summary.failedIds,
    })

    // Neither steals B's list request sequence nor restores A's failed selection
    assert.equal(abPlan.sameView, false)
    assert.equal(abPlan.applyOptimisticListUpdate, false)
    assert.equal(abPlan.restoreCheckedIds, null)
    assert.equal(abPlan.refreshView, null)
    assert.deepEqual([...currentChecked], ['m9'])

    // Scenario 2: A -> B -> A (same listViewKey, but monotonic viewGen advanced!)
    viewGen += 1
    selectionGen += 1
    currentView = viewA
    currentChecked = new Set(['m_new_on_A'])

    const abaPlan = resolvePostBatchFlagsPlan({
      startedViewGen,
      currentViewGen: viewGen,
      startedSelectionGen,
      currentSelectionGen: selectionGen,
      currentView,
      isDraftsView: false,
      failedIds: summary.failedIds,
    })
    assert.equal(abaPlan.sameView, false)
    assert.equal(abaPlan.applyOptimisticListUpdate, false)
    assert.equal(abaPlan.restoreCheckedIds, null)
    assert.equal(abaPlan.refreshView, null)
    assert.deepEqual([...currentChecked], ['m_new_on_A'])

    // Scenario 3: Stayed on A (same viewGen) but user changed selection in-flight
    const editedSelPlan = resolvePostBatchFlagsPlan({
      startedViewGen: 5,
      currentViewGen: 5,
      startedSelectionGen: 10,
      currentSelectionGen: 11,
      currentView: viewA,
      isDraftsView: false,
      failedIds: summary.failedIds,
    })
    assert.equal(editedSelPlan.sameView, true)
    assert.equal(editedSelPlan.applyOptimisticListUpdate, true)
    assert.equal(editedSelPlan.restoreCheckedIds, null)
    assert.deepEqual(editedSelPlan.refreshView, viewA)

    // Scenario 4: Stayed on A with untouched selection -> restores failed IDs and refreshes A
    const intactPlan = resolvePostBatchFlagsPlan({
      startedViewGen: 5,
      currentViewGen: 5,
      startedSelectionGen: 10,
      currentSelectionGen: 10,
      currentView: viewA,
      isDraftsView: false,
      failedIds: summary.failedIds,
    })
    assert.equal(intactPlan.sameView, true)
    assert.equal(intactPlan.applyOptimisticListUpdate, true)
    assert.deepEqual([...(intactPlan.restoreCheckedIds ?? [])], ['m2'])
    assert.deepEqual(intactPlan.refreshView, viewA)
  })
})
