import { useCallback, useEffect, useMemo, useRef, useState, type ChangeEvent } from 'react'
import {
  AlertTriangle,
  Bot,
  Check,
  CheckCircle2,
  Copy,
  KeyRound,
  Loader2,
  Paperclip,
  Save,
  Send,
  Sparkles,
  Trash2,
  X,
} from '../icons'
import { api, ApiError } from '../api'
import { formatAddressList, parseAddressList } from '../addressList'
import { nextLastSavedVersion, shouldClearDirtyAfterSave } from '../draftSaveState'
import type {
  AccountDTO,
  AccountIdentityDTO,
  ComposeContextResponse,
  DraftApprovalResult,
  DraftAttachmentDTO,
  DraftDTO,
  EmailAddress,
  ForwardAttachmentInfo,
  SendResultResponse,
} from '../types'
import { formatBytes, formatFullDateTime } from '../utils'

const MAX_ATTACHMENT_BYTES = 25 * 1024 * 1024

interface ComposeModalProps {
  open: boolean
  accounts: AccountDTO[]
  initialDraft: DraftDTO | null
  initialContext: ComposeContextResponse | null
  defaultAccountId?: string
  onClose: () => void
  onDraftChanged: () => void
  onSent: (res: SendResultResponse) => void
  onNotify: (msg: string, isError?: boolean) => void
}

function generateIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `web-${crypto.randomUUID()}`
  }
  return `web-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`
}

function matchSourceLabel(source: string): string {
  switch (source) {
    case 'delivered_to':
      return 'Delivered-To'
    case 'x_original_to':
      return 'X-Original-To'
    case 'envelope_to':
      return 'Envelope-To'
    case 'to':
      return 'To'
    case 'cc':
      return 'Cc'
    default:
      return ''
  }
}

function defaultIdentityForAccount(acc: AccountDTO | undefined): {
  address: string
  displayName: string
  replyTo: string
  signature: string
} {
  if (!acc) return { address: '', displayName: '', replyTo: '', signature: '' }
  const def = acc.identities?.find((i) => i.is_default)
  if (def) {
    return {
      address: def.email,
      displayName: def.display_name,
      replyTo: def.reply_to,
      signature: def.signature,
    }
  }
  return {
    address: acc.email || acc.identities?.[0]?.email || '',
    displayName: acc.identities?.[0]?.display_name || '',
    replyTo: acc.identities?.[0]?.reply_to || '',
    signature: acc.identities?.[0]?.signature || '',
  }
}

