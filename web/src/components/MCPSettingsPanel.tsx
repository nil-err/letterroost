import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react'
import {
  AlertTriangle,
  Ban,
  Check,
  ChevronDown,
  ChevronRight,
  Copy,
  KeyRound,
  Lock,
  Plus,
  RefreshCw,
  ShieldCheck,
  Terminal,
  X,
} from '../icons'
import { api, ApiError } from '../api'
import type { AccountDTO, MCPAuditLogDTO, MCPSecurityPolicy, MCPTokenDTO } from '../types'
import { formatShortDate, isLegacyTokenPrefix } from '../securityHelpers'
import { formatFullDateTime } from '../utils'

interface MCPSettingsPanelProps {
  accounts: AccountDTO[]
  onNotify: (msg: string, isError?: boolean) => void
}

const SCOPE_OPTIONS: { value: string; label: string; desc: string; danger?: boolean }[] = [
  { value: 'read', label: '只读查询 (read)', desc: '列出邮箱与文件夹、检索和阅读邮件及附件' },
  { value: 'organize', label: '整理归档 (organize)', desc: '复制到文件夹、标记已读/星标、移出线上收件箱' },
  { value: 'draft', label: '创建草稿 (draft)', desc: 'AI 仅建草稿，需人工确认后发出' },
  {
    value: 'send',
    label: '受控发信 (send)',
    desc: '仅限个人邮箱，且必须经人工在草稿箱逐封批准；工作邮箱永久锁定不可直发',
    danger: true,
  },
]

function outcomeBadge(outcome: string): { label: string; cls: string } {
  switch (outcome) {
    case 'succeeded':
    case 'allowed':
      return { label: '成功', cls: 'bg-ds-success-soft text-ds-success border-ds-success/25' }
    case 'deduplicated':
      return { label: '已去重', cls: 'bg-ds-brand-soft text-ds-brand border-ds-brand/25' }
    case 'denied':
      return { label: '已拦截', cls: 'bg-ds-danger-soft text-ds-danger border-ds-danger/25' }
    default:
      return { label: '异常', cls: 'bg-ds-warning-soft text-ds-warning border-ds-warning/25' }
  }
}

function tokenStatusBadge(status: string): { label: string; cls: string } {
  switch (status) {
    case 'active':
      return { label: '启用中', cls: 'bg-ds-success-soft text-ds-success border-ds-success/25' }
    case 'revoked':
      return { label: '已吊销', cls: 'bg-ds-danger-soft text-ds-danger border-ds-danger/25' }
    default:
      return { label: '已过期', cls: 'bg-ds-subtle text-ds-ink-secondary border-ds-border' }
  }
}

