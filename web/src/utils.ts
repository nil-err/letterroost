import DOMPurify from 'dompurify'
import {
  buildAllowedInlineImageSrcs,
  createInlineExpansionBudget,
  evaluateEmailImageSrc,
  extractAllowedInlineAttachmentSrcs,
  isSafeInlineImageType,
  MAX_INLINE_IMAGE_BYTES,
} from './inlineImages'

export {
  buildAllowedInlineImageSrcs,
  extractAllowedInlineAttachmentSrcs,
  MAX_INLINE_IMAGE_BYTES,
}

export interface AccountBadgeStyle {
  bg: string
  text: string
  border: string
  dot: string
}

const BADGE_PALETTE: AccountBadgeStyle[] = [
  { bg: 'bg-[var(--ds-domain-avatar-0-bg)]', text: 'text-[var(--ds-domain-avatar-0-fg)]', border: 'border-[var(--ds-domain-avatar-0-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-0-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-1-bg)]', text: 'text-[var(--ds-domain-avatar-1-fg)]', border: 'border-[var(--ds-domain-avatar-1-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-1-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-2-bg)]', text: 'text-[var(--ds-domain-avatar-2-fg)]', border: 'border-[var(--ds-domain-avatar-2-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-2-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-3-bg)]', text: 'text-[var(--ds-domain-avatar-3-fg)]', border: 'border-[var(--ds-domain-avatar-3-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-3-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-4-bg)]', text: 'text-[var(--ds-domain-avatar-4-fg)]', border: 'border-[var(--ds-domain-avatar-4-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-4-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-5-bg)]', text: 'text-[var(--ds-domain-avatar-5-fg)]', border: 'border-[var(--ds-domain-avatar-5-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-5-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-6-bg)]', text: 'text-[var(--ds-domain-avatar-6-fg)]', border: 'border-[var(--ds-domain-avatar-6-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-6-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-7-bg)]', text: 'text-[var(--ds-domain-avatar-7-fg)]', border: 'border-[var(--ds-domain-avatar-7-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-7-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-8-bg)]', text: 'text-[var(--ds-domain-avatar-8-fg)]', border: 'border-[var(--ds-domain-avatar-8-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-8-fg)]' },
  { bg: 'bg-[var(--ds-domain-avatar-9-bg)]', text: 'text-[var(--ds-domain-avatar-9-fg)]', border: 'border-[var(--ds-domain-avatar-9-fg)]/20', dot: 'bg-[var(--ds-domain-avatar-9-fg)]' },
]

export function getAccountBadgeStyle(accountName: string, sensitivity?: string): AccountBadgeStyle {
  if (sensitivity === 'work') {
    return { bg: 'bg-ds-danger-soft', text: 'text-ds-danger', border: 'border-ds-danger/25', dot: 'bg-ds-danger' }
  }
  let hash = 0
  for (let i = 0; i < accountName.length; i++) {
    hash = (hash * 31 + accountName.charCodeAt(i)) >>> 0
  }
  return BADGE_PALETTE[hash % BADGE_PALETTE.length]
}

