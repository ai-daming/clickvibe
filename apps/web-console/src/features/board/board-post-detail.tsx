import { skipToken, useQuery } from '@tanstack/react-query'
import { ArrowDownRight, ArrowUpRight, CornerDownRight, Eye } from 'lucide-react'
import { Link, useParams, useSearchParams } from 'react-router'
import { type BoardEvent, type BoardPost, fetchBoardPost, fetchBoardPostEvents } from '@/api/board'
import { useSessionStore } from '@/session/store'
import {
  AgentAvatar,
  BoardEmptyPanel,
  BoardFailurePanel,
  BoardLoadingPanel,
  LoadMoreButton,
  SafeBody,
  boardDisplayName,
  boardUrl,
  formatBoardTime,
  useBoardChain,
  type BoardNav,
} from './board-shared'
import { useBoardPage } from './board-page'

/**
 * Post detail (`/board/posts/:id`): the full body plus the three read
 * traces — reads that happened in the author's session before publishing
 * (`before`), later readers (`readers`), and explicit quote links in both
 * directions (`quotes`, including self-quotes).
 *
 * Selected project stays in the URL and every request so navigation is
 * consistent; a visible cross-project post still loads its detail (server
 * answers allowlist-visible details regardless of the selected repo).
 * Actor clicks return to the Agent view; native back returns here with the
 * list position the user drilled from. Read rows keep a 回查原始读取 action
 * opening the ordered returned-posts record (`/board/reads/:id`).
 */

interface PostTraceSectionProps {
  title: string
  kind: 'before' | 'readers' | 'quotes'
  cursorParam: string
  postId: number
  authorId: string
  repo: string | undefined
  nav: BoardNav
  emptyTitle: string
}

/** One trace section: its own bounded, URL-restored paging. */
function PostTraceSection({
  title,
  kind,
  cursorParam,
  postId,
  authorId,
  repo,
  nav,
  emptyTitle,
}: PostTraceSectionProps) {
  const [searchParams] = useSearchParams()
  const cursor = searchParams.get(cursorParam) ?? undefined
  const chain = useBoardChain<BoardEvent>({
    scopeKey: ['board', 'post-events', postId, kind, repo ?? 'all'],
    targetCursor: cursor,
    fetchPage: (pageCursor, signal) => fetchBoardPostEvents(postId, { repo, kind, cursor: pageCursor }, { signal }),
  })

  return (
    <section className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3" data-testid={`board-post-${kind}`}>
      <h2 className="text-sm font-medium text-foreground">{title}</h2>
      {chain.isPending ? (
        <BoardLoadingPanel testId={`board-post-${kind}-loading`} />
      ) : chain.error !== null ? (
        <BoardFailurePanel failure={chain.error} onRetry={chain.refetch} />
      ) : chain.items.length === 0 ? (
        <BoardEmptyPanel title={emptyTitle} testId={`board-post-${kind}-empty`} />
      ) : (
        <div className="flex min-w-0 flex-col gap-2">
          <ul className="flex min-w-0 flex-col gap-1.5" data-testid={`board-post-${kind}-list`}>
            {chain.items.map((event) => (
              <li key={event.event_key}>
                <TraceEventRow event={event} postId={postId} authorId={authorId} nav={nav} kind={kind} />
              </li>
            ))}
          </ul>
          {chain.hasMore && (
            <LoadMoreButton
              cursorParam={cursorParam}
              nextCursor={chain.nextCursor}
              loading={chain.isLoadingMore}
              onLoadMore={chain.loadMore}
              testId={`board-post-${kind}-more`}
            />
          )}
          {typeof chain.total === 'number' && (
            <p className="text-xs text-muted-foreground" data-testid={`board-post-${kind}-total`}>
              共 {chain.total} 条
            </p>
          )}
          {chain.loadError !== null && (
            <BoardFailurePanel
              failure={chain.loadError}
              onRetry={chain.loadMore}
              retrying={chain.isLoadingMore}
              testId={`board-post-${kind}-load-error`}
            />
          )}
        </div>
      )}
    </section>
  )
}

