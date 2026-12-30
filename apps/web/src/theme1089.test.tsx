import { afterEach, describe, expect, it, vi } from 'vitest'

import { applyTheme, loadTheme, saveTheme, useTheme } from './theme'

// Issue #1089 failure contract: localStorage is best-effort. A restricted
// environment (privacy mode / denied storage) must silently degrade to the
// in-memory default 简洁主题 and never throw into the render path.

afterEach(() => {
  localStorage.clear()
  vi.restoreAllMocks()
  document.documentElement.removeAttribute('data-theme')
})

describe('theme storage', () => {
  it('defaults to the classic theme when nothing is stored', () => {
    expect(loadTheme()).toBe('classic')
  })

  it('persists a chosen theme and reads it back', () => {
    saveTheme('rpg')
    expect(localStorage.getItem('cv-theme')).toBe('rpg')
    expect(loadTheme()).toBe('rpg')
    saveTheme('classic')
    expect(loadTheme()).toBe('classic')
  })

  it('ignores unknown stored values and falls back to classic', () => {
    localStorage.setItem('cv-theme', 'neon')
    expect(loadTheme()).toBe('classic')
  })

  it('falls back to the classic theme when reading storage throws', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new Error('storage denied')
    })
    expect(loadTheme()).toBe('classic')
  })

  it('keeps working when writing storage throws (in-memory fallback)', () => {
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('storage denied')
    })
    expect(() => saveTheme('rpg')).not.toThrow()
    // memoryTheme now serves the choice for this page load.
    expect(loadTheme()).toBe('rpg')
  })

  it('applyTheme reflects the theme on the document root', () => {
    applyTheme('rpg')
    expect(document.documentElement.dataset.theme).toBe('rpg')
    applyTheme('classic')
    expect(document.documentElement.dataset.theme).toBe('classic')
  })
})

describe('useTheme hook', () => {
  it('loads, changes and persists through the hook', async () => {
    const { renderHook, act } = await import('@testing-library/react')
    const { default: React } = await import('react')
    const { result } = renderHook(() => useTheme(), { wrapper: React.Fragment })
    expect(result.current[0]).toBe('classic')
    act(() => result.current[1]('rpg'))
    expect(result.current[0]).toBe('rpg')
    expect(localStorage.getItem('cv-theme')).toBe('rpg')
    expect(document.documentElement.dataset.theme).toBe('rpg')
  })
})
