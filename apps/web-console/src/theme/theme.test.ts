import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'
import {
  applyTheme,
  isThemePreference,
  readThemePreference,
  resolveTheme,
  resolveThemeStorage,
  systemPrefersDark,
  THEME_COLOR_HEX,
  THEME_STORAGE_KEY,
  type ThemeDocumentTarget,
  type ThemeStorage,
  writeThemePreference,
} from './theme'

interface FakeDoc extends ThemeDocumentTarget {
  toggles: Array<[string, boolean | undefined]>
  metaSets: string[]
}

/** Records classList.toggle and theme-color meta writes for assertions. */
function fakeDoc(withMeta = true): FakeDoc {
  const toggles: Array<[string, boolean | undefined]> = []
  const metaSets: string[] = []
  return {
    toggles,
    metaSets,
    documentElement: {
      dataset: {},
      classList: {
        toggle(name: string, force?: boolean) {
          toggles.push([name, force])
          return force === true
        },
      },
      style: {},
    },
    querySelector: () =>
      withMeta
        ? {
            setAttribute: (name: string, value: string) => {
              metaSets.push(`${name}=${value}`)
            },
          }
        : null,
  }
}

describe('resolveTheme', () => {
  it('follows the OS scheme only for the system preference', () => {
    expect(resolveTheme('system', true)).toBe('dark')
    expect(resolveTheme('system', false)).toBe('light')
    expect(resolveTheme('light', true)).toBe('light')
    expect(resolveTheme('dark', false)).toBe('dark')
  })
})

describe('isThemePreference', () => {
  it('accepts only the three stored values', () => {
    for (const value of ['system', 'light', 'dark']) expect(isThemePreference(value)).toBe(true)
    for (const value of [undefined, null, '', 'Light', 'DARK', 'contrast', 1])
      expect(isThemePreference(value)).toBe(false)
  })
})

describe('readThemePreference', () => {
  it('reads valid stored values', () => {
    const storage: ThemeStorage = {
      getItem: (key) => (key === THEME_STORAGE_KEY ? 'dark' : null),
      setItem: () => {},
    }
    expect(readThemePreference(storage)).toBe('dark')
  })

  it('defaults to system on missing storage, invalid values and null reads', () => {
    expect(readThemePreference(undefined)).toBe('system')
    const invalid: ThemeStorage = { getItem: () => 'midnight', setItem: () => {} }
    expect(readThemePreference(invalid)).toBe('system')
    const nothing: ThemeStorage = { getItem: () => null, setItem: () => {} }
    expect(readThemePreference(nothing)).toBe('system')
  })

  it('defaults to system when getItem throws', () => {
    const throwing: ThemeStorage = {
      getItem: () => {
        throw new DOMException('denied', 'SecurityError')
      },
      setItem: () => {},
    }
    expect(readThemePreference(throwing)).toBe('system')
  })
})

describe('writeThemePreference', () => {
  it('persists and reports success', () => {
    const written: string[] = []
    const storage: ThemeStorage = {
      getItem: () => null,
      setItem: (key, value) => {
        written.push(`${key}=${value}`)
      },
    }
    expect(writeThemePreference(storage, 'light')).toBe(true)
    expect(written).toEqual([`${THEME_STORAGE_KEY}=light`])
  })

  it('returns false without storage and survives setItem failures', () => {
    expect(writeThemePreference(undefined, 'dark')).toBe(false)
    const throwing: ThemeStorage = {
      getItem: () => null,
      setItem: () => {
        throw new DOMException('quota', 'QuotaExceededError')
      },
    }
    expect(writeThemePreference(throwing, 'dark')).toBe(false)
  })
})

describe('resolveThemeStorage', () => {
  it('returns localStorage when accessible', () => {
    const storage: ThemeStorage = { getItem: () => null, setItem: () => {} }
    expect(resolveThemeStorage({ localStorage: storage })).toBe(storage)
    expect(resolveThemeStorage({})).toBeUndefined()
    expect(resolveThemeStorage(undefined)).toBeUndefined()
  })

  it('returns undefined when the localStorage getter itself throws', () => {
    const hostile = {
      get localStorage(): ThemeStorage {
        throw new DOMException('denied', 'SecurityError')
      },
    }
    expect(resolveThemeStorage(hostile)).toBeUndefined()
  })
})

