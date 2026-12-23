import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, apiGet } from '../../api/client'
import type { LogCoverageView } from '../../api/types'
import { eventTimeMs, parseTimelinePage, type ReplayLogEvent, type ReplayLogGap } from './logEvents'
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

interface TimelineScope {
  key: string
  state: TimelineState
  request?: symbol
  firstCursor?: string
  firstPageDropped: number
}

// A refresh can expose records between already loaded rows. Merge by ID
// first, then restore chronological order across the two snapshots.
function orderEvents(events: ReplayLogEvent[]): ReplayLogEvent[] {
  return events
    .map((event) => ({ event, time: eventTimeMs(event) ?? -Infinity }))
    .sort((a, b) => a.time - b.time)
    .map(({ event }) => event)
}

function combineCompleteness(previous?: boolean, next?: boolean): boolean | undefined {
  if (previous === false || next === false) return false
  if (previous === undefined || next === undefined) return undefined
  return true
}

export function useReplayTimeline(project: string, issue: string) {
  const key = `${project}\u0000${issue}`
  const [rendered, setRendered] = useState({ key, state: IDLE })
  const state = rendered.key === key ? rendered.state : IDLE
  const scope = useRef<TimelineScope | null>(null)

  useEffect(() => {
    scope.current = { key, state: IDLE, firstPageDropped: 0 }
    setRendered({ key, state: IDLE })
    return () => {
      scope.current = null
    }
  }, [key])

  // The active scope holds the latest cursor and request even before React
  // renders the update, so repeated clicks cannot start the same page twice.
  const publish = useCallback((target: TimelineScope, next: TimelineState) => {
    target.state = next
    setRendered({ key: target.key, state: next })
  }, [])

  const load = useCallback(
    async (cursor?: string) => {
      const active = scope.current
      if (active?.key !== key || active.request || (cursor && cursor !== active.state.nextCursor)) return

      const request = Symbol()
      active.request = request
      const isCurrent = () => scope.current === active && active.request === request
      const previous = active.state
      const refreshing = !cursor && previous.status === 'ready'

      if (cursor) {
        publish(active, { ...previous, olderLoading: true, olderError: null, notice: null })
      } else if (!refreshing) {
        publish(active, { ...IDLE, status: 'loading' })
      }

      try {
        let raw
        try {
          raw = await apiGet<unknown>(pagePath(project, issue, cursor))
        } catch (err) {
          if (!isCurrent()) return
          // Older deployments without the index use an unpaged read with
          // unknown coverage.
          if (cursor || !(err instanceof ApiError) || (err.status !== 501 && err.status !== 404)) throw err
          raw = await apiGet<unknown>(legacyPath(project, issue))
        }
        if (!isCurrent()) return

        const page = parseTimelinePage(raw)
        const events = page.events.filter((ev) =>
          (!ev.project || ev.project === project) && (!ev.issue || ev.issue === issue),
        )
        const dropped = page.dropped + page.events.length - events.length
        if (cursor) {
          publish(active, {
            ...previous,
            events: orderEvents(mergeOlderEvents(previous.events, events)),
            nextCursor: page.nextCursor,
            coverage: previous.coverage ?? page.coverage,
            complete: combineCompleteness(previous.complete, page.complete),
            incomplete: mergeGaps(previous.incomplete, page.incomplete),
            legacy: previous.legacy || page.legacy,
            dropped: previous.dropped + dropped,
            notice: null,
            olderLoading: false,
            olderError: null,
          })
          return
        }

        // An identical first cursor pins the same snapshot and boundary.
        // Keep its verified older pages and resume where pagination stopped.
        const sameFirstCursor = page.nextCursor !== undefined && page.nextCursor === active.firstCursor
        const keepProgress = sameFirstCursor && previous.nextCursor !== active.firstCursor
        publish(active, {
          ...IDLE,
          status: 'ready',
          events: refreshing ? orderEvents(mergeOlderEvents(events, previous.events)) : events,
          nextCursor: keepProgress ? previous.nextCursor : page.nextCursor,
          coverage: page.coverage,
          complete: keepProgress ? combineCompleteness(previous.complete, page.complete) : page.complete,
          incomplete: keepProgress ? mergeGaps(previous.incomplete, page.incomplete) : page.incomplete,
          legacy: page.legacy || (keepProgress && previous.legacy),
          dropped: dropped + (keepProgress ? previous.dropped - active.firstPageDropped : 0),
          olderError: sameFirstCursor ? previous.olderError : null,
        })
        active.firstCursor = page.nextCursor
        active.firstPageDropped = dropped
      } catch (err) {
        if (!isCurrent()) return
        const message = errorText(err)
        if (cursor) {
          publish(active, { ...active.state, olderLoading: false, olderError: message })
        } else if (refreshing) {
          publish(active, { ...previous, notice: `刷新日志时间线失败：${message}。已保留之前加载的记录。` })
        } else {
          publish(active, { ...IDLE, status: 'error', error: message })
        }
      } finally {
        if (isCurrent()) active.request = undefined
      }
    },
    [issue, key, project, publish],
  )

  const cancel = useCallback(() => {
    const active = scope.current
    if (active?.key !== key || !active.request) return

    active.request = undefined
    const current = active.state
    if (current.status === 'loading') {
      publish(active, { ...IDLE, status: 'cancelled', notice: '已取消加载日志时间线；本次结果未展示，完整性未知。' })
    } else if (current.olderLoading) {
      publish(active, {
        ...current,
        olderLoading: false,
        olderError: null,
        notice: '已取消加载更早记录；当前只显示已加载部分，完整性未知。',
      })
    } else {
      publish(active, { ...current, notice: '已取消刷新日志时间线。已保留之前加载的记录。' })
    }
  }, [key, publish])

  const refresh = useCallback(() => load(), [load])
  const loadOlder = useCallback(() => {
    const active = scope.current
    if (active?.key === key && active.state.nextCursor) void load(active.state.nextCursor)
  }, [key, load])

  const range: TimelineRange | null = useMemo(() => {
    if (state.status !== 'ready') return null
    return summarizeTimeline(state.events, {
      complete: state.complete,
      legacy: state.legacy,
      hasMore: Boolean(state.nextCursor),
      dropped: state.dropped,
    })
  }, [state.status, state.events, state.complete, state.legacy, state.nextCursor, state.dropped])

  return { state, range, load, refresh, loadOlder, cancel }
}
