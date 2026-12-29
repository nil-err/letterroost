import { useState, type FormEvent } from 'react'
import {
  ChevronDown,
  ChevronRight,
  FileEdit,
  Folder,
  FolderPlus,
  History,
  Inbox,
  Layers,
  Pencil,
  RefreshCw,
  Send,
  Star,
  Trash2,
} from '../icons'
import type { ActiveSelection, NavFolder, NavTreeResponse } from '../types'
import {
  isAccountArchiveSelected,
  isAccountMonthSelected,
  isArchiveSentAccountSelected,
  isArchiveSentRootSelected,
  isFolderSelected,
  isUnifiedViewSelected,
  makeArchiveSentSelection,
  type UnifiedViewKey,
} from '../navigation'
import { syncLampClass } from '../utils'

interface SidebarProps {
  nav: NavTreeResponse | null
  selection: ActiveSelection
  onSelect: (sel: ActiveSelection) => void
  onCreateFolder: (path: string) => Promise<void>
  onRenameFolder: (id: string, newPath: string) => Promise<void>
  onDeleteFolder: (id: string, path: string) => Promise<void>
  onSyncAccount: (accountId: string, accountName: string) => Promise<void>
}

export function Sidebar({
  nav,
  selection,
  onSelect,
  onCreateFolder,
  onRenameFolder,
  onDeleteFolder,
  onSyncAccount,
}: SidebarProps) {
  const [expandedAccounts, setExpandedAccounts] = useState<Record<string, boolean>>({})
  const [sentExpanded, setSentExpanded] = useState(false)
  const [creatingFolder, setCreatingFolder] = useState(false)
  const [newFolderPath, setNewFolderPath] = useState('')
  const [syncingId, setSyncingId] = useState<string | null>(null)

  const toggleAccount = (id: string) => {
    setExpandedAccounts((prev) => ({ ...prev, [id]: !prev[id] }))
  }

  const submitNewFolder = async (e: FormEvent) => {
    e.preventDefault()
    const clean = newFolderPath.trim()
    if (!clean) return
    await onCreateFolder(clean)
    setNewFolderPath('')
    setCreatingFolder(false)
  }

  const handleRename = async (f: NavFolder) => {
    const next = window.prompt('输入新的文件夹路径（可用 / 分层，例如：财务/发票）', f.path)
    if (!next || next.trim() === f.path) return
    await onRenameFolder(f.id, next.trim())
  }

  const handleDelete = async (f: NavFolder) => {
    if (!window.confirm(`确认删除文件夹「${f.path}」？仅移除文件夹副本，本地归档原件不受影响。`)) {
      return
    }
    await onDeleteFolder(f.id, f.path)
  }

  const handleSync = async (id: string, name: string) => {
    setSyncingId(id)
    try {
      await onSyncAccount(id, name)
    } finally {
      setTimeout(() => setSyncingId((cur) => (cur === id ? null : cur)), 600)
    }
  }

  const unified = nav?.unified
  const folders = nav?.folders ?? []
  const accounts = nav?.accounts ?? []

  const isView = (v: UnifiedViewKey) => isUnifiedViewSelected(selection, v)
  const sentRootSelected = isArchiveSentRootSelected(selection)

  return (
    <aside className="h-full flex flex-col bg-ds-canvas border-r border-ds-border select-none overflow-y-auto">
      {/* Unified Views */}
      <div className="p-3 space-y-0.5">
        <div className="px-2 pb-1.5 text-[11px] font-semibold text-ds-ink-tertiary">统一视图</div>

        <button
          type="button"
          onClick={() => onSelect({ kind: 'view', view: 'inbox', label: '收件箱' })}
          title="仍在线上待处理邮件（到达时已自动存本地按月归档）"
          className={`w-full flex items-center justify-between px-2.5 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors cursor-pointer ${
            isView('inbox') ? 'bg-ds-brand-soft text-ds-brand font-medium' : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
          }`}
        >
          <span className="flex items-center gap-2.5 truncate">
            <Inbox className="w-4 h-4 shrink-0" />
            <span className="truncate">收件箱</span>
          </span>
          <span className="flex items-center gap-1.5 tabular-nums text-xs">
            {unified && unified.inbox_unread > 0 && (
              <span className="px-1.5 py-0.5 rounded-full bg-ds-brand-fill text-ds-on-fill text-[11px] font-medium leading-none">
                {unified.inbox_unread}
              </span>
            )}
            <span className="text-ds-ink-secondary">{unified?.inbox ?? 0}</span>
          </span>
        </button>

        <button
          type="button"
          onClick={() => onSelect({ kind: 'view', view: 'starred', label: '星标邮件' })}
          className={`w-full flex items-center justify-between px-2.5 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors cursor-pointer ${
            isView('starred') ? 'bg-ds-brand-soft text-ds-brand font-medium' : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
          }`}
        >
          <span className="flex items-center gap-2.5 truncate">
            <Star className="w-4 h-4 shrink-0" />
            <span className="truncate">星标</span>
          </span>
          <span className="tabular-nums text-xs text-ds-ink-secondary">{unified?.starred ?? 0}</span>
        </button>

        <button
          type="button"
          onClick={() => onSelect({ kind: 'view', view: 'drafts', label: '草稿箱' })}
          className={`w-full flex items-center justify-between px-2.5 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors cursor-pointer ${
            isView('drafts') ? 'bg-ds-brand-soft text-ds-brand font-medium' : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
          }`}
        >
          <span className="flex items-center gap-2.5 truncate">
            <FileEdit className="w-4 h-4 shrink-0" />
            <span className="truncate">草稿箱</span>
          </span>
          <span className="flex items-center gap-1.5 tabular-nums text-xs">
            {unified && unified.drafts > 0 ? (
              <span className="px-1.5 py-0.5 rounded-full bg-ds-warning-badge-bg text-ds-warning-badge-fg text-[11px] font-semibold leading-none">
                {unified.drafts}
              </span>
            ) : (
              <span className="text-ds-ink-secondary">0</span>
            )}
          </span>
        </button>

        <div>
          <div
            className={`group flex items-center justify-between px-1.5 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors ${
              isView('sent') || sentRootSelected
                ? 'bg-ds-brand-soft text-ds-brand font-medium'
                : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
            }`}
          >
            {accounts.length > 0 ? (
              <button
                type="button"
                onClick={() => setSentExpanded((v) => !v)}
                className="p-0.5 text-ds-ink-tertiary hover:text-ds-ink cursor-pointer"
                title={sentExpanded ? '收起各邮箱已发送' : '按邮箱展开已发送'}
                aria-expanded={sentExpanded}
                aria-label={sentExpanded ? '收起已发送目录' : '展开已发送目录'}
              >
                {sentExpanded ? (
                  <ChevronDown className="w-3.5 h-3.5" />
                ) : (
                  <ChevronRight className="w-3.5 h-3.5" />
                )}
              </button>
            ) : (
              <span className="w-1" />
            )}

            <button
              type="button"
              onClick={() => onSelect({ kind: 'view', view: 'sent', label: '已发送' })}
              className="flex items-center gap-2 min-w-0 flex-1 text-left ml-0.5 cursor-pointer"
            >
              <Send className="w-4 h-4 shrink-0" />
              <span className="truncate">已发送</span>
            </button>
            <span className="tabular-nums text-xs text-ds-ink-secondary pr-1 shrink-0">{unified?.sent ?? 0}</span>
          </div>

          {sentExpanded && accounts.length > 0 && (
            <div className="ml-5 pl-2 border-l border-ds-border my-1 space-y-0.5">
              {accounts.map((acc) => {
                const lamp = syncLampClass(acc.sync_status)
                const sentAcctSelected = isArchiveSentAccountSelected(selection, acc.id)
                return (
                  <button
                    key={acc.id}
                    type="button"
                    onClick={() => onSelect(makeArchiveSentSelection(acc))}
                    title={`${acc.name} (${acc.email || '未填邮箱'}) · ${lamp.label} · 已发送 ${acc.sent_count} 封${acc.last_error ? `: ${acc.last_error}` : ''}`}
                    className={`w-full flex items-center justify-between gap-2 px-2 py-1 rounded-[var(--ds-radius-xs)] text-xs transition-colors cursor-pointer ${
                      sentAcctSelected
                        ? 'bg-ds-brand-soft text-ds-brand font-medium'
                        : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
                    }`}
                  >
                    <span className="flex items-center gap-2 min-w-0 truncate">
                      <span className={`w-2 h-2 rounded-full shrink-0 ${lamp.dot}`} />
                      <span className="truncate">{acc.name}</span>
                    </span>
                    <span className="tabular-nums text-ds-ink-tertiary shrink-0">{acc.sent_count}</span>
                  </button>
                )
              })}
            </div>
          )}
        </div>

        <button
          type="button"
          onClick={() => onSelect({ kind: 'view', view: 'all', label: '全部邮件' })}
          title="全部本地邮件（到达即自动按月归档，含线上保留、仅存本地与已发送）"
          className={`w-full flex items-center justify-between px-2.5 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors cursor-pointer ${
            isView('all') ? 'bg-ds-brand-soft text-ds-brand font-medium' : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
          }`}
        >
          <span className="flex items-center gap-2.5 truncate">
            <Layers className="w-4 h-4 shrink-0" />
            <span className="truncate">全部邮件</span>
          </span>
          <span className="tabular-nums text-xs text-ds-ink-secondary">{unified?.all ?? 0}</span>
        </button>

        {unified && unified.legacy_temp > 0 && (
          <button
            type="button"
            onClick={() => onSelect({ kind: 'view', view: 'legacy_temp', label: '历史归档' })}
            title="历史迁移导入的本地归档原件"
            className={`w-full flex items-center justify-between px-2.5 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors cursor-pointer ${
              isView('legacy_temp') ? 'bg-ds-brand-soft text-ds-brand font-medium' : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
            }`}
          >
            <span className="flex items-center gap-2.5 truncate">
              <History className="w-4 h-4 shrink-0" />
              <span className="truncate">历史归档</span>
            </span>
            <span className="tabular-nums text-xs text-ds-ink-secondary">{unified.legacy_temp}</span>
          </button>
        )}
      </div>

      {/* Folders */}
      <div className="px-3 py-2 border-t border-ds-border">
        <div className="flex items-center justify-between px-2 pb-1.5">
          <span className="text-[11px] font-semibold text-ds-ink-tertiary">文件夹</span>
          <button
            type="button"
            onClick={() => setCreatingFolder((v) => !v)}
            title="新建文件夹"
            className="p-1 text-ds-ink-tertiary hover:text-ds-brand hover:bg-ds-brand-soft rounded-[var(--ds-radius-xs)] cursor-pointer"
          >
            <FolderPlus className="w-3.5 h-3.5" />
          </button>
        </div>

        {creatingFolder && (
          <form onSubmit={submitNewFolder} className="mb-2 px-1 flex gap-1">
            <input
              type="text"
              autoFocus
              value={newFolderPath}
              onChange={(e) => setNewFolderPath(e.target.value)}
              placeholder="如 Collect 或 Finance/Invoices"
              className="flex-1 min-w-0 px-2 py-1 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-xs)] focus:outline-none focus:border-ds-border-focus"
            />
            <button
              type="submit"
              className="px-2 py-1 text-xs font-medium bg-ds-brand-fill text-ds-on-fill rounded-[var(--ds-radius-xs)] hover:bg-ds-brand-hover cursor-pointer"
            >
              新建
            </button>
          </form>
        )}

        <div className="space-y-0.5">
          {folders.length === 0 ? (
            <div className="px-2.5 py-2 text-xs text-ds-ink-tertiary">暂无文件夹</div>
          ) : (
            folders.map((f) => {
              const depth = f.path.split('/').length - 1
              const active = isFolderSelected(selection, f.path)
              return (
                <div
                  key={f.id}
                  style={{ paddingLeft: `${8 + depth * 14}px` }}
                  className={`group flex items-center justify-between pr-2 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors ${
                    active ? 'bg-ds-brand-soft text-ds-brand font-medium' : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
                  }`}
                >
                  <button
                    type="button"
                    onClick={() => onSelect({ kind: 'folder', folderPath: f.path, label: f.path })}
                    className="flex items-center gap-2 min-w-0 flex-1 text-left cursor-pointer"
                  >
                    <Folder className={`w-3.5 h-3.5 shrink-0 ${active ? 'text-ds-brand' : 'text-ds-ink-tertiary'}`} />
                    <span className="truncate" title={f.path}>
                      {f.name}
                    </span>
                  </button>
                  <div className="flex items-center gap-1 shrink-0">
                    {f.kind !== 'system' && (
                      <span className="hidden group-hover:flex items-center gap-0.5">
                        <button
                          type="button"
                          onClick={() => handleRename(f)}
                          title="重命名文件夹"
                          className="p-0.5 text-ds-ink-tertiary hover:text-ds-ink cursor-pointer"
                        >
                          <Pencil className="w-3 h-3" />
                        </button>
                        <button
                          type="button"
                          onClick={() => handleDelete(f)}
                          title="删除文件夹（不影响本地归档原件）"
                          className="p-0.5 text-ds-ink-tertiary hover:text-ds-danger cursor-pointer"
                        >
                          <Trash2 className="w-3 h-3" />
                        </button>
                      </span>
                    )}
                    <span className="tabular-nums text-xs text-ds-ink-secondary">{f.count}</span>
                  </div>
                </div>
              )
            })
          )}
        </div>
      </div>

      {/* Accounts Monthly Archive Tree */}
      <div className="px-3 py-2 border-t border-ds-border flex-1">
        <div className="px-2 pb-1.5 text-[11px] font-semibold text-ds-ink-tertiary tabular-nums">
          本地按月归档 ({accounts.length})
        </div>

        <div className="space-y-1">
          {accounts.length === 0 ? (
            <div className="px-2.5 py-2 text-xs text-ds-ink-tertiary">
              尚未配置邮箱账号，请点击右上角设置添加。
            </div>
          ) : (
            accounts.map((acc) => {
              const lamp = syncLampClass(acc.sync_status)
              const expanded = Boolean(expandedAccounts[acc.id])
              const acctSelected = isAccountArchiveSelected(selection, acc.id)

              return (
                <div key={acc.id}>
                  <div
                    className={`group flex items-center justify-between px-1.5 py-1.5 rounded-[var(--ds-radius-sm)] text-sm transition-colors ${
                      acctSelected ? 'bg-ds-brand-soft text-ds-brand font-medium' : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
                    }`}
                  >
                    <button
                      type="button"
                      onClick={() => toggleAccount(acc.id)}
                      className="p-0.5 text-ds-ink-tertiary hover:text-ds-ink cursor-pointer"
                      title={expanded ? '收起月份' : '展开本地按月归档'}
                    >
                      {expanded ? <ChevronDown className="w-3.5 h-3.5" /> : <ChevronRight className="w-3.5 h-3.5" />}
                    </button>

                    <button
                      type="button"
                      onClick={() =>
                        onSelect({
                          kind: 'account',
                          accountId: acc.id,
                          accountName: acc.name,
                          label: acc.name,
                        })
                      }
                      className="flex items-center gap-1.5 min-w-0 flex-1 text-left ml-0.5 cursor-pointer"
                      title={`${acc.name} (${acc.email || '未填邮箱'}) · ${lamp.label}${acc.last_error ? `: ${acc.last_error}` : ''}`}
                    >
                      <span className={`w-2 h-2 rounded-full shrink-0 ${lamp.dot}`} />
                      <span className="truncate">{acc.name}</span>
                      {acc.sensitivity === 'work' && (
                        <span className="px-1 py-0.5 text-[10px] leading-none font-medium rounded-[var(--ds-radius-xs)] bg-ds-danger-soft text-ds-danger border border-ds-danger/25 shrink-0">
                          工作
                        </span>
                      )}
                    </button>

                    <div className="flex items-center gap-1 shrink-0">
                      <button
                        type="button"
                        onClick={() => handleSync(acc.id, acc.name)}
                        title={`立即同步 ${acc.name}`}
                        className="p-1 text-ds-ink-tertiary hover:text-ds-brand rounded-[var(--ds-radius-xs)] opacity-70 group-hover:opacity-100 cursor-pointer"
                      >
                        <RefreshCw className={`w-3 h-3 ${syncingId === acc.id ? 'animate-spin text-ds-brand' : ''}`} />
                      </button>
                      <span className="tabular-nums text-xs text-ds-ink-secondary">{acc.total_count}</span>
                    </div>
                  </div>

                  {expanded && (
                    <div className="ml-5 pl-2 border-l border-ds-border my-1 space-y-0.5">
                      {acc.months.length === 0 ? (
                        <div className="px-2 py-1 text-xs text-ds-ink-tertiary">暂无本地按月归档</div>
                      ) : (
                        acc.months.map((m) => {
                          const mActive = isAccountMonthSelected(selection, acc.id, m.ym)
                          return (
                            <button
                              key={m.ym}
                              type="button"
                              onClick={() =>
                                onSelect({
                                  kind: 'account',
                                  accountId: acc.id,
                                  accountName: acc.name,
                                  month: m.ym,
                                  label: `${acc.name} / ${m.ym}`,
                                })
                              }
                              className={`w-full flex items-center justify-between px-2 py-1 rounded-[var(--ds-radius-xs)] text-xs transition-colors cursor-pointer ${
                                mActive
                                  ? 'bg-ds-brand-soft text-ds-brand font-medium'
                                  : 'text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle'
                              }`}
                            >
                              <span className="tabular-nums font-mono">{m.ym}</span>
                              <span className="tabular-nums text-ds-ink-tertiary">{m.count}</span>
                            </button>
                          )
                        })
                      )}
                    </div>
                  )}
                </div>
              )
            })
          )}
        </div>
      </div>
    </aside>
  )
}
