import { useMemo, useState } from 'react'
import { AlertTriangle, ChevronDown, ChevronRight, RefreshCw, Settings } from '../icons'
import type { NavAccount } from '../types'
import { describeSyncIssue, formatSafeSyncDiagnostic, getSyncErrorAccounts } from '../syncAlert'

interface SyncAlertBannerProps {
  accounts: readonly NavAccount[] | undefined
  onRetryAccount: (accountId: string, accountName: string) => Promise<void>
  onOpenSettings: () => void
}

export function SyncAlertBanner({
  accounts,
  onRetryAccount,
  onOpenSettings,
}: SyncAlertBannerProps) {
  const errorAccounts = useMemo(() => getSyncErrorAccounts(accounts), [accounts])
  const [collapsed, setCollapsed] = useState(false)
  const [showDetails, setShowDetails] = useState(false)
  const [retryingIds, setRetryingIds] = useState<Record<string, boolean>>({})

  if (errorAccounts.length === 0) {
    return null
  }

  const hasAuthError = errorAccounts.some((acc) => describeSyncIssue(acc.sync_status, acc.last_error).severity === 'auth')
  const firstAcc = errorAccounts[0]
  const firstIssue = describeSyncIssue(firstAcc.sync_status, firstAcc.last_error)

  const handleRetry = async (acc: NavAccount) => {
    setRetryingIds((prev) => ({ ...prev, [acc.id]: true }))
    try {
      await onRetryAccount(acc.id, acc.name)
    } finally {
      setTimeout(() => {
        setRetryingIds((prev) => {
          const next = { ...prev }
          delete next[acc.id]
          return next
        })
      }, 600)
    }
  }

  const handleRetryAll = async () => {
    for (const acc of errorAccounts) {
      await handleRetry(acc)
    }
  }

  const toneClasses = hasAuthError
    ? 'bg-ds-danger-soft border-ds-danger/30 text-ds-danger'
    : 'bg-ds-warning-soft border-ds-warning/30 text-ds-warning'
  const iconClass = hasAuthError ? 'text-ds-danger' : 'text-ds-warning'

  if (collapsed) {
    return (
      <div
        role="alert"
        data-testid="sync-alert-banner"
        data-collapsed="true"
        className={`px-3 sm:px-4 py-1.5 border-b flex items-center justify-between gap-2 text-xs shrink-0 ${toneClasses}`}
      >
        <button
          type="button"
          data-testid="sync-alert-toggle"
          onClick={() => setCollapsed(false)}
          className="flex items-center gap-1.5 min-w-0 text-left font-medium hover:underline cursor-pointer"
        >
          <ChevronRight className="w-3.5 h-3.5 shrink-0" />
          <AlertTriangle className={`w-3.5 h-3.5 shrink-0 ${iconClass}`} />
          <span className="truncate">
            {errorAccounts.length === 1
              ? `邮箱同步异常：${firstAcc.name}（${firstIssue.badge}）`
              : `${errorAccounts.length} 个邮箱同步异常：${errorAccounts.map((a) => a.name).join('、')}`}
          </span>
        </button>
        <button
          type="button"
          onClick={onOpenSettings}
          className="inline-flex items-center gap-1 px-2 py-0.5 text-[11px] font-medium bg-ds-surface hover:bg-ds-subtle text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-xs)] shrink-0 cursor-pointer"
        >
          <Settings className="w-3 h-3" />
          去设置
        </button>
      </div>
    )
  }

  return (
    <div
      role="alert"
      data-testid="sync-alert-banner"
      data-collapsed="false"
      className={`px-3 sm:px-4 py-2 border-b text-xs shrink-0 ${toneClasses}`}
    >
      <div className="flex items-center justify-between gap-3 flex-wrap">
        <div className="flex items-center gap-2 min-w-0 flex-1">
          <AlertTriangle className={`w-4 h-4 shrink-0 ${iconClass}`} />
          <div className="min-w-0 flex items-center gap-1.5 flex-wrap">
            {errorAccounts.length === 1 ? (
              <>
                <span className="font-semibold">{firstAcc.name}</span>
                <span className="px-1.5 py-0.5 text-[10px] font-semibold rounded-[var(--ds-radius-xs)] bg-ds-surface/80 border border-current/25">
                  {firstIssue.badge}
                </span>
                <span className="text-[12px]">{firstIssue.summary}</span>
              </>
            ) : (
              <>
                <span className="font-semibold">{errorAccounts.length} 个邮箱同步异常：</span>
                <span className="truncate">{errorAccounts.map((a) => a.name).join('、')}</span>
              </>
            )}
          </div>
        </div>

        <div className="flex items-center gap-1.5 shrink-0">
          {errorAccounts.length === 1 ? (
            <button
              type="button"
              disabled={Boolean(retryingIds[firstAcc.id])}
              onClick={() => void handleRetry(firstAcc)}
              className="inline-flex items-center gap-1 px-2.5 py-1 text-[11px] font-medium bg-ds-surface hover:bg-ds-subtle text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] disabled:opacity-60 cursor-pointer"
            >
              <RefreshCw className={`w-3 h-3 ${retryingIds[firstAcc.id] ? 'animate-spin' : ''}`} />
              立即重试
            </button>
          ) : (
            <button
              type="button"
              onClick={() => void handleRetryAll()}
              className="inline-flex items-center gap-1 px-2.5 py-1 text-[11px] font-medium bg-ds-surface hover:bg-ds-subtle text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
            >
              <RefreshCw className="w-3 h-3" />
              全部重试
            </button>
          )}

          <button
            type="button"
            onClick={onOpenSettings}
            className="inline-flex items-center gap-1 px-2.5 py-1 text-[11px] font-medium bg-ds-surface hover:bg-ds-subtle text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            <Settings className="w-3 h-3" />
            去设置
          </button>

          <button
            type="button"
            data-testid="sync-alert-details-toggle"
            onClick={() => setShowDetails((v) => !v)}
            className="inline-flex items-center gap-0.5 px-2 py-1 text-[11px] font-medium hover:bg-ds-surface/40 rounded-[var(--ds-radius-sm)] cursor-pointer"
          >
            {showDetails ? <ChevronDown className="w-3 h-3" /> : <ChevronRight className="w-3 h-3" />}
            {showDetails ? '隐藏详情' : '详情'}
          </button>

          <button
            type="button"
            data-testid="sync-alert-toggle"
            onClick={() => setCollapsed(true)}
            className="px-2 py-1 text-[11px] opacity-85 hover:opacity-100 hover:bg-ds-surface/40 rounded-[var(--ds-radius-sm)] cursor-pointer"
            title="折叠同步提醒条"
          >
            收起
          </button>
        </div>
      </div>

      {showDetails && (
        <div className="mt-2 pt-2 border-t border-current/20 space-y-1.5">
          {errorAccounts.map((acc) => {
            const issue = describeSyncIssue(acc.sync_status, acc.last_error)
            const diagnostic = formatSafeSyncDiagnostic(acc.sync_status, acc.last_error)
            return (
              <div
                key={acc.id}
                className="flex items-start justify-between gap-2 bg-ds-surface rounded-[var(--ds-radius-sm)] px-2.5 py-1.5 border border-ds-border"
              >
                <div className="min-w-0 space-y-0.5">
                  <div className="flex items-center gap-1.5 flex-wrap">
                    <span className="font-semibold text-ds-ink">{acc.name}</span>
                    {acc.email && <span className="text-[11px] text-ds-ink-secondary">({acc.email})</span>}
                    <span className="px-1.5 py-0.5 text-[10px] font-medium rounded-[var(--ds-radius-xs)] bg-ds-danger-soft text-ds-danger border border-ds-danger/25">
                      {issue.badge}
                    </span>
                    <span className="text-[11px] text-ds-ink-secondary">{issue.summary}</span>
                  </div>
                  <div className="text-[11px] font-mono text-ds-ink-tertiary break-all">
                    {diagnostic}
                  </div>
                </div>
                <button
                  type="button"
                  disabled={Boolean(retryingIds[acc.id])}
                  onClick={() => void handleRetry(acc)}
                  className="inline-flex items-center gap-1 px-2 py-0.5 text-[11px] font-medium bg-ds-surface hover:bg-ds-subtle text-ds-ink border border-ds-border-strong rounded-[var(--ds-radius-xs)] shrink-0 disabled:opacity-60 cursor-pointer"
                >
                  <RefreshCw className={`w-3 h-3 ${retryingIds[acc.id] ? 'animate-spin' : ''}`} />
                  立即重试
                </button>
              </div>
            )
          })}
        </div>
      )}
    </div>
  )
}
