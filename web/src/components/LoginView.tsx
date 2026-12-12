import { useState, type FormEvent } from 'react'
import { Lock, Mail, ShieldCheck } from '../icons'
import { api, ApiError } from '../api'
import type { AuthMe } from '../types'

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
    <div className="min-h-full flex items-center justify-center bg-[#F7F8FA] px-4 py-12">
      <div className="w-full max-w-sm bg-white border border-[#E4E7EC] rounded-xl p-7 shadow-xs">
        <div className="flex items-center gap-3 mb-6">
          <div className="w-10 h-10 rounded-lg bg-[#1D4ED8] text-white flex items-center justify-center shrink-0">
            <Mail className="w-5 h-5" />
          </div>
          <div>
            <h1 className="text-lg font-semibold text-[#101828] leading-tight">LetterRoost（信巢）</h1>
            <p className="text-xs text-[#667085] mt-0.5">本地优先多邮箱归档与分拣工作台</p>
          </div>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4">
          <div>
            <label htmlFor="login-user" className="block text-xs font-medium text-[#344054] mb-1.5">
              管理员账号
            </label>
            <input
              id="login-user"
              type="text"
              autoComplete="username"
              required
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              className="w-full px-3 py-2 text-sm bg-white border border-[#D0D5DD] rounded-lg focus:outline-none focus:ring-2 focus:ring-blue-500/20 focus:border-[#1D4ED8]"
            />
          </div>

          <div>
            <label htmlFor="login-pass" className="block text-xs font-medium text-[#344054] mb-1.5">
              口令
            </label>
            <div className="relative">
              <Lock className="w-4 h-4 text-[#98A2B3] absolute left-3 top-2.5" />
              <input
                id="login-pass"
                type="password"
                autoComplete="current-password"
                required
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder="输入管理员口令"
                className="w-full pl-9 pr-3 py-2 text-sm bg-white border border-[#D0D5DD] rounded-lg focus:outline-none focus:ring-2 focus:ring-blue-500/20 focus:border-[#1D4ED8]"
              />
            </div>
          </div>

          {showTotp || totpRequired ? (
            <div>
              <label htmlFor="login-totp" className="block text-xs font-medium text-[#344054] mb-1.5">
                两步验证码（TOTP 6 位）
              </label>
              <div className="relative">
                <ShieldCheck className="w-4 h-4 text-[#98A2B3] absolute left-3 top-2.5" />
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
                  className="w-full pl-9 pr-3 py-2 text-sm font-mono tracking-widest bg-white border border-[#D0D5DD] rounded-lg focus:outline-none focus:ring-2 focus:ring-blue-500/20 focus:border-[#1D4ED8]"
                />
              </div>
            </div>
          ) : (
            <button
              type="button"
              onClick={() => setShowTotp(true)}
              className="text-xs text-[#667085] hover:text-[#1D4ED8] transition-colors"
            >
              填写 TOTP 动态验证码（如已开启 2FA）
            </button>
          )}

          {error && (
            <div role="alert" className="text-xs text-[#B91C1C] bg-red-50 border border-red-200 rounded-lg px-3 py-2">
              {error}
            </div>
          )}

          <button
            type="submit"
            disabled={submitting}
            className="w-full py-2.5 px-4 text-sm font-medium text-white bg-[#1D4ED8] hover:bg-blue-800 disabled:opacity-50 rounded-lg transition-colors cursor-pointer"
          >
            {submitting ? '正在验证...' : '登录工作台'}
          </button>
        </form>
        <p className="mt-4 text-center text-xs text-[#475467]">AGPL-3.0-only · <a href="./source.tar.gz" download className="text-xs text-[#475467] underline">源码</a></p>
      </div>
    </div>
  )
}
