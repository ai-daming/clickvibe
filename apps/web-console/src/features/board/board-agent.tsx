import { skipToken, useQuery } from '@tanstack/react-query'
import { Eye, Search, Users } from 'lucide-react'
import { type FormEvent, useState } from 'react'
import { Link, useSearchParams } from 'react-router'
import {
  BOARD_PAGE_LIMIT,
  type BoardAgent,
  type BoardEdge,
  fetchBoardAgent,
  fetchBoardAgents,
  fetchBoardEdges,
} from '@/api/board'
import { Button } from '@/components/ui/button'
import { useSessionStore } from '@/session/store'
import { useBoardPage } from './board-page'
import {
  AgentAvatar,
  BoardActivitySlot,
  BoardEmptyPanel,
  BoardFailurePanel,
  BoardLoadingPanel,
  type BoardNav,
  type BoardReplayCutoff,
  boardAgentTitle,
  boardDisplayName,
  boardDuplicateTitles,
  boardReadRetry,
  boardShortId,
  boardTrustedName,
  boardUrl,
  LoadMoreButton,
  ReplayEdgeSummary,
  useBoardChain,
} from './board-shared'

/**
 * Agent view (`/board/agents`): three-column focus layout.
 *
 * Center: the focused agent (stable avatar, verified name or stable ID, task
 * label, role/repo/issue, aggregate counts) plus the integrated
 * personal-timeline/replay mount. Left: contacts this agent has read
 * (`/edges?agent=&direction=out`); right: contacts that read this agent
 * (`direction=in`). Both columns page with Load-more whose cursor lives in
 * the URL (`out_cursor`/`in_cursor`), so native back restores the exact
 * lists. Contact avatars re-focus the view; the 双人 button opens the
 * two-person record. On mobile the three sections stack with equivalent
 * headings, and one side being empty never blocks browsing the other.
 *
 * Without a focused agent the view is the picker: real `/agents` entries
 * with search — projects and people entries are generated from live data.
 */

export function BoardAgentView() {
  const { repo, nav, activityView } = useBoardPage()
  const [searchParams, setSearchParams] = useSearchParams()
  const agent = searchParams.get('agent') ?? undefined
  const q = searchParams.get('q') ?? undefined

  /** Submitting a search switches/starts focus from the results. */
  const onSearch = (nextQuery: string) => {
    const params = new URLSearchParams(searchParams)
    if (nextQuery === '') params.delete('q')
    else params.set('q', nextQuery)
    setSearchParams(params)
  }

  if (agent === undefined || agent === '') {
    return <AgentPicker repo={repo} q={q} onSearch={onSearch} nav={nav} />
  }
  return <FocusedAgent agentId={agent} q={q} repo={repo} nav={nav} activityView={activityView} onSearch={onSearch} />
}

/** One searchable agent row shared by picker, search results and directory. */
export function AgentRow({
  agent,
  onOpen,
  duplicateTitles,
}: {
  agent: BoardAgent
  onOpen: (id: string) => void
  duplicateTitles?: ReadonlySet<string> | undefined
}) {
  const agentMode = duplicateTitles !== undefined
  const collision = duplicateTitles?.has(boardAgentTitle(agent)) === true
  const trusted = boardTrustedName(agent)
  const title = agentMode
    ? collision
      ? boardAgentTitle(agent, { numbered: false })
      : boardAgentTitle(agent)
    : boardDisplayName(agent)
  const labelPart = trusted === '' || agent.label.trim() === '' ? '' : agent.label.trim()
  const metaParts = [
    agent.role,
    agent.repo,
    agent.issue !== null ? `#${agent.issue}` : '',
    agentMode ? labelPart : agent.label,
    collision ? agent.id : '',
  ]
  const rowClassName = agentMode
    ? 'flex min-w-0 w-full flex-wrap items-center gap-3 gap-y-1 rounded-lg border bg-card p-3 text-left transition-colors hover:bg-accent'
    : 'flex min-w-0 w-full items-center gap-3 rounded-lg border bg-card p-3 text-left transition-colors hover:bg-accent'
  const titleClassName = agentMode
    ? 'wrap-anywhere text-sm font-medium text-foreground'
    : 'truncate text-sm font-medium text-foreground'
  const metaClassName = agentMode
    ? 'wrap-anywhere text-xs text-muted-foreground'
    : 'truncate text-xs text-muted-foreground'
  const countsClassName = agentMode
    ? 'w-full shrink-0 text-xs text-muted-foreground sm:w-auto'
    : 'shrink-0 text-xs text-muted-foreground'
  return (
    <button type="button" onClick={() => onOpen(agent.id)} data-testid="board-agent-row" className={rowClassName}>
      <AgentAvatar agent={agent} />
      <span className="flex min-w-0 flex-1 flex-col">
        <span className={titleClassName} data-testid={agentMode ? 'board-agent-row-title' : undefined}>
          {title}
        </span>
        <span className={metaClassName} data-testid={agentMode ? 'board-agent-row-meta' : undefined}>
          {metaParts.filter((part) => part !== '').join(' · ')}
        </span>
      </span>
      <span className={countsClassName} data-testid="board-agent-row-counts">
        留言 {agent.posts} · 读取 {agent.reads} · 引用 {agent.quotes}
      </span>
    </button>
  )
}

