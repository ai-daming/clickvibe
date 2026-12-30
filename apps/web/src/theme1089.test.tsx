import { afterEach, describe, expect, it, vi } from 'vitest'

import { applyTheme, loadTheme, saveTheme, useTheme } from './theme'

// Issue #1089 failure contract: localStorage is best-effort. A restricted
// environment (privacy mode / denied storage) must silently degrade to the
// default 简洁主题 and never throw into the render path. saveTheme answers
// with the theme actually in effect (the request on success, the classic
// default when the write is denied), and useTheme syncs React state and the
// document root to that effective theme. loadTheme always answers from what
// was actually persisted — reads never trust a live-page attempt.

// The restricted-storage scenarios spy on the storage instance the app
// actually reads and writes (window.localStorage, the test stand-in), not on
// Storage.prototype: the stand-in is not an instance of Storage, so
// prototype spies would never bind to it.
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
    vi.spyOn(window.localStorage, 'getItem').mockImplementation(() => {
      throw new Error('storage denied')
    })
    expect(loadTheme()).toBe('classic')
  })

  it('keeps working when writing storage throws, without pretending it persisted', () => {
    vi.spyOn(window.localStorage, 'setItem').mockImplementation(() => {
      throw new Error('storage denied')
    })
    expect(() => saveTheme('rpg')).not.toThrow()
    // The write reports what is actually in effect: nothing was persisted,
    // so the effective theme is the classic default (also what a fresh
    // read / refresh will land on).
    expect(saveTheme('rpg')).toBe('classic')
    expect(loadTheme()).toBe('classic')
  })

  it('keeps the effective theme classic through the hook when writing throws', async () => {
    const { renderHook, act } = await import('@testing-library/react')
    const { default: React } = await import('react')
    vi.spyOn(window.localStorage, 'setItem').mockImplementation(() => {
      throw new Error('storage denied')
    })
    const { result } = renderHook(() => useTheme(), { wrapper: React.Fragment })
    expect(result.current[0]).toBe('classic')
    act(() => result.current[1]('rpg'))
    // React state and the document root follow the effective theme: a
    // denied write cannot make the page claim RPG.
    expect(result.current[0]).toBe('classic')
    expect(document.documentElement.dataset.theme).toBe('classic')
    expect(localStorage.getItem('cv-theme')).toBeNull()
  })

  it('a read-restricted environment still switches live and persists the write', async () => {
    const { renderHook, act } = await import('@testing-library/react')
    const { default: React } = await import('react')
    // Independent scenario: reads are denied but writes work (e.g. the
    // storage is writable yet unreadable back). The live page may switch
    // because the write succeeds; only the fresh-mount re-read degrades.
    vi.spyOn(window.localStorage, 'getItem').mockImplementation(() => {
      throw new Error('storage denied')
    })
    // Reads are denied, so persistence is asserted via a passthrough
    // write spy instead of a denied read.
    const setSpy = vi.spyOn(window.localStorage, 'setItem')
    const { result } = renderHook(() => useTheme(), { wrapper: React.Fragment })
    expect(result.current[0]).toBe('classic')
    act(() => result.current[1]('rpg'))
    expect(result.current[0]).toBe('rpg')
    expect(document.documentElement.dataset.theme).toBe('rpg')
    expect(setSpy).toHaveBeenCalledWith('cv-theme', 'rpg')
    // A fresh mount re-reads storage: the read denial still yields classic.
    const second = renderHook(() => useTheme(), { wrapper: React.Fragment })
    expect(second.result.current[0]).toBe('classic')
  })

  it('a fresh read reflects external rewrites of the persisted theme', () => {
    saveTheme('rpg')
    expect(loadTheme()).toBe('rpg')
    localStorage.setItem('cv-theme', 'classic')
    expect(loadTheme()).toBe('classic')
    localStorage.removeItem('cv-theme')
    expect(loadTheme()).toBe('classic')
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

  it('a fresh mount re-reads the persisted theme from storage', async () => {
    const { renderHook, act } = await import('@testing-library/react')
    const { default: React } = await import('react')
    const first = renderHook(() => useTheme(), { wrapper: React.Fragment })
    act(() => first.result.current[1]('rpg'))
    first.unmount()
    const second = renderHook(() => useTheme(), { wrapper: React.Fragment })
    // The fresh mount really reads storage: what was persisted is what loads.
    expect(second.result.current[0]).toBe('rpg')
  })
})
