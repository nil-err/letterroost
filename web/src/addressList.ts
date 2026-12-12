import type { EmailAddress } from './types'

// RFC 5322 specials plus CJK full-width delimiters and control chars that require quoting display names.
const DISPLAY_NAME_NEEDS_QUOTES_RE = /[,;，；<>()@:\\"[\].\r\n]/

/**
 * Formats a single structured EmailAddress into an RFC 5322-style string.
 * Display names containing commas, semicolons, quotes, angle brackets, or other RFC 5322 specials
 * are automatically wrapped in double quotes with `\` and `"` escaped so commas inside display names
 * are never confused with recipient delimiters.
 */
export function formatAddress(addr: EmailAddress): string {
  const address = (addr.address || '').trim()
  if (!address) return ''
  const name = (addr.name || '').trim()
  if (!name) return address
  if (DISPLAY_NAME_NEEDS_QUOTES_RE.test(name)) {
    const escaped = name.replace(/\\/g, '\\\\').replace(/"/g, '\\"')
    return `"${escaped}" <${address}>`
  }
  return `${name} <${address}>`
}

/**
 * Formats a list of structured EmailAddress items into a comma-separated input string
 * with RFC 5322 quote escaping on display names.
 */
export function formatAddressList(addrs: readonly EmailAddress[]): string {
  return addrs.map(formatAddress).filter(Boolean).join(', ')
}

/**
 * Splits a recipient address list while respecting RFC 5322 double-quoted strings (`"..."`),
 * backslash escapes (`\"`, `\\`), and angle brackets (`<...>`).
 * Commas, semicolons (ASCII or full-width), and newlines inside quotes or angle brackets
 * NEVER split an address into multiple recipients.
 */
export function parseAddressList(raw: string): EmailAddress[] {
  const tokens: string[] = []
  let buf = ''
  let inQuotes = false
  let escaped = false
  let angleDepth = 0

  const flush = () => {
    const trimmed = buf.trim()
    if (trimmed) {
      tokens.push(trimmed)
    }
    buf = ''
  }

  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i]
    if (inQuotes) {
      buf += ch
      if (escaped) {
        escaped = false
      } else if (ch === '\\') {
        escaped = true
      } else if (ch === '"') {
        inQuotes = false
      }
      continue
    }

    if (ch === '"') {
      inQuotes = true
      buf += ch
      continue
    }
    if (ch === '<') {
      angleDepth += 1
      buf += ch
      continue
    }
    if (ch === '>') {
      if (angleDepth > 0) angleDepth -= 1
      buf += ch
      continue
    }
    if (
      angleDepth === 0 &&
      (ch === ',' || ch === ';' || ch === '，' || ch === '；' || ch === '\n' || ch === '\r')
    ) {
      flush()
      continue
    }
    buf += ch
  }
  flush()

  const out: EmailAddress[] = []
  for (const token of tokens) {
    const parsed = parseSingleAddress(token)
    if (parsed) {
      out.push(parsed)
    }
  }
  return out
}

function parseSingleAddress(token: string): EmailAddress | null {
  const trimmed = token.trim()
  if (!trimmed) return null

  // Locate the final unquoted `<...>` angle-addr so `<...>` inside a quoted display name cannot spoof the address.
  let inQuotes = false
  let escaped = false
  let curOpen = -1
  let lastOpen = -1
  let lastClose = -1

  for (let i = 0; i < trimmed.length; i++) {
    const ch = trimmed[i]
    if (inQuotes) {
      if (escaped) {
        escaped = false
      } else if (ch === '\\') {
        escaped = true
      } else if (ch === '"') {
        inQuotes = false
      }
      continue
    }
    if (ch === '"') {
      inQuotes = true
    } else if (ch === '<') {
      curOpen = i
    } else if (ch === '>' && curOpen >= 0) {
      lastOpen = curOpen
      lastClose = i
      curOpen = -1
    }
  }

  if (lastOpen >= 0 && lastClose > lastOpen && trimmed.slice(lastClose + 1).trim() === '') {
    const address = trimmed.slice(lastOpen + 1, lastClose).trim()
    if (!address) return null
    const rawName = trimmed.slice(0, lastOpen).trim()
    const name = unquoteDisplayName(rawName)
    return name ? { name, address } : { address }
  }

  return { address: trimmed }
}

function unquoteDisplayName(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed) return ''
  let out = ''
  let inQuotes = false
  let escaped = false
  for (let i = 0; i < trimmed.length; i++) {
    const ch = trimmed[i]
    if (inQuotes) {
      if (escaped) {
        out += ch
        escaped = false
      } else if (ch === '\\') {
        escaped = true
      } else if (ch === '"') {
        inQuotes = false
      } else {
        out += ch
      }
      continue
    }
    if (ch === '"') {
      inQuotes = true
    } else {
      out += ch
    }
  }
  if (escaped) {
    out += '\\'
  }
  return out.trim()
}
