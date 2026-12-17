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