describe('systemPrefersDark', () => {
  it('reads matchMedia and treats missing/throwing APIs as light', () => {
    expect(systemPrefersDark({ matchMedia: (query) => ({ matches: query.includes('dark') && true }) })).toBe(true)
    expect(systemPrefersDark({ matchMedia: () => ({ matches: false }) })).toBe(false)
    expect(systemPrefersDark(undefined)).toBe(false)
    expect(systemPrefersDark({})).toBe(false)
    expect(
      systemPrefersDark({
        matchMedia: () => {
          throw new Error('no')
        },
      }),
    ).toBe(false)
  })
})

describe('applyTheme', () => {
  it('sets data-theme, the dark class, color-scheme and the theme-color meta', () => {
    const doc = fakeDoc()
    applyTheme('dark', doc)
    expect(doc.documentElement.dataset.theme).toBe('dark')
    expect(doc.toggles).toEqual([['dark', true]])
    expect(doc.documentElement.style.colorScheme).toBe('dark')
    expect(doc.metaSets).toEqual(['content=#0b0f18'])

    applyTheme('light', doc)
    expect(doc.documentElement.dataset.theme).toBe('light')
    expect(doc.toggles).toEqual([
      ['dark', true],
      ['dark', false],
    ])
    expect(doc.documentElement.style.colorScheme).toBe('light')
    expect(doc.metaSets).toEqual(['content=#0b0f18', 'content=#f8fafe'])
  })

  it('does not throw when the theme-color meta is absent', () => {
    const doc = fakeDoc(false)
    expect(() => applyTheme('dark', doc)).not.toThrow()
    expect(doc.documentElement.dataset.theme).toBe('dark')
  })
})

describe('THEME_COLOR_HEX', () => {
  it('covers both resolved themes', () => {
    expect(THEME_COLOR_HEX.light).toBe('#f8fafe')
    expect(THEME_COLOR_HEX.dark).toBe('#0b0f18')
  })
})

const BOOTSTRAP_START = '/* clickvibe:theme-bootstrap:start */'
const BOOTSTRAP_END = '/* clickvibe:theme-bootstrap:end */'

/** Execute the real index.html prepaint script against fake globals. */
function run(options: {
  stored?: string | null | undefined
  storageThrows?: boolean
  getItemThrows?: boolean
  matchMedia?: ((query: string) => { matches: boolean }) | undefined
  withMeta?: boolean
}): FakeDoc {
  const storage = options.storageThrows
    ? undefined // localStorage getter itself throws: property never resolves
    : {
        getItem: () => {
          if (options.getItemThrows) throw new DOMException('denied', 'SecurityError')
          return options.stored === undefined ? null : options.stored
        },
        setItem: () => {},
      }
  const windowObject = {
    get localStorage() {
      if (options.storageThrows) throw new DOMException('denied', 'SecurityError')
      return storage
    },
    matchMedia: options.matchMedia,
  }
  const doc = fakeDoc(options.withMeta !== false)
  new Function('window', 'document', BOOTSTRAP)(windowObject, doc)
  return doc
}

/** The module's runtime pipeline: read → resolve → apply. */
function runtimeTheme(options: { storage: ThemeStorage | undefined; systemDark: boolean }): FakeDoc {
  const doc = fakeDoc()
  applyTheme(resolveTheme(readThemePreference(options.storage), options.systemDark), doc)
  return doc
}

/**
 * The REAL inline prepaint script, extracted from the shipped index.html
 * via its script markers and executed here — no duplicated copy exists in
 * production source.
 */
const BOOTSTRAP: string = (() => {
  const html = readFileSync(fileURLToPath(new URL('../../index.html', import.meta.url)), 'utf8')
  const start = html.indexOf(BOOTSTRAP_START)
  const end = html.indexOf(BOOTSTRAP_END)
  if (start === -1 || end === -1 || end < start) {
    throw new Error('the inline theme bootstrap script was not found in index.html')
  }
  if (html.indexOf(BOOTSTRAP_START, start + 1) !== -1) {
    throw new Error('index.html must contain exactly one theme bootstrap script')
  }
  return html.slice(start + BOOTSTRAP_START.length, end).trim()
})()

