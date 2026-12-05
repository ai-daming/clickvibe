/**
 * Keyboard decision layer shared by the tasks list (j/k/Enter) and the
 * command palette chord (Cmd/Ctrl+K).
 *
 * Everything here is structural and DOM-free so unit tests run without a
 * DOM: DOM `Element`s and `KeyboardEvent`s satisfy the probe/event shapes
 * directly, and components hand over real browser objects.
 *
 * Guards required for the task-list shortcuts:
 * - editable targets (input, textarea, select) — including descendants of
 *   contenteditable hosts and inherited editability (native
 *   `isContentEditable` reflects inheritance; the ancestor walk covers
 *   structural probes in tests),
 * - IME composition (`isComposing`, legacy keyCode 229),
 * - modifier chords (any of ctrl/meta/alt/shift),
 * - events already consumed elsewhere (`defaultPrevented`),
 * - modal dialog surfaces (the command palette handles its own keys).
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

const EDITABLE_TAGS = new Set(['INPUT', 'TEXTAREA', 'SELECT'])

function isEditableNode(node: ElementProbe | null | undefined): boolean {
  let current = node
  while (current !== null && current !== undefined) {
    if (current.isContentEditable === true) return true
    if (typeof current.tagName === 'string' && EDITABLE_TAGS.has(current.tagName.toUpperCase())) return true
    current = current.parentElement
  }
  return false
}

/**
 * True when the target is, or sits inside, a modal dialog surface (native
 * <dialog>, role="dialog"/"alertdialog", or aria-modal="true").
 */
export function isInsideDialog(target: ElementProbe | null): boolean {
  let current: ElementProbe | null | undefined = target
  while (current !== null && current !== undefined) {
    if (typeof current.tagName === 'string' && current.tagName.toUpperCase() === 'DIALOG') return true
    const role = current.getAttribute?.('role')
    if (role === 'dialog' || role === 'alertdialog') return true
    if (current.getAttribute?.('aria-modal') === 'true') return true
    current = current.parentElement
  }
  return false
}

/** Keys the task list reacts to. */
export type ListKeyAction = 'next' | 'prev'

/**
 * Resolve a j/k action for a task list, or null when the event must
 * stay untouched (editable targets, IME, modifiers, consumed events,
 * dialogs, or any other key).
 */
export function resolveListKeyAction(event: KeyEventLike): ListKeyAction | null {
  if (event.defaultPrevented) return null
  if (event.isComposing === true || event.keyCode === 229) return null
  if (event.ctrlKey || event.metaKey || event.altKey || event.shiftKey) return null
  if (isEditableNode(event.target)) return null
  if (isInsideDialog(event.target)) return null
  if (event.key === 'j') return 'next'
  if (event.key === 'k') return 'prev'
  return null
}

/**
 * Adjacent task-link index for focus-based j/k movement over real anchors.
 * Movement clamps at the ends: at a boundary the current index is returned
 * unchanged and the caller must NOT preventDefault, leaving the key to the
 * browser.
 */
export function adjacentTaskIndex(current: number, count: number, action: ListKeyAction): number {
  if (current < 0 || current >= count) return current
  const next = action === 'next' ? current + 1 : current - 1
  return next < 0 || next >= count ? current : next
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
