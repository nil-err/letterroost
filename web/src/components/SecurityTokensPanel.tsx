import { useCallback, useEffect, useMemo, useState, type FormEvent } from 'react'
import {
  AlertTriangle,
  Check,
  Clock,
  Copy,
  Download,
  Globe,
  KeyRound,
  Laptop,
  Lock,
  LogOut,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  Smartphone,
  X,
} from '../icons'
import { api, ApiError } from '../api'
import type {
  AccountDTO,
  AuthMe,
  SessionDTO,
  TOTPStartResponse,
  TOTPStatusResponse,
} from '../types'
import {
  formatCountdownMMSS,
  formatSessionTimestamp,
  formatShortDate,
  getRemainingSeconds,
  platformDisplayName,
  sortSessionsForDisplay,
} from '../securityHelpers'
import { LocalQRCode } from './LocalQRCode'
import { MCPSettingsPanel } from './MCPSettingsPanel'

interface SecurityTokensPanelProps {
  me: AuthMe | null
  reauthExpiresAt: string | null
  accounts: AccountDTO[]
  onRequestReauth: () => void
  onAllSessionsRevoked: () => void
  onTotpChanged: (enabled: boolean, remainingRecoveryCodes: number) => void
  onNotify: (msg: string, isError?: boolean) => void
}

function PlatformIcon({ platform }: { platform: string }) {
  switch (platform.toLowerCase()) {
    case 'ios':
      return <Smartphone className="w-4 h-4 text-ds-brand shrink-0" />
    case 'macos':
      return <Laptop className="w-4 h-4 text-ds-brand shrink-0" />
    default:
      return <Globe className="w-4 h-4 text-ds-ink-secondary shrink-0" />
  }
}