export function ComposeModal({
  open,
  accounts,
  initialDraft,
  initialContext,
  defaultAccountId,
  onClose,
  onDraftChanged,
  onSent,
  onNotify,
}: ComposeModalProps) {
  const [draftId, setDraftId] = useState<string | null>(null)
  const [mode, setMode] = useState<'compose' | 'reply' | 'reply_all' | 'forward'>('compose')
  const [accountId, setAccountId] = useState('')
  const [fromAddress, setFromAddress] = useState('')
  const [fromName, setFromName] = useState('')
  const [replyTo, setReplyTo] = useState('')
  const [showSenderMeta, setShowSenderMeta] = useState(false)
  const [smartMatchSource, setSmartMatchSource] = useState('')

  const [toInput, setToInput] = useState('')
  const [ccInput, setCcInput] = useState('')
  const [bccInput, setBccInput] = useState('')
  const [initialToAddrs, setInitialToAddrs] = useState<EmailAddress[]>([])
  const [initialCcAddrs, setInitialCcAddrs] = useState<EmailAddress[]>([])
  const [initialBccAddrs, setInitialBccAddrs] = useState<EmailAddress[]>([])
  const [toEdited, setToEdited] = useState(false)
  const [ccEdited, setCcEdited] = useState(false)
  const [bccEdited, setBccEdited] = useState(false)
  const [showCcBcc, setShowCcBcc] = useState(false)

  const [subject, setSubject] = useState('')
  const [textBody, setTextBody] = useState('')
  const htmlBody = initialDraft?.html_body || ''
  const [replyToMessageId, setReplyToMessageId] = useState('')
  const [inReplyTo, setInReplyTo] = useState('')
  const [references, setReferences] = useState<string[]>([])
  const [forwardSourceMessageId, setForwardSourceMessageId] = useState('')

  // Persisted draft attachments (once draft exists) + pending forward attachments (before draft saved).
  const [draftAttachments, setDraftAttachments] = useState<DraftAttachmentDTO[]>([])
  const [pendingForwardAtts, setPendingForwardAtts] = useState<ForwardAttachmentInfo[]>([])

  const [dirty, setDirty] = useState(false)
  const [saving, setSaving] = useState(false)
  const [uploading, setUploading] = useState(false)
  const [sending, setSending] = useState(false)
  const [savedLabel, setSavedLabel] = useState('')
  const [errorMsg, setErrorMsg] = useState('')
  const [createdBy, setCreatedBy] = useState('web')
  const [approvingMCP, setApprovingMCP] = useState(false)
  const [mcpApproval, setMcpApproval] = useState<DraftApprovalResult | null>(null)
  const [copiedApprovalToken, setCopiedApprovalToken] = useState(false)

  const idempotencyKeyRef = useRef<string>(generateIdempotencyKey())
  const fileInputRef = useRef<HTMLInputElement>(null)
  const savingPromiseRef = useRef<Promise<{ id: string; contentDigest: string } | null> | null>(null)
  const draftIdRef = useRef<string | null>(null)
  const contentDigestRef = useRef<string>('')
  const sendingRef = useRef(false)
  const editVersionRef = useRef(0)
  const lastSavedVersionRef = useRef(0)

  // Initialize composer fields whenever opened or target draft/context changes.
  useEffect(() => {
    if (!open) return
    idempotencyKeyRef.current = generateIdempotencyKey()
    sendingRef.current = false
    editVersionRef.current = 0
    lastSavedVersionRef.current = 0
    setErrorMsg('')
    setSavedLabel('')
    setDirty(false)
    setSending(false)
    setSaving(false)
    setUploading(false)
    setApprovingMCP(false)
    setMcpApproval(null)
    setCopiedApprovalToken(false)

    if (initialDraft) {
      const initTo = initialDraft.to || []
      const initCc = initialDraft.cc || []
      const initBcc = initialDraft.bcc || []
      draftIdRef.current = initialDraft.id
      contentDigestRef.current = initialDraft.content_digest || ''
      setDraftId(initialDraft.id)
      setCreatedBy(initialDraft.created_by || 'web')
      const m = initialDraft.mode
      setMode(m === 'reply' || m === 'reply_all' || m === 'forward' ? m : 'compose')
      setAccountId(initialDraft.account_id)
      setFromAddress(initialDraft.from_address)
      setFromName(initialDraft.from_name)
      setReplyTo(initialDraft.reply_to)
      setShowSenderMeta(Boolean(initialDraft.from_name || initialDraft.reply_to))
      setSmartMatchSource('')
      setInitialToAddrs(initTo)
      setInitialCcAddrs(initCc)
      setInitialBccAddrs(initBcc)
      setToEdited(false)
      setCcEdited(false)
      setBccEdited(false)
      setToInput(formatAddressList(initTo))
      setCcInput(formatAddressList(initCc))
      setBccInput(formatAddressList(initBcc))
      setShowCcBcc(initCc.length > 0 || initBcc.length > 0)
      setSubject(initialDraft.subject)
      setTextBody(initialDraft.text_body)
      setReplyToMessageId(initialDraft.reply_to_message_id)
      setInReplyTo(initialDraft.in_reply_to)
      setReferences(initialDraft.references || [])
      setForwardSourceMessageId(initialDraft.forward_source_message_id)
      setDraftAttachments(initialDraft.attachments || [])
      setPendingForwardAtts([])
      return
    }

    if (initialContext) {
      const initTo = initialContext.to || []
      const initCc = initialContext.cc || []
      draftIdRef.current = null
      contentDigestRef.current = ''
      setDraftId(null)
      setCreatedBy('web')
      setMode(initialContext.mode)
      setAccountId(initialContext.account_id)
      setFromAddress(initialContext.suggested_from.address || initialContext.account_email)
      setFromName(initialContext.suggested_from.display_name || '')
      setReplyTo(initialContext.suggested_from.reply_to || '')
      setShowSenderMeta(Boolean(initialContext.suggested_from.reply_to))
      setSmartMatchSource(initialContext.suggested_from.match_source || '')
      setInitialToAddrs(initTo)
      setInitialCcAddrs(initCc)
      setInitialBccAddrs([])
      setToEdited(false)
      setCcEdited(false)
      setBccEdited(false)
      setToInput(formatAddressList(initTo))
      setCcInput(formatAddressList(initCc))
      setBccInput('')
      setShowCcBcc(initCc.length > 0)
      setSubject(initialContext.subject)
      setTextBody(initialContext.text_body)
      setReplyToMessageId(initialContext.reply_to_message_id)
      setInReplyTo(initialContext.in_reply_to)
      setReferences(initialContext.references || [])
      setForwardSourceMessageId(initialContext.forward_source_message_id)
      setDraftAttachments([])
      setPendingForwardAtts(initialContext.forward_attachments || [])
      return
    }

    // Fresh compose
    const preferred =
      accounts.find((a) => a.id === defaultAccountId) ||
      accounts.find((a) => a.has_credentials && a.sync_status !== 'disabled') ||
      accounts[0]
    const defIdn = defaultIdentityForAccount(preferred)
    draftIdRef.current = null
    contentDigestRef.current = ''
    setDraftId(null)
    setCreatedBy('web')
    setMode('compose')
    setAccountId(preferred?.id || '')
    setFromAddress(defIdn.address)
    setFromName(defIdn.displayName)
    setReplyTo(defIdn.replyTo)
    setShowSenderMeta(Boolean(defIdn.replyTo))
    setSmartMatchSource('')
    setInitialToAddrs([])
    setInitialCcAddrs([])
    setInitialBccAddrs([])
    setToEdited(false)
    setCcEdited(false)
    setBccEdited(false)
    setToInput('')
    setCcInput('')
    setBccInput('')
    setShowCcBcc(false)
    setSubject('')
    setTextBody(defIdn.signature ? `\n\n-- \n${defIdn.signature}` : '')
    setReplyToMessageId('')
    setInReplyTo('')
    setReferences([])
    setForwardSourceMessageId('')
    setDraftAttachments([])
    setPendingForwardAtts([])
  }, [open, initialDraft, initialContext, accounts, defaultAccountId])

  const selectedAccount = useMemo(
    () => accounts.find((a) => a.id === accountId),
    [accounts, accountId],
  )

  const presetIdentities = useMemo<AccountIdentityDTO[]>(() => {
    if (!selectedAccount) return []
    const list = [...(selectedAccount.identities || [])]
    if (
      selectedAccount.email &&
      !list.some((i) => i.email.toLowerCase() === selectedAccount.email.toLowerCase())
    ) {
      list.unshift({
        id: '__primary__',
        account_id: selectedAccount.id,
        email: selectedAccount.email,
        display_name: '',
        reply_to: '',
        signature: '',
        is_default: list.length === 0,
        created_at: '',
      })
    }
    return list
  }, [selectedAccount])

  // Live domain validation hint for custom From input.
  const customDomainError = useMemo(() => {
    if (!selectedAccount || !fromAddress.trim()) return ''
    const trimmed = fromAddress.trim()
    const isPreset =
      (selectedAccount.email && selectedAccount.email.toLowerCase() === trimmed.toLowerCase()) ||
      (selectedAccount.identities || []).some((i) => i.email.toLowerCase() === trimmed.toLowerCase())
    if (isPreset) return ''

    if (!selectedAccount.allow_custom_from) {
      return '该账号未开启自定义发信地址，请从预设发信身份中选择。'
    }
    const at = trimmed.lastIndexOf('@')
    if (at <= 0 || at === trimmed.length - 1) {
      return '请输入合法邮箱格式（例如 user@example.org）。'
    }
    const domain = trimmed.slice(at + 1).toLowerCase()
    const allowed = (selectedAccount.allowed_from_domains || []).map((d) => d.toLowerCase())
    if (allowed.length === 0) {
      return '该账号尚未配置允许的发信域名白名单，请先在设置中配置。'
    }
    if (!allowed.includes(domain)) {
      return `域名 @${domain} 不在允许列表（${allowed.join(', ')}）内。`
    }
    return ''
  }, [selectedAccount, fromAddress])

  // Preserve backend-provided structured recipient arrays untouched until the user explicitly edits a field.
  const resolvedTo = useMemo(
    () => (toEdited ? parseAddressList(toInput) : initialToAddrs),
    [toEdited, toInput, initialToAddrs],
  )
  const resolvedCc = useMemo(
    () => (ccEdited ? parseAddressList(ccInput) : initialCcAddrs),
    [ccEdited, ccInput, initialCcAddrs],
  )
  const resolvedBcc = useMemo(
    () => (bccEdited ? parseAddressList(bccInput) : initialBccAddrs),
    [bccEdited, bccInput, initialBccAddrs],
  )

  const buildDraftPayload = useCallback(() => {
    const payload: Record<string, unknown> = {
      account_id: accountId,
      from_address: fromAddress.trim(),
      from_name: fromName.trim(),
      reply_to: replyTo.trim(),
      mode,
      to: resolvedTo,
      cc: resolvedCc,
      bcc: resolvedBcc,
      subject,
      text_body: textBody,
      html_body: htmlBody,
      reply_to_message_id: replyToMessageId,
      in_reply_to: inReplyTo,
      references,
      forward_source_message_id: forwardSourceMessageId,
    }
    if (!draftId && forwardSourceMessageId && pendingForwardAtts.length > 0) {
      payload.forward_attachment_ids = pendingForwardAtts.map((a) => a.id)
    }
    return payload
  }, [
    accountId,
    fromAddress,
    fromName,
    replyTo,
    mode,
    resolvedTo,
    resolvedCc,
    resolvedBcc,
    subject,
    textBody,
    htmlBody,
    replyToMessageId,
    inReplyTo,
    references,
    forwardSourceMessageId,
    draftId,
    pendingForwardAtts,
  ])

  const persistDraft = useCallback(
    async (silent: boolean, allowDuringSend = false): Promise<{ id: string; contentDigest: string } | null> => {
      if (!accountId) return null
      if (sendingRef.current && !allowDuringSend) {
        return draftIdRef.current ? { id: draftIdRef.current, contentDigest: contentDigestRef.current } : null
      }
      if (savingPromiseRef.current) {
        return savingPromiseRef.current
      }
      const savingVersion = editVersionRef.current
      const payload = buildDraftPayload()
      const curDraftId = draftIdRef.current || draftId
      const run = (async (): Promise<{ id: string; contentDigest: string } | null> => {
        setSaving(true)
        try {
          let savedDraft: DraftDTO
          if (curDraftId) {
            const res = await api.updateDraft(curDraftId, payload, contentDigestRef.current)
            savedDraft = res.draft
          } else {
            const res = await api.createDraft(payload)
            savedDraft = res.draft
            setPendingForwardAtts([])
          }
          draftIdRef.current = savedDraft.id
          contentDigestRef.current = savedDraft.content_digest || ''
          setDraftId(savedDraft.id)
          setDraftAttachments(savedDraft.attachments)
          lastSavedVersionRef.current = nextLastSavedVersion(lastSavedVersionRef.current, savingVersion)
          if (shouldClearDirtyAfterSave(editVersionRef.current, savingVersion)) {
            setDirty(false)
            setSavedLabel(
              `草稿已保存 ${new Date().toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false })}`,
            )
          } else {
            // Newer edits happened while this request was in flight: preserve dirty=true so next auto-save runs.
            setDirty(true)
            setSavedLabel('')
          }
          onDraftChanged()
          return { id: savedDraft.id, contentDigest: savedDraft.content_digest || '' }
        } catch (err) {
          const msg = err instanceof ApiError ? err.message : '保存草稿失败'
          if (!silent) {
            setErrorMsg(msg)
            onNotify(msg, true)
          }
          return null
        } finally {
          setSaving(false)
          savingPromiseRef.current = null
        }
      })()
      savingPromiseRef.current = run
      return run
    },
    [accountId, buildDraftPayload, draftId, onDraftChanged, onNotify],
  )

  // Debounced auto-save draft every 2.5s when user has unsaved edits (re-arms when an in-flight save finishes while still dirty).
  useEffect(() => {
    if (!open || !dirty || saving || sending || uploading || !accountId) return
    const timer = window.setTimeout(() => {
      void persistDraft(true)
    }, 2500)
    return () => window.clearTimeout(timer)
  }, [open, dirty, saving, sending, uploading, accountId, persistDraft])

  const markDirty = () => {
    editVersionRef.current += 1
    setDirty(true)
    setSavedLabel('')
    setErrorMsg('')
    setMcpApproval(null)
    // Content changed -> fresh idempotency key for the next send attempt.
    idempotencyKeyRef.current = generateIdempotencyKey()
  }

  const handleAccountChange = (nextAccId: string) => {
    setAccountId(nextAccId)
    const nextAcc = accounts.find((a) => a.id === nextAccId)
    const def = defaultIdentityForAccount(nextAcc)
    setFromAddress(def.address)
    setFromName(def.displayName)
    setReplyTo(def.replyTo)
    setSmartMatchSource('')
    markDirty()
  }

  const handleSelectIdentity = (email: string) => {
    const found = presetIdentities.find((i) => i.email.toLowerCase() === email.toLowerCase())
    setFromAddress(email)
    if (found) {
      setFromName(found.display_name)
      setReplyTo(found.reply_to)
    }
    setSmartMatchSource('')
    markDirty()
  }

  const handleFilesSelected = async (e: ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(e.target.files || [])
    e.target.value = ''
    if (files.length === 0) return

    for (const f of files) {
      if (f.size > MAX_ATTACHMENT_BYTES) {
        const msg = `附件「${f.name}」超过 25 MB 单文件上限。`
        setErrorMsg(msg)
        onNotify(msg, true)
        return
      }
    }

    setUploading(true)
    setErrorMsg('')
    try {
      let activeId = draftIdRef.current || draftId
      if (!activeId) {
        const saved = await persistDraft(false)
        activeId = saved?.id || null
      }
      if (!activeId) return

      for (const file of files) {
        const res = await api.uploadDraftAttachment(activeId, file, contentDigestRef.current)
        setDraftAttachments((prev) => [...prev, res.attachment])
        contentDigestRef.current = res.content_digest
        setMcpApproval(null)
        onDraftChanged()
      }
    } catch (err) {
      const msg = err instanceof ApiError ? err.message : '上传附件失败'
      setErrorMsg(msg)
      onNotify(msg, true)
    } finally {
      setUploading(false)
    }
  }

  const handleRemoveDraftAttachment = async (att: DraftAttachmentDTO) => {
    if (!draftId || uploading) return
    setUploading(true)
    try {
      const res = await api.deleteDraftAttachment(draftId, att.id, contentDigestRef.current)
      setDraftAttachments((prev) => prev.filter((a) => a.id !== att.id))
      contentDigestRef.current = res.content_digest || ''
      setMcpApproval(null)
      onDraftChanged()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '移除附件失败', true)
    } finally {
      setUploading(false)
    }
  }

  const handleDiscard = async () => {
    if (draftId) {
      if (!window.confirm('确认删除当前草稿及其临时附件？')) return
      try {
        await api.deleteDraft(draftId)
        onDraftChanged()
        onNotify('已删除草稿')
      } catch (err) {
        onNotify(err instanceof ApiError ? err.message : '删除草稿失败', true)
        return
      }
    }
    onClose()
  }

  const handleSend = async () => {
    if (sending || uploading) return
    setErrorMsg('')

    if (!accountId) {
      setErrorMsg('请先选择发信账号。')
      return
    }
    if (customDomainError) {
      setErrorMsg(customDomainError)
      return
    }
    const toList = resolvedTo
    const ccList = resolvedCc
    const bccList = resolvedBcc
    if (toList.length === 0 && ccList.length === 0 && bccList.length === 0) {
      setErrorMsg('请至少填写一位收件人（To / Cc / Bcc）。')
      return
    }

    sendingRef.current = true
    setSending(true)
    try {
      if (savingPromiseRef.current) {
        await savingPromiseRef.current
      }
      // Persist every send as a draft so its delivery can be recovered after reopening.
      const saved = await persistDraft(false, true)
      if (!saved?.id || !saved.contentDigest) return
      if (editVersionRef.current !== lastSavedVersionRef.current) {
        throw new Error('草稿在保存期间已变更，请核对后再发送。')
      }
      const res = await api.sendDraft(saved.id, idempotencyKeyRef.current, saved.contentDigest)
      onSent(res)
      onClose()
    } catch (err) {
      const msg = err instanceof Error ? err.message : '发送邮件失败'
      setErrorMsg(msg)
      onNotify(msg, true)
    } finally {
      sendingRef.current = false
      setSending(false)
    }
  }

  const handleApproveMCPSend = async () => {
    if (uploading || sending || approvingMCP) return
    setErrorMsg('')
    setApprovingMCP(true)
    try {
      if (savingPromiseRef.current) {
        await savingPromiseRef.current
      }
      let targetId = draftIdRef.current || draftId
      let expectedDigest = contentDigestRef.current
      // P0-2: Always persist latest edits first and require save success with a fresh server content_digest.
      // Never fall back to an old draft ID or stale digest if saving fails or edits occurred mid-save.
      if (!targetId || dirty || !expectedDigest || editVersionRef.current !== lastSavedVersionRef.current) {
        const saved = await persistDraft(false)
        if (!saved || !saved.id || !saved.contentDigest) {
          throw new Error('草稿保存失败，已中止签发 MCP 审批令牌，请重试保存')
        }
        if (editVersionRef.current !== lastSavedVersionRef.current) {
          throw new Error('草稿内容在保存期间已变更，请重新审阅并保存后再签发审批令牌')
        }
        targetId = saved.id
        expectedDigest = saved.contentDigest
      }
      const approvedVersion = editVersionRef.current
      const res = await api.approveDraftMCPSend(targetId, expectedDigest, 15)
      if (editVersionRef.current !== approvedVersion || contentDigestRef.current !== expectedDigest) {
        throw new Error('草稿在审批期间已变更，请核对后重新签发令牌。')
      }
      setMcpApproval(res)
      setCopiedApprovalToken(false)
      onDraftChanged()
      onNotify('已签发一次性 MCP 发送审批令牌（15 分钟有效，修改草稿将自动作废）')
    } catch (err) {
      const msg = err instanceof ApiError ? err.message : err instanceof Error ? err.message : '签发审批令牌失败'
      setErrorMsg(msg)
      onNotify(msg, true)
    } finally {
      setApprovingMCP(false)
    }
  }

  const copyApprovalToken = async (tok: string) => {
    try {
      await navigator.clipboard.writeText(tok)
      setCopiedApprovalToken(true)
      onNotify('已复制一次性 MCP approval_token')
    } catch {
      onNotify('复制失败，请手动复制', true)
    }
  }

  if (!open) return null

  const isWorkAccount = selectedAccount?.sensitivity === 'work'
  const isMCPCreated = Boolean(createdBy && createdBy !== 'web')
  const titleText =
    mode === 'reply'
      ? '回复邮件'
      : mode === 'reply_all'
        ? '全部回复'
        : mode === 'forward'
          ? '转发邮件'
          : draftId
            ? '编辑草稿'
            : '撰写新邮件'
  const matchLabel = matchSourceLabel(smartMatchSource)

  return (
    <div
      className="fixed inset-0 bg-ds-scrim flex items-center justify-center p-2 sm:p-4 z-50"
      role="dialog"
      aria-modal="true"
      aria-label={titleText}
    >
      <div className="bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] w-full max-w-3xl max-h-[92vh] flex flex-col shadow-2xl overflow-hidden">
        {/* Modal Header */}
        <div className="px-4 py-3 bg-ds-subtle border-b border-ds-border flex items-center justify-between gap-3 shrink-0">
          <div className="flex items-center gap-2 min-w-0">
            <h2 className="text-sm font-semibold text-ds-ink truncate">{titleText}</h2>
            {saving && (
              <span className="text-[11px] text-ds-ink-secondary inline-flex items-center gap-1">
                <Loader2 className="w-3 h-3 animate-spin" />
                保存中...
              </span>
            )}
            {!saving && savedLabel && (
              <span className="text-[11px] text-ds-success inline-flex items-center gap-1 tabular-nums">
                <CheckCircle2 className="w-3 h-3" />
                {savedLabel}
              </span>
            )}
            {!saving && dirty && !savedLabel && (
              <span className="text-[11px] text-ds-warning">未保存修改</span>
            )}
          </div>
          <button
            type="button"
            onClick={onClose}
            className="p-1 text-ds-ink-secondary hover:text-ds-ink hover:bg-ds-surface rounded-[var(--ds-radius-sm)] cursor-pointer"
            title="关闭窗口"
          >
            <X className="w-4 h-4" />
          </button>
        </div>

        {/* Agent / MCP Origin Review Banner */}
        {isMCPCreated && (
          <div className="px-4 py-2 bg-ds-ai-soft border-b border-ds-ai/25 flex items-center gap-2 text-xs text-ds-ai shrink-0">
            <Bot className="w-4 h-4 shrink-0" />
            <span>
              此草稿由 AI 助理（<span className="font-mono font-medium">{createdBy}</span>
              ）创建 — 请核对发件地址、收件人与正文后手动发送{!isWorkAccount ? '，或点击「允许 AI 发送此草稿」' : ''}。
            </span>
          </div>
        )}

        {/* Work Account High-Visibility Warning Bar */}
        {isWorkAccount && (
          <div
            data-testid="compose-work-warning"
            className="px-4 py-2.5 bg-ds-danger-soft border-b border-ds-danger/30 flex items-center gap-2 text-xs font-medium text-ds-danger shrink-0"
          >
            <AlertTriangle className="w-4 h-4 shrink-0" />
            <span>
              正在使用工作邮箱（{selectedAccount.name}）外发，请仔细核对收件人与内容，避免敏感信息泄露。
              {isMCPCreated ? '（工作邮箱已锁定禁止 AI 直发，仅允许在此手动发送）' : ''}
            </span>
          </div>
        )}

        {/* Composer Form Body */}
        <div className="flex-1 overflow-y-auto px-4 py-3.5 space-y-3 bg-ds-elevated">
          {accounts.length === 0 ? (
            <div className="p-4 text-xs text-ds-warning bg-ds-warning-soft border border-ds-warning/25 rounded-[var(--ds-radius-md)]">
              尚未配置任何邮箱账号，请先在「设置」页面添加账号与凭据。
            </div>
          ) : (
            <>
              {/* Account + From Row */}
              <div className="grid grid-cols-1 sm:grid-cols-12 gap-2.5 items-start">
                <div className="sm:col-span-4">
                  <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">发信账号</label>
                  <select
                    value={accountId}
                    onChange={(e) => handleAccountChange(e.target.value)}
                    disabled={sending}
                    className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                  >
                    {accounts.map((a) => (
                      <option key={a.id} value={a.id}>
                        {a.name} ({a.email || '未填邮箱'}){a.sensitivity === 'work' ? ' [工作邮箱]' : ''}
                      </option>
                    ))}
                  </select>
                </div>

                <div className="sm:col-span-8">
                  <div className="flex items-center justify-between gap-2 mb-1">
                    <label className="text-[11px] font-medium text-ds-ink-secondary flex items-center gap-1.5">
                      <span>发件人 (From)</span>
                      {matchLabel && (
                        <span className="inline-flex items-center gap-0.5 px-1.5 py-0.5 text-[10px] font-medium bg-ds-brand-soft text-ds-brand border border-ds-brand/25 rounded-[var(--ds-radius-xs)]">
                          <Sparkles className="w-2.5 h-2.5" />
                          自动匹配 · {matchLabel}
                        </span>
                      )}
                    </label>
                    <button
                      type="button"
                      onClick={() => setShowSenderMeta((v) => !v)}
                      className="text-[11px] text-ds-brand hover:underline cursor-pointer"
                    >
                      {showSenderMeta ? '隐藏显示名/Reply-To' : '设置显示名/Reply-To'}
                    </button>
                  </div>

                  {selectedAccount?.allow_custom_from ? (
                    <div className="space-y-1.5">
                      <div className="flex gap-1.5">
                        <input
                          type="email"
                          value={fromAddress}
                          onChange={(e) => {
                            setFromAddress(e.target.value)
                            setSmartMatchSource('')
                            markDirty()
                          }}
                          disabled={sending}
                          placeholder={`输入任意别名，如 billing@${selectedAccount.allowed_from_domains[0] || 'example.org'}`}
                          className={`flex-1 min-w-0 px-2.5 py-1.5 text-xs font-mono text-ds-ink placeholder:text-ds-ink-tertiary border rounded-[var(--ds-radius-sm)] focus:outline-none ${
                            customDomainError
                              ? 'border-ds-danger bg-ds-danger-soft focus:border-ds-danger'
                              : 'bg-ds-surface border-ds-border-strong focus:border-ds-border-focus'
                          }`}
                        />
                        {presetIdentities.length > 0 && (
                          <select
                            aria-label="快速切换预设发信身份"
                            value={
                              presetIdentities.some(
                                (i) => i.email.toLowerCase() === fromAddress.trim().toLowerCase(),
                              )
                                ? fromAddress.trim()
                                : ''
                            }
                            onChange={(e) => {
                              if (e.target.value) handleSelectIdentity(e.target.value)
                            }}
                            disabled={sending}
                            className="w-36 shrink-0 px-2 py-1.5 text-xs bg-ds-subtle text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                          >
                            <option value="">预设身份...</option>
                            {presetIdentities.map((idn) => (
                              <option key={idn.id} value={idn.email}>
                                {idn.display_name ? `${idn.display_name} <${idn.email}>` : idn.email}
                              </option>
                            ))}
                          </select>
                        )}
                      </div>
                      <div className="flex items-center justify-between gap-2 text-[11px]">
                        {customDomainError ? (
                          <span className="text-ds-danger">{customDomainError}</span>
                        ) : (
                          <span className="text-ds-success">
                            支持自由编辑动态别名 · 允许域名：
                            <span className="font-mono font-medium">
                              {(selectedAccount.allowed_from_domains || []).join(', ') || '(未配置)'}
                            </span>
                          </span>
                        )}
                      </div>
                    </div>
                  ) : (
                    <select
                      value={fromAddress}
                      onChange={(e) => handleSelectIdentity(e.target.value)}
                      disabled={sending}
                      className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                    >
                      {presetIdentities.map((idn) => (
                        <option key={idn.id} value={idn.email}>
                          {idn.display_name ? `${idn.display_name} <${idn.email}>` : idn.email}
                          {idn.is_default ? '（默认）' : ''}
                        </option>
                      ))}
                    </select>
                  )}
                </div>
              </div>

              {/* Optional From Display Name & Reply-To */}
              {showSenderMeta && (
                <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5 p-2.5 bg-ds-subtle border border-ds-border rounded-[var(--ds-radius-md)]">
                  <div>
                    <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">发件人显示名</label>
                    <input
                      type="text"
                      value={fromName}
                      onChange={(e) => {
                        setFromName(e.target.value)
                        markDirty()
                      }}
                      disabled={sending}
                      placeholder="如 示例用户"
                      className="w-full px-2.5 py-1 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-xs)]"
                    />
                  </div>
                  <div>
                    <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">
                      回复地址 (Reply-To，可选)
                    </label>
                    <input
                      type="email"
                      value={replyTo}
                      onChange={(e) => {
                        setReplyTo(e.target.value)
                        markDirty()
                      }}
                      disabled={sending}
                      placeholder="留空则回复到发件人地址"
                      className="w-full px-2.5 py-1 text-xs font-mono bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-xs)]"
                    />
                  </div>
                </div>
              )}

              {/* To + Cc/Bcc Toggle */}
              <div>
                <div className="flex items-center justify-between mb-1">
                  <label className="text-[11px] font-medium text-ds-ink-secondary">
                    收件人 (To，多个地址用逗号分隔)
                  </label>
                  <button
                    type="button"
                    onClick={() => setShowCcBcc((v) => !v)}
                    className="text-[11px] text-ds-brand hover:underline cursor-pointer"
                  >
                    {showCcBcc ? '收起抄送/密送' : '添加抄送 (Cc) / 密送 (Bcc)'}
                  </button>
                </div>
                <input
                  type="text"
                  value={toInput}
                  onChange={(e) => {
                    setToEdited(true)
                    setToInput(e.target.value)
                    markDirty()
                  }}
                  disabled={sending}
                  placeholder="alice@example.com, 张三 <zhang@example.com>"
                  className="w-full px-3 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                />
              </div>

              {showCcBcc && (
                <div className="grid grid-cols-1 sm:grid-cols-2 gap-2.5">
                  <div>
                    <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">抄送 (Cc)</label>
                    <input
                      type="text"
                      value={ccInput}
                      onChange={(e) => {
                        setCcEdited(true)
                        setCcInput(e.target.value)
                        markDirty()
                      }}
                      disabled={sending}
                      placeholder="cc@example.com"
                      className="w-full px-3 py-1.5 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                    />
                  </div>
                  <div>
                    <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">
                      密送
                    </label>
                    <input
                      type="text"
                      value={bccInput}
                      onChange={(e) => {
                        setBccEdited(true)
                        setBccInput(e.target.value)
                        markDirty()
                      }}
                      disabled={sending}
                      placeholder="bcc@example.com"
                      className="w-full px-3 py-1.5 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                    />
                  </div>
                </div>
              )}

              {/* Subject */}
              <div>
                <label className="block text-[11px] font-medium text-ds-ink-secondary mb-1">主题</label>
                <input
                  type="text"
                  value={subject}
                  onChange={(e) => {
                    setSubject(e.target.value)
                    markDirty()
                  }}
                  disabled={sending}
                  placeholder="输入邮件主题"
                  className="w-full px-3 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                />
              </div>

              {/* Body */}
              <div>
                <textarea
                  rows={11}
                  value={textBody}
                  onChange={(e) => {
                    setTextBody(e.target.value)
                    markDirty()
                  }}
                  disabled={sending}
                  placeholder="输入邮件正文..."
                  className="w-full px-3 py-2 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus leading-relaxed resize-y"
                />
              </div>

              {htmlBody && (
                <div>
                  <div className="mb-1 text-[11px] font-medium text-ds-ink-secondary">HTML 正文源码（随邮件发送）</div>
                  <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all rounded-[var(--ds-radius-sm)] bg-ds-subtle text-ds-ink border border-ds-border-strong p-2.5 text-xs font-mono">
                    {htmlBody}
                  </pre>
                </div>
              )}

              {/* Attachments */}
              {(draftAttachments.length > 0 || pendingForwardAtts.length > 0) && (
                <div className="space-y-1.5">
                  <div className="text-[11px] font-medium text-ds-ink-secondary tabular-nums">
                    附件 ({draftAttachments.length + pendingForwardAtts.length})
                  </div>
                  <div className="flex flex-wrap gap-1.5">
                    {draftAttachments.map((att) => (
                      <span
                        key={att.id}
                        className="inline-flex items-center gap-1.5 px-2.5 py-1 text-xs bg-ds-subtle border border-ds-border rounded-[var(--ds-radius-sm)] text-ds-ink"
                      >
                        <Paperclip className="w-3 h-3 text-ds-ink-tertiary" />
                        <span className="max-w-[180px] truncate" title={att.filename}>
                          {att.filename}
                        </span>
                        <span className="text-[10px] text-ds-ink-secondary tabular-nums">{formatBytes(att.size)}</span>
                        {att.is_forwarded && (
                          <span className="px-1 py-0.5 text-[10px] bg-ds-brand-soft text-ds-brand rounded-[var(--ds-radius-xs)]">
                            转发原附件
                          </span>
                        )}
                        <button
                          type="button"
                          disabled={sending}
                          onClick={() => void handleRemoveDraftAttachment(att)}
                          title="移除附件"
                          className="text-ds-ink-tertiary hover:text-ds-danger cursor-pointer"
                        >
                          <X className="w-3 h-3" />
                        </button>
                      </span>
                    ))}

                    {pendingForwardAtts.map((att) => (
                      <span
                        key={att.id}
                        className="inline-flex items-center gap-1.5 px-2.5 py-1 text-xs bg-ds-brand-soft border border-ds-brand/25 rounded-[var(--ds-radius-sm)] text-ds-ink"
                      >
                        <Paperclip className="w-3 h-3 text-ds-brand" />
                        <span className="max-w-[180px] truncate" title={att.filename}>
                          {att.filename || `part-${att.part_id}`}
                        </span>
                        <span className="text-[10px] text-ds-ink-secondary tabular-nums">{formatBytes(att.size)}</span>
                        <span className="px-1 py-0.5 text-[10px] bg-ds-surface text-ds-brand rounded-[var(--ds-radius-xs)]">转发原附件</span>
                        <button
                          type="button"
                          disabled={sending}
                          onClick={() => {
                            setPendingForwardAtts((prev) => prev.filter((x) => x.id !== att.id))
                            markDirty()
                          }}
                          title="不携带此附件"
                          className="text-ds-ink-tertiary hover:text-ds-danger cursor-pointer"
                        >
                          <X className="w-3 h-3" />
                        </button>
                      </span>
                    ))}
                  </div>
                </div>
              )}

              {/* Account Status / Error Alerts */}
              {selectedAccount && (!selectedAccount.has_credentials || selectedAccount.sync_status === 'disabled') && (
                <div className="px-3 py-2 text-xs text-ds-warning bg-ds-warning-soft border border-ds-warning/25 rounded-[var(--ds-radius-md)]">
                  当前账号尚未配置凭据或已停用，仅可暂存草稿，无法通过 SMTP 外发。
                </div>
              )}

              {mcpApproval && (
                <div className="p-3 bg-ds-success-soft border border-ds-success/25 rounded-[var(--ds-radius-md)] space-y-1.5 text-xs">
                  <div className="flex items-center justify-between gap-2">
                    <span className="font-semibold text-ds-success inline-flex items-center gap-1.5 tabular-nums">
                      <KeyRound className="w-3.5 h-3.5" />
                      已生成一次性 AI 发送授权码（到期：{formatFullDateTime(mcpApproval.expires_at)}）
                    </span>
                    <button
                      type="button"
                      onClick={() => void copyApprovalToken(mcpApproval.approval_token)}
                      className="inline-flex items-center gap-1 px-2 py-0.5 text-[11px] font-medium text-ds-success bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-xs)] cursor-pointer"
                    >
                      {copiedApprovalToken ? <Check className="w-3 h-3" /> : <Copy className="w-3 h-3" />}
                      {copiedApprovalToken ? '已复制' : '复制授权码'}
                    </button>
                  </div>
                  <code className="block px-2 py-1 bg-ds-surface border border-ds-border rounded-[var(--ds-radius-xs)] text-[11px] font-mono text-ds-ink break-all">
                    {mcpApproval.approval_token}
                  </code>
                  <p className="text-[11px] text-ds-success">
                    授权码已绑定当前草稿内容；修改正文、收件人或附件将自动失效。
                  </p>
                </div>
              )}

              {errorMsg && (
                <div className="px-3 py-2 text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-md)] flex items-start gap-2">
                  <AlertTriangle className="w-4 h-4 shrink-0 mt-0.5" />
                  <span className="break-all">{errorMsg}</span>
                </div>
              )}
            </>
          )}
        </div>

        {/* Footer Actions */}
        <div className="px-4 py-3 bg-ds-subtle border-t border-ds-border flex items-center justify-between gap-2 flex-wrap shrink-0">
          <div className="flex items-center gap-2">
            <input
              ref={fileInputRef}
              type="file"
              multiple
              onChange={handleFilesSelected}
              className="hidden"
            />
            <button
              type="button"
              disabled={sending || uploading || accounts.length === 0}
              onClick={() => fileInputRef.current?.click()}
              className="inline-flex items-center gap-1.5 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              {uploading ? <Loader2 className="w-3.5 h-3.5 animate-spin" /> : <Paperclip className="w-3.5 h-3.5" />}
              添加附件 (≤25MB)
            </button>
            <button
              type="button"
              disabled={sending || saving || accounts.length === 0}
              onClick={() => void persistDraft(false)}
              className="inline-flex items-center gap-1.5 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              <Save className="w-3.5 h-3.5" />
              存草稿
            </button>
            <button
              type="button"
              disabled={sending}
              onClick={() => void handleDiscard()}
              className="inline-flex items-center gap-1 px-2 py-1.5 text-xs text-ds-ink-secondary hover:text-ds-danger hover:bg-ds-danger-soft rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              <Trash2 className="w-3.5 h-3.5" />
              {draftId ? '删除草稿' : '舍弃'}
            </button>
          </div>

          <div className="flex items-center gap-2">
            {!isWorkAccount && (isMCPCreated || Boolean(initialDraft?.mcp_approval_active)) && (
              <button
                type="button"
                disabled={sending || approvingMCP || accounts.length === 0 || Boolean(customDomainError)}
                onClick={() => void handleApproveMCPSend()}
                title="审阅无误后生成一次性短时效授权码，允许 AI 助理发送此草稿"
                className="inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-ds-success bg-ds-success-soft hover:bg-ds-surface border border-ds-success/30 rounded-[var(--ds-radius-sm)] disabled:opacity-50 cursor-pointer"
              >
                {approvingMCP ? <Loader2 className="w-3.5 h-3.5 animate-spin" /> : <KeyRound className="w-3.5 h-3.5" />}
                允许 AI 发送此草稿
              </button>
            )}
            <button
              type="button"
              disabled={sending || uploading || accounts.length === 0 || Boolean(customDomainError)}
              onClick={() => void handleSend()}
              className={`inline-flex items-center gap-1.5 px-4 py-1.5 text-xs font-semibold text-ds-on-fill rounded-[var(--ds-radius-sm)] transition-colors disabled:opacity-50 cursor-pointer ${
                isWorkAccount ? 'bg-ds-danger-fill hover:opacity-90' : 'bg-ds-brand-fill hover:bg-ds-brand-hover'
              }`}
            >
              {sending ? <Loader2 className="w-3.5 h-3.5 animate-spin" /> : <Send className="w-3.5 h-3.5" />}
              {sending ? '发送中...' : isWorkAccount ? '确认以工作邮箱发送' : '发送邮件'}
            </button>
          </div>
        </div>
      </div>
    </div>
  )
}
