import { useMemo } from 'react'
import {
  type AgentRef,
  type BoardEdge as BoardEdgeRow,
  type BoardEvent as BoardEventRow,
  type BoardList,
  type BoardObservationDataSource,
  type BoardPostRef as BoardPostRefRow,
  createBoardDataSource,
} from '@/api/board'
import {
  type BoardActivityCallbacks,
  type BoardAgentRef,
  type BoardDataSource,
  type BoardEdge,
  type BoardEdgePage,
  type BoardEvent,
  type BoardEventPage,
  type BoardPostRef,
} from './board-activity-data'
import { BoardActivity } from './board-activity-page'
import { BoardNetwork } from './board-network-page'
import type { BoardActivityViewProps } from './board-shared'

/**
 * Integrated mount for the replay/network surfaces (issue #484).
 *
 * This adapter is the only place where the shell's wire types
 * (`@/api/board`: `AgentRef.issue: number | null`, `BoardList` envelope)
 * meet the activity feature's injected contract (`board-activity-data.ts`:
 * `BoardAgentRef.issue: string`, `BoardEventPage`/`BoardEdgePage`). Reads
 * stay the existing same-origin observation client — one bounded GET per
 * page, no adaptation beyond the type edge — and every navigation goes
 * through the shell's `BoardNav` callbacks.
 *
 * The routes mount this view in five places: personal timeline (agents
 * view), pair record (pair view), global timeline/replay and global network
 * (their own routes), all live. `BoardActivity.onCutoffChange` →
 * `BoardNetwork.through` is a bridge for a host that co-mounts replay and
 * network on one surface; the shell keeps the timeline and network on
 * separate routes, and a replay cutoff must never leak into a later live
 * network visit, so the network always reads live edges here (`through`
 * undefined) and the bridge stays a component-level API. On the personal
 * and pair routes the shell receives the replay cutoff through the slot's
 * `onCutoffChange` and replaces live-only counters and contact columns with
 * its own prefix summaries while replay is in effect.
 */

/** Wire `AgentRef` → feature `BoardAgentRef` (`issue: number | null` → display string). */
export function adaptBoardAgentRef(ref: AgentRef): BoardAgentRef {
  return { ...ref, issue: ref.issue === null ? '' : String(ref.issue) }
}

function adaptBoardPostRef(post: BoardPostRefRow): BoardPostRef {
  return { id: post.id, author: adaptBoardAgentRef(post.author), published_at: post.published_at }
}

/** Wire event → feature event, mapping every nested identity. */
export function adaptBoardEvent(event: BoardEventRow): BoardEvent {
  return {
    ...event,
    actor: adaptBoardAgentRef(event.actor),
    post: event.post === undefined ? undefined : adaptBoardPostRef(event.post),
    read_id: event.read_id,
    returned_posts: event.returned_posts.map(adaptBoardPostRef),
    target: event.target === undefined ? undefined : adaptBoardPostRef(event.target),
  }
}

/** Wire edge → feature edge, mapping both endpoint identities. */
export function adaptBoardEdge(edge: BoardEdgeRow): BoardEdge {
  return { ...edge, from: adaptBoardAgentRef(edge.from), to: adaptBoardAgentRef(edge.to) }
}

/**
 * Wire `BoardList` envelope → feature event page. The contract requires
 * totals on events; a missing one (a contract gap, never a normal shape)
 * becomes `-1`, which the feature already renders and guards as unknown —
 * it must not silently become 0, which would fake an empty scope.
 */
export function adaptBoardEventPage(list: BoardList<BoardEventRow>): BoardEventPage {
  return {
    items: list.items.map(adaptBoardEvent),
    next_cursor: list.nextCursor,
    total: list.total ?? -1,
  }
}

/** Wire `BoardList` envelope → feature edge page (totals optional here). */
export function adaptBoardEdgePage(list: BoardList<BoardEdgeRow>): BoardEdgePage {
  return {
    items: list.items.map(adaptBoardEdge),
    next_cursor: list.nextCursor,
    total: list.total,
  }
}

/** Wrap the shared observation client in the feature's injected source. */
export function adaptBoardDataSource(source: BoardObservationDataSource): BoardDataSource {
  return {
    fetchEvents: (query, signal) => source.fetchEvents(query, signal).then(adaptBoardEventPage),
    fetchEdges: (query, signal) => source.fetchEdges(query, signal).then(adaptBoardEdgePage),
  }
}

/**
 * The shell-facing view behind `BoardActivitySlot`. Scope comes straight
 * from the route (`repo`/`agent`/`peer`, all opaque), `variant` picks the
 * surface (timeline by default, network for `/board/network`), and the nav
 * callbacks pass through untouched so openPost/openAgent/openRead/openPair
 * drive the shell's URL-based navigation.
 */
export function BoardActivityView({
  repo,
  agent,
  peer,
  variant,
  openPost,
  openAgent,
  openRead,
  openPair,
  onCutoffChange,
}: BoardActivityViewProps) {
  const dataSource = useMemo(() => adaptBoardDataSource(createBoardDataSource()), [])
  const callbacks = useMemo<BoardActivityCallbacks>(
    () => ({ openPost, openAgent, openRead, openPair }),
    [openPost, openAgent, openRead, openPair],
  )
  if (variant === 'network') {
    // The network route stays a live browse surface: it never receives a
    // replay cutoff here, so no prefix bridge can leak into it.
    return <BoardNetwork repo={repo} agent={agent} peer={peer} dataSource={dataSource} callbacks={callbacks} />
  }
  return (
    <BoardActivity
      repo={repo}
      agent={agent}
      peer={peer}
      dataSource={dataSource}
      callbacks={callbacks}
      onCutoffChange={onCutoffChange}
    />
  )
}
