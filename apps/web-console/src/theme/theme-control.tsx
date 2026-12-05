import { createContext, type ReactNode, useCallback, useContext, useEffect, useId, useMemo, useState } from 'react'
import { cn } from '@/lib/utils'
import {
  applyTheme,
  isThemePreference,
  type ResolvedTheme,
  readThemePreference,
  resolveTheme,
  resolveThemeStorage,
  systemPrefersDark,
  type ThemePreference,
  writeThemePreference,
} from './theme'

/** Reactive theme controller shared through ThemeProvider. */
export interface ThemeController {
  preference: ThemePreference
  resolved: ResolvedTheme
  /** Persists best-effort; write failures keep the selection in memory. */
  setPreference(preference: ThemePreference): void
}

const ThemeContext = createContext<ThemeController | null>(null)

function currentWindow(): Window | undefined {
  return typeof window === 'undefined' ? undefined : window
}

/** Provider-less fallback so components render in tests and edge hosts. */
const fallbackController: ThemeController = {
  preference: 'system',
  resolved: systemPrefersDark(currentWindow()) ? 'dark' : 'light',
  setPreference: () => {},
}

/**
 * Theme provider: reads the stored preference once (read failures default
 * to `system`), tracks `prefers-color-scheme` changes while the preference
 * is `system`, applies the resolved theme to the document root (the inline
 * bootstrap already covered first paint) and persists changes best-effort.
 */
export function ThemeProvider({ children }: { children: ReactNode }) {
  const [preference, setPreferenceState] = useState<ThemePreference>(() =>
    readThemePreference(resolveThemeStorage(currentWindow())),
  )
  const [systemDark, setSystemDark] = useState<boolean>(() => systemPrefersDark(currentWindow()))

  // Track OS scheme changes so `system` follows live (and flips the theme
  // the moment the user changes it at OS level).
  useEffect(() => {
    const win = currentWindow()
    if (!win || typeof win.matchMedia !== 'function') return
    let media: MediaQueryList
    try {
      media = win.matchMedia('(prefers-color-scheme: dark)')
    } catch {
      return
    }
    const onChange = (event: MediaQueryListEvent) => setSystemDark(event.matches)
    setSystemDark(media.matches)
    if (typeof media.addEventListener === 'function') {
      media.addEventListener('change', onChange)
      return () => media.removeEventListener('change', onChange)
    }
    media.addListener(onChange)
    return () => media.removeListener(onChange)
  }, [])

  const resolved = resolveTheme(preference, systemDark)

  // Keep the document root in sync (data-theme, .dark class, color-scheme,
  // dynamic theme-color meta). Runs after first paint fixes any drift.
  useEffect(() => {
    const win = currentWindow()
    if (win !== undefined) applyTheme(resolved, win.document)
  }, [resolved])

  const setPreference = useCallback((next: ThemePreference) => {
    setPreferenceState(next)
    // Storage is best-effort: a failed write keeps the new selection in
    // memory (component state) and never surfaces as an error.
    writeThemePreference(resolveThemeStorage(currentWindow()), next)
  }, [])

  const controller = useMemo<ThemeController>(
    () => ({ preference, resolved, setPreference }),
    [preference, resolved, setPreference],
  )

  return <ThemeContext.Provider value={controller}>{children}</ThemeContext.Provider>
}

export function useTheme(): ThemeController {
  return useContext(ThemeContext) ?? fallbackController
}

export interface ThemeSelectProps {
  /** Stable data-testid for QA and unit assertions. */
  testId: string
  className?: string
}

/**
 * Accessible native select for the three-state theme preference. Native
 * popups inherit dark styling through the document `color-scheme`.
 */
export function ThemeSelect({ testId, className }: ThemeSelectProps) {
  const { preference, setPreference } = useTheme()
  const selectId = useId()
  return (
    <div className={cn('flex min-w-0 items-center gap-2', className)}>
      <label htmlFor={selectId} className="shrink-0 text-xs text-muted-foreground">
        Theme
      </label>
      <select
        id={selectId}
        name="theme"
        value={preference}
        onChange={(event) => {
          const next: unknown = event.target.value
          if (isThemePreference(next)) setPreference(next)
        }}
        data-testid={testId}
        className="h-10 min-w-0 flex-1 rounded-lg border border-input bg-transparent px-2 text-sm outline-none focus-visible:border-ring focus-visible:ring-ring/50 focus-visible:ring-3"
      >
        <option value="system">System</option>
        <option value="light">Light</option>
        <option value="dark">Dark</option>
      </select>
    </div>
  )
}
