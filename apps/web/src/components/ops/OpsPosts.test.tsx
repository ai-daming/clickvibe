import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsPosts from './OpsPosts'
import type { OpsViewProps } from './contracts'
import type { BoardReadView, PostView, PostsResponse } from '../../api/types'
import { jsonResponse, routeByPath } from '../../test/helpers'

// Tests for the read-only 留言板 subview (issue #628): keyword search via
// GET /api/posts?q=, project filtering, plain-text safe rendering, and the
// redacted failure path when /api/posts errors. Also covers the #699 port
// of per-post read statistics from /api/board-reads and its NDJSON export.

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

function makeRead(patch: Partial<BoardReadView> = {}): BoardReadView {
  return {
    id: 'r1',
    time: '2025-01-02T00:00:00Z',
    project: 'demo',
    issue: '42',
    role: 'reviewer',
    agent: 'review-agent',
    profile: { name: '评审员' },
    post_ids: ['p1'],
    ...patch,
  }
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('OpsPosts', () => {
  it('resolves cross-project quote IDs and verifies the quoted project and issue before leaving', async () => {
    const user = userEvent.setup()
    const onOpenIssue = vi.fn()
    const fetchMock = routeByPath({
      '/api/posts': {
        posts: [
          makePost({ quotes: ['p2', '历史引用'], text: '回复', author_display: undefined, profile: { name: '发布者' } }),
          makePost({ id: 'p2', project: 'other', text: '原帖正文', author_display: '原帖作者' }),
        ],
      },
      '/api/board-reads': { reads: [] },
      '/api/issues/discussion': { project: 'demo', issue_id: '42' },
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsPosts {...props({ project: 'demo', projects: ['demo', 'other'], onOpenIssue })} />)

    expect(await screen.findByText('发布者')).toBeVisible()
    const quote = screen.getByRole('list', { name: '引用内容' })
    expect(within(quote).getByText('原帖作者')).toBeVisible()
    expect(within(quote).getByText('原帖正文')).toBeVisible()
    expect(within(quote).getByText('历史引用')).toBeVisible()
    await user.click(within(quote).getByRole('button', { name: 'other#42' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('无法核实来源工单 other#42')
    expect(onOpenIssue).not.toHaveBeenCalled()
    expect(fetchMock).toHaveBeenCalledWith('/api/issues/discussion?project=other&issue=42', expect.anything())
    await user.click(screen.getByRole('button', { name: 'demo#42' }))
    await waitFor(() => expect(onOpenIssue).toHaveBeenCalledWith('demo', '42'))
  })

  it('loads missing quoted sources on search re-entry and keeps historical source fields readable', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/posts?')) {
        return jsonResponse({
          posts: [
            makePost({ quotes: ['p2', '历史引用'], project: undefined, agent: undefined, author_display: undefined }),
          ],
        })
      }
      if (path === '/api/posts') {
        return jsonResponse({ posts: [makePost({ id: 'p2', issue: undefined, text: '原帖摘录' })] })
      }
      return jsonResponse({ reads: [] })
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsPosts {...props()} scope={{ view: 'posts', member: '', keyword: '查询' }} />)

    expect(await screen.findByText('原帖摘录')).toBeVisible()
    expect(screen.getByText('历史引用')).toBeVisible()
    expect(screen.getByText('未知作者')).toBeVisible()
    expect(screen.getByText('项目未记录 #42')).toBeVisible()
    expect(screen.queryByRole('button', { name: /#42|^demo$/ })).toBeNull()
    expect(fetchMock.mock.calls[0][0]).toBe('/api/posts?q=' + encodeURIComponent('查询'))
  })

  it('fetches /api/posts with no-store and renders posts alongside the human topic form', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) =>
      jsonResponse({ posts: [makePost()] } satisfies PostsResponse),
    )
    vi.stubGlobal('fetch', fetchMock as unknown as typeof fetch)
    render(<OpsPosts {...props()} />)

    expect(await screen.findByText(/留言正文/)).toBeInTheDocument()
    expect(screen.getByText('运维助手')).toBeInTheDocument()
    expect(screen.getByText('demo#42')).toBeInTheDocument()
    // Only the human topic form and the search field accept input; posts
    // themselves stay read-only.
    expect(screen.getByRole('textbox', { name: '话题正文' })).toBeInTheDocument()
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

    await user.type(screen.getByRole('searchbox', { name: '留言关键词' }), '  部署  ')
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

  it('shows per-post read counts loaded from /api/board-reads (#699 port)', async () => {
    vi.stubGlobal(
      'fetch',
      routeByPath({
        '/api/posts': { posts: [makePost({ id: 'p1' }), makePost({ id: 'p2', text: '第二条' })] },
        '/api/board-reads': () => ({
          reads: [
            makeRead({ id: 'r1', post_ids: ['p1'] }),
            // One read serving two posts counts once per post.
            makeRead({ id: 'r2', post_ids: ['p1', 'p2'] }),
          ],
        }),
      }),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/留言正文/)
    const toggles = screen.getAllByRole('button', { name: /^谁看过 · 阅读 \d+ 次$/ })
    expect(toggles).toHaveLength(2)
    expect(screen.getByRole('button', { name: '谁看过 · 阅读 2 次' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeInTheDocument()
    for (const call of (fetch as ReturnType<typeof vi.fn>).mock.calls) {
      expect((call[1] as RequestInit | undefined)?.cache).toBe('no-store')
    }
  })

  it('renders posts before read statistics resolve, then enables counts', async () => {
    let resolveReads!: (res: Response) => void
    vi.stubGlobal(
      'fetch',
      vi.fn((path: string) => {
        if (path.startsWith('/api/board-reads')) {
          return new Promise<Response>((resolve) => {
            resolveReads = resolve
          })
        }
        return Promise.resolve(jsonResponse({ posts: [makePost()] } satisfies PostsResponse))
      }),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/留言正文/)
    const pending = await screen.findByRole('button', { name: '阅读统计加载中…' })
    expect(pending).toBeDisabled()
    expect(screen.getByRole('searchbox', { name: '留言关键词' })).toBeEnabled()

    await act(async () => {
      resolveReads(jsonResponse({ reads: [makeRead()] }))
    })
    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()
  })

  it('expands reader details with time, name, role and scope', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      routeByPath({
        '/api/posts': { posts: [makePost()] },
        '/api/board-reads': {
          reads: [
            makeRead(),
            makeRead({
              id: 'r2',
              profile: null,
              agent: 'fallback-agent',
              role: 'lead',
              project: 'other',
              issue: '7',
            }),
          ],
        },
      }),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/留言正文/)
    await user.click(await screen.findByRole('button', { name: '谁看过 · 阅读 2 次' }))
    expect(screen.getByText('评审员（reviewer）')).toBeInTheDocument()
    expect(within(screen.getByRole('list', { name: '阅读明细' })).getByText('demo#42')).toBeInTheDocument()
    expect(screen.getByText('fallback-agent（lead）')).toBeInTheDocument()
    expect(screen.getByText('other#7')).toBeInTheDocument()
    // Malicious-looking fields stay literal text.
    expect(document.querySelector('img')).toBeNull()
  })

  it('shows an explicit empty detail for a post with zero reads', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      routeByPath({
        '/api/posts': { posts: [makePost()] },
        '/api/board-reads': { reads: [] },
      }),
    )
    render(<OpsPosts {...props()} />)

    const toggle = await screen.findByRole('button', { name: '谁看过 · 阅读 0 次' })
    expect(toggle).toBeEnabled()
    await user.click(toggle)
    expect(screen.getByText('暂无阅读记录')).toBeInTheDocument()
  })

  it('paginates board reads along the before cursor before counting', async () => {
    let resolveSecond!: (res: Response) => void
    const readCalls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn((path: string) => {
        if (!path.startsWith('/api/board-reads')) {
          return Promise.resolve(jsonResponse({ posts: [makePost()] } satisfies PostsResponse))
        }
        readCalls.push(path)
        if (readCalls.length === 1) {
          return Promise.resolve(
            jsonResponse({
              reads: Array.from({ length: 100 }, (_, i) =>
                makeRead({ id: 'r' + String(i).padStart(3, '0'), post_ids: ['p1'] }),
              ),
            }),
          )
        }
        return new Promise<Response>((resolve) => {
          resolveSecond = resolve
        })
      }),
    )
    render(<OpsPosts {...props()} />)

    expect(await screen.findByRole('button', { name: '阅读统计加载中…' })).toBeDisabled()
    await waitFor(() => expect(readCalls).toHaveLength(2))
    expect(readCalls).toEqual([
      '/api/board-reads?limit=100',
      '/api/board-reads?limit=100&before=r099',
    ])
    expect(screen.getByRole('button', { name: '阅读统计加载中…' })).toBeDisabled()

    await act(async () => {
      resolveSecond(jsonResponse({ reads: [makeRead({ id: 'tail', post_ids: ['p1'] })] }))
    })
    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 101 次' })).toBeEnabled()
  })

  it('degrades only the read statistics when /api/board-reads fails', async () => {
    const user = userEvent.setup()
    let fail = true
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/board-reads')) return fail ? jsonResponse({}, 500) : jsonResponse({ reads: [makeRead()] })
      return jsonResponse({ posts: [makePost()] } satisfies PostsResponse)
    })
    vi.stubGlobal(
      'fetch',
      fetchMock,
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/留言正文/)
    expect(await screen.findByRole('alert')).toHaveTextContent('阅读记录加载失败')
    expect(screen.getByRole('alert').textContent).not.toContain('disk on fire')
    // Posts, search and export remain usable; failed cards do not claim zero.
    expect(screen.getByRole('searchbox', { name: '留言关键词' })).toBeInTheDocument()
    expect(screen.getByText(/留言正文/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '导出阅读记录' })).toBeInTheDocument()
    const failed = screen.getByRole('button', { name: '阅读记录加载失败' })
    expect(failed).toBeDisabled()
    expect(screen.queryByText('暂无阅读记录')).toBeNull()
    await user.click(failed)
    expect(screen.queryByText('暂无阅读记录')).toBeNull()
    fail = false
    await user.click(screen.getByRole('button', { name: '重试阅读记录' }))
    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()
    expect(screen.queryByRole('alert')).toBeNull()
    expect(fetchMock.mock.calls.filter(([path]) => path === '/api/posts')).toHaveLength(1)
  })

  it('retries a successful response with a missing read list without losing posts', async () => {
    const user = userEvent.setup()
    let readsResponse: { reads?: BoardReadView[] } = {}
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/board-reads')) return jsonResponse(readsResponse)
      return jsonResponse({ posts: [makePost()] })
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsPosts {...props()} />)

    expect(await screen.findByRole('alert')).toHaveTextContent('阅读记录响应格式无效')
    expect(screen.getByText(/留言正文/)).toBeVisible()
    expect(screen.getByRole('button', { name: '阅读记录加载失败' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: '谁看过 · 阅读 0 次' })).toBeNull()

    readsResponse = { reads: [] }
    await user.click(screen.getByRole('button', { name: '重试阅读记录' }))
    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 0 次' })).toBeEnabled()
    expect(screen.queryByRole('alert')).toBeNull()
    expect(fetchMock.mock.calls.filter(([path]) => path === '/api/posts')).toHaveLength(1)
  })

  it('keeps confirmed read details when a later page returns a non-array read list', async () => {
    const user = userEvent.setup()
    let refresh = false
    const fetchMock = vi.fn(async (path: string) => {
      if (!path.startsWith('/api/board-reads')) {
        return jsonResponse({ posts: [makePost(), makePost({ id: 'p2', text: '另一条留言' })] })
      }
      if (!refresh) return jsonResponse({ reads: [makeRead()] })
      if (path.includes('before=')) return jsonResponse({ reads: {} })
      return jsonResponse({
        reads: Array.from({ length: 100 }, (_, i) => makeRead({ id: `new-${i}`, post_ids: ['p2'] })),
      })
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsPosts {...props()} />)

    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()
    refresh = true
    await user.click(screen.getByRole('button', { name: '刷新' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('阅读记录响应格式无效')
    expect(fetchMock).toHaveBeenCalledWith('/api/board-reads?limit=100&before=new-99', expect.anything())
    expect(screen.getByText('另一条留言')).toBeVisible()
    expect(screen.getByRole('button', { name: '阅读记录加载失败' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '谁看过 · 已知阅读 1 次' }))
    expect(within(screen.getByRole('list', { name: '阅读明细' })).getByText('评审员（reviewer）')).toBeVisible()
  })

  it('recovers read statistics on the next search after a read failure', async () => {
    const user = userEvent.setup()
    let failReads = true
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/board-reads')) {
          return failReads
            ? jsonResponse({}, 503)
            : jsonResponse({ reads: [makeRead({ id: 'r3', post_ids: ['p1'] })] })
        }
        return jsonResponse({ posts: [makePost()] } satisfies PostsResponse)
      }),
    )
    render(<OpsPosts {...props()} />)

    expect(await screen.findByRole('alert')).toHaveTextContent('阅读记录加载失败')
    expect(screen.getByRole('button', { name: '阅读记录加载失败' })).toBeDisabled()

    failReads = false
    await user.type(screen.getByRole('searchbox', { name: '留言关键词' }), '恢复')
    await user.click(screen.getByRole('button', { name: '检索' }))
    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('surfaces a malformed read record as a read failure, not a quiet zero', async () => {
    vi.stubGlobal(
      'fetch',
      routeByPath({
        '/api/posts': { posts: [makePost()] },
        '/api/board-reads': { reads: [{ ...makeRead(), id: '' }] },
      }),
    )
    render(<OpsPosts {...props()} />)

    expect(await screen.findByRole('alert')).toHaveTextContent('阅读记录响应格式无效')
    expect(screen.getByRole('button', { name: '阅读记录加载失败' })).toBeDisabled()
  })

  it('ignores stale posts and reads responses from earlier searches', async () => {
    const user = userEvent.setup()
    const pendingPosts: Array<(res: Response) => void> = []
    const pendingReads: Array<(res: Response) => void> = []
    vi.stubGlobal(
      'fetch',
      vi.fn((path: string) => {
        return new Promise<Response>((resolve) => {
          if (path.startsWith('/api/posts')) pendingPosts.push(resolve)
          else pendingReads.push(resolve)
        })
      }),
    )
    render(<OpsPosts {...props()} />)

    await waitFor(() => expect(pendingPosts).toHaveLength(1))
    await user.type(screen.getByRole('searchbox', { name: '留言关键词' }), 'new')
    await user.click(screen.getByRole('button', { name: '检索' }))
    await waitFor(() => expect(pendingPosts).toHaveLength(2))

    await act(async () => {
      pendingPosts[1](jsonResponse({ posts: [makePost({ id: 'pNew', text: '新查询正文' })] }))
    })
    expect(await screen.findByText('新查询正文')).toBeInTheDocument()
    await waitFor(() => expect(pendingReads).toHaveLength(1))

    // A late old-posts response must not overwrite the newer list or start reads.
    await act(async () => {
      pendingPosts[0](jsonResponse({ posts: [makePost({ id: 'pOld', text: '旧查询正文' })] }))
    })
    expect(screen.queryByText('旧查询正文')).toBeNull()
    expect(pendingReads).toHaveLength(1)

    // Start a second search whose reads resolve first, then let stale reads
    // from the first search settle with a larger count: the newer count wins.
    await user.clear(screen.getByRole('searchbox', { name: '留言关键词' }))
    await user.type(screen.getByRole('searchbox', { name: '留言关键词' }), 'final')
    await user.click(screen.getByRole('button', { name: '检索' }))
    await waitFor(() => expect(pendingPosts).toHaveLength(3))
    await act(async () => {
      pendingPosts[2](jsonResponse({ posts: [makePost({ id: 'pNew', text: '最终查询正文' })] }))
    })
    expect(await screen.findByText('最终查询正文')).toBeInTheDocument()
    await waitFor(() => expect(pendingReads).toHaveLength(2))

    await act(async () => {
      pendingReads[1](jsonResponse({ reads: [makeRead({ id: 'rFinal', post_ids: ['pNew'] })] }))
    })
    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()

    await act(async () => {
      pendingReads[0](
        jsonResponse({
          reads: [
            makeRead({ id: 'rOldA', post_ids: ['pNew'] }),
            makeRead({ id: 'rOldB', post_ids: ['pNew'] }),
          ],
        }),
      )
    })
    expect(screen.getByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()
    expect(screen.queryByRole('button', { name: '谁看过 · 阅读 2 次' })).toBeNull()
  })

  it('ignores a late read failure from an earlier search', async () => {
    const user = userEvent.setup()
    let rejectOldReads!: (err: Error) => void
    let readsCalls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn((path: string) => {
        if (!path.startsWith('/api/board-reads')) {
          return Promise.resolve(jsonResponse({ posts: [makePost()] } satisfies PostsResponse))
        }
        readsCalls++
        if (readsCalls === 1) {
          return new Promise<Response>((_, reject) => {
            rejectOldReads = reject
          })
        }
        return Promise.resolve(jsonResponse({ reads: [makeRead({ id: 'rNew' })] }))
      }),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/留言正文/)
    expect(await screen.findByRole('button', { name: '阅读统计加载中…' })).toBeDisabled()

    await user.type(screen.getByRole('searchbox', { name: '留言关键词' }), 'next')
    await user.click(screen.getByRole('button', { name: '检索' }))
    expect(await screen.findByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()

    await act(async () => {
      rejectOldReads(new TypeError('Failed to fetch'))
    })
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.getByRole('button', { name: '谁看过 · 阅读 1 次' })).toBeEnabled()
  })

  it('keeps export failures local and retries the NDJSON download independently of reading', async () => {
    const user = userEvent.setup()
    let response = jsonResponse({ error: 'private archive details' }, 503)
    const createObjectURL = vi.fn(() => 'blob:board-reads')
    const revokeObjectURL = vi.fn()
    vi.stubGlobal('URL', Object.assign(class extends URL {}, { createObjectURL, revokeObjectURL }))
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
    const fetchMock = vi.fn(async (path: string) => {
      if (path === '/api/posts') return jsonResponse({ posts: [makePost()] })
      if (path === '/api/board-reads/export') return response
      return jsonResponse({ reads: [makeRead()] })
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsPosts {...props()} />)

    try {
      await user.click(await screen.findByRole('button', { name: /导出.*阅读记录/ }))
      expect(await screen.findByRole('alert')).toHaveTextContent('阅读记录导出失败')
      expect(screen.getByRole('alert')).not.toHaveTextContent('private archive details')
      expect(screen.getByText(/留言正文/)).toBeVisible()
      expect(screen.getByRole('button', { name: /阅读 1 次/ })).toBeEnabled()
      expect(click).not.toHaveBeenCalled()
      response = new Response('expired sign-in page', { headers: { 'Content-Type': 'text/html' } })
      await user.click(screen.getByRole('button', { name: /导出.*阅读记录/ }))
      expect(await screen.findByRole('alert')).toHaveTextContent('无法下载的数据格式')
      expect(click).not.toHaveBeenCalled()
      response = new Response('{"id":"r1"}\n', { headers: { 'Content-Type': 'application/x-ndjson' } })
      await user.click(screen.getByRole('button', { name: /导出.*阅读记录/ }))
      await waitFor(() => expect(click.mock.instances[0]).toHaveProperty('download', 'clickvibe-board-reads.ndjson'))
      expect(screen.queryByRole('alert')).toBeNull()
      expect(fetchMock.mock.calls.map(([path]) => path).filter((path) => path === '/api/posts')).toHaveLength(1)
    } finally {
      click.mockRestore()
    }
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
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        return ok
          ? jsonResponse({ posts: [makePost({ text: '恢复后的留言' })] } satisfies PostsResponse)
          : jsonResponse({}, 503)
      }),
    )
    render(<OpsPosts {...props()} />)
    expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')

    ok = true
    await user.click(screen.getByRole('button', { name: '刷新' }))
    expect(await screen.findByText('恢复后的留言')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).toBeNull()
  })


  // --- #652: safe Markdown rendering of post bodies and quotes ---

  it('renders common Markdown: headings, emphasis, lists, code, quotes and safe links', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({
              text: [
                '# 部署说明',
                '',
                '**加粗** 和 *斜体* 与 `inline code`',
                '',
                '- 项目一',
                '- 项目二',
                '',
                '1. 第一步',
                '2. 第二步',
                '',
                '> 引用一句话',
                '',
                '```js',
                'const x = 1',
                '```',
                '',
                '详见 [文档](https://example.com/docs)。',
              ].join('\n'),
            }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    const heading = await screen.findByRole('heading', { name: '部署说明' })
    const md = heading.closest('.ops-post-markdown')
    expect(md).not.toBeNull()
    const body = md!
    expect(body.querySelector('strong')).toHaveTextContent('加粗')
    expect(body.querySelector('em')).toHaveTextContent('斜体')
    expect(body.querySelector('p code')).toHaveTextContent('inline code')
    expect(body.querySelector('pre code')).toHaveTextContent('const x = 1')
    expect(body.querySelector('pre code')).toHaveClass('language-js')

    const ul = body.querySelector('ul')
    expect(ul).toHaveClass('list-disc')
    expect(ul!.querySelectorAll(':scope > li')).toHaveLength(2)
    const ol = body.querySelector('ol')
    expect(ol).toHaveClass('list-decimal')
    expect(ol!.querySelectorAll(':scope > li')).toHaveLength(2)

    const quote = body.querySelector('blockquote')
    expect(quote).toHaveTextContent('引用一句话')
    expect(quote).toHaveClass('border-l-2')

    const link = screen.getByRole('link', { name: '文档' })
    expect(link).toHaveAttribute('href', 'https://example.com/docs')
    expect(link).toHaveAttribute('rel', 'noopener noreferrer')
  })

  it('distinguishes the number of consecutive blank lines in historical plain text (post and quote)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({ id: 'p1', text: '甲\n\n乙' }),
            makePost({ id: 'p2', text: '甲\n\n\n\n乙', quotes: ['引甲\n\n\n\n引乙'] }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findAllByText('甲')
    const bodies = document.querySelectorAll('.ops-post-markdown')
    // 2 post bodies + 1 quote body, each rendered through OpsPostMarkdown.
    expect(bodies).toHaveLength(3)
    // The one-blank-line gap keeps exactly one line break beyond the block
    // boundary; the three-blank-line gap keeps three. They must not collapse
    // to the same output.
    expect(bodies[0].textContent).toBe('甲\n乙')
    expect(bodies[1].textContent).toBe('甲\n\n\n乙')
    // The quote keeps its own gap count too.
    expect(bodies[2].textContent).toBe('引甲\n\n\n引乙')
  })

  it('keeps source blank lines around and between escaped raw HTML blocks (post and quote)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            // raw HTML before a paragraph, one blank line
            makePost({ id: 'p1', text: '<div>日志</div>\n\n结果' }),
            // same shape with three blank lines, plus the same pair in quotes
            makePost({
              id: 'p2',
              text: '<div>日志</div>\n\n\n\n结果',
              quotes: [
                '<div>引日志</div>\n\n引用结果',
                '<div>引日志</div>\n\n\n\n引用结果',
              ],
            }),
            // raw HTML after a paragraph
            makePost({ id: 'p3', text: '结果\n\n<div>日志</div>' }),
            // two adjacent raw HTML blocks separated by blank lines
            makePost({ id: 'p4', text: '<div>甲</div>\n\n\n\n<div>乙</div>' }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findAllByText('结果')
    const bodies = document.querySelectorAll('.ops-post-markdown')
    // 4 post bodies + 2 quote bodies.
    expect(bodies).toHaveLength(6)
    // One blank line must stay distinct from three blank lines; raw text
    // provides no break of its own, so the full source newline count is
    // kept (2 for one blank line, 4 for three), unlike element pairs which
    // keep gap minus one.
    expect(bodies[0].textContent).toBe('<div>日志</div>\n\n结果')
    expect(bodies[1].textContent).toBe('<div>日志</div>\n\n\n\n结果')
    expect(bodies[2].textContent).toBe('<div>引日志</div>\n\n引用结果')
    expect(bodies[3].textContent).toBe('<div>引日志</div>\n\n\n\n引用结果')
    expect(bodies[4].textContent).toBe('结果\n\n<div>日志</div>')
    // Four source LFs between two raw blocks are kept exactly; both sides
    // render as plain text, so none of them may be absorbed as a "block
    // boundary" newline.
    expect(bodies[5].textContent).toBe('<div>甲</div>\n\n\n\n<div>乙</div>')
    // Raw HTML stays escaped literal text, never a live element.
    for (const body of bodies) {
      expect(body.querySelector('div')).toBeNull()
      expect(body.querySelector('span')).toBeNull()
    }
  })

  it('keeps one and two source LFs between adjacent escaped raw blocks (post and quote)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({
              id: 'p1',
              text: '<script>1</script>\n<script>2</script>',
              quotes: ['<script>引1</script>\n<script>引2</script>'],
            }),
            makePost({
              id: 'p2',
              text: '<div>甲</div>\n\n<div>乙</div>',
              quotes: ['<div>引甲</div>\n\n<div>引乙</div>'],
            }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findAllByText(/乙/)
    const bodies = document.querySelectorAll('.ops-post-markdown')
    expect(bodies).toHaveLength(4)
    // Both raw blocks render as plain text, so the source newline count is
    // preserved exactly (one LF and two LFs), instead of being collapsed to
    // a single break or dropped entirely.
    expect(bodies[0].textContent).toBe('<script>1</script>\n<script>2</script>')
    expect(bodies[1].textContent).toBe('<script>引1</script>\n<script>引2</script>')
    expect(bodies[2].textContent).toBe('<div>甲</div>\n\n<div>乙</div>')
    expect(bodies[3].textContent).toBe('<div>引甲</div>\n\n<div>引乙</div>')
    // Escaped raw HTML never executes and never becomes a real element.
    for (const body of bodies) {
      expect(body.querySelector('script')).toBeNull()
      expect(body.querySelector('div')).toBeNull()
    }
  })

  it('keeps real whitespace and newlines around inline raw HTML (post and quote)', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({
              id: 'p1',
              text: '前文 <span> </span> 后文\n\n另一段',
              quotes: ['引用 <span> </span> 后文'],
            }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/前文/)
    const bodies = document.querySelectorAll('.ops-post-markdown')
    expect(bodies).toHaveLength(2)
    // The space and soft newline inside/around inline raw tags are real
    // source text (with positions), so they must not be stripped as if they
    // were synthetic block separators.
    expect(bodies[0].textContent).toBe('前文 <span> </span> 后文\n另一段')
    expect(bodies[1].textContent).toBe('引用 <span> </span> 后文')
    expect(bodies[0].querySelector('span')).toBeNull()
    expect(bodies[1].querySelector('span')).toBeNull()
  })

  it('keeps unused link definitions verbatim from the source (post and quote)', async () => {
    const statusLine = '[日志]:   <完成>'
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({ id: 'p1', text: statusLine }),
            makePost({ id: 'p2', text: `段落一\n\n${statusLine}`, quotes: [statusLine] }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/段落一/)
    const bodies = document.querySelectorAll('.ops-post-markdown')
    expect(bodies).toHaveLength(3)
    // Angle brackets and inner spacing survive exactly as written, not
    // rebuilt into the collapsed "[日志]: 完成" from parsed fields.
    const paragraphs = Array.from(bodies).map((body) =>
      Array.from(body.querySelectorAll('p')),
    )
    expect(paragraphs[0].map((p) => p.textContent)).toEqual([statusLine])
    expect(paragraphs[1].map((p) => p.textContent)).toEqual(['段落一', statusLine])
    expect(bodies[2].textContent).toBe(statusLine)
  })

  it('keeps the original newlines and blank lines of historical plain-text posts', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [makePost({ text: '第一行\n第二行\n\n第三行：结论' })],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/第一行/)
    const md = document.querySelector('.ops-post-markdown')
    expect(md).not.toBeNull()
    const body = md!
    // whitespace-pre-wrap keeps the soft line break visible; the blank line
    // becomes a second paragraph without losing either line.
    expect(body).toHaveClass('whitespace-pre-wrap')
    const paragraphs = body.querySelectorAll('p')
    expect(paragraphs).toHaveLength(2)
    expect(paragraphs[0].textContent).toBe('第一行\n第二行')
    expect(paragraphs[1].textContent).toBe('第三行：结论')
  })

  it('renders unused link definitions as readable literal text', async () => {
    const statusLine = '[日志]: 完成'
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({ id: 'p1', text: statusLine }),
            makePost({ id: 'p2', text: `段落一\n\n${statusLine}` }),
            makePost({ id: 'p3', text: `> ${statusLine}` }),
            makePost({ id: 'p4', text: `- 已完成\n- ${statusLine}`, quotes: [statusLine] }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/段落一/)
    // Every post and quote keeps the definition line readable instead of
    // letting react-markdown swallow it as an unused link definition.
    // 4 post bodies plus one quote body, all rendered through OpsPostMarkdown.
    const bodies = document.querySelectorAll('.ops-post-markdown')
    expect(bodies).toHaveLength(5)
    for (const body of bodies) {
      expect(body.textContent).toContain(statusLine)
    }
    expect(bodies[0].querySelector('p')).toHaveTextContent(statusLine)
    expect(bodies[1].querySelectorAll('p')).toHaveLength(2)
    expect(bodies[2].querySelector('blockquote p')).toHaveTextContent(statusLine)
    const items = bodies[3].querySelectorAll('li')
    expect(items).toHaveLength(2)
    expect(items[1]).toHaveTextContent(statusLine)
    expect(screen.getByRole('list', { name: '引用内容' })).toHaveTextContent(statusLine)
  })

  it('keeps the start number of an ordered list', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({ posts: [makePost({ text: '3. 测试\n4. 四' })] } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    const ol = await screen.findByText('测试').then((el) => el.closest('ol'))
    expect(ol).not.toBeNull()
    expect(ol!).toHaveAttribute('start', '3')
    expect(ol!.querySelectorAll(':scope > li')).toHaveLength(2)
  })

  it('keeps only real line breaks: no duplicate break after <br> or around lists, blank lines in code survive', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({
              id: 'p1',
              text: '第一行  \n第二行\n\n- 甲\n- 乙\n\n```text\n代码行\n\n\n结束\n```\n\na *x* *y* b',
            }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/第一行/)
    const body = document.querySelector('.ops-post-markdown')!
    // After a hard break (<br>) the synthetic newline is stripped so
    // whitespace-pre-wrap does not double the line break.
    const hardBreakP = Array.from(body.querySelectorAll('p')).find((p) =>
      p.querySelector('br'),
    )
    expect(hardBreakP).not.toBeNull()
    expect(hardBreakP!.textContent).toBe('第一行第二行')
    // List items carry no synthetic leading/trailing newlines.
    const items = body.querySelectorAll('li')
    expect(items).toHaveLength(2)
    expect(items[0].textContent).toBe('甲')
    expect(items[1].textContent).toBe('乙')
    // Blank lines inside a fenced code block survive intact.
    const code = body.querySelector('pre code')!
    expect(code.textContent).toBe('代码行\n\n\n结束\n')
    // Spaces separating inline elements are preserved.
    const inlineP = Array.from(body.querySelectorAll('p')).find((p) =>
      p.querySelector('em'),
    )
    expect(inlineP).not.toBeNull()
    expect(inlineP!.textContent).toBe('a x y b')
  })

  it('renders quotes separately from the body without losing their content', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({
              text: '回复如下：**同意**',
              quotes: ['原帖：请确认部署窗口', '补充：`v2` 已推送'],
            }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    expect(await screen.findByText('同意')).toBeInTheDocument()
    const quoteList = screen.getByRole('list', { name: '引用内容' })
    expect(quoteList).toHaveClass('border-l-2')
    expect(quoteList.className).toContain('text-xs')
    const items = within(quoteList).getAllByRole('listitem')
    expect(items).toHaveLength(2)
    expect(items[0]).toHaveTextContent('原帖：请确认部署窗口')
    expect(items[1].querySelector('code')).toHaveTextContent('v2')

    // The body wrapper is separate from the quote list.
    const body = document.querySelector('.ops-post-markdown')!
    expect(body).toHaveTextContent('回复如下：同意')
    expect(body.contains(quoteList)).toBe(false)
  })

  it('escapes raw HTML and refuses dangerous link protocols', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          posts: [
            makePost({
              text:
                '正文 <script>window.__xss=1</script> <img src=x onerror=window.__xss=1>\n\n' +
                '<div onclick="window.__xss=1">块内容</div>\n\n' +
                '[脚本](javascript:alert(1)) [数据](data:text/html,%3Cb%3Ex%3C/b%3E) ' +
                '[文件](file:///etc/passwd)\n\n' +
                '![外链图](https://example.com/pixel.png) ' +
                '[安全](https://example.com/a) [邮件](mailto:ops@example.com)',
              quotes: ['引用 <img src=x onerror=window.__xss=1> [坏](javascript:alert(2))'],
            }),
          ],
        } satisfies PostsResponse),
      ),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/正文/)
    expect(window).not.toHaveProperty('__xss')
    const bodyCards = document.querySelectorAll('.ops-post-markdown')
    expect(bodyCards.length).toBe(2)
    for (const md of bodyCards) {
      expect(md.querySelector('script')).toBeNull()
      expect(md.querySelector('img')).toBeNull()
      const anchors = Array.from(md.querySelectorAll('a'))
      for (const a of anchors) {
        expect(a.getAttribute('href')).toMatch(/^(https?:\/\/|mailto:)/)
      }
    }
    const body = bodyCards[0]
    // Raw HTML stays readable as escaped text instead of executing or
    // disappearing, and dangerous links keep their label as plain text.
    expect(body.textContent).toContain('<script>window.__xss=1</script>')
    expect(body.textContent).toContain('<img src=x onerror=window.__xss=1>')
    expect(body.textContent).toContain('块内容')
    expect(body.textContent).toContain('脚本')
    expect(body.textContent).toContain('数据')
    expect(body.textContent).toContain('文件')
    expect(body.textContent).toContain('外链图')
    expect(body.querySelectorAll('a')).toHaveLength(2)
    expect(screen.getByRole('link', { name: '安全' })).toHaveAttribute(
      'href',
      'https://example.com/a',
    )
    expect(screen.getByRole('link', { name: '邮件' })).toHaveAttribute(
      'href',
      'mailto:ops@example.com',
    )
    expect(screen.queryByRole('link', { name: '脚本' })).toBeNull()
    expect(screen.queryByRole('link', { name: '坏' })).toBeNull()
    // The quoted raw HTML/link is also inert and visible.
    expect(bodyCards[1].textContent).toContain('<img src=x onerror=window.__xss=1>')
    expect(bodyCards[1].textContent).toContain('坏')
    expect(bodyCards[1].querySelectorAll('a')).toHaveLength(0)
  })

  it('degrades malformed Markdown to readable text without crashing', async () => {
    vi.stubGlobal(
      'fetch',
      routeByPath({
        '/api/posts': {
          posts: [
            makePost({
              id: 'p1',
              text: '开头正常\n```js\nconst unclosed = true\n**未闭合加粗',
            }),
            makePost({
              id: 'p2',
              text: '独立的 **未闭合强调 和 [未闭合链接',
            }),
          ],
        } satisfies PostsResponse,
        '/api/board-reads': { reads: [] },
      }),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText(/开头正常/)
    await screen.findByText(/独立的/)
    const cards = document.querySelectorAll('.ops-post-markdown')
    expect(cards).toHaveLength(2)
    expect(cards[0].textContent).toContain('开头正常')
    expect(cards[0].textContent).toContain('const unclosed = true')
    expect(cards[0].textContent).toContain('**未闭合加粗')
    expect(cards[1].textContent).toContain('**未闭合强调')
    expect(cards[1].textContent).toContain('[未闭合链接')
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('displays each post ID clearly in the card header without affecting poster body or metadata', async () => {
    const longId = 'a1b2c3d4'.repeat(8)
    vi.stubGlobal(
      'fetch',
      routeByPath({
        '/api/posts': {
          posts: [
            makePost({ id: longId, text: '第一条正文' }),
            makePost({ id: 'short-id-2', text: '第二条正文', author_display: '另一位' }),
          ],
        } satisfies PostsResponse,
        '/api/board-reads': { reads: [] },
      }),
    )
    render(<OpsPosts {...props()} />)

    const firstId = await screen.findByText(longId)
    expect(firstId.tagName).toBe('CODE')
    expect(firstId.className).toContain('break-all')
    expect(firstId.className).toContain('select-all')
    expect(screen.getByText('short-id-2').tagName).toBe('CODE')
    expect(screen.getByTestId(`poster-body-${longId}`).textContent).not.toContain(longId)
    expect(screen.getByText('运维助手')).toBeVisible()
    expect(screen.getByText('另一位')).toBeVisible()
  })

  it('displays pinned badge, quote count, toggles pin via POST /api/posts/pin, and filters pinned only', async () => {
    const user = userEvent.setup()
    const calls: Array<{ path: string; method?: string; body?: string }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        calls.push({ path, method: init?.method, body: typeof init?.body === 'string' ? init.body : undefined })
        if (path === '/api/posts/pin') {
          const parsed = JSON.parse(String(init?.body)) as { id: string; pinned: boolean }
          return jsonResponse({
            post: makePost({
              id: parsed.id,
              text: parsed.id === 'p-old' ? '早期踩坑贴' : '最新留言',
              time: parsed.id === 'p-old' ? '2025-01-01T00:00:00Z' : '2025-02-01T00:00:00Z',
              pinned: parsed.pinned,
              pinned_at: parsed.pinned ? '2025-03-01T00:00:00Z' : undefined,
              quote_count: parsed.id === 'p-old' ? 3 : 0,
            }),
          })
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        return jsonResponse({
          posts: [
            makePost({ id: 'p-new', text: '最新留言', time: '2025-02-01T00:00:00Z' }),
            makePost({ id: 'p-old', text: '早期踩坑贴', time: '2025-01-01T00:00:00Z', quote_count: 3 }),
          ],
        } satisfies PostsResponse)
      }),
    )
    render(<OpsPosts {...props()} />)

    await screen.findByText('早期踩坑贴')
    expect(screen.getByText('被引用 3 次')).toBeInTheDocument()

    // Filter to pinned only before pinning shows explicit empty state.
    const filterBtn = screen.getByRole('button', { name: '仅精选' })
    await user.click(filterBtn)
    expect(screen.getByText('没有匹配的留言。')).toBeInTheDocument()
    await user.click(filterBtn)

    // Pin the older post and verify it sends POST /api/posts/pin and moves to the top.
    const oldCard = screen.getByText('早期踩坑贴').closest('li')!
    await user.click(within(oldCard).getByRole('button', { name: '精选置顶' }))

    await waitFor(() => {
      expect(calls.some((c) => c.path === '/api/posts/pin' && c.method === 'POST')).toBe(true)
    })
    expect(calls.find((c) => c.path === '/api/posts/pin')?.body).toBe(
      JSON.stringify({ id: 'p-old', pinned: true }),
    )
    expect(await screen.findByText('精选')).toBeInTheDocument()
    const items = screen.getAllByRole('article')
    expect(items[0]).toHaveTextContent('早期踩坑贴')

    // Filtering by 仅精选 keeps only the pinned card.
    await user.click(filterBtn)
    expect(screen.getAllByRole('article')).toHaveLength(1)
    expect(screen.getByText('早期踩坑贴')).toBeInTheDocument()

    // Unpinning clears the badge and empties the pinned-only view.
    await user.click(screen.getByRole('button', { name: '取消精选' }))
    await waitFor(() => expect(screen.queryByText('精选')).toBeNull())
    expect(screen.getByText('没有匹配的留言。')).toBeInTheDocument()
  })

  it('surfaces a redacted error without flipping pin state when POST /api/posts/pin fails', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts/pin') return jsonResponse({ error: 'secret disk path' }, 500)
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        return jsonResponse({
          posts: [makePost({ id: 'p1', text: '保持未精选', pinned: false })],
        } satisfies PostsResponse)
      }),
    )
    render(<OpsPosts {...props()} />)

    const pinBtn = await screen.findByRole('button', { name: '精选置顶' })
    await user.click(pinBtn)

    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('精选状态更新失败')
    expect(alert.textContent).not.toContain('secret disk path')
    expect(screen.getByRole('button', { name: '精选置顶' })).toHaveAttribute('aria-pressed', 'false')
    expect(screen.queryByText('精选')).toBeNull()
  })
})
