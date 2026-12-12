import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  REMOTE_STATUS_FILTER_OPTIONS,
  applyStateFilterToQuery,
  extractStateFilterFromQuery,
  getBatchRemoteActionState,
  getMessageRemoteActionState,
  hasInProgressRemoteRemoval,
  remoteRemoveModeLabel,
  stateBadgeInfo,
} from './remoteStatus.ts'

describe('Option A remote status badge mapping (stateBadgeInfo)', () => {
  it('maps all 4 remote states to Option A labels and descriptions', () => {
    const online = stateBadgeInfo('ARCHIVED_LOCAL')
    assert.equal(online.label, '线上保留')
    assert.equal(online.description, '已存本地按月归档，远端收件箱仍保留')
    assert.equal(online.kind, 'online')
    assert.ok(online.className.length > 0)

    for (const pendingState of ['ARCHIVE_REQUESTED', 'REMOTE_REMOVING']) {
      const removing = stateBadgeInfo(pendingState)
      assert.equal(removing.label, '移出线上中')
      assert.equal(removing.description, '正在核验本地原件并从远端收件箱移除')
      assert.equal(removing.kind, 'removing')
    }

    const localOnly = stateBadgeInfo('REMOTE_REMOVED')
    assert.equal(localOnly.label, '仅存本地')
    assert.equal(localOnly.description, '已存本地按月归档，已从远端收件箱移出')
    assert.equal(localOnly.kind, 'local_only')

    const failed = stateBadgeInfo('REMOTE_REMOVE_FAILED')
    assert.equal(failed.label, '移出线上失败')
    assert.equal(failed.description, '本地原件完好，远端移除失败，可点击重试')
    assert.equal(failed.kind, 'failed')
  })

  it('handles unknown or empty states gracefully without throwing', () => {
    const custom = stateBadgeInfo('DISCOVERED')
    assert.equal(custom.label, 'DISCOVERED')
    assert.equal(custom.kind, 'unknown')
    assert.ok(custom.description.length > 0)

    const empty = stateBadgeInfo('')
    assert.equal(empty.label, '未知状态')
    assert.equal(empty.kind, 'unknown')

    const whitespace = stateBadgeInfo('   ')
    assert.equal(whitespace.label, '未知状态')
    assert.equal(whitespace.kind, 'unknown')
  })

  it('never displays misleading inbox remote badges for Sent messages', () => {
    for (const rawState of [
      'ARCHIVED_LOCAL',
      'ARCHIVE_REQUESTED',
      'REMOTE_REMOVING',
      'REMOTE_REMOVED',
      'REMOTE_REMOVE_FAILED',
    ]) {
      const badge = stateBadgeInfo(rawState, { isSent: true })
      assert.equal(badge.label, '已发送')
      assert.equal(badge.kind, 'sent')
      assert.match(badge.description, /不参与远端收件箱移出/)
    }
  })

  it('aligns filter option labels with the 4 remote status labels', () => {
    const byValue = new Map(REMOTE_STATUS_FILTER_OPTIONS.map((o) => [o.value, o]))
    assert.equal(byValue.get('ARCHIVED_LOCAL')?.shortLabel, '线上保留')
    assert.equal(byValue.get('ARCHIVE_REQUESTED')?.shortLabel, '移出线上中')
    assert.equal(byValue.get('REMOTE_REMOVING')?.shortLabel, '移出线上中')
    assert.equal(byValue.get('REMOTE_REMOVED')?.shortLabel, '仅存本地')
    assert.equal(byValue.get('REMOTE_REMOVE_FAILED')?.shortLabel, '移出线上失败')
  })
})

