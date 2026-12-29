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

  it('P1-2: prevents stale batch-flags closure from overwriting newly switched view or restoring old selection', async () => {
    const startedView: ListViewIdentity = {
      selection: { kind: 'view', view: 'inbox', label: '收件箱' },
      query: '',
      offset: 0,
      quickFilters: { ...EMPTY_QUICK_FILTERS, unreadOnly: true },
    }
    const switchedView: ListViewIdentity = {
      selection: { kind: 'folder', folderPath: 'Collect', label: 'Collect' },
      query: 'invoice',
      offset: 0,
      quickFilters: EMPTY_QUICK_FILTERS,
    }

    assert.notEqual(listViewKey(startedView), listViewKey(switchedView))

    // Simulate an in-flight batch request while the user switches views mid-flight
    let latestView: ListViewIdentity = startedView
    let currentChecked = new Set<string>(['m1', 'm2'])
    const refreshedViews: string[] = []

    const delayedBatch = new Promise<{ updated: string[]; failed: { id: string; error: string }[] }>(
      (resolve) => {
        setTimeout(() => {
          resolve({ updated: ['m1'], failed: [{ id: 'm2', error: 'message not found' }] })
        }, 10)
      },
    )

    // User switches to Collect folder before batch completes and checks a different message m9
    latestView = switchedView
    currentChecked = new Set(['m9'])

    const res = await delayedBatch
    const summary = summarizeBatchFlagsResult('mark_read', res)
    const plan = resolvePostBatchFlagsPlan({
      startedView,
      currentView: latestView,
      isDraftsView: false,
      failedIds: summary.failedIds,
    })

    assert.equal(plan.sameView, false)
    assert.equal(plan.applyOptimisticListUpdate, false)
    assert.equal(plan.restoreCheckedIds, null)
    assert.deepEqual(plan.refreshView, switchedView)

    if (plan.restoreCheckedIds !== null) {
      currentChecked = plan.restoreCheckedIds
    }
    if (plan.refreshView) {
      refreshedViews.push(listViewKey(plan.refreshView))
    }

    // Switched view's checked selection and view query remain intact (never overwritten by stale Inbox closure)
    assert.deepEqual([...currentChecked], ['m9'])
    assert.deepEqual(refreshedViews, [listViewKey(switchedView)])

    // When user stays on the same view, failed IDs ARE restored and same view is refreshed
    const sameViewPlan = resolvePostBatchFlagsPlan({
      startedView,
      currentView: startedView,
      isDraftsView: false,
      failedIds: summary.failedIds,
    })
    assert.equal(sameViewPlan.sameView, true)
    assert.equal(sameViewPlan.applyOptimisticListUpdate, true)
    assert.deepEqual([...(sameViewPlan.restoreCheckedIds ?? [])], ['m2'])
    assert.deepEqual(sameViewPlan.refreshView, startedView)

    // When user switched to Drafts view, no mail list refresh is dispatched
    const draftsPlan = resolvePostBatchFlagsPlan({
      startedView,
      currentView: {
        selection: { kind: 'view', view: 'drafts', label: '草稿箱' },
        query: '',
        offset: 0,
        quickFilters: EMPTY_QUICK_FILTERS,
      },
      isDraftsView: true,
      failedIds: summary.failedIds,
    })
    assert.equal(draftsPlan.refreshView, null)
    assert.equal(draftsPlan.restoreCheckedIds, null)
  })
})
