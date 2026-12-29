import { useMemo } from 'react'
import {
  BookmarkPlus,
  ChevronLeft,
  ChevronRight,
  CloudOff,
  Loader2,
  Mail,
  MailOpen,
  Paperclip,
  RotateCw,
  Star,
} from '../icons'
import type { BatchFlagAction } from '../batchFlags'
import { EMPTY_QUICK_FILTERS, hasActiveQuickFilters } from '../navigation'
import type { MessageSummary, QuickFilterState } from '../types'
import {
  formatRelativeDate,
  getAccountBadgeStyle,
  getBatchRemoteActionState,
  stateBadgeInfo,
} from '../utils'

interface MessageListProps {
  title: string
  subtitle?: string
  messages: MessageSummary[]
  total: number
  limit: number
  offset: number
  loading: boolean
  batchRemoving?: boolean
  batchFlagging?: boolean
  selectedId: string | null
  checkedIds: Set<string>
  quickFilters: QuickFilterState
  isStarredView?: boolean
  onChangeQuickFilters: (next: QuickFilterState) => void
  onSelectMessage: (id: string) => void
  onToggleCheck: (id: string) => void
  onToggleCheckAll: () => void
  onClearChecked: () => void
  onBatchFlags: (action: BatchFlagAction) => Promise<void>
  onBatchRemoveRemote: (copyToCollect: boolean) => Promise<void>
  onToggleStar: (msg: MessageSummary) => Promise<void>
  onPageChange: (nextOffset: number) => void
}