export function AgentSearchBox({
  value,
  onSearch,
  testId = 'board-agent-search',
}: {
  value: string
  onSearch: (q: string) => void
  testId?: string
}) {
  const [draft, setDraft] = useState(value)
  const submit = (event: FormEvent) => {
    event.preventDefault()
    onSearch(draft.trim())
  }
  return (
    <form onSubmit={submit} className="flex min-w-0 items-center gap-2" data-testid={testId}>
      <input
        type="search"
        value={draft}
        onChange={(event) => setDraft(event.target.value)}
        placeholder="搜索 Agent 名称、编号或标签"
        aria-label="搜索 Agent"
        data-testid="board-agent-search-input"
        className="min-w-0 flex-1 rounded-md border border-border bg-background px-3 py-2 text-sm text-foreground"
      />
      <Button type="submit" variant="outline" size="sm" data-testid="board-agent-search-submit">
        <Search aria-hidden className="size-4" />
        搜索
      </Button>
    </form>
  )
}

/** No focused agent: searchable picker over the real directory (first page). */
function AgentPicker({
  repo,
  q,
  onSearch,
  nav,
}: {
  repo: string | undefined
  q: string | undefined
  onSearch: (q: string) => void
  nav: BoardNav
}) {
  const agents = useBoardChain<BoardAgent>({
    scopeKey: ['board', 'agents', 'picker', repo ?? 'all', q ?? ''],
    targetCursor: undefined,
    fetchPage: (cursor, signal) => fetchBoardAgents({ repo, q, cursor }, { signal }),
  })
  return (
    <div className="flex min-w-0 flex-col gap-3">
      <AgentSearchBox value={q ?? ''} onSearch={onSearch} />
      <p className="text-sm text-muted-foreground">
        选择一位 Agent 作为起点，顺着读取与引用关系浏览留言板；也可以到{' '}
        <Link
          to={boardUrl('/board/directory', { repo })}
          className="text-primary underline"
          data-testid="board-picker-directory-link"
        >
          Agent 目录
        </Link>{' '}
        浏览全部。
      </p>
      {agents.isPending ? (
        <BoardLoadingPanel testId="board-picker-loading" />
      ) : agents.error !== null ? (
        <BoardFailurePanel failure={agents.error} onRetry={agents.refetch} />
      ) : agents.items.length === 0 ? (
        q !== undefined && q !== '' ? (
          <BoardEmptyPanel results title="没有匹配的 Agent" hint="换个关键词，或清除搜索查看全部。" />
        ) : (
          <BoardEmptyPanel title="留言板还没有可见的 Agent" hint="有了发帖或读取记录后，这里会出现真实的 Agent。" />
        )
      ) : (
        <div className="flex flex-col gap-2">
          <ListItemRows agents={agents.items} onOpen={nav.openAgent} />
          {agents.hasMore && (
            <p className="text-xs text-muted-foreground">
              这里只显示前 {BOARD_PAGE_LIMIT} 位；浏览全部请到{' '}
              <Link to={boardUrl('/board/directory', { repo })} className="text-primary underline">
                Agent 目录
              </Link>
              。
            </p>
          )}
        </div>
      )}
    </div>
  )
}

function ListItemRows({ agents, onOpen }: { agents: BoardAgent[]; onOpen: (id: string) => void }) {
  const duplicateTitles = boardDuplicateTitles(agents)
  return (
    <>
      {agents.map((agent) => (
        <AgentRow key={agent.id} agent={agent} onOpen={onOpen} duplicateTitles={duplicateTitles} />
      ))}
    </>
  )
}

