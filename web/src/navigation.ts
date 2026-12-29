import type { ActiveSelection, QuickFilterState } from './types'

export type UnifiedViewKey = 'inbox' | 'starred' | 'drafts' | 'sent' | 'all' | 'legacy_temp'

export type SettingsTab = 'accounts' | 'rules' | 'webhooks' | 'security'

export type ParsedRouteHash =
  | { page: 'mail'; draftId?: string }
  | { page: 'settings'; tab: SettingsTab }

export const EMPTY_QUICK_FILTERS: QuickFilterState = {
  unreadOnly: false,
  starredOnly: false,
  hasAttachment: false,
}

export function hasActiveQuickFilters(filters: QuickFilterState): boolean {
  return filters.unreadOnly || filters.starredOnly || filters.hasAttachment
}

export interface MessageListParamOptions {
  query?: string
  limit: number
  offset: number
  quickFilters?: QuickFilterState
}

/**
 * Parse both `#/settings/security` and `#settings/security` hash formats cleanly
 * so legacy links (`/#settings/security`, `#/settings/mcp`) and SPA navigation stay consistent.
 */
export function parseRouteHash(rawHash: string): ParsedRouteHash {
  const normalized = rawHash.replace(/^#\/?/, '').trim()
  if (normalized === 'settings' || normalized.startsWith('settings/')) {
    const sub = normalized.slice('settings'.length).replace(/^\/+/, '').split(/[/?#]/)[0] || ''
    switch (sub) {
      case 'rules':
        return { page: 'settings', tab: 'rules' }
      case 'webhooks':
        return { page: 'settings', tab: 'webhooks' }
      case 'security':
      case 'mcp':
        return { page: 'settings', tab: 'security' }
      default:
        return { page: 'settings', tab: 'accounts' }
    }
  }
  const draftMatch = normalized.match(/^drafts\/([^/?#]+)/)
  if (draftMatch) {
    return { page: 'mail', draftId: decodeURIComponent(draftMatch[1]) }
  }
  return { page: 'mail' }
}

export function makeArchiveSentSelection(account?: { id: string; name: string }): ActiveSelection {
  if (account) {
    return {
      kind: 'sent',
      accountId: account.id,
      accountName: account.name,
      label: `已发送 / ${account.name}`,
    }
  }
  return {
    kind: 'sent',
    label: '已发送',
  }
}

export function buildMessageListParams(
  selection: ActiveSelection,
  options: MessageListParamOptions,
): Record<string, string | number | boolean | undefined> {
  const params: Record<string, string | number | boolean | undefined> = {
    limit: options.limit,
    offset: options.offset,
    q: options.query?.trim() || undefined,
  }
  if (selection.kind === 'view') {
    params.view = selection.view
  } else if (selection.kind === 'folder') {
    params.folder = selection.folderPath
  } else if (selection.kind === 'account') {
    params.account_id = selection.accountId
    if (selection.month) {
      params.month = selection.month
    }
  } else if (selection.kind === 'sent') {
    params.view = 'sent'
    if (selection.accountId) {
      params.account_id = selection.accountId
    }
  }

  const qf = options.quickFilters
  if (qf) {
    if (qf.unreadOnly) {
      params.unread_only = '1'
    }
    if (qf.hasAttachment) {
      params.has_attachment = '1'
    }
    if (qf.starredOnly) {
      params.view = 'starred'
    }
  }

  return params
}

export function selectionSubtitle(sel: ActiveSelection): string {
  if (sel.kind === 'view') {
    switch (sel.view) {
      case 'inbox':
        return '仍在线上待处理 · 到达即自动存本地按月归档'
      case 'all':
        return '全部本地邮件 · 含线上保留、仅存本地与已发送'
      case 'sent':
        return '已发送邮件 · 已自动存本地按月归档'
      case 'legacy_temp':
        return '历史迁移导入的临时本地归档'
      default:
        return ''
    }
  }
  if (sel.kind === 'folder') {
    return '文件夹副本 · 移除副本不影响本地原件'
  }
  if (sel.kind === 'sent') {
    return sel.accountId
      ? '该邮箱已发送邮件 · 已自动存本地按月归档'
      : '全部已发送邮件 · 已自动存本地按月归档'
  }
  return '本地按月归档原件目录'
}

export function defaultComposeAccountId(
  sel: ActiveSelection,
  activeMessageAccountId?: string,
): string | undefined {
  if (sel.kind === 'account') {
    return sel.accountId
  }
  if (sel.kind === 'sent' && sel.accountId) {
    return sel.accountId
  }
  return activeMessageAccountId
}

export function isUnifiedViewSelected(sel: ActiveSelection, view: UnifiedViewKey): boolean {
  return sel.kind === 'view' && sel.view === view
}

export function isFolderSelected(sel: ActiveSelection, folderPath: string): boolean {
  return sel.kind === 'folder' && sel.folderPath === folderPath
}

export function isAccountArchiveSelected(sel: ActiveSelection, accountId: string): boolean {
  return sel.kind === 'account' && sel.accountId === accountId && !sel.month
}

export function isAccountMonthSelected(sel: ActiveSelection, accountId: string, ym: string): boolean {
  return sel.kind === 'account' && sel.accountId === accountId && sel.month === ym
}

export function isArchiveSentRootSelected(sel: ActiveSelection): boolean {
  return sel.kind === 'sent' && !sel.accountId
}

export function isArchiveSentAccountSelected(sel: ActiveSelection, accountId: string): boolean {
  return sel.kind === 'sent' && sel.accountId === accountId
}
