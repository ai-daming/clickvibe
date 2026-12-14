import { useEffect, useMemo, useSyncExternalStore } from 'react'
import { type ApiFailure, asApiFailure } from '@/lib/api-error'
import {
  type BoardActivityScope,
  type BoardEvent,
  type BoardEventDirection,
  type BoardEventKind,
  type BoardEventPage,
  type BoardEventQuery,
  eventQueryForScope,
  type FetchBoardEvents,
} from './board-activity-data'

/**
 * Replay engine over the paged ascending event stream.
 *
 * The reducer here is the single source of truth and is fully synchronous;
 * page loads, the playback timer and cancellation live in `ReplayEngine`,
 * and `useReplayEngine` only binds its lifecycle to React. Events are never
 * re-sorted: pages append in exact server order, and replay visibility is a
 * prefix slice, so backing up or seeking can never expose a future event or
 * a count derived from one.
 */

export const REPLAY_SPEEDS = [0.5, 1, 2, 4] as const
export type ReplaySpeed = (typeof REPLAY_SPEEDS)[number]

/** Base cadence for speed 1; `interval = REPLAY_TICK_MS / speed`. */
export const REPLAY_TICK_MS = 1_000

/** Sentinel index: playback positioned before the first event. */
export const BEFORE_FIRST = -1

export interface ReplayState {
  scopeKey: string
  /** Ascending server order; append-only while the scope key matches. */
  events: BoardEvent[]
  /** Server total for the scope; -1 until the first page arrives. */
  total: number
  /** Cursor of the next unfetched page; undefined once exhausted. */
  nextCursor: string | undefined
  /** False until the first page request has been issued. */
  started: boolean
  exhausted: boolean
  loading: boolean
  /** Cursor of the request currently in flight (guards stale responses). */
  pendingCursor: string | undefined
  /** Current replay position; BEFORE_FIRST (-1) initially. */
  index: number
  playing: boolean
  speed: ReplaySpeed
  /** Deliberate seek still waiting for pages to arrive. */
  seekTarget: number | undefined
  failure: ApiFailure | undefined
}

export function createReplayState(scopeKey: string): ReplayState {
  return {
    scopeKey,
    events: [],
    total: -1,
    nextCursor: undefined,
    started: false,
    exhausted: false,
    loading: false,
    pendingCursor: undefined,
    index: BEFORE_FIRST,
    playing: false,
    speed: 1,
    seekTarget: undefined,
    failure: undefined,
  }
}

export type ReplayAction =
  | { type: 'reset'; scopeKey: string }
  | { type: 'loadStarted'; scopeKey: string; cursor: string | undefined }
  | { type: 'pageLoaded'; scopeKey: string; cursor: string | undefined; page: BoardEventPage }
  | { type: 'loadFailed'; scopeKey: string; cursor: string | undefined; failure: ApiFailure }
  | { type: 'retry' }
  | { type: 'play' }
  | { type: 'pause' }
  | { type: 'tick' }
  | { type: 'next' }
  | { type: 'prev' }
  | { type: 'seek'; index: number }
  | { type: 'setSpeed'; speed: ReplaySpeed }

/** True when another page request should be issued for this state. */
export function needsPage(state: ReplayState): boolean {
  if (state.exhausted || state.loading) return false
  if (!state.started) return true
  if (state.seekTarget !== undefined) return true
  return state.playing && state.index + 1 >= state.events.length
}

/** Cursor to request next: undefined only for the very first page. */
export function nextPageCursor(state: ReplayState): string | undefined {
  return state.started ? state.nextCursor : undefined
}

function clampIndex(index: number, state: ReplayState): number {
  // Forward clamp uses the server total — never the loaded count: seeking
  // past the loaded prefix must park a pending seek, not land early.
  const upper = state.total >= 0 ? state.total - 1 : Number.POSITIVE_INFINITY
  return Math.max(BEFORE_FIRST, Math.min(index, upper))
}

/**
 * One step forward. Advances inside the loaded prefix immediately; at the
 * end of loaded pages it parks a deliberate seek so the next page load
 * lands exactly on the next event — never a blind skip.
 */
function stepForward(state: ReplayState): ReplayState {
  const next = state.index + 1
  if (next < state.events.length) return { ...state, index: next }
  if (state.exhausted) return state
  return { ...state, seekTarget: next }
}

