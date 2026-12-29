import { useEffect, useRef, useState, type FormEvent } from 'react'
import { Clock, KeyRound, Lock, Mail, ShieldCheck } from '../icons'
import { api, ApiError } from '../api'
import type { AuthMe } from '../types'
import { formatCountdownMMSS } from '../securityHelpers'
import { ThemeToggle } from './ThemeToggle'

interface LoginViewProps {
  totpRequired: boolean
  notice?: string
  onSuccess: (me: AuthMe) => void
}

export function LoginView({ totpRequired, notice, onSuccess }: LoginViewProps) {
  const [username, setUsername] = useState('admin')
  const [password, setPassword] = useState('')
  const [totpCode, setTotpCode] = useState('')
  const [recoveryCode, setRecoveryCode] = useState('')
  const [useRecovery, setUseRecovery] = useState(false)
  const [showTotp, setShowTotp] = useState(totpRequired)
  const [error, setError] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [cooldownSeconds, setCooldownSeconds] = useState(0)

  const totpInputRef = useRef<HTMLInputElement>(null)
  const recoveryInputRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    if (totpRequired) {
      setShowTotp(true)
    }
  }, [totpRequired])

  useEffect(() => {
    if (cooldownSeconds <= 0) return
    const timer = window.setInterval(() => {
      setCooldownSeconds((prev) => (prev <= 1 ? 0 : prev - 1))
    }, 1000)
    return () => window.clearInterval(timer)
  }, [cooldownSeconds])

  useEffect(() => {
    if (!showTotp) return
    const target = useRecovery ? recoveryInputRef.current : totpInputRef.current
    target?.focus()
  }, [showTotp, useRecovery])

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault()
    if (cooldownSeconds > 0 || submitting) return
    setError('')
    setSubmitting(true)
    try {
      const me = await api.login(
        username.trim(),
        password,
        useRecovery
          ? { recovery_code: recoveryCode.trim() }
          : { totp_code: totpCode.trim() },
      )
      onSuccess(me)
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.code === 'totp_required' || err.totpRequired) {
          setShowTotp(true)
          if (err.code === 'totp_invalid') {
            if (useRecovery) {
              setRecoveryCode('')
            } else {
              setTotpCode('')
            }
            setError(
              useRecovery
                ? '恢复码无效或已被使用，请核对后重试。'
                : '动态码无效或已使用，请等待下一组 6 位验证码。',
            )
          } else {
            setError('口令校验通过，请继续输入两步验证码（或切换使用恢复码）。')
          }
        } else if (err.status === 429 && err.retryAfterSeconds) {
          setCooldownSeconds(err.retryAfterSeconds)
          setError('登录失败次数过多，请等待倒计时结束后再试。')
        } else {
          setError(err.message)
        }
      } else {
        setError('无法连接到 LetterRoost（信巢） 服务，请检查网络后重试。')
      }
    } finally {
      setSubmitting(false)
    }
  }

  const secondFactorVisible = showTotp || totpRequired

  return (
    <div className="min-h-full relative flex items-center justify-center bg-ds-canvas px-4 py-12">
      <div className="absolute top-4 right-4">
        <ThemeToggle compact />
      </div>
      <div className="w-full max-w-sm bg-ds-surface border border-ds-border rounded-[var(--ds-radius-lg)] p-7">
        <div className="flex items-center gap-3 mb-6">
          <div className="w-10 h-10 rounded-[var(--ds-radius-sm)] bg-ds-brand-fill text-ds-on-fill flex items-center justify-center shrink-0">
            <Mail className="w-5 h-5" />
          </div>
          <div>
            <h1 className="text-lg font-semibold text-ds-ink leading-tight">LetterRoost（信巢）</h1>
            <p className="text-xs text-ds-ink-secondary mt-0.5">本地优先多邮箱归档与分拣工作台</p>
          </div>
        </div>

        {notice && !error && (
          <div
            role="status"
            className="mb-4 text-xs text-ds-info bg-ds-info-soft border border-ds-info/25 rounded-[var(--ds-radius-sm)] px-3 py-2"
          >
            {notice}
          </div>
        )}

        <form onSubmit={handleSubmit} className="space-y-4">
          <div>
            <label htmlFor="login-user" className="block text-xs font-medium text-ds-ink-secondary mb-1.5">
              管理员账号
            </label>
            <input
              id="login-user"
              type="text"
              autoComplete="username"
              required
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              className="w-full px-3 py-2 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
            />
          </div>

          <div>
            <label htmlFor="login-pass" className="block text-xs font-medium text-ds-ink-secondary mb-1.5">
              口令
            </label>
            <div className="relative">
              <Lock className="w-4 h-4 text-ds-ink-tertiary absolute left-3 top-2.5" />
              <input
                id="login-pass"
                type="password"
                autoComplete="current-password"
                required
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder="输入管理员口令"
                className="w-full pl-9 pr-3 py-2 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
              />
            </div>
          </div>

          {secondFactorVisible ? (
            <div className="space-y-2 pt-1 border-t border-ds-border">
              <div className="flex items-center justify-between gap-2">
                <label
                  htmlFor={useRecovery ? 'login-recovery' : 'login-totp'}
                  className="block text-xs font-medium text-ds-ink-secondary"
                >
                  {useRecovery ? '一次性恢复码（XXXX-XXXX-XXXX）' : '两步验证码（6 位动态码）'}
                </label>
                <button
                  type="button"
                  onClick={() => {
                    setUseRecovery((prev) => !prev)
                    setError('')
                  }}
                  className="text-[11px] font-medium text-ds-brand hover:underline cursor-pointer"
                >
                  {useRecovery ? '改用 6 位动态码' : '使用恢复码'}
                </button>
              </div>

              {useRecovery ? (
                <div className="relative">
                  <KeyRound className="w-4 h-4 text-ds-ink-tertiary absolute left-3 top-2.5" />
                  <input
                    ref={recoveryInputRef}
                    id="login-recovery"
                    type="text"
                    autoComplete="off"
                    required
                    value={recoveryCode}
                    onChange={(e) => setRecoveryCode(e.target.value.toUpperCase())}
                    placeholder="例如 ABCD-EFGH-IJKL"
                    className="w-full pl-9 pr-3 py-2 text-sm font-mono tabular-nums tracking-wider bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                  />
                </div>
              ) : (
                <div className="relative">
                  <ShieldCheck className="w-4 h-4 text-ds-ink-tertiary absolute left-3 top-2.5" />
                  <input
                    ref={totpInputRef}
                    id="login-totp"
                    type="text"
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    maxLength={6}
                    required={totpRequired}
                    value={totpCode}
                    onChange={(e) => setTotpCode(e.target.value.replace(/\D/g, ''))}
                    placeholder="6 位动态口令"
                    className="w-full pl-9 pr-3 py-2 text-sm font-mono tabular-nums tracking-widest bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus"
                  />
                </div>
              )}
            </div>
          ) : (
            <button
              type="button"
              onClick={() => setShowTotp(true)}
              className="text-xs text-ds-ink-secondary hover:text-ds-brand transition-colors cursor-pointer"
            >
              填写 TOTP 动态验证码或恢复码（如已开启 2FA）
            </button>
          )}

          {cooldownSeconds > 0 && (
            <div
              role="status"
              className="flex items-center gap-2 text-xs text-ds-warning bg-ds-warning-soft border border-ds-warning/30 rounded-[var(--ds-radius-sm)] px-3 py-2 tabular-nums"
            >
              <Clock className="w-4 h-4 shrink-0" />
              <span>冷却倒计时：{formatCountdownMMSS(cooldownSeconds)}</span>
            </div>
          )}

          {error && (
            <div role="alert" className="text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-sm)] px-3 py-2">
              {error}
            </div>
          )}

          <button
            type="submit"
            disabled={submitting || cooldownSeconds > 0}
            className="w-full py-2.5 px-4 text-sm font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer tabular-nums"
          >
            {submitting
              ? '正在验证...'
              : cooldownSeconds > 0
                ? `等待 ${formatCountdownMMSS(cooldownSeconds)}`
                : '登录工作台'}
          </button>
        </form>
        <p className="mt-4 text-center text-xs text-ds-ink-secondary">
          AGPL-3.0-only · <a href="./source.tar.gz" download className="text-xs text-ds-ink-secondary hover:text-ds-brand underline">源码</a>
        </p>
      </div>
    </div>
  )
}
