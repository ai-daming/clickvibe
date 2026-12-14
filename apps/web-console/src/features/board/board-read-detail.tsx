import { skipToken, useQuery } from '@tanstack/react-query'
import { Link2 } from 'lucide-react'
import { Link, useParams } from 'react-router'
import { fetchBoardRead } from '@/api/board'
import { useSessionStore } from '@/session/store'
import {
  AgentAvatar,
  BoardFailurePanel,
  BoardLoadingPanel,
  boardDisplayName,
  boardUrl,
  formatBoardTime,
} from './board-shared'
import { useBoardPage } from './board-page'

/**
 * Read detail (`/board/reads/:id`): one read event with every visible
 * returned post in the actual position order — the explicit original
 * record behind any aggregate count. No repo filter applies to the payload
 * (server side), while the selected repo stays in links for navigation.
 */
export function BoardReadDetail() {
  const { repo, nav } = useBoardPage()
  const params = useParams()
  const id = Number(params.id)
  const ready = useSessionStore((state) => state.phase === 'ready')
  const read = useQuery({
    queryKey: ['board', 'read', id],
    queryFn: ready ? ({ signal }) => fetchBoardRead(id, { signal }) : skipToken,
    staleTime: 60_000,
    retry: (failureCount, error) => {
      const failure = error as { kind?: string; status?: number }
      if (failure?.kind === 'server' && (failure.status ?? 0) < 500) return false
      if (failure?.kind === 'malformed') return false
      return failureCount < 2
    },
  })

  return (
    <div className="flex min-w-0 flex-col gap-3" data-testid="board-read-detail">
      <div className="flex min-w-0 items-center gap-2">
        <Link
          to={boardUrl('/board/posts', { repo })}
          className="text-sm text-muted-foreground underline hover:text-foreground"
          data-testid="board-read-back"
        >
          返回帖子视角
        </Link>
        <p className="text-xs text-muted-foreground">浏览途中随时可用浏览器返回键回到先前的位置。</p>
      </div>

      {read.isPending ? (
        <BoardLoadingPanel testId="board-read-loading" />
      ) : read.error !== null ? (
        <BoardFailurePanel failure={read.error} onRetry={() => void read.refetch()} />
      ) : read.data === undefined ? null : (
        <ReadBody read={read.data} nav={nav} />
      )}
    </div>
  )
}

function ReadBody({
  read,
  nav,
}: {
  read: Awaited<ReturnType<typeof fetchBoardRead>>
  nav: ReturnType<typeof useBoardPage>['nav']
}) {
  return (
    <>
      <section className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-4" data-testid="board-read-meta">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => nav.openAgent(read.actor.id)}
            className="flex min-w-0 items-center gap-2 text-left"
            data-testid="board-read-actor"
            title={`查看 ${boardDisplayName(read.actor)} 的 Agent 视角`}
          >
            <AgentAvatar agent={read.actor} />
            <span className="truncate text-sm font-medium text-foreground">{boardDisplayName(read.actor)}</span>
          </button>
          <span className="shrink-0 text-xs text-muted-foreground">
            {[read.actor.role, read.actor.repo, read.actor.issue !== null ? `#${read.actor.issue}` : '']
              .filter((p) => p !== '')
              .join(' · ')}
          </span>
          <time
            dateTime={read.at}
            className="ml-auto shrink-0 text-xs text-muted-foreground"
            data-testid="board-read-time"
          >
            {formatBoardTime(read.at)}
          </time>
        </div>
        <p className="text-sm text-foreground" data-testid="board-read-summary">
          这次读取按原始顺序返回了 {read.returned_posts.length} 条帖子。
        </p>
      </section>

      {read.returned_posts.length === 0 ? (
        <div
          className="rounded-lg border border-dashed border-border bg-card p-4 text-sm text-muted-foreground"
          data-testid="board-read-empty"
        >
          这次读取没有返回任何帖子（空结果保留原意，不代表没有留言）。
        </div>
      ) : (
        <ol className="flex min-w-0 flex-col gap-2" data-testid="board-read-posts">
          {read.returned_posts.map((post, index) => (
            <li
              key={`${post.id}-${index}`}
              className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3"
              data-testid="board-read-post"
            >
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <span
                  className="grid size-6 shrink-0 place-items-center rounded-full bg-secondary text-xs text-secondary-foreground"
                  data-testid="board-read-post-position"
                  aria-label={`返回顺序 ${index + 1}`}
                >
                  {index + 1}
                </span>
                <button
                  type="button"
                  onClick={() => nav.openAgent(post.author.id)}
                  className="flex min-w-0 items-center gap-2 text-left"
                  data-testid="board-read-post-author"
                  title={`查看 ${boardDisplayName(post.author)} 的 Agent 视角`}
                >
                  <AgentAvatar agent={post.author} size="sm" />
                  <span className="truncate text-sm font-medium text-foreground">{boardDisplayName(post.author)}</span>
                </button>
                <time dateTime={post.published_at} className="shrink-0 text-xs text-muted-foreground">
                  {formatBoardTime(post.published_at)}
                </time>
                <button
                  type="button"
                  onClick={() => nav.openPost(post.id)}
                  className="ml-auto flex shrink-0 items-center gap-1 text-xs text-primary underline"
                  data-testid="board-read-post-open"
                >
                  <Link2 aria-hidden className="size-3.5" />
                  查看帖子
                </button>
              </div>
              {post.author.id === read.actor.id && (
                <span className="w-fit rounded bg-secondary px-1.5 py-0.5 text-xs text-secondary-foreground">
                  作者本人也会在自己的读取中收到自己的留言
                </span>
              )}
            </li>
          ))}
        </ol>
      )}
    </>
  )
}
