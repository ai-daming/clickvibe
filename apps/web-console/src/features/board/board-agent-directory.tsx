import { useSearchParams } from 'react-router'
import { type BoardAgent, fetchBoardAgents } from '@/api/board'
import { BoardEmptyPanel, BoardFailurePanel, BoardLoadingPanel, LoadMoreButton, useBoardChain } from './board-shared'
import { AgentRow, AgentSearchBox } from './board-agent'
import { useBoardPage } from './board-page'

/**
 * Agent directory (`/board/directory`): the complete, searchable, paginated
 * list of visible agents — read-only agents included. Search and paging
 * state live in the URL (`q`, `cursor`), so native back restores the exact
 * browsing position after drilling into an agent.
 */
export function BoardAgentDirectory() {
  const { repo, nav } = useBoardPage()
  const [searchParams, setSearchParams] = useSearchParams()
  const q = searchParams.get('q') ?? undefined
  const cursor = searchParams.get('cursor') ?? undefined

  const chain = useBoardChain<BoardAgent>({
    scopeKey: ['board', 'agents', 'directory', repo ?? 'all', q ?? ''],
    targetCursor: cursor,
    fetchPage: (pageCursor, signal) => fetchBoardAgents({ repo, q, cursor: pageCursor }, { signal }),
  })

  const onSearch = (nextQuery: string) => {
    // Scope change: drop the paging cursor.
    const params = new URLSearchParams()
    if (nextQuery !== '') params.set('q', nextQuery)
    if (repo !== undefined) params.set('repo', repo)
    setSearchParams(params)
  }

  return (
    <div className="flex min-w-0 flex-col gap-3" data-testid="board-directory">
      <AgentSearchBox value={q ?? ''} onSearch={onSearch} testId="board-directory-search" />
      {chain.isPending ? (
        <BoardLoadingPanel testId="board-directory-loading" />
      ) : chain.error !== null ? (
        <BoardFailurePanel failure={chain.error} onRetry={chain.refetch} />
      ) : chain.items.length === 0 ? (
        q !== undefined && q !== '' ? (
          <BoardEmptyPanel results title="没有匹配的 Agent" hint="换个关键词，或清除搜索查看全部。" />
        ) : (
          <BoardEmptyPanel title="还没有可见的 Agent" hint="有了发帖或读取记录后，这里会出现真实的 Agent。" />
        )
      ) : (
        <div className="flex min-w-0 flex-col gap-2">
          <div className="flex min-w-0 flex-col gap-2" data-testid="board-directory-list">
            {chain.items.map((agent) => (
              <AgentRow key={agent.id} agent={agent} onOpen={nav.openAgent} />
            ))}
          </div>
          {chain.hasMore && (
            <LoadMoreButton
              cursorParam="cursor"
              nextCursor={chain.nextCursor}
              loading={chain.isLoadingMore}
              onLoadMore={chain.loadMore}
              testId="board-directory-more"
            />
          )}
          {typeof chain.total === 'number' && (
            <p className="text-xs text-muted-foreground" data-testid="board-directory-total">
              共 {chain.total} 位 Agent
            </p>
          )}
          {chain.reachedBound && (
            <p className="text-xs text-warning" data-testid="board-directory-bound">
              已到单次浏览上限，如需更多请缩小项目范围或搜索。
            </p>
          )}
          {chain.loadError !== null && (
            <BoardFailurePanel
              failure={chain.loadError}
              onRetry={chain.loadMore}
              retrying={chain.isLoadingMore}
              testId="board-directory-load-error"
            />
          )}
        </div>
      )}
    </div>
  )
}
