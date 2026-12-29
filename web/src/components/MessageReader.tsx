import { useEffect, useMemo, useState, type FormEvent } from 'react'
import {
  AlertTriangle,
  ArrowLeft,
  Bookmark,
  BookmarkPlus,
  ChevronDown,
  CloudOff,
  Download,
  Eye,
  FileCode,
  FolderInput,
  Forward,
  HardDrive,
  Image as ImageIcon,
  Loader2,
  MailCheck,
  MailOpen,
  Paperclip,
  Reply,
  ReplyAll,
  RotateCw,
  Star,
  X,
} from '../icons'
import { api } from '../api'
import type { AttachmentMeta, MessageDetail, NavFolder } from '../types'
import {
  buildAllowedInlineImageSrcs,
  buildSandboxedEmailDoc,
  extractAllowedInlineAttachmentSrcs,
  formatBytes,
  formatFullDateTime,
  formatRelativeDate,
  getAccountBadgeStyle,
  getMessageRemoteActionState,
  isPreviewableImage,
  MAX_INLINE_IMAGE_BYTES,
  remoteRemoveModeLabel,
  stateBadgeInfo,
} from '../utils'

interface MessageReaderProps {
  message: MessageDetail | null
  loading: boolean
  removing?: boolean
  folders: NavFolder[]
  onBackMobile?: () => void
  onReply: (msg: MessageDetail) => void
  onReplyAll: (msg: MessageDetail) => void
  onForward: (msg: MessageDetail) => void
  onCopyToFolder: (msgId: string, folderPath: string) => Promise<void>
  onRemoveFromFolder: (msgId: string, folderId: string, folderPath: string) => Promise<void>
  onRemoveRemote: (msgId: string, copyToFolder?: string) => Promise<void>
  onToggleFlags: (msgId: string, flags: { is_read?: boolean; is_starred?: boolean }) => Promise<void>
  onSelectThreadMessage: (msgId: string) => void
}

