import { describe, expect, it } from 'vitest'
import { type ElementProbe, isPaletteChord, type KeyEventLike } from './keyboard'

/** Minimal key event with everything off unless overridden. */
function keyEvent(overrides: Partial<KeyEventLike> = {}): KeyEventLike {
  return {
    key: 'j',
    ctrlKey: false,
    metaKey: false,
    altKey: false,
    shiftKey: false,
    defaultPrevented: false,
    target: null,
    ...overrides,
  }
}

function el(overrides: Partial<ElementProbe> & { parent?: ElementProbe } = {}): ElementProbe {
  const { parent, ...rest } = overrides
  return { parentElement: parent ?? null, ...rest }
}

describe('isPaletteChord', () => {
  it('accepts the explicit Ctrl+K and Cmd+K chords', () => {
    expect(isPaletteChord(keyEvent({ key: 'k', ctrlKey: true }))).toBe(true)
    expect(isPaletteChord(keyEvent({ key: 'K', ctrlKey: true }))).toBe(true)
    expect(isPaletteChord(keyEvent({ key: 'k', metaKey: true }))).toBe(true)
  })

  it('works from editable targets on the explicit chord', () => {
    const input = el({ tagName: 'INPUT' })
    expect(isPaletteChord(keyEvent({ key: 'k', metaKey: true, target: input }))).toBe(true)
  })

  it('rejects plain keys, other modifiers, IME and consumed events', () => {
    expect(isPaletteChord(keyEvent({ key: 'k' }))).toBe(false)
    expect(isPaletteChord(keyEvent({ key: 'j', ctrlKey: true }))).toBe(false)
    expect(isPaletteChord(keyEvent({ key: 'k', ctrlKey: true, metaKey: true }))).toBe(false)
    expect(isPaletteChord(keyEvent({ key: 'k', ctrlKey: true, altKey: true }))).toBe(false)
    expect(isPaletteChord(keyEvent({ key: 'k', metaKey: true, shiftKey: true }))).toBe(false)
    expect(isPaletteChord(keyEvent({ key: 'k', ctrlKey: true, isComposing: true }))).toBe(false)
    expect(isPaletteChord(keyEvent({ key: 'k', ctrlKey: true, keyCode: 229 }))).toBe(false)
    expect(isPaletteChord(keyEvent({ key: 'k', ctrlKey: true, defaultPrevented: true }))).toBe(false)
  })
})
