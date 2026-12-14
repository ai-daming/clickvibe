import { skipToken, useQuery } from '@tanstack/react-query'
import { ArrowLeftRight } from 'lucide-react'
import { useState } from 'react'
import { Link, Navigate, useSearchParams } from 'react-router'
import { fetchBoardAgent } from '@/api/board'
import { Button } from '@/components/ui/button'
import { useSessionStore } from '@/session/store'
import { useBoardPage } from './board-page'
import {
  AgentAvatar,
  BoardActivitySlot,
  BoardFailurePanel,
  BoardLoadingPanel,
  type BoardNav,
  type BoardReplayCutoff,
  boardDisplayName,
  boardReadRetry,
  boardUrl,
  ReplayEdgeSummary,
} from './board-shared'

/**
 * Two-person record shell (`/board/pair?agent=&peer=&repo=`).
 *
 * Both sides render their real identity (stable avatar, verified name or
 * stable ID, role/repo/issue, counts) with 聚焦 and 查看留言 actions and a
 * swap control; the timeline between/below them is the integrated pair
 * record mount. Only genuine records between the two appear there — this
 * shell never invents ties. Switching to either side (聚焦) and native back
 * restore the previous counterpart exactly, because every step is a URL
 * entry.
 */
export function BoardPairView() {
  const { repo, nav, activityView } = useBoardPage()
  const searchParams = useSearchParams()[0]
  const agent = searchParams.get('agent') ?? undefined
  const peer = searchParams.get('peer') ?? undefined

  // Tri-state replay cutoff reported by the mounted pair record (undefined
  // = live, null = before the first event, string = inclusive event key).
  // While replay is in effect the live aggregate counters yield to the
  // prefix relation summary.
  const [cutoff, setCutoff] = useState<BoardReplayCutoff>(undefined)

  if (agent === undefined || agent === '' || peer === undefined || peer === '') {
    // A pair needs both sides; send the visitor back to the Agent view.
    return <Navigate to={boardUrl('/board/agents', { repo })} replace />
  }

  return (
    <BoardPairBody
      agent={agent}
      peer={peer}
      repo={repo}
      nav={nav}
      activityView={activityView}
      cutoff={cutoff}
      onCutoffChange={setCutoff}
    />
  )
}

/**
 * Pair record body with the replay prefix split made explicit: the live
 * per-side counters render only while no replay cutoff is in effect; under
 * replay the identity cards and the timeline mount keep their exact tree
 * positions and the compact pair prefix summary appears below.
 */
export function BoardPairBody({
  agent,
  peer,
  repo,
  nav,
  activityView,
  cutoff,
  onCutoffChange,
}: {
  agent: string
  peer: string
  repo: string | undefined
  nav: BoardNav
  activityView: ReturnType<typeof useBoardPage>['activityView']
  cutoff: BoardReplayCutoff
  onCutoffChange: (cutoff: BoardReplayCutoff) => void
}) {
  const [searchParams, setSearchParams] = useSearchParams()
  const replaying = cutoff !== undefined

  const swap = () => {
    const params = new URLSearchParams(searchParams)
    params.set('agent', peer)
    params.set('peer', agent)
    setSearchParams(params)
  }

  return (
    <div className="flex min-w-0 flex-col gap-3" data-testid="board-pair">
      <div className="grid min-w-0 gap-3 md:grid-cols-2">
        <PairSide agentId={agent} repo={repo} nav={nav} replaying={replaying} testId="board-pair-side-a" />
        <PairSide agentId={peer} repo={repo} nav={nav} replaying={replaying} testId="board-pair-side-b" />
      </div>
      <div className="flex min-w-0 justify-center">
        <Button variant="outline" size="sm" onClick={swap} data-testid="board-pair-swap">
          <ArrowLeftRight aria-hidden className="size-4" />
          交换双方
        </Button>
      </div>
      <BoardActivitySlot
        view={activityView}
        repo={repo}
        agent={agent}
        peer={peer}
        nav={nav}
        onCutoffChange={onCutoffChange}
        label="双人记录时间线组件未挂载。"
        testId="board-activity-slot-pair"
      />
      {replaying && (
        <ReplayEdgeSummary repo={repo} agent={agent} peer={peer} cutoff={cutoff} testId="board-replay-summary-pair" />
      )}
    </div>
  )
}

/** One side of the pair: real identity, counts, and the two navigation actions. */
function PairSide({
  agentId,
  repo,
  nav,
  replaying,
  testId,
}: {
  agentId: string
  repo: string | undefined
  nav: BoardNav
  replaying: boolean
  testId: string
}) {
  const ready = useSessionStore((state) => state.phase === 'ready')
  const detail = useQuery({
    queryKey: ['board', 'agent', agentId, repo ?? 'all'],
    queryFn: ready ? ({ signal }) => fetchBoardAgent(agentId, repo, { signal }) : skipToken,
    staleTime: 60_000,
    // App-wide bounded pure-read retry: 4xx (incl. 401) and 4xx-shaped
    // malformed answers are final; only network/5xx retry, bounded.
    retry: boardReadRetry,
  })

  if (detail.isPending) return <BoardLoadingPanel testId={`${testId}-loading`} />
  if (detail.error !== null) {
    return <BoardFailurePanel failure={detail.error} onRetry={() => void detail.refetch()} />
  }
  const agent = detail.data
  if (agent === undefined) return null
  return (
    <section className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3" data-testid={testId}>
      <div className="flex min-w-0 items-center gap-2">
        <AgentAvatar agent={agent} testId={`${testId}-avatar`} />
        <div className="flex min-w-0 flex-col">
          <span className="truncate text-sm font-semibold text-foreground" data-testid={`${testId}-name`}>
            {boardDisplayName(agent)}
          </span>
          <span className="truncate text-xs text-muted-foreground" title={agent.id}>
            {agent.id}
          </span>
        </div>
      </div>
      <p className="truncate text-xs text-muted-foreground" data-testid={`${testId}-meta`}>
        {[agent.role, agent.repo, agent.issue !== null ? `#${agent.issue}` : '', agent.label]
          .filter((p) => p !== '')
          .join(' · ')}
      </p>
      {replaying ? (
        <p className="text-xs text-muted-foreground" data-testid={`${testId}-replay-note`}>
          回放进行中——累计已按回放位置隐藏，关系见下方回放摘要。
        </p>
      ) : (
        <p className="text-xs text-foreground" data-testid={`${testId}-stats`}>
          留言 {agent.posts} · 读取 {agent.reads} · 引用 {agent.quotes}
        </p>
      )}
      <div className="flex min-w-0 flex-wrap gap-2">
        <Button variant="outline" size="xs" onClick={() => nav.openAgent(agent.id)} data-testid={`${testId}-focus`}>
          聚焦此 Agent
        </Button>
        <Link
          to={boardUrl('/board/posts', { agent: agent.id, repo })}
          data-testid={`${testId}-posts`}
          className="inline-flex min-h-8 items-center rounded-md px-2 text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground"
        >
          查看它的留言
        </Link>
      </div>
    </section>
  )
}
