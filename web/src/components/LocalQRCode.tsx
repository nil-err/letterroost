import { useMemo } from 'react'
import { encodeQRCode } from '../qr'

interface LocalQRCodeProps {
  value: string
  size?: number
  label?: string
}

export function LocalQRCode({ value, size = 180, label = '两步验证器二维码' }: LocalQRCodeProps) {
  const pathData = useMemo(() => {
    try {
      const qr = encodeQRCode(value)
      const quiet = 4
      const viewSize = qr.size + quiet * 2
      const parts: string[] = []
      for (let r = 0; r < qr.size; r++) {
        for (let c = 0; c < qr.size; c++) {
          if (qr.modules[r][c]) {
            parts.push(`M${c + quiet},${r + quiet}h1v1h-1z`)
          }
        }
      }
      return { viewSize, d: parts.join('') }
    } catch {
      return null
    }
  }, [value])

  if (!pathData) {
    return (
      <div className="p-3 text-xs text-ds-ink-secondary bg-ds-subtle rounded-[var(--ds-radius-sm)] border border-ds-border">
        二维码生成失败，请直接复制下方 Base32 密钥手动添加。
      </div>
    )
  }

  return (
    <div
      data-testid="totp-local-qr"
      className="inline-flex items-center justify-center p-2.5 bg-white rounded-[var(--ds-radius-md)] border border-ds-border"
    >
      <svg
        role="img"
        aria-label={label}
        width={size}
        height={size}
        viewBox={`0 0 ${pathData.viewSize} ${pathData.viewSize}`}
        shapeRendering="crispEdges"
      >
        <rect width={pathData.viewSize} height={pathData.viewSize} fill="#ffffff" />
        <path d={pathData.d} fill="#14181f" />
      </svg>
    </div>
  )
}