export function MCPSettingsPanel({ accounts, onNotify }: MCPSettingsPanelProps) {
  const [tokens, setTokens] = useState<MCPTokenDTO[]>([])
  const [policy, setPolicy] = useState<MCPSecurityPolicy>({
    work_accounts_block_mcp_send: true,
    draft_first_default: true,
    require_human_approval_token: true,
  })
  const [logs, setLogs] = useState<MCPAuditLogDTO[]>([])
  const [logsTotal, setLogsTotal] = useState(0)
  const [loading, setLoading] = useState(true)
  const [loadingLogs, setLoadingLogs] = useState(false)
  const [showClientJson, setShowClientJson] = useState(false)
  const [showAuditLogs, setShowAuditLogs] = useState(false)

  // Audit log filters
  const [filterTokenId, setFilterTokenId] = useState('')
  const [filterOutcome, setFilterOutcome] = useState('')
  const [filterTool, setFilterTool] = useState('')

  // One-time revealed PAT modal
  const [createdPAT, setCreatedPAT] = useState<{ name: string; token: string } | null>(null)
  const [copiedKey, setCopiedKey] = useState<string>('')

  // Revoke confirmation modal
  const [revokingTarget, setRevokingTarget] = useState<MCPTokenDTO | null>(null)
  const [revokingBusy, setRevokingBusy] = useState(false)

  // New PAT form
  const [formOpen, setFormOpen] = useState(false)
  const [limitsOpen, setLimitsOpen] = useState(false)
  const [creatingPAT, setCreatingPAT] = useState(false)
  const [patName, setPatName] = useState('')
  const [scopes, setScopes] = useState<string[]>(['read', 'organize', 'draft'])
  const [accountScopes, setAccountScopes] = useState<string[]>([])
  const [expiresInDays, setExpiresInDays] = useState<string>('90')
  const [rateHour, setRateHour] = useState(20)
  const [rateDay, setRateDay] = useState(50)
  const [maxRcpt, setMaxRcpt] = useState(20)

  const mcpEndpointUrl = useMemo(() => {
    try {
      return new URL('./mcp', window.location.href).href
    } catch {
      return '/mcp'
    }
  }, [])

  const clientConfigSnippet = useMemo(
    () =>
      JSON.stringify(
        {
          mcpServers: {
            letterroost: {
              type: 'streamable-http',
              url: mcpEndpointUrl,
              headers: {
                Authorization: `Bearer ${createdPAT?.token || '<YOUR_LR_PAT_TOKEN>'}`,
              },
            },
          },
        },
        null,
        2,
      ),
    [mcpEndpointUrl, createdPAT],
  )

  const accountNameById = useMemo(() => {
    const m: Record<string, string> = {}
    for (const a of accounts) {
      m[a.id] = a.name
    }
    return m
  }, [accounts])

  const loadLogs = useCallback(
    async (tokId: string, outVal: string, toolVal: string) => {
      setLoadingLogs(true)
      try {
        const res = await api.listMCPAuditLogs({
          token_id: tokId || undefined,
          outcome: outVal || undefined,
          tool_name: toolVal.trim() || undefined,
          limit: 50,
          offset: 0,
        })
        setLogs(res.logs)
        setLogsTotal(res.total)
      } catch (err) {
        onNotify(err instanceof ApiError ? err.message : '加载审计日志失败', true)
      } finally {
        setLoadingLogs(false)
      }
    },
    [onNotify],
  )

  const refreshAll = useCallback(async () => {
    setLoading(true)
    try {
      const [tokRes, logRes] = await Promise.all([
        api.listMCPTokens(),
        api.listMCPAuditLogs({
          token_id: filterTokenId || undefined,
          outcome: filterOutcome || undefined,
          tool_name: filterTool.trim() || undefined,
          limit: 50,
          offset: 0,
        }),
      ])
      setTokens(tokRes.tokens)
      if (tokRes.security_policy) {
        setPolicy(tokRes.security_policy)
      }
      setLogs(logRes.logs)
      setLogsTotal(logRes.total)
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '加载 API 令牌配置失败', true)
    } finally {
      setLoading(false)
    }
  }, [filterTokenId, filterOutcome, filterTool, onNotify])

  useEffect(() => {
    void refreshAll()
  }, [refreshAll])

  const copyText = async (key: string, text: string, label: string) => {
    try {
      await navigator.clipboard.writeText(text)
      setCopiedKey(key)
      onNotify(`已复制${label}`)
      setTimeout(() => setCopiedKey((cur) => (cur === key ? '' : cur)), 2000)
    } catch {
      onNotify('复制失败，请手动复制', true)
    }
  }

  const toggleItem = (list: string[], val: string): string[] =>
    list.includes(val) ? list.filter((x) => x !== val) : [...list, val]

  const openCreateForm = () => {
    setPatName('')
    setScopes(['read', 'organize', 'draft'])
    setAccountScopes([])
    setExpiresInDays('90')
    setRateHour(20)
    setRateDay(50)
    setMaxRcpt(20)
    setLimitsOpen(false)
    setFormOpen(true)
  }

  const submitCreatePAT = async (e: FormEvent) => {
    e.preventDefault()
    if (scopes.length === 0) {
      onNotify('请至少勾选一项权限', true)
      return
    }
    const payload: Record<string, unknown> = {
      name: patName.trim(),
      scopes,
      account_scopes: accountScopes,
      rate_limit_per_hour: Number(rateHour) || 20,
      rate_limit_per_day: Number(rateDay) || 50,
      max_recipients_per_message: Number(maxRcpt) || 20,
    }
    const days = Number(expiresInDays)
    if (days > 0) {
      payload.expires_in_days = days
    }

    setCreatingPAT(true)
    try {
      const res = await api.createMCPToken(payload)
      setCreatedPAT({ name: res.token.name, token: res.plaintext_token })
      setFormOpen(false)
      onNotify(`已创建令牌「${res.token.name}」（明文仅展示一次）`)
      await refreshAll()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '创建令牌失败', true)
    } finally {
      setCreatingPAT(false)
    }
  }

  const confirmRevoke = async () => {
    if (!revokingTarget || revokingBusy) return
    setRevokingBusy(true)
    try {
      await api.revokeMCPToken(revokingTarget.id)
      onNotify(`已吊销令牌「${revokingTarget.name}」`)
      setRevokingTarget(null)
      await refreshAll()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '吊销令牌失败', true)
    } finally {
      setRevokingBusy(false)
    }
  }

  if (loading && tokens.length === 0) {
    return <div className="text-xs text-ds-ink-secondary py-6 text-center">加载 API 令牌与集成配置中...</div>
  }

  return (
    <div className="space-y-4">
      {/* Header + Create Button */}
      <div className="flex items-center justify-between gap-3 flex-wrap">
        <div>
          <h2 className="text-sm font-semibold text-ds-ink tabular-nums">
            API 令牌与集成 ({tokens.length})
          </h2>
          <p className="text-xs text-ds-ink-secondary mt-0.5">
            统一管理 MCP / 只读集成个人访问令牌（新签发前缀 <code className="font-mono">lr_pat_</code>，兼容存量 <code className="font-mono">mh_pat_</code>）。
          </p>
        </div>
        <div className="flex items-center gap-2 flex-wrap">
          <button
            type="button"
            onClick={() => void copyText('url', mcpEndpointUrl, 'MCP 接入地址')}
            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            {copiedKey === 'url' ? <Check className="w-3.5 h-3.5" /> : <Terminal className="w-3.5 h-3.5 text-ds-brand" />}
            {copiedKey === 'url' ? '已复制 MCP 地址' : '复制 MCP 地址'}
          </button>
          <button
            type="button"
            onClick={() => setShowClientJson((v) => !v)}
            className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-brand bg-ds-brand-soft hover:bg-ds-subtle border border-ds-brand/30 rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            {showClientJson ? <ChevronDown className="w-3.5 h-3.5" /> : <ChevronRight className="w-3.5 h-3.5" />}
            客户端配置示例
          </button>
          <button
            type="button"
            onClick={openCreateForm}
            className="inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            <Plus className="w-3.5 h-3.5" />
            创建令牌
          </button>
        </div>
      </div>

      {/* Static Security Redline Banner */}
      <div
        data-testid="mcp-work-redline"
        className="bg-ds-danger-soft/70 border border-ds-danger/25 rounded-[var(--ds-radius-md)] px-3.5 py-2.5 flex flex-col sm:flex-row sm:items-center justify-between gap-2"
      >
        <div className="flex items-center gap-2 text-xs font-semibold text-ds-danger">
          <Lock className="w-3.5 h-3.5 shrink-0" />
          <span>
            {policy.work_accounts_block_mcp_send
              ? '安全红线已锁定：工作邮箱禁止 AI 发信'
              : '工作邮箱直发保护未开启'}
          </span>
        </div>
        <div className="flex items-center gap-1.5 text-[11px] text-ds-ink-secondary">
          <ShieldCheck className="w-3.5 h-3.5 text-ds-brand shrink-0" />
          <span>AI 仅建草稿，个人邮箱外发亦须经人工在草稿箱逐封签发一次性审批令牌。</span>
        </div>
      </div>

      {showClientJson && (
        <div className="p-3.5 space-y-2 bg-ds-subtle rounded-[var(--ds-radius-md)] border border-ds-border">
          <div className="flex items-center justify-between gap-2 text-xs text-ds-ink-secondary">
            <code className="font-mono truncate">{mcpEndpointUrl}</code>
            <button
              type="button"
              onClick={() => void copyText('cfg', clientConfigSnippet, '客户端配置 JSON')}
              className="inline-flex items-center gap-1 px-2 py-1 text-[11px] font-medium text-ds-brand hover:bg-ds-brand-soft rounded-[var(--ds-radius-xs)] cursor-pointer shrink-0"
            >
              {copiedKey === 'cfg' ? <Check className="w-3 h-3" /> : <Copy className="w-3 h-3" />}
              {copiedKey === 'cfg' ? '已复制' : '复制 JSON'}
            </button>
          </div>
          <pre className="p-3 bg-ds-surface border border-ds-border text-ds-ink text-[11px] font-mono rounded-[var(--ds-radius-sm)] overflow-x-auto leading-relaxed">
            {clientConfigSnippet}
          </pre>
        </div>
      )}

      {/* Create PAT Form */}
      {formOpen && (
        <form
          onSubmit={submitCreatePAT}
          className="bg-ds-subtle/50 border border-ds-border-strong rounded-[var(--ds-radius-lg)] p-4 space-y-4"
        >
          <div className="flex items-center justify-between gap-2">
            <h3 className="text-sm font-semibold text-ds-ink">创建 API / MCP 接入令牌</h3>
            <button
              type="button"
              onClick={() => setFormOpen(false)}
              className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
            >
              <X className="w-4 h-4" />
            </button>
          </div>

          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div>
              <label className="block text-xs font-medium text-ds-ink-secondary mb-1">令牌名称</label>
              <input
                required
                value={patName}
                onChange={(e) => setPatName(e.target.value)}
                placeholder="如：日常整理助理 / 账单同步脚本"
                className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
              />
            </div>
            <div>
              <label className="block text-xs font-medium text-ds-ink-secondary mb-1">有效期</label>
              <select
                value={expiresInDays}
                onChange={(e) => setExpiresInDays(e.target.value)}
                className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
              >
                <option value="30">30 天</option>
                <option value="90">90 天（推荐）</option>
                <option value="365">365 天</option>
                <option value="0">永不过期</option>
              </select>
            </div>
          </div>

          <div>
            <label className="block text-xs font-medium text-ds-ink-secondary mb-1.5">最小权限范围（默认不含发信）</label>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
              {SCOPE_OPTIONS.map((opt) => (
                <label
                  key={opt.value}
                  className={`flex items-start gap-2 p-2.5 rounded-[var(--ds-radius-sm)] border text-xs cursor-pointer ${
                    scopes.includes(opt.value)
                      ? opt.danger
                        ? 'bg-ds-danger-soft border-ds-danger/30 text-ds-danger'
                        : 'bg-ds-brand-soft border-ds-brand/30 text-ds-ink'
                      : 'bg-ds-surface border-ds-border-strong text-ds-ink-secondary'
                  }`}
                >
                  <input
                    type="checkbox"
                    checked={scopes.includes(opt.value)}
                    onChange={() => setScopes((prev) => toggleItem(prev, opt.value))}
                    className="mt-0.5 rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                  />
                  <span>
                    <span className="font-medium block">{opt.label}</span>
                    <span className="text-[11px] opacity-85">{opt.desc}</span>
                  </span>
                </label>
              ))}
            </div>
          </div>

          <div>
            <label className="block text-xs font-medium text-ds-ink-secondary mb-1">
              可访问邮箱范围（不选则默认全部邮箱）
            </label>
            <div className="flex flex-wrap gap-1.5">
              {accounts.length === 0 ? (
                <span className="text-[11px] text-ds-ink-secondary">暂无已配置邮箱</span>
              ) : (
                accounts.map((a) => (
                  <label
                    key={a.id}
                    className="inline-flex items-center gap-1.5 px-2.5 py-1 text-xs bg-ds-surface text-ds-ink border border-ds-border rounded-[var(--ds-radius-xs)] cursor-pointer"
                  >
                    <input
                      type="checkbox"
                      checked={accountScopes.includes(a.id)}
                      onChange={() => setAccountScopes((prev) => toggleItem(prev, a.id))}
                      className="accent-[var(--ds-brand-fill)]"
                    />
                    <span>{a.name}</span>
                    {a.sensitivity === 'work' && (
                      <span className="px-1 py-0.5 text-[10px] bg-ds-danger-soft text-ds-danger rounded-[var(--ds-radius-xs)]">工作</span>
                    )}
                  </label>
                ))
              )}
            </div>
          </div>

          <div className="pt-2 border-t border-ds-border">
            <button
              type="button"
              onClick={() => setLimitsOpen((v) => !v)}
              className="inline-flex items-center gap-1 text-xs font-medium text-ds-ink-secondary hover:text-ds-ink cursor-pointer"
            >
              {limitsOpen ? <ChevronDown className="w-3.5 h-3.5" /> : <ChevronRight className="w-3.5 h-3.5" />}
              发信频控上限（默认 20/时 · 50/日 · ≤20 人/封）
            </button>
            {limitsOpen && (
              <div className="mt-3 grid grid-cols-3 gap-3">
                <div>
                  <label className="block text-xs font-medium text-ds-ink-secondary mb-1">每小时上限</label>
                  <input
                    type="number"
                    min={1}
                    value={rateHour}
                    onChange={(e) => setRateHour(Number(e.target.value))}
                    className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] tabular-nums"
                  />
                </div>
                <div>
                  <label className="block text-xs font-medium text-ds-ink-secondary mb-1">每日上限</label>
                  <input
                    type="number"
                    min={1}
                    value={rateDay}
                    onChange={(e) => setRateDay(Number(e.target.value))}
                    className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] tabular-nums"
                  />
                </div>
                <div>
                  <label className="block text-xs font-medium text-ds-ink-secondary mb-1">单封收件人上限</label>
                  <input
                    type="number"
                    min={1}
                    value={maxRcpt}
                    onChange={(e) => setMaxRcpt(Number(e.target.value))}
                    className="w-full px-2.5 py-1.5 text-sm bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] tabular-nums"
                  />
                </div>
              </div>
            )}
          </div>

          <div className="flex justify-end gap-2 pt-2 border-t border-ds-border">
            <button
              type="button"
              disabled={creatingPAT}
              onClick={() => setFormOpen(false)}
              className="px-3 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] hover:bg-ds-subtle cursor-pointer"
            >
              取消
            </button>
            <button
              type="submit"
              disabled={creatingPAT}
              className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              {creatingPAT ? '正在生成...' : '生成令牌'}
            </button>
          </div>
        </form>
      )}

      {/* Unified Token Card List */}
      <div className="border border-ds-border rounded-[var(--ds-radius-lg)] divide-y divide-ds-border overflow-hidden bg-ds-surface">
        {tokens.length === 0 ? (
          <div className="p-7 text-center">
            <KeyRound className="w-6 h-6 mx-auto mb-2 text-ds-ink-tertiary" />
            <p className="text-sm font-medium text-ds-ink">尚未创建 API 接入令牌</p>
            <p className="text-xs text-ds-ink-secondary mt-1">
              按最小权限原则创建令牌后，即可安全接入 MCP AI 客户端或自动化同步脚本。
            </p>
          </div>
        ) : (
          tokens.map((tok) => {
            const st = tokenStatusBadge(tok.status)
            const legacy = isLegacyTokenPrefix(tok)
            return (
              <div
                key={tok.id}
                data-testid={`token-card-${tok.id}`}
                className="p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-3"
              >
                <div className="min-w-0 space-y-1.5">
                  {/* Row 1: Name + Status + Legacy Prefix Badge */}
                  <div className="flex items-center gap-2 flex-wrap">
                    <span className="text-sm font-semibold text-ds-ink">{tok.name}</span>
                    <span
                      className={`px-2 py-0.5 text-[11px] font-medium border rounded-[var(--ds-radius-pill)] ${st.cls}`}
                    >
                      {st.label}
                    </span>
                    {legacy && (
                      <span
                        data-testid={`token-legacy-badge-${tok.id}`}
                        className="px-2 py-0.5 text-[11px] font-medium bg-ds-warning-soft text-ds-warning border border-ds-warning/30 rounded-[var(--ds-radius-pill)]"
                        title="存量 mh_pat_ 令牌继续平滑兼容工作，新建令牌将统一使用 lr_pat_ 前缀"
                      >
                        旧前缀兼容
                      </span>
                    )}
                  </div>

                  {/* Row 2: Masked Prefix + Scope Pills */}
                  <div className="flex items-center flex-wrap gap-1.5">
                    <code className="px-1.5 py-0.5 text-[11px] font-mono tabular-nums bg-ds-subtle text-ds-ink rounded-[var(--ds-radius-xs)] border border-ds-border">
                      {tok.token_prefix}…
                    </code>
                    {tok.scopes.map((sc) => (
                      <span
                        key={sc}
                        className={`px-2 py-0.5 text-[11px] font-mono rounded-[var(--ds-radius-pill)] border ${
                          sc === 'send'
                            ? 'bg-ds-danger-soft text-ds-danger border-ds-danger/25'
                            : 'bg-ds-brand-soft text-ds-brand border-ds-brand/25'
                        }`}
                      >
                        {sc}
                      </span>
                    ))}
                    <span className="text-[11px] text-ds-ink-secondary ml-0.5">
                      邮箱范围：
                      {tok.account_scopes.length === 0
                        ? '全部邮箱'
                        : tok.account_scopes.map((id) => accountNameById[id] || id).join(', ')}
                    </span>
                  </div>

                  {/* Row 3: Tabular Timestamps */}
                  <div className="text-[11px] text-ds-ink-secondary flex items-center flex-wrap gap-x-2 gap-y-0.5 tabular-nums">
                    <span>创建于 {formatShortDate(tok.created_at)}</span>
                    <span aria-hidden="true">·</span>
                    <span>
                      最后使用 {tok.last_used_at ? formatFullDateTime(tok.last_used_at) : '尚未使用'}
                    </span>
                    <span aria-hidden="true">·</span>
                    <span>过期日 {tok.expires_at ? formatShortDate(tok.expires_at) : '永不过期'}</span>
                  </div>
                </div>

                <div className="shrink-0">
                  {tok.status === 'active' && (
                    <button
                      type="button"
                      onClick={() => setRevokingTarget(tok)}
                      className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-danger bg-ds-danger-soft hover:bg-ds-subtle border border-ds-danger/30 rounded-[var(--ds-radius-sm)] cursor-pointer"
                    >
                      <Ban className="w-3.5 h-3.5" />
                      吊销
                    </button>
                  )}
                </div>
              </div>
            )
          })
        )}
      </div>

      {/* Collapsible MCP Audit Logs */}
      <div className="pt-2 border-t border-ds-border space-y-3">
        <div className="flex items-center justify-between gap-2 flex-wrap">
          <button
            type="button"
            onClick={() => setShowAuditLogs((v) => !v)}
            className="inline-flex items-center gap-1.5 text-xs font-semibold text-ds-ink hover:text-ds-brand cursor-pointer tabular-nums"
          >
            {showAuditLogs ? <ChevronDown className="w-4 h-4" /> : <ChevronRight className="w-4 h-4" />}
            MCP / 集成调用审计日志 ({logsTotal})
          </button>
          {showAuditLogs && (
            <div className="flex items-center gap-2 flex-wrap">
              <select
                value={filterTokenId}
                onChange={(e) => {
                  setFilterTokenId(e.target.value)
                  void loadLogs(e.target.value, filterOutcome, filterTool)
                }}
                className="px-2 py-1 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
              >
                <option value="">全部令牌</option>
                {tokens.map((t) => (
                  <option key={t.id} value={t.id}>
                    {t.name}
                  </option>
                ))}
              </select>
              <select
                value={filterOutcome}
                onChange={(e) => {
                  setFilterOutcome(e.target.value)
                  void loadLogs(filterTokenId, e.target.value, filterTool)
                }}
                className="px-2 py-1 text-xs bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
              >
                <option value="">全部结果</option>
                <option value="succeeded">成功</option>
                <option value="denied">已拦截</option>
                <option value="error">异常</option>
                <option value="deduplicated">已去重</option>
              </select>
              <input
                value={filterTool}
                onChange={(e) => setFilterTool(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') {
                    void loadLogs(filterTokenId, filterOutcome, filterTool)
                  }
                }}
                placeholder="筛选工具名..."
                className="w-32 px-2 py-1 text-xs bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
              />
              <button
                type="button"
                disabled={loadingLogs}
                onClick={() => void loadLogs(filterTokenId, filterOutcome, filterTool)}
                className="inline-flex items-center gap-1 px-2 py-1 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
              >
                <RefreshCw className={`w-3.5 h-3.5 ${loadingLogs ? 'animate-spin' : ''}`} />
                刷新
              </button>
            </div>
          )}
        </div>

        {showAuditLogs && (
          <div className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] overflow-hidden">
            {logs.length === 0 ? (
              <div className="p-6 text-center text-xs text-ds-ink-secondary">暂无审计记录。</div>
            ) : (
              <div className="divide-y divide-ds-border">
                {logs.map((log) => {
                  const badge = outcomeBadge(log.outcome)
                  return (
                    <div key={log.id} className="px-4 py-3 text-xs space-y-1">
                      <div className="flex items-center justify-between gap-2 flex-wrap">
                        <div className="flex items-center gap-2 flex-wrap">
                          <span className={`px-1.5 py-0.5 text-[10px] font-medium border rounded-[var(--ds-radius-xs)] ${badge.cls}`}>
                            {badge.label}
                          </span>
                          <span className="font-mono font-semibold text-ds-ink">{log.tool_name}</span>
                          <span className="text-ds-ink-secondary">{log.token_name || log.token_id}</span>
                          {log.account_name && (
                            <span className="px-1.5 py-0.5 text-[10px] bg-ds-subtle text-ds-ink-secondary rounded-[var(--ds-radius-xs)]">
                              {log.account_name}
                            </span>
                          )}
                        </div>
                        <span className="text-[11px] text-ds-ink-tertiary tabular-nums">
                          {formatFullDateTime(log.created_at)}
                        </span>
                      </div>
                      {log.args_summary_json && log.args_summary_json !== '{}' && (
                        <div className="text-[11px] font-mono text-ds-ink-secondary break-all">
                          {log.args_summary_json}
                        </div>
                      )}
                      {log.error_message && (
                        <div className="text-[11px] text-ds-danger bg-ds-danger-soft px-2 py-1 rounded-[var(--ds-radius-xs)] break-all">
                          {log.error_message}
                        </div>
                      )}
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        )}
      </div>

      {/* One-time Created PAT Plaintext Modal (14px radius) */}
      {createdPAT && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="created-pat-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
        >
          <div
            data-testid="created-pat-modal"
            className="w-full max-w-lg bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between gap-2">
              <h3 id="created-pat-title" className="text-sm font-semibold text-ds-ink">
                令牌「{createdPAT.name}」已创建
              </h3>
              <button
                type="button"
                onClick={() => setCreatedPAT(null)}
                aria-label="关闭令牌弹窗"
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <div className="p-5 space-y-4">
              <div className="flex items-start gap-2 text-xs text-ds-warning bg-ds-warning-soft border border-ds-warning/30 rounded-[var(--ds-radius-md)] px-3 py-2.5">
                <AlertTriangle className="w-4 h-4 shrink-0 mt-0.5" />
                <span>明文令牌仅显示这一次，关闭后服务端不会再次回显；请立即复制并妥善保存。</span>
              </div>

              <div className="flex items-center gap-2">
                <code className="flex-1 px-3 py-2 bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] text-xs font-mono text-ds-ink break-all select-all">
                  {createdPAT.token}
                </code>
                <button
                  type="button"
                  onClick={() => void copyText('pat', createdPAT.token, 'API 令牌')}
                  className="inline-flex items-center gap-1 px-3 py-2 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer shrink-0"
                >
                  {copiedKey === 'pat' ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
                  {copiedKey === 'pat' ? '已复制' : '复制'}
                </button>
              </div>

              <div className="flex justify-end pt-1">
                <button
                  type="button"
                  onClick={() => setCreatedPAT(null)}
                  className="px-4 py-2 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  我已妥善保存
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Revoke PAT Three-Element Confirmation Modal */}
      {revokingTarget && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="revoke-pat-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
          onClick={() => {
            if (!revokingBusy) setRevokingTarget(null)
          }}
        >
          <div
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between">
              <h3 id="revoke-pat-title" className="text-sm font-semibold text-ds-ink">
                确认吊销 API 令牌
              </h3>
              <button
                type="button"
                disabled={revokingBusy}
                onClick={() => setRevokingTarget(null)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <div className="p-5 space-y-3 text-xs text-ds-ink-secondary leading-relaxed">
              <p>
                <strong className="text-ds-ink">操作对象：</strong>
                令牌「{revokingTarget.name}」（<code className="font-mono text-ds-ink">{revokingTarget.token_prefix}…</code>）
              </p>
              <p>
                <strong className="text-ds-danger">不可逆后果：</strong>
                吊销后立即生效且不可恢复，使用该令牌的所有 MCP 客户端与脚本将立刻收到认证拒绝。
              </p>
              <p>
                <strong className="text-ds-ink">留存说明：</strong>
                历史调用审计日志与所有本地邮件归档均保留完好。
              </p>
              <div className="flex justify-end gap-2 pt-3 border-t border-ds-border">
                <button
                  type="button"
                  disabled={revokingBusy}
                  onClick={() => setRevokingTarget(null)}
                  className="px-3.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="button"
                  disabled={revokingBusy}
                  onClick={() => void confirmRevoke()}
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-danger-fill hover:opacity-90 disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {revokingBusy ? '正在吊销...' : '确认吊销'}
                </button>
              </div>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
