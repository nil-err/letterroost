export type RemoteStatusKind = 'online' | 'removing' | 'local_only' | 'failed' | 'sent' | 'unknown'

export interface RemoteStatusBadgeInfo {
  label: string
  description: string
  className: string
  kind: RemoteStatusKind
}

export interface RemoteStatusFilterOption {
  value: string
  label: string
  shortLabel: string
  description: string
}

export const REMOTE_STATUS_FILTER_OPTIONS: readonly RemoteStatusFilterOption[] = [
  {
    value: 'ARCHIVED_LOCAL',
    label: '线上保留',
    shortLabel: '线上保留',
    description: '已存本地按月归档，远端收件箱仍保留',
  },
  {
    value: 'ARCHIVE_REQUESTED',
    label: '移出线上中（排队）',
    shortLabel: '移出线上中',
    description: '已加入移出线上队列，等待核验本地原件并移除',
  },
  {
    value: 'REMOTE_REMOVING',
    label: '移出线上中（执行中）',
    shortLabel: '移出线上中',
    description: '正在核验本地原件并从远端收件箱移除',
  },
  {
    value: 'REMOTE_REMOVED',
    label: '仅存本地',
    shortLabel: '仅存本地',
    description: '已存本地按月归档，已从远端收件箱移出',
  },
  {
    value: 'REMOTE_REMOVE_FAILED',
    label: '移出线上失败',
    shortLabel: '移出线上失败',
    description: '本地原件完好，远端移除失败，可点击重试',
  },
]

export function stateBadgeInfo(
  state: string,
  options?: { isSent?: boolean },
): RemoteStatusBadgeInfo {
  if (options?.isSent) {
    return {
      label: '已发送',
      description: '已发送邮件，已存本地按月归档，不参与远端收件箱移出',
      className: 'bg-ds-success-soft text-ds-success border-ds-success/25',
      kind: 'sent',
    }
  }

  switch (state) {
    case 'ARCHIVED_LOCAL':
      return {
        label: '线上保留',
        description: '已存本地按月归档，远端收件箱仍保留',
        className: 'bg-ds-brand-soft text-ds-brand border-ds-brand/25',
        kind: 'online',
      }
    case 'ARCHIVE_REQUESTED':
    case 'REMOTE_REMOVING':
      return {
        label: '移出线上中',
        description: '正在核验本地原件并从远端收件箱移除',
        className: 'bg-ds-warning-soft text-ds-warning border-ds-warning/25',
        kind: 'removing',
      }
    case 'REMOTE_REMOVED':
      return {
        label: '仅存本地',
        description: '已存本地按月归档，已从远端收件箱移出',
        className: 'bg-ds-subtle text-ds-ink-secondary border-ds-border',
        kind: 'local_only',
      }
    case 'REMOTE_REMOVE_FAILED':
      return {
        label: '移出线上失败',
        description: '本地原件完好，远端移除失败，可点击重试',
        className: 'bg-ds-danger-soft text-ds-danger border-ds-danger/25',
        kind: 'failed',
      }
    default: {
      const normalized = (state || '').trim()
      return {
        label: normalized || '未知状态',
        description: '当前邮件处于非常规状态，本地原件受保护',
        className: 'bg-ds-subtle text-ds-ink-secondary border-ds-border',
        kind: 'unknown',
      }
    }
  }
}

export function remoteRemoveModeLabel(mode: string): string {
  switch ((mode || '').trim()) {
    case 'remove_inbox_label':
      return '仅移出收件箱（保留在 Gmail 全部邮件）'
    case 'expunge':
      return '归档后从线上收件箱删除'
    case 'move_trash':
      return '移动至废纸篓'
    default:
      return (mode || '').trim()
  }
}

export interface MessageRemoteSubject {
  id?: string
  state: string
  is_sent?: boolean
  remote_remove_mode?: string
  remote_remove_error?: string
}

export type RemoteActionMode = 'remove' | 'removing' | 'retry' | 'local_only' | 'sent' | 'unavailable'