/** Focused three-column layout with search above. */
function FocusedAgent({
  agentId,
  q,
  repo,
  nav,
  activityView,
  onSearch,
}: {
  agentId: string
  q: string | undefined
  repo: string | undefined
  nav: BoardNav
  activityView: ReturnType<typeof useBoardPage>['activityView']
  onSearch: (q: string) => void
}) {
  // Tri-state replay cutoff reported by the mounted personal timeline:
  // undefined = live browsing, null = replay before the first event,
  // string = replay position (inclusive event key). While replay is in
  // effect the live counters and contact columns yield to the prefix view.
  const [cutoff, setCutoff] = useState<BoardReplayCutoff>(undefined)
  return (
    <FocusedAgentBody
      agentId={agentId}
      q={q}
      repo={repo}
      nav={nav}
      activityView={activityView}
      onSearch={onSearch}
      cutoff={cutoff}
      onCutoffChange={setCutoff}
    />
  )
}

/**
 * Personal view body with the replay prefix split made explicit: live
 * contact columns and the live aggregate counters render only while no
 * replay cutoff is in effect; under replay they give way to the compact
 * prefix relation summary, while the identity card and the timeline mount
 * keep their exact tree positions so entering or leaving replay never
 * remounts the replay engine.
 */
export function FocusedAgentBody({
  agentId,
  q,
  repo,
  nav,
  activityView,
  onSearch,
  cutoff,
  onCutoffChange,
}: {
  agentId: string
  q: string | undefined
  repo: string | undefined
  nav: BoardNav
  activityView: ReturnType<typeof useBoardPage>['activityView']
  onSearch: (q: string) => void
  cutoff: BoardReplayCutoff
  onCutoffChange: (cutoff: BoardReplayCutoff) => void
}) {
  const replaying = cutoff !== undefined
  return (
    <div className="flex min-w-0 flex-col gap-3">
      <AgentSearchBox value={q ?? ''} onSearch={onSearch} />
      {q !== undefined && q !== '' && <SearchResultsPanel repo={repo} q={q} onOpen={nav.openAgent} />}
      <div className="grid min-w-0 gap-3 lg:grid-cols-[minmax(200px,1fr)_minmax(260px,2fr)_minmax(200px,1fr)]">
        {!replaying && (
          <div className="flex min-w-0 flex-col gap-2 lg:col-start-1 lg:row-start-1">
            <ContactColumn
              title="读过谁"
              testId="board-contacts-out"
              agentId={agentId}
              repo={repo}
              direction="out"
              nav={nav}
            />
          </div>
        )}
        <div className="flex min-w-0 flex-col gap-3 lg:col-start-2 lg:row-start-1">
          <FocusedAgentCard agentId={agentId} repo={repo} replaying={replaying} />
          <BoardActivitySlot
            view={activityView}
            repo={repo}
            agent={agentId}
            nav={nav}
            onCutoffChange={onCutoffChange}
            label="个人足迹（时间线与回放）组件未挂载。"
            testId="board-activity-slot-personal"
          />
        </div>
        {!replaying && (
          <div className="flex min-w-0 flex-col gap-2 lg:col-start-3 lg:row-start-1">
            <ContactColumn
              title="谁读过它"
              testId="board-contacts-in"
              agentId={agentId}
              repo={repo}
              direction="in"
              nav={nav}
            />
          </div>
        )}
      </div>
      {replaying && (
        <ReplayEdgeSummary repo={repo} agent={agentId} cutoff={cutoff} testId="board-replay-summary-personal" />
      )}
    </div>
  )
}

function SearchResultsPanel({
  repo,
  q,
  onOpen,
}: {
  repo: string | undefined
  q: string
  onOpen: (id: string) => void
}) {
  const agents = useBoardChain<BoardAgent>({
    scopeKey: ['board', 'agents', 'search', repo ?? 'all', q],
    targetCursor: undefined,
    fetchPage: (cursor, signal) => fetchBoardAgents({ repo, q, cursor }, { signal }),
  })
  return (
    <section
      className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3"
      data-testid="board-agent-search-results"
    >
      <h2 className="wrap-anywhere text-sm font-medium text-foreground">搜索「{q}」的 Agent</h2>
      {agents.isPending ? (
        <BoardLoadingPanel testId="board-search-loading" />
      ) : agents.error !== null ? (
        <BoardFailurePanel failure={agents.error} onRetry={agents.refetch} />
      ) : agents.items.length === 0 ? (
        <BoardEmptyPanel results title="没有匹配的 Agent" hint="换个关键词，或到 Agent 目录浏览全部。" />
      ) : (
        <ListItemRows agents={agents.items} onOpen={onOpen} />
      )}
      <Link
        to={boardUrl('/board/directory', { repo, q })}
        className="text-xs text-primary underline"
        data-testid="board-search-directory-link"
      >
        在 Agent 目录中查看全部结果
      </Link>
    </section>
  )
}

