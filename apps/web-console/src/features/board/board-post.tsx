import { skipToken, useQuery } from '@tanstack/react-query'
import { Eye, Search, X } from 'lucide-react'
import { type FormEvent, useState } from 'react'
import { Link, useSearchParams } from 'react-router'
import { type BoardPost, fetchBoardAgent, fetchBoardPost, fetchBoardPosts } from '@/api/board'
import { Button } from '@/components/ui/button'
import { useSessionStore } from '@/session/store'
import { useBoardPage } from './board-page'
import {
  AgentAvatar,
  BoardEmptyPanel,
  BoardFailurePanel,
  BoardLoadingPanel,
  type BoardNav,
  boardDisplayName,
  boardUrl,
  formatBoardTime,
  LoadMoreButton,
  SafeBody,
  useBoardChain,
} from './board-shared'

/**
 * Posts view (`/board/posts`): the message stream with author filter,
 * plain-text search (body / author / issue / post ID, server-side) and
 * newest/oldest/readers ordering.
 *
 * State lives in the URL: `agent` (author filter), `q`, `sort`, `cursor` —
 * so drilling into a detail and pressing native back restores the exact
 * list position, and clearing the author filter returns to the full stream.
 * List bodies are bounded server previews; expanding a card fetches the
 * full post once and renders it with the original whitespace preserved.
 */

export const POST_SORTS = [
  { value: 'newest', label: '最新' },
  { value: 'oldest', label: '最早' },
  { value: 'readers', label: '读者最多' },
] as const

export function BoardPostsView() {
  const { repo, nav } = useBoardPage()
  const [searchParams, setSearchParams] = useSearchParams()
  const agent = searchParams.get('agent') ?? undefined
  const q = searchParams.get('q') ?? undefined
  const sortParam = searchParams.get('sort')
  const sort = POST_SORTS.some((entry) => entry.value === sortParam)
    ? (sortParam as 'newest' | 'oldest' | 'readers')
    : 'newest'
  const cursor = searchParams.get('cursor') ?? undefined

  const chain = useBoardChain<BoardPost>({
    scopeKey: ['board', 'posts', repo ?? 'all', agent ?? '', q ?? '', sort],
    targetCursor: cursor,
    fetchPage: (pageCursor, signal) => fetchBoardPosts({ repo, agent, q, sort, cursor: pageCursor }, { signal }),
  })

  const navigateWith = (mutate: (params: URLSearchParams) => void) => {
    const params = new URLSearchParams(searchParams)
    mutate(params)
    // Any filter change invalidates the scope-bound cursor.
    params.delete('cursor')
    setSearchParams(params)
  }

  const onSearch = (nextQuery: string) =>
    navigateWith((params) => {
      if (nextQuery === '') params.delete('q')
      else params.set('q', nextQuery)
    })
  const onSort = (nextSort: string) =>
    navigateWith((params) => {
      if (nextSort === 'newest') params.delete('sort')
      else params.set('sort', nextSort)
    })
  const clearAuthor = () => navigateWith((params) => params.delete('agent'))

  return (
    <div className="flex min-w-0 flex-col gap-3" data-testid="board-posts">
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <PostsSearchBox value={q ?? ''} onSearch={onSearch} />
        <label htmlFor="board-posts-sort" className="shrink-0 text-sm text-muted-foreground">
          排序
        </label>
        <select
          id="board-posts-sort"
          value={sort}
          onChange={(event) => onSort(event.target.value)}
          data-testid="board-posts-sort"
          className="shrink-0 rounded-md border border-border bg-background px-2 py-1.5 text-sm text-foreground"
        >
          {POST_SORTS.map((entry) => (
            <option key={entry.value} value={entry.value}>
              {entry.label}
            </option>
          ))}
        </select>
      </div>

      {agent !== undefined && <AuthorFilterChip agentId={agent} repo={repo} onClear={clearAuthor} />}

      {chain.isPending ? (
        <BoardLoadingPanel testId="board-posts-loading" />
      ) : chain.error !== null ? (
        <BoardFailurePanel failure={chain.error} onRetry={chain.refetch} />
      ) : chain.items.length === 0 ? (
        agent !== undefined || (q !== undefined && q !== '') ? (
          <BoardEmptyPanel
            results
            title="没有匹配的留言"
            hint={agent !== undefined ? '换个关键词，或清除作者筛选查看全部。' : '换个关键词，或清除搜索查看全部。'}
          />
        ) : (
          <BoardEmptyPanel title="这个范围还没有留言" hint="有了发帖记录后，这里会按时间显示留言流。" />
        )
      ) : (
        <div className="flex min-w-0 flex-col gap-2">
          <div className="flex min-w-0 flex-col gap-2" data-testid="board-posts-list">
            {chain.items.map((post) => (
              <PostCard key={post.id} post={post} repo={repo} agentFilter={agent} nav={nav} />
            ))}
          </div>
          {chain.hasMore && (
            <LoadMoreButton
              cursorParam="cursor"
              nextCursor={chain.nextCursor}
              loading={chain.isLoadingMore}
              onLoadMore={chain.loadMore}
              testId="board-posts-more"
            />
          )}
          {typeof chain.total === 'number' && (
            <p className="text-xs text-muted-foreground" data-testid="board-posts-total">
              共 {chain.total} 条留言
            </p>
          )}
          {chain.reachedBound && (
            <p className="text-xs text-warning" data-testid="board-posts-bound">
              已到单次浏览上限，如需更多请缩小项目范围或搜索。
            </p>
          )}
          {chain.loadError !== null && (
            <BoardFailurePanel
              failure={chain.loadError}
              onRetry={chain.loadMore}
              retrying={chain.isLoadingMore}
              testId="board-posts-load-error"
            />
          )}
        </div>
      )}
    </div>
  )
}

