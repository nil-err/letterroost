import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react'
import {
  AlertTriangle,
  Ban,
  Check,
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
import { formatFullDateTime } from '../utils'

interface MCPSettingsPanelProps {
  accounts: AccountDTO[]
  onNotify: (msg: string, isError?: boolean) => void
}

const SCOPE_OPTIONS: { value: string; label: string; desc: string; danger?: boolean }[] = [
  { value: 'read', label: 'read', desc: '列出账号/文件夹、检索与阅读邮件/文本附件' },
  { value: 'organize', label: 'organize', desc: '加入/移除处理夹、移出线上入队、已读/星标' },
  { value: 'draft', label: 'draft', desc: '创建/更新草稿（默认 Draft-First，不直接外发）' },
  {
    value: 'send',
    label: 'send',
    desc: '受控外发（仅限个人邮箱，仍须 Web UI 人工审批令牌 + 频控，工作邮箱永久硬锁）',
    danger: true,
  },
]

function outcomeBadge(outcome: string): { label: string; cls: string } {
  switch (outcome) {
    case 'succeeded':
      return { label: '成功', cls: 'bg-emerald-50 text-emerald-700 border-emerald-200' }
    case 'deduplicated':
      return { label: '幂等复用', cls: 'bg-blue-50 text-[#1D4ED8] border-blue-200' }
    case 'denied':
      return { label: '已拦截', cls: 'bg-red-50 text-[#B91C1C] border-red-200' }
    default:
      return { label: '异常', cls: 'bg-amber-50 text-amber-800 border-amber-200' }
  }
}

function tokenStatusBadge(status: string): { label: string; cls: string } {
  switch (status) {
    case 'active':
      return { label: '启用中', cls: 'bg-emerald-50 text-emerald-700 border-emerald-200' }
    case 'revoked':
      return { label: '已撤销', cls: 'bg-red-50 text-[#B91C1C] border-red-200' }
    default:
      return { label: '已过期', cls: 'bg-amber-50 text-amber-800 border-amber-200' }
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

  // Audit log filters
  const [filterTokenId, setFilterTokenId] = useState('')
  const [filterOutcome, setFilterOutcome] = useState('')
  const [filterTool, setFilterTool] = useState('')

  // One-time revealed PAT modal/banner
  const [createdPAT, setCreatedPAT] = useState<{ name: string; token: string } | null>(null)
  const [copiedKey, setCopiedKey] = useState<string>('')

  // New PAT form
  const [formOpen, setFormOpen] = useState(false)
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
            mailhub: {
              type: 'streamable-http',
              url: mcpEndpointUrl,
              headers: {
                Authorization: `Bearer ${createdPAT?.token || '<YOUR_MH_PAT_TOKEN>'}`,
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
        onNotify(err instanceof ApiError ? err.message : '加载 MCP 审计日志失败', true)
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
      onNotify(err instanceof ApiError ? err.message : '加载 MCP 配置失败', true)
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
      onNotify('复制失败，请手动选中复制', true)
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
    setFormOpen(true)
  }

  const submitCreatePAT = async (e: FormEvent) => {
    e.preventDefault()
    if (scopes.length === 0) {
      onNotify('请至少勾选一个能力 Scope', true)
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

    try {
      const res = await api.createMCPToken(payload)
      setCreatedPAT({ name: res.token.name, token: res.plaintext_token })
      setFormOpen(false)
      onNotify(`已签发 Scoped PAT「${res.token.name}」（明文仅展示一次）`)
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '签发 PAT 失败', true)
    }
  }

  const handleRevoke = async (tok: MCPTokenDTO) => {
    if (!window.confirm(`确认撤销 PAT「${tok.name}」？撤销后所有使用该令牌的 Agent 将立即收到 401 拒绝。`)) {
      return
    }
    try {
      await api.revokeMCPToken(tok.id)
      onNotify(`已撤销 PAT「${tok.name}」`)
      await refreshAll()
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '撤销 PAT 失败', true)
    }
  }

  if (loading && tokens.length === 0) {
    return <div className="text-sm text-[#667085] py-12 text-center">加载 MCP 门禁配置中...</div>
  }

  return (
    <div className="space-y-6">
      {/* Hard-Lock Security Guardrails + Plug-and-Play Endpoint Config */}
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-4">
        <div className="bg-white border border-[#E4E7EC] rounded-xl p-4 space-y-3">
          <div className="flex items-center gap-2 text-sm font-semibold text-[#101828]">
            <ShieldCheck className="w-4 h-4 text-emerald-600" />
            安全门禁状态（系统硬锁）
          </div>
          <div className="space-y-2 text-xs">
            <div className="flex items-start gap-2 p-2.5 bg-red-50/70 border border-red-200 rounded-lg">
              <Lock className="w-3.5 h-3.5 text-[#B91C1C] shrink-0 mt-0.5" />
              <div>
                <div className="font-semibold text-[#991B1B]">
                  工作邮箱硬锁禁直发：
                  {policy.work_accounts_block_mcp_send ? '已强制锁定 (true)' : '关闭'}
                </div>
                <p className="text-[11px] text-[#7F1D1D] mt-0.5">
                  任何 MCP Token 均无法通过 <code className="font-mono">send_draft</code> 发送{' '}
                  <code className="font-mono">sensitivity=work</code> 账号邮件，仅允许创建草稿供人工在 Web UI 发送。
                </p>
              </div>
            </div>
            <div className="flex items-start gap-2 p-2.5 bg-blue-50/60 border border-blue-200 rounded-lg">
              <ShieldCheck className="w-3.5 h-3.5 text-[#1D4ED8] shrink-0 mt-0.5" />
              <div>
                <div className="font-semibold text-[#1E3A8A]">Draft-First + 人工一次性审批令牌</div>
                <p className="text-[11px] text-[#1E40AF] mt-0.5">
                  新建 PAT 默认不含 <code className="font-mono">send</code>；即使授予{' '}
                  <code className="font-mono">send</code>，外发个人邮件也必须先在草稿箱审阅并签发与内容摘要绑定的一次性{' '}
                  <code className="font-mono">approval_token</code>，修改草稿即自动作废。
                </p>
              </div>
            </div>
          </div>
        </div>

        <div className="bg-white border border-[#E4E7EC] rounded-xl p-4 space-y-2.5">
          <div className="flex items-center justify-between gap-2">
            <div className="flex items-center gap-2 text-sm font-semibold text-[#101828]">
              <Terminal className="w-4 h-4 text-[#1D4ED8]" />
              Streamable HTTP MCP 接入配置
            </div>
            <button
              type="button"
              onClick={() => void copyText('cfg', clientConfigSnippet, 'MCP 客户端配置 JSON')}
              className="inline-flex items-center gap-1 px-2 py-1 text-[11px] font-medium text-[#1D4ED8] bg-blue-50 hover:bg-blue-100 rounded cursor-pointer"
            >
              {copiedKey === 'cfg' ? <Check className="w-3 h-3" /> : <Copy className="w-3 h-3" />}
              {copiedKey === 'cfg' ? '已复制' : '复制配置'}
            </button>
          </div>
          <div className="flex items-center gap-2">
            <code className="flex-1 px-2.5 py-1.5 text-xs font-mono bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg truncate">
              {mcpEndpointUrl}
            </code>
            <button
              type="button"
              onClick={() => void copyText('url', mcpEndpointUrl, 'MCP Endpoint URL')}
              className="px-2.5 py-1.5 text-xs text-[#344054] border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer shrink-0"
            >
              {copiedKey === 'url' ? '已复制' : '复制 URL'}
            </button>
          </div>
          <pre className="p-2.5 bg-slate-900 text-slate-100 text-[11px] font-mono rounded-lg overflow-x-auto leading-relaxed">
            {clientConfigSnippet}
          </pre>
        </div>
      </div>

      {/* One-time PAT Plaintext Display */}
      {createdPAT && (
        <div className="bg-amber-50 border border-amber-300 rounded-xl p-4 space-y-2">
          <div className="flex items-start justify-between gap-2">
            <div className="flex items-center gap-2 text-xs font-semibold text-amber-900">
              <AlertTriangle className="w-4 h-4 text-amber-600 shrink-0" />
              <span>
                Scoped PAT「{createdPAT.name}」已签发 — 明文令牌仅展示这一次，数据库仅存 SHA-256 哈希
              </span>
            </div>
            <button
              type="button"
              onClick={() => setCreatedPAT(null)}
              className="p-0.5 text-amber-800 hover:bg-amber-100 rounded cursor-pointer"
            >
              <X className="w-4 h-4" />
            </button>
          </div>
          <div className="flex items-center gap-2">
            <code className="flex-1 px-3 py-1.5 bg-white border border-amber-200 rounded-lg text-xs font-mono text-[#101828] break-all">
              {createdPAT.token}
            </code>
            <button
              type="button"
              onClick={() => void copyText('pat', createdPAT.token, '明文 PAT')}
              className="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer shrink-0"
            >
              {copiedKey === 'pat' ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
              {copiedKey === 'pat' ? '已复制' : '复制 PAT'}
            </button>
          </div>
        </div>
      )}

      {/* PAT Management */}
      <div className="space-y-3">
        <div className="flex items-center justify-between gap-3 flex-wrap">
          <div>
            <h2 className="text-sm font-semibold text-[#101828]">Scoped PAT 令牌管理 ({tokens.length})</h2>
            <p className="text-xs text-[#667085] mt-0.5">
              按「能力 Scope × 授权账号范围」二维隔离，所有调用记录均写入全量审计日志。
            </p>
          </div>
          <button
            type="button"
            onClick={openCreateForm}
            className="inline-flex items-center gap-1.5 px-3 py-2 text-xs font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 rounded-lg cursor-pointer"
          >
            <Plus className="w-4 h-4" />
            签发 Scoped PAT
          </button>
        </div>

        {formOpen && (
          <form
            onSubmit={submitCreatePAT}
            className="bg-white border border-[#D0D5DD] rounded-xl p-5 space-y-4"
          >
            <h3 className="text-sm font-semibold text-[#101828]">签发新的 MCP Scoped PAT</h3>

            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">令牌名称</label>
                <input
                  required
                  value={patName}
                  onChange={(e) => setPatName(e.target.value)}
                  placeholder="如：OpenClaw 每日整理 / Orca 助理"
                  className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg"
                />
              </div>
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">有效期</label>
                <select
                  value={expiresInDays}
                  onChange={(e) => setExpiresInDays(e.target.value)}
                  className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg bg-white"
                >
                  <option value="30">30 天</option>
                  <option value="90">90 天（推荐）</option>
                  <option value="365">365 天</option>
                  <option value="0">永不过期</option>
                </select>
              </div>
            </div>

            <div>
              <label className="block text-xs font-medium text-[#344054] mb-1.5">
                能力 Scope（默认不含 send）
              </label>
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
                {SCOPE_OPTIONS.map((opt) => (
                  <label
                    key={opt.value}
                    className={`flex items-start gap-2 p-2.5 rounded-lg border text-xs cursor-pointer ${
                      scopes.includes(opt.value)
                        ? opt.danger
                          ? 'bg-red-50/70 border-red-300 text-[#991B1B]'
                          : 'bg-blue-50/70 border-blue-300 text-[#101828]'
                        : 'bg-[#F7F8FA] border-[#E4E7EC] text-[#475467]'
                    }`}
                  >
                    <input
                      type="checkbox"
                      checked={scopes.includes(opt.value)}
                      onChange={() => setScopes((prev) => toggleItem(prev, opt.value))}
                      className="mt-0.5 rounded border-[#D0D5DD]"
                    />
                    <span>
                      <span className="font-mono font-semibold block">{opt.label}</span>
                      <span className="text-[11px] opacity-85">{opt.desc}</span>
                    </span>
                  </label>
                ))}
              </div>
            </div>

            <div>
              <label className="block text-xs font-medium text-[#344054] mb-1">
                授权账号范围（留空 = 全部账号；勾选后严格隔离，范围外账号不可见也不可操作）
              </label>
              <div className="flex flex-wrap gap-1.5 p-2.5 bg-[#F7F8FA] border border-[#E4E7EC] rounded-lg">
                {accounts.length === 0 ? (
                  <span className="text-[11px] text-[#667085]">暂无已配置账号</span>
                ) : (
                  accounts.map((a) => (
                    <label
                      key={a.id}
                      className="inline-flex items-center gap-1.5 px-2.5 py-1 text-xs bg-white border border-[#D0D5DD] rounded-md cursor-pointer"
                    >
                      <input
                        type="checkbox"
                        checked={accountScopes.includes(a.id)}
                        onChange={() => setAccountScopes((prev) => toggleItem(prev, a.id))}
                      />
                      <span>{a.name}</span>
                      {a.sensitivity === 'work' && (
                        <span className="px-1 py-0.5 text-[10px] bg-sky-50 text-sky-800 rounded">work</span>
                      )}
                    </label>
                  ))
                )}
              </div>
            </div>

            <div className="grid grid-cols-3 gap-3">
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">每小时发信上限</label>
                <input
                  type="number"
                  min={1}
                  value={rateHour}
                  onChange={(e) => setRateHour(Number(e.target.value))}
                  className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg tabular-nums"
                />
              </div>
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">每日发信上限</label>
                <input
                  type="number"
                  min={1}
                  value={rateDay}
                  onChange={(e) => setRateDay(Number(e.target.value))}
                  className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg tabular-nums"
                />
              </div>
              <div>
                <label className="block text-xs font-medium text-[#344054] mb-1">单封收件人上限</label>
                <input
                  type="number"
                  min={1}
                  value={maxRcpt}
                  onChange={(e) => setMaxRcpt(Number(e.target.value))}
                  className="w-full px-2.5 py-1.5 text-sm border border-[#D0D5DD] rounded-lg tabular-nums"
                />
              </div>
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
                确认签发 PAT
              </button>
            </div>
          </form>
        )}

        <div className="space-y-2.5">
          {tokens.length === 0 ? (
            <div className="bg-white border border-[#E4E7EC] rounded-xl p-8 text-center">
              <KeyRound className="w-7 h-7 mx-auto mb-2 text-[#98A2B3]" />
              <p className="text-sm font-medium text-[#344054]">尚未签发任何 MCP Scoped PAT</p>
              <p className="text-xs text-[#667085] mt-1">
                签发独立 PAT 并按最小权限原则分配能力 Scope 与账号范围后即可接入外部 Agent。
              </p>
            </div>
          ) : (
            tokens.map((tok) => {
              const st = tokenStatusBadge(tok.status)
              return (
                <div
                  key={tok.id}
                  className="bg-white border border-[#E4E7EC] rounded-xl p-4 flex flex-col sm:flex-row sm:items-center justify-between gap-3"
                >
                  <div className="min-w-0 space-y-1.5">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="text-sm font-semibold text-[#101828]">{tok.name}</span>
                      <code className="px-1.5 py-0.5 text-[11px] font-mono bg-slate-100 text-[#475467] rounded">
                        {tok.token_prefix}...
                      </code>
                      <span className={`px-1.5 py-0.5 text-[10px] font-medium border rounded ${st.cls}`}>
                        {st.label}
                      </span>
                    </div>
                    <div className="flex items-center flex-wrap gap-1.5">
                      {tok.scopes.map((sc) => (
                        <span
                          key={sc}
                          className={`px-1.5 py-0.5 text-[10px] font-mono rounded border ${
                            sc === 'send'
                              ? 'bg-red-50 text-[#B91C1C] border-red-200'
                              : 'bg-blue-50 text-[#1D4ED8] border-blue-200'
                          }`}
                        >
                          {sc}
                        </span>
                      ))}
                      <span className="text-[11px] text-[#667085] ml-1">
                        账号范围：
                        {tok.account_scopes.length === 0
                          ? '全部账号'
                          : tok.account_scopes.map((id) => accountNameById[id] || id).join(', ')}
                      </span>
                    </div>
                    <div className="text-[11px] text-[#667085] flex items-center flex-wrap gap-x-3 gap-y-0.5">
                      <span className="tabular-nums">
                        频控：{tok.rate_limit_per_hour}/时 · {tok.rate_limit_per_day}/日 · ≤{tok.max_recipients_per_message}人/封
                      </span>
                      <span>创建：{formatFullDateTime(tok.created_at)}</span>
                      {tok.last_used_at && <span>最近使用：{formatFullDateTime(tok.last_used_at)}</span>}
                      {tok.expires_at && <span>过期：{formatFullDateTime(tok.expires_at)}</span>}
                    </div>
                  </div>

                  <div className="shrink-0">
                    {tok.status === 'active' && (
                      <button
                        type="button"
                        onClick={() => void handleRevoke(tok)}
                        className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-[#B91C1C] bg-red-50 hover:bg-red-100 border border-red-200 rounded-lg cursor-pointer"
                      >
                        <Ban className="w-3.5 h-3.5" />
                        撤销令牌
                      </button>
                    )}
                  </div>
                </div>
              )
            })
          )}
        </div>
      </div>

      {/* Audit Logs Viewer */}
      <div className="space-y-3 pt-2 border-t border-[#E4E7EC]">
        <div className="flex items-center justify-between gap-3 flex-wrap">
          <div>
            <h2 className="text-sm font-semibold text-[#101828]">MCP 调用审计日志 ({logsTotal})</h2>
            <p className="text-xs text-[#667085]">
              记录每一次 MCP Tool 调用与安全门禁拦截（审批令牌与邮件正文已自动脱敏）。
            </p>
          </div>
          <div className="flex items-center gap-2 flex-wrap">
            <select
              value={filterTokenId}
              onChange={(e) => {
                setFilterTokenId(e.target.value)
                void loadLogs(e.target.value, filterOutcome, filterTool)
              }}
              className="px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg bg-white"
            >
              <option value="">全部 PAT</option>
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
              className="px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg bg-white"
            >
              <option value="">全部结果</option>
              <option value="succeeded">成功 (succeeded)</option>
              <option value="denied">已拦截 (denied)</option>
              <option value="error">异常 (error)</option>
              <option value="deduplicated">幂等复用 (deduplicated)</option>
            </select>
            <input
              value={filterTool}
              onChange={(e) => setFilterTool(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  void loadLogs(filterTokenId, filterOutcome, filterTool)
                }
              }}
              placeholder="筛选 tool 名称..."
              className="w-36 px-2.5 py-1.5 text-xs border border-[#D0D5DD] rounded-lg bg-white"
            />
            <button
              type="button"
              disabled={loadingLogs}
              onClick={() => void loadLogs(filterTokenId, filterOutcome, filterTool)}
              className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-[#344054] bg-white border border-[#D0D5DD] hover:bg-slate-50 rounded-lg cursor-pointer"
            >
              <RefreshCw className={`w-3.5 h-3.5 ${loadingLogs ? 'animate-spin' : ''}`} />
              刷新
            </button>
          </div>
        </div>

        <div className="bg-white border border-[#E4E7EC] rounded-xl overflow-hidden">
          {logs.length === 0 ? (
            <div className="p-8 text-center text-xs text-[#667085]">暂无 MCP 调用审计记录。</div>
          ) : (
            <div className="divide-y divide-[#F2F4F7]">
              {logs.map((l) => {
                const badge = outcomeBadge(l.outcome)
                return (
                  <div key={l.id} className="px-4 py-2.5 text-xs space-y-1">
                    <div className="flex items-center justify-between gap-2 flex-wrap">
                      <div className="flex items-center gap-2 flex-wrap">
                        <span className={`px-1.5 py-0.5 text-[10px] font-medium border rounded ${badge.cls}`}>
                          {badge.label}
                        </span>
                        <span className="font-mono font-semibold text-[#101828]">{l.tool_name}</span>
                        <span className="text-[#475467]">{l.token_name || l.token_id}</span>
                        {l.account_name && (
                          <span className="px-1.5 py-0.5 text-[10px] bg-slate-100 text-[#475467] rounded">
                            {l.account_name}
                          </span>
                        )}
                        {l.message_id && (
                          <span className="font-mono text-[10px] text-[#667085]">{l.message_id}</span>
                        )}
                      </div>
                      <span className="text-[11px] text-[#667085] tabular-nums">
                        {formatFullDateTime(l.created_at)}
                      </span>
                    </div>
                    {l.args_summary_json && l.args_summary_json !== '{}' && (
                      <div className="font-mono text-[11px] text-[#667085] truncate" title={l.args_summary_json}>
                        参数：{l.args_summary_json}
                      </div>
                    )}
                    {l.error_message && (
                      <div className="text-[11px] text-[#B91C1C] bg-red-50/60 px-2 py-1 rounded break-all">
                        {l.error_message}
                      </div>
                    )}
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
