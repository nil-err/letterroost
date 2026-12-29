import { Bot, FileEdit, KeyRound, Paperclip, PenSquare, Trash2 } from '../icons'
import type { DraftDTO } from '../types'
import { formatRelativeDate, getAccountBadgeStyle } from '../utils'

interface DraftListProps {
  drafts: DraftDTO[]
  loading: boolean
  activeDraftId: string | null
  onOpenDraft: (draft: DraftDTO) => void
  onDeleteDraft: (draft: DraftDTO) => Promise<void>
  onComposeNew: () => void
}

function modeLabel(mode: string): string {
  switch (mode) {
    case 'reply':
      return '回复'
    case 'reply_all':
      return '全部回复'
    case 'forward':
      return '转发'
    default:
      return '草稿'
  }
}

function formatCreatedByLabel(createdBy: string): string {
  const raw = (createdBy || '').trim()
  if (!raw || raw === 'web') return ''
  if (raw.startsWith('mcp:')) {
    return `MCP · ${raw.slice(4)}`
  }
  return raw
}

export function DraftList({
  drafts,
  loading,
  activeDraftId,
  onOpenDraft,
  onDeleteDraft,
  onComposeNew,
}: DraftListProps) {
  return (
    <section className="h-full flex flex-col bg-ds-surface border-r border-ds-border">
      <div className="px-3.5 py-2.5 border-b border-ds-border flex items-center justify-between gap-2 bg-ds-surface shrink-0">
        <div className="flex items-baseline gap-2 min-w-0">
          <h2 className="text-sm font-semibold text-ds-ink truncate">草稿箱</h2>
          <span className="text-xs text-ds-ink-secondary tabular-nums shrink-0">{drafts.length} 封</span>
        </div>
        <button
          type="button"
          onClick={onComposeNew}
          className="inline-flex items-center gap-1 px-2.5 py-1 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
        >
          <PenSquare className="w-3.5 h-3.5" />
          写邮件
        </button>
      </div>

      <div className="flex-1 overflow-y-auto divide-y divide-ds-border">
        {loading && drafts.length === 0 ? (
          <div className="p-8 text-center text-xs text-ds-ink-secondary">正在加载草稿箱...</div>
        ) : drafts.length === 0 ? (
          <div className="p-10 text-center">
            <div className="w-10 h-10 mx-auto mb-2.5 rounded-[var(--ds-radius-lg)] bg-ds-subtle border border-ds-border flex items-center justify-center text-ds-ink-secondary">
              <FileEdit className="w-5 h-5" />
            </div>
            <p className="text-sm font-medium text-ds-ink">草稿箱为空</p>
            <p className="text-xs text-ds-ink-secondary mt-1">撰写邮件时会自动保存草稿，发送成功后将自动清理。</p>
          </div>
        ) : (
          drafts.map((d) => {
            const selected = d.id === activeDraftId
            const badge = getAccountBadgeStyle(d.account_name || 'Mail', d.account_sensitivity)
            const rcptDisplay =
              d.to.length > 0
                ? d.to.map((a) => a.name || a.address).join(', ')
                : '(未填收件人)'
            const snippet = d.text_body.replace(/\s+/g, ' ').trim().slice(0, 120)

            return (
              <div
                key={d.id}
                onClick={() => onOpenDraft(d)}
                className={`group px-3.5 py-3 transition-colors cursor-pointer ${
                  selected
                    ? 'bg-ds-brand-soft border-l-2 border-l-ds-brand'
                    : 'bg-ds-surface hover:bg-ds-subtle/60 border-l-2 border-l-transparent'
                }`}
              >
                <div className="flex items-start justify-between gap-2">
                  <div className="flex items-center gap-1.5 min-w-0 flex-wrap">
                    <span
                      className={`inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium rounded-[var(--ds-radius-xs)] border shrink-0 ${badge.bg} ${badge.text} ${badge.border}`}
                    >
                      {d.account_name || '未知账号'}
                    </span>
                    <span className="inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium bg-ds-warning-soft text-ds-warning border border-ds-warning/25 rounded-[var(--ds-radius-xs)] shrink-0">
                      {modeLabel(d.mode)}
                    </span>
                    {formatCreatedByLabel(d.created_by) && (
                      <span
                        className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] font-medium bg-ds-ai-soft text-ds-ai border border-ds-ai/25 rounded-[var(--ds-radius-xs)] shrink-0"
                        title={`来源：${d.created_by}`}
                      >
                        <Bot className="w-2.5 h-2.5" />
                        {formatCreatedByLabel(d.created_by)}
                      </span>
                    )}
                    {d.mcp_approval_active && (
                      <span
                        className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] font-medium bg-ds-success-soft text-ds-success border border-ds-success/25 rounded-[var(--ds-radius-xs)] shrink-0"
                        title="已签发一次性 MCP 发送审批令牌"
                      >
                        <KeyRound className="w-2.5 h-2.5" />
                        已批 MCP 发送
                      </span>
                    )}
                    <span className="text-xs text-ds-ink-secondary truncate" title={rcptDisplay}>
                      至: {rcptDisplay}
                    </span>
                  </div>
                  <div className="flex items-center gap-1 shrink-0">
                    <span className="text-[11px] text-ds-ink-tertiary tabular-nums">
                      {formatRelativeDate(d.updated_at)}
                    </span>
                    <button
                      type="button"
                      onClick={(e) => {
                        e.stopPropagation()
                        void onDeleteDraft(d)
                      }}
                      title="删除草稿"
                      className="p-1 text-ds-ink-tertiary hover:text-ds-danger hover:bg-ds-danger-soft rounded-[var(--ds-radius-xs)] opacity-70 group-hover:opacity-100 cursor-pointer"
                    >
                      <Trash2 className="w-3.5 h-3.5" />
                    </button>
                  </div>
                </div>

                <div className="mt-1 text-sm font-medium text-ds-ink truncate">
                  {d.subject || '(无主题)'}
                </div>

                {snippet && <p className="mt-0.5 text-xs text-ds-ink-secondary line-clamp-1">{snippet}</p>}

                <div className="mt-1.5 flex items-center flex-wrap gap-1.5 text-[10px] text-ds-ink-secondary">
                  {d.from_address && (
                    <span className="font-mono bg-ds-subtle px-1.5 py-0.5 rounded-[var(--ds-radius-xs)] truncate max-w-[200px]">
                      发件: {d.from_address}
                    </span>
                  )}
                  {d.attachments.length > 0 && (
                    <span className="inline-flex items-center gap-0.5 px-1.5 py-0.5 bg-ds-subtle text-ds-ink-secondary rounded-[var(--ds-radius-xs)] tabular-nums">
                      <Paperclip className="w-2.5 h-2.5" />
                      {d.attachments.length}
                    </span>
                  )}
                </div>
              </div>
            )
          })
        )}
      </div>
    </section>
  )
}
