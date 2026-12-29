import type {
  ActiveSelection,
  BatchFlagsResponse,
  MessageDetail,
  MessageSummary,
  QuickFilterState,
} from './types'

export type BatchFlagAction = 'mark_read' | 'mark_unread' | 'star' | 'unstar'

export interface ListViewIdentity {
  selection: ActiveSelection
  query: string
  offset: number
  quickFilters: QuickFilterState
}

export function listViewKey(view: ListViewIdentity): string {
  const sel = view.selection
  let selKey = ''
  if (sel.kind === 'view') {
    selKey = `view:${sel.view}`
  } else if (sel.kind === 'folder') {
    selKey = `folder:${sel.folderPath}`
  } else if (sel.kind === 'account') {
    selKey = `account:${sel.accountId}:${sel.month || ''}`
  } else {
    selKey = `sent:${sel.accountId || ''}`
  }
  const qf = view.quickFilters
  return `${selKey}|q:${view.query.trim()}|o:${view.offset}|u:${qf.unreadOnly ? 1 : 0}|s:${qf.starredOnly ? 1 : 0}|a:${qf.hasAttachment ? 1 : 0}`
}

export function clampPageOffset(offset: number, total: number, pageSize: number): number {
  const safeSize = Math.max(1, pageSize)
  if (total <= 0) return 0
  if (offset >= total) {
    return Math.floor((total - 1) / safeSize) * safeSize
  }
  return Math.max(0, offset)
}

export function doesFlagChangeAffectView(
  selection: ActiveSelection,
  quickFilters: QuickFilterState,
  flags: { is_read?: boolean; is_starred?: boolean },
): boolean {
  if (flags.is_read !== undefined && quickFilters.unreadOnly) {
    return true
  }
  if (
    flags.is_starred !== undefined &&
    (quickFilters.starredOnly || (selection.kind === 'view' && selection.view === 'starred'))
  ) {
    return true
  }
  return false
}

export interface PostBatchFlagsPlan {
  sameView: boolean
  applyOptimisticListUpdate: boolean
  restoreCheckedIds: Set<string> | null
  refreshView: ListViewIdentity | null
}

export function resolvePostBatchFlagsPlan(opts: {
  startedViewGen: number
  currentViewGen: number
  startedSelectionGen: number
  currentSelectionGen: number
  currentView: ListViewIdentity
  isDraftsView: boolean
  failedIds: Set<string>
}): PostBatchFlagsPlan {
  const sameView = opts.startedViewGen === opts.currentViewGen
  const sameSelection = sameView && opts.startedSelectionGen === opts.currentSelectionGen
  return {
    sameView,
    applyOptimisticListUpdate: sameView,
    restoreCheckedIds: sameSelection ? opts.failedIds : null,
    refreshView: sameView && !opts.isDraftsView ? opts.currentView : null,
  }
}

export function batchFlagPayloadForAction(action: BatchFlagAction): { is_read?: boolean; is_starred?: boolean } {
  switch (action) {
    case 'mark_read':
      return { is_read: true }
    case 'mark_unread':
      return { is_read: false }
    case 'star':
      return { is_starred: true }
    case 'unstar':
      return { is_starred: false }
  }
}

export function batchFlagActionLabel(action: BatchFlagAction): string {
  switch (action) {
    case 'mark_read':
      return '标已读'
    case 'mark_unread':
      return '标未读'
    case 'star':
      return '标星标'
    case 'unstar':
      return '取消星标'
  }
}

export function applyBatchFlagsToList(
  messages: MessageSummary[],
  updatedIds: ReadonlySet<string>,
  flags: { is_read?: boolean; is_starred?: boolean },
): MessageSummary[] {
  if (updatedIds.size === 0) return messages
  return messages.map((m) => {
    if (!updatedIds.has(m.id)) return m
    return {
      ...m,
      is_read: flags.is_read !== undefined ? flags.is_read : m.is_read,
      is_starred: flags.is_starred !== undefined ? flags.is_starred : m.is_starred,
    }
  })
}

export function applyBatchFlagsToDetail(
  activeMessage: MessageDetail | null,
  updatedIds: ReadonlySet<string>,
  flags: { is_read?: boolean; is_starred?: boolean },
): MessageDetail | null {
  if (!activeMessage || !updatedIds.has(activeMessage.id)) return activeMessage
  return {
    ...activeMessage,
    is_read: flags.is_read !== undefined ? flags.is_read : activeMessage.is_read,
    is_starred: flags.is_starred !== undefined ? flags.is_starred : activeMessage.is_starred,
  }
}

export interface BatchFlagsSummary {
  message: string
  isError: boolean
  failedIds: Set<string>
}

export function summarizeBatchFlagsResult(
  action: BatchFlagAction,
  res: BatchFlagsResponse,
): BatchFlagsSummary {
  const verb = batchFlagActionLabel(action)
  const okCount = res.updated.length
  const failed = res.failed || []
  const failedIds = new Set(failed.map((f) => f.id))

  if (failed.length === 0) {
    return {
      message: `已${verb} ${okCount} 封邮件`,
      isError: false,
      failedIds,
    }
  }

  const firstError = failed[0]?.error ? `（${failed[0].error}）` : ''
  if (okCount === 0) {
    return {
      message: `批量${verb}失败：共 ${failed.length} 封未成功${firstError}`,
      isError: true,
      failedIds,
    }
  }

  return {
    message: `已${verb} ${okCount} 封，另有 ${failed.length} 封失败${firstError}`,
    isError: true,
    failedIds,
  }
}
