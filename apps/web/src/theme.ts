import { useCallback, useState } from 'react'

// Issue #1089: the console offers a pure presentation-layer theme switch
// (简洁默认 ⇄ 像素风 RPG). The theme never touches routing, business state
// or drafts: it is one string persisted to localStorage and reflected as a
// data-theme attribute on the document root, where the RPG CSS variable
// overrides in theme-rpg.css take over. Storage is best-effort: in a
// restricted environment (privacy mode, disabled storage) reads and writes
// fail silently and the theme degrades to the in-memory default 简洁主题 —
// the page and every business operation continue unaffected.

export type Theme = 'classic' | 'rpg'

const STORAGE_KEY = 'cv-theme'

// In-memory fallback for restricted storage: the choice still works for the
// current page load, it just does not survive a refresh.
let memoryTheme: Theme | null = null

function normalize(value: string | null): Theme | null {
  return value === 'rpg' || value === 'classic' ? value : null
}

export function loadTheme(): Theme {
  if (memoryTheme) return memoryTheme
  try {
    return normalize(window.localStorage.getItem(STORAGE_KEY)) ?? 'classic'
  } catch {
    return 'classic'
  }
}

export function saveTheme(theme: Theme): void {
  memoryTheme = theme
  try {
    window.localStorage.setItem(STORAGE_KEY, theme)
  } catch {
    // Restricted storage: keep the in-memory default fallback, never throw.
  }
}

export function applyTheme(theme: Theme): void {
  document.documentElement.dataset.theme = theme
}

export function useTheme(): [Theme, (next: Theme) => void] {
  const [theme, setTheme] = useState<Theme>(() => loadTheme())
  const change = useCallback((next: Theme) => {
    setTheme(next)
    saveTheme(next)
    applyTheme(next)
  }, [])
  return [theme, change]
}
