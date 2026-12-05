import { describe, expect, it } from 'vitest'
import {
  adjacentTaskIndex,
  type ElementProbe,
  isInsideDialog,
  isPaletteChord,
  type KeyEventLike,
  resolveListKeyAction,
} from './keyboard'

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

describe('resolveListKeyAction', () => {
  it('maps j/k to movement and leaves Enter native', () => {
    expect(resolveListKeyAction(keyEvent({ key: 'j' }))).toBe('next')
    expect(resolveListKeyAction(keyEvent({ key: 'k' }))).toBe('prev')
    expect(resolveListKeyAction(keyEvent({ key: 'Enter' }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ key: 'ArrowDown' }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ key: 'J' }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ key: '' }))).toBeNull()
  })

  it('ignores events inside editable targets: input, textarea, select', () => {
    for (const tagName of ['INPUT', 'TEXTAREA', 'SELECT']) {
      expect(resolveListKeyAction(keyEvent({ target: el({ tagName }) }))).toBeNull()
    }
    expect(resolveListKeyAction(keyEvent({ target: el({ tagName: 'BUTTON' }) }))).toBe('next')
    expect(resolveListKeyAction(keyEvent({ target: el({ tagName: 'input' }) }))).toBeNull()
  })

  it('ignores contenteditable hosts and their descendants (inherited editability)', () => {
    const editor = el({ tagName: 'DIV', isContentEditable: true })
    expect(resolveListKeyAction(keyEvent({ target: editor }))).toBeNull()
    const span = el({ tagName: 'SPAN', parent: editor })
    expect(resolveListKeyAction(keyEvent({ target: span }))).toBeNull()
    const deep = el({ tagName: 'B', parent: span })
    expect(resolveListKeyAction(keyEvent({ target: deep }))).toBeNull()
    // Non-editable ancestors are fine.
    const section = el({ tagName: 'SECTION' })
    const link = el({ tagName: 'A', parent: section })
    expect(resolveListKeyAction(keyEvent({ target: link }))).toBe('next')
  })

  it('ignores IME composition events (isComposing and legacy keyCode 229)', () => {
    expect(resolveListKeyAction(keyEvent({ isComposing: true }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ keyCode: 229 }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ isComposing: false, keyCode: 74 }))).toBe('next')
  })

  it('ignores modifier chords (ctrl, meta, alt, shift)', () => {
    expect(resolveListKeyAction(keyEvent({ ctrlKey: true }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ metaKey: true }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ altKey: true }))).toBeNull()
    expect(resolveListKeyAction(keyEvent({ shiftKey: true }))).toBeNull()
  })

  it('ignores events already handled elsewhere', () => {
    expect(resolveListKeyAction(keyEvent({ defaultPrevented: true }))).toBeNull()
  })

  it('ignores keys pressed inside dialog surfaces', () => {
    const popup = el({ tagName: 'DIV', getAttribute: (name) => (name === 'role' ? 'dialog' : null) })
    expect(resolveListKeyAction(keyEvent({ target: el({ tagName: 'A', parent: popup }) }))).toBeNull()
    const native = el({ tagName: 'DIALOG' })
    expect(resolveListKeyAction(keyEvent({ target: native }))).toBeNull()
    const modal = el({ tagName: 'DIV', getAttribute: (name) => (name === 'aria-modal' ? 'true' : null) })
    expect(resolveListKeyAction(keyEvent({ target: el({ tagName: 'A', parent: modal }) }))).toBeNull()
    expect(
      resolveListKeyAction(keyEvent({ target: el({ tagName: 'A', getAttribute: () => 'alertdialog' }) })),
    ).toBeNull()
  })
})

describe('isInsideDialog', () => {
  it('detects dialog ancestors and rejects plain targets', () => {
    expect(isInsideDialog(el({ tagName: 'DIALOG' }))).toBe(true)
    expect(isInsideDialog(el({ tagName: 'DIV', getAttribute: (name) => (name === 'role' ? 'dialog' : null) }))).toBe(
      true,
    )
    expect(isInsideDialog(el({ tagName: 'DIV' }))).toBe(false)
    expect(isInsideDialog(null)).toBe(false)
  })
})

describe('adjacentTaskIndex (focus-based j/k movement)', () => {
  it('moves to the adjacent link within bounds', () => {
    expect(adjacentTaskIndex(0, 3, 'next')).toBe(1)
    expect(adjacentTaskIndex(1, 3, 'next')).toBe(2)
    expect(adjacentTaskIndex(2, 3, 'prev')).toBe(1)
    expect(adjacentTaskIndex(1, 3, 'prev')).toBe(0)
  })

  it('stays put at the boundaries so callers do not preventDefault there', () => {
    expect(adjacentTaskIndex(2, 3, 'next')).toBe(2) // j at the end
    expect(adjacentTaskIndex(0, 3, 'prev')).toBe(0) // k at the top
    expect(adjacentTaskIndex(0, 1, 'next')).toBe(0)
    expect(adjacentTaskIndex(0, 1, 'prev')).toBe(0)
  })

  it('never moves for out-of-range or empty inputs', () => {
    expect(adjacentTaskIndex(5, 3, 'next')).toBe(5)
    expect(adjacentTaskIndex(0, 0, 'next')).toBe(0)
  })
})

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
