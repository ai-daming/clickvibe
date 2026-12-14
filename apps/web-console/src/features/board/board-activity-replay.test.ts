import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { ApiFailure } from '@/lib/api-error'
import type { BoardAgentRef, BoardEvent, BoardEventPage, BoardEventQuery } from './board-activity-data'
import {
  BEFORE_FIRST,
  createReplayState,
  isReplayAtEnd,
  needsPage,
  ReplayEngine,
  type ReplayEngineOptions,
  type ReplayState,
  replayCutoff,
  replayFailureText,
  replayPosition,
  replayReducer,
  replaySliderMax,
  visibleEvents,
} from './board-activity-replay'

const AGENT: BoardAgentRef = {
  id: 'worker:w-1',
  name: 'Ada',
  role: 'worker',
  repo: 'ai-daming/clickvibe',
  issue: '#484',
  task_id: 't-1',
  label: 'board',
}

function event(n: number, at?: string): BoardEvent {
  return {
    event_key: `evt-${String(n).padStart(3, '0')}`,
    kind: n % 3 === 0 ? 'quote' : n % 2 === 0 ? 'read' : 'post',
    at: at ?? `2026-02-10T10:${String(Math.floor(n / 60)).padStart(2, '0')}:${String(n % 60).padStart(2, '0')}.000Z`,
    actor: AGENT,
    returned_posts: [],
  }
}

/** 45 ascending events; page size 30 → the boundary sits inside playback. */
const PAGE_SIZE = 30
const TOTAL = 45
function pageOf(from: number, to: number, nextCursor: string | undefined): BoardEventPage {
  return {
    items: Array.from({ length: to - from }, (_, index) => event(from + index)),
    next_cursor: nextCursor,
    total: TOTAL,
  }
}

interface FetchHandle {
  query: unknown
  signal: AbortSignal
  resolve: (page: BoardEventPage) => void
  reject: (cause: unknown) => void
}

/** Deferred fetcher: each call parks until the test resolves it. */
function deferredFetch() {
  const handles: FetchHandle[] = []
  const queries: string[] = []
  const fetchEvents = (query: BoardEventQuery, signal: AbortSignal) => {
    queries.push(query.cursor ?? 'first')
    return new Promise<BoardEventPage>((resolve, reject) => {
      handles.push({ query, signal, resolve, reject })
    })
  }
  return { handles, queries, fetchEvents }
}

function engineWith(fetchEvents: ReplayEngineOptions['fetchEvents']) {
  const engine = new ReplayEngine({
    scopeKey: 'k',
    scope: { view: 'global' },
    fetchEvents,
  })
  engine.start()
  return engine
}

function settledState(engine: ReplayEngine): ReplayState {
  return engine.getState()
}

beforeEach(() => {
  vi.useFakeTimers()
})

afterEach(() => {
  vi.useRealTimers()
})

async function deliver(handle: FetchHandle, page: BoardEventPage) {
  handle.resolve(page)
  await vi.advanceTimersByTimeAsync(0)
}