export interface MessageRemoteActionState {
  mode: RemoteActionMode
  canRemove: boolean
  showRemoveButton: boolean
  removeButtonDisabled: boolean
  removeButtonLabel: string
  removeButtonTitle: string
  canCollectAndRemove: boolean
  collectAndRemoveLabel: string
  collectAndRemoveTitle: string
  shortcutEEnabled: boolean
  isRetry: boolean
  isInProgress: boolean
}

export function getMessageRemoteActionState(
  msg: MessageRemoteSubject | null | undefined,
  busy = false,
): MessageRemoteActionState {
  if (!msg) {
    return {
      mode: 'unavailable',
      canRemove: false,
      showRemoveButton: false,
      removeButtonDisabled: true,
      removeButtonLabel: '',
      removeButtonTitle: '',
      canCollectAndRemove: false,
      collectAndRemoveLabel: '',
      collectAndRemoveTitle: '',
      shortcutEEnabled: false,
      isRetry: false,
      isInProgress: false,
    }
  }

  if (msg.is_sent) {
    return {
      mode: 'sent',
      canRemove: false,
      showRemoveButton: false,
      removeButtonDisabled: true,
      removeButtonLabel: '',
      removeButtonTitle: '已发送邮件不参与远端收件箱移出',
      canCollectAndRemove: false,
      collectAndRemoveLabel: '',
      collectAndRemoveTitle: '',
      shortcutEEnabled: false,
      isRetry: false,
      isInProgress: false,
    }
  }

  const modeHint = msg.remote_remove_mode ? `（策略：${remoteRemoveModeLabel(msg.remote_remove_mode)}）` : ''

  if (msg.state === 'ARCHIVE_REQUESTED' || msg.state === 'REMOTE_REMOVING') {
    return {
      mode: 'removing',
      canRemove: false,
      showRemoveButton: true,
      removeButtonDisabled: true,
      removeButtonLabel: '移出线上中...',
      removeButtonTitle: '正在核验本地原件并从远端收件箱移除，请勿重复操作',
      canCollectAndRemove: false,
      collectAndRemoveLabel: '',
      collectAndRemoveTitle: '',
      shortcutEEnabled: false,
      isRetry: false,
      isInProgress: true,
    }
  }

  if (msg.state === 'REMOTE_REMOVED') {
    return {
      mode: 'local_only',
      canRemove: false,
      showRemoveButton: false,
      removeButtonDisabled: true,
      removeButtonLabel: '',
      removeButtonTitle: '已存本地按月归档，已从远端收件箱移出',
      canCollectAndRemove: false,
      collectAndRemoveLabel: '',
      collectAndRemoveTitle: '',
      shortcutEEnabled: false,
      isRetry: false,
      isInProgress: false,
    }
  }

  if (msg.state === 'ARCHIVED_LOCAL') {
    if (busy) {
      return {
        mode: 'removing',
        canRemove: false,
        showRemoveButton: true,
        removeButtonDisabled: true,
        removeButtonLabel: '移出线上中...',
        removeButtonTitle: '正在提交移出线上请求，请稍候',
        canCollectAndRemove: false,
        collectAndRemoveLabel: '',
        collectAndRemoveTitle: '',
        shortcutEEnabled: false,
        isRetry: false,
        isInProgress: true,
      }
    }
    return {
      mode: 'remove',
      canRemove: true,
      showRemoveButton: true,
      removeButtonDisabled: false,
      removeButtonLabel: '移出线上',
      removeButtonTitle: `核验本地 .eml 原件 SHA-256 后退出收件箱，并从远端收件箱移除${modeHint}（快捷键 e）`,
      canCollectAndRemove: true,
      collectAndRemoveLabel: '收藏并移出线上',
      collectAndRemoveTitle: `先复制到处理文件夹（默认 Collect）并核验落盘，再从远端收件箱移除${modeHint}`,
      shortcutEEnabled: true,
      isRetry: false,
      isInProgress: false,
    }
  }

  if (msg.state === 'REMOTE_REMOVE_FAILED') {
    if (busy) {
      return {
        mode: 'removing',
        canRemove: false,
        showRemoveButton: true,
        removeButtonDisabled: true,
        removeButtonLabel: '移出线上中...',
        removeButtonTitle: '正在重新提交移出线上请求，请稍候',
        canCollectAndRemove: false,
        collectAndRemoveLabel: '',
        collectAndRemoveTitle: '',
        shortcutEEnabled: false,
        isRetry: true,
        isInProgress: true,
      }
    }
    const errDetail = msg.remote_remove_error ? `；上次失败：${msg.remote_remove_error}` : ''
    return {
      mode: 'retry',
      canRemove: true,
      showRemoveButton: true,
      removeButtonDisabled: false,
      removeButtonLabel: '重试移出线上',
      removeButtonTitle: `本地原件完好，重新核验并重试从远端收件箱移除${modeHint}${errDetail}（快捷键 e）`,
      canCollectAndRemove: true,
      collectAndRemoveLabel: '收藏并移出线上',
      collectAndRemoveTitle: `先复制到处理文件夹（默认 Collect）并核验落盘，再重试从远端收件箱移除${modeHint}`,
      shortcutEEnabled: true,
      isRetry: true,
      isInProgress: false,
    }
  }

  return {
    mode: 'unavailable',
    canRemove: false,
    showRemoveButton: false,
    removeButtonDisabled: true,
    removeButtonLabel: '',
    removeButtonTitle: '当前状态不支持移出线上',
    canCollectAndRemove: false,
    collectAndRemoveLabel: '',
    collectAndRemoveTitle: '',
    shortcutEEnabled: false,
    isRetry: false,
    isInProgress: false,
  }
}