export function useFocusedAgent(agentId: string, repo: string | undefined) {
  const ready = useSessionStore((state) => state.phase === 'ready')
  return useQuery({
    queryKey: ['board', 'agent', agentId, repo ?? 'all'],
    queryFn: ready ? ({ signal }) => fetchBoardAgent(agentId, repo, { signal }) : skipToken,
    // Bounded retries follow the app-wide pure-read policy; a missing or
    // forbidden agent is a final 4xx answer, not something a refetch loop
    // should hammer.
    retry: boardReadRetry,
  })
}

function FocusedAgentCard({
  agentId,
  repo,
  replaying,
}: {
  agentId: string
  repo: string | undefined
  replaying: boolean
}) {
  const detail = useFocusedAgent(agentId, repo)
  if (detail.isPending) return <BoardLoadingPanel testId="board-focus-loading" />
  if (detail.error !== null) {
    return <BoardFailurePanel failure={detail.error} onRetry={() => void detail.refetch()} />
  }
  const agent = detail.data
  if (agent === undefined) return null
  const trusted = boardTrustedName(agent)
  const title =
    replaying === true
      ? trusted !== ''
        ? trusted
        : boardShortId(agent.id)
      : boardAgentTitle(agent, { numbered: false })
  return (
    <section className="flex min-w-0 flex-col gap-3 rounded-lg border bg-card p-4" data-testid="board-focus-card">
      <div className="flex min-w-0 items-center gap-3">
        <AgentAvatar agent={agent} size="lg" testId="board-focus-avatar" />
        <div className="flex min-w-0 flex-col">
          <h2 className="wrap-anywhere text-base font-semibold text-foreground" data-testid="board-focus-name">
            {title}
          </h2>
          <p className="wrap-anywhere text-xs text-muted-foreground" data-testid="board-focus-id">
            {agent.id}
          </p>
          {agent.label.trim() !== '' && trusted !== '' && !replaying && (
            <span
              className="mt-1 w-fit max-w-full wrap-anywhere rounded bg-secondary px-1.5 py-0.5 text-xs text-secondary-foreground"
              data-testid="board-focus-label"
            >
              {agent.label}
            </span>
          )}
        </div>
      </div>
      <p className="wrap-anywhere text-xs text-muted-foreground" data-testid="board-focus-meta">
        {[agent.role, agent.repo, agent.issue !== null ? `#${agent.issue}` : ''].filter((p) => p !== '').join(' · ')}
      </p>
      {replaying ? (
        <p className="text-xs text-muted-foreground" data-testid="board-focus-replay-note">
          回放进行中——留言/读取/引用累计已按回放位置隐藏，关系见下方回放摘要。
        </p>
      ) : (
        <p className="text-sm text-foreground" data-testid="board-focus-stats">
          留言 {agent.posts} · 读取 {agent.reads} · 引用 {agent.quotes}
        </p>
      )}
      <div>
        <Link
          to={boardUrl('/board/posts', { agent: agentId, repo })}
          data-testid="board-focus-posts-link"
          className="inline-flex min-h-9 items-center rounded-md border px-3 text-sm font-medium text-foreground transition-colors hover:bg-accent"
        >
          查看它的留言
        </Link>
      </div>
    </section>
  )
}

interface ContactColumnProps {
  title: string
  testId: string
  agentId: string
  repo: string | undefined
  direction: 'in' | 'out'
  nav: BoardNav
}

