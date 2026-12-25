export const MAX_INLINE_IMAGE_BYTES = 5 * 1024 * 1024
export const MAX_INLINE_DATA_URI_TOTAL_BYTES = 8 * 1024 * 1024
export const MAX_INLINE_DATA_URI_REPLACEMENTS = 24

const SAFE_RASTER_TYPES = new Set([
  'image/png',
  'image/jpeg',
  'image/jpg',
  'image/gif',
  'image/webp',
])

const SAFE_DATA_IMAGE_RE = /^data:image\/(?:png|jpeg|jpg|gif|webp);base64,[A-Za-z0-9+/=\s]+$/i

export interface InlineAttachmentDescriptor {
  id: string
  content_type: string
}

export interface InlineExpansionBudget {
  totalBytes: number
  replacements: number
  maxTotalBytes: number
  maxReplacements: number
}

export function createInlineExpansionBudget(
  maxTotalBytes = MAX_INLINE_DATA_URI_TOTAL_BYTES,
  maxReplacements = MAX_INLINE_DATA_URI_REPLACEMENTS,
): InlineExpansionBudget {
  return {
    totalBytes: 0,
    replacements: 0,
    maxTotalBytes,
    maxReplacements,
  }
}

export function isSafeInlineImageType(contentType: string): boolean {
  return SAFE_RASTER_TYPES.has((contentType || '').trim().toLowerCase())
}

export function isSafeDataImageURI(src: string): boolean {
  return SAFE_DATA_IMAGE_RE.test((src || '').trim())
}

/**
 * Builds the exact allowlist of relative inline attachment URLs derived strictly from the
 * current message's raster image attachments. Any other ./api/... URL is never allowlisted.
 */
export function buildAllowedInlineImageSrcs(
  messageId: string,
  attachments: readonly InlineAttachmentDescriptor[] | undefined,
): Set<string> {
  const allowed = new Set<string>()
  const cleanMsgId = (messageId || '').trim()
  if (!cleanMsgId || !attachments || attachments.length === 0) {
    return allowed
  }
  const encMsgId = encodeURIComponent(cleanMsgId)
  for (const att of attachments) {
    const attId = (att?.id || '').trim()
    if (!attId || !isSafeInlineImageType(att.content_type)) {
      continue
    }
    allowed.add(`./api/messages/${encMsgId}/attachments/${encodeURIComponent(attId)}?inline=1`)
  }
  return allowed
}

/**
 * Extracts only the allowlisted inline attachment URLs actually referenced in rawHTML.
 * Prevents arbitrary ./api/... URLs embedded in hostile email HTML from ever being fetched.
 */
export function extractAllowedInlineAttachmentSrcs(
  rawHTML: string,
  allowedSrcs: ReadonlySet<string>,
): string[] {
  if (!rawHTML || allowedSrcs.size === 0) return []
  const matches = rawHTML.match(/\.\/api\/messages\/[^"'\s<>]+\/attachments\/[^"'\s<>]+\?inline=1/g)
  if (!matches) return []
  const out: string[] = []
  const seen = new Set<string>()
  for (const candidate of matches) {
    if (!allowedSrcs.has(candidate) || seen.has(candidate)) {
      continue
    }
    seen.add(candidate)
    out.push(candidate)
    if (out.length >= MAX_INLINE_DATA_URI_REPLACEMENTS) {
      break
    }
  }
  return out
}

export type ImageSrcDecision =
  | { action: 'keep' }
  | { action: 'replace'; src: string }
  | { action: 'block_remote' }
  | { action: 'strip'; reason: 'disallowed_src' | 'unresolved_inline' | 'budget_exceeded' }

/**
 * Evaluates a single <img src> attribute against the message's strict inline attachment allowlist,
 * remote-image privacy setting, and cumulative data-URI expansion byte/count budget.
 */
export function evaluateEmailImageSrc(
  rawSrc: string,
  options: {
    allowRemoteImages: boolean
    allowedInlineSrcs?: ReadonlySet<string>
    inlineImageMap?: Readonly<Record<string, string>>
    budget: InlineExpansionBudget
  },
): ImageSrcDecision {
  const src = (rawSrc || '').trim()
  if (!src) {
    return { action: 'strip', reason: 'disallowed_src' }
  }

  const { allowRemoteImages, allowedInlineSrcs, inlineImageMap, budget } = options

  if (allowedInlineSrcs?.has(src)) {
    const resolved = inlineImageMap?.[src]
    if (!resolved || !isSafeDataImageURI(resolved)) {
      return { action: 'strip', reason: 'unresolved_inline' }
    }
    if (
      budget.replacements >= budget.maxReplacements ||
      budget.totalBytes + resolved.length > budget.maxTotalBytes
    ) {
      return { action: 'strip', reason: 'budget_exceeded' }
    }
    budget.replacements++
    budget.totalBytes += resolved.length
    return { action: 'replace', src: resolved }
  }

  if (isSafeDataImageURI(src)) {
    if (
      budget.replacements >= budget.maxReplacements ||
      budget.totalBytes + src.length > budget.maxTotalBytes
    ) {
      return { action: 'strip', reason: 'budget_exceeded' }
    }
    budget.replacements++
    budget.totalBytes += src.length
    return { action: 'keep' }
  }

  if (/^(https?:)?\/\//i.test(src)) {
    return allowRemoteImages ? { action: 'keep' } : { action: 'block_remote' }
  }

  // Strictly strip all non-allowlisted relative/same-origin URLs (e.g. ./api/auth/logout,
  // ./api/messages/other/..., /api/..., cid:, javascript:, etc.).
  return { action: 'strip', reason: 'disallowed_src' }
}