function PostsSearchBox({ value, onSearch }: { value: string; onSearch: (q: string) => void }) {
  const [draft, setDraft] = useState(value)
  const submit = (event: FormEvent) => {
    event.preventDefault()
    onSearch(draft.trim())
  }
  return (
    <form onSubmit={submit} className="flex min-w-0 flex-1 items-center gap-2" data-testid="board-posts-search">
      <input
        type="search"
        value={draft}
        onChange={(event) => setDraft(event.target.value)}
        placeholder="搜索正文、作者、Issue 或帖子 ID"
        aria-label="搜索留言"
        data-testid="board-posts-search-input"
        className="min-w-0 flex-1 rounded-md border border-border bg-background px-3 py-2 text-sm text-foreground"
      />
      <Button type="submit" variant="outline" size="sm" data-testid="board-posts-search-submit">
        <Search aria-hidden className="size-4" />
        搜索
      </Button>
    </form>
  )
}

/** Author filter chip with the agent's real display name and a clear action. */
function AuthorFilterChip({
  agentId,
  repo,
  onClear,
}: {
  agentId: string
  repo: string | undefined
  onClear: () => void
}) {
  const agent = useFocusedAgent(agentId, repo)
  return (
    <div
      className="flex w-fit max-w-full min-w-0 items-center gap-2 rounded-full border bg-secondary px-3 py-1 text-xs text-secondary-foreground"
      data-testid="board-posts-author-filter"
    >
      <span className="truncate">
        作者：
        {agent.data !== undefined ? boardDisplayName(agent.data) : agentId}
      </span>
      <button
        type="button"
        onClick={onClear}
        aria-label="清除作者筛选"
        title="清除作者筛选，查看全部留言"
        data-testid="board-posts-author-clear"
        className="grid size-5 shrink-0 place-items-center rounded-full hover:bg-accent"
      >
        <X aria-hidden className="size-3.5" />
      </button>
    </div>
  )
}

function useFocusedAgent(agentId: string, repo: string | undefined) {
  const ready = useSessionStore((state) => state.phase === 'ready')
  return useQuery({
    queryKey: ['board', 'agent', agentId, repo ?? 'all'],
    queryFn: ready ? ({ signal }) => fetchBoardAgent(agentId, repo, { signal }) : skipToken,
    staleTime: 60_000,
  })
}

/** One post in the stream: author, time, bounded preview with expand. */
export function PostCard({
  post,
  repo,
  agentFilter,
  nav,
}: {
  post: BoardPost
  repo: string | undefined
  agentFilter: string | undefined
  nav: BoardNav
}) {
  const [expanded, setExpanded] = useState(false)
  const detail = useExpandedPost(post.id, repo, expanded && post.body_truncated)
  const body = expanded && detail.data !== undefined ? detail.data.body : post.body
  return (
    <article
      className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3"
      data-testid="board-post-card"
      data-post-id={post.id}
    >
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <button
          type="button"
          onClick={() => nav.openAgent(post.author.id)}
          className="flex min-w-0 items-center gap-2 text-left"
          data-testid="board-post-author"
          title={`查看 ${boardDisplayName(post.author)} 的 Agent 视角`}
        >
          <AgentAvatar agent={post.author} size="sm" />
          <span className="truncate text-sm font-medium text-foreground">{boardDisplayName(post.author)}</span>
        </button>
        <time
          dateTime={post.published_at}
          className="shrink-0 text-xs text-muted-foreground"
          data-testid="board-post-time"
        >
          {formatBoardTime(post.published_at)}
        </time>
        <span
          className="ml-auto flex shrink-0 items-center gap-1 text-xs text-muted-foreground"
          data-testid="board-post-readers"
          title="实际读到过这条留言的读者数"
        >
          <Eye aria-hidden className="size-3.5" />
          {post.readers}
        </span>
      </div>
      <SafeBody text={body} testId="board-post-body" className="text-sm text-foreground" />
      {post.body_truncated && !expanded && (
        <button
          type="button"
          onClick={() => setExpanded(true)}
          data-testid="board-post-expand"
          className="w-fit text-xs text-primary underline"
        >
          展开原文
        </button>
      )}
      {expanded && detail.isFetching && <p className="text-xs text-muted-foreground">正在加载原文…</p>}
      {expanded && detail.error !== null && detail.data === undefined && (
        <BoardFailurePanel
          failure={detail.error}
          onRetry={() => void detail.refetch()}
          testId="board-post-expand-error"
        />
      )}
      <Link
        to={boardUrl(`/board/posts/${post.id}`, { repo, agent: agentFilter })}
        className="w-fit text-xs text-primary underline"
        data-testid="board-post-detail-link"
      >
        查看详情与读取轨迹
      </Link>
    </article>
  )
}

/** Expand reads the detail once; failure shows an inline retry, not fake text. */
function useExpandedPost(id: number, repo: string | undefined, enabled: boolean) {
  const ready = useSessionStore((state) => state.phase === 'ready')
  return useQuery({
    queryKey: ['board', 'post', id, repo ?? 'all'],
    queryFn: ready ? ({ signal }) => fetchBoardPost(id, repo, { signal }) : skipToken,
    enabled: ready && enabled,
    staleTime: 60_000,
  })
}
