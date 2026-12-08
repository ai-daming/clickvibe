/**
 * Keyboard decision layer for the command palette chord (Cmd/Ctrl+K).
 *
 * Everything here is structural and DOM-free so unit tests run without a
 * DOM: DOM `Element`s and `KeyboardEvent`s satisfy the probe/event shapes
 * directly, and components hand over real browser objects.
 */

/** Structural element probe; DOM Elements satisfy this shape. */
export interface ElementProbe {
  tagName?: string
  /** Native editability flag; true reflects inherited contenteditable. */
  isContentEditable?: boolean
  getAttribute?(name: string): string | null
  parentElement?: ElementProbe | null
}

/** Structural key event; DOM KeyboardEvent satisfies this shape. */
export interface KeyEventLike {
  key: string
  ctrlKey: boolean
  metaKey: boolean
  altKey: boolean
  shiftKey: boolean
  isComposing?: boolean
  keyCode?: number
  defaultPrevented: boolean
  target: ElementProbe | null
}

/**
 * The explicit command palette chord: Ctrl+K or Cmd+K, with no further
 * modifiers, not under IME composition and not already consumed. Editable
 * targets are deliberately NOT a guard — the chord must work from any
 * focused element, including inputs.
 */
export function isPaletteChord(event: Omit<KeyEventLike, 'target'>): boolean {
  if (event.defaultPrevented) return false
  if (event.isComposing === true || event.keyCode === 229) return false
  if (event.ctrlKey === event.metaKey) return false
  if (event.altKey || event.shiftKey) return false
  return event.key === 'k' || event.key === 'K'
}