export interface BatchRemoteSubject {
  id: string
  state: string
  is_sent?: boolean
}

export interface BatchRemoteActionState {
  totalCount: number
  readyIds: string[]
  retryIds: string[]
  actionableIds: string[]
  inProgressCount: number
  localOnlyCount: number
  sentCount: number
  skippedCount: number
  canExecute: boolean
  isRetryOnly: boolean
  primaryLabel: string
  primaryTitle: string
  collectLabel: string
  collectTitle: string
}

export function getBatchRemoteActionState(
  checkedMessages: readonly BatchRemoteSubject[],
  busy = false,
): BatchRemoteActionState {
  const readyIds: string[] = []
  const retryIds: string[] = []
  const actionableIds: string[] = []
  let inProgressCount = 0
  let localOnlyCount = 0
  let sentCount = 0

  for (const m of checkedMessages) {
    if (m.is_sent) {
      sentCount++
      continue
    }
    if (m.state === 'ARCHIVED_LOCAL') {
      readyIds.push(m.id)
      actionableIds.push(m.id)
    } else if (m.state === 'REMOTE_REMOVE_FAILED') {
      retryIds.push(m.id)
      actionableIds.push(m.id)
    } else if (m.state === 'ARCHIVE_REQUESTED' || m.state === 'REMOTE_REMOVING') {
      inProgressCount++
    } else if (m.state === 'REMOTE_REMOVED') {
      localOnlyCount++
    }
  }

  const totalCount = checkedMessages.length
  const skippedCount = totalCount - actionableIds.length
  const isRetryOnly = readyIds.length === 0 && retryIds.length > 0

  if (busy) {
    return {
      totalCount,
      readyIds,
      retryIds,
      actionableIds,
      inProgressCount,
      localOnlyCount,
      sentCount,
      skippedCount,
      canExecute: false,
      isRetryOnly,
      primaryLabel: '移出线上中...',
      primaryTitle: '正在提交批量移出线上请求，请稍候',
      collectLabel: '处理中...',
      collectTitle: '正在提交批量收藏并移出线上请求，请稍候',
    }
  }

  if (actionableIds.length === 0) {
    const onlyInProgress =
      inProgressCount > 0 && inProgressCount === totalCount
    const skipParts: string[] = []
    if (localOnlyCount > 0) skipParts.push(`仅存本地 ${localOnlyCount} 封`)
    if (inProgressCount > 0) skipParts.push(`移出线上中 ${inProgressCount} 封`)
    if (sentCount > 0) skipParts.push(`已发送 ${sentCount} 封`)
    const reason =
      totalCount === 0
        ? '请先勾选需要移出线上的邮件'
        : onlyInProgress
          ? '所选邮件均已在移出线上队列中，请等待完成'
          : skipParts.length > 0
            ? `所选邮件无需移出线上（${skipParts.join('，')}）`
            : '所选邮件当前状态不支持移出线上'

    return {
      totalCount,
      readyIds,
      retryIds,
      actionableIds,
      inProgressCount,
      localOnlyCount,
      sentCount,
      skippedCount,
      canExecute: false,
      isRetryOnly: false,
      primaryLabel: onlyInProgress ? '移出线上中...' : '批量移出线上',
      primaryTitle: reason,
      collectLabel: '收藏并移出线上',
      collectTitle: reason,
    }
  }

  const skipSuffix = skippedCount > 0 ? `（自动跳过 ${skippedCount} 封无需移出邮件）` : ''
  const countSuffix = skippedCount > 0 ? ` (${actionableIds.length})` : ''

  if (isRetryOnly) {
    return {
      totalCount,
      readyIds,
      retryIds,
      actionableIds,
      inProgressCount,
      localOnlyCount,
      sentCount,
      skippedCount,
      canExecute: true,
      isRetryOnly: true,
      primaryLabel: `重试移出线上${countSuffix}`,
      primaryTitle: `重新核验本地原件并重试移出 ${retryIds.length} 封失败邮件${skipSuffix}`,
      collectLabel: `收藏并移出线上${countSuffix}`,
      collectTitle: `先复制到 Collect 处理夹，再重试移出 ${retryIds.length} 封失败邮件${skipSuffix}`,
    }
  }

  const mixDesc =
    retryIds.length > 0
      ? `移出 ${readyIds.length} 封并重试 ${retryIds.length} 封失败邮件`
      : `将 ${readyIds.length} 封邮件退出收件箱并从远端收件箱移除`

  return {
    totalCount,
    readyIds,
    retryIds,
    actionableIds,
    inProgressCount,
    localOnlyCount,
    sentCount,
    skippedCount,
    canExecute: true,
    isRetryOnly: false,
    primaryLabel: `批量移出线上${countSuffix}`,
    primaryTitle: `核验本地原件后${mixDesc}${skipSuffix}`,
    collectLabel: `收藏并移出线上${countSuffix}`,
    collectTitle: `先复制到 Collect 处理夹，再${mixDesc}${skipSuffix}`,
  }
}