describe('replayReducer page lifecycle', () => {
  it('appends pages in server order without re-sorting, keeping equal timestamps stable', () => {
    let state = createReplayState('k')
    // 29 and 30 share the same RFC3339 second; the server's key order must win.
    const first = pageOf(0, PAGE_SIZE, 'c2')
    first.items[28] = event(28, '2026-02-10T11:00:00.000Z')
    first.items[29] = event(29, '2026-02-10T11:00:00.000Z')
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: undefined })
    state = replayReducer(state, { type: 'pageLoaded', scopeKey: 'k', cursor: undefined, page: first })
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: pageOf(PAGE_SIZE, TOTAL, undefined),
    })
    expect(state.events).toHaveLength(TOTAL)
    expect(state.events.map((entry) => entry.event_key)).toEqual(
      Array.from({ length: TOTAL }, (_, index) => event(index).event_key),
    )
    expect(state.events[28]?.at).toBe(state.events[29]?.at)
    expect(state.exhausted).toBe(true)
    expect(state.total).toBe(TOTAL)
  })

  it('rejects stale pages whose scope key or cursor no longer matches', () => {
    let state = createReplayState('k')
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: undefined })
    const stale = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'other',
      cursor: undefined,
      page: pageOf(0, 5, undefined),
    })
    expect(stale).toBe(state)
    const staleCursor = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'wrong',
      page: pageOf(0, 5, undefined),
    })
    expect(staleCursor).toBe(state)
    const applied = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: undefined,
      page: pageOf(0, 5, 'c2'),
    })
    expect(applied.events).toHaveLength(5)
  })

  it('deduplicates events already present instead of growing the prefix', () => {
    let state = createReplayState('k')
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: undefined })
    state = replayReducer(state, { type: 'pageLoaded', scopeKey: 'k', cursor: undefined, page: pageOf(0, 5, 'c2') })
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, { type: 'pageLoaded', scopeKey: 'k', cursor: 'c2', page: pageOf(3, 8, undefined) })
    expect(state.events.map((entry) => entry.event_key)).toEqual(
      Array.from({ length: 8 }, (_, index) => event(index).event_key),
    )
  })

  it('treats a self-referential cursor as exhausted instead of looping forever', () => {
    let state = createReplayState('k')
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: undefined })
    state = replayReducer(state, { type: 'pageLoaded', scopeKey: 'k', cursor: undefined, page: pageOf(0, 3, 'c2') })
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    // The server hands back the cursor that was requested: re-fetching it
    // could only loop, so the page must close the stream instead.
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: { items: pageOf(3, 6, undefined).items, next_cursor: 'c2', total: 9 },
    })
    expect(state.exhausted).toBe(true)
    expect(state.nextCursor).toBeUndefined()
    expect(state.events).toHaveLength(6)
  })
})

