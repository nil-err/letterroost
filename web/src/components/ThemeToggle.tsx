import { Monitor, Moon, Sun } from '../icons'
import { useThemeMode, type ThemeMode } from '../theme'

interface ThemeToggleProps {
  compact?: boolean
}

const OPTIONS: readonly { value: ThemeMode; label: string; title: string }[] = [
  { value: 'system', label: '跟随系统', title: '跟随系统深浅色' },
  { value: 'light', label: '浅色', title: '切换为浅色主题' },
  { value: 'dark', label: '深色', title: '切换为柔和炭黑深色主题' },
]

function OptionIcon({ mode }: { mode: ThemeMode }) {
  if (mode === 'light') return <Sun className="w-3.5 h-3.5 shrink-0" />
  if (mode === 'dark') return <Moon className="w-3.5 h-3.5 shrink-0" />
  return <Monitor className="w-3.5 h-3.5 shrink-0" />
}

export function ThemeToggle({ compact = false }: ThemeToggleProps) {
  const [mode, setMode] = useThemeMode()

  return (
    <div
      role="group"
      aria-label="外观主题"
      data-testid={compact ? 'theme-toggle-header' : 'theme-toggle-settings'}
      className="inline-flex items-center rounded-[var(--ds-radius-md)] bg-ds-subtle border border-ds-border-strong p-0.5 gap-0.5"
    >
      {OPTIONS.map((opt) => {
        const active = mode === opt.value
        return (
          <button
            key={opt.value}
            type="button"
            aria-pressed={active}
            title={opt.title}
            data-theme-option={opt.value}
            onClick={() => setMode(opt.value)}
            className={`inline-flex items-center gap-1 rounded-[var(--ds-radius-xs)] text-xs font-medium transition-colors cursor-pointer ${
              compact ? 'px-2 py-1' : 'px-2.5 py-1.5'
            } ${
              active
                ? 'bg-ds-surface text-ds-brand shadow-xs'
                : 'text-ds-ink-secondary hover:text-ds-ink'
            }`}
          >
            <OptionIcon mode={opt.value} />
            <span className={compact ? 'hidden xl:inline' : ''}>{opt.label}</span>
          </button>
        )
      })}
    </div>
  )
}
