import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { describe, expect, it } from 'vitest'
import { type BoardPost } from '@/api/board'
import { PostCard } from './board-post'
import { type BoardNav } from './board-shared'

function postWith(author: Pick<BoardPost['author'], 'id' | 'name' | 'label'>): BoardPost {
  return {
    id: 7,
    author: { ...author, role: 'worker', repo: 'ai-daming/clickvibe', issue: 534, task_id: 't-1' },
    published_at: '2026-12-17T15:00:00Z',
    body: '留言正文',
    body_truncated: false,
    readers: 1,
    quotes: [],
  } as BoardPost
}

function renderCard(post: BoardPost, openAgent: (id: string) => void) {
  const nav: BoardNav = {
    openAgent,
    openPost: () => {},
    openRead: () => {},
    openPair: () => {},
  }
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <PostCard post={post} repo="ai-daming/clickvibe" agentFilter={undefined} nav={nav} />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('board posts author display (#534)', () => {
  it('shows the task label when the author has no display name, not the internal worker id', () => {
    const html = renderCard(
      postWith({ id: 'worker:W-ML6USJN5GDU73KJV', name: '', label: 'board-post-author' }),
      () => {},
    )
    expect(html).toContain('board-post-author')
    expect(html).not.toContain('worker:W-ML6USJN5GDU73KJV')
  })

  it('shows 未命名 Agent when both the name and the task label are empty', () => {
    const html = renderCard(postWith({ id: 'worker:w-empty', name: '', label: '' }), () => {})
    expect(html).toContain('未命名 Agent')
    expect(html).not.toContain('worker:w-empty')
  })

  it('renders equal display texts as different cards distinguished by their id-derived avatar hue', () => {
    const render = (id: string) => renderCard(postWith({ id, name: '', label: 'same-label' }), () => {})
    const first = render('worker:w-a')
    const second = render('worker:w-b')
    expect(first).toContain('same-label')
    expect(second).toContain('same-label')
    expect(first).not.toContain('worker:w-a')
    expect(first).not.toBe(second)
  })
})

// ---- Posts view level (#534): filter chip text, ID-keyed filter links ----

import { type BoardAgent } from '@/api/board'
import { BoardPageContext } from './board-page'
import { BoardPostsView } from './board-post'

function agentNamed(id: string, name: string, label: string): BoardAgent {
  return {
    id,
    name,
    role: 'worker',
    repo: 'ai-daming/clickvibe',
    issue: 534,
    task_id: 't-1',
    label,
    posts: 1,
    reads: 0,
    quotes: 0,
  }
}

function seedPosts(client: QueryClient, agentId: string, author: BoardPost['author']) {
  client.setQueryData(['board', 'posts', 'all', agentId, '', 'newest', 'chain', 'end'], {
    items: [
      {
        id: 7,
        author,
        published_at: '2026-12-17T15:00:00Z',
        body: '留言正文',
        body_truncated: false,
        readers: 1,
      },
    ],
    nextCursor: undefined,
    total: 1,
  })
}

function renderPostsView(client: QueryClient, agentParam: string, openAgent: (id: string) => void) {
  const nav = { openAgent, openPost: () => {}, openRead: () => {}, openPair: () => {} }
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <BoardPageContext.Provider value={{ repo: undefined, nav, activityView: undefined }}>
        <MemoryRouter initialEntries={[`/board/posts?agent=${encodeURIComponent(agentParam)}`]}>
          <BoardPostsView />
        </MemoryRouter>
      </BoardPageContext.Provider>
    </QueryClientProvider>,
  )
}

describe('board posts author filter chip (#534)', () => {
  it('shows the task label of the focused agent, not the internal id', () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    seedPosts(client, 'worker:W-ML6USJN5GDU73KJV', {
      id: 'worker:W-ML6USJN5GDU73KJV',
      name: '',
      role: 'worker',
      repo: 'ai-daming/clickvibe',
      issue: 534,
      task_id: 't-1',
      label: 'board-post-author',
    })
    client.setQueryData(
      ['board', 'agent', 'worker:W-ML6USJN5GDU73KJV', 'all'],
      agentNamed('worker:W-ML6USJN5GDU73KJV', '', 'board-post-author'),
    )
    const html = renderPostsView(client, 'worker:W-ML6USJN5GDU73KJV', () => {})
    expect(html).toContain('data-testid="board-posts-author-filter"')
    expect(html).toContain('board-post-author')
    expect(html).not.toContain('worker:W-ML6USJN5GDU73KJV')
  })

  it('never falls back to the raw id while the agent lookup is pending or failed', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    // Force the focused-agent query into the error state before render.
    await client
      .fetchQuery({
        queryKey: ['board', 'agent', 'worker:w-fail', 'all'],
        queryFn: () => Promise.reject(new Error('board: read failed')),
      })
      .catch(() => undefined)
    const html = renderPostsView(client, 'worker:w-fail', () => {})
    expect(html).toContain('data-testid="board-posts-author-filter"')
    expect(html).toContain('未命名 Agent')
    expect(html).not.toContain('worker:w-fail')
  })

  it('keys the chip, the filter link and the jump on each agent id even with equal display texts', () => {
    const jumped: string[] = []
    const htmls: string[] = []
    for (const id of ['worker:w-a', 'worker:w-b']) {
      const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      const author = {
        id,
        name: '',
        role: 'worker',
        repo: 'ai-daming/clickvibe',
        issue: 534,
        task_id: 't-1',
        label: 'same-label',
      }
      seedPosts(client, id, author)
      client.setQueryData(['board', 'agent', id, 'all'], agentNamed(id, '', 'same-label'))
      htmls.push(renderPostsView(client, id, (agentId) => jumped.push(agentId)))
    }
    for (const html of htmls) {
      // Same display text on the chip and the author bar…
      expect(html).toContain('same-label')
      // …while the preserved filter link keeps the original agent id.
      expect(html).toMatch(/agent=worker%3Aw-(a|b)/)
    }
    expect(htmls[0]).toMatch(/agent=worker%3Aw-a/)
    expect(htmls[1]).toMatch(/agent=worker%3Aw-b/)
    expect(htmls[0]).not.toBe(htmls[1])
    expect(jumped).toEqual([])
  })
})
