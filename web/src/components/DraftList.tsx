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
    <section className="h-full flex flex-col bg-white border-r border-[#E4E7EC]">
      <div className="px-3.5 py-2.5 border-b border-[#E4E7EC] flex items-center justify-between gap-2 bg-white shrink-0">
        <div className="flex items-baseline gap-2 min-w-0">
          <h2 className="text-sm font-semibold text-[#101828] truncate">草稿箱</h2>
          <span className="text-xs text-[#667085] tabular-nums shrink-0">{drafts.length} 封</span>
        </div>
        <button
          type="button"
          onClick={onComposeNew}
          className="inline-flex items-center gap-1 px-2.5 py-1 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-md cursor-pointer"
        >
          <PenSquare className="w-3.5 h-3.5" />
          写邮件
        </button>
      </div>

      <div className="flex-1 overflow-y-auto divide-y divide-[#F2F4F7]">
        {loading && drafts.length === 0 ? (
          <div className="p-8 text-center text-xs text-[#667085]">正在加载草稿箱...</div>
        ) : drafts.length === 0 ? (
          <div className="p-10 text-center">
            <div className="w-10 h-10 mx-auto mb-2.5 rounded-xl bg-[#F7F8FA] border border-[#E4E7EC] flex items-center justify-center text-[#667085]">
              <FileEdit className="w-5 h-5" />
            </div>
            <p className="text-sm font-medium text-[#344054]">草稿箱为空</p>
            <p className="text-xs text-[#667085] mt-1">撰写邮件时会自动保存草稿，发送成功后将自动清理。</p>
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
                    ? 'bg-blue-50/75 border-l-2 border-l-[#1D4ED8]'
                    : 'bg-white hover:bg-slate-50 border-l-2 border-l-transparent'
                }`}
              >
                <div className="flex items-start justify-between gap-2">
                  <div className="flex items-center gap-1.5 min-w-0 flex-wrap">
                    <span
                      className={`inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium rounded border shrink-0 ${badge.bg} ${badge.text} ${badge.border}`}
                    >
                      {d.account_name || '未知账号'}
                    </span>
                    <span className="inline-flex items-center px-1.5 py-0.5 text-[10px] font-medium bg-amber-50 text-amber-800 border border-amber-200 rounded shrink-0">
                      {modeLabel(d.mode)}
                    </span>
                    {formatCreatedByLabel(d.created_by) && (
                      <span
                        className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] font-medium bg-violet-50 text-violet-800 border border-violet-200 rounded shrink-0"
                        title={`来源：${d.created_by}`}
                      >
                        <Bot className="w-2.5 h-2.5" />
                        {formatCreatedByLabel(d.created_by)}
                      </span>
                    )}
                    {d.mcp_approval_active && (
                      <span
                        className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] font-medium bg-emerald-50 text-emerald-700 border border-emerald-200 rounded shrink-0"
                        title="已签发一次性 MCP 发送审批令牌"
                      >
                        <KeyRound className="w-2.5 h-2.5" />
                        已批 MCP 发送
                      </span>
                    )}
                    <span className="text-xs text-[#344054] truncate" title={rcptDisplay}>
                      至: {rcptDisplay}
                    </span>
                  </div>
                  <div className="flex items-center gap-1 shrink-0">
                    <span className="text-[11px] text-[#667085] tabular-nums">
                      {formatRelativeDate(d.updated_at)}
                    </span>
                    <button
                      type="button"
                      onClick={(e) => {
                        e.stopPropagation()
                        void onDeleteDraft(d)
                      }}
                      title="删除草稿"
                      className="p-1 text-[#98A2B3] hover:text-[#B91C1C] hover:bg-red-50 rounded opacity-70 group-hover:opacity-100 cursor-pointer"
                    >
                      <Trash2 className="w-3.5 h-3.5" />
                    </button>
                  </div>
                </div>

                <div className="mt-1 text-sm font-medium text-[#101828] truncate">
                  {d.subject || '(无主题)'}
                </div>

                {snippet && <p className="mt-0.5 text-xs text-[#667085] line-clamp-1">{snippet}</p>}

                <div className="mt-1.5 flex items-center flex-wrap gap-1.5 text-[10px] text-[#667085]">
                  {d.from_address && (
                    <span className="font-mono bg-slate-100 px-1.5 py-0.5 rounded truncate max-w-[200px]">
                      发件: {d.from_address}
                    </span>
                  )}
                  {d.attachments.length > 0 && (
                    <span className="inline-flex items-center gap-0.5 px-1.5 py-0.5 bg-slate-100 text-[#475467] rounded">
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