export function replayReducer(state: ReplayState, action: ReplayAction): ReplayState {
  switch (action.type) {
    case 'reset':
      return createReplayState(action.scopeKey)
    case 'loadStarted': {
      // The engine only asks after needsPage, so the reducer guard stays
      // minimal: right scope, one request in flight at a time.
      if (action.scopeKey !== state.scopeKey || state.loading) return state
      return { ...state, started: true, loading: true, pendingCursor: action.cursor }
    }
    case 'pageLoaded': {
      if (
        action.scopeKey !== state.scopeKey ||
        !state.loading ||
        state.pendingCursor !== action.cursor ||
        action.page === undefined
      ) {
        return state
      }
      const known = new Set(state.events.map((event) => event.event_key))
      const fresh = action.page.items.filter((event) => !known.has(event.event_key))
      // A cursor that hands back itself can only loop; treat it as the end
      // rather than spin. This is a loop bound, not silent truncation: the
      // items of the page itself are still appended.
      const selfReferential = action.page.next_cursor !== undefined && action.page.next_cursor === action.cursor
      const events = [...state.events, ...fresh]
      const exhausted = action.page.next_cursor === undefined || selfReferential
      let next: ReplayState = {
        ...state,
        events,
        total: typeof action.page.total === 'number' && action.page.total >= 0 ? action.page.total : state.total,
        nextCursor: exhausted ? undefined : action.page.next_cursor,
        exhausted,
        loading: false,
        pendingCursor: undefined,
        failure: undefined,
      }
      if (next.seekTarget !== undefined) {
        if (exhausted) {
          next = { ...next, index: clampIndex(next.seekTarget, next), seekTarget: undefined }
        } else if (events.length > next.seekTarget) {
          next = { ...next, index: next.seekTarget, seekTarget: undefined }
        }
      }
      return next
    }
    case 'loadFailed': {
      if (action.scopeKey !== state.scopeKey || !state.loading || state.pendingCursor !== action.cursor) return state
      // Keep the pending seek target: retry resumes toward where the reader
      // was heading instead of silently dropping the intent.
      return {
        ...state,
        loading: false,
        pendingCursor: undefined,
        playing: false,
        failure: action.failure,
      }
    }
    case 'retry': {
      if (state.exhausted && state.started) return state
      return { ...state, failure: undefined }
    }
    case 'play': {
      if (state.exhausted && state.index >= state.events.length - 1 && state.events.length > 0) {
        // Restarting from the end rewinds to the beginning first.
        return { ...state, playing: true, index: BEFORE_FIRST, seekTarget: undefined }
      }
      return { ...state, playing: true }
    }
    case 'pause':
      return { ...state, playing: false, seekTarget: state.seekTarget }
    case 'tick': {
      if (!state.playing) return state
      if (state.index + 1 >= state.events.length && state.exhausted) {
        if (state.total >= 0 && state.index < state.total - 1) return state
        return { ...state, playing: false }
      }
      return stepForward(state)
    }
    case 'next':
      return stepForward(state)
    case 'prev':
      return { ...state, index: Math.max(BEFORE_FIRST, state.index - 1), seekTarget: undefined }
    case 'seek': {
      const target = clampIndex(Math.round(action.index), state)
      if (target < state.events.length) {
        return { ...state, index: target, seekTarget: undefined, failure: undefined }
      }
      if (state.exhausted) return { ...state, index: target, seekTarget: undefined }
      return { ...state, seekTarget: target, failure: undefined }
    }
    case 'setSpeed':
      return REPLAY_SPEEDS.includes(action.speed) ? { ...state, speed: action.speed } : state
  }
}

/** The replay prefix: everything up to and including the current event. */
export function visibleEvents(state: ReplayState): BoardEvent[] {
  return state.events.slice(0, state.index + 1)
}

/** 0-based slider position: 0 is before the first event. */
export function replayPosition(state: ReplayState): number {
  return state.index + 1
}

/** Slider upper bound; server total once known, loaded count before that. */
export function replaySliderMax(state: ReplayState): number {
  return state.total >= 0 ? state.total : Math.max(state.events.length, 0)
}

/**
 * Inclusive event_key cutoff of the replay prefix for `/edges?through=`.
 *
 * Tri-state on purpose: `null` is the explicit before-first position (zero
 * events, zero counts — network must render empty, never live), while
 * `undefined` means no replay cutoff is in effect (live view). A scope
 * change resets the engine, so a stale cutoff can never survive into a
 * re-render of the new scope.
 */
export function replayCutoff(state: ReplayState): string | null | undefined {
  if (state.index === BEFORE_FIRST) return null
  return state.events[state.index]?.event_key
}

export function isReplayAtEnd(state: ReplayState): boolean {
  const end = state.total >= 0 ? state.total - 1 : state.events.length - 1
  return state.index >= end
}

export function canStepForward(state: ReplayState): boolean {
  return !(state.exhausted && state.index >= state.events.length - 1)
}

/** Single-line bounded failure text; the phase names the replay read. */
export function replayFailureText(failure: ApiFailure): string {
  const detail =
    failure.kind === 'network'
      ? failure.cause
      : (failure.message ?? (failure.kind === 'server' ? failure.code : 'unexpected response'))
  return `Timeline replay page load failed: ${detail}`
}

export interface ReplayEngineOptions {
  scopeKey: string
  scope: BoardActivityScope
  repo?: string | undefined
  kind?: BoardEventKind | undefined
  direction?: BoardEventDirection | undefined
  limit?: number | undefined
  fetchEvents: FetchBoardEvents
}

