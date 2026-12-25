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

const DATA_IMAGE_PREFIX_RE = /^data:image\/(?:png|jpeg|jpg|gif|webp);base64,/i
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
  validatedDataURIs: Map<string, boolean>
  validationCalls: number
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
    validatedDataURIs: new Map<string, boolean>(),
    validationCalls: 0,
  }
}

export function isSafeInlineImageType(contentType: string): boolean {
  return SAFE_RASTER_TYPES.has((contentType || '').trim().toLowerCase())
}

export function isSafeDataImageURI(src: string): boolean {
  const trimmed = (src || '').trim()
  return DATA_IMAGE_PREFIX_RE.test(trimmed) && SAFE_DATA_IMAGE_RE.test(trimmed)
}

function isSafeDataImageURICached(uri: string, budget: InlineExpansionBudget): boolean {
  let cache = budget.validatedDataURIs
  if (!cache) {
    cache = new Map<string, boolean>()
    budget.validatedDataURIs = cache
  }
  const cached = cache.get(uri)
  if (cached !== undefined) {
    return cached
  }
  budget.validationCalls = (budget.validationCalls || 0) + 1
  const valid = isSafeDataImageURI(uri)
  cache.set(uri, valid)
  return valid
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
    const resolved = inlineImageMap?.[src]?.trim()
    if (!resolved) {
      return { action: 'strip', reason: 'unresolved_inline' }
    }
    // Check replacement count and byte budget BEFORE any regex validation of large data URIs.
    if (
      budget.replacements >= budget.maxReplacements ||
      budget.totalBytes + resolved.length > budget.maxTotalBytes
    ) {
      return { action: 'strip', reason: 'budget_exceeded' }
    }
    if (!isSafeDataImageURICached(resolved, budget)) {
      return { action: 'strip', reason: 'unresolved_inline' }
    }
    budget.replacements++
    budget.totalBytes += resolved.length
    return { action: 'replace', src: resolved }
  }

  if (DATA_IMAGE_PREFIX_RE.test(src)) {
    // Check budget BEFORE full-payload base64 validation so repeated huge data URIs fail in O(1).
    if (
      budget.replacements >= budget.maxReplacements ||
      budget.totalBytes + src.length > budget.maxTotalBytes
    ) {
      return { action: 'strip', reason: 'budget_exceeded' }
    }
    if (!isSafeDataImageURICached(src, budget)) {
      return { action: 'strip', reason: 'disallowed_src' }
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
