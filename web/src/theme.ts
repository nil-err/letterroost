import { useCallback, useEffect, useState } from 'react'

export type ThemeMode = 'system' | 'light' | 'dark'

export const THEME_STORAGE_KEY = 'ds_theme_mode'
const THEME_CHANGE_EVENT = 'ds-theme-mode-change'

export function normalizeThemeMode(raw: string | null | undefined): ThemeMode {
  if (raw === 'light' || raw === 'dark' || raw === 'system') {
    return raw
  }
  return 'system'
}

export function readStoredThemeMode(
  storage: Pick<Storage, 'getItem'> | null | undefined = typeof window !== 'undefined' ? window.localStorage : null,
): ThemeMode {
  if (!storage) return 'system'
  try {
    return normalizeThemeMode(storage.getItem(THEME_STORAGE_KEY))
  } catch {
    return 'system'
  }
}

export function applyThemeAttribute(
  mode: ThemeMode,
  root: { dataset: Record<string, string | undefined>; removeAttribute: (name: string) => void } | null | undefined =
    typeof document !== 'undefined' ? document.documentElement : null,
): void {
  if (!root) return
  if (mode === 'light' || mode === 'dark') {
    root.dataset.theme = mode
  } else {
    root.removeAttribute('data-theme')
  }
}

export function persistAndApplyThemeMode(mode: ThemeMode): void {
  applyThemeAttribute(mode)
  try {
    window.localStorage.setItem(THEME_STORAGE_KEY, mode)
  } catch {
    // Ignore storage quota or private mode errors.
  }
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent<ThemeMode>(THEME_CHANGE_EVENT, { detail: mode }))
  }
}

export function useThemeMode(): readonly [ThemeMode, (next: ThemeMode) => void] {
  const [mode, setModeState] = useState<ThemeMode>(() => readStoredThemeMode())

  useEffect(() => {
    applyThemeAttribute(mode)
  }, [mode])

  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (e.key === null || e.key === THEME_STORAGE_KEY) {
        const next = normalizeThemeMode(e.newValue)
        applyThemeAttribute(next)
        setModeState(next)
      }
    }
    const onCustom = (e: Event) => {
      const next = normalizeThemeMode((e as CustomEvent<string>).detail)
      setModeState(next)
    }
    window.addEventListener('storage', onStorage)
    window.addEventListener(THEME_CHANGE_EVENT, onCustom)
    return () => {
      window.removeEventListener('storage', onStorage)
      window.removeEventListener(THEME_CHANGE_EVENT, onCustom)
    }
  }, [])

  const setMode = useCallback((next: ThemeMode) => {
    setModeState(next)
    persistAndApplyThemeMode(next)
  }, [])

  return [mode, setMode] as const
}
