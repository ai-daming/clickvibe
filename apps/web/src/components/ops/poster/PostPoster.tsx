import { useEffect, useRef, useState } from 'react'
import type { PostView } from '../../../api/types'
import OpsPostMarkdown from '../OpsPostMarkdown'
import PosterDialog from './PosterDialog'
import type { Passage } from './poster-text'
import { extractVisibleText, readSelection } from './selection'

// PostPoster is the per-post poster entry on the board (issue #653): it
// wraps the Markdown-rendered post body, offers the whole-post
// 「生成海报」 button, and — when the user selects non-empty text across
// the rendered nodes (bold, code, links, list items…) — shows a
// 「选段生成海报」 overlay near the selection while the entry button's
// label switches to 「用选段生成」. Both entries open the shared
// PosterDialog with the post's full *visible* body and a Passage on that
// same body, so the poster content always matches what the user saw.
// Quotes and metadata live outside this body wrapper and never take part
// in the selection. Dialog rendering itself is PosterDialog's
// responsibility and is mocked in tests.

interface ResolvedSelection {
  body: string
  passage: Passage
  top: number
  left: number
}

interface PosterRequest {
  body: string
  selection?: Passage
}

// Same footprint as the v1.21.0 overlay button (icon + text, size-sm).
const OVERLAY_WIDTH = 132

export default function PostPoster({ post }: { post: PostView }) {
  const wrapRef = useRef<HTMLDivElement>(null)
  const bodyRef = useRef<HTMLDivElement>(null)
  const [selected, setSelected] = useState<ResolvedSelection | null>(null)
  const [request, setRequest] = useState<PosterRequest | null>(null)

  useEffect(() => {
    function changed() {
      const body = bodyRef.current
      const wrap = wrapRef.current
      const selection = window.getSelection()
      const range = selection && selection.rangeCount === 1 ? selection.getRangeAt(0) : null
      if (!body || !wrap || !range || range.collapsed || !body.contains(range.commonAncestorContainer)) {
        setSelected(null)
        return
      }
      const found = readSelection(body, range)
      if (!found) {
        setSelected(null)
        return
      }
      // Anchor the overlay above the selection's first client rect, kept
      // inside the body wrapper so it cannot overflow the card. jsdom has
      // no layout, so fall back to the wrapper origin there.
      const bounds = wrap.getBoundingClientRect()
      const rect = typeof range.getBoundingClientRect === 'function' ? range.getBoundingClientRect() : null
      setSelected({
        ...found,
        top: (rect?.top ?? bounds.top) - bounds.top,
        left: Math.max(0, Math.min((rect?.left ?? bounds.left) - bounds.left, bounds.width - OVERLAY_WIDTH)),
      })
    }
    document.addEventListener('selectionchange', changed)
    return () => document.removeEventListener('selectionchange', changed)
  }, [])

  // Clear the live selection when the dialog opens so closing it does not
  // leave a stale highlight or immediately re-trigger the overlay.
  function open(selection?: Passage) {
    const body = bodyRef.current
    if (!body || !post.text) return
    setRequest({ body: extractVisibleText(body), selection })
    window.getSelection()?.removeAllRanges()
    setSelected(null)
  }

  if (!post.text) return null
  return (
    <div className="mt-1 text-sm text-ink">
      <div ref={wrapRef} className="relative min-w-0">
        <div ref={bodyRef} data-testid={`poster-body-${post.id}`}>
          <OpsPostMarkdown text={post.text} />
        </div>
        {selected && (
          <button
            type="button"
            className="absolute z-20 -translate-y-full rounded-md bg-accent px-2 py-1 text-xs text-white shadow-md"
            style={{ top: selected.top - 5, left: selected.left }}
            data-testid="poster-selection"
            onMouseDown={(e) => e.preventDefault()}
            onClick={() => open(selected.passage)}
          >
            选段生成海报
          </button>
        )}
      </div>
      <div className="mt-1 flex justify-end">
        <button
          type="button"
          className="rounded-md border border-line px-2 py-1 text-xs text-inkMuted hover:text-ink"
          data-testid="poster-generate"
          aria-haspopup="dialog"
          title="也可以选中留言中的一段文字生成海报"
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => open(selected?.passage)}
        >
          {selected ? '用选段生成' : '生成海报'}
        </button>
      </div>
      {request && (
        <PosterDialog
          post={post}
          body={request.body}
          selection={request.selection}
          onClose={() => setRequest(null)}
        />
      )}
    </div>
  )
}