export function MessageReader({
  message,
  loading,
  removing = false,
  folders,
  onBackMobile,
  onReply,
  onReplyAll,
  onForward,
  onCopyToFolder,
  onRemoveFromFolder,
  onRemoveRemote,
  onToggleFlags,
  onSelectThreadMessage,
}: MessageReaderProps) {
  const [allowRemoteImages, setAllowRemoteImages] = useState(false)
  const [viewMode, setViewMode] = useState<'html' | 'text'>('html')
  const [showMetaDetails, setShowMetaDetails] = useState(false)
  const [inlineImageMap, setInlineImageMap] = useState<Record<string, string>>({})
  const [folderPickerOpen, setFolderPickerOpen] = useState(false)
  const [customFolder, setCustomFolder] = useState('')
  const [collectRemovePickerOpen, setCollectRemovePickerOpen] = useState(false)
  const [customCollectRemoveFolder, setCustomCollectRemoveFolder] = useState('')
  const [previewAttachment, setPreviewAttachment] = useState<AttachmentMeta | null>(null)

  const messageId = message?.id ?? null
  const sanitizedHtml = message?.sanitized_html ?? ''
  const hasHtml = Boolean(sanitizedHtml)
  const messageAttachments = message?.attachments

  const allowedInlineSrcs = useMemo(
    () => buildAllowedInlineImageSrcs(messageId ?? '', messageAttachments),
    [messageId, messageAttachments],
  )

  // Reset per-message privacy & view toggles whenever switching message.
  useEffect(() => {
    setAllowRemoteImages(false)
    setShowMetaDetails(false)
    setFolderPickerOpen(false)
    setCollectRemovePickerOpen(false)
    setPreviewAttachment(null)
    if (messageId) {
      setViewMode(hasHtml ? 'html' : 'text')
    }
  }, [messageId, hasHtml])

  // Load ONLY allowlisted inline cid: attachment URLs belonging to the current message as data: URIs
  // so <iframe sandbox=""> can display them safely without ever needing allow-same-origin.
  useEffect(() => {
    const srcs = extractAllowedInlineAttachmentSrcs(sanitizedHtml, allowedInlineSrcs)
    if (srcs.length === 0) {
      setInlineImageMap({})
      return
    }
    let cancelled = false
    const controller = new AbortController()

    void (async () => {
      const nextMap: Record<string, string> = {}
      await Promise.all(
        srcs.map(async (src) => {
          try {
            const res = await fetch(src, { credentials: 'same-origin', signal: controller.signal })
            if (!res.ok) return
            const blob = await res.blob()
            if (blob.size === 0 || blob.size > MAX_INLINE_IMAGE_BYTES) return
            if (!isPreviewableImage(blob.type)) return
            const dataUrl = await new Promise<string>((resolve, reject) => {
              const reader = new FileReader()
              reader.onload = () => resolve(typeof reader.result === 'string' ? reader.result : '')
              reader.onerror = () => reject(new Error('read failed'))
              reader.readAsDataURL(blob)
            })
            if (dataUrl) {
              nextMap[src] = dataUrl
            }
          } catch {
            // Best-effort inline image preview; keep sandbox clean on fetch error or abort.
          }
        }),
      )
      if (!cancelled) {
        setInlineImageMap(nextMap)
      }
    })()

    return () => {
      cancelled = true
      controller.abort()
    }
  }, [messageId, sanitizedHtml, allowedInlineSrcs])

  const collectRemoveFolders = useMemo(() => {
    const collectExisting = folders.find((fl) => fl.path === 'Collect')
    const others = folders.filter((fl) => fl.path !== 'Collect')
    const collectItem: NavFolder = collectExisting ?? {
      id: '__collect__',
      path: 'Collect',
      name: 'Collect',
      parent_path: '',
      kind: 'collection',
      count: 0,
    }
    return [collectItem, ...others]
  }, [folders])

  const sandboxDoc = useMemo(() => {
    if (!sanitizedHtml) {
      return { srcDoc: '', blockedRemoteImages: 0 }
    }
    return buildSandboxedEmailDoc(sanitizedHtml, allowRemoteImages, inlineImageMap, allowedInlineSrcs)
  }, [sanitizedHtml, allowRemoteImages, inlineImageMap, allowedInlineSrcs])

  const submitCustomFolder = async (e: FormEvent) => {
    e.preventDefault()
    if (!message || !customFolder.trim()) return
    await onCopyToFolder(message.id, customFolder.trim())
    setCustomFolder('')
    setFolderPickerOpen(false)
  }

  const submitCustomCollectRemoveFolder = async (e: FormEvent) => {
    e.preventDefault()
    if (!message || !customCollectRemoveFolder.trim()) return
    await onRemoveRemote(message.id, customCollectRemoveFolder.trim())
    setCustomCollectRemoveFolder('')
    setCollectRemovePickerOpen(false)
  }

  if (loading && !message) {
    return (
      <div className="h-full flex items-center justify-center bg-ds-canvas text-sm text-ds-ink-secondary">
        正在加载邮件正文...
      </div>
    )
  }

  if (!message) {
    return (
      <div className="h-full flex flex-col items-center justify-center bg-ds-canvas px-6 text-center">
        <div className="w-12 h-12 rounded-[var(--ds-radius-lg)] bg-ds-surface border border-ds-border flex items-center justify-center text-ds-ink-secondary mb-3">
          <MailOpen className="w-6 h-6" />
        </div>
        <p className="text-sm font-medium text-ds-ink">选择一封邮件开始阅读与处理</p>
        <p className="text-xs text-ds-ink-secondary mt-1.5 max-w-sm leading-relaxed">
          快捷键：<kbd className="px-1.5 py-0.5 bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] font-mono">r</kbd> 回复 ·{' '}
          <kbd className="px-1.5 py-0.5 bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] font-mono">a</kbd> 全部回复 ·{' '}
          <kbd className="px-1.5 py-0.5 bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] font-mono">f</kbd> 转发 ·{' '}
          <kbd className="px-1.5 py-0.5 bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] font-mono">e</kbd> 移出线上 ·{' '}
          <kbd className="px-1.5 py-0.5 bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] font-mono">c</kbd> 加入 Collect ·{' '}
          <kbd className="px-1.5 py-0.5 bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] font-mono">/</kbd> 搜索
        </p>
      </div>
    )
  }

  const badge = getAccountBadgeStyle(message.account_name || 'Mail', message.account_sensitivity)
  const stateInfo = stateBadgeInfo(message.state, { isSent: message.is_sent })
  const actionState = getMessageRemoteActionState(message, removing)
  const showFailureBanner =
    !message.is_sent && (message.state === 'REMOTE_REMOVE_FAILED' || Boolean(message.remote_remove_error))

  return (
    <article className="h-full flex flex-col bg-ds-canvas min-w-0">
      {/* Top Action Toolbar */}
      <div className="px-4 py-2.5 border-b border-ds-border flex items-center justify-between gap-2 flex-wrap bg-ds-surface shrink-0">
        <div className="flex items-center gap-1.5 flex-wrap">
          {onBackMobile && (
            <button
              type="button"
              onClick={onBackMobile}
              className="lg:hidden inline-flex items-center gap-1 px-2 py-1.5 text-xs font-medium text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              <ArrowLeft className="w-4 h-4" />
              返回列表
            </button>
          )}

          <button
            type="button"
            onClick={() => onReply(message)}
            title="回复发件人（快捷键 r，自动匹配原收件别名）"
            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
          >
            <Reply className="w-3.5 h-3.5 text-ds-brand" />
            回复
          </button>

          <button
            type="button"
            onClick={() => onReplyAll(message)}
            title="全部回复（快捷键 a，自动排除自身地址）"
            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
          >
            <ReplyAll className="w-3.5 h-3.5" />
            全部回复
          </button>

          <button
            type="button"
            onClick={() => onForward(message)}
            title="转发邮件（快捷键 f，可选携带原附件）"
            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
          >
            <Forward className="w-3.5 h-3.5" />
            转发
          </button>

          <span className="hidden sm:inline-block h-4 w-px bg-ds-border mx-0.5" />

          <button
            type="button"
            onClick={() => onCopyToFolder(message.id, 'Collect')}
            title="复制到 Collect 文件夹（保留线上状态与本地归档原件，快捷键 c）"
            className="inline-flex items-center gap-1.5 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
          >
            <Bookmark className="w-3.5 h-3.5 text-ds-collect" />
            复制到 Collect
          </button>

          <div className="relative">
            <button
              type="button"
              onClick={() => {
                setCollectRemovePickerOpen(false)
                setFolderPickerOpen((v) => !v)
              }}
              title="复制到指定文件夹（保留线上状态与本地归档原件）"
              className="inline-flex items-center gap-1.5 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
            >
              <FolderInput className="w-3.5 h-3.5" />
              复制到
            </button>

            {folderPickerOpen && (
              <div className="absolute left-0 mt-1.5 w-64 bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-lg)] shadow-lg p-2.5 z-30">
                <div className="text-[11px] font-semibold text-ds-ink-secondary px-1 pb-1.5">
                  复制到文件夹（保留线上与本地原件）
                </div>
                <div className="max-h-44 overflow-y-auto space-y-0.5 mb-2">
                  {folders.map((fl) => (
                    <button
                      key={fl.id}
                      type="button"
                      onClick={async () => {
                        await onCopyToFolder(message.id, fl.path)
                        setFolderPickerOpen(false)
                      }}
                      className="w-full text-left px-2 py-1.5 text-xs text-ds-ink hover:bg-ds-brand-soft hover:text-ds-brand rounded-[var(--ds-radius-xs)] truncate cursor-pointer"
                    >
                      {fl.path}
                    </button>
                  ))}
                </div>
                <form onSubmit={submitCustomFolder} className="flex gap-1 pt-2 border-t border-ds-border">
                  <input
                    type="text"
                    value={customFolder}
                    onChange={(e) => setCustomFolder(e.target.value)}
                    placeholder="新建文件夹路径..."
                    className="flex-1 min-w-0 px-2 py-1 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-xs)] focus:outline-none focus:border-ds-border-focus"
                  />
                  <button
                    type="submit"
                    className="px-2 py-1 text-xs font-medium bg-ds-brand-fill text-ds-on-fill rounded-[var(--ds-radius-xs)] hover:bg-ds-brand-hover cursor-pointer"
                  >
                    复制
                  </button>
                </form>
              </div>
            )}
          </div>

          {actionState.showRemoveButton && (
            <button
              type="button"
              disabled={actionState.removeButtonDisabled}
              onClick={() => {
                if (actionState.canRemove) {
                  void onRemoveRemote(message.id)
                }
              }}
              title={actionState.removeButtonTitle}
              className={`inline-flex items-center gap-1.5 px-2.5 py-1.5 text-xs font-medium rounded-[var(--ds-radius-sm)] transition-colors ${
                actionState.isInProgress
                  ? 'text-ds-warning bg-ds-warning-soft border border-ds-warning/30 cursor-not-allowed'
                  : actionState.isRetry
                    ? 'text-ds-on-fill bg-ds-danger-fill hover:opacity-90 cursor-pointer'
                    : 'text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover cursor-pointer'
              }`}
            >
              {actionState.isInProgress ? (
                <Loader2 className="w-3.5 h-3.5 animate-spin" />
              ) : actionState.isRetry ? (
                <RotateCw className="w-3.5 h-3.5" />
              ) : (
                <CloudOff className="w-3.5 h-3.5" />
              )}
              {actionState.removeButtonLabel}
            </button>
          )}

          {actionState.canCollectAndRemove && (
            <div className="relative inline-flex">
              <button
                type="button"
                onClick={() => void onRemoveRemote(message.id, 'Collect')}
                title={actionState.collectAndRemoveTitle}
                className="inline-flex items-center gap-1.5 px-2.5 py-1.5 text-xs font-medium text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-ds-brand/30 rounded-l-[var(--ds-radius-sm)] transition-colors cursor-pointer"
              >
                <BookmarkPlus className="w-3.5 h-3.5" />
                {actionState.collectAndRemoveLabel}
              </button>
              <button
                type="button"
                onClick={() => {
                  setFolderPickerOpen(false)
                  setCollectRemovePickerOpen((v) => !v)
                }}
                title="选择指定处理文件夹并同时移出线上"
                aria-label="选择处理夹并移出线上"
                className="inline-flex items-center px-1.5 py-1.5 text-xs font-medium text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-l-0 border-ds-brand/30 rounded-r-[var(--ds-radius-sm)] transition-colors cursor-pointer"
              >
                <ChevronDown className="w-3.5 h-3.5" />
              </button>

              {collectRemovePickerOpen && (
                <div className="absolute left-0 top-full mt-1.5 w-64 bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-lg)] shadow-lg p-2.5 z-30">
                  <div className="text-[11px] font-semibold text-ds-ink-secondary px-1 pb-1.5">
                    复制到处理夹并移出线上
                  </div>
                  <div className="max-h-44 overflow-y-auto space-y-0.5 mb-2">
                    {collectRemoveFolders.map((fl) => (
                      <button
                        key={fl.id}
                        type="button"
                        onClick={async () => {
                          setCollectRemovePickerOpen(false)
                          await onRemoveRemote(message.id, fl.path)
                        }}
                        className="w-full text-left px-2 py-1.5 text-xs text-ds-ink hover:bg-ds-brand-soft hover:text-ds-brand rounded-[var(--ds-radius-xs)] truncate cursor-pointer flex items-center justify-between gap-2"
                      >
                        <span className="truncate">{fl.path}</span>
                        {fl.path === 'Collect' && (
                          <span className="text-[10px] text-ds-brand bg-ds-brand-soft px-1.5 py-0.5 rounded-[var(--ds-radius-xs)] shrink-0">
                            默认
                          </span>
                        )}
                      </button>
                    ))}
                  </div>
                  <form
                    onSubmit={submitCustomCollectRemoveFolder}
                    className="flex gap-1 pt-2 border-t border-ds-border"
                  >
                    <input
                      type="text"
                      value={customCollectRemoveFolder}
                      onChange={(e) => setCustomCollectRemoveFolder(e.target.value)}
                      placeholder="新建夹并移出..."
                      className="flex-1 min-w-0 px-2 py-1 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-xs)] focus:outline-none focus:border-ds-border-focus"
                    />
                    <button
                      type="submit"
                      className="px-2 py-1 text-xs font-medium bg-ds-brand-fill text-ds-on-fill rounded-[var(--ds-radius-xs)] hover:bg-ds-brand-hover cursor-pointer shrink-0"
                    >
                      收藏移出
                    </button>
                  </form>
                </div>
              )}
            </div>
          )}

          {actionState.mode === 'local_only' && (
            <span
              title={stateInfo.description}
              className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-ink-secondary bg-ds-subtle border border-ds-border rounded-[var(--ds-radius-sm)]"
            >
              <HardDrive className="w-3.5 h-3.5" />
              {stateInfo.label}
            </span>
          )}
        </div>

        <div className="flex items-center gap-1">
          <button
            type="button"
            onClick={() => onToggleFlags(message.id, { is_read: !message.is_read })}
            title={message.is_read ? '标记为未读' : '标记为已读'}
            className="p-1.5 text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            {message.is_read ? <MailOpen className="w-4 h-4" /> : <MailCheck className="w-4 h-4 text-ds-brand" />}
          </button>

          <button
            type="button"
            onClick={() => onToggleFlags(message.id, { is_starred: !message.is_starred })}
            title={message.is_starred ? '取消星标' : '加星标'}
            className="p-1.5 text-ds-ink-secondary hover:text-ds-star-icon hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            <Star className={`w-4 h-4 ${message.is_starred ? 'fill-ds-star-icon text-ds-star-icon' : ''}`} />
          </button>

          <a
            href={api.rawUrl(message.id)}
            download
            title="下载不可变 .eml 原件"
            className="inline-flex items-center gap-1 px-2 py-1.5 text-xs font-medium text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle rounded-[var(--ds-radius-sm)]"
          >
            <FileCode className="w-3.5 h-3.5" />
            .eml 原件
          </a>
        </div>
      </div>

      {/* Scrollable Header + Body + Attachments + Thread */}
      <div className="flex-1 flex flex-col overflow-y-auto bg-ds-canvas">
        {/* Email Header */}
        <div className="px-6 py-4 bg-ds-surface border-b border-ds-border shrink-0">
          <div className="flex items-center flex-wrap gap-2 mb-2">
            <span
              className={`inline-flex items-center px-2 py-0.5 text-xs font-medium rounded-[var(--ds-radius-xs)] border ${badge.bg} ${badge.text} ${badge.border}`}
            >
              {message.account_name}
              {message.account_sensitivity === 'work' ? ' · 工作邮箱' : ''}
            </span>
            <span
              title={stateInfo.description}
              className={`inline-flex items-center px-2 py-0.5 text-xs rounded-[var(--ds-radius-xs)] border ${stateInfo.className}`}
            >
              {stateInfo.label}
            </span>
          </div>

          <h1 className="text-lg font-semibold text-ds-ink leading-snug">
            {message.subject || '(无主题)'}
          </h1>

          <div className="mt-3 space-y-1 text-xs text-ds-ink-secondary">
            <div className="flex gap-2">
              <span className="text-ds-ink-tertiary w-12 shrink-0">发件人</span>
              <span className="text-ds-ink font-medium break-all">{message.from_text || '(未知)'}</span>
            </div>
            <div className="flex gap-2">
              <span className="text-ds-ink-tertiary w-12 shrink-0">收件人</span>
              <span className="break-all">{message.to_text || message.account_email}</span>
            </div>
            {message.cc && message.cc.length > 0 && (
              <div className="flex gap-2">
                <span className="text-ds-ink-tertiary w-12 shrink-0">抄送</span>
                <span className="break-all">
                  {message.cc.map((c) => (c.name ? `${c.name} <${c.address}>` : c.address)).join(', ')}
                </span>
              </div>
            )}
            <div className="flex items-center justify-between gap-2 flex-wrap pt-0.5">
              <div className="flex gap-2">
                <span className="text-ds-ink-tertiary w-12 shrink-0">时间</span>
                <span className="tabular-nums">{formatFullDateTime(message.date_utc)}</span>
              </div>
              <button
                type="button"
                onClick={() => setShowMetaDetails((v) => !v)}
                aria-expanded={showMetaDetails}
                className="inline-flex items-center gap-0.5 text-[11px] text-ds-ink-secondary hover:text-ds-brand cursor-pointer"
              >
                <span>{showMetaDetails ? '收起详情' : '详情 ▾'}</span>
              </button>
            </div>

            {showMetaDetails && (
              <div className="mt-2 pt-2 border-t border-ds-border text-[11px] text-ds-ink-secondary space-y-1">
                <div>状态说明：{stateInfo.description}</div>
                {!message.is_sent && message.remote_remove_mode && (
                  <div>移出方式：{remoteRemoveModeLabel(message.remote_remove_mode)}</div>
                )}
                {!message.is_sent && message.state === 'REMOTE_REMOVED' && message.remote_removed_at && (
                  <div className="tabular-nums">移出时间：{formatFullDateTime(message.remote_removed_at)}</div>
                )}
                {message.delivered_to && (
                  <div className="break-all">投递地址：{message.delivered_to}</div>
                )}
                {message.message_id_header && (
                  <div className="font-mono break-all">Message-ID：{message.message_id_header}</div>
                )}
                <div className="font-mono break-all">
                  本地原件：{message.archive_rel_path}（{formatBytes(message.raw_size)}）
                </div>
              </div>
            )}
          </div>

          {/* Assigned Folders */}
          {message.folders.length > 0 && (
            <div className="mt-3 flex items-center flex-wrap gap-1.5">
              <span className="text-[11px] text-ds-ink-secondary">所属文件夹：</span>
              {message.folders.map((fl) => (
                <span
                  key={fl.id}
                  className="inline-flex items-center gap-1 px-2 py-0.5 text-xs font-medium text-ds-collect bg-ds-collect-soft border border-ds-collect/25 rounded-[var(--ds-radius-xs)]"
                >
                  {fl.path}
                  <button
                    type="button"
                    onClick={() => onRemoveFromFolder(message.id, fl.id, fl.path)}
                    title={`仅从「${fl.path}」移除副本，保留本地归档原件`}
                    className="hover:text-ds-danger cursor-pointer"
                  >
                    <X className="w-3 h-3" />
                  </button>
                </span>
              ))}
            </div>
          )}

          {/* Warnings / Remote Remove Error */}
          {showFailureBanner && (
            <div className="mt-3 flex items-start justify-between gap-3 text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-md)] px-3 py-2.5">
              <div className="flex items-start gap-2 min-w-0">
                <AlertTriangle className="w-4 h-4 shrink-0 mt-0.5" />
                <div className="min-w-0">
                  <div className="font-medium">
                    移出线上失败（本地按月归档原件完好，可点击重试）
                  </div>
                  {message.remote_remove_error && (
                    <div className="mt-0.5 font-mono text-[11px] break-all">
                      {message.remote_remove_error}
                    </div>
                  )}
                </div>
              </div>
              {actionState.showRemoveButton && (
                <button
                  type="button"
                  disabled={actionState.removeButtonDisabled}
                  onClick={() => {
                    if (actionState.canRemove) {
                      void onRemoveRemote(message.id)
                    }
                  }}
                  className="inline-flex items-center gap-1 px-2.5 py-1 text-xs font-medium text-ds-on-fill bg-ds-danger-fill hover:opacity-90 disabled:opacity-60 rounded-[var(--ds-radius-sm)] shrink-0 cursor-pointer disabled:cursor-not-allowed"
                >
                  {actionState.isInProgress ? (
                    <Loader2 className="w-3.5 h-3.5 animate-spin" />
                  ) : (
                    <RotateCw className="w-3.5 h-3.5" />
                  )}
                  {actionState.isInProgress ? '移出线上中...' : '重试移出线上'}
                </button>
              )}
            </div>
          )}

          {message.parse_warning && (
            <div className="mt-2 text-[11px] text-ds-warning bg-ds-warning-soft border border-ds-warning/25 rounded-[var(--ds-radius-md)] px-3 py-1.5">
              解析提示：{message.parse_warning}（已保留完整 .eml 原件）
            </div>
          )}
        </div>

        {/* Remote Image Blocker + HTML/Text Switcher */}
        {(sandboxDoc.blockedRemoteImages > 0 || (message.sanitized_html && message.text_body)) && (
          <div className="px-6 py-2 bg-ds-subtle border-b border-ds-border flex items-center justify-between gap-2 flex-wrap shrink-0">
            <div className="flex items-center gap-2 text-xs text-ds-ink-secondary">
              {sandboxDoc.blockedRemoteImages > 0 && !allowRemoteImages && (
                <>
                  <ImageIcon className="w-3.5 h-3.5 text-ds-warning" />
                  <span>已默认拦截 {sandboxDoc.blockedRemoteImages} 张外链远程图片以防追踪。</span>
                  <button
                    type="button"
                    onClick={() => setAllowRemoteImages(true)}
                    className="px-2 py-0.5 font-medium text-ds-brand bg-ds-surface border border-ds-border-strong hover:bg-ds-brand-soft rounded-[var(--ds-radius-xs)] cursor-pointer"
                  >
                    加载远程图片
                  </button>
                </>
              )}
              {allowRemoteImages && message.sanitized_html && (
                <>
                  <ImageIcon className="w-3.5 h-3.5 text-ds-success" />
                  <span>已允许当前邮件在隔离沙箱内加载远程图片。</span>
                  <button
                    type="button"
                    onClick={() => setAllowRemoteImages(false)}
                    className="px-2 py-0.5 text-ds-ink-secondary bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-xs)] cursor-pointer"
                  >
                    重新拦截
                  </button>
                </>
              )}
            </div>

            {message.sanitized_html && message.text_body && (
              <div className="inline-flex rounded-[var(--ds-radius-sm)] border border-ds-border-strong bg-ds-surface p-0.5 text-[11px]">
                <button
                  type="button"
                  onClick={() => setViewMode('html')}
                  className={`px-2 py-0.5 rounded-[var(--ds-radius-xs)] cursor-pointer ${
                    viewMode === 'html' ? 'bg-ds-brand-fill text-ds-on-fill font-medium' : 'text-ds-ink-secondary hover:text-ds-ink'
                  }`}
                >
                  排版视图
                </button>
                <button
                  type="button"
                  onClick={() => setViewMode('text')}
                  className={`px-2 py-0.5 rounded-[var(--ds-radius-xs)] cursor-pointer ${
                    viewMode === 'text' ? 'bg-ds-brand-fill text-ds-on-fill font-medium' : 'text-ds-ink-secondary hover:text-ds-ink'
                  }`}
                >
                  纯文本
                </button>
              </div>
            )}
          </div>
        )}

        {/* Email Body: Fixed Light Reading Paper for HTML (<iframe sandbox="">), Theme-Following Surface for Plain Text */}
        {viewMode === 'html' && message.sanitized_html ? (
          <div className="flex-1 min-h-[380px] p-4 sm:p-5 bg-ds-canvas flex flex-col">
            <div
              data-testid="html-reading-paper"
              className="ds-reading-paper flex-1 min-h-[360px] flex flex-col overflow-hidden"
            >
              <iframe
                title={`邮件正文 ${message.subject || message.id}`}
                sandbox=""
                srcDoc={sandboxDoc.srcDoc}
                className="w-full flex-1 min-h-[340px] border-0 bg-white"
              />
            </div>
          </div>
        ) : (
          <div
            data-testid="plaintext-reading-surface"
            className="flex-1 min-h-[360px] flex flex-col bg-ds-surface"
          >
            <pre className="p-6 text-sm text-ds-ink whitespace-pre-wrap break-words font-sans leading-relaxed max-w-3xl">
              {message.text_body || '(无文本正文)'}
            </pre>
          </div>
        )}

        {/* Attachments */}
        {message.attachments.length > 0 && (
          <div className="px-6 py-4 border-t border-ds-border bg-ds-subtle/60 shrink-0">
            <div className="flex items-center gap-1.5 text-xs font-semibold text-ds-ink mb-2.5 tabular-nums">
              <Paperclip className="w-3.5 h-3.5" />
              附件 ({message.attachments.length})
            </div>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
              {message.attachments.map((att) => (
                <div
                  key={att.id}
                  className="flex items-center justify-between gap-2 px-3 py-2 bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)]"
                >
                  <div className="min-w-0">
                    <div className="text-xs font-medium text-ds-ink truncate" title={att.filename}>
                      {att.filename || `part-${att.part_id}`}
                    </div>
                    <div className="text-[11px] text-ds-ink-secondary tabular-nums">
                      {att.content_type} · {formatBytes(att.size)}
                    </div>
                  </div>
                  <div className="flex items-center gap-1 shrink-0">
                    {isPreviewableImage(att.content_type) && (
                      <button
                        type="button"
                        onClick={() => setPreviewAttachment(att)}
                        className="inline-flex items-center gap-1 px-2 py-1 text-xs text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-subtle rounded-[var(--ds-radius-xs)] cursor-pointer"
                        title="预览图片"
                      >
                        <Eye className="w-3.5 h-3.5" />
                        预览
                      </button>
                    )}
                    <a
                      href={api.attachmentUrl(message.id, att.id, false)}
                      download={att.filename || undefined}
                      className="inline-flex items-center gap-1 px-2 py-1 text-xs font-medium text-ds-brand hover:bg-ds-brand-soft rounded-[var(--ds-radius-xs)]"
                    >
                      <Download className="w-3.5 h-3.5" />
                      下载
                    </a>
                  </div>
                </div>
              ))}
            </div>
          </div>
        )}

        {/* Thread Messages */}
        {message.thread.length > 1 && (
          <div className="px-6 py-4 border-t border-ds-border bg-ds-surface shrink-0">
            <div className="text-xs font-semibold text-ds-ink mb-2 tabular-nums">
              同一会话 ({message.thread.length})
            </div>
            <div className="space-y-1.5">
              {message.thread.map((tm) => (
                <button
                  key={tm.id}
                  type="button"
                  onClick={() => onSelectThreadMessage(tm.id)}
                  className={`w-full text-left px-3 py-2 rounded-[var(--ds-radius-sm)] border text-xs transition-colors cursor-pointer ${
                    tm.is_current
                      ? 'bg-ds-brand-soft border-ds-brand/30 text-ds-brand'
                      : 'bg-ds-surface border-ds-border hover:bg-ds-subtle text-ds-ink'
                  }`}
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="font-medium truncate">{tm.from_text || '(未知)'}</span>
                    <span className="text-[11px] text-ds-ink-tertiary tabular-nums shrink-0">
                      {formatRelativeDate(tm.date_utc)}
                    </span>
                  </div>
                  <div className="mt-0.5 text-ds-ink-secondary truncate">{tm.snippet || tm.subject}</div>
                </button>
              ))}
            </div>
          </div>
        )}
      </div>

      {/* Inline Image Attachment Preview Modal */}
      {previewAttachment && (
        <div
          className="fixed inset-0 bg-ds-scrim flex items-center justify-center p-4 z-50"
          onClick={() => setPreviewAttachment(null)}
        >
          <div
            className="bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] max-w-4xl max-h-[90vh] flex flex-col overflow-hidden shadow-xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-4 py-2.5 border-b border-ds-border flex items-center justify-between gap-4">
              <span className="text-sm font-medium text-ds-ink truncate">
                {previewAttachment.filename || '图片预览'}
              </span>
              <div className="flex items-center gap-2">
                <a
                  href={api.attachmentUrl(message.id, previewAttachment.id, false)}
                  download={previewAttachment.filename || undefined}
                  className="text-xs text-ds-brand hover:underline"
                >
                  下载原图
                </a>
                <button
                  type="button"
                  onClick={() => setPreviewAttachment(null)}
                  className="p-1 text-ds-ink-secondary hover:text-ds-ink cursor-pointer"
                >
                  <X className="w-4 h-4" />
                </button>
              </div>
            </div>
            <div className="p-4 overflow-auto bg-ds-canvas flex items-center justify-center">
              <img
                src={api.attachmentUrl(message.id, previewAttachment.id, true)}
                alt={previewAttachment.filename}
                className="max-w-full max-h-[75vh] object-contain rounded-[var(--ds-radius-sm)]"
              />
            </div>
          </div>
        </div>
      )}
    </article>
  )
}