type Listener = () => void

/**
 * Owns the reducer plus page loading, the playback timer and cancellation.
 * Framework-free so playback, boundary seeks and stale-response guards are
 * unit-testable without a DOM.
 */
export class ReplayEngine {
  private state: ReplayState
  private readonly listeners = new Set<Listener>()
  private inFlight: AbortController | undefined
  private timer: ReturnType<typeof setTimeout> | undefined
  private disposed = false
  private readonly options: ReplayEngineOptions

  constructor(options: ReplayEngineOptions) {
    this.options = options
    this.state = createReplayState(options.scopeKey)
  }

  getState(): ReplayState {
    return this.state
  }

  scopeKey(): string {
    return this.options.scopeKey
  }

  subscribe(listener: Listener): () => void {
    this.listeners.add(listener)
    return () => this.listeners.delete(listener)
  }

  private emit(): void {
    for (const listener of this.listeners) listener()
  }

  private dispatch(action: ReplayAction): void {
    if (this.disposed) return
    const next = replayReducer(this.state, action)
    if (next === this.state) return
    this.state = next
    this.emit()
    this.pump()
    this.scheduleTick()
  }

  /** Begin the scope: issues the first ascending page. */
  start(): void {
    this.pump()
    this.scheduleTick()
  }

  private pump(): void {
    if (this.disposed || this.inFlight !== undefined) return
    if (this.state.scopeKey !== this.options.scopeKey) return
    if (!needsPage(this.state)) return
    const cursor = nextPageCursor(this.state)
    const controller = new AbortController()
    this.inFlight = controller
    this.dispatch({ type: 'loadStarted', scopeKey: this.options.scopeKey, cursor })
    const query: BoardEventQuery = eventQueryForScope(this.options.scope, {
      sort: 'asc',
      kind: this.options.kind,
      direction: this.options.direction,
      cursor,
      limit: this.options.limit,
      repo: this.options.repo,
    })
    this.options
      .fetchEvents(query, controller.signal)
      .then((page) => {
        if (controller.signal.aborted) return
        this.dispatch({ type: 'pageLoaded', scopeKey: this.options.scopeKey, cursor, page })
      })
      .catch((cause: unknown) => {
        if (controller.signal.aborted) return
        this.dispatch({ type: 'loadFailed', scopeKey: this.options.scopeKey, cursor, failure: asApiFailure(cause) })
      })
      .finally(() => {
        if (this.inFlight === controller) this.inFlight = undefined
        this.pump()
      })
  }

  private scheduleTick(): void {
    if (this.timer !== undefined) {
      clearTimeout(this.timer)
      this.timer = undefined
    }
    if (this.disposed || !this.state.playing) return
    const delay = Math.max(16, Math.round(REPLAY_TICK_MS / this.state.speed))
    this.timer = setTimeout(() => {
      this.timer = undefined
      this.dispatch({ type: 'tick' })
    }, delay)
  }

  play(): void {
    this.dispatch({ type: 'play' })
  }

  pause(): void {
    this.dispatch({ type: 'pause' })
  }

  togglePlay(): void {
    if (this.state.playing) this.pause()
    else this.play()
  }

  next(): void {
    this.dispatch({ type: 'next' })
  }

  prev(): void {
    this.dispatch({ type: 'prev' })
  }

  seek(index: number): void {
    this.dispatch({ type: 'seek', index })
  }

  setSpeed(speed: ReplaySpeed): void {
    this.dispatch({ type: 'setSpeed', speed })
  }

  retry(): void {
    this.dispatch({ type: 'retry' })
    this.pump()
  }

  /** Abort the in-flight page, stop the timer and drop listeners. */
  dispose(): void {
    this.disposed = true
    if (this.timer !== undefined) clearTimeout(this.timer)
    this.timer = undefined
    this.inFlight?.abort()
    this.inFlight = undefined
    this.listeners.clear()
  }
}

export function useReplayEngine(options: ReplayEngineOptions): {
  state: ReplayState
  engine: ReplayEngine
  visible: BoardEvent[]
  cutoff: string | null | undefined
  position: number
  sliderMax: number
} {
  // One engine per exact scope: a scope change disposes the old stream —
  // timer, in-flight request and state — before the new one renders, so no
  // stale event or cutoff can leak across scopes.
  const engine = useMemo(
    () => new ReplayEngine(options),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [options.scopeKey, options.repo, options.kind, options.direction, options.limit, options.fetchEvents],
  )
  useEffect(() => {
    engine.start()
    return () => engine.dispose()
  }, [engine])
  const state = useSyncExternalStore(
    (onStoreChange) => engine.subscribe(onStoreChange),
    () => engine.getState(),
    () => engine.getState(),
  )
  return {
    state,
    engine,
    visible: visibleEvents(state),
    cutoff: replayCutoff(state),
    position: replayPosition(state),
    sliderMax: replaySliderMax(state),
  }
}
