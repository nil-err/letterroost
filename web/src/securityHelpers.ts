import type { MCPTokenDTO, SessionDTO } from './types'

export function formatCountdownMMSS(totalSeconds: number): string {
  const clamped = Math.max(0, Math.floor(totalSeconds))
  const mins = Math.floor(clamped / 60)
  const secs = clamped % 60
  return `${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`
}

export function getRemainingSeconds(isoTimestamp: string | null | undefined, nowMs = Date.now()): number {
  if (!isoTimestamp) return 0
  const target = Date.parse(isoTimestamp)
  if (!Number.isFinite(target)) return 0
  return Math.max(0, Math.floor((target - nowMs) / 1000))
}

export function isLegacyTokenPrefix(tok: Pick<MCPTokenDTO, 'token_prefix' | 'legacy_format'>): boolean {
  if (typeof tok.legacy_format === 'boolean') return tok.legacy_format
  return !tok.token_prefix.startsWith('lr_pat_')
}

export function formatShortDate(iso: string | null | undefined): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}

export function formatSessionTimestamp(iso: string | null | undefined): string {
  if (!iso) return '暂无记录'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return `${String(d.getMonth() + 1).padStart(2, '0')}/${String(d.getDate()).padStart(2, '0')} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

export function platformDisplayName(platform: string): string {
  switch (platform.toLowerCase()) {
    case 'ios':
      return 'iOS'
    case 'macos':
      return 'macOS'
    case 'web':
      return 'Web'
    default:
      return platform || 'Web'
  }
}

export function sortSessionsForDisplay(sessions: SessionDTO[]): SessionDTO[] {
  return [...sessions].sort((a, b) => {
    if (a.is_current !== b.is_current) return a.is_current ? -1 : 1
    const aTime = Date.parse(a.last_seen_at || a.created_at) || 0
    const bTime = Date.parse(b.last_seen_at || b.created_at) || 0
    return bTime - aTime
  })
}
