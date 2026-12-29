import { useCallback, useEffect, useState, type FormEvent } from 'react'
import {
  AlertTriangle,
  Check,
  ChevronDown,
  ChevronRight,
  Copy,
  History,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Send,
  ShieldAlert,
  Trash2,
  Webhook,
  X,
} from '../icons'
import { api, ApiError } from '../api'
import type { AccountDTO, WebhookDeliveryDTO, WebhookSubscriptionDTO, WebhookTargetType } from '../types'
import { formatFullDateTime } from '../utils'

interface WebhookSettingsPanelProps {
  accounts: AccountDTO[]
  onNotify: (msg: string, isError?: boolean) => void
}

const EVENT_OPTIONS: { value: string; label: string; desc: string }[] = [
  { value: 'mail.received', label: '收到新邮件', desc: 'mail.received' },
  { value: 'mail.archived', label: '移出线上完成', desc: 'mail.archived' },
  { value: 'mail.collected', label: '复制到文件夹', desc: 'mail.collected' },
  { value: 'mail.sent', label: '邮件已发送', desc: 'mail.sent' },
  { value: 'account.auth_error', label: '邮箱认证异常', desc: 'account.auth_error' },
]

function ReplayHistory({ subscription, busy, cursors, onReplay }: {
  subscription: WebhookSubscriptionDTO
  busy: boolean
  cursors: Record<string, string>
  onReplay: (event: string) => void
}) {
  const { id, updated_at, events } = subscription
  const options = ['mail.received', 'mail.collected', 'mail.archived'].filter(
    (event) => events.includes('*') || events.includes(event),
  )
  if (!options.length) return null
  const label = (event: string) => cursors[id + updated_at + event] ? '继续回放' : '回放近 30 天'
  const className = 'inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer disabled:opacity-50'
  if (options.length === 1) {
    return (
      <button type="button" disabled={busy} onClick={() => onReplay(options[0])} className={className}>
        <History className="w-3.5 h-3.5" />
        {busy ? '回放中...' : label(options[0])}
      </button>
    )
  }
  return (
    <select aria-label="选择历史回放事件" className={className} disabled={busy} value=""
      onChange={(e) => onReplay(e.target.value)}>
      <option value="" disabled>{busy ? '回放中...' : '选择回放事件'}</option>
      {options.map((event) => <option key={event} value={event}>{label(event)} · {event}</option>)}
    </select>
  )
}

function deliveryStatusBadge(status: string): { label: string; cls: string } {
  switch (status) {
    case 'delivered':
      return { label: '已送达', cls: 'bg-ds-success-soft text-ds-success border-ds-success/25' }
    case 'dead_letter':
      return { label: '投递失败', cls: 'bg-ds-danger-soft text-ds-danger border-ds-danger/25' }
    case 'failed':
      return { label: '重试中', cls: 'bg-ds-warning-soft text-ds-warning border-ds-warning/25' }
    case 'delivering':
      return { label: '投递中', cls: 'bg-ds-brand-soft text-ds-brand border-ds-brand/25' }
    default:
      return { label: '待投递', cls: 'bg-ds-subtle text-ds-ink-secondary border-ds-border' }
  }
}

function bodyModeLabel(mode: string): string {
  switch (mode) {
    case 'full':
      return '推送完整正文'
    case 'metadata_only':
      return '仅推送标题与发件人'
    default:
      return '仅推送前 200 字摘要'
  }
}

