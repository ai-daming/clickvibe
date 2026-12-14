import { useInfiniteQuery } from '@tanstack/react-query'
import { Maximize2, Minus, Plus, RotateCw, ZoomIn } from 'lucide-react'
import { useEffect, useReducer, useRef, useState } from 'react'
import { asApiFailure, toSingleLine } from '@/lib/api-error'
import { cn } from '@/lib/utils'
import type { BoardEdge, BoardEdgeQuery } from './board-activity-data'
import { agentDisplayName, type BoardActivityCallbacks, type BoardDataSource } from './board-activity-data'
import {
  collectNodes,
  describeEdge,
  focusNeighborIds,
  INITIAL_NETWORK_VIEW,
  layoutNetwork,
  NETWORK_ZOOM_STEP,
  type NetworkLayout,
  type NetworkViewAction,
  type NetworkViewState,
  networkKeyAction,
  networkViewReducer,
} from './board-network-layout'

/**
 * Global board contact network (optionally narrowed to one agent or a
 * pair). Reads render as dashed links and explicit quotes as solid links,
 * each independently toggleable; nodes are grouped and colored by project;
 * pan/zoom/focus have textual and keyboard equivalents; results paginate
 * instead of silently truncating. All reads go through the injected
 * `dataSource` adapter.
 */
export interface BoardNetworkProps {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  /**
   * Replay cutoff for prefix comparison: `undefined` fetches live edges,
   * `null` is the explicit before-first replay position — zero edges and
   * zero counts, rendered without any request.
   */
  through?: string | null | undefined
  dataSource: BoardDataSource
  callbacks: BoardActivityCallbacks
}

export const BOARD_EDGE_PAGE_LIMIT = 50

/** Pure query builder for the observe edge list; peer only in pair mode. */
export function edgesQueryFor(options: {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  cursor?: string | undefined
  limit?: number | undefined
  through?: string | null | undefined
}): BoardEdgeQuery {
  const agent = options.agent !== undefined && options.agent !== '' ? options.agent : undefined
  const peer = options.peer !== undefined && options.peer !== '' ? options.peer : undefined
  const query: BoardEdgeQuery = {
    repo: options.repo,
    agent,
    peer: agent !== undefined ? peer : undefined,
    cursor: options.cursor,
    limit: options.limit,
    through: options.through ?? undefined,
  }
  return query
}

const READ_COLOR = '#64748b'
const QUOTE_COLOR = '#b45309'

