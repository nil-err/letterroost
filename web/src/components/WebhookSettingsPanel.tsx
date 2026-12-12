import { useCallback, useEffect, useState, type FormEvent } from 'react'
import {
  AlertTriangle,
  Check,
  Copy,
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
  { value: 'mail.received', label: 'mail.received', desc: '新邮件落盘入库' },
  { value: 'mail.archived', label: 'mail.archived', desc: '远端收件箱移出完成（仅存本地）' },
  { value: 'mail.collected', label: 'mail.collected', desc: '加入处理文件夹' },
  { value: 'mail.sent', label: 'mail.sent', desc: '邮件发送并存入本地归档' },
  { value: 'account.auth_error', label: 'account.auth_error', desc: '账号认证或 Token 异常' },
]

function deliveryStatusBadge(status: string): { label: string; cls: string } {
  switch (status) {
    case 'delivered':
      return { label: '已送达', cls: 'bg-emerald-50 text-emerald-700 border-emerald-200' }
    case 'dead_letter':
      return { label: '死信', cls: 'bg-red-50 text-[#B91C1C] border-red-200' }
    case 'failed':
      return { label: '退避重试中', cls: 'bg-amber-50 text-amber-800 border-amber-200' }
    case 'delivering':
      return { label: '投递中', cls: 'bg-blue-50 text-[#1D4ED8] border-blue-200' }
    default:
      return { label: '待投递', cls: 'bg-slate-100 text-[#475467] border-[#E4E7EC]' }
  }
}

