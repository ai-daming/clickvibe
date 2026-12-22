import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsPosts from './OpsPosts'
import type { OpsViewProps } from './contracts'
import type { PostView, PostsResponse } from '../../api/types'
import { jsonResponse } from '../../test/helpers'

// Tests for the read-only 留言板 subview (issue #628): keyword search via
// GET /api/posts?q=, project filtering, plain-text safe rendering, and the
// redacted failure path when /api/posts errors.

function makePost(patch: Partial<PostView> = {}): PostView {
  return {
    id: 'p1',
    agent: 'ops-posts',
    role: 'worker',
    op: 'posted',
    text: '留言正文 <img src=x onerror=alert(1)>',
    time: '2025-01-01T00:00:00Z',
    project: 'demo',
    issue: '42',
    author_display: '运维助手',
    ...patch,
  }
}

function props(over: Partial<OpsViewProps> = {}): OpsViewProps {
  return {
    projects: ['demo'],
    project: '',
    onProjectChange: () => {},
    onOpenIssue: () => {},
    ...over,
  }
}

const emptyResponse: PostsResponse = { posts: [] }

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('OpsPosts', () => {
  it('fetches /api/posts with no-store and renders posts read-only', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) =>
      jsonResponse({ posts: [makePost()] } satisfies PostsResponse),
    )
    vi.stubGlobal('fetch', fetchMock as unknown as typeof fetch)
    render(<OpsPosts {...props()} />)

    expect(await screen.findByText(/留言正文/)).toBeInTheDocument()
    expect(screen.getByText('运维助手')).toBeInTheDocument()
    expect(screen.getByText('demo#42')).toBeInTheDocument()
    // Read-only: no text input to create posts, only the search field.
    expect(screen.queryByRole('textbox')).toBeNull()
    expect(screen.getByRole('searchbox', { name: '留言关键词' })).toBeInTheDocument()
    // No-store contract on every call.
    for (const call of fetchMock.mock.calls) {
      expect(call[1]?.cache).toBe('no-store')
    }
  })

  it('sends the keyword as q on search and re-fetches', async () => {
    const user = userEvent.setup()
    const fetchMock = vi.fn(async (_path: string) => jsonResponse(emptyResponse))
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsPosts {...props()} />)
    await screen.findByText('没有匹配的留言。')

    await user.type(screen.getByRole('searchbox', { name: '留言关键词' }), '部署')
    await user.click(screen.getByRole('button', { name: '检索' }))

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenLastCalledWith(
        '/api/posts?q=' + encodeURIComponent('部署'),
        expect.objectContaining({ cache: 'no-store' }),
      )
    })
  })

  it('narrows the list by the shared project filter', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({ id: 'p1', project: 'demo', text: 'demo 的留言' }),
            makePost({ id: 'p2', project: 'other', text: 'other 的留言' }),
          ] satisfies PostView[],
        } satisfies PostsResponse),
      ),
    )
    const { rerender } = render(<OpsPosts {...props({ project: 'demo' })} />)
    expect(await screen.findByText(/demo 的留言/)).toBeInTheDocument()
    expect(screen.queryByText('other 的留言')).toBeNull()

    // Clearing the filter shows everything again.
    rerender(<OpsPosts {...props({ project: '' })} />)
    expect(await screen.findByText(/other 的留言/)).toBeInTheDocument()
    expect(screen.getByText(/demo 的留言/)).toBeInTheDocument()
  })

  it('renders board content as plain text, never as HTML', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ posts: [makePost()] } satisfies PostsResponse)),
    )
    const { container } = render(<OpsPosts {...props()} />)
    await screen.findByText(/留言正文/)
    // The payload must not become a live element anywhere in the tree.
    expect(container.querySelector('img')).toBeNull()
  })

  it('shows a redacted error when /api/posts fails, without leaking internals', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({ error: 'disk on fire' }, 500)))
    render(<OpsPosts {...props()} />)

    expect(await screen.findByRole('alert')).toHaveTextContent('服务出现内部错误，请稍后重试')
    expect(screen.getByRole('alert').textContent).not.toContain('disk on fire')
  })

  it('shows a redacted network error and keeps the view alive', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => Promise.reject(new TypeError('Failed to fetch'))))
    render(<OpsPosts {...props()} />)

    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常，请检查网络连接后重试')
  })

  it('recovers on refresh after a failure', async () => {
    const user = userEvent.setup()
    let ok = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        ok
          ? jsonResponse({ posts: [makePost({ text: '恢复后的留言' })] } satisfies PostsResponse)
          : jsonResponse({}, 503),
      ),
    )
    render(<OpsPosts {...props()} />)
    expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')

    ok = true
    await user.click(screen.getByRole('button', { name: '刷新' }))
    expect(await screen.findByText('恢复后的留言')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).toBeNull()
  })
})
