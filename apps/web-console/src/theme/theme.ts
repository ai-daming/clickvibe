/**
 * Theme resolution and persistence for the console.
 *
 * Three-state preference (`system` / `light` / `dark`) stored under
 * THEME_STORAGE_KEY. Storage access is defensive end to end: the
 * `window.localStorage` getter, `getItem` and `setItem` may all throw
 * (privacy mode, security policy). Read failures and invalid values fall
 * back to `system`; write failures keep the new selection in memory only.
 *
 * The first-paint script lives inline in index.html (wrapped in
 * clickvibe:theme-bootstrap markers); theme.test.ts extracts and executes
 * that real script and compares its result against this module's runtime
 * pipeline (readThemePreference → resolveTheme → applyTheme) for normal,
 * invalid, throwing-getter and throwing-getItem storage, so the prepaint
 * can never drift from React.
 */

export type ThemePreference = 'system' | 'light' | 'dark'

export type ResolvedTheme = 'light' | 'dark'

/** localStorage key for the persisted preference. */
export const THEME_STORAGE_KEY = 'clickvibe.console.theme'

/**
 * Browser-chrome accent color per resolved theme. The inline bootstrap and
 * applyTheme keep the `meta[name="theme-color"]` content in sync; the values
 * mirror the `--background` token of each theme.
 */
export const THEME_COLOR_HEX: Record<ResolvedTheme, string> = {
  light: '#f8fafe',
  dark: '#0b0f18',
}

export function isThemePreference(value: unknown): value is ThemePreference {
  return value === 'system' || value === 'light' || value === 'dark'
}

/** Collapse the preference against the current OS scheme. */
export function resolveTheme(preference: ThemePreference, systemDark: boolean): ResolvedTheme {
  if (preference === 'system') return systemDark ? 'dark' : 'light'
  return preference
}

/** Minimal storage surface the theme needs (never throws into callers). */
export interface ThemeStorage {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
}

/**
 * window.localStorage access is wrapped: the property getter itself can
 * throw in restricted contexts. Any failure means "no storage available"
 * and the preference stays in memory only.
 */
export function resolveThemeStorage(windowRef?: { localStorage?: ThemeStorage } | undefined): ThemeStorage | undefined {
  try {
    return windowRef?.localStorage
  } catch {
    return undefined
  }
}

/** Read the stored preference; invalid values and read failures are `system`. */
export function readThemePreference(storage: ThemeStorage | undefined): ThemePreference {
  if (storage === undefined) return 'system'
  try {
    const value = storage.getItem(THEME_STORAGE_KEY)
    return isThemePreference(value) ? value : 'system'
  } catch {
    return 'system'
  }
}

/**
 * Persist the preference. Returns false when no storage exists or the write
 * throws; callers keep the new selection in memory either way.
 */
export function writeThemePreference(storage: ThemeStorage | undefined, preference: ThemePreference): boolean {
  if (storage === undefined) return false
  try {
    storage.setItem(THEME_STORAGE_KEY, preference)
    return true
  } catch {
    return false
  }
}

/** Current OS scheme; false when matchMedia is missing or throws. */
export function systemPrefersDark(windowRef?: { matchMedia?: (query: string) => { matches: boolean } }): boolean {
  try {
    if (windowRef?.matchMedia === undefined) return false
    return windowRef.matchMedia('(prefers-color-scheme: dark)').matches === true
  } catch {
    return false
  }
}

/**
 * Minimal document surface used by applyTheme; `document` satisfies it
 * structurally, which keeps the application testable without a DOM.
 */
export interface ThemeDocumentTarget {
  documentElement: {
    dataset: { theme?: string }
    classList: { toggle(name: string, force?: boolean): boolean }
    style: { colorScheme?: string }
  }
  querySelector(selector: string): { setAttribute(name: string, value: string): void } | null
}

/**
 * Apply a resolved theme to the document root: `data-theme`, the `.dark`
 * class (Tailwind variant + Streamdown/Shiki dark keys), the CSS
 * `color-scheme` and the dynamic `meta[name="theme-color"]` content.
 */
export function applyTheme(resolved: ResolvedTheme, doc: ThemeDocumentTarget): void {
  const root = doc.documentElement
  root.dataset.theme = resolved
  root.classList.toggle('dark', resolved === 'dark')
  root.style.colorScheme = resolved
  const meta = doc.querySelector('meta[name="theme-color"]')
  if (meta !== null) meta.setAttribute('content', THEME_COLOR_HEX[resolved])
}