/** Single-line bounded failure naming the phase, with an explicit retry. */
export function NetworkFailure({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const failure = asApiFailure(error)
  const detail =
    failure.kind === 'network'
      ? failure.cause
      : (failure.message ?? (failure.kind === 'server' ? failure.code : 'unexpected response'))
  return (
    <div
      role="alert"
      data-testid="board-network-error"
      className="flex flex-wrap items-center gap-2 rounded border border-destructive/40 bg-destructive/5 p-3 text-sm"
    >
      <span className="min-w-0 break-all">{toSingleLine(`Contact network load failed: ${detail}`)}</span>
      <button
        type="button"
        className="inline-flex items-center gap-1 rounded border px-2 py-1 text-xs hover:bg-muted"
        onClick={onRetry}
      >
        <RotateCw aria-hidden className="size-3" />
        Retry
      </button>
    </div>
  )
}

export function BoardNetwork({ repo, agent, peer, through, dataSource, callbacks }: BoardNetworkProps) {
  const pairMode = agent !== undefined && agent !== '' && peer !== undefined && peer !== ''
  const agentMode = !pairMode && agent !== undefined && agent !== ''
  const [view, dispatchView] = useReducer(networkViewReducer, { ...INITIAL_NETWORK_VIEW, focus: agent || undefined })
  const [showReads, setShowReads] = useState(true)
  const [showQuotes, setShowQuotes] = useState(true)

  const edgesQuery = useInfiniteQuery({
    queryKey: ['board-edges', repo ?? '', agent ?? '', peer ?? '', through === undefined ? 'live' : String(through)],
    enabled: through !== null,
    queryFn: ({ signal, pageParam }) =>
      dataSource.fetchEdges(
        edgesQueryFor({ repo, agent, peer, cursor: pageParam, limit: BOARD_EDGE_PAGE_LIMIT, through }),
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next_cursor,
  })

  const pages = edgesQuery.data?.pages ?? []
  const edges = pages.flatMap((page) => page.items)
  const total = pages.at(-1)?.total
  const loadedPagesExhausted = !edgesQuery.hasNextPage
  const quotesVisible = edges.reduce((sum, edge) => sum + edge.quotes, 0)

  const body: React.ReactNode = (() => {
    if (through === null) {
      return (
        <p className="py-6 text-center text-sm text-muted-foreground" data-testid="board-network-before-first">
          Replay is before the first event — 0 links, 0 reads, 0 quotes.
        </p>
      )
    }
    if (edgesQuery.isPending) {
      return (
        <p role="status" className="py-6 text-center text-sm text-muted-foreground" data-testid="board-network-loading">
          Loading contact network…
        </p>
      )
    }
    if (edgesQuery.error !== null && edgesQuery.error !== undefined && edgesQuery.data === undefined) {
      return <NetworkFailure error={edgesQuery.error} onRetry={() => void edgesQuery.refetch()} />
    }
    if (edges.length === 0) {
      return (
        <div className="space-y-1 py-6 text-center" data-testid="board-network-empty">
          <p className="text-sm text-muted-foreground">
            {pairMode
              ? 'No direct reads or quotes between these two agents yet.'
              : agentMode
                ? 'No contact edges involving this agent yet.'
                : 'No board contact edges in this scope yet.'}
          </p>
          <p className="text-xs text-muted-foreground" data-testid="board-network-zero-quotes">
            0 quotes · 0 reads
          </p>
        </div>
      )
    }
    const layout = layoutNetwork(edges)
    const visibleKinds = { showReads, showQuotes }
    return (
      <div className="space-y-2">
        <div className="flex flex-wrap items-center gap-2" data-testid="board-network-controls">
          <button
            type="button"
            aria-pressed={showReads}
            data-testid="board-network-toggle-reads"
            onClick={() => setShowReads((value) => !value)}
            className={cn('rounded px-2 py-1 text-xs', showReads ? 'bg-primary text-primary-foreground' : 'bg-muted')}
          >
            Reads (dashed)
          </button>
          <button
            type="button"
            aria-pressed={showQuotes}
            data-testid="board-network-toggle-quotes"
            onClick={() => setShowQuotes((value) => !value)}
            className={cn('rounded px-2 py-1 text-xs', showQuotes ? 'bg-primary text-primary-foreground' : 'bg-muted')}
          >
            Quotes (solid)
          </button>
          <span className="text-xs text-muted-foreground" data-testid="board-network-counts">
            {edges.length} links · {quotesVisible} quotes
            {total !== undefined && loadedPagesExhausted ? ` of ${total}` : ` (loaded so far)`}
          </span>
          {!loadedPagesExhausted && (
            <button
              type="button"
              className="rounded border px-2 py-1 text-xs hover:bg-muted"
              data-testid="board-network-more"
              disabled={edgesQuery.isFetchingNextPage}
              onClick={() => void edgesQuery.fetchNextPage()}
            >
              {edgesQuery.isFetchingNextPage ? 'Loading…' : 'Load more links'}
            </button>
          )}
        </div>
        {!showReads && !showQuotes && (
          <p className="text-xs text-muted-foreground" data-testid="board-network-all-hidden">
            Both link kinds are hidden — enable reads or quotes to see links.
          </p>
        )}
        {quotesVisible === 0 && (
          <p className="text-xs text-muted-foreground" data-testid="board-network-zero-quotes">
            0 quotes in this view — only reads link these agents.
          </p>
        )}
        {pairMode && (
          <p className="text-xs text-muted-foreground" data-testid="board-network-pair-note">
            Pair view: only links between the two selected agents are shown.
          </p>
        )}
        <NetworkGraph
          layout={layout}
          view={view}
          dispatchView={dispatchView}
          visibleKinds={visibleKinds}
          neighbors={focusNeighborIds(edges, view.focus)}
          onOpenPair={(from, to) => callbacks.openPair(from, to)}
        />
        <NetworkLegend layout={layout} />
        <TextualEquivalents
          edges={edges}
          focus={view.focus}
          onFocus={(id) => dispatchView({ type: 'focus', id })}
          callbacks={callbacks}
        />
      </div>
    )
  })()

  return (
    <section
      className="space-y-3"
      data-testid="board-network"
      data-mode={pairMode ? 'pair' : agentMode ? 'agent' : 'global'}
    >
      <header className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-sm font-semibold">
          {pairMode ? 'Pair network' : agentMode ? 'Agent network' : 'Global network'}
        </h2>
        <div className="flex items-center gap-1" aria-label="Zoom controls">
          <button
            type="button"
            aria-label="Zoom in"
            data-testid="board-network-zoom-in"
            onClick={() => dispatchView({ type: 'zoom', factor: NETWORK_ZOOM_STEP })}
            className="rounded border px-2 py-1 hover:bg-muted"
          >
            <Plus aria-hidden className="size-3" />
          </button>
          <button
            type="button"
            aria-label="Zoom out"
            data-testid="board-network-zoom-out"
            onClick={() => dispatchView({ type: 'zoom', factor: 1 / NETWORK_ZOOM_STEP })}
            className="rounded border px-2 py-1 hover:bg-muted"
          >
            <Minus aria-hidden className="size-3" />
          </button>
          <button
            type="button"
            aria-label="Reset view"
            data-testid="board-network-reset"
            onClick={() => dispatchView({ type: 'reset' })}
            className="rounded border px-2 py-1 hover:bg-muted"
          >
            <Maximize2 aria-hidden className="size-3" />
          </button>
        </div>
      </header>
      {body}
    </section>
  )
}

function NetworkGraph({
  layout,
  view,
  dispatchView,
  visibleKinds,
  neighbors,
  onOpenPair,
}: {
  layout: NetworkLayout
  view: NetworkViewState
  dispatchView: (action: NetworkViewAction) => void
  visibleKinds: { showReads: boolean; showQuotes: boolean }
  neighbors: Set<string> | undefined
  onOpenPair: (from: string, to: string) => void
}) {
  const svgRef = useRef<SVGSVGElement | null>(null)
  const dragRef = useRef<{ x: number; y: number } | undefined>(undefined)

  // Non-passive wheel listener: React's onWheel is passive, but zoom must
  // claim the gesture instead of scrolling the page.
  useEffect(() => {
    const svg = svgRef.current
    if (svg === null) return
    const onWheel = (wheelEvent: WheelEvent) => {
      wheelEvent.preventDefault()
      dispatchView({ type: 'zoom', factor: wheelEvent.deltaY < 0 ? NETWORK_ZOOM_STEP : 1 / NETWORK_ZOOM_STEP })
    }
    svg.addEventListener('wheel', onWheel, { passive: false })
    return () => svg.removeEventListener('wheel', onWheel)
  }, [dispatchView])

  const dimmed = (id: string): boolean => neighbors !== undefined && !neighbors.has(id)
  const edgeDimmed = (fromId: string, toId: string): boolean =>
    neighbors !== undefined && !(neighbors.has(fromId) && neighbors.has(toId))

  return (
    <div
      role="application"
      aria-label="Board contact network. Arrow keys pan, plus and minus zoom, zero resets, Escape clears focus; use the link list below for text navigation."
      // biome-ignore lint/a11y/noNoninteractiveTabindex: role=application widget — the keyboard equivalents are the requirement here.
      tabIndex={0}
      data-testid="board-network-graph"
      onKeyDown={(keyEvent) => {
        const action = networkKeyAction(keyEvent.key)
        if (action !== undefined) {
          keyEvent.preventDefault()
          dispatchView(action)
        }
      }}
    >
      <svg
        ref={svgRef}
        role="img"
        aria-label="Contact network graph: agents as nodes, reads dashed, quotes solid"
        viewBox={`0 0 ${layout.width} ${layout.height}`}
        className="max-w-full touch-none select-none rounded-lg border bg-background"
        width={layout.width}
        height={layout.height}
        data-testid="board-network-svg"
        onPointerDown={(pointerEvent) => {
          dragRef.current = { x: pointerEvent.clientX, y: pointerEvent.clientY }
          pointerEvent.currentTarget.setPointerCapture(pointerEvent.pointerId)
        }}
        onPointerMove={(pointerEvent) => {
          const start = dragRef.current
          if (start === undefined) return
          dispatchView({ type: 'pan', dx: pointerEvent.clientX - start.x, dy: pointerEvent.clientY - start.y })
          dragRef.current = { x: pointerEvent.clientX, y: pointerEvent.clientY }
        }}
        onPointerUp={() => {
          dragRef.current = undefined
        }}
      >
        <defs>
          <marker
            id="board-arrow-read"
            viewBox="0 0 10 10"
            refX="9"
            refY="5"
            markerWidth="7"
            markerHeight="7"
            orient="auto-start-reverse"
          >
            <path d="M 0 0 L 10 5 L 0 10 z" fill={READ_COLOR} />
          </marker>
          <marker
            id="board-arrow-quote"
            viewBox="0 0 10 10"
            refX="9"
            refY="5"
            markerWidth="7"
            markerHeight="7"
            orient="auto-start-reverse"
          >
            <path d="M 0 0 L 10 5 L 0 10 z" fill={QUOTE_COLOR} />
          </marker>
        </defs>
        <g transform={`translate(${view.tx} ${view.ty}) scale(${view.scale})`}>
          {layout.repoLabels.map((label) => (
            <text
              key={label.repo}
              x={label.x}
              y={label.y}
              fontSize={11}
              textAnchor="middle"
              fill={label.color}
              data-testid="board-network-repo-label"
            >
              {label.repo}
            </text>
          ))}
          {layout.edges
            .filter((rendered) => (rendered.kind === 'read' ? visibleKinds.showReads : visibleKinds.showQuotes))
            .map((rendered) => {
              const dim = edgeDimmed(rendered.from.id, rendered.to.id)
              const isRead = rendered.kind === 'read'
              return (
                <g key={`${rendered.edge.from.id}-${rendered.edge.to.id}-${rendered.kind}`} opacity={dim ? 0.15 : 1}>
                  <path
                    d={rendered.path}
                    fill="none"
                    stroke={isRead ? READ_COLOR : QUOTE_COLOR}
                    strokeWidth={isRead ? 1.5 : 2.5}
                    strokeDasharray={isRead ? '6 4' : undefined}
                    markerEnd={`url(#board-arrow-${rendered.kind})`}
                    data-testid="board-network-edge"
                    data-kind={rendered.kind}
                    data-from={rendered.from.id}
                    data-to={rendered.to.id}
                  />
                  <path
                    d={rendered.path}
                    fill="none"
                    stroke="transparent"
                    strokeWidth={14}
                    className="cursor-pointer"
                    onClick={() => onOpenPair(rendered.edge.from.id, rendered.edge.to.id)}
                  >
                    <title>{describeEdge(rendered.edge)}</title>
                  </path>
                </g>
              )
            })}
          {layout.nodes.map((node) => {
            const dim = dimmed(node.id)
            return (
              <g
                key={node.id}
                transform={`translate(${node.x} ${node.y})`}
                opacity={dim ? 0.15 : 1}
                className="cursor-pointer"
                onClick={() => dispatchView({ type: 'focus', id: view.focus === node.id ? undefined : node.id })}
                data-testid="board-network-node"
                data-id={node.id}
                data-focus={view.focus === node.id ? 'true' : undefined}
              >
                <circle r={layout.radius} fill={node.color} stroke="var(--background)" strokeWidth={2} />
                <circle r={layout.radius + 3} fill="none" stroke={node.color} strokeWidth={1.5} opacity={0.35} />
                <title>{`${agentDisplayName(node.ref)} · ${node.ref.role}${node.repo === '' ? '' : ` · ${node.repo}`}`}</title>
                <text y={layout.radius + 14} fontSize={10} textAnchor="middle" fill="currentColor">
                  {agentDisplayName(node.ref)}
                </text>
              </g>
            )
          })}
        </g>
      </svg>
    </div>
  )
}

function NetworkLegend({ layout }: { layout: NetworkLayout }) {
  const repos = [...new Set(layout.nodes.map((node) => node.repo))].sort()
  if (repos.length === 0) return null
  return (
    <ul className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground" data-testid="board-network-legend">
      {repos.map((repo) => {
        const node = layout.nodes.find((candidate) => candidate.repo === repo)
        return (
          <li key={repo} className="inline-flex items-center gap-1">
            <span aria-hidden className="inline-block size-2.5 rounded-full" style={{ background: node?.color }} />
            {repo === '' ? '(no project)' : repo}
          </li>
        )
      })}
      <li className="inline-flex items-center gap-1">
        <svg width={26} height={8} aria-hidden>
          <line x1={0} y1={4} x2={26} y2={4} stroke={READ_COLOR} strokeWidth={1.5} strokeDasharray="6 4" />
        </svg>
        read (reader → author)
      </li>
      <li className="inline-flex items-center gap-1">
        <svg width={26} height={8} aria-hidden>
          <line x1={0} y1={4} x2={26} y2={4} stroke={QUOTE_COLOR} strokeWidth={2.5} />
        </svg>
        quote (quoting author → source author)
      </li>
    </ul>
  )
}

/**
 * Textual, keyboard- and mobile-friendly equivalents: every node and edge
 * in the current page set is reachable as a plain button.
 */
function TextualEquivalents({
  edges,
  focus,
  onFocus,
  callbacks,
}: {
  edges: BoardEdge[]
  focus: string | undefined
  onFocus: (id: string | undefined) => void
  callbacks: BoardActivityCallbacks
}) {
  const nodes = collectNodes(edges)
  return (
    <div className="grid gap-3 sm:grid-cols-2" data-testid="board-network-text">
      <div>
        <h3 className="mb-1 text-xs font-semibold">Agents ({nodes.length})</h3>
        <ul className="space-y-1">
          {nodes.map((ref) => (
            <li key={ref.id} className="flex flex-wrap items-center gap-1 text-xs">
              <button
                type="button"
                data-testid="board-network-node-focus"
                aria-pressed={focus === ref.id}
                onClick={() => onFocus(focus === ref.id ? undefined : ref.id)}
                className={cn(
                  'rounded px-1.5 py-0.5',
                  focus === ref.id ? 'bg-primary text-primary-foreground' : 'bg-muted',
                )}
              >
                <ZoomIn aria-hidden className="mr-1 inline size-3" />
                Focus {agentDisplayName(ref)}
              </button>
              <button
                type="button"
                data-testid="board-network-node-open"
                onClick={() => callbacks.openAgent(ref.id)}
                className="rounded border px-1.5 py-0.5 hover:bg-muted"
              >
                Open {agentDisplayName(ref)}
              </button>
              <span className="text-muted-foreground">{ref.repo === '' ? '' : ` · ${ref.repo}`}</span>
            </li>
          ))}
        </ul>
      </div>
      <div>
        <h3 className="mb-1 text-xs font-semibold">Links ({edges.length})</h3>
        <ul className="space-y-1">
          {edges.map((edge) => (
            <li key={`${edge.from.id}-${edge.to.id}`} className="text-xs">
              <button
                type="button"
                data-testid="board-network-edge-open"
                onClick={() => callbacks.openPair(edge.from.id, edge.to.id)}
                className="rounded border px-1.5 py-0.5 hover:bg-muted"
              >
                {describeEdge(edge)} — open pair record
              </button>
            </li>
          ))}
        </ul>
      </div>
    </div>
  )
}