describe('Option A single-message action state machine (getMessageRemoteActionState)', () => {
  it('enables 移出线上 and 收藏并移出线上 for ARCHIVED_LOCAL messages', () => {
    const st = getMessageRemoteActionState({
      state: 'ARCHIVED_LOCAL',
      is_sent: false,
      remote_remove_mode: 'remove_inbox_label',
    })
    assert.equal(st.mode, 'remove')
    assert.equal(st.canRemove, true)
    assert.equal(st.showRemoveButton, true)
    assert.equal(st.removeButtonDisabled, false)
    assert.equal(st.removeButtonLabel, '移出线上')
    assert.match(st.removeButtonTitle, /Gmail 仅移出 INBOX/)
    assert.equal(st.canCollectAndRemove, true)
    assert.equal(st.collectAndRemoveLabel, '收藏并移出线上')
    assert.equal(st.shortcutEEnabled, true)
    assert.equal(st.isRetry, false)
    assert.equal(st.isInProgress, false)
  })

  it('disables buttons with 移出线上中... while submitting or in ARCHIVE_REQUESTED / REMOTE_REMOVING', () => {
    const busyOnline = getMessageRemoteActionState({ state: 'ARCHIVED_LOCAL', is_sent: false }, true)
    assert.equal(busyOnline.mode, 'removing')
    assert.equal(busyOnline.showRemoveButton, true)
    assert.equal(busyOnline.removeButtonDisabled, true)
    assert.equal(busyOnline.removeButtonLabel, '移出线上中...')
    assert.equal(busyOnline.canRemove, false)
    assert.equal(busyOnline.canCollectAndRemove, false)
    assert.equal(busyOnline.shortcutEEnabled, false)
    assert.equal(busyOnline.isInProgress, true)

    for (const state of ['ARCHIVE_REQUESTED', 'REMOTE_REMOVING']) {
      const st = getMessageRemoteActionState({ state, is_sent: false })
      assert.equal(st.mode, 'removing')
      assert.equal(st.showRemoveButton, true)
      assert.equal(st.removeButtonDisabled, true)
      assert.equal(st.removeButtonLabel, '移出线上中...')
      assert.equal(st.canRemove, false)
      assert.equal(st.canCollectAndRemove, false)
      assert.equal(st.shortcutEEnabled, false)
      assert.equal(st.isInProgress, true)
    }
  })

  it('hides actionable remote-removal buttons for REMOTE_REMOVED messages', () => {
    const st = getMessageRemoteActionState({ state: 'REMOTE_REMOVED', is_sent: false })
    assert.equal(st.mode, 'local_only')
    assert.equal(st.canRemove, false)
    assert.equal(st.showRemoveButton, false)
    assert.equal(st.canCollectAndRemove, false)
    assert.equal(st.shortcutEEnabled, false)
    assert.equal(st.isInProgress, false)
  })

  it('shows prominent 重试移出线上 action with failure context for REMOTE_REMOVE_FAILED', () => {
    const st = getMessageRemoteActionState({
      state: 'REMOTE_REMOVE_FAILED',
      is_sent: false,
      remote_remove_mode: 'expunge',
      remote_remove_error: 'imap timeout after 30s',
    })
    assert.equal(st.mode, 'retry')
    assert.equal(st.canRemove, true)
    assert.equal(st.showRemoveButton, true)
    assert.equal(st.removeButtonDisabled, false)
    assert.equal(st.removeButtonLabel, '重试移出线上')
    assert.match(st.removeButtonTitle, /imap timeout after 30s/)
    assert.match(st.removeButtonTitle, /精准 UID EXPUNGE/)
    assert.equal(st.canCollectAndRemove, true)
    assert.equal(st.collectAndRemoveLabel, '收藏并移出线上')
    assert.equal(st.shortcutEEnabled, true)
    assert.equal(st.isRetry, true)
    assert.equal(st.isInProgress, false)

    const busyRetry = getMessageRemoteActionState(
      { state: 'REMOTE_REMOVE_FAILED', is_sent: false },
      true,
    )
    assert.equal(busyRetry.mode, 'removing')
    assert.equal(busyRetry.removeButtonDisabled, true)
    assert.equal(busyRetry.removeButtonLabel, '移出线上中...')
    assert.equal(busyRetry.canRemove, false)
    assert.equal(busyRetry.shortcutEEnabled, false)
  })

  it('blocks remote removal buttons and shortcut e for Sent messages across all states', () => {
    for (const state of [
      'ARCHIVED_LOCAL',
      'ARCHIVE_REQUESTED',
      'REMOTE_REMOVING',
      'REMOTE_REMOVED',
      'REMOTE_REMOVE_FAILED',
    ]) {
      const st = getMessageRemoteActionState({ state, is_sent: true })
      assert.equal(st.mode, 'sent')
      assert.equal(st.canRemove, false)
      assert.equal(st.showRemoveButton, false)
      assert.equal(st.canCollectAndRemove, false)
      assert.equal(st.shortcutEEnabled, false)
    }
  })

  it('returns unavailable for null/undefined or unknown state', () => {
    assert.equal(getMessageRemoteActionState(null).mode, 'unavailable')
    assert.equal(getMessageRemoteActionState(undefined).showRemoveButton, false)
    const unknown = getMessageRemoteActionState({ state: 'FETCHED_TEMP', is_sent: false })
    assert.equal(unknown.mode, 'unavailable')
    assert.equal(unknown.canRemove, false)
    assert.equal(unknown.showRemoveButton, false)
    assert.equal(unknown.shortcutEEnabled, false)
  })
})