function bodyModeLabel(mode: string): string {
  switch (mode) {
    case 'full':
      return 'full（完整正文）'
    case 'metadata_only':
      return 'metadata_only（仅元数据）'
    default:
      return 'snippet_200（200字摘要）'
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
  const [replayingId, setReplayingId] = useState<string | null>(null)

  // One-time revealed HMAC secret
  const [revealedSecret, setRevealedSecret] = useState<{ name: string; secret: string } | null>(null)
  const [copiedSecret, setCopiedSecret] = useState(false)

  // Subscription form state
  const [formOpen, setFormOpen] = useState(false)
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
      onNotify(err instanceof ApiError ? err.message : '加载 Webhook 配置失败', true)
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
      onNotify('请至少勾选一个订阅事件类型', true)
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
        onNotify(`已更新 Webhook 订阅「${res.webhook.name}」`)
        if (res.secret) {
          setRevealedSecret({ name: res.webhook.name, secret: res.secret })
          setCopiedSecret(false)
        }
      } else {
        const res = await api.createWebhook(payload)
        onNotify(`已创建 Webhook 订阅「${res.webhook.name}」`)
        if (res.secret) {
          setRevealedSecret({ name: res.webhook.name, secret: res.secret })
          setCopiedSecret(false)
        }
      }
      setFormOpen(false)
      setSecretInput('')
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '保存 Webhook 订阅失败', true)
    }
  }

  const handleToggleEnabled = async (wh: WebhookSubscriptionDTO) => {
    try {
      await api.updateWebhook(wh.id, {
        enabled: !wh.enabled,
        keyword_filter: wh.keyword_filter,
      })
      onNotify(`已${wh.enabled ? '暂停' : '启用'}订阅「${wh.name}」`)
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '切换订阅状态失败', true)
    }
  }

  const handleDelete = async (wh: WebhookSubscriptionDTO) => {
    if (!window.confirm(`确认删除 Webhook 订阅「${wh.name}」及其全部投递日志？`)) return
    try {
      await api.deleteWebhook(wh.id)
      onNotify(`已删除 Webhook 订阅「${wh.name}」`)
      await refreshAll()
    } catch (err) {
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
      onNotify(err instanceof ApiError ? err.message : '测试推送请求失败', true)
    } finally {
      setTestingId(null)
    }
  }

  const handleReplay = async (d: WebhookDeliveryDTO) => {
    setReplayingId(d.id)
    try {
      const res = await api.replayWebhookDelivery(d.id)
      if (res.delivery.status === 'delivered') {
        onNotify(`死信/事件重放成功（HTTP ${res.delivery.last_status_code}，保持原 Event-ID）`)
      } else {
        onNotify(
          `重放尝试未达 2xx（状态：${res.delivery.status}，${res.delivery.last_error || `HTTP ${res.delivery.last_status_code}`}）`,
          true,
        )
      }
      await loadDeliveries(filterStatus, filterSubId)
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '重放投递失败', true)
    } finally {
      setReplayingId(null)
    }
  }

  const copySecret = async (val: string) => {
    try {
      await navigator.clipboard.writeText(val)
      setCopiedSecret(true)
      onNotify('已复制 HMAC Secret 到剪贴板')
    } catch {
      onNotify('复制失败，请手动选中复制', true)
    }
  }

  if (loading && webhooks.length === 0) {
    return <div className="text-sm text-[#667085] py-12 text-center">加载 Webhook 配置中...</div>
  }

  return (
    <div className="space-y-6">
      {/* One-time HMAC Secret Banner */}
      {revealedSecret && (
        <div className="bg-amber-50 border border-amber-300 rounded-xl p-4 space-y-2">
          <div className="flex items-start justify-between gap-2">
            <div className="flex items-center gap-2 text-xs font-semibold text-amber-900">
              <AlertTriangle className="w-4 h-4 text-amber-600 shrink-0" />
              <span>
                订阅「{revealedSecret.name}」的 HMAC-SHA256 签名密钥（仅显示一次，服务端已加密保存）
              </span>
            </div>
            <button
              type="button"
              onClick={() => setRevealedSecret(null)}
              className="p-0.5 text-amber-800 hover:bg-amber-100 rounded cursor-pointer"
            >
              <X className="w-4 h-4" />
            </button>
          </div>
          <div className="flex items-center gap-2">
            <code className="flex-1 px-3 py-1.5 bg-white border border-amber-200 rounded-lg text-xs font-mono text-[#101828] break-all">
              {revealedSecret.secret}
            </code>
            <button
              type="button"
              onClick={() => void copySecret(revealedSecret.secret)}
              className="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer shrink-0"
            >
              {copiedSecret ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
              {copiedSecret ? '已复制' : '复制密钥'}
            </button>
          </div>
          <p className="text-[11px] text-amber-800">
            验签方式：<code className="font-mono">X-MailHub-Signature-256 = sha256=HMAC_SHA256(secret, X-MailHub-Timestamp + &quot;.&quot; + rawBody)</code>
          </p>
        </div>
      )}

      {/* Subscriptions Section */}
      <div className="space-y-3">
        <div className="flex items-center justify-between gap-3 flex-wrap">
          <div>
            <h2 className="text-sm font-semibold text-[#101828]">Agent Outbox Webhook 订阅</h2>
            <p className="text-xs text-[#667085] mt-0.5">
              支持 HMAC-SHA256 签名、指数退避重试（5s → 30s → 2m → 10m → 1h → 3h）、死信队列重放与 SSRF 防护。
            </p>
          </div>
          <button
            type="button"
            onClick={openCreate}
            className="inline-flex items-center gap-1.5 px-3 py-2 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
          >
            <Plus className="w-4 h-4" />
            新增 Webhook 订阅
          </button>
        </div>

        {formOpen && (
          <form
            onSubmit={submitSubscription}
            className="bg-white border border-[#D0D5DD] rounded-xl p-5 space-y-4"
          >
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-semibold text-[#101828]">
                {editingId ? '编辑 Webhook 订阅' : '新建 Webhook 订阅'}
              </h3>
              <label className="inline-flex items-center gap-1.5 text-xs text-[#344054] cursor-pointer">
                <input
                  type="checkbox"
                  checked={enabled}
                  onChange={(e) => setEnabled(e.target.checked)}
                  className="rounded border-[#D0D5DD] text-[#1D4ED8]"
                />
                启用订阅
              </label>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">订阅名称</label>
                <input
                  required
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="如：OpenClaw 新信通知"
                  className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                />
              </div>
              <label className="block text-xs font-medium text-[#344054]">
                推送渠道
                <select
                  value={targetType}
                  onChange={(e) => {
                    setTargetType(e.target.value === 'scmax' ? 'scmax' : 'generic')
                    setSecretInput('')
                    setRotateSecret(false)
                  }}
                  className="mt-1 w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                >
                  <option value="generic">标准 Webhook（HMAC JSON）</option>
                  <option value="scmax">Server酱 Max（SCMax）</option>
                </select>
              </label>
              {isSCMax ? (
                <p className="text-xs text-[#667085] sm:col-span-2">
                  投递地址将从 SendKey 自动解析为 <code>https://&lt;uid&gt;.max.ft07.com/v1/send</code>。
                </p>
              ) : (
                <div>
                  <label className="block text-xs font-medium text-[#344054] mb-1">
                    目标 URL（仅允许 http/https，默认拦截云元数据与重定向）
                  </label>
                  <input
                    required
                    type="url"
                    value={url}
                    onChange={(e) => setUrl(e.target.value)}
                    placeholder="https://hooks.example.org/mailhub"
                    className="w-full px-2.5 py-1.5 text-sm font-mono border border-[#D0D5DD] rounded-lg"
                  />
                </div>
              )}
            </div>

            {/* Event Types */}
            <div>
              <label className="block text-xs font-medium text-[#344054] mb-1.5">订阅事件类型</label>
              <div className="grid grid-cols-1 sm:grid-cols-3 gap-2">
                {EVENT_OPTIONS.map((opt) => (
                  <label
                    key={opt.value}
                    className={`flex items-start gap-2 p-2 rounded-lg border text-xs cursor-pointer ${
                      events.includes(opt.value)
                        ? 'bg-blue-50/70 border-blue-300 text-[#101828]'
                        : 'bg-[#F7F8FA] border-[#E4E7EC] text-[#475467]'
                    }`}
                  >
                    <input
                      type="checkbox"
                      checked={events.includes(opt.value)}
                      onChange={() => setEvents((prev) => toggleInList(prev, opt.value))}
                      className="mt-0.5 rounded border-[#D0D5DD] text-[#1D4ED8]"
                    />
                    <span className="min-w-0">
                      <span className="font-mono font-medium block">{opt.label}</span>
                      <span className="text-[11px] text-[#667085]">{opt.desc}</span>
                    </span>
                  </label>
                ))}
              </div>
            </div>

            {/* Account Filter / Exclude & Folder / Keyword */}
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">
                  账号白名单（留空 = 全部个人邮箱）
                </label>
                <div className="flex flex-wrap gap-1.5 p-2 bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg min-h-[38px]">
                  {accounts.length === 0 ? (
                    <span className="text-[11px] text-[#667085]">暂无账号</span>
                  ) : (
                    accounts.map((a) => (
                      <label
                        key={a.id}
                        className="inline-flex items-center gap-1 px-2 py-0.5 text-[11px] bg-white border border-[#D0D5DD] rounded cursor-pointer"
                      >
                        <input
                          type="checkbox"
                          checked={accountFilter.includes(a.id)}
                          onChange={() => setAccountFilter((prev) => toggleInList(prev, a.id))}
                        />
                        <span>
                          {a.name}
                          {a.sensitivity === 'work' ? ' [work]' : ''}
                        </span>
                      </label>
                    ))
                  )}
                </div>
              </div>

              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">
                  排除账号列表（优先于白名单）
                </label>
                <div className="flex flex-wrap gap-1.5 p-2 bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg min-h-[38px]">
                  {accounts.length === 0 ? (
                    <span className="text-[11px] text-[#667085]">暂无账号</span>
                  ) : (
                    accounts.map((a) => (
                      <label
                        key={a.id}
                        className="inline-flex items-center gap-1 px-2 py-0.5 text-[11px] bg-white border border-[#D0D5DD] rounded cursor-pointer"
                      >
                        <input
                          type="checkbox"
                          checked={accountExclude.includes(a.id)}
                          onChange={() => setAccountExclude((prev) => toggleInList(prev, a.id))}
                        />
                        <span>{a.name}</span>
                      </label>
                    ))
                  )}
                </div>
              </div>
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-3 gap-3">
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">
                  处理文件夹过滤（逗号分隔，留空不限）
                </label>
                <input
                  value={folderFilterText}
                  onChange={(e) => setFolderFilterText(e.target.value)}
                  placeholder="如：Collect, QQMail 分类/财务"
                  className="w-full px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg"
                />
              </div>
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">
                  关键词过滤（匹配主题/发件人/收件人，逗号分隔）
                </label>
                <input
                  value={keywordFilter}
                  onChange={(e) => setKeywordFilter(e.target.value)}
                  placeholder="如：发票, invoice, 验证码"
                  className="w-full px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg"
                />
              </div>
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">个人邮箱正文级别</label>
                <select
                  value={bodyMode}
                  onChange={(e) =>
                    setBodyMode(e.target.value as 'full' | 'snippet_200' | 'metadata_only')
                  }
                  className="w-full px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg bg-white"
                >
                  <option value="snippet_200">snippet_200（前 200 字摘要 · 推荐）</option>
                  <option value="metadata_only">metadata_only（仅主题/发件人/时间）</option>
                  <option value="full">full（完整纯文本正文）</option>
                </select>
              </div>
            </div>

            {/* Work Account Protection Callout */}
            <div className="p-3.5 bg-red-50/70 border border-red-200 rounded-lg space-y-2.5">
              <div className="flex items-start gap-2">
                <ShieldAlert className="w-4 h-4 text-[#B91C1C] shrink-0 mt-0.5" />
                <div className="flex-1 space-y-1.5">
                  <label className="inline-flex items-center gap-2 text-xs font-semibold text-[#991B1B] cursor-pointer">
                    <input
                      type="checkbox"
                      checked={includeWorkAccounts}
                      onChange={(e) => setIncludeWorkAccounts(e.target.checked)}
                      className="rounded border-red-300 text-red-600"
                    />
                    允许推送工作邮箱（sensitivity=work）事件
                  </label>
                  <p className="text-[11px] text-[#7F1D1D]">
                    默认关闭！开启后仍默认强制以 <code className="font-mono">metadata_only</code>{' '}
                    仅推送主题、发件人、时间与账号元数据，避免企业邮件正文外泄。
                  </p>
                  {includeWorkAccounts && (
                    <div className="pt-1 max-w-sm">
                      <label className="block text-[11px] font-medium text-[#7F1D1D] mb-1">
                        工作邮箱脱敏策略（work_body_mode）
                      </label>
                      <select
                        value={workBodyMode}
                        onChange={(e) =>
                          setWorkBodyMode(
                            e.target.value as 'full' | 'snippet_200' | 'metadata_only',
                          )
                        }
                        className="w-full px-2.5 py-1.5 text-xs border border-red-300 rounded-lg bg-white"
                      >
                        <option value="metadata_only">metadata_only（默认强制脱敏 · 仅元数据）</option>
                        <option value="snippet_200">snippet_200（仅前 200 字摘要 · 谨慎开启）</option>
                        <option value="full">full（完整正文 · 关闭保护）</option>
                      </select>
                    </div>
                  )}
                </div>
              </div>
            </div>

            {/* Secret Input / Rotation */}
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 items-end">
              <label className="block text-xs font-medium text-[#344054]">
                {isSCMax
                  ? `SCMax SendKey${keepsSCMaxKey ? '（留空保持不变）' : ''}`
                  : `HMAC Secret${keepsHMACSecret ? '（留空保持不变）' : '（留空自动生成高熵密钥）'}`}
                <input
                  type="password"
                  required={isSCMax && !keepsSCMaxKey}
                  value={secretInput}
                  autoComplete="new-password"
                  onChange={(e) => setSecretInput(e.target.value)}
                  placeholder={isSCMax ? 'scx-<uid>-...' : 'whsec_...'}
                  className="mt-1 w-full px-2.5 py-1.5 text-xs font-mono border border-[#D0D5DD] rounded-lg"
                />
              </label>
              {isSCMax ? (
                <label className="block text-xs font-medium text-[#344054]">
                  默认标签（可选，最多 10 个）
                  <input
                    value={scmaxTags}
                    onChange={(e) => setSCMaxTags(e.target.value)}
                    placeholder="用逗号或 | 分隔"
                    className="mt-1 w-full px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg"
                  />
                </label>
              ) : keepsHMACSecret && (
                <label className="inline-flex items-center gap-2 text-xs text-[#344054] pb-1.5 cursor-pointer">
                  <input
                    type="checkbox"
                    checked={rotateSecret}
                    onChange={(e) => setRotateSecret(e.target.checked)}
                    className="rounded border-[#D0D5DD] text-[#1D4ED8]"
                  />
                  保存时重新生成并轮换随机 Secret
                </label>
              )}
            </div>

            <div className="flex justify-end gap-2 pt-2">
              <button
                type="button"
                onClick={() => setFormOpen(false)}
                className="px-3 py-1.5 text-xs font-medium text-[#344054] border border-[#D0D5DD] rounded-lg hover:bg-slate-50 cursor-pointer"
              >
                取消
              </button>
              <button
                type="submit"
                className="px-4 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
              >
                保存订阅
              </button>
            </div>
          </form>
        )}

        {/* Subscription Cards */}
        <div className="space-y-2.5">
          {webhooks.length === 0 ? (
            <div className="bg-white border border-[#E4E7EC] rounded-xl p-8 text-center">
              <Webhook className="w-7 h-7 mx-auto mb-2 text-[#98A2B3]" />
              <p className="text-sm font-medium text-[#344054]">尚未配置 Agent Webhook 订阅</p>
              <p className="text-xs text-[#667085] mt-1">
                添加 Webhook 后，新邮件本地落盘、分拣、移出线上、发送与认证告警将经 Outbox 可靠推送。
              </p>
            </div>
          ) : (
            webhooks.map((wh) => (
              <div
                key={wh.id}
                className="bg-white border border-[#E4E7EC] rounded-xl p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-3"
              >
                <div className="min-w-0 space-y-1.5">
                  <div className="flex items-center gap-2 flex-wrap">
                    <span
                      className={`w-2 h-2 rounded-full ${wh.enabled ? 'bg-emerald-500' : 'bg-slate-300'}`}
                    />
                    <span className="text-sm font-semibold text-[#101828]">{wh.name}</span>
                    <span className="px-1.5 py-0.5 text-[10px] font-mono bg-slate-100 text-[#475467] rounded">
                      {bodyModeLabel(wh.body_mode)}
                    </span>
                    {wh.include_work_accounts ? (
                      <span className="px-1.5 py-0.5 text-[10px] font-medium bg-amber-50 text-amber-800 border border-amber-200 rounded">
                        含工作邮箱 · {wh.work_body_mode}
                      </span>
                    ) : (
                      <span className="px-1.5 py-0.5 text-[10px] font-medium bg-emerald-50 text-emerald-700 border border-emerald-200 rounded">
                        已排除工作邮箱
                      </span>
                    )}
                    <span className="px-1.5 py-0.5 text-[10px] bg-slate-100 text-[#475467] rounded">
                      {wh.target_type === 'scmax' ? 'Server酱 Max' : 'Webhook'}
                    </span>
                    {wh.has_secret && (
                      <span className="px-1.5 py-0.5 text-[10px] bg-blue-50 text-[#1D4ED8] rounded">
                        {wh.target_type === 'scmax' ? 'SendKey 已加密' : 'HMAC 已加密'}
                      </span>
                    )}
                  </div>
                  <div className="text-xs font-mono text-[#475467] truncate" title={wh.url}>
                    {wh.url}
                  </div>
                  <div className="flex items-center flex-wrap gap-1.5 text-[11px] text-[#667085]">
                    {wh.events.map((ev) => (
                      <span
                        key={ev}
                        className="px-1.5 py-0.5 font-mono bg-[#F7F8FA] border border-[#E4E7EC] rounded text-[#344054]"
                      >
                        {ev}
                      </span>
                    ))}
                    {wh.target_type === 'scmax' && wh.scmax_tags.map((tag) => (
                      <span key={tag} className="px-1.5 py-0.5 bg-blue-50 text-[#1D4ED8] rounded">
                        {tag}
                      </span>
                    ))}
                    {wh.keyword_filter && (
                      <span>关键词：{wh.keyword_filter}</span>
                    )}
                    {wh.folder_filter.length > 0 && (
                      <span>处理夹：{wh.folder_filter.join(', ')}</span>
                    )}
                  </div>
                </div>

                <div className="flex items-center gap-1.5 shrink-0 flex-wrap">
                  <button
                    type="button"
                    disabled={testingId === wh.id}
                    onClick={() => void handleTest(wh)}
                    className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-[#1D4ED8] bg-blue-50 hover:bg-blue-100 border border-blue-200 rounded-lg cursor-pointer disabled:opacity-50"
                  >
                    <Send className="w-3.5 h-3.5" />
                    {testingId === wh.id ? '推送中...' : '测试推送'}
                  </button>
                  <button
                    type="button"
                    onClick={() => void handleToggleEnabled(wh)}
                    className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-[#344054] border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
                  >
                    <Play className="w-3 h-3" />
                    {wh.enabled ? '暂停' : '启用'}
                  </button>
                  <button
                    type="button"
                    onClick={() => openEdit(wh)}
                    className="px-2.5 py-1.5 text-xs text-[#344054] border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
                  >
                    编辑
                  </button>
                  <button
                    type="button"
                    onClick={() => void handleDelete(wh)}
                    className="p-1.5 text-[#667085] hover:text-[#B91C1C] hover:bg-red-50 rounded-lg cursor-pointer"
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
      <div className="space-y-3 pt-2 border-t border-[#E4E7EC]">
        <div className="flex items-center justify-between gap-3 flex-wrap">
          <div>
            <h2 className="text-sm font-semibold text-[#101828]">
              投递日志与死信队列 ({deliveriesTotal})
            </h2>
            <p className="text-xs text-[#667085]">
              超过 6 次指数退避重试的投递将进入死信（dead_letter），可随时一键重放并保持原幂等 Event-ID。
            </p>
          </div>
          <div className="flex items-center gap-2 flex-wrap">
            <select
              value={filterSubId}
              onChange={(e) => {
                setFilterSubId(e.target.value)
                void loadDeliveries(filterStatus, e.target.value)
              }}
              className="px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg bg-white"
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
              className="px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg bg-white"
            >
              <option value="">全部状态</option>
              <option value="dead_letter">死信 (dead_letter)</option>
              <option value="failed">退避重试中 (failed)</option>
              <option value="delivered">已送达 (delivered)</option>
              <option value="pending">待投递 (pending)</option>
            </select>
            <button
              type="button"
              disabled={loadingDeliveries}
              onClick={() => void loadDeliveries(filterStatus, filterSubId)}
              className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-[#344054] bg-white border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
            >
              <RefreshCw className={`w-3.5 h-3.5 ${loadingDeliveries ? 'animate-spin' : ''}`} />
              刷新
            </button>
          </div>
        </div>

        <div className="bg-white border border-[#E4E7EC] rounded-xl overflow-hidden">
          {deliveries.length === 0 ? (
            <div className="p-8 text-center text-xs text-[#667085]">暂无符合条件的投递记录。</div>
          ) : (
            <div className="divide-y divide-[#F2F4F7]">
              {deliveries.map((d) => {
                const badge = deliveryStatusBadge(d.status)
                return (
                  <div
                    key={d.id}
                    className="px-4 py-3 flex flex-col sm:flex-row sm:items-center justify-between gap-2.5 text-xs"
                  >
                    <div className="min-w-0 space-y-1">
                      <div className="flex items-center gap-2 flex-wrap">
                        <span className={`px-1.5 py-0.5 text-[10px] font-medium border rounded ${badge.cls}`}>
                          {badge.label}
                        </span>
                        <span className="font-mono font-medium text-[#101828]">{d.event_type}</span>
                        <span className="text-[#475467]">{d.subscription_name || d.subscription_id}</span>
                        {d.account_name && (
                          <span className="px-1.5 py-0.5 text-[10px] bg-slate-100 text-[#475467] rounded">
                            {d.account_name}
                          </span>
                        )}
                        <span className="text-[11px] text-[#667085] tabular-nums">
                          尝试 {d.attempts} 次{d.last_status_code > 0 ? ` · HTTP ${d.last_status_code}` : ''}
                        </span>
                      </div>
                      <div className="text-[11px] text-[#667085] flex items-center gap-3 flex-wrap">
                        <span className="font-mono">{d.event_id}</span>
                        <span>创建：{formatFullDateTime(d.created_at)}</span>
                        {d.delivered_at && <span>送达：{formatFullDateTime(d.delivered_at)}</span>}
                        {d.next_retry_at && d.status === 'failed' && (
                          <span>下次重试：{formatFullDateTime(d.next_retry_at)}</span>
                        )}
                      </div>
                      {(d.last_error || d.last_response_body) && (
                        <div className="text-[11px] text-[#B91C1C] font-mono break-all bg-red-50/60 px-2 py-1 rounded">
                          {d.last_error}
                          {d.last_response_body ? ` — ${d.last_response_body.slice(0, 180)}` : ''}
                        </div>
                      )}
                    </div>

                    <button
                      type="button"
                      disabled={replayingId === d.id || d.status === 'delivering'}
                      onClick={() => void handleReplay(d)}
                      className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-[#344054] bg-white border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer disabled:opacity-50 shrink-0"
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
