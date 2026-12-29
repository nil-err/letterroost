import { useEffect, useRef, useState, type FormEvent } from 'react'
import { Clock, Lock, ShieldCheck, X } from '../icons'
import { api, ApiError, type ReauthChallengeInfo } from '../api'
import type { ReauthResponse } from '../types'
import { formatCountdownMMSS } from '../securityHelpers'

interface ReauthModalProps {
  open: boolean
  challenge: ReauthChallengeInfo | null
  username?: string
  onVerified: (res: ReauthResponse) => void
  onCancel: () => void
}

export function ReauthModal({
  open,
  challenge,
  username,
  onVerified,
  onCancel,
}: ReauthModalProps) {
  const [password, setPassword] = useState('')
  const [error, setError] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [cooldownSeconds, setCooldownSeconds] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    if (!open) {
      setPassword('')
      setError('')
      setSubmitting(false)
      setCooldownSeconds(0)
      return
    }
    const timer = window.setTimeout(() => inputRef.current?.focus(), 30)
    return () => window.clearTimeout(timer)
  }, [open])

  useEffect(() => {
    if (!open) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !submitting) {
        onCancel()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [open, submitting, onCancel])

  useEffect(() => {
    if (cooldownSeconds <= 0) return
    const timer = window.setInterval(() => {
      setCooldownSeconds((prev) => (prev <= 1 ? 0 : prev - 1))
    }, 1000)
    return () => window.clearInterval(timer)
  }, [cooldownSeconds])

  if (!open) return null

  const windowMinutes = Math.max(1, Math.round((challenge?.windowSeconds || 600) / 60))

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault()
    if (cooldownSeconds > 0 || submitting) return
    setError('')
    setSubmitting(true)
    try {
      const res = await api.reauth(password)
      setPassword('')
      onVerified(res)
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.status === 429 && err.retryAfterSeconds) {
          setCooldownSeconds(err.retryAfterSeconds)
          setError('密码校验失败次数过多，请等待冷却倒计时结束后再试。')
        } else if (err.code === 'invalid_credentials') {
          setError('当前管理员密码不正确，请重试。')
        } else {
          setError(err.message)
        }
      } else {
        setError('无法连接到服务，请稍后重试。')
      }
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div
      data-testid="reauth-modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="reauth-modal-title"
      className="fixed inset-0 z-50 bg-ds-scrim flex items-center justify-center p-4"
      onClick={() => {
        if (!submitting) onCancel()
      }}
    >
      <div
        data-testid="reauth-modal"
        className="w-full max-w-md bg-ds-elevated border border-ds-border-strong rounded-[var(--ds-radius-xl)] shadow-xl overflow-hidden"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="px-5 py-4 border-b border-ds-border flex items-start justify-between gap-3 bg-ds-subtle/60">
          <div className="flex items-start gap-3">
            <div className="w-9 h-9 rounded-[var(--ds-radius-sm)] bg-ds-brand-soft text-ds-brand flex items-center justify-center shrink-0">
              <ShieldCheck className="w-5 h-5" />
            </div>
            <div>
              <h2 id="reauth-modal-title" className="text-sm font-semibold text-ds-ink">
                验证当前密码以继续
              </h2>
              <p className="text-xs text-ds-ink-secondary mt-0.5 leading-relaxed">
                此敏感操作受 {windowMinutes} 分钟安全复验窗保护，验证通过后将自动继续原操作，不丢失当前表单内容。
              </p>
            </div>
          </div>
          <button
            type="button"
            disabled={submitting}
            onClick={onCancel}
            aria-label="关闭安全复验弹窗"
            className="p-1 text-ds-ink-secondary hover:text-ds-ink rounded-[var(--ds-radius-xs)] cursor-pointer disabled:opacity-40"
          >
            <X className="w-4 h-4" />
          </button>
        </div>

        <form onSubmit={handleSubmit} className="p-5 space-y-4">
          {username && (
            <div className="text-xs text-ds-ink-secondary flex items-center justify-between px-3 py-2 bg-ds-subtle rounded-[var(--ds-radius-sm)] border border-ds-border">
              <span>当前账号</span>
              <span className="font-mono font-medium text-ds-ink">{username}</span>
            </div>
          )}

          <div>
            <label htmlFor="reauth-password" className="block text-xs font-medium text-ds-ink-secondary mb-1.5">
              当前管理员密码
            </label>
            <div className="relative">
              <Lock className="w-4 h-4 text-ds-ink-tertiary absolute left-3 top-2.5" />
              <input
                ref={inputRef}
                id="reauth-password"
                type="password"
                required
                autoComplete="current-password"
                disabled={submitting || cooldownSeconds > 0}
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder="输入当前管理员密码"
                className="w-full pl-9 pr-3 py-2 text-sm bg-ds-surface text-ds-ink placeholder:text-ds-ink-tertiary border border-ds-border-strong rounded-[var(--ds-radius-sm)] focus:outline-none focus:border-ds-border-focus disabled:opacity-50"
              />
            </div>
          </div>

          {cooldownSeconds > 0 && (
            <div
              role="status"
              data-testid="reauth-rate-limit-banner"
              className="flex items-center gap-2 text-xs text-ds-warning bg-ds-warning-soft border border-ds-warning/30 rounded-[var(--ds-radius-sm)] px-3 py-2 tabular-nums"
            >
              <Clock className="w-4 h-4 shrink-0" />
              <span>已触发安全限流，请等待 {formatCountdownMMSS(cooldownSeconds)} 后再试</span>
            </div>
          )}

          {error && (
            <div
              role="alert"
              className="text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-sm)] px-3 py-2"
            >
              {error}
            </div>
          )}

          <div className="flex items-center justify-end gap-2 pt-1">
            <button
              type="button"
              disabled={submitting}
              onClick={onCancel}
              className="px-3.5 py-2 text-xs font-medium text-ds-ink bg-ds-surface border border-ds-border-strong hover:bg-ds-subtle rounded-[var(--ds-radius-sm)] cursor-pointer disabled:opacity-50"
            >
              取消
            </button>
            <button
              type="submit"
              disabled={submitting || cooldownSeconds > 0 || !password}
              className="px-4 py-2 text-xs font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer tabular-nums"
            >
              {submitting
                ? '正在验证...'
                : cooldownSeconds > 0
                  ? `等待 ${formatCountdownMMSS(cooldownSeconds)}`
                  : '验证并继续'}
            </button>
          </div>
        </form>
      </div>
    </div>
  )
}