describe('replayReducer stepping, playback and prefix visibility', () => {
  function loadedState(): ReplayState {
    let state = createReplayState('k')
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: undefined })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: undefined,
      page: pageOf(0, PAGE_SIZE, 'c2'),
    })
    return state
  }

  it('starts before the first event: zero events, zero counts, null cutoff', () => {
    const state = loadedState()
    expect(state.index).toBe(BEFORE_FIRST)
    expect(visibleEvents(state)).toHaveLength(0)
    expect(replayPosition(state)).toBe(0)
    expect(replayCutoff(state)).toBeNull()
  })

  it('steps forward in stable server order and back without exposing the future', () => {
    let state = loadedState()
    state = replayReducer(state, { type: 'next' })
    state = replayReducer(state, { type: 'next' })
    expect(state.index).toBe(1)
    expect(visibleEvents(state)).toHaveLength(2)
    expect(replayCutoff(state)).toBe(event(1).event_key)
    state = replayReducer(state, { type: 'prev' })
    state = replayReducer(state, { type: 'prev' })
    state = replayReducer(state, { type: 'prev' })
    expect(state.index).toBe(BEFORE_FIRST)
    expect(visibleEvents(state)).toHaveLength(0)
    expect(replayCutoff(state)).toBeNull()
  })

  it('parks a deliberate seek at the page boundary and lands on it after the load', () => {
    let state = loadedState()
    state = replayReducer(state, { type: 'seek', index: PAGE_SIZE - 1 })
    state = replayReducer(state, { type: 'next' })
    // Next event lives on the second page: index must not move yet.
    expect(state.index).toBe(PAGE_SIZE - 1)
    expect(state.seekTarget).toBe(PAGE_SIZE)
    expect(needsPage(state)).toBe(true)
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: pageOf(PAGE_SIZE, TOTAL, undefined),
    })
    expect(state.index).toBe(PAGE_SIZE)
    expect(state.seekTarget).toBeUndefined()
    expect(visibleEvents(state)).toHaveLength(PAGE_SIZE + 1)
    expect(replayCutoff(state)).toBe(event(PAGE_SIZE).event_key)
  })

  it('seeks backwards immediately and never exposes future events', () => {
    let state = loadedState()
    state = replayReducer(state, { type: 'seek', index: 20 })
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: pageOf(PAGE_SIZE, TOTAL, undefined),
    })
    state = replayReducer(state, { type: 'seek', index: 3 })
    expect(state.index).toBe(3)
    expect(visibleEvents(state)).toHaveLength(4)
    // Even with all 45 events in memory, the visible prefix stays 4 long.
    expect(state.events).toHaveLength(TOTAL)
  })

  it('clamps a seek past the loaded end until pages arrive, then past the total', () => {
    let state = loadedState()
    // The server total bounds the seek: 500 clamps to the real last event.
    state = replayReducer(state, { type: 'seek', index: 500 })
    expect(state.seekTarget).toBe(TOTAL - 1)
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: pageOf(PAGE_SIZE, TOTAL, undefined),
    })
    expect(state.index).toBe(TOTAL - 1)
    expect(isReplayAtEnd(state)).toBe(true)
  })

  it('ticks playback forward, keeps stepping across the boundary and pauses at the end', () => {
    let state = loadedState()
    state = replayReducer(state, { type: 'play' })
    for (let index = 0; index < PAGE_SIZE; index += 1) state = replayReducer(state, { type: 'tick' })
    expect(state.index).toBe(PAGE_SIZE - 1)
    // Next tick parks the boundary seek while staying playing.
    state = replayReducer(state, { type: 'tick' })
    expect(state.index).toBe(PAGE_SIZE - 1)
    expect(state.seekTarget).toBe(PAGE_SIZE)
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: pageOf(PAGE_SIZE, TOTAL, undefined),
    })
    for (let index = 0; index < 20; index += 1) state = replayReducer(state, { type: 'tick' })
    expect(state.index).toBe(TOTAL - 1)
    expect(state.playing).toBe(false)
    expect(replayCutoff(state)).toBe(event(TOTAL - 1).event_key)
    expect(visibleEvents(state)).toHaveLength(TOTAL)
  })

  it('restarting from the end rewinds to before the first event', () => {
    let state = loadedState()
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: pageOf(PAGE_SIZE, TOTAL, undefined),
    })
    state = replayReducer(state, { type: 'seek', index: TOTAL - 1 })
    state = replayReducer(state, { type: 'play' })
    expect(state.index).toBe(BEFORE_FIRST)
    expect(replayCutoff(state)).toBeNull()
  })

  it('failure pauses playback, keeps the pending seek and retry resumes it', () => {
    let state = loadedState()
    // Park at the boundary so a real page load is pending, then fail it.
    state = replayReducer(state, { type: 'seek', index: PAGE_SIZE - 1 })
    state = replayReducer(state, { type: 'next' })
    expect(state.seekTarget).toBe(PAGE_SIZE)
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    const failure: ApiFailure = { kind: 'network', cause: 'timed out after 10s (request deadline)' }
    state = replayReducer(state, { type: 'loadFailed', scopeKey: 'k', cursor: 'c2', failure })
    expect(state.failure).toBe(failure)
    expect(state.playing).toBe(false)
    expect(state.index).toBe(PAGE_SIZE - 1)
    expect(state.seekTarget).toBe(PAGE_SIZE)
    state = replayReducer(state, { type: 'retry' })
    expect(state.failure).toBeUndefined()
    expect(needsPage(state)).toBe(true)
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: 'c2' })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: 'c2',
      page: pageOf(PAGE_SIZE, TOTAL, undefined),
    })
    expect(state.index).toBe(PAGE_SIZE)
  })

  it('reset switches the scope key and drops all local state', () => {
    const state = replayReducer(loadedState(), { type: 'reset', scopeKey: 'next' })
    expect(state.scopeKey).toBe('next')
    expect(state.events).toHaveLength(0)
    expect(state.index).toBe(BEFORE_FIRST)
    expect(replayCutoff(state)).toBeNull()
  })
})