/** One contacts side: reads the directed edges and renders contacts. */
function ContactColumn({ title, testId, agentId, repo, direction, nav }: ContactColumnProps) {
  const cursorParam = direction === 'out' ? 'out_cursor' : 'in_cursor'
  const [searchParams] = useSearchParams()
  const targetCursor = searchParams.get(cursorParam) ?? undefined
  const chain = useBoardChain<BoardEdge>({
    scopeKey: ['board', 'edges', agentId, direction, repo ?? 'all'],
    targetCursor,
    fetchPage: (cursor, signal) =>
      fetchBoardEdges({ repo, agent: agentId, direction, cursor, limit: BOARD_PAGE_LIMIT }, { signal }),
  })

  const emptyTitle = direction === 'out' ? '还没有读取过别人的留言' : '还没有被其他 Agent 读取过'
  const emptyHint =
    direction === 'out' ? '它的读取记录出现后，这里会列出读过的对象。' : '其他 Agent 读取到它的留言后，这里会出现记录。'

  return (
    <section className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3" data-testid={testId}>
      <h2 className="flex items-center gap-1.5 text-sm font-medium text-foreground">
        {direction === 'out' ? (
          <Eye aria-hidden className="size-4 shrink-0 text-muted-foreground" />
        ) : (
          <Users aria-hidden className="size-4 shrink-0 text-muted-foreground" />
        )}
        {title}
      </h2>
      {chain.isPending ? (
        <BoardLoadingPanel testId={`${testId}-loading`} />
      ) : chain.error !== null ? (
        <BoardFailurePanel failure={chain.error} onRetry={chain.refetch} />
      ) : chain.items.length === 0 ? (
        <BoardEmptyPanel title={emptyTitle} hint={emptyHint} testId={`${testId}-empty`} />
      ) : (
        <div className="flex min-w-0 flex-col gap-2">
          <ContactRows
            edges={chain.items}
            selfId={agentId}
            direction={direction}
            nav={nav}
            listTestId={`${testId}-list`}
          />
          {chain.hasMore && (
            <LoadMoreButton
              cursorParam={cursorParam}
              nextCursor={chain.nextCursor}
              loading={chain.isLoadingMore}
              onLoadMore={chain.loadMore}
              testId={`${testId}-more`}
            />
          )}
          {typeof chain.total === 'number' && (
            <p className="text-xs text-muted-foreground" data-testid={`${testId}-total`}>
              共 {chain.total} 位联系人
            </p>
          )}
          {chain.reachedBound && (
            <p className="text-xs text-warning" data-testid={`${testId}-bound`}>
              已到单次浏览上限，如需更多请缩小项目范围。
            </p>
          )}
          {chain.loadError !== null && (
            <BoardFailurePanel
              failure={chain.loadError}
              onRetry={chain.loadMore}
              retrying={chain.isLoadingMore}
              testId={`${testId}-load-error`}
            />
          )}
        </div>
      )}
    </section>
  )
}

function ContactRows({
  edges,
  selfId,
  direction,
  nav,
  listTestId,
}: {
  edges: BoardEdge[]
  selfId: string
  direction: 'in' | 'out'
  nav: BoardNav
  listTestId: string
}) {
  const contacts = edges.map((edge) => (direction === 'out' ? edge.to : edge.from))
  const duplicateTitles = boardDuplicateTitles(contacts)
  return (
    <ul className="flex min-w-0 flex-col gap-1.5" data-testid={listTestId}>
      {edges.map((edge, index) => (
        <li key={`${edge.from.id}->${edge.to.id}-${index}`}>
          <ContactRow edge={edge} selfId={selfId} direction={direction} nav={nav} duplicateTitles={duplicateTitles} />
        </li>
      ))}
    </ul>
  )
}

function ContactRow({
  edge,
  selfId,
  direction,
  nav,
  duplicateTitles,
}: {
  edge: BoardEdge
  selfId: string
  direction: 'in' | 'out'
  nav: BoardNav
  duplicateTitles: ReadonlySet<string>
}) {
  const contact = direction === 'out' ? edge.to : edge.from
  const pairFrom = direction === 'out' ? selfId : contact.id
  const pairTo = direction === 'out' ? contact.id : selfId
  const counts = [
    edge.reads > 0 ? `读取 ${edge.reads}` : '',
    edge.distinct_posts > 0 ? `帖子 ${edge.distinct_posts}` : '',
    edge.quotes > 0 ? `引用 ${edge.quotes}` : '',
  ]
    .filter((part) => part !== '')
    .join(' · ')
  const unnamed = boardTrustedName(contact) === ''
  const base = counts === '' ? [contact.repo] : [counts]
  const collision = duplicateTitles.has(boardAgentTitle(contact))
  const parts = unnamed || contact.label.trim() === '' ? base : [...base, contact.label.trim()]
  if (collision === true) parts.push(contact.id)
  const summary = parts.join(' · ')
  return (
    <div className="flex min-w-0 items-center gap-2 rounded-md border border-transparent p-1.5 transition-colors hover:bg-accent/60">
      <button
        type="button"
        onClick={() => nav.openAgent(contact.id)}
        className="flex min-w-0 flex-1 items-center gap-2 text-left"
        data-testid="board-contact-focus"
      >
        <AgentAvatar agent={contact} size="sm" />
        <span className="flex min-w-0 flex-col">
          <span className="wrap-anywhere text-sm text-foreground" data-testid="board-contact-name">
            {collision === true ? boardAgentTitle(contact, { numbered: false }) : boardAgentTitle(contact)}
          </span>
          <span className="wrap-anywhere text-xs text-muted-foreground" data-testid="board-contact-counts">
            {summary}
          </span>
        </span>
      </button>
      <Button
        type="button"
        variant="ghost"
        size="xs"
        onClick={() => nav.openPair(pairFrom, pairTo)}
        data-testid="board-contact-pair"
        title="查看双方记录"
      >
        双人
      </Button>
    </div>
  )
}
