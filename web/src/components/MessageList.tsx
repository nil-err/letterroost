import { useMemo } from 'react'
import {
  BookmarkPlus,
  ChevronLeft,
  ChevronRight,
  CloudOff,
  Loader2,
  Paperclip,
  RotateCw,
  Star,
} from '../icons'
import type { MessageSummary } from '../types'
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
  selectedId: string | null
  checkedIds: Set<string>
  onSelectMessage: (id: string) => void
  onToggleCheck: (id: string) => void
  onToggleCheckAll: () => void
  onClearChecked: () => void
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
  selectedId,
  checkedIds,
  onSelectMessage,
  onToggleCheck,
  onToggleCheckAll,
  onClearChecked,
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

  return (
    <section className="h-full flex flex-col bg-white border-r border-[#E4E7EC]">
      {/* List header */}
      <div className="px-3.5 py-2.5 border-b border-[#E4E7EC] flex items-center justify-between gap-2 bg-white shrink-0">
        <div className="flex items-center gap-2.5 min-w-0">
          <input
            type="checkbox"
            checked={allChecked}
            onChange={onToggleCheckAll}
            aria-label="全选当前页"
            className="w-4 h-4 rounded border-[#D0D5DD] text-[#1D4ED8] focus:ring-blue-500 cursor-pointer shrink-0"
          />
          {checkedIds.size > 0 ? (
            <div className="flex items-center gap-2 min-w-0">
              <span className="text-xs font-semibold text-[#101828] tabular-nums">
                已选 {checkedIds.size} 封
              </span>
              <button
                type="button"
                onClick={onClearChecked}
                className="text-[11px] text-[#667085] hover:text-[#1D4ED8] cursor-pointer"
              >
                取消选择
              </button>
            </div>
          ) : (
            <div className="min-w-0">
              <div className="flex items-baseline gap-2 min-w-0">
                <h2 className="text-sm font-semibold text-[#101828] truncate">{title}</h2>
                <span className="text-xs text-[#667085] tabular-nums shrink-0">{total} 封</span>
              </div>
              {subtitle && (
                <p className="text-[11px] text-[#667085] truncate mt-0.5" title={subtitle}>
                  {subtitle}
                </p>
              )}
            </div>
          )}
        </div>

        {/* Pagination */}
        {total > limit && (
          <div className="flex items-center gap-1 shrink-0">
            <button
              type="button"
              disabled={!hasPrev}
              onClick={() => onPageChange(Math.max(0, offset - limit))}
              className="p-1 text-[#475467] hover:bg-slate-100 disabled:opacity-30 rounded cursor-pointer"
              title="上一页"
            >
              <ChevronLeft className="w-4 h-4" />
            </button>
            <span className="text-[11px] text-[#667085] tabular-nums">
              {offset + 1}–{Math.min(offset + messages.length, total)}
            </span>
            <button
              type="button"
              disabled={!hasNext}
              onClick={() => onPageChange(offset + limit)}
              className="p-1 text-[#475467] hover:bg-slate-100 disabled:opacity-30 rounded cursor-pointer"
              title="下一页"
            >
              <ChevronRight className="w-4 h-4" />
            </button>
          </div>
        )}
      </div>

      {/* Bulk Remote-Removal Action Bar */}
      {checkedIds.size > 0 && (
        <div className="px-3.5 py-2 bg-[#F7F8FA] border-b border-[#E4E7EC] space-y-1.5 shrink-0">
          <div className="flex items-center gap-1.5 flex-wrap">
            <button
              type="button"
              disabled={!batchState.canExecute}
              onClick={() => void onBatchRemoveRemote(false)}
              title={batchState.primaryTitle}
              className={`inline-flex items-center gap-1 px-2.5 py-1 text-xs font-medium rounded-md transition-colors ${
                !batchState.canExecute
                  ? 'text-[#667085] bg-slate-200/70 cursor-not-allowed'
                  : batchState.isRetryOnly
                    ? 'text-white bg-[#B91C1C] hover:bg-red-800 cursor-pointer'
                    : 'text-white bg-[#1D4ED8] hover:bg-blue-800 cursor-pointer'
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
              disabled={!batchState.canExecute}
              onClick={() => void onBatchRemoveRemote(true)}
              title={batchState.collectTitle}
              className={`inline-flex items-center gap-1 px-2.5 py-1 text-xs font-medium rounded-md border transition-colors ${
                !batchState.canExecute
                  ? 'text-[#667085] bg-slate-100 border-slate-200 cursor-not-allowed'
                  : 'text-[#1D4ED8] bg-blue-50 hover:bg-blue-100 border-blue-200 cursor-pointer'
              }`}
            >
              <BookmarkPlus className="w-3.5 h-3.5" />
              {batchState.collectLabel}
            </button>
          </div>
          {!batchRemoving && batchState.skippedCount > 0 && (
            <p className="text-[11px] text-[#667085] leading-snug">
              {batchState.actionableIds.length === 0
                ? batchState.primaryTitle
                : `已自动跳过 ${batchState.skippedCount} 封无需移出邮件（仅存本地、移出中或已发送）`}
            </p>
          )}
        </div>
      )}

      {/* Message Rows */}
      <div className="flex-1 overflow-y-auto divide-y divide-[#F2F4F7]">
        {loading && messages.length === 0 ? (
          <div className="p-8 text-center text-xs text-[#667085]">正在加载邮件列表...</div>
        ) : messages.length === 0 ? (
          <div className="p-10 text-center">
            <p className="text-sm font-medium text-[#344054]">当前视图没有匹配的邮件</p>
            <p className="text-xs text-[#667085] mt-1">
              可切换左侧视图或本地按月归档目录，或在顶部搜索栏输入关键词与筛选条件。
            </p>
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
                    ? 'bg-blue-50/75 border-l-2 border-l-[#1D4ED8]'
                    : msg.is_read
                      ? 'bg-white hover:bg-slate-50 border-l-2 border-l-transparent'
                      : 'bg-slate-50/60 hover:bg-slate-100/70 border-l-2 border-l-[#1D4ED8]/40'
                }`}
              >
                <div className="flex items-start gap-2.5">
                  <div className="pt-0.5 flex flex-col items-center gap-2 shrink-0" onClick={(e) => e.stopPropagation()}>
                    <input
                      type="checkbox"
                      checked={checked}
                      onChange={() => onToggleCheck(msg.id)}
                      aria-label={`选择邮件 ${msg.subject}`}
                      className="w-4 h-4 rounded border-[#D0D5DD] text-[#1D4ED8] focus:ring-blue-500 cursor-pointer"
                    />
                    <button
                      type="button"
                      onClick={() => onToggleStar(msg)}
                      title={msg.is_starred ? '取消星标' : '加星标'}
                      className="text-[#98A2B3] hover:text-amber-500 cursor-pointer"
                    >
                      <Star
                        className={`w-3.5 h-3.5 ${msg.is_starred ? 'fill-amber-400 text-amber-400' : ''}`}
                      />
                    </button>
                  </div>

                  <div className="min-w-0 flex-1">
                    {/* Row 1: Account Badge + Sender + Date */}
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-1.5 min-w-0">
                        {!msg.is_read && <span className="w-2 h-2 rounded-full bg-[#1D4ED8] shrink-0" />}
                        <span
                          className={`inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium rounded border shrink-0 ${badge.bg} ${badge.text} ${badge.border}`}
                        >
                          {msg.account_name || '未知账号'}
                        </span>
                        <span
                          className={`text-xs truncate ${
                            msg.is_read ? 'text-[#475467] font-normal' : 'text-[#101828] font-semibold'
                          }`}
                        >
                          {senderDisplay}
                        </span>
                      </div>
                      <span className="text-[11px] text-[#667085] tabular-nums shrink-0">
                        {formatRelativeDate(msg.date_utc)}
                      </span>
                    </div>

                    {/* Row 2: Subject */}
                    <div
                      className={`mt-1 text-sm truncate ${
                        msg.is_read ? 'text-[#344054] font-normal' : 'text-[#101828] font-semibold'
                      }`}
                    >
                      {msg.subject || '(无主题)'}
                    </div>

                    {/* Row 3: Snippet */}
                    {msg.snippet && (
                      <p className="mt-0.5 text-xs text-[#667085] line-clamp-1">{msg.snippet}</p>
                    )}

                    {/* Row 4: Folders + Attachment + Remote Status */}
                    <div className="mt-1.5 flex items-center flex-wrap gap-1.5">
                      <span
                        title={badgeTitle}
                        className={`inline-flex items-center px-1.5 py-0.5 text-[10px] rounded border ${stateInfo.className}`}
                      >
                        {stateInfo.label}
                      </span>

                      {msg.has_attachments && (
                        <span
                          title={`${msg.attachment_count} 个附件`}
                          className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] text-[#475467] bg-slate-100 rounded"
                        >
                          <Paperclip className="w-2.5 h-2.5" />
                          {msg.attachment_count}
                        </span>
                      )}

                      {msg.folders.map((fl) => (
                        <span
                          key={fl.id}
                          className="inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium text-indigo-700 bg-indigo-50 border border-indigo-200 rounded"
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