describe('ReplayEngine', () => {
  it('loads pages on demand and advances with the timer at the configured speed', async () => {
    const fetch = deferredFetch()
    const engine = engineWith(fetch.fetchEvents)
    expect(fetch.queries).toEqual(['first'])
    await deliver(fetch.handles[0] as FetchHandle, pageOf(0, PAGE_SIZE, 'c2'))
    expect(settledState(engine).events).toHaveLength(PAGE_SIZE)

    engine.setSpeed(4)
    engine.play()
    await vi.advanceTimersByTimeAsync(250)
    expect(settledState(engine).index).toBe(0)
    await vi.advanceTimersByTimeAsync(250)
    expect(settledState(engine).index).toBe(1)

    // Step to the boundary; the next tick must request the second page.
    while (settledState(engine).index < PAGE_SIZE - 1) await vi.advanceTimersByTimeAsync(250)
    await vi.advanceTimersByTimeAsync(250)
    expect(settledState(engine).seekTarget).toBe(PAGE_SIZE)
    expect(fetch.queries).toEqual(['first', 'c2'])
    await deliver(fetch.handles[1] as FetchHandle, pageOf(PAGE_SIZE, TOTAL, undefined))
    expect(settledState(engine).index).toBe(PAGE_SIZE)
    engine.dispose()
  })

  it('seek triggers deliberate page loads and clamps past the end', async () => {
    const fetch = deferredFetch()
    const engine = engineWith(fetch.fetchEvents)
    await deliver(fetch.handles[0] as FetchHandle, pageOf(0, PAGE_SIZE, 'c2'))
    engine.seek(40)
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch.queries).toEqual(['first', 'c2'])
    await deliver(fetch.handles[1] as FetchHandle, pageOf(PAGE_SIZE, TOTAL, undefined))
    expect(settledState(engine).index).toBe(40)
    expect(replayCutoff(settledState(engine))).toBe(event(40).event_key)
    engine.seek(1000)
    expect(settledState(engine).index).toBe(TOTAL - 1)
    expect(isReplayAtEnd(settledState(engine))).toBe(true)
    engine.dispose()
  })

  it('aborts an in-flight request when disposed', async () => {
    const fetch = deferredFetch()
    const engine = engineWith(fetch.fetchEvents)
    const handle = fetch.handles[0] as FetchHandle
    expect(handle.signal.aborted).toBe(false)
    engine.dispose()
    expect(handle.signal.aborted).toBe(true)
    // A late resolution after dispose must not resurrect state.
    await deliver(handle, pageOf(0, 5, undefined))
    expect(settledState(engine).events).toHaveLength(0)
  })

  it('surfaces failures single-line bounded and resumes after retry', async () => {
    const fetch = deferredFetch()
    const engine = engineWith(fetch.fetchEvents)
    await deliver(fetch.handles[0] as FetchHandle, pageOf(0, 5, 'c2'))
    engine.play()
    await vi.advanceTimersByTimeAsync(1000)
    while (settledState(engine).index < 4 && settledState(engine).playing) await vi.advanceTimersByTimeAsync(1000)
    engine.next()
    expect(fetch.queries).toEqual(['first', 'c2'])
    const handle = fetch.handles[1] as FetchHandle
    handle.reject(new TypeError('fetch failed: connection reset by peer'))
    await vi.advanceTimersByTimeAsync(0)
    const failed = settledState(engine)
    expect(failed.failure?.kind).toBe('network')
    const text = replayFailureText(failed.failure as ApiFailure)
    expect(text).toMatch(/^Timeline replay page load failed: /)
    expect(text).not.toMatch(/\n/)
    engine.retry()
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch.queries).toEqual(['first', 'c2', 'c2'])
    await deliver(fetch.handles[2] as FetchHandle, pageOf(5, 8, undefined))
    expect(settledState(engine).events).toHaveLength(8)
    engine.dispose()
  })

  it('notifies subscribers on every applied transition', async () => {
    const fetch = deferredFetch()
    const engine = engineWith(fetch.fetchEvents)
    const seen: number[] = []
    const unsubscribe = engine.subscribe(() => seen.push(engine.getState().events.length))
    await deliver(fetch.handles[0] as FetchHandle, pageOf(0, 3, undefined))
    expect(seen.at(-1)).toBe(3)
    unsubscribe()
    engine.dispose()
  })
})

describe('replaySliderMax', () => {
  it('uses the server total once known and the loaded count before that', () => {
    const state = createReplayState('k')
    expect(replaySliderMax(state)).toBe(0)
    const loaded = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: undefined })
    const done = replayReducer(loaded, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: undefined,
      page: { items: pageOf(0, 10, undefined).items, next_cursor: undefined, total: 10 },
    })
    expect(replaySliderMax(done)).toBe(10)
  })
})
