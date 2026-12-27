import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type { HistoryOutcome, HistoryPageResponse, Item } from '../../api/types'
import { dedupeByIssue } from './historyModel'

// #843: paged project history reader for the 历史 / 全部 list scopes. Each
// page is one GET /api/items/history?project=&cursor= call; the cursor is
// the server's opaque next_cursor token. A failed continuation keeps every
// already-loaded record and the cursor, so the failure is visible and the
// same page can be retried — it is never reported as empty or complete.

interface PageState {
  items: Item[]
  cursor: string
  partial: boolean
  reason: string
}

const EMPTY_PAGE: PageState = { items: [], cursor: '', partial: false, reason: '' }

export interface HistoryPages {
  /** Records loaded so far, scoped to this project and deduplicated. */
  items: Item[]
  /** First page in flight (fresh read). */
  loading: boolean
  /** Continuation page in flight. */
  loadingMore: boolean
  /** At least one read finished (success or kept-records failure). */
  loaded: boolean
  /** The very first page failed: no records are shown. */
  firstError: string | null
  /** A continuation failed: loaded records stay visible with the cause. */
  moreError: string | null
  /** The source only partially covered this project's history. */
  partial: boolean
  /** Redacted, human-readable note of the known history scope. */
  reason: string
  /** Another page exists (cursor present and readable). */
  hasMore: boolean
  /** Fetch the next page with the kept cursor. No-op on failure: use retry. */
  loadMore: () => void
  /** Re-attempt the exact failed continuation cursor. */
  retry: () => void
  /** Restart from the first page (刷新). */
  reload: () => void
}

export function useHistoryPages(project: string, enabled: boolean, outcome: HistoryOutcome | '' = ''): HistoryPages {
  const [page, setPage] = useState<PageState>(EMPTY_PAGE)
  const [loading, setLoading] = useState(false)
  const [loadingMore, setLoadingMore] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const [firstError, setFirstError] = useState<string | null>(null)
  const [moreError, setMoreError] = useState<string | null>(null)
  // Generation ticket: a late response from a superseded scope (project or
  // history enabled-ness changed mid-flight) is discarded and can never
  // overwrite the currently rendered project's records.
  const seq = useRef(0)
  // Mirror of the kept cursor so retry/loadMore never read stale state.
  const cursorRef = useRef('')

  // Issue #977: an active outcome filter narrows the server-side scan; a
  // changed filter restarts from the first page so stale records never mix
  // across filters. The cursor stays opaque and unchanged in shape.
  const filterSuffix = outcome ? `&outcome=${encodeURIComponent(outcome)}` : ''
  const read = useCallback(
    async (from: string) => {
      const mine = ++seq.current
      if (from === '') {
        setLoading(true)
        setFirstError(null)
      } else {
        setLoadingMore(true)
        setMoreError(null)
      }
      try {
        const d = await apiGet<HistoryPageResponse>(
          `/api/items/history?project=${encodeURIComponent(project)}&cursor=${encodeURIComponent(from)}${filterSuffix}`,
        )
        if (mine !== seq.current) return
        const fresh = (d.items ?? []).filter(
          (it) =>
            it &&
            it.project === project &&
            it.issue &&
            typeof it.issue.id === 'string' &&
            it.issue.id !== '' &&
            (!outcome || it.outcome === outcome),
        )
        const cursor = typeof d.next_cursor === 'string' ? d.next_cursor : ''
        cursorRef.current = cursor
        setPage((prev) => {
          const base = from === '' ? [] : prev.items
          return {
            items: dedupeByIssue([...base, ...fresh]),
            cursor,
            // Partial coverage is sticky: once a page reported a limited
            // source, a later complete page never clears the 已知历史 note.
            partial: prev.partial || d.partial === true,
            reason: prev.partial ? prev.reason || (typeof d.reason === 'string' ? d.reason : '') : typeof d.reason === 'string' ? d.reason : '',
          }
        })
        setLoaded(true)
      } catch (err) {
        if (mine !== seq.current) return
        const message = err instanceof Error ? err.message : '读取失败'
        // The failed continuation keeps page state untouched: records stay
        // on screen and the cursor stays retryable.
        if (from === '') setFirstError(message)
        else setMoreError(message)
      } finally {
        if (mine === seq.current) {
          setLoading(false)
          setLoadingMore(false)
        }
      }
    },
    [project, outcome],
  )

  useEffect(() => {
    // A disabled scope leaves its state alone; enabling, switching project or
    // changing the outcome filter restarts from the first page.
    if (!enabled || !project) return
    seq.current++
    cursorRef.current = ''
    setPage(EMPTY_PAGE)
    setLoaded(false)
    setFirstError(null)
    setMoreError(null)
    void read('')
  }, [enabled, project, outcome, read])

  const loadMore = useCallback(() => {
    if (!cursorRef.current || moreError || loading || loadingMore || firstError) return
    void read(cursorRef.current)
  }, [moreError, loading, loadingMore, firstError, read])

  const retry = useCallback(() => {
    if (firstError) {
      void read('')
      return
    }
    if (moreError && cursorRef.current) void read(cursorRef.current)
  }, [firstError, moreError, read])

  const reload = useCallback(() => {
    seq.current++
    cursorRef.current = ''
    setPage(EMPTY_PAGE)
    setLoaded(false)
    setFirstError(null)
    setMoreError(null)
    void read('')
  }, [read])

  return {
    items: page.items,
    loading,
    loadingMore,
    loaded,
    firstError,
    moreError,
    partial: page.partial,
    reason: page.reason,
    hasMore: !!page.cursor && !firstError,
    loadMore,
    retry,
    reload,
  }
}