export function SecurityTokensPanel({
  me,
  reauthExpiresAt,
  accounts,
  onRequestReauth,
  onAllSessionsRevoked,
  onTotpChanged,
  onNotify,
}: SecurityTokensPanelProps) {
  const [totp, setTotp] = useState<TOTPStatusResponse | null>(null)
  const [sessions, setSessions] = useState<SessionDTO[]>([])
  const [loading, setLoading] = useState(true)
  const [refreshingSessions, setRefreshingSessions] = useState(false)
  const [nowMs, setNowMs] = useState(() => Date.now())

  // TOTP Enrollment / Rotation state
  const [rotateStepOpen, setRotateStepOpen] = useState(false)
  const [oldCode, setOldCode] = useState('')
  const [startingTotp, setStartingTotp] = useState(false)
  const [enrollment, setEnrollment] = useState<TOTPStartResponse | null>(null)
  const [confirmCode, setConfirmCode] = useState('')
  const [confirmingTotp, setConfirmingTotp] = useState(false)
  const [totpModalError, setTotpModalError] = useState('')

  // One-time 8 Recovery Codes modal
  const [recoveryCodesModal, setRecoveryCodesModal] = useState<string[] | null>(null)
  const [recoverySavedAck, setRecoverySavedAck] = useState(false)
  const [copiedKey, setCopiedKey] = useState('')

  // Regenerate recovery codes modal
  const [regenModalOpen, setRegenModalOpen] = useState(false)
  const [regenCode, setRegenCode] = useState('')
  const [regenBusy, setRegenBusy] = useState(false)
  const [regenError, setRegenError] = useState('')

  // Disable TOTP modal
  const [disableModalOpen, setDisableModalOpen] = useState(false)
  const [disableUseRecovery, setDisableUseRecovery] = useState(false)
  const [disableCode, setDisableCode] = useState('')
  const [disableBusy, setDisableBusy] = useState(false)
  const [disableError, setDisableError] = useState('')

  // Session kick / revoke-all modals
  const [kickTarget, setKickTarget] = useState<SessionDTO | null>(null)
  const [kicking, setKicking] = useState(false)
  const [revokeAllOpen, setRevokeAllOpen] = useState(false)
  const [revokingAll, setRevokingAll] = useState(false)

  const reauthRemaining = useMemo(
    () => getRemainingSeconds(reauthExpiresAt, nowMs),
    [reauthExpiresAt, nowMs],
  )
  const enrollmentRemaining = useMemo(
    () => getRemainingSeconds(enrollment?.expires_at, nowMs),
    [enrollment?.expires_at, nowMs],
  )

  useEffect(() => {
    if (!reauthExpiresAt && !enrollment?.expires_at) return
    setNowMs(Date.now())
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [reauthExpiresAt, enrollment?.expires_at])

  const loadSecurityData = useCallback(async () => {
    setLoading(true)
    try {
      const [totpRes, sessRes] = await Promise.all([api.getTOTPStatus(), api.listSessions()])
      setTotp(totpRes)
      setSessions(sortSessionsForDisplay(sessRes.sessions))
      onTotpChanged(totpRes.enabled, totpRes.remaining_recovery_codes)
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '加载安全与会话信息失败', true)
    } finally {
      setLoading(false)
    }
  }, [onNotify, onTotpChanged])

  useEffect(() => {
    void loadSecurityData()
  }, [loadSecurityData])

  const refreshSessionsOnly = async () => {
    setRefreshingSessions(true)
    try {
      const res = await api.listSessions()
      setSessions(sortSessionsForDisplay(res.sessions))
    } catch (err) {
      onNotify(err instanceof ApiError ? err.message : '刷新活跃设备失败', true)
    } finally {
      setRefreshingSessions(false)
    }
  }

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

  const downloadRecoveryCodes = (codes: string[]) => {
    const content = [
      'LetterRoost（信巢）两步验证一次性恢复码',
      `账号：${me?.username || 'admin'}`,
      `生成时间：${new Date().toISOString()}`,
      '每组恢复码仅可使用一次，请离线妥善保存：',
      '',
      ...codes.map((c, idx) => `${idx + 1}. ${c}`),
      '',
    ].join('\n')
    const blob = new Blob([content], { type: 'text/plain;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `letterroost-recovery-codes-${formatShortDate(new Date().toISOString())}.txt`
    document.body.appendChild(a)
    a.click()
    a.remove()
    URL.revokeObjectURL(url)
  }

  const handleStartEnableTOTP = async () => {
    setStartingTotp(true)
    setTotpModalError('')
    try {
      const res = await api.startTOTP()
      setEnrollment(res)
      setConfirmCode('')
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '发起两步验证绑定失败', true)
    } finally {
      setStartingTotp(false)
    }
  }

  const handleStartRotateTOTP = async (e: FormEvent) => {
    e.preventDefault()
    setStartingTotp(true)
    setTotpModalError('')
    try {
      const res = await api.startTOTP(oldCode)
      setRotateStepOpen(false)
      setOldCode('')
      setEnrollment(res)
      setConfirmCode('')
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      setTotpModalError(err instanceof ApiError ? err.message : '验证旧动态码失败')
    } finally {
      setStartingTotp(false)
    }
  }

  const handleConfirmTOTP = async (e: FormEvent) => {
    e.preventDefault()
    if (!enrollment) return
    setConfirmingTotp(true)
    setTotpModalError('')
    try {
      const res = await api.confirmTOTP(enrollment.enrollment_id, confirmCode)
      setEnrollment(null)
      setConfirmCode('')
      setRecoveryCodesModal(res.recovery_codes)
      setRecoverySavedAck(false)
      onNotify('两步验证已激活，其他设备会话已自动失效')
      await loadSecurityData()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      setTotpModalError(err instanceof ApiError ? err.message : '动态码核验失败，请核对后重试')
    } finally {
      setConfirmingTotp(false)
    }
  }

  const handleRegenerateRecovery = async (e: FormEvent) => {
    e.preventDefault()
    setRegenBusy(true)
    setRegenError('')
    try {
      const res = await api.regenerateRecoveryCodes(regenCode)
      setRegenModalOpen(false)
      setRegenCode('')
      setRecoveryCodesModal(res.recovery_codes)
      setRecoverySavedAck(false)
      onNotify('已生成新的 8 组恢复码，旧恢复码已全部作废')
      await loadSecurityData()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      setRegenError(err instanceof ApiError ? err.message : '重新生成恢复码失败')
    } finally {
      setRegenBusy(false)
    }
  }

  const handleDisableTOTP = async (e: FormEvent) => {
    e.preventDefault()
    setDisableBusy(true)
    setDisableError('')
    try {
      await api.disableTOTP(
        disableUseRecovery
          ? { recovery_code: disableCode.trim() }
          : { totp_code: disableCode.trim() },
      )
      setDisableModalOpen(false)
      setDisableCode('')
      onNotify('已停用两步验证，全部恢复码已作废且其他设备会话已退出')
      await loadSecurityData()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      setDisableError(err instanceof ApiError ? err.message : '停用两步验证失败')
    } finally {
      setDisableBusy(false)
    }
  }

  const handleConfirmKickSession = async () => {
    if (!kickTarget || kicking) return
    setKicking(true)
    try {
      await api.revokeSession(kickTarget.id)
      onNotify(`已踢出设备「${kickTarget.device_label || platformDisplayName(kickTarget.platform)}」`)
      setKickTarget(null)
      await refreshSessionsOnly()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '踢出设备失败', true)
    } finally {
      setKicking(false)
    }
  }

  const handleConfirmRevokeAll = async () => {
    if (revokingAll) return
    setRevokingAll(true)
    try {
      await api.revokeAllSessions()
      setRevokeAllOpen(false)
      onAllSessionsRevoked()
    } catch (err) {
      if (err instanceof ApiError && err.isReauthCancelled) return
      onNotify(err instanceof ApiError ? err.message : '退出全部设备失败', true)
    } finally {
      setRevokingAll(false)
    }
  }

  const lowRecoveryWarning = Boolean(totp?.enabled && totp.remaining_recovery_codes <= 2)

  return (
    <div data-testid="security-tokens-panel" className="space-y-5">
      {/* Top 10-minute Reauth Status Capsule */}
      <div
        data-testid="reauth-status-capsule"
        className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] px-4 py-3 flex items-center justify-between gap-3 flex-wrap"
      >
        {reauthRemaining > 0 ? (
          <div className="inline-flex items-center gap-2 px-3 py-1 rounded-[var(--ds-radius-pill)] bg-ds-success-soft text-ds-success border border-ds-success/25 text-xs font-medium tabular-nums">
            <ShieldCheck className="w-3.5 h-3.5 shrink-0" />
            <span>安全复验有效 · 剩余 {formatCountdownMMSS(reauthRemaining)}</span>
          </div>
        ) : (
          <div className="inline-flex items-center gap-2 px-3 py-1 rounded-[var(--ds-radius-pill)] bg-ds-subtle text-ds-ink-secondary border border-ds-border text-xs">
            <Lock className="w-3.5 h-3.5 shrink-0" />
            <span>修改安全设置需验证当前管理员密码（复验后 10 分钟内免重复输入）</span>
          </div>
        )}

        {reauthRemaining === 0 && (
          <button
            type="button"
            onClick={onRequestReauth}
            className="inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            <ShieldCheck className="w-3.5 h-3.5 text-ds-brand" />
            立即验证密码
          </button>
        )}
      </div>

      {/* Block 1: Login & Two-Factor Authentication */}
      <section
        data-testid="security-block-totp"
        className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] p-5 space-y-4"
      >
        <div>
          <h2 className="text-sm font-semibold text-ds-ink">登录与两步验证</h2>
          <p className="text-xs text-ds-ink-secondary mt-0.5">
            管理管理员登录凭据、TOTP 两步验证器与 8 组一次性恢复码。
          </p>
        </div>

        {/* Account & Password Row */}
        <div className="px-3.5 py-3 bg-ds-subtle/60 border border-ds-border rounded-[var(--ds-radius-md)] flex items-center justify-between gap-3 flex-wrap">
          <div className="min-w-0">
            <div className="text-xs text-ds-ink-secondary">当前管理员账号</div>
            <div className="text-sm font-mono font-semibold text-ds-ink mt-0.5">
              {me?.username || 'admin'}
            </div>
          </div>
          <span className="inline-flex items-center gap-1.5 px-2.5 py-1 text-[11px] text-ds-ink-secondary bg-ds-surface border border-ds-border rounded-[var(--ds-radius-pill)]">
            <Lock className="w-3 h-3" />
            口令由服务端环境变量管理
          </span>
        </div>

        {/* TOTP Status Card */}
        {loading && !totp ? (
          <div className="text-xs text-ds-ink-secondary py-4">正在读取两步验证状态...</div>
        ) : totp?.enabled ? (
          <div className="p-4 border border-ds-border rounded-[var(--ds-radius-md)] space-y-3">
            <div className="flex items-start justify-between gap-3 flex-wrap">
              <div className="space-y-1.5">
                <div className="flex items-center gap-2 flex-wrap">
                  <span className="text-sm font-semibold text-ds-ink">两步验证（TOTP 6 位动态码）</span>
                  <span className="px-2 py-0.5 text-[11px] font-medium bg-ds-success-soft text-ds-success border border-ds-success/25 rounded-[var(--ds-radius-pill)]">
                    已启用
                  </span>
                </div>
                <div className="text-xs text-ds-ink-secondary flex items-center flex-wrap gap-x-3 gap-y-1 tabular-nums">
                  {totp.confirmed_at && <span>启用日期：{formatShortDate(totp.confirmed_at)}</span>}
                  <span>
                    剩余一次性恢复码：<strong className="text-ds-ink">{totp.remaining_recovery_codes}</strong> / 8 组
                  </span>
                </div>
              </div>

              <div className="flex items-center gap-2 flex-wrap">
                <button
                  type="button"
                  onClick={() => {
                    setRegenCode('')
                    setRegenError('')
                    setRegenModalOpen(true)
                  }}
                  className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  <KeyRound className="w-3.5 h-3.5 text-ds-brand" />
                  重新生成恢复码
                </button>
                <button
                  type="button"
                  onClick={() => {
                    setOldCode('')
                    setTotpModalError('')
                    setRotateStepOpen(true)
                  }}
                  className="px-2.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  更换验证器
                </button>
                <button
                  type="button"
                  onClick={() => {
                    setDisableCode('')
                    setDisableError('')
                    setDisableUseRecovery(false)
                    setDisableModalOpen(true)
                  }}
                  className="px-2.5 py-1.5 text-xs font-medium text-ds-danger bg-ds-danger-soft hover:bg-ds-subtle border border-ds-danger/30 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  停用
                </button>
              </div>
            </div>

            {lowRecoveryWarning && (
              <div
                data-testid="low-recovery-warning"
                className="flex items-center gap-2 text-xs text-ds-warning bg-ds-warning-soft border border-ds-warning/30 rounded-[var(--ds-radius-sm)] px-3 py-2 tabular-nums"
              >
                <AlertTriangle className="w-4 h-4 shrink-0" />
                <span>
                  当前仅剩 {totp.remaining_recovery_codes} 组一次性恢复码，建议立即点击「重新生成恢复码」补充备份。
                </span>
              </div>
            )}
          </div>
        ) : (
          <div className="p-4 border border-ds-border rounded-[var(--ds-radius-md)] flex flex-col sm:flex-row sm:items-center justify-between gap-3">
            <div className="space-y-1">
              <div className="flex items-center gap-2">
                <span className="text-sm font-semibold text-ds-ink">两步验证（TOTP 6 位动态码）</span>
                <span className="px-2 py-0.5 text-[11px] font-medium bg-ds-subtle text-ds-ink-secondary border border-ds-border rounded-[var(--ds-radius-pill)]">
                  未启用
                </span>
              </div>
              <p className="text-xs text-ds-ink-secondary leading-relaxed">
                使用 Apple 密码、1Password、Bitwarden 等兼容 RFC 6238 的验证器，启用时本地生成二维码并签发 8 组一次性恢复码。
              </p>
            </div>
            <button
              type="button"
              disabled={startingTotp}
              onClick={() => void handleStartEnableTOTP()}
              className="inline-flex items-center gap-1.5 px-3.5 py-2 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer shrink-0"
            >
              <ShieldCheck className="w-4 h-4" />
              {startingTotp ? '准备中...' : '启用两步验证'}
            </button>
          </div>
        )}
      </section>

      {/* Block 2: Active Devices & Sessions */}
      <section
        data-testid="security-block-sessions"
        className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] p-5 space-y-4"
      >
        <div className="flex items-center justify-between gap-3 flex-wrap">
          <div>
            <h2 className="text-sm font-semibold text-ds-ink tabular-nums">
              活跃设备与会话 ({sessions.length})
            </h2>
            <p className="text-xs text-ds-ink-secondary mt-0.5">
              Web 会话 7 天滑动有效（绝对上限 14 天）；原生客户端 30 天滑动有效（绝对上限 90 天）。
            </p>
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={refreshingSessions}
              onClick={() => void refreshSessionsOnly()}
              className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              <RefreshCw className={`w-3.5 h-3.5 ${refreshingSessions ? 'animate-spin' : ''}`} />
              刷新
            </button>
            <button
              type="button"
              onClick={() => setRevokeAllOpen(true)}
              className="inline-flex items-center gap-1 px-3 py-1.5 text-xs font-medium text-ds-danger bg-ds-danger-soft hover:bg-ds-subtle border border-ds-danger/30 rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              <LogOut className="w-3.5 h-3.5" />
              退出全部设备
            </button>
          </div>
        </div>

        <div className="border border-ds-border rounded-[var(--ds-radius-lg)] divide-y divide-ds-border overflow-hidden">
          {loading && sessions.length === 0 ? (
            <div className="p-6 text-center text-xs text-ds-ink-secondary">正在加载活跃设备列表...</div>
          ) : sessions.length === 0 ? (
            <div className="p-6 text-center text-xs text-ds-ink-secondary">
              当前暂无已登记的有状态设备会话（若为旧版无状态 Cookie，执行一次密码复验后将自动升级纳管）。
            </div>
          ) : (
            sessions.map((sess) => (
              <div
                key={sess.id}
                data-testid={`session-row-${sess.id}`}
                className="p-3.5 flex flex-col sm:flex-row sm:items-center justify-between gap-3"
              >
                <div className="flex items-start gap-3 min-w-0">
                  <div className="w-8 h-8 rounded-[var(--ds-radius-sm)] bg-ds-subtle border border-ds-border flex items-center justify-center shrink-0 mt-0.5">
                    <PlatformIcon platform={sess.platform} />
                  </div>
                  <div className="min-w-0 space-y-1">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="text-sm font-semibold text-ds-ink truncate">
                        {sess.device_label || platformDisplayName(sess.platform)}
                      </span>
                      <span className="px-1.5 py-0.5 text-[10px] font-medium bg-ds-subtle text-ds-ink-secondary border border-ds-border rounded-[var(--ds-radius-xs)]">
                        {platformDisplayName(sess.platform)}
                      </span>
                      {sess.is_current && (
                        <span className="px-2 py-0.5 text-[10px] font-semibold bg-ds-brand-soft text-ds-brand border border-ds-brand/25 rounded-[var(--ds-radius-pill)]">
                          当前设备
                        </span>
                      )}
                    </div>
                    <div className="text-[11px] text-ds-ink-secondary flex items-center flex-wrap gap-x-2 gap-y-0.5 tabular-nums">
                      <span>上次活跃 {formatSessionTimestamp(sess.last_seen_at)}</span>
                      <span aria-hidden="true">·</span>
                      <span>登录于 {formatSessionTimestamp(sess.created_at)}</span>
                      <span aria-hidden="true">·</span>
                      <span>滑动过期 {formatShortDate(sess.expires_at)}</span>
                      <span aria-hidden="true">·</span>
                      <span>绝对上限 {formatShortDate(sess.absolute_expires_at)}</span>
                    </div>
                  </div>
                </div>

                {!sess.is_current && (
                  <div className="shrink-0">
                    <button
                      type="button"
                      onClick={() => setKickTarget(sess)}
                      className="px-2.5 py-1.5 text-xs font-medium text-ds-danger bg-ds-danger-soft hover:bg-ds-subtle border border-ds-danger/30 rounded-[var(--ds-radius-sm)] cursor-pointer"
                    >
                      踢出
                    </button>
                  </div>
                )}
              </div>
            ))
          )}
        </div>
      </section>

      {/* Block 3: API Tokens & Integrations */}
      <section
        data-testid="security-block-tokens"
        className="bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] p-5"
      >
        <MCPSettingsPanel accounts={accounts} onNotify={onNotify} />
      </section>

      {/* Rotate TOTP Step 1 Modal (verify old code) */}
      {rotateStepOpen && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="rotate-totp-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
          onClick={() => {
            if (!startingTotp) setRotateStepOpen(false)
          }}
        >
          <div
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between">
              <h3 id="rotate-totp-title" className="text-sm font-semibold text-ds-ink">
                更换两步验证器
              </h3>
              <button
                type="button"
                disabled={startingTotp}
                onClick={() => setRotateStepOpen(false)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <form onSubmit={handleStartRotateTOTP} className="p-5 space-y-4">
              <p className="text-xs text-ds-ink-secondary leading-relaxed">
                请先输入旧验证器当前的 6 位动态码以生成新密钥；在确认新验证器前，旧验证器继续有效。
              </p>
              <div>
                <label htmlFor="rotate-old-code" className="block text-xs font-medium text-ds-ink-secondary mb-1.5">
                  旧验证器 6 位动态码
                </label>
                <input
                  id="rotate-old-code"
                  type="text"
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  maxLength={6}
                  required
                  value={oldCode}
                  onChange={(e) => setOldCode(e.target.value.replace(/\D/g, ''))}
                  placeholder="6 位数字"
                  className="w-full px-3 py-2 text-sm font-mono tabular-nums tracking-widest bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                />
              </div>
              {totpModalError && (
                <div role="alert" className="text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-sm)] px-3 py-2">
                  {totpModalError}
                </div>
              )}
              <div className="flex justify-end gap-2">
                <button
                  type="button"
                  disabled={startingTotp}
                  onClick={() => setRotateStepOpen(false)}
                  className="px-3.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="submit"
                  disabled={startingTotp || oldCode.length < 6}
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {startingTotp ? '生成中...' : '下一步：获取二维码'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* TOTP Enrollment QR + Confirm Modal */}
      {enrollment && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="enroll-totp-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
        >
          <div
            data-testid="totp-enroll-modal"
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between gap-2">
              <div>
                <h3 id="enroll-totp-title" className="text-sm font-semibold text-ds-ink">
                  绑定两步验证器
                </h3>
                <p className="text-[11px] text-ds-ink-secondary mt-0.5 tabular-nums flex items-center gap-1">
                  <Clock className="w-3 h-3" />
                  本地生成二维码 · 剩余有效时间 {formatCountdownMMSS(enrollmentRemaining)}
                </p>
              </div>
              <button
                type="button"
                disabled={confirmingTotp}
                onClick={() => setEnrollment(null)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>

            <form onSubmit={handleConfirmTOTP} className="p-5 space-y-4">
              <div className="flex flex-col items-center gap-3">
                <LocalQRCode value={enrollment.otpauth_uri} size={184} />
                <div className="w-full space-y-1.5">
                  <div className="text-[11px] font-medium text-ds-ink-secondary">手动输入密钥（Base32）</div>
                  <div className="flex items-center gap-2">
                    <code className="flex-1 px-2.5 py-1.5 text-xs font-mono tabular-nums bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] break-all select-all">
                      {enrollment.secret_base32}
                    </code>
                    <button
                      type="button"
                      onClick={() => void copyText('secret', enrollment.secret_base32, 'Base32 密钥')}
                      className="inline-flex items-center gap-1 px-2.5 py-1.5 text-xs text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer shrink-0"
                    >
                      {copiedKey === 'secret' ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
                      {copiedKey === 'secret' ? '已复制' : '复制密钥'}
                    </button>
                  </div>
                  <button
                    type="button"
                    onClick={() => void copyText('uri', enrollment.otpauth_uri, 'otpauth 链接')}
                    className="text-[11px] text-ds-brand hover:underline cursor-pointer"
                  >
                    {copiedKey === 'uri' ? '已复制 otpauth:// URI' : '复制完整 otpauth:// URI'}
                  </button>
                </div>
              </div>

              <div>
                <label htmlFor="enroll-totp-code" className="block text-xs font-medium text-ds-ink-secondary mb-1.5">
                  输入验证器生成的 6 位动态码以激活
                </label>
                <input
                  id="enroll-totp-code"
                  type="text"
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  maxLength={6}
                  required
                  value={confirmCode}
                  onChange={(e) => setConfirmCode(e.target.value.replace(/\D/g, ''))}
                  placeholder="6 位数字"
                  className="w-full px-3 py-2 text-sm font-mono tabular-nums tracking-widest bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                />
              </div>

              {totpModalError && (
                <div role="alert" className="text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-sm)] px-3 py-2">
                  {totpModalError}
                </div>
              )}

              <div className="flex justify-end gap-2 pt-1">
                <button
                  type="button"
                  disabled={confirmingTotp}
                  onClick={() => setEnrollment(null)}
                  className="px-3.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="submit"
                  disabled={confirmingTotp || confirmCode.length < 6 || enrollmentRemaining === 0}
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {confirmingTotp ? '核验中...' : '确认激活'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* One-Time 8 Recovery Codes Modal */}
      {recoveryCodesModal && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="recovery-codes-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
        >
          <div
            data-testid="recovery-codes-modal"
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60">
              <h3 id="recovery-codes-title" className="text-sm font-semibold text-ds-ink">
                保存一次性恢复码（8 组）
              </h3>
            </div>
            <div className="p-5 space-y-4">
              <div className="flex items-start gap-2 text-xs text-ds-warning bg-ds-warning-soft border border-ds-warning/30 rounded-[var(--ds-radius-md)] px-3 py-2.5">
                <AlertTriangle className="w-4 h-4 shrink-0 mt-0.5" />
                <span>这 8 组恢复码仅展示这一次，关闭后无法再次查看；验证器遗失时每组可一次性登录使用。</span>
              </div>

              <div className="grid grid-cols-2 gap-2">
                {recoveryCodesModal.map((code) => (
                  <code
                    key={code}
                    className="px-3 py-2 text-xs font-mono tabular-nums text-center text-ds-ink bg-ds-surface border border-ds-border rounded-[var(--ds-radius-sm)] select-all"
                  >
                    {code}
                  </code>
                ))}
              </div>

              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => void copyText('recovery', recoveryCodesModal.join('\n'), '全部 8 组恢复码')}
                  className="flex-1 inline-flex items-center justify-center gap-1.5 px-3 py-2 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {copiedKey === 'recovery' ? <Check className="w-3.5 h-3.5" /> : <Copy className="w-3.5 h-3.5" />}
                  {copiedKey === 'recovery' ? '已复制全部' : '一键复制'}
                </button>
                <button
                  type="button"
                  onClick={() => downloadRecoveryCodes(recoveryCodesModal)}
                  className="inline-flex items-center justify-center gap-1.5 px-3 py-2 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  <Download className="w-3.5 h-3.5" />
                  下载文本
                </button>
              </div>

              <label className="flex items-center gap-2 text-xs text-ds-ink cursor-pointer">
                <input
                  type="checkbox"
                  checked={recoverySavedAck}
                  onChange={(e) => setRecoverySavedAck(e.target.checked)}
                  className="rounded border-ds-border-strong accent-[var(--ds-brand-fill)]"
                />
                <span>我已妥善保存以上 8 组恢复码</span>
              </label>

              <div className="flex justify-end">
                <button
                  type="button"
                  disabled={!recoverySavedAck}
                  onClick={() => setRecoveryCodesModal(null)}
                  className="px-4 py-2 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  完成
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Regenerate Recovery Codes Modal */}
      {regenModalOpen && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="regen-recovery-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
          onClick={() => {
            if (!regenBusy) setRegenModalOpen(false)
          }}
        >
          <div
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between">
              <h3 id="regen-recovery-title" className="text-sm font-semibold text-ds-ink">
                重新生成 8 组恢复码
              </h3>
              <button
                type="button"
                disabled={regenBusy}
                onClick={() => setRegenModalOpen(false)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <form onSubmit={handleRegenerateRecovery} className="p-5 space-y-4">
              <p className="text-xs text-ds-ink-secondary leading-relaxed">
                生成新恢复码后，原有未使用的恢复码将立即作废。请输入当前验证器的 6 位动态码确认。
              </p>
              <div>
                <label htmlFor="regen-totp-code" className="block text-xs font-medium text-ds-ink-secondary mb-1.5">
                  当前 6 位动态码
                </label>
                <input
                  id="regen-totp-code"
                  type="text"
                  inputMode="numeric"
                  maxLength={6}
                  required
                  value={regenCode}
                  onChange={(e) => setRegenCode(e.target.value.replace(/\D/g, ''))}
                  placeholder="6 位数字"
                  className="w-full px-3 py-2 text-sm font-mono tabular-nums tracking-widest bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                />
              </div>
              {regenError && (
                <div role="alert" className="text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-sm)] px-3 py-2">
                  {regenError}
                </div>
              )}
              <div className="flex justify-end gap-2">
                <button
                  type="button"
                  disabled={regenBusy}
                  onClick={() => setRegenModalOpen(false)}
                  className="px-3.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="submit"
                  disabled={regenBusy || regenCode.length < 6}
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {regenBusy ? '生成中...' : '生成新恢复码'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Disable TOTP Three-Element Confirmation Modal */}
      {disableModalOpen && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="disable-totp-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
          onClick={() => {
            if (!disableBusy) setDisableModalOpen(false)
          }}
        >
          <div
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between">
              <h3 id="disable-totp-title" className="text-sm font-semibold text-ds-ink flex items-center gap-2">
                <ShieldAlert className="w-4 h-4 text-ds-danger" />
                停用两步验证
              </h3>
              <button
                type="button"
                disabled={disableBusy}
                onClick={() => setDisableModalOpen(false)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <form onSubmit={handleDisableTOTP} className="p-5 space-y-4">
              <div className="text-xs text-ds-ink-secondary space-y-1.5 leading-relaxed">
                <p><strong className="text-ds-ink">操作对象：</strong>当前管理员账号（{me?.username || 'admin'}）的 TOTP 两步验证</p>
                <p><strong className="text-ds-danger">不可逆后果：</strong>停用后登录仅校验管理员口令，现有恢复码全部作废且其他设备会话立即强制登出。</p>
                <p><strong className="text-ds-ink">留存说明：</strong>当前浏览器会话保持登录，所有本地归档与 API 令牌不受影响。</p>
              </div>

              <div className="space-y-1.5">
                <div className="flex items-center justify-between">
                  <label htmlFor="disable-totp-input" className="text-xs font-medium text-ds-ink-secondary">
                    {disableUseRecovery ? '一次性恢复码' : '当前 6 位动态码'}
                  </label>
                  <button
                    type="button"
                    onClick={() => {
                      setDisableUseRecovery((v) => !v)
                      setDisableCode('')
                      setDisableError('')
                    }}
                    className="text-[11px] text-ds-brand hover:underline cursor-pointer"
                  >
                    {disableUseRecovery ? '改用 6 位动态码' : '改用恢复码'}
                  </button>
                </div>
                <input
                  id="disable-totp-input"
                  type="text"
                  inputMode={disableUseRecovery ? 'text' : 'numeric'}
                  required
                  value={disableCode}
                  onChange={(e) =>
                    setDisableCode(
                      disableUseRecovery
                        ? e.target.value.toUpperCase()
                        : e.target.value.replace(/\D/g, '').slice(0, 6),
                    )
                  }
                  placeholder={disableUseRecovery ? 'XXXX-XXXX-XXXX' : '6 位数字'}
                  className="w-full px-3 py-2 text-sm font-mono tabular-nums tracking-wider bg-ds-surface text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)]"
                />
              </div>

              {disableError && (
                <div role="alert" className="text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-sm)] px-3 py-2">
                  {disableError}
                </div>
              )}

              <div className="flex justify-end gap-2 pt-1">
                <button
                  type="button"
                  disabled={disableBusy}
                  onClick={() => setDisableModalOpen(false)}
                  className="px-3.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="submit"
                  disabled={disableBusy || !disableCode.trim()}
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-danger-fill hover:opacity-90 disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {disableBusy ? '处理中...' : '确认停用'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* Kick Single Device Confirmation Modal */}
      {kickTarget && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="kick-session-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
          onClick={() => {
            if (!kicking) setKickTarget(null)
          }}
        >
          <div
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between">
              <h3 id="kick-session-title" className="text-sm font-semibold text-ds-ink">
                确认踢出该设备
              </h3>
              <button
                type="button"
                disabled={kicking}
                onClick={() => setKickTarget(null)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <div className="p-5 space-y-3 text-xs text-ds-ink-secondary leading-relaxed">
              <p>
                <strong className="text-ds-ink">操作对象：</strong>
                {kickTarget.device_label || platformDisplayName(kickTarget.platform)}（{platformDisplayName(kickTarget.platform)}）
              </p>
              <p>
                <strong className="text-ds-danger">不可逆后果：</strong>
                该设备的登录会话将立即失效并需重新认证。
              </p>
              <p>
                <strong className="text-ds-ink">留存说明：</strong>
                当前设备、其他活跃设备以及本地邮件归档不受影响。
              </p>
              <div className="flex justify-end gap-2 pt-3 border-t border-ds-border">
                <button
                  type="button"
                  disabled={kicking}
                  onClick={() => setKickTarget(null)}
                  className="px-3.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="button"
                  disabled={kicking}
                  onClick={() => void handleConfirmKickSession()}
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-danger-fill hover:opacity-90 disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {kicking ? '正在踢出...' : '确认踢出'}
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Revoke All Devices Three-Element Confirmation Modal */}
      {revokeAllOpen && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="revoke-all-title"
          className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
          onClick={() => {
            if (!revokingAll) setRevokeAllOpen(false)
          }}
        >
          <div
            data-testid="revoke-all-modal"
            className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="px-5 py-4 border-b border-ds-border bg-ds-subtle/60 flex items-center justify-between">
              <h3 id="revoke-all-title" className="text-sm font-semibold text-ds-ink flex items-center gap-2">
                <ShieldAlert className="w-4 h-4 text-ds-danger" />
                确认退出全部设备
              </h3>
              <button
                type="button"
                disabled={revokingAll}
                onClick={() => setRevokeAllOpen(false)}
                className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer"
              >
                <X className="w-4 h-4" />
              </button>
            </div>
            <div className="p-5 space-y-3 text-xs text-ds-ink-secondary leading-relaxed">
              <p className="tabular-nums">
                <strong className="text-ds-ink">操作对象：</strong>
                全部 {sessions.length} 台活跃设备会话（含当前浏览器与所有 iOS / macOS 客户端）
              </p>
              <p>
                <strong className="text-ds-danger">不可逆后果：</strong>
                所有在线会话与历史无状态 Cookie 将立即作废，本页面也会立刻退出并需要重新输入口令与两步验证码登录。
              </p>
              <p>
                <strong className="text-ds-ink">留存说明：</strong>
                本地归档邮件、处理夹、邮箱账号配置与 API 接入令牌均保留完好。
              </p>
              <div className="flex justify-end gap-2 pt-3 border-t border-ds-border">
                <button
                  type="button"
                  disabled={revokingAll}
                  onClick={() => setRevokeAllOpen(false)}
                  className="px-3.5 py-1.5 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  取消
                </button>
                <button
                  type="button"
                  disabled={revokingAll}
                  onClick={() => void handleConfirmRevokeAll()}
                  className="px-4 py-1.5 text-xs font-medium text-ds-on-fill bg-ds-danger-fill hover:opacity-90 disabled:opacity-50 rounded-[var(--ds-radius-sm)] cursor-pointer"
                >
                  {revokingAll ? '正在退出全部设备...' : '确认退出全部设备'}
                </button>
              </div>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
