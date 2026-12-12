// SPDX-License-Identifier: AGPL-3.0-only
import type { SVGProps } from 'react'

function glyph(d: string) {
  return function Glyph(props: SVGProps<SVGSVGElement>) {
    return (
      <svg aria-hidden="true" viewBox="0 0 24 24" width="24" height="24"
        fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round"
        strokeLinejoin="round" {...props}>
        <path d={d} />
      </svg>
    )
  }
}

export const AlertTriangle = glyph('M12 3 22 20H2Z M12 9v4m0 3v.4')
export const ArrowLeft = glyph('M10 5 3 12l7 7M3 12h18')
export const AtSign = glyph('M19 19a9 9 0 1 1 2-10q2 8-5 6V8m0 4a4 4 0 1 0-8 0 4 4 0 1 0 8 0')
export const Ban = glyph('M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0M6 6l12 12')
export const Bookmark = glyph('M6 3h12v18l-6-4-6 4Z')
export const BookmarkPlus = glyph('M6 3h12v18l-6-4-6 4Z M9 10h6m-3-3v6')
export const Bot = glyph('M4 8h16v11H4Z M12 8V4h3M8 12v2m8-2v2M2 12v3m20-3v3')
export const Check = glyph('M3 13l6 6L21 5')
export const CheckCircle2 = glyph('M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0M7 12l4 4 6-8')
export const ChevronDown = glyph('M5 9l7 7 7-7')
export const ChevronLeft = glyph('M15 5l-7 7 7 7')
export const ChevronRight = glyph('M9 5l7 7-7 7')
export const CloudOff = glyph('M3 3l18 18M7 7Q1 9 3 15q1 3 5 3h7M10 5q6-2 8 5 5 1 3 6')
export const Copy = glyph('M8 8h13v13H8Z M4 16H3V3h13v1')
export const Download = glyph('M12 3v12m-5-5 5 5 5-5M3 16v4h18v-4')
export const ExternalLink = glyph('M12 4H4v16h16v-8M11 13 21 3M14 3h7v7')
export const Eye = glyph('M2 12Q12-2 22 12 12 26 2 12ZM15 12a3 3 0 1 1-6 0 3 3 0 1 1 6 0')
export const FileCode = glyph('M5 2h9l5 5v15H5Z M10 10l-3 3 3 3m4-6 3 3-3 3')
export const FileEdit = glyph('M17 5V2H4v20h13v-3M8 17l1-4L19 3l3 3-10 10Z')
export const Filter = glyph('M3 4h18l-7 9v6l-4 2v-8Z')
export const Folder = glyph('M2 5h8l3 3h9v11H2Z')
export const FolderInput = glyph('M2 8V5h8l3 3h9v11H2v-2M2 13h11m-3-3 3 3-3 3')
export const FolderPlus = glyph('M2 5h8l3 3h9v11H2Z M9 13h6m-3-3v6')
export const Forward = glyph('M14 5l8 7-8 7v-4Q6 14 2 20 3 9 14 9Z')
export const HardDrive = glyph('M2 14l4-9h12l4 9v5H2ZM2 14h20M6 16.5h1m3 0h1')
export const History = glyph('M3 4v6h6M3 10a9 9 0 1 1 1 7M12 7v6l4 2')
export const Image = glyph('M3 4h18v16H3ZM3 17l6-6 5 5 3-3 4 4M16 8h1')
export const Inbox = glyph('M2 13l4-9h12l4 9v7H2ZM2 13h6l2 3h4l2-3h6')
export const KeyRound = glyph('M13 8a5 5 0 1 1 3 4L7 21H3v-4l3-3h3v-3ZM17 7h.4')
export const Layers = glyph('M2 8l10-5 10 5-10 5ZM2 12l10 5 10-5M2 16l10 5 10-5')
export const Loader2 = glyph('M21 12a9 9 0 1 1-9-9')
export const Lock = glyph('M5 10h14v11H5ZM8 10V7a4 4 0 1 1 8 0v3M12 14v3')
export const LogOut = glyph('M11 3H4v18h7M10 12h12m-5-5 5 5-5 5')
export const Mail = glyph('M2 5h20v14H2ZM2 6l10 8 10-8')
export const MailCheck = glyph('M11 19H2V5h20v6M2 6l10 7 10-7M14 18l3 3 5-7')
export const MailOpen = glyph('M2 9l10-7 10 7v12H2ZM2 10l10 6 10-6M2 21l7-7m6 0 7 7')
export const Menu = glyph('M3 6h18M3 12h18M3 18h18')
export const Paperclip = glyph('M8 13l8-8q3-3 5 1 1 2-2 5l-9 9q-4 3-7-1-2-3 1-6L14 3M8 13q-2 3 1 3l8-8')
export const PenSquare = glyph('M12 4H3v17h17v-8M9 15l1-4 9-9 3 3-9 9Z')
export const Pencil = glyph('M3 21l1-6L17 2l5 5L9 20ZM14 5l5 5')
export const Play = glyph('M6 3v18l15-9Z')
export const Plus = glyph('M3 12h18M12 3v18')
export const RefreshCw = glyph('M3 10a9 9 0 0 1 17-2M20 3v6h-6M21 14a9 9 0 0 1-17 2M4 21v-6h6')
export const Reply = glyph('M10 5l-8 7 8 7v-4q8-1 12 5Q21 9 10 9Z')
export const ReplyAll = glyph('M7 5l-6 7 6 7M13 5l-6 7 6 7v-4q6-1 9 5-1-11-9-11Z')
export const RotateCcw = glyph('M3 4v6h6M3 10a9 9 0 1 1 2 8')
export const RotateCw = glyph('M21 4v6h-6M21 10a9 9 0 1 0-2 8')
export const Save = glyph('M3 3h14l4 4v14H3ZM7 3v6h9V3M7 21v-8h10v8')
export const Search = glyph('M17 10a7 7 0 1 1-14 0 7 7 0 1 1 14 0M15 15l7 7')
export const Send = glyph('M2 10l20-8-8 20-3-9ZM11 13 22 2')
export const Settings = glyph('M2 6h4m5 0h11M2 12h12m5 0h3M2 18h6m5 0h9M6 4h5v4H6ZM14 10h5v4h-5ZM8 16h5v4H8Z')
export const ShieldAlert = glyph('M3 6l9-4 9 4q0 12-9 16Q3 18 3 6ZM12 7v5m0 3v.5')
export const ShieldCheck = glyph('M3 6l9-4 9 4q0 12-9 16Q3 18 3 6ZM8 12l3 3 5-6')
export const Sparkles = glyph('M10 3Q10 12 2 13q8 0 8 9 1-9 9-9-8-1-9-10ZM19 2v6m-3-3h6')
export const Star = glyph('M12 2l3 7 7 1-5 5 1 7-6-4-6 4 1-7-5-5 7-1Z')
export const Terminal = glyph('M2 4h20v16H2ZM6 9l3 3-3 3m6 0h5')
export const Trash2 = glyph('M3 6h18M6 6l1 15h10l1-15M9 6V3h6v3M10 10v7m4-7v7')
export const Webhook = glyph('M15 5a3 3 0 1 1-6 0 3 3 0 1 1 6 0M8 18a3 3 0 1 1-6 0 3 3 0 1 1 6 0M22 18a3 3 0 1 1-6 0 3 3 0 1 1 6 0M10 8l-4 7m8-7 4 7M8 18h8')
export const X = glyph('M5 5l14 14M19 5 5 19')
