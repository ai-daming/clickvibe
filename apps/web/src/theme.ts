import { useCallback, useState } from 'react'

// Issue #1089: the console offers a pure presentation-layer theme switch
// (简洁默认 ⇄ 像素风 RPG). The theme never touches routing, business state
// or drafts: it is one string persisted to localStorage and reflected as a
// data-theme attribute on the document root, where the RPG CSS variable
// overrides in theme-rpg.css take over. Storage is best-effort: in a
// restricted environment (privacy mode, disabled storage) reads and writes
// fail silently and the theme degrades to the default 简洁主题 — the page
// and every business operation continue unaffected. There is deliberately
// no module-level cache: the React state owns the current page-load choice
// (so a failed persist still switches the live theme), while loadTheme
// always answers from storage so a fresh mount reflects what was really
// persisted — not what a previous attempt merely tried to save.

export type Theme = 'classic' | 'rpg'

const STORAGE_KEY = 'cv-theme'

function normalize(value: string | null): Theme | null {
  return value === 'rpg' || value === 'classic' ? value : null
}

export function loadTheme(): Theme {
  try {
    return normalize(window.localStorage.getItem(STORAGE_KEY)) ?? 'classic'
  } catch {
    return 'classic'
  }
}

export function saveTheme(theme: Theme): void {
  try {
    window.localStorage.setItem(STORAGE_KEY, theme)
  } catch {
    // Restricted storage: best-effort only. The caller's React state keeps
    // the choice alive for this page load; a refresh lands on whatever the
    // environment actually persisted (the default when nothing did).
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