export function MessageList({
  title,
  subtitle,
  messages,
  total,
  limit,
  offset,
  loading,
  batchRemoving = false,
  batchFlagging = false,
  selectedId,
  checkedIds,
  quickFilters,
  isStarredView = false,
  onChangeQuickFilters,
  onSelectMessage,
  onToggleCheck,
  onToggleCheckAll,
  onClearChecked,
  onBatchFlags,
  onBatchRemoveRemote,
  onToggleStar,
  onPageChange,
}: MessageListProps) {
  const allChecked = messages.length > 0 && messages.every((m) => checkedIds.has(m.id))
  const hasPrev = offset > 0
  const hasNext = offset + messages.length < total
  const checkedMessages = useMemo(
    () => messages.filter((m) => checkedIds.has(m.id)),
    [messages, checkedIds],
  )
  const batchState = useMemo(
    () => getBatchRemoteActionState(checkedMessages, batchRemoving),
    [checkedMessages, batchRemoving],
  )
  const anyQuickFilterActive = hasActiveQuickFilters(quickFilters)
  const starredPillActive = isStarredView || quickFilters.starredOnly
  const batchBusy = batchRemoving || batchFlagging

  const pillClass = (active: boolean) =>
    `inline-flex items-center gap-1 px-2.5 py-1 text-xs rounded-[var(--ds-radius-pill)] border transition-colors shrink-0 cursor-pointer ${
      active
        ? 'bg-ds-brand-soft text-ds-brand font-semibold border-ds-brand/30'
        : 'bg-ds-subtle text-ds-ink-secondary border-ds-border hover:text-ds-ink hover:border-ds-border-strong'
    }`

  return (
    <section className="h-full flex flex-col bg-ds-surface border-r border-ds-border">
      {/* List header */}
      <div className="px-3.5 py-2.5 border-b border-ds-border flex items-center justify-between gap-2 bg-ds-surface shrink-0">
        <div className="flex items-center gap-2.5 min-w-0">
          <input
            type="checkbox"
            checked={allChecked}
            onChange={onToggleCheckAll}
            aria-label="全选当前页"
            className="w-4 h-4 rounded border-ds-border-strong accent-[var(--ds-brand-fill)] cursor-pointer shrink-0"
          />
          {checkedIds.size > 0 ? (
            <div className="flex items-center gap-2 min-w-0">
              <span className="text-xs font-semibold text-ds-ink tabular-nums">
                已选 {checkedIds.size} 封
              </span>
              <button
                type="button"
                onClick={onClearChecked}
                className="text-[11px] text-ds-ink-secondary hover:text-ds-brand cursor-pointer"
              >
                取消选择
              </button>
            </div>
          ) : (
            <div className="min-w-0">
              <div className="flex items-baseline gap-2 min-w-0">
                <h2 className="text-sm font-semibold text-ds-ink truncate">{title}</h2>
                <span className="text-xs text-ds-ink-secondary tabular-nums shrink-0">{total} 封</span>
              </div>
              {subtitle && (
                <p className="text-[11px] text-ds-ink-secondary truncate mt-0.5" title={subtitle}>
                  {subtitle}
                </p>
              )}
            </div>
          )}
        </div>

        {/* Pagination */}
        {(total > limit || offset > 0) && (
          <div className="flex items-center gap-1 shrink-0">
            <button
              type="button"
              disabled={!hasPrev}
              onClick={() => onPageChange(Math.max(0, offset - limit))}
              className="p-1 text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle disabled:opacity-35 rounded-[var(--ds-radius-xs)] cursor-pointer"
              title="上一页"
            >
              <ChevronLeft className="w-4 h-4" />
            </button>
            <span className="text-[11px] text-ds-ink-secondary tabular-nums">
              {messages.length > 0 ? `${offset + 1}–${Math.min(offset + messages.length, total)}` : `0/${total}`}
            </span>
            <button
              type="button"
              disabled={!hasNext}
              onClick={() => onPageChange(offset + limit)}
              className="p-1 text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle disabled:opacity-35 rounded-[var(--ds-radius-xs)] cursor-pointer"
              title="下一页"
            >
              <ChevronRight className="w-4 h-4" />
            </button>
          </div>
        )}
      </div>

      {/* QuickFilterBar (server-backed pills, consistent total & pagination) */}
      <div
        data-testid="quick-filter-bar"
        role="toolbar"
        aria-label="快捷筛选"
        className="px-3.5 py-2 border-b border-ds-border bg-ds-surface flex items-center gap-1.5 overflow-x-auto shrink-0"
      >
        <button
          type="button"
          data-testid="quick-filter-all"
          aria-pressed={!anyQuickFilterActive}
          onClick={() => onChangeQuickFilters(EMPTY_QUICK_FILTERS)}
          className={pillClass(!anyQuickFilterActive)}
        >
          全部
        </button>
        <button
          type="button"
          data-testid="quick-filter-unread"
          aria-pressed={quickFilters.unreadOnly}
          onClick={() =>
            onChangeQuickFilters({
              ...quickFilters,
              unreadOnly: !quickFilters.unreadOnly,
            })
          }
          className={pillClass(quickFilters.unreadOnly)}
        >
          未读
        </button>
        <button
          type="button"
          data-testid="quick-filter-starred"
          aria-pressed={starredPillActive}
          disabled={isStarredView}
          title={
            isStarredView
              ? '当前已处于星标邮件视图'
              : '按服务端星标条件筛选（与未读、有附件可叠加）'
          }
          onClick={() =>
            onChangeQuickFilters({
              ...quickFilters,
              starredOnly: !quickFilters.starredOnly,
            })
          }
          className={`${pillClass(starredPillActive)} ${isStarredView ? 'cursor-default' : ''}`}
        >
          <Star className={`w-3 h-3 ${starredPillActive ? 'fill-current' : ''}`} />
          星标
        </button>
        <button
          type="button"
          data-testid="quick-filter-attachment"
          aria-pressed={quickFilters.hasAttachment}
          onClick={() =>
            onChangeQuickFilters({
              ...quickFilters,
              hasAttachment: !quickFilters.hasAttachment,
            })
          }
          className={pillClass(quickFilters.hasAttachment)}
        >
          <Paperclip className="w-3 h-3" />
          有附件
        </button>
      </div>

      {/* Bulk Action Bar (Batch Read/Star + Remote Removal) */}
      {checkedIds.size > 0 && (
        <div
          data-testid="batch-action-bar"
          className="px-3.5 py-2 bg-ds-subtle border-b border-ds-border space-y-2 shrink-0"
        >
          {/* Batch Read / Star Controls */}
          <div className="flex items-center gap-1.5 flex-wrap">
            <button
              type="button"
              data-testid="batch-mark-read"
              disabled={batchBusy}
              onClick={() => void onBatchFlags('mark_read')}
              className="inline-flex items-center gap-1 px-2 py-1 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-brand-soft hover:text-ds-brand hover:border-ds-brand/30 disabled:opacity-50 rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
            >
              {batchFlagging ? <Loader2 className="w-3 h-3 animate-spin" /> : <MailOpen className="w-3 h-3" />}
              标已读
            </button>
            <button
              type="button"
              data-testid="batch-mark-unread"
              disabled={batchBusy}
              onClick={() => void onBatchFlags('mark_unread')}
              className="inline-flex items-center gap-1 px-2 py-1 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-brand-soft hover:text-ds-brand hover:border-ds-brand/30 disabled:opacity-50 rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
            >
              <Mail className="w-3 h-3" />
              标未读
            </button>
            <button
              type="button"
              data-testid="batch-star"
              disabled={batchBusy}
              onClick={() => void onBatchFlags('star')}
              className="inline-flex items-center gap-1 px-2 py-1 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-brand-soft hover:text-ds-brand hover:border-ds-brand/30 disabled:opacity-50 rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
            >
              <Star className="w-3 h-3 fill-ds-star-icon text-ds-star-icon" />
              标星标
            </button>
            <button
              type="button"
              data-testid="batch-unstar"
              disabled={batchBusy}
              onClick={() => void onBatchFlags('unstar')}
              className="inline-flex items-center gap-1 px-2 py-1 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-brand-soft hover:text-ds-brand hover:border-ds-brand/30 disabled:opacity-50 rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
            >
              <Star className="w-3 h-3" />
              取消星标
            </button>
          </div>

          {/* Existing Batch Remote Removal Controls */}
          <div className="flex items-center gap-1.5 flex-wrap pt-1.5 border-t border-ds-border">
            <button
              type="button"
              disabled={!batchState.canExecute || batchFlagging}
              onClick={() => void onBatchRemoveRemote(false)}
              title={batchState.primaryTitle}
              className={`inline-flex items-center gap-1 px-2.5 py-1 text-xs font-medium rounded-[var(--ds-radius-sm)] transition-colors ${
                !batchState.canExecute || batchFlagging
                  ? 'text-ds-ink-tertiary bg-ds-surface border border-ds-border cursor-not-allowed'
                  : batchState.isRetryOnly
                    ? 'text-ds-on-fill bg-ds-danger-fill hover:opacity-90 cursor-pointer'
                    : 'text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover cursor-pointer'
              }`}
            >
              {batchRemoving ? (
                <Loader2 className="w-3.5 h-3.5 animate-spin" />
              ) : batchState.isRetryOnly ? (
                <RotateCw className="w-3.5 h-3.5" />
              ) : (
                <CloudOff className="w-3.5 h-3.5" />
              )}
              {batchState.primaryLabel}
            </button>
            <button
              type="button"
              disabled={!batchState.canExecute || batchFlagging}
              onClick={() => void onBatchRemoveRemote(true)}
              title={batchState.collectTitle}
              className={`inline-flex items-center gap-1 px-2.5 py-1 text-xs font-medium rounded-[var(--ds-radius-sm)] border transition-colors ${
                !batchState.canExecute || batchFlagging
                  ? 'text-ds-ink-tertiary bg-ds-surface border border-ds-border cursor-not-allowed'
                  : 'text-ds-brand bg-ds-brand-soft hover:bg-ds-surface border-ds-brand/30 cursor-pointer'
              }`}
            >
              <BookmarkPlus className="w-3.5 h-3.5" />
              {batchState.collectLabel}
            </button>
          </div>
          {!batchRemoving && batchState.skippedCount > 0 && (
            <p className="text-[11px] text-ds-ink-secondary leading-snug">
              {batchState.actionableIds.length === 0
                ? batchState.primaryTitle
                : `已自动跳过 ${batchState.skippedCount} 封无需移出邮件（仅存本地、移出中或已发送）`}
            </p>
          )}
        </div>
      )}

      {/* Message Rows */}
      <div className="flex-1 overflow-y-auto divide-y divide-ds-border">
        {loading && messages.length === 0 ? (
          <div className="p-8 text-center text-xs text-ds-ink-secondary">正在加载邮件列表...</div>
        ) : messages.length === 0 ? (
          <div className="p-10 text-center space-y-2">
            <p className="text-sm font-medium text-ds-ink">当前视图没有匹配的邮件</p>
            <p className="text-xs text-ds-ink-secondary">
              {anyQuickFilterActive
                ? '当前已启用快捷筛选条件，可清除筛选查看该视图下的全部邮件。'
                : '可切换左侧视图或本地按月归档目录，或在顶部搜索栏输入关键词与筛选条件。'}
            </p>
            {anyQuickFilterActive && (
              <button
                type="button"
                onClick={() => onChangeQuickFilters(EMPTY_QUICK_FILTERS)}
                className="mt-1 inline-flex items-center px-3 py-1.5 text-xs font-medium text-ds-brand bg-ds-brand-soft border border-ds-brand/30 hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
              >
                清除快捷筛选
              </button>
            )}
          </div>
        ) : (
          messages.map((msg) => {
            const selected = msg.id === selectedId
            const checked = checkedIds.has(msg.id)
            const badge = getAccountBadgeStyle(msg.account_name || 'Mail', msg.account_sensitivity)
            const stateInfo = stateBadgeInfo(msg.state, { isSent: msg.is_sent })
            const badgeTitle =
              !msg.is_sent && msg.remote_remove_error
                ? `${stateInfo.description}：${msg.remote_remove_error}`
                : stateInfo.description
            const senderDisplay =
              msg.from?.[0]?.name || msg.from?.[0]?.address || msg.from_text || '(未知发件人)'

            return (
              <div
                key={msg.id}
                onClick={() => onSelectMessage(msg.id)}
                className={`px-3.5 py-3 transition-colors cursor-pointer ${
                  selected
                    ? 'bg-ds-brand-soft border-l-2 border-l-ds-brand'
                    : msg.is_read
                      ? 'bg-ds-surface hover:bg-ds-subtle/60 border-l-2 border-l-transparent'
                      : 'bg-ds-subtle/70 hover:bg-ds-subtle border-l-2 border-l-ds-brand/45'
                }`}
              >
                <div className="flex items-start gap-2.5">
                  <div className="pt-0.5 flex flex-col items-center gap-2 shrink-0" onClick={(e) => e.stopPropagation()}>
                    <input
                      type="checkbox"
                      checked={checked}
                      onChange={() => onToggleCheck(msg.id)}
                      aria-label={`选择邮件 ${msg.subject}`}
                      className="w-4 h-4 rounded border-ds-border-strong accent-[var(--ds-brand-fill)] cursor-pointer"
                    />
                    <button
                      type="button"
                      onClick={() => onToggleStar(msg)}
                      title={msg.is_starred ? '取消星标' : '加星标'}
                      className="text-ds-ink-tertiary hover:text-ds-star-icon cursor-pointer"
                    >
                      <Star
                        className={`w-3.5 h-3.5 ${msg.is_starred ? 'fill-ds-star-icon text-ds-star-icon' : ''}`}
                      />
                    </button>
                  </div>

                  <div className="min-w-0 flex-1">
                    {/* Row 1: Account Badge + Sender + Date */}
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-1.5 min-w-0">
                        {!msg.is_read && <span className="w-2 h-2 rounded-full bg-ds-brand shrink-0" />}
                        <span
                          className={`inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium rounded-[var(--ds-radius-xs)] border shrink-0 ${badge.bg} ${badge.text} ${badge.border}`}
                        >
                          {msg.account_name || '未知账号'}
                        </span>
                        <span
                          className={`text-xs truncate ${
                            msg.is_read ? 'text-ds-ink-secondary font-normal' : 'text-ds-ink font-semibold'
                          }`}
                        >
                          {senderDisplay}
                        </span>
                      </div>
                      <span className="text-[11px] text-ds-ink-tertiary tabular-nums shrink-0">
                        {formatRelativeDate(msg.date_utc)}
                      </span>
                    </div>

                    {/* Row 2: Subject */}
                    <div
                      className={`mt-1 text-sm truncate ${
                        msg.is_read ? 'text-ds-ink-secondary font-normal' : 'text-ds-ink font-semibold'
                      }`}
                    >
                      {msg.subject || '(无主题)'}
                    </div>

                    {/* Row 3: Snippet */}
                    {msg.snippet && (
                      <p className="mt-0.5 text-xs text-ds-ink-secondary line-clamp-1">{msg.snippet}</p>
                    )}

                    {/* Row 4: Folders + Attachment + Remote Status */}
                    <div className="mt-1.5 flex items-center flex-wrap gap-1.5">
                      <span
                        title={badgeTitle}
                        className={`inline-flex items-center px-1.5 py-0.5 text-[10px] rounded-[var(--ds-radius-xs)] border ${stateInfo.className}`}
                      >
                        {stateInfo.label}
                      </span>

                      {msg.has_attachments && (
                        <span
                          title={`${msg.attachment_count} 个附件`}
                          className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] text-ds-ink-secondary bg-ds-subtle rounded-[var(--ds-radius-xs)] tabular-nums"
                        >
                          <Paperclip className="w-2.5 h-2.5" />
                          {msg.attachment_count}
                        </span>
                      )}

                      {msg.folders.map((fl) => (
                        <span
                          key={fl.id}
                          className="inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium text-ds-collect bg-ds-collect-soft border border-ds-collect/25 rounded-[var(--ds-radius-xs)]"
                        >
                          {fl.path}
                        </span>
                      ))}
                    </div>
                  </div>
                </div>
              </div>
            )
          })
        )}
      </div>
    </section>
  )
}