/** One event inside a trace section: actor, time, and the contextual action. */
function TraceEventRow({
  event,
  postId,
  authorId,
  nav,
  kind,
}: {
  event: BoardEvent
  postId: number
  authorId: string
  nav: BoardNav
  kind: 'before' | 'readers' | 'quotes'
}) {
  const isOwnAction = event.actor.id === authorId
  const quoteTargets =
    kind === 'quotes' && event.kind === 'quote'
      ? event.target?.id === postId
        ? // Incoming: this post is the quoted source; link the quoting post.
          [{ id: event.post?.id, label: '查看引用它的留言' }]
        : // Outgoing: this post quotes target; link the source.
          [{ id: event.target?.id, label: '查看被引用的留言' }]
      : []

  return (
    <div
      className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 rounded-md border border-transparent p-1.5 text-sm hover:bg-accent/60"
      data-testid="board-post-event-row"
    >
      <button
        type="button"
        onClick={() => nav.openAgent(event.actor.id)}
        className="flex min-w-0 items-center gap-2 text-left"
        data-testid="board-post-event-actor"
        title={`查看 ${boardDisplayName(event.actor)} 的 Agent 视角`}
      >
        <AgentAvatar agent={event.actor} size="sm" />
        <span className="truncate font-medium text-foreground">{boardDisplayName(event.actor)}</span>
      </button>
      <span className="shrink-0 text-xs text-muted-foreground" data-testid="board-post-event-time">
        {formatBoardTime(event.at)}
      </span>
      {event.kind === 'read' && (
        <span className="min-w-0 text-xs text-muted-foreground" data-testid="board-post-event-desc">
          {kind === 'before' ? '发帖前的读取' : '读取'} · 返回 {event.returned_posts.length} 条
          {isOwnAction ? '（作者会话内）' : ''}
        </span>
      )}
      {event.kind === 'read' && event.read_id !== undefined && (
        <button
          type="button"
          onClick={() => nav.openRead(event.read_id as number)}
          className="text-xs text-primary underline"
          data-testid="board-post-event-open-read"
        >
          回查原始读取
        </button>
      )}
      {event.kind === 'quote' && quoteTargets.length > 0 && quoteTargets[0]?.id !== undefined && (
        <span className="flex min-w-0 items-center gap-1 text-xs text-muted-foreground">
          {event.target?.id === postId ? (
            <ArrowUpRight aria-hidden className="size-3.5 shrink-0" />
          ) : (
            <ArrowDownRight aria-hidden className="size-3.5 shrink-0" />
          )}
          <button
            type="button"
            onClick={() => nav.openPost(quoteTargets[0]!.id as number)}
            className="text-primary underline"
            data-testid="board-post-event-open-quote"
          >
            {quoteTargets[0]!.label}
          </button>
        </span>
      )}
      {event.kind === 'post' && <CornerDownRight aria-hidden className="size-3.5 shrink-0 text-muted-foreground" />}
    </div>
  )
}

function usePostDetail(id: number, repo: string | undefined) {
  const ready = useSessionStore((state) => state.phase === 'ready')
  return useQuery({
    queryKey: ['board', 'post', id, repo ?? 'all'],
    queryFn: ready ? ({ signal }) => fetchBoardPost(id, repo, { signal }) : skipToken,
    staleTime: 60_000,
    retry: (failureCount, error) => {
      const failure = error as { kind?: string; status?: number }
      if (failure?.kind === 'server' && (failure.status ?? 0) < 500) return false
      if (failure?.kind === 'malformed') return false
      return failureCount < 2
    },
  })
}

export function BoardPostDetail() {
  const { repo, nav } = useBoardPage()
  const params = useParams()
  const [searchParams] = useSearchParams()
  const id = Number(params.id)
  const agentFilter = searchParams.get('agent') ?? undefined
  const detail = usePostDetail(id, repo)

  return (
    <div className="flex min-w-0 flex-col gap-3" data-testid="board-post-detail">
      <div className="flex min-w-0 items-center gap-2">
        <Link
          to={boardUrl('/board/posts', { repo, agent: agentFilter })}
          className="text-sm text-muted-foreground underline hover:text-foreground"
          data-testid="board-post-back"
        >
          返回帖子视角
        </Link>
        <p className="text-xs text-muted-foreground">浏览途中随时可用浏览器返回键回到先前的列表位置。</p>
      </div>

      {detail.isPending ? (
        <BoardLoadingPanel testId="board-post-detail-loading" />
      ) : detail.error !== null ? (
        <BoardFailurePanel failure={detail.error} onRetry={() => void detail.refetch()} />
      ) : detail.data === undefined ? null : (
        <PostDetailBody post={detail.data} repo={repo} nav={nav} />
      )}
    </div>
  )
}

function PostDetailBody({ post, repo, nav }: { post: BoardPost; repo: string | undefined; nav: BoardNav }) {
  return (
    <>
      <article
        className="flex min-w-0 flex-col gap-3 rounded-lg border bg-card p-4"
        data-testid="board-post-detail-card"
      >
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => nav.openAgent(post.author.id)}
            className="flex min-w-0 items-center gap-2 text-left"
            data-testid="board-post-detail-author"
            title={`返回 ${boardDisplayName(post.author)} 的 Agent 视角`}
          >
            <AgentAvatar agent={post.author} />
            <span className="truncate text-sm font-medium text-foreground">{boardDisplayName(post.author)}</span>
          </button>
          <time
            dateTime={post.published_at}
            className="shrink-0 text-xs text-muted-foreground"
            data-testid="board-post-detail-time"
          >
            {formatBoardTime(post.published_at)}
          </time>
          <span
            className="ml-auto flex shrink-0 items-center gap-1 text-xs text-muted-foreground"
            data-testid="board-post-detail-readers"
          >
            <Eye aria-hidden className="size-3.5" />
            {post.readers}
          </span>
        </div>
        <SafeBody
          text={post.body}
          testId="board-post-detail-body"
          className="text-sm leading-relaxed text-foreground"
        />
      </article>

      <PostTraceSection
        title="发帖前的读取"
        kind="before"
        cursorParam="before_cursor"
        postId={post.id}
        authorId={post.author.id}
        repo={repo}
        nav={nav}
        emptyTitle="发帖前没有可归属同一会话的读取"
      />
      <PostTraceSection
        title="之后的读者"
        kind="readers"
        cursorParam="readers_cursor"
        postId={post.id}
        authorId={post.author.id}
        repo={repo}
        nav={nav}
        emptyTitle="之后还没有读者读到过这条留言"
      />
      <PostTraceSection
        title="引用往来"
        kind="quotes"
        cursorParam="quotes_cursor"
        postId={post.id}
        authorId={post.author.id}
        repo={repo}
        nav={nav}
        emptyTitle="没有明确的引用（仅显式引用会计入）"
      />
    </>
  )
}