export function formatRelativeDate(iso: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  const now = new Date()
  const sameDay =
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate()
  if (sameDay) {
    return d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
  }
  if (d.getFullYear() === now.getFullYear()) {
    return `${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
  }
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}

export function formatFullDateTime(iso: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  })
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`
}

export {
  REMOTE_STATUS_FILTER_OPTIONS,
  applyStateFilterToQuery,
  extractStateFilterFromQuery,
  getBatchRemoteActionState,
  getMessageRemoteActionState,
  hasInProgressRemoteRemoval,
  remoteRemoveModeLabel,
  stateBadgeInfo,
} from './remoteStatus'
export type {
  BatchRemoteActionState,
  BatchRemoteSubject,
  MessageRemoteActionState,
  MessageRemoteSubject,
  RemoteActionMode,
  RemoteStatusBadgeInfo,
  RemoteStatusFilterOption,
  RemoteStatusKind,
} from './remoteStatus'

export function syncLampClass(status: string): { dot: string; label: string } {
  switch (status) {
    case 'ok':
      return { dot: 'bg-ds-success', label: '同步正常' }
    case 'syncing':
      return { dot: 'bg-ds-warning animate-pulse', label: '同步中' }
    case 'auth_error':
      return { dot: 'bg-ds-danger', label: '认证失效' }
    case 'error':
      return { dot: 'bg-ds-danger', label: '同步异常' }
    case 'disabled':
      return { dot: 'bg-ds-ink-tertiary', label: '已停用' }
    default:
      return { dot: 'bg-ds-border-strong', label: '待配置/空闲' }
  }
}

export function isPreviewableImage(contentType: string): boolean {
  return isSafeInlineImageType(contentType)
}

export interface SanitizedEmailDoc {
  srcDoc: string
  blockedRemoteImages: number
}

/**
 * Second-layer client-side DOMPurify sanitization + strict <iframe sandbox=""> srcdoc builder.
 * External images (http://, https://, //) are stripped by default to block tracking pixels.
 * Authenticated inline cid: attachments are strictly allowlisted by the current message's
 * attachment list and bounded by a cumulative data-URI byte budget so repeated cid references
 * cannot bloat DOM memory and arbitrary ./api/... URLs can never trigger same-origin fetches.
 */
export function buildSandboxedEmailDoc(
  rawSanitizedHTML: string,
  allowRemoteImages: boolean,
  inlineImageMap?: Record<string, string>,
  allowedInlineSrcs?: ReadonlySet<string>,
): SanitizedEmailDoc {
  const cleanFragment = DOMPurify.sanitize(rawSanitizedHTML, {
    USE_PROFILES: { html: true },
    FORBID_TAGS: ['script', 'iframe', 'object', 'embed', 'form', 'input', 'button', 'meta', 'link', 'base', 'svg'],
    FORBID_ATTR: ['onerror', 'onload', 'onclick', 'onmouseover', 'srcdoc'],
  })

  const parser = new DOMParser()
  const doc = parser.parseFromString(cleanFragment, 'text/html')

  let blockedCount = 0
  const budget = createInlineExpansionBudget()
  const imgs = doc.querySelectorAll('img')
  imgs.forEach((img) => {
    const src = (img.getAttribute('src') || '').trim()
    const decision = evaluateEmailImageSrc(src, {
      allowRemoteImages,
      allowedInlineSrcs,
      inlineImageMap,
      budget,
    })
    switch (decision.action) {
      case 'keep':
        return
      case 'replace':
        img.setAttribute('src', decision.src)
        return
      case 'block_remote':
        blockedCount++
        img.removeAttribute('src')
        img.setAttribute('data-blocked-img', '1')
        if (!img.getAttribute('alt')) {
          img.setAttribute('alt', '[已拦截远程图片]')
        }
        img.setAttribute(
          'style',
          'display:inline-block;padding:2px 6px;border:1px dashed #cbd5e1;border-radius:4px;color:#64748b;font-size:12px;background:#f8fafc;',
        )
        return
      case 'strip':
        img.removeAttribute('src')
        if (decision.reason === 'budget_exceeded') {
          if (!img.getAttribute('alt')) {
            img.setAttribute('alt', '[内联图片超出大小限制]')
          }
          img.setAttribute(
            'style',
            'display:inline-block;padding:2px 6px;border:1px dashed #cbd5e1;border-radius:4px;color:#64748b;font-size:12px;background:#f8fafc;',
          )
        }
        return
    }
  })

  // Force all links inside sandboxed iframe to be safe target=_blank rel=noopener noreferrer.
  doc.querySelectorAll('a').forEach((a) => {
    a.setAttribute('target', '_blank')
    a.setAttribute('rel', 'noopener noreferrer')
  })

  const imgSrcCsp = allowRemoteImages ? 'https: http: data: blob:' : 'data: blob:'
  const csp = `default-src 'none'; img-src ${imgSrcCsp}; style-src 'unsafe-inline'; font-src data:;`

  const srcDoc = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="color-scheme" content="light only" />
<meta http-equiv="Content-Security-Policy" content="${csp}" />
<style>
  :root {
    color-scheme: light only;
  }
  html, body {
    margin: 0;
    padding: 0;
    background: #ffffff;
    color: #101828;
    font-family: system-ui, -apple-system, BlinkMacSystemFont, "SF Pro Text", "PingFang SC", "Hiragino Sans GB", "Noto Sans CJK SC", sans-serif;
    font-size: 14px;
    line-height: 1.65;
    word-wrap: break-word;
    overflow-wrap: anywhere;
  }
  img { max-width: 100%; height: auto; }
  pre, code { font-family: ui-monospace, "SFMono-Regular", Menlo, Consolas, monospace; font-size: 12.5px; }
  pre { background: #f0f2f5; color: #14181f; padding: 10px 12px; border-radius: 6px; overflow-x: auto; }
  blockquote { margin: 10px 0; padding-left: 12px; border-left: 3px solid #cbd2dc; color: #475467; }
  a { color: #1d4ed8; }
  table { max-width: 100%; border-collapse: collapse; }
</style>
</head>
<body>${doc.body.innerHTML}</body>
</html>`

  return { srcDoc, blockedRemoteImages: blockedCount }
}