export function hasInProgressRemoteRemoval(
  messages: readonly MessageRemoteSubject[],
  activeMessage?: MessageRemoteSubject | null,
): boolean {
  if (
    activeMessage &&
    !activeMessage.is_sent &&
    (activeMessage.state === 'ARCHIVE_REQUESTED' || activeMessage.state === 'REMOTE_REMOVING')
  ) {
    return true
  }
  return messages.some(
    (m) => !m.is_sent && (m.state === 'ARCHIVE_REQUESTED' || m.state === 'REMOTE_REMOVING'),
  )
}

const STATE_TOKEN_RE = /(?:^|\s)state:(?:"[^"]*"|'[^']*'|\S+)/gi

export function extractStateFilterFromQuery(query: string): string {
  const matches = query.match(/(?:^|\s)state:(?:"([^"]*)"|'([^']*)'|(\S+))/i)
  if (!matches) return ''
  return (matches[1] || matches[2] || matches[3] || '').trim().toUpperCase()
}

export function applyStateFilterToQuery(query: string, nextState: string): string {
  const cleaned = query.replace(STATE_TOKEN_RE, ' ').replace(/\s+/g, ' ').trim()
  const normalized = nextState.trim().toUpperCase()
  if (!normalized) {
    return cleaned
  }
  return cleaned ? `${cleaned} state:${normalized}` : `state:${normalized}`
}
