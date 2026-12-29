import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  THEME_STORAGE_KEY,
  applyThemeAttribute,
  normalizeThemeMode,
  readStoredThemeMode,
} from './theme.ts'

describe('Three-state theme protocol (ds_theme_mode)', () => {
  it('normalizes valid values and falls back to system for invalid inputs', () => {
    assert.equal(normalizeThemeMode('system'), 'system')
    assert.equal(normalizeThemeMode('light'), 'light')
    assert.equal(normalizeThemeMode('dark'), 'dark')
    assert.equal(normalizeThemeMode(''), 'system')
    assert.equal(normalizeThemeMode(null), 'system')
    assert.equal(normalizeThemeMode('sepia'), 'system')
  })

  it('reads from storage safely including when storage throws', () => {
    const fakeStorage = {
      getItem: (k: string) => (k === THEME_STORAGE_KEY ? 'dark' : null),
    }
    assert.equal(readStoredThemeMode(fakeStorage), 'dark')

    const throwingStorage = {
      getItem: () => {
        throw new Error('blocked')
      },
    }
    assert.equal(readStoredThemeMode(throwingStorage), 'system')
    assert.equal(readStoredThemeMode(null), 'system')
  })

  it('sets data-theme for explicit light/dark and removes it for system', () => {
    const attrs = new Map<string, string>()
    const root = {
      dataset: {} as Record<string, string | undefined>,
      removeAttribute: (name: string) => {
        attrs.delete(name)
        if (name === 'data-theme') {
          delete root.dataset.theme
        }
      },
    }

    applyThemeAttribute('dark', root)
    assert.equal(root.dataset.theme, 'dark')

    applyThemeAttribute('light', root)
    assert.equal(root.dataset.theme, 'light')

    applyThemeAttribute('system', root)
    assert.equal(root.dataset.theme, undefined)
  })
})
