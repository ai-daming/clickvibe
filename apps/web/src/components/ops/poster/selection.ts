import type { Passage } from './poster-text'

// DOM selection utilities for the board poster entry (issue #653).
//
// #652 renders post bodies through OpsPostMarkdown, so the DOM the user
// selects in no longer maps 1:1 onto the Markdown source characters the
// v1.21.0 poster used. Instead of source offsets, the poster entry works on
// the *visible* text of the rendered post: `readSelection` extracts that
// text once and reports the user's selection as a Passage (start/end
// offsets) on exactly that string. PosterDialog then receives the same
// body and the same Passage, so posterExcerpt's sanitising and slicing
// stay aligned with what the user actually saw and selected.

// Elements that end a visual line in the rendered post. The rendered DOM
// only carries the post's blank-line whitespace as text nodes (see
// OpsPostMarkdown's faithful-gaps plugin); tight blocks (adjacent list
// items, consecutive paragraphs) would otherwise concatenate in the
// extracted text, so each block contributes one trailing newline — the
// line break its own layout provides.
const BLOCK_TAGS = new Set([
  'P',
  'H1',
  'H2',
  'H3',
  'H4',
  'H5',
  'H6',
  'LI',
  'UL',
  'OL',
  'PRE',
  'BLOCKQUOTE',
  'DIV',
  'TABLE',
])

export interface WalkState {
  text: string
  // Start offset of each visited text node and child node in `text`.
  nodeOffsets: Map<Node, number>
  // Offset just past each visited node, for range boundaries that fall
  // after an element's children (offset === childNodes.length).
  nodeEnds: Map<Node, number>
}

function walk(node: Node, w: WalkState): void {
  if (node.nodeType === Node.TEXT_NODE) {
    const value = node.nodeValue ?? ''
    w.nodeOffsets.set(node, w.text.length)
    w.text += value
    w.nodeEnds.set(node, w.text.length)
    return
  }
  if (node.nodeType !== Node.ELEMENT_NODE) return
  const el = node as Element
  w.nodeOffsets.set(el, w.text.length)
  if (el.tagName === 'BR') {
    // A hard break is a line break with no text of its own.
    w.text += '\n'
    w.nodeEnds.set(el, w.text.length)
    return
  }
  for (const child of Array.from(el.childNodes)) walk(child, w)
  if (BLOCK_TAGS.has(el.tagName)) w.text += '\n'
  w.nodeEnds.set(el, w.text.length)
}

function walkRoot(root: Element): WalkState {
  const w: WalkState = { text: '', nodeOffsets: new Map(), nodeEnds: new Map() }
  for (const child of Array.from(root.childNodes)) walk(child, w)
  return w
}

// Map a Range boundary (container + offset) onto the extracted text.
// Text containers offset by characters; element containers offset by
// child index, resolving to the start of that child or, past the last
// child, to the end of the previous one.
function offsetAt(w: WalkState, container: Node, offset: number): number | null {
  if (container.nodeType === Node.TEXT_NODE) {
    const base = w.nodeOffsets.get(container)
    return base === undefined ? null : base + offset
  }
  if (container.nodeType !== Node.ELEMENT_NODE) return null
  const kids = container.childNodes
  if (offset < kids.length) {
    const base = w.nodeOffsets.get(kids[offset])
    return base === undefined ? null : base
  }
  if (offset > kids.length) return null
  if (kids.length === 0) return w.nodeOffsets.get(container) ?? null
  return w.nodeEnds.get(kids[kids.length - 1]) ?? null
}

export function extractVisibleText(el: Element): string {
  return walkRoot(el).text
}

// Resolve a live DOM selection (anchored inside `el`) onto the post's
// visible text. Returns null when the selection is empty, whitespace-only,
// outside `el`, or its boundaries cannot be mapped (e.g. inside a node the
// walk skipped); the caller then shows no poster-selection overlay.
export function readSelection(
  el: Element,
  range: Range,
): { body: string; passage: Passage } | null {
  const w = walkRoot(el)
  const start = offsetAt(w, range.startContainer, range.startOffset)
  const end = offsetAt(w, range.endContainer, range.endOffset)
  if (start === null || end === null || end <= start) return null
  if (!w.text.slice(start, end).trim()) return null
  return { body: w.text, passage: [start, end] }
}