describe('inline index.html theme bootstrap', () => {
  it('applies the stored dark preference before React paints', () => {
    const doc = run({ stored: 'dark', matchMedia: () => ({ matches: false }) })
    expect(doc.documentElement.dataset.theme).toBe('dark')
    expect(doc.toggles).toEqual([['dark', true]])
    expect(doc.documentElement.style.colorScheme).toBe('dark')
    expect(doc.metaSets).toEqual(['content=#0b0f18'])
  })

  it('stored light wins over a dark OS scheme', () => {
    const doc = run({ stored: 'light', matchMedia: () => ({ matches: true }) })
    expect(doc.documentElement.dataset.theme).toBe('light')
    expect(doc.toggles).toEqual([['dark', false]])
  })

  it('system preference resolves through matchMedia', () => {
    const doc = run({ stored: 'system', matchMedia: () => ({ matches: true }) })
    expect(doc.documentElement.dataset.theme).toBe('dark')
    const light = run({ stored: 'system', matchMedia: () => ({ matches: false }) })
    expect(light.documentElement.dataset.theme).toBe('light')
  })

  it('a missing matchMedia API falls back to light without crashing', () => {
    const doc = run({ stored: undefined, matchMedia: undefined })
    expect(doc.documentElement.dataset.theme).toBe('light')
  })

  it('renders even without a theme-color meta', () => {
    const doc = run({ stored: 'dark', withMeta: false })
    expect(doc.documentElement.dataset.theme).toBe('dark')
  })
})

describe('bootstrap parity with the runtime theme pipeline', () => {
  interface Scenario {
    name: string
    stored?: string | null | undefined
    storageThrows?: boolean
    getItemThrows?: boolean
    systemDark: boolean
  }

  const scenarios: Scenario[] = [
    { name: 'normal stored preference', stored: 'dark', systemDark: false },
    { name: 'invalid stored value', stored: 'midnight', systemDark: true },
    { name: 'throwing localStorage getter', storageThrows: true, systemDark: false },
    { name: 'throwing getItem', getItemThrows: true, systemDark: true },
    { name: 'nothing stored, light OS', stored: undefined, systemDark: false },
  ]

  for (const scenario of scenarios) {
    it(`matches runtime theme/meta state for: ${scenario.name}`, () => {
      const bootDoc = run({ ...scenario, matchMedia: () => ({ matches: scenario.systemDark }) })
      const storage: ThemeStorage | undefined = scenario.storageThrows
        ? undefined
        : {
            getItem: () => {
              if (scenario.getItemThrows) throw new DOMException('denied', 'SecurityError')
              return scenario.stored === undefined ? null : scenario.stored
            },
            setItem: () => {},
          }
      const runtimeDoc = runtimeTheme({ storage, systemDark: scenario.systemDark })
      expect(bootDoc.documentElement.dataset.theme).toBe(runtimeDoc.documentElement.dataset.theme)
      expect(bootDoc.documentElement.style.colorScheme).toBe(runtimeDoc.documentElement.style.colorScheme)
      expect(bootDoc.toggles).toEqual(runtimeDoc.toggles)
      expect(bootDoc.metaSets).toEqual(runtimeDoc.metaSets)
    })
  }

  it('uses the same storage key and theme colors as the runtime module', () => {
    expect(BOOTSTRAP).toContain(`'${THEME_STORAGE_KEY}'`)
    expect(BOOTSTRAP).toContain(`'${THEME_COLOR_HEX.light}'`)
    expect(BOOTSTRAP).toContain(`'${THEME_COLOR_HEX.dark}'`)
    // No duplicated copy ships in the module graph.
    const themeModule = readFileSync(fileURLToPath(new URL('./theme.ts', import.meta.url)), 'utf8')
    expect(themeModule).not.toContain(BOOTSTRAP_START)
    expect(themeModule).not.toContain('(function () {')
  })
})
