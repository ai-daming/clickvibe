import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, apiGet } from '../../api/client'
import type { LogCoverageView } from '../../api/types'
import { parseTimelinePage, type ReplayLogEvent, type ReplayLogGap } from './logEvents'
import { TIMELINE_PAGE_SIZE, mergeOlderEvents, summarizeTimeline, type TimelineRange } from './timeline'

// On-demand timeline loader for one project+issue scope. Nothing here runs
// until the operator asks for the timeline; a failed or cancelled timeline
// read never clears the collaboration report it sits beside.

export type TimelineStatus = 'idle' | 'loading' | 'ready' | 'error' | 'cancelled'

export interface TimelineState {
  status: TimelineStatus
  events: ReplayLogEvent[]
  nextCursor?: string
  coverage?: LogCoverageView
  complete?: boolean
  incomplete?: ReplayLogGap[]
  legacy: boolean
  dropped: number
  error: string | null
  notice: string | null
  olderLoading: boolean
  olderError: string | null
}

const IDLE: TimelineState = {
  status: 'idle',
  events: [],
  legacy: false,
  dropped: 0,
  error: null,
  notice: null,
  olderLoading: false,
  olderError: null,
}

function pagePath(project: string, issue: string, cursor?: string): string {
  // The first read starts at page 1; every continuation follows the server's
  // cursor alone — sending page=1 alongside a cursor would contradict it.
  const v = cursor
    ? new URLSearchParams({ project, issue, limit: String(TIMELINE_PAGE_SIZE), cursor })
    : new URLSearchParams({ project, issue, page: '1', limit: String(TIMELINE_PAGE_SIZE) })
  return `/api/logs?${v.toString()}`
}

function legacyPath(project: string, issue: string): string {
  const v = new URLSearchParams({ project, issue })
  return `/api/logs?${v.toString()}`
}

function errorText(err: unknown): string {
  // Only ApiError messages are trusted for display: api/client.ts builds
  // them from local wording and never reads the error response body. Any
  // other Error could carry server internals, so it renders as a generic
  // notice instead.
  if (err instanceof ApiError) return err.message
  return '读取日志时间线失败'
}

/** Union gap lists across pages, de-duplicating identical gap entries. */
function mergeGaps(a?: ReplayLogGap[], b?: ReplayLogGap[]): ReplayLogGap[] | undefined {
  if (!a?.length) return b
  if (!b?.length) return a
  const seen = new Set(a.map(gapKey))
  const merged = [...a]
  for (const gap of b) {
    const key = gapKey(gap)
    if (seen.has(key)) continue
    seen.add(key)
    merged.push(gap)
  }
  return merged
}

function gapKey(gap: ReplayLogGap): string {
  return `${gap.scope}\u0000${gap.from ?? ''}\u0000${gap.to ?? ''}\u0000${gap.reason}`
}

export function useReplayTimeline(project: string, issue: string) {
  const [state, setState] = useState<TimelineState>(IDLE)
  const gen = useRef(0)
  const scope = useRef(`${project}\u0000${issue}`)

  // Scope change invalidates any in-flight page and clears the old scope's
  // timeline so another issue's rows can never render here.
  useEffect(() => {
    scope.current = `${project}\u0000${issue}`
    gen.current++
    setState(IDLE)
    return () => {
      gen.current++
    }
  }, [project, issue])

  const load = useCallback(
    async (cursor?: string) => {
      const mine = ++gen.current
      const myScope = `${project}\u0000${issue}`
      if (!cursor) {
        setState({ ...IDLE, status: 'loading' })
      } else {
        setState((s) => ({ ...s, olderLoading: true, olderError: null, notice: null }))
      }
      try {
        let page
        try {
          const raw = await apiGet<unknown>(pagePath(project, issue, cursor))
          if (mine !== gen.current || myScope !== scope.current) return
          page = parseTimelinePage(raw)
        } catch (err) {
          if (mine !== gen.current || myScope !== scope.current) return
          // An older deployment without the log index answers 501 (and an
          // unknown route 404): fall back to the legacy full read, which
          // carries no completeness metadata and is therefore marked as
          // legacy (unknown coverage) instead of complete.
          if (!cursor && err instanceof ApiError && (err.status === 501 || err.status === 404)) {
            const raw = await apiGet<unknown>(legacyPath(project, issue))
            if (mine !== gen.current || myScope !== scope.current) return
            page = parseTimelinePage(raw)
          } else {
            throw err
          }
        }
        if (mine !== gen.current || myScope !== scope.current) return
        if (cursor) {
          // Coverage stays the first page's snapshot: it describes the
          // index the whole read ran against, not one page. Completeness
          // and the gap list accumulate across every page so an early
          // gap is never overwritten by a later clean page; legacy pages
          // (no completeness flag) keep the whole read marked unknown.
          setState((s) => ({
            ...s,
            events: mergeOlderEvents(s.events, page.events),
            nextCursor: page.nextCursor,
            coverage: s.coverage ?? page.coverage,
            complete:
              s.complete === undefined
                ? page.complete
                : page.complete === undefined
                  ? undefined
                  : s.complete && page.complete,
            incomplete: mergeGaps(s.incomplete, page.incomplete),
            legacy: s.legacy || page.legacy,
            dropped: s.dropped + page.dropped,
            olderLoading: false,
            olderError: null,
          }))
        } else {
          setState({
            ...IDLE,
            status: 'ready',
            events: page.events,
            nextCursor: page.nextCursor,
            coverage: page.coverage,
            complete: page.complete,
            incomplete: page.incomplete,
            legacy: page.legacy,
            dropped: page.dropped,
          })
        }
      } catch (err) {
        if (mine !== gen.current || myScope !== scope.current) return
        const message = errorText(err)
        if (cursor) {
          // Keep the already loaded rows; the older range stays unloaded
          // and explicitly not complete.
          setState((s) => ({
            ...s,
            olderLoading: false,
            olderError: message,
          }))
        } else {
          setState({ ...IDLE, status: 'error', error: message })
        }
      }
    },
    [project, issue],
  )

  const cancel = useCallback(() => {
    gen.current++
    setState((s) => {
      if (s.status === 'loading') {
        return { ...IDLE, status: 'cancelled', notice: '已取消加载日志时间线；本次结果未展示，完整性未知。' }
      }
      if (s.olderLoading) {
        return {
          ...s,
          olderLoading: false,
          olderError: null,
          notice: '已取消加载更早记录；当前只显示已加载部分，完整性未知。',
        }
      }
      return s
    })
  }, [])

  const refresh = useCallback(() => load(), [load])
  const loadOlder = useCallback(() => {
    if (state.nextCursor) void load(state.nextCursor)
  }, [load, state.nextCursor])

  const range: TimelineRange | null = useMemo(() => {
    if (state.status !== 'ready') return null
    return summarizeTimeline(state.events, {
      complete: state.complete,
      legacy: state.legacy,
      hasMore: Boolean(state.nextCursor),
      dropped: state.dropped,
    })
  }, [state.status, state.events, state.complete, state.legacy, state.nextCursor, state.olderLoading])

  return { state, range, load, refresh, loadOlder, cancel }
}
