import { useState, type FormEvent } from 'react'
import { Lock, Mail, ShieldCheck } from '../icons'
import { api, ApiError } from '../api'
import type { AuthMe } from '../types'
import { ThemeToggle } from './ThemeToggle'

interface LoginViewProps {
  totpRequired: boolean
  onSuccess: (me: AuthMe) => void
}

export function LoginView({ totpRequired, onSuccess }: LoginViewProps) {
  const [username, setUsername] = useState('admin')
  const [password, setPassword] = useState('')
  const [totpCode, setTotpCode] = useState('')
  const [showTotp, setShowTotp] = useState(totpRequired)
  const [error, setError] = useState('')
  const [submitting, setSubmitting] = useState(false)

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault()
    setError('')
    setSubmitting(true)
    try {
      const me = await api.login(username.trim(), password, totpCode.trim())
      onSuccess(me)
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.totpRequired) {
          setShowTotp(true)
        }
        if (err.status === 429 && err.retryAfterSeconds) {
          setError(`登录失败次数过多，请在 ${err.retryAfterSeconds} 秒后重试。`)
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

          {showTotp || totpRequired ? (
            <div>
              <label htmlFor="login-totp" className="block text-xs font-medium text-ds-ink-secondary mb-1.5">
                两步验证码（TOTP 6 位）
              </label>
              <div className="relative">
                <ShieldCheck className="w-4 h-4 text-ds-ink-tertiary absolute left-3 top-2.5" />
                <input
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
            </div>
          ) : (
            <button
              type="button"
              onClick={() => setShowTotp(true)}
              className="text-xs text-ds-ink-secondary hover:text-ds-brand transition-colors cursor-pointer"
            >
              填写 TOTP 动态验证码（如已开启 2FA）
            </button>
          )}

          {error && (
            <div role="alert" className="text-xs text-ds-danger bg-ds-danger-soft border border-ds-danger/25 rounded-[var(--ds-radius-sm)] px-3 py-2">
              {error}
            </div>
          )}

          <button
            type="submit"
            disabled={submitting}
            className="w-full py-2.5 px-4 text-sm font-medium text-ds-on-fill bg-ds-brand-fill hover:bg-ds-brand-hover disabled:opacity-50 rounded-[var(--ds-radius-sm)] transition-colors cursor-pointer"
          >
            {submitting ? '正在验证...' : '登录工作台'}
          </button>
        </form>
        <p className="mt-4 text-center text-xs text-ds-ink-secondary">
          AGPL-3.0-only · <a href="./source.tar.gz" download className="text-xs text-ds-ink-secondary hover:text-ds-brand underline">源码</a>
        </p>
      </div>
    </div>
  )
}