export function WebhookSettingsPanel({ accounts, onNotify }: WebhookSettingsPanelProps) {
  const [webhooks, setWebhooks] = useState<WebhookSubscriptionDTO[]>([])
  const [deliveries, setDeliveries] = useState<WebhookDeliveryDTO[]>([])
  const [deliveriesTotal, setDeliveriesTotal] = useState(0)
  const [loading, setLoading] = useState(true)
  const [loadingDeliveries, setLoadingDeliveries] = useState(false)

  // Delivery filters
  const [filterStatus, setFilterStatus] = useState('')
  const [filterSubId, setFilterSubId] = useState('')
  const [testingId, setTestingId] = useState<string | null>(null)
  const [replayCursors, setReplayCursors] = useState<Record<string, string>>({})
  const [replayingHistoryId, setReplayingHistoryId] = useState<string | null>(null)
  const [replayingId, setReplayingId] = useState<string | null>(null)

  // One-time revealed HMAC secret
  const [revealedSecret, setRevealedSecret] = useState<{ name: string; secret: string } | null>(null)
  const [copiedSecret, setCopiedSecret] = useState(false)

  // Subscription form state
  const [formOpen, setFormOpen] = useState(false)
  const [filtersOpen, setFiltersOpen] = useState(false)
  const [editingId, setEditingId] = useState<string | null>(null)
  const [name, setName] = useState('')
  const [url, setUrl] = useState('')
  const [targetType, setTargetType] = useState<WebhookTargetType>('generic')
  const [originalTargetType, setOriginalTargetType] = useState<WebhookTargetType>('generic')
  const [scmaxTags, setSCMaxTags] = useState('')
  const [secretInput, setSecretInput] = useState('')
  const [rotateSecret, setRotateSecret] = useState(false)
  const [enabled, setEnabled] = useState(true)
  const [events, setEvents] = useState<string[]>(['mail.received'])
  const [accountFilter, setAccountFilter] = useState<string[]>([])
  const [accountExclude, setAccountExclude] = useState<string[]>([])
  const [folderFilterText, setFolderFilterText] = useState('')
  const [keywordFilter, setKeywordFilter] = useState('')
  const [bodyMode, setBodyMode] = useState<'full' | 'snippet_200' | 'metadata_only'>('snippet_200')
  const [includeWorkAccounts, setIncludeWorkAccounts] = useState(false)
  const [workBodyMode, setWorkBodyMode] = useState<'full' | 'snippet_200' | 'metadata_only'>('metadata_only')

  const loadDeliveries = useCallback(
    async (statusVal: string, subIdVal: string) => {
      setLoadingDeliveries(true)
      try {
        const res = await api.listWebhookDeliveries({
          status: statusVal || undefined,
          subscription_id: subIdVal || undefined,
          limit: 50,
          offset: 0,
        })
        setDeliveries(res.deliveries)
        setDeliveriesTotal(res.total)
      } catch (err) {
        onNotify(err instanceof ApiError ? err.message : '加载投递日志失败', true)
      } finally {
        setLoadingDeliveries(false)
      }
    },
    [onNotify],
  )

  const refreshAll = useCallback(async () => {
    setLoading(true)
    try {
      const [whRes, delRes] = await Promise.all([
        api.listWebhooks(),
        api.listWebhookDeliveries({
          status: filterStatus || undefined,
          subscription_id: filterSubId || undefined,
          limit: 50,
          offset: 0,
        }),
      ])
      setWebhooks(whRes.webhooks)
      setDeliveries(delRes.deliveries)
      setDeliveriesTotal(delRes.total)
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '加载事件推送配置失败', true)
    } finally {
      setLoading(false)
    }
  }, [filterStatus, filterSubId, onNotify])

  useEffect(() => {
    void refreshAll()
  }, [refreshAll])

  const openCreate = () => {
    setEditingId(null)
    setName('')
    setUrl('')
    setTargetType('generic')
    setOriginalTargetType('generic')
    setSCMaxTags('')
    setSecretInput('')
    setRotateSecret(false)
    setEnabled(true)
    setEvents(['mail.received'])
    setAccountFilter([])
    setAccountExclude([])
    setFolderFilterText('')
    setKeywordFilter('')
    setBodyMode('snippet_200')
    setIncludeWorkAccounts(false)
    setWorkBodyMode('metadata_only')
    setFiltersOpen(false)
    setFormOpen(true)
  }

  const openEdit = (wh: WebhookSubscriptionDTO) => {
    setEditingId(wh.id)
    setName(wh.name)
    const channel = wh.target_type ?? 'generic'
    setTargetType(channel)
    setOriginalTargetType(channel)
    setUrl(channel === 'generic' ? wh.url : '')
    setSCMaxTags((wh.scmax_tags ?? []).join(', '))
    setSecretInput('')
    setRotateSecret(false)
    setEnabled(wh.enabled)
    setEvents(wh.events.length > 0 ? wh.events : ['mail.received'])
    setAccountFilter(wh.account_filter || [])
    setAccountExclude(wh.account_exclude || [])
    setFolderFilterText((wh.folder_filter || []).join(', '))
    setKeywordFilter(wh.keyword_filter || '')
    setBodyMode(
      wh.body_mode === 'full' || wh.body_mode === 'metadata_only' ? wh.body_mode : 'snippet_200',
    )
    setIncludeWorkAccounts(Boolean(wh.include_work_accounts))
    setWorkBodyMode(
      wh.work_body_mode === 'full' || wh.work_body_mode === 'snippet_200'
        ? wh.work_body_mode
        : 'metadata_only',
    )
    setFiltersOpen(
      Boolean(
        wh.account_filter.length ||
          wh.account_exclude.length ||
          wh.folder_filter.length ||
          wh.keyword_filter,
      ),
    )
    setFormOpen(true)
  }

  const toggleInList = (list: string[], val: string): string[] =>
    list.includes(val) ? list.filter((x) => x !== val) : [...list, val]

  const isSCMax = targetType === 'scmax'
  const keepsSCMaxKey = Boolean(editingId) && originalTargetType === 'scmax'
  const keepsHMACSecret = Boolean(editingId) && originalTargetType === 'generic'

  const submitSubscription = async (e: FormEvent) => {
    e.preventDefault()
    if (events.length === 0) {
      onNotify('请至少勾选一个订阅事件', true)
      return
    }
    const folderFilter = folderFilterText
      .split(/[,，\n]+/)
      .map((s) => s.trim())
      .filter(Boolean)

    const payload: Record<string, unknown> = {
      name: name.trim(),
      target_type: targetType,
      enabled,
      events,
      account_filter: accountFilter,
      account_exclude: accountExclude,
      folder_filter: folderFilter,
      keyword_filter: keywordFilter.trim(),
      body_mode: bodyMode,
      include_work_accounts: includeWorkAccounts,
      work_body_mode: workBodyMode,
    }
    if (isSCMax) {
      const tags = [...new Set(scmaxTags.split(/[,，|\n]+/).map((tag) => tag.trim()).filter(Boolean))]
      if (tags.length > 10 || tags.some((tag) => Array.from(tag).length > 32)) {
        onNotify('默认标签最多 10 个，每个最多 32 字', true)
        return
      }
      payload.scmax_tags = tags
      if (secretInput) payload.secret = secretInput
    } else {
      payload.url = url.trim()
      if (secretInput.trim()) payload.secret = secretInput.trim()
      if (keepsHMACSecret && rotateSecret) payload.rotate_secret = true
    }

    try {
      if (editingId) {
        const res = await api.updateWebhook(editingId, payload)
        onNotify(`已更新订阅「${res.webhook.name}」`)
        if (res.secret) {
          setRevealedSecret({ name: res.webhook.name, secret: res.secret })
          setCopiedSecret(false)
        }
      } else {
        const res = await api.createWebhook(payload)
        onNotify(`已创建订阅「${res.webhook.name}」`)
        if (res.secret) {
          setRevealedSecret({ name: res.webhook.name, secret: res.secret })
          setCopiedSecret(false)
        }
      }
      setFormOpen(false)
      setSecretInput('')
      await refreshAll()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '保存订阅失败', true)
    }
  }

  const handleToggleEnabled = async (wh: WebhookSubscriptionDTO) => {
    try {
      await api.updateWebhook(wh.id, {
        enabled: !wh.enabled,
        keyword_filter: wh.keyword_filter,
      })
      onNotify(`已${wh.enabled ? '暂停' : '启用'}「${wh.name}」`)
      await refreshAll()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '切换状态失败', true)
    }
  }

  const handleDelete = async (wh: WebhookSubscriptionDTO) => {
    if (!window.confirm(`确认删除推送订阅「${wh.name}」及其投递记录？`)) return
    try {
      await api.deleteWebhook(wh.id)
      onNotify(`已删除订阅「${wh.name}」`)
      await refreshAll()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '删除订阅失败', true)
    }
  }

  const handleTest = async (wh: WebhookSubscriptionDTO) => {
    setTestingId(wh.id)
    try {
      const res = await api.testWebhook(wh.id)
      if (res.delivery.status === 'delivered') {
        onNotify(`测试推送成功（HTTP ${res.delivery.last_status_code}）`)
      } else {
        onNotify(
          `测试推送失败：${res.delivery.last_error || `HTTP ${res.delivery.last_status_code}`}`,
          true,
        )
      }
      await loadDeliveries(filterStatus, filterSubId)
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '测试推送失败', true)
    } finally {
      setTestingId(null)
    }
  }

  const handleReplayHistory = async (wh: WebhookSubscriptionDTO, targetEvent: string) => {
    const cursorKey = wh.id + wh.updated_at + targetEvent
    if (
      !window.confirm(
        `确认向「${wh.name}」回放近 30 天匹配的历史 ${targetEvent} 事件？事件会带 replay 标记并自动幂等去重，已回放过的不会重复发送。`,
      )
    ) {
      return
    }
    setReplayingHistoryId(wh.id)
    try {
      const res = await api.replayWebhookHistory(wh.id, {
        days: 30,
        event_type: targetEvent,
        cursor: replayCursors[cursorKey],
        limit: 100,
      })
      setReplayCursors((prev) => ({ ...prev, [cursorKey]: res.next_cursor }))
      onNotify(
        `历史回放${res.truncated ? '已截断，可继续回放' : '已完成'}：扫描 ${res.total_scanned} 封，匹配 ${res.matched_count} 封，新增推送 ${res.enqueued_count} 条，去重跳过 ${res.dedup_skipped} 条`,
      )
      await loadDeliveries(filterStatus, filterSubId)
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '历史回放失败', true)
    } finally {
      setReplayingHistoryId(null)
    }
  }

  const handleReplay = async (d: WebhookDeliveryDTO) => {
    setReplayingId(d.id)
    try {
      const res = await api.replayWebhookDelivery(d.id)
      if (res.delivery.status === 'delivered') {
        onNotify(`重放成功（HTTP ${res.delivery.last_status_code}）`)
      } else {
        onNotify(
          `重放未成功（${res.delivery.last_error || `HTTP ${res.delivery.last_status_code}`}）`,
          true,
        )
      }
      await loadDeliveries(filterStatus, filterSubId)
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '重放失败', true)
    } finally {
      setReplayingId(null)
    }
  }

  const copySecret = async (val: string) => {
    try {
      await navigator.clipboard.writeText(val)
      setCopiedSecret(true)
      onNotify('已复制签名密钥')
    } catch {
      onNotify('复制失败，请手动复制', true)
    }
  }

  if (loading && webhooks.length === 0) {
    return <div className="text-sm text-ds-ink-secondary py-12 text-center">加载事件推送配置中...</div>
  }

  return (
    <div className="space-y-6">
      {/* One-time HMAC Secret Banner */}
      {revealedSecret && (
        <div className="bg-ds-warning-soft border border-ds-warning/30 rounded-[var(--ds-radius-lg)] p-4 space-y-2">
          <div className="flex items-start justify-between gap-2">
            <div className="flex items-center gap-2 text-xs font-semibold text-ds-warning">
              <AlertTriangle className="w-4 h-4 shrink-0" />
              <span>订阅「{revealedSecret.name}」的签名密钥（仅展示这一次，请妥善保存）</span>
            </div>
            <button
              type="button"
              onClick={() => setRevealedSecret(null)}
              className="p-0.5 text-ds-warning hover:bg-ds-surface/50 rounded-[var(--ds-radius-xs)] cursor-pointer"
            >
              <X className="w-4 h-4" />
            </button>
          </div>
          <div className="flex items-center gap-2">
            <code className="flex-1 px-3 py-1.5 bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] text-xs font-mono text-ds-ink break-all">
              {revealedSecret.secret}
            </code>
            <button
              type="button"
              onClick={() => void copySecret(revealedSecret.secret)}
              className="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer shrink-0"
            >
              {copiedSecret ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
              {copiedSecret ? '已复制' : '复制密钥'}
            </button>
          </div>
          <p className="text-[11px] text-ds-warning">
            验签请求头：<code className="font-mono">X-MailHub-Signature-256</code>（HMAC-SHA256）
          </p>
        </div>
      )}

      {/* Subscriptions Section */}
      <div className="space-y-3">
        <div className="flex items-center justify-between gap-3 flex-wrap">
          <div>
            <h2 className="text-sm font-semibold text-ds-ink">事件推送（Webhook）</h2>
            <p className="text-xs text-ds-ink-secondary mt-0.5">
              邮件入库、归类或认证异常时自动推送给外部服务或手机通知，失败自动重试并支持重放。
            </p>
          </div>
          <button
            type="button"
            onClick={openCreate}
            className="inline-flex items-center gap-1.5 px-3 py-2 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            <Plus className="w-4 h-4" />
            新增推送
          </button>
        </div>

        {formOpen && (
          <form
            onSubmit={submitSubscription}
            className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] p-5 space-y-4"
          >
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-semibold text-ds-ink">
                {editingId ? '编辑事件推送' : '新增事件推送'}
              </h3>
              <label className="inline-flex items-center gap-1.5 text-xs text-ds-ink cursor-pointer">
                <input
                  type="checkbox"
                  checked={enabled}
                  onChange={(e) => setEnabled(e.target.checked)}
                  className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                />
                启用
              </label>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label className="block text-xs font-medium text-ds-ink-secondary mb-1">订阅名称</label>
                <input
                  required
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="如：账单 / 日程推送"
                  className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                />
              </div>
              <div>
                <label className="block text-xs font-medium text-ds-ink-secondary mb-1">推送渠道</label>
                <select
                  value={targetType}
                  onChange={(e) => {
                    setTargetType(e.target.value === 'scmax' ? 'scmax' : 'generic')
                    setSecretInput('')
                    setRotateSecret(false)
                  }}
                  className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                >
                  <option value="generic">标准 Webhook（JSON + 签名）</option>
                  <option value="scmax">Server酱 Max（手机通知）</option>
                </select>
              </div>
              {isSCMax ? (
                <p className="text-xs text-ds-ink-secondary sm:col-span-2">
                  推送地址会自动从 SendKey 解析。
                </p>
              ) : (
                <div className="sm:col-span-2">
                  <label className="block text-xs font-medium text-ds-ink-secondary mb-1">接收地址（URL）</label>
                  <input
                    required
                    type="url"
                    value={url}
                    onChange={(e) => setUrl(e.target.value)}
                    placeholder="https://hooks.example.org/letterroost"
                    className="w-full px-2.5 py-1.5 text-sm font-mono bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                  />
                </div>
              )}
            </div>

            {/* Event Types */}
            <div>
              <label className="block text-xs font-medium text-ds-ink-secondary mb-1.5">触发事件</label>
              <div className="flex flex-wrap gap-2">
                {EVENT_OPTIONS.map((opt) => (
                  <label
                    key={opt.value}
                    className={`inline-flex items-center gap-1.5 px-2.5 py-1.5 rounded-[var(--ds-radius-sm)] border text-xs cursor-pointer ${
                      events.includes(opt.value)
                        ? 'bg-ds-brand-soft border-ds-brand/30 text-ds-brand font-medium'
                        : 'bg-ds-surface border-ds-border-strong text-ds-ink-secondary'
                    }`}
                  >
                    <input
                      type="checkbox"
                      checked={events.includes(opt.value)}
                      onChange={() => setEvents((prev) => toggleInList(prev, opt.value))}
                      className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                    />
                    <span>{opt.label}</span>
                  </label>
                ))}
              </div>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label className="block text-xs font-medium text-ds-ink-secondary mb-1">个人邮箱推送内容</label>
                <select
                  value={bodyMode}
                  onChange={(e) =>
                    setBodyMode(e.target.value as 'full' | 'snippet_200' | 'metadata_only')
                  }
                  className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                >
                  <option value="snippet_200">仅推送前 200 字摘要（推荐）</option>
                  <option value="metadata_only">仅推送标题与发件人</option>
                  <option value="full">推送完整纯文本正文</option>
                </select>
              </div>
              <div>
                <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                  {isSCMax
                    ? `SendKey${keepsSCMaxKey ? '（留空保持不变）' : ''}`
                    : `签名密钥${keepsHMACSecret ? '（留空保持不变）' : '（留空自动生成）'}`}
                </label>
                <input
                  type="password"
                  required={isSCMax && !keepsSCMaxKey}
                  value={secretInput}
                  autoComplete="new-password"
                  onChange={(e) => setSecretInput(e.target.value)}
                  placeholder={isSCMax ? 'scx-<uid>-...' : '留空自动生成随机密钥'}
                  className="w-full px-2.5 py-1.5 text-xs font-mono bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                />
              </div>
            </div>

            {isSCMax ? (
              <div>
                <label className="block text-xs font-medium text-ds-ink-secondary mb-1">默认标签（可选，最多 10 个）</label>
                <input
                  value={scmaxTags}
                  onChange={(e) => setSCMaxTags(e.target.value)}
                  placeholder="用逗号或 | 分隔"
                  className="w-full max-w-md px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                />
              </div>
            ) : (
              keepsHMACSecret && (
                <label className="inline-flex items-center gap-2 text-xs text-ds-ink cursor-pointer">
                  <input
                    type="checkbox"
                    checked={rotateSecret}
                    onChange={(e) => setRotateSecret(e.target.checked)}
                    className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                  />
                  保存时重新生成签名密钥
                </label>
              )
            )}

            {/* Work Account Protection Callout */}
            <div className="p-3.5 bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-md)] space-y-2">
              <div className="flex items-start gap-2">
                <ShieldAlert className="w-4 h-4 text-ds-danger shrink-0 mt-0.5" />
                <div className="flex-1 space-y-1.5">
                  <label className="inline-flex items-center gap-2 text-xs font-semibold text-ds-danger cursor-pointer">
                    <input
                      type="checkbox"
                      checked={includeWorkAccounts}
                      onChange={(e) => setIncludeWorkAccounts(e.target.checked)}
                      className="rounded border-ds-danger/50 accent-[var(--ds-danger-fill)]"
                    />
                    允许推送工作邮箱事件
                  </label>
                  <p className="text-[11px] text-ds-danger">
                    默认关闭。即使开启，默认也仅推送标题与发件人，不泄露正文和附件文件名。
                  </p>
                  {includeWorkAccounts && (
                    <div className="pt-1 max-w-sm">
                      <label className="block text-[11px] font-medium text-ds-danger mb-1">
                        工作邮箱推送范围
                      </label>
                      <select
                        value={workBodyMode}
                        onChange={(e) =>
                          setWorkBodyMode(
                            e.target.value as 'full' | 'snippet_200' | 'metadata_only',
                          )
                        }
                        className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-danger/40 rounded-[var(--ds-radius-sm)]"
                      >
                        <option value="metadata_only">仅推送标题与发件人（默认脱敏，不含附件名）</option>
                        <option value="snippet_200">仅推送前 200 字摘要（谨慎开启）</option>
                        <option value="full">推送完整正文（关闭脱敏保护）</option>
                      </select>
                    </div>
                  )}
                </div>
              </div>
            </div>

            {/* Collapsible Filters */}
            <div className="pt-2 border-t border-ds-border">
              <button
                type="button"
                onClick={() => setFiltersOpen((v) => !v)}
                className="inline-flex items-center gap-1 text-xs font-medium text-ds-ink-secondary hover:text-ds-ink cursor-pointer"
              >
                {filtersOpen ? <ChevronDown className="w-3.5 h-3.5" /> : <ChevronRight className="w-3.5 h-3.5" />}
                按邮箱、文件夹或关键词筛选（可选）
              </button>

              {filtersOpen && (
                <div className="mt-3 space-y-3">
                  <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                    <div>
                      <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                        仅限这些邮箱（不选则匹配全部个人邮箱）
                      </label>
                      <div className="flex flex-wrap gap-1.5">
                        {accounts.map((a) => (
                          <label
                            key={a.id}
                            className="inline-flex items-center gap-1 px-2 py-1 text-[11px] bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] cursor-pointer"
                          >
                            <input
                              type="checkbox"
                              checked={accountFilter.includes(a.id)}
                              onChange={() => setAccountFilter((prev) => toggleInList(prev, a.id))}
                              className="accent-[var(--ds-brand-fill)]"
                            />
                            <span>
                              {a.name}
                              {a.sensitivity === 'work' ? '（工作）' : ''}
                            </span>
                          </label>
                        ))}
                      </div>
                    </div>

                    <div>
                      <label className="block text-xs font-medium text-ds-ink-secondary mb-1">排除这些邮箱</label>
                      <div className="flex flex-wrap gap-1.5">
                        {accounts.map((a) => (
                          <label
                            key={a.id}
                            className="inline-flex items-center gap-1 px-2 py-1 text-[11px] bg-ds-subtle text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] cursor-pointer"
                          >
                            <input
                              type="checkbox"
                              checked={accountExclude.includes(a.id)}
                              onChange={() => setAccountExclude((prev) => toggleInList(prev, a.id))}
                              className="accent-[var(--ds-brand-fill)]"
                            />
                            <span>{a.name}</span>
                          </label>
                        ))}
                      </div>
                    </div>
                  </div>

                  <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                    <div>
                      <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                        文件夹过滤（逗号分隔，留空不限）
                      </label>
                      <input
                        value={folderFilterText}
                        onChange={(e) => setFolderFilterText(e.target.value)}
                        placeholder="如：Collect, Finance/Invoices"
                        className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                      />
                    </div>
                    <div>
                      <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
                        关键词过滤（匹配主题或收发件人，逗号分隔）
                      </label>
                      <input
                        value={keywordFilter}
                        onChange={(e) => setKeywordFilter(e.target.value)}
                        placeholder="如：发票, invoice, 账单"
                        className="w-full px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                      />
                    </div>
                  </div>
                </div>
              )}
            </div>

            <div className="flex justify-end gap-2 pt-2 border-t border-ds-border">
              <button
                type="button"
                onClick={() => setFormOpen(false)}
                className="px-3 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] hover:bg-ds-subtle cursor-pointer"
              >
                取消
              </button>
              <button
                type="submit"
                className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
              >
                保存订阅
              </button>
            </div>
          </form>
        )}

        {/* Subscription List Surface */}
        <div className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] divide-y divide-ds-border">
          {webhooks.length === 0 ? (
            <div className="p-8 text-center">
              <Webhook className="w-7 h-7 mx-auto mb-2 text-ds-ink-tertiary" />
              <p className="text-sm font-medium text-ds-ink">尚未配置事件推送</p>
              <p className="text-xs text-ds-ink-secondary mt-1">
                添加 Webhook 或 Server酱 Max 推送，即可将新邮件与告警实时发送到外部服务。
              </p>
            </div>
          ) : (
            webhooks.map((wh) => (
              <div
                key={wh.id}
                className="p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-3"
              >
                <div className="min-w-0 space-y-1.5">
                  <div className="flex items-center gap-2 flex-wrap">
                    <span
                      className={`w-2 h-2 rounded-full ${wh.enabled ? 'bg-ds-success' : 'bg-ds-border-strong'}`}
                    />
                    <span className="text-sm font-semibold text-ds-ink">{wh.name}</span>
                    <span className="px-1.5 py-0.5 text-[10px] bg-ds-subtle text-ds-ink-secondary rounded-[var(--ds-radius-xs)]">
                      {bodyModeLabel(wh.body_mode)}
                    </span>
                    {wh.include_work_accounts ? (
                      <span className="px-1.5 py-0.5 text-[10px] font-medium bg-ds-warning-soft text-ds-warning border border-ds-warning/25 rounded-[var(--ds-radius-xs)]">
                        含工作邮箱（{bodyModeLabel(wh.work_body_mode)}）
                      </span>
                    ) : (
                      <span className="px-1.5 py-0.5 text-[10px] font-medium bg-ds-success-soft text-ds-success border border-ds-success/25 rounded-[var(--ds-radius-xs)]">
                        已排除工作邮箱
                      </span>
                    )}
                    <span className="px-1.5 py-0.5 text-[10px] bg-ds-subtle text-ds-ink-secondary rounded-[var(--ds-radius-xs)]">
                      {wh.target_type === 'scmax' ? 'Server酱 Max' : 'Webhook'}
                    </span>
                  </div>
                  <div className="text-xs font-mono text-ds-ink-secondary truncate" title={wh.url}>
                    {wh.url}
                  </div>
                  <div className="flex items-center flex-wrap gap-1.5 text-[11px] text-ds-ink-secondary">
                    {wh.events.map((ev) => (
                      <span
                        key={ev}
                        className="px-1.5 py-0.5 font-mono bg-ds-subtle rounded-[var(--ds-radius-xs)] text-ds-ink-secondary"
                      >
                        {ev}
                      </span>
                    ))}
                    {wh.keyword_filter && <span>关键词：{wh.keyword_filter}</span>}
                    {wh.folder_filter.length > 0 && <span>文件夹：{wh.folder_filter.join(', ')}</span>}
                  </div>
                </div>

                <div className="flex items-center gap-1.5 shrink-0 flex-wrap">
                  <button
                    type="button"
                    disabled={testingId === wh.id}
                    onClick={() => void handleTest(wh)}
                    className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-ds-brand/30 rounded-[var(--ds-radius-sm)] cursor-pointer disabled:opacity-50"
                  >
                    <Send className="w-3.5 h-3.5" />
                    {testingId === wh.id ? '推送中...' : '测试'}
                  </button>
                  {wh.enabled && (
                    <ReplayHistory
                      subscription={wh}
                      busy={replayingHistoryId === wh.id}
                      cursors={replayCursors}
                      onReplay={(event) => void handleReplayHistory(wh, event)}
                    />
                  )}
                  <button
                    type="button"
                    onClick={() => void handleToggleEnabled(wh)}
                    className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                  >
                    <Play className="w-3 h-3" />
                    {wh.enabled ? '暂停' : '启用'}
                  </button>
                  <button
                    type="button"
                    onClick={() => openEdit(wh)}
                    className="px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                  >
                    编辑
                  </button>
                  <button
                    type="button"
                    onClick={() => void handleDelete(wh)}
                    className="p-1.5 text-ds-ink-secondary hover:text-ds-danger hover:bg-ds-danger-soft rounded-[var(--ds-radius-sm)] cursor-pointer"
                    title="删除订阅"
                  >
                    <Trash2 className="w-4 h-4" />
                  </button>
                </div>
              </div>
            ))
          )}
        </div>
      </div>

      {/* Deliveries & Dead Letter Queue */}
      <div className="space-y-3 pt-2 border-t border-ds-border">
        <div className="flex items-center justify-between gap-3 flex-wrap">
          <div>
            <h2 className="text-sm font-semibold text-ds-ink tabular-nums">投递记录 ({deliveriesTotal})</h2>
            <p className="text-xs text-ds-ink-secondary">失败记录可随时一键重放，保持原事件编号避免重复消费。</p>
          </div>
          <div className="flex items-center gap-2 flex-wrap">
            <select
              value={filterSubId}
              onChange={(e) => {
                setFilterSubId(e.target.value)
                void loadDeliveries(filterStatus, e.target.value)
              }}
              className="px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
            >
              <option value="">全部订阅</option>
              {webhooks.map((w) => (
                <option key={w.id} value={w.id}>
                  {w.name}
                </option>
              ))}
            </select>
            <select
              value={filterStatus}
              onChange={(e) => {
                setFilterStatus(e.target.value)
                void loadDeliveries(e.target.value, filterSubId)
              }}
              className="px-2.5 py-1.5 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
            >
              <option value="">全部状态</option>
              <option value="dead_letter">投递失败</option>
              <option value="failed">重试中</option>
              <option value="delivered">已送达</option>
              <option value="pending">待投递</option>
            </select>
            <button
              type="button"
              disabled={loadingDeliveries}
              onClick={() => void loadDeliveries(filterStatus, filterSubId)}
              className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              <RefreshCw className={`w-3.5 h-3.5 ${loadingDeliveries ? 'animate-spin' : ''}`} />
              刷新
            </button>
          </div>
        </div>

        <div className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] overflow-hidden">
          {deliveries.length === 0 ? (
            <div className="p-8 text-center text-xs text-ds-ink-secondary">暂无投递记录。</div>
          ) : (
            <div className="divide-y divide-ds-border">
              {deliveries.map((d) => {
                const badge = deliveryStatusBadge(d.status)
                return (
                  <div
                    key={d.id}
                    className="px-4 py-3 flex flex-col sm:flex-row sm:items-center justify-between gap-2.5 text-xs"
                  >
                    <div className="min-w-0 space-y-1">
                      <div className="flex items-center gap-2 flex-wrap">
                        <span className={`px-1.5 py-0.5 text-[10px] font-medium border rounded-[var(--ds-radius-xs)] ${badge.cls}`}>
                          {badge.label}
                        </span>
                        <span className="font-mono font-medium text-ds-ink">{d.event_type}</span>
                        <span className="text-ds-ink-secondary">{d.subscription_name || d.subscription_id}</span>
                        {d.account_name && (
                          <span className="px-1.5 py-0.5 text-[10px] bg-ds-subtle text-ds-ink-secondary rounded-[var(--ds-radius-xs)]">
                            {d.account_name}
                          </span>
                        )}
                        <span className="text-[11px] text-ds-ink-secondary tabular-nums">
                          尝试 {d.attempts} 次{d.last_status_code > 0 ? ` · HTTP ${d.last_status_code}` : ''}
                        </span>
                      </div>
                      <div className="text-[11px] text-ds-ink-secondary flex items-center gap-3 flex-wrap tabular-nums">
                        <span className="font-mono">{d.event_id}</span>
                        <span>{formatFullDateTime(d.created_at)}</span>
                        {d.next_retry_at && d.status === 'failed' && (
                          <span>下次重试：{formatFullDateTime(d.next_retry_at)}</span>
                        )}
                      </div>
                      {(d.last_error || d.last_response_body) && (
                        <div className="text-[11px] text-ds-danger font-mono break-all bg-ds-danger-soft px-2 py-1 rounded-[var(--ds-radius-xs)]">
                          {d.last_error}
                          {d.last_response_body ? ` — ${d.last_response_body.slice(0, 180)}` : ''}
                        </div>
                      )}
                    </div>

                    <button
                      type="button"
                      disabled={replayingId === d.id || d.status === 'delivering'}
                      onClick={() => void handleReplay(d)}
                      className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer disabled:opacity-50 shrink-0"
                    >
                      <RotateCcw className={`w-3.5 h-3.5 ${replayingId === d.id ? 'animate-spin' : ''}`} />
                      {replayingId === d.id ? '重放中...' : '重放'}
                    </button>
                  </div>
                )
              })}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