describe('Option A batch action state machine (getBatchRemoteActionState)', () => {
  it('handles pure ARCHIVED_LOCAL selection', () => {
    const st = getBatchRemoteActionState([
      { id: 'm1', state: 'ARCHIVED_LOCAL', is_sent: false },
      { id: 'm2', state: 'ARCHIVED_LOCAL', is_sent: false },
    ])
    assert.equal(st.canExecute, true)
    assert.equal(st.isRetryOnly, false)
    assert.deepEqual(st.actionableIds, ['m1', 'm2'])
    assert.equal(st.skippedCount, 0)
    assert.equal(st.primaryLabel, '批量移出线上')
    assert.equal(st.collectLabel, '收藏并移出线上')
  })

  it('switches primary label to 重试移出线上 when all actionable selections are failed', () => {
    const st = getBatchRemoteActionState([
      { id: 'm1', state: 'REMOTE_REMOVE_FAILED', is_sent: false },
      { id: 'm2', state: 'REMOTE_REMOVE_FAILED', is_sent: false },
    ])
    assert.equal(st.canExecute, true)
    assert.equal(st.isRetryOnly, true)
    assert.deepEqual(st.actionableIds, ['m1', 'm2'])
    assert.equal(st.primaryLabel, '重试移出线上')
    assert.equal(st.collectLabel, '收藏并移出线上')
  })

  it('filters out Sent, REMOTE_REMOVED, and in-progress messages from mixed batch selections', () => {
    const st = getBatchRemoteActionState([
      { id: 'm-online', state: 'ARCHIVED_LOCAL', is_sent: false },
      { id: 'm-failed', state: 'REMOTE_REMOVE_FAILED', is_sent: false },
      { id: 'm-local', state: 'REMOTE_REMOVED', is_sent: false },
      { id: 'm-req', state: 'ARCHIVE_REQUESTED', is_sent: false },
      { id: 'm-rem', state: 'REMOTE_REMOVING', is_sent: false },
      { id: 'm-sent-imap', state: 'ARCHIVED_LOCAL', is_sent: true },
    ])
    assert.equal(st.canExecute, true)
    assert.equal(st.isRetryOnly, false)
    assert.deepEqual(st.readyIds, ['m-online'])
    assert.deepEqual(st.retryIds, ['m-failed'])
    assert.deepEqual(st.actionableIds, ['m-online', 'm-failed'])
    assert.equal(st.localOnlyCount, 1)
    assert.equal(st.inProgressCount, 2)
    assert.equal(st.sentCount, 1)
    assert.equal(st.skippedCount, 4)
    assert.equal(st.primaryLabel, '批量移出线上 (2)')
    assert.equal(st.collectLabel, '收藏并移出线上 (2)')
  })

  it('disables batch actions when all selected items are in-progress, local-only, or Sent', () => {
    const inProgress = getBatchRemoteActionState([
      { id: 'm1', state: 'ARCHIVE_REQUESTED', is_sent: false },
      { id: 'm2', state: 'REMOTE_REMOVING', is_sent: false },
    ])
    assert.equal(inProgress.canExecute, false)
    assert.equal(inProgress.primaryLabel, '移出线上中...')
    assert.deepEqual(inProgress.actionableIds, [])

    const nonActionable = getBatchRemoteActionState([
      { id: 'm1', state: 'REMOTE_REMOVED', is_sent: false },
      { id: 'm2', state: 'ARCHIVED_LOCAL', is_sent: true },
    ])
    assert.equal(nonActionable.canExecute, false)
    assert.equal(nonActionable.primaryLabel, '批量移出线上')
    assert.match(nonActionable.primaryTitle, /仅存本地 1 封/)
    assert.match(nonActionable.primaryTitle, /已发送 1 封/)

    const busy = getBatchRemoteActionState(
      [{ id: 'm1', state: 'ARCHIVED_LOCAL', is_sent: false }],
      true,
    )
    assert.equal(busy.canExecute, false)
    assert.equal(busy.primaryLabel, '移出线上中...')
  })
})

describe('Remote status polling and search filter helpers', () => {
  it('detects in-progress remote removal while ignoring Sent messages', () => {
    assert.equal(
      hasInProgressRemoteRemoval([{ state: 'ARCHIVED_LOCAL', is_sent: false }], null),
      false,
    )
    assert.equal(
      hasInProgressRemoteRemoval([{ state: 'ARCHIVE_REQUESTED', is_sent: true }], null),
      false,
    )
    assert.equal(
      hasInProgressRemoteRemoval([{ state: 'ARCHIVE_REQUESTED', is_sent: false }], null),
      true,
    )
    assert.equal(
      hasInProgressRemoteRemoval([], { state: 'REMOTE_REMOVING', is_sent: false }),
      true,
    )
  })

  it('extracts, replaces, and clears state: filter tokens cleanly', () => {
    assert.equal(extractStateFilterFromQuery('account:Google invoice'), '')
    assert.equal(extractStateFilterFromQuery('account:Google state:archived_local'), 'ARCHIVED_LOCAL')
    assert.equal(
      applyStateFilterToQuery('account:Google invoice', 'REMOTE_REMOVE_FAILED'),
      'account:Google invoice state:REMOTE_REMOVE_FAILED',
    )
    assert.equal(
      applyStateFilterToQuery('account:Google state:ARCHIVED_LOCAL invoice', 'REMOTE_REMOVED'),
      'account:Google invoice state:REMOTE_REMOVED',
    )
    assert.equal(
      applyStateFilterToQuery('account:Google state:REMOTE_REMOVED invoice', ''),
      'account:Google invoice',
    )
  })

  it('formats remote_remove_mode labels cleanly', () => {
    assert.match(remoteRemoveModeLabel('remove_inbox_label'), /Gmail/)
    assert.match(remoteRemoveModeLabel('expunge'), /UID EXPUNGE/)
    assert.match(remoteRemoveModeLabel('move_trash'), /Trash/)
    assert.equal(remoteRemoveModeLabel('custom_mode'), 'custom_mode')
  })
})
