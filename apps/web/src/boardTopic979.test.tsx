import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsPosts from './components/ops/OpsPosts'
import type { OpsViewProps } from './components/ops/contracts'
import type { PostView, PostsResponse } from './api/types'
import { jsonResponse, routeByPath } from './test/helpers'

// #979: admin human board topics in the Web Console. Covers the project +
// body + bounded TTL form, direct-Post success contract, refresh behavior,
// failure messages, human card identity/expiry/early cancel, and the open
// page crossing a timed pin's expiry.

function makeAgentPost(patch: Partial<PostView> = {}): PostView {
  return {
    id: 'a1',
    agent: 'agent-1',
    role: 'worker',
    op: 'posted',
    text: '已有留言',
    time: '2025-01-01T00:00:00Z',
    project: 'demo',
    issue: '42',
    author_display: 'Agent 作者',
    ...patch,
  }
}

function makeHumanPost(patch: Partial<PostView> = {}): PostView {
  return {
    id: 'h1',
    agent: 'admin',
    role: 'human',
    op: 'posted',
    text: '人类话题正文',
    time: new Date().toISOString(),
    project: 'demo',
    issue: '',
    author_display: '管理员',
    pinned: false,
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

function futureIso(ms = 3600_000): string {
  return new Date(Date.now() + ms).toISOString()
}

async function flushPromises() {
  await act(async () => {
    for (let i = 0; i < 16; i++) await Promise.resolve()
  })
}

function deferredResponse() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((res) => {
    resolve = res
  })
  return { promise, resolve }
}

afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('#979 human board topic form', () => {
  it('publishes to the selected hosted project with default 24h and refreshes the list', async () => {
    const user = userEvent.setup()
    const created = makeHumanPost({
      id: 'h-new',
      project: 'beta',
      text: '聊聊部署体验',
      time: '2026-01-01T00:00:00Z',
      pinned: true,
      pinned_at: '2026-01-01T00:00:00Z',
      pin_expires_at: futureIso(),
    })
    let postsCalls = 0
    let topicInit: RequestInit | undefined
    let topicBody = ''
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/posts/topic') {
        topicInit = init
        topicBody = String(init?.body ?? '')
        return jsonResponse(created)
      }
      if (path === '/api/posts') {
        postsCalls++
        return jsonResponse({
          posts: postsCalls === 1 ? [makeAgentPost()] : [created, makeAgentPost()],
        } satisfies PostsResponse)
      }
      if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsPosts {...props({ projects: ['alpha', 'beta'] })} />)

    expect(await screen.findByText('已有留言')).toBeVisible()
    const projectSelect = screen.getByLabelText('话题项目') as HTMLSelectElement
    expect(projectSelect).toHaveValue('')
    expect(within(projectSelect).getAllByRole('option').map((o) => o.textContent)).toEqual([
      '选择托管项目',
      'alpha',
      'beta',
    ])
    expect(screen.getByLabelText('有效期（小时）')).toHaveValue(24)

    await user.selectOptions(projectSelect, 'beta')
    await user.type(screen.getByRole('textbox', { name: '话题正文' }), '聊聊部署体验')
    await user.click(screen.getByRole('button', { name: '发布话题' }))

    await waitFor(() => expect(topicBody).not.toBe(''))
    expect(topicInit?.method).toBe('POST')
    expect(topicInit?.headers).toEqual(expect.objectContaining({ 'Content-Type': 'application/json' }))
    // Success is the direct Post contract; the default TTL is explicit 24h.
    expect(JSON.parse(topicBody)).toEqual({
      project: 'beta',
      text: '聊聊部署体验',
      ttl_hours: 24,
    })
    await waitFor(() => expect(postsCalls).toBe(2))

    const card = (await screen.findByText('聊聊部署体验')).closest('li')!
    expect(within(card).getByText('人类话题')).toBeVisible()
    expect(within(card).getByText('限时置顶')).toBeVisible()
    expect(within(card).getByText(/^到期时间：/)).toBeVisible()
    expect(within(card).getByRole('button', { name: '取消置顶' })).toBeVisible()
    expect(within(card).queryByRole('button', { name: '精选置顶' })).toBeNull()
    // Form reset after success; the list refresh re-read the feed.
    expect(screen.getByRole('textbox', { name: '话题正文' })).toHaveValue('')
    expect(screen.getByLabelText('有效期（小时）')).toHaveValue(24)
    expect(fetchMock.mock.calls.some(([path]) => path === '/api/posts/pin')).toBe(false)
  })

  it('accepts the 48h boundary and refreshes the active keyword query after success', async () => {
    const user = userEvent.setup()
    const queryPath = '/api/posts?q=' + encodeURIComponent('部署')
    const created = makeHumanPost({
      id: 'h-boundary',
      text: '边界话题',
      pinned: true,
      pinned_at: '2026-01-01T00:00:00Z',
      pin_expires_at: futureIso(48 * 3600_000),
    })
    let postsCalls = 0
    let topicBody = ''
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path === '/api/posts/topic') {
          topicBody = String(init?.body ?? '')
          return jsonResponse(created)
        }
        if (path === queryPath) {
          postsCalls++
          return jsonResponse({ posts: postsCalls === 1 ? [] : [created] } satisfies PostsResponse)
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsPosts
        {...props()}
        scope={{ view: 'posts', member: '', keyword: '部署' }}
      />,
    )

    expect(await screen.findByText('没有匹配的留言。')).toBeVisible()
    await user.selectOptions(screen.getByLabelText('话题项目'), 'demo')
    await user.type(screen.getByRole('textbox', { name: '话题正文' }), '边界话题')
    const ttl = screen.getByLabelText('有效期（小时）')
    await user.clear(ttl)
    await user.type(ttl, '48')
    await user.click(screen.getByRole('button', { name: '发布话题' }))

    await waitFor(() => expect(topicBody).not.toBe(''))
    expect(JSON.parse(topicBody)).toEqual({
      project: 'demo',
      text: '边界话题',
      ttl_hours: 48,
    })
    expect(await screen.findByText('边界话题')).toBeVisible()
    expect(postsCalls).toBe(2)
  })

  it('refreshes with the latest submitted keyword after publishing while the new search is still pending', async () => {
    const user = userEvent.setup()
    const oldKeywordPath = '/api/posts?q=' + encodeURIComponent('旧词')
    const newKeywordPath = '/api/posts?q=' + encodeURIComponent('新词')
    const created = makeHumanPost({
      id: 'h-pending-search',
      text: '发布期间提交新搜索',
      pinned: true,
      pinned_at: new Date().toISOString(),
      pin_expires_at: futureIso(),
    })
    const pendingNewSearch = deferredResponse()
    const pendingTopic = deferredResponse()
    let topicCalls = 0
    let newKeywordCalls = 0
    const postPaths: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts/topic') {
          topicCalls++
          return pendingTopic.promise
        }
        if (path.startsWith('/api/posts')) {
          postPaths.push(path)
          if (path === '/api/posts') {
            return jsonResponse({ posts: [makeAgentPost({ text: '初始列表' })] } satisfies PostsResponse)
          }
          if (path === oldKeywordPath) {
            return jsonResponse({ posts: [makeAgentPost({ id: 'old', text: '旧词结果' })] } satisfies PostsResponse)
          }
          if (path === newKeywordPath) {
            newKeywordCalls++
            if (newKeywordCalls === 1) return pendingNewSearch.promise
            return jsonResponse({
              posts: [created, makeAgentPost({ id: 'new', text: '新词结果' })],
            } satisfies PostsResponse)
          }
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsPosts {...props()} />)
    expect(await screen.findByText('初始列表')).toBeVisible()

    const search = screen.getByRole('searchbox', { name: '留言关键词' })
    await user.type(search, '旧词')
    await user.click(screen.getByRole('button', { name: '检索' }))
    expect(await screen.findByText('旧词结果')).toBeVisible()

    await user.selectOptions(screen.getByLabelText('话题项目'), 'demo')
    await user.type(screen.getByRole('textbox', { name: '话题正文' }), '发布期间提交新搜索')
    await user.click(screen.getByRole('button', { name: '发布话题' }))
    await waitFor(() => expect(topicCalls).toBe(1))

    await user.clear(search)
    await user.type(search, '新词')
    await user.click(screen.getByRole('button', { name: '检索' }))
    await waitFor(() => expect(newKeywordCalls).toBe(1))

    await act(async () => {
      pendingTopic.resolve(jsonResponse(created))
      for (let i = 0; i < 16; i++) await Promise.resolve()
    })

    await waitFor(() => expect(newKeywordCalls).toBe(2))
    expect(postPaths[postPaths.length - 1]).toBe(newKeywordPath)
    expect(postPaths.filter((path) => path === oldKeywordPath)).toHaveLength(1)

    // The pre-publish search response is stale now; releasing it must not
    // replace the post-publish refresh.
    await act(async () => {
      pendingNewSearch.resolve(
        jsonResponse({ posts: [makeAgentPost({ id: 'stale-b', text: '过期的首次新词结果' })] } satisfies PostsResponse),
      )
      for (let i = 0; i < 16; i++) await Promise.resolve()
    })
    expect(await screen.findByText('发布期间提交新搜索')).toBeVisible()
    expect(screen.getByText('新词结果')).toBeVisible()
    expect(screen.queryByText('旧词结果')).toBeNull()
    expect(screen.queryByText('过期的首次新词结果')).toBeNull()
    expect(screen.getByRole('searchbox', { name: '留言关键词' })).toHaveValue('新词')
  })

  it('does not overwrite a completed new search with the keyword captured before publishing', async () => {
    const user = userEvent.setup()
    const oldKeywordPath = '/api/posts?q=' + encodeURIComponent('旧词')
    const newKeywordPath = '/api/posts?q=' + encodeURIComponent('新词')
    const created = makeHumanPost({
      id: 'h-completed-search',
      text: '完成搜索后发布的话题',
      pinned: true,
      pinned_at: new Date().toISOString(),
      pin_expires_at: futureIso(),
    })
    const pendingTopic = deferredResponse()
    let topicCalls = 0
    let newKeywordCalls = 0
    const postPaths: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts/topic') {
          topicCalls++
          return pendingTopic.promise
        }
        if (path.startsWith('/api/posts')) {
          postPaths.push(path)
          if (path === '/api/posts') {
            return jsonResponse({ posts: [makeAgentPost({ text: '初始列表' })] } satisfies PostsResponse)
          }
          if (path === oldKeywordPath) {
            return jsonResponse({ posts: [makeAgentPost({ id: 'old', text: '旧词结果' })] } satisfies PostsResponse)
          }
          if (path === newKeywordPath) {
            newKeywordCalls++
            return jsonResponse({
              posts: newKeywordCalls === 1
                ? [makeAgentPost({ id: 'new', text: '新词结果' })]
                : [created, makeAgentPost({ id: 'new', text: '新词结果' })],
            } satisfies PostsResponse)
          }
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsPosts {...props()} />)
    expect(await screen.findByText('初始列表')).toBeVisible()

    const search = screen.getByRole('searchbox', { name: '留言关键词' })
    await user.type(search, '旧词')
    await user.click(screen.getByRole('button', { name: '检索' }))
    expect(await screen.findByText('旧词结果')).toBeVisible()

    await user.selectOptions(screen.getByLabelText('话题项目'), 'demo')
    await user.type(screen.getByRole('textbox', { name: '话题正文' }), '完成搜索后发布的话题')
    await user.click(screen.getByRole('button', { name: '发布话题' }))
    await waitFor(() => expect(topicCalls).toBe(1))

    await user.clear(search)
    await user.type(search, '新词')
    await user.click(screen.getByRole('button', { name: '检索' }))
    expect(await screen.findByText('新词结果')).toBeVisible()
    expect(newKeywordCalls).toBe(1)

    await act(async () => {
      pendingTopic.resolve(jsonResponse(created))
      for (let i = 0; i < 16; i++) await Promise.resolve()
    })

    await waitFor(() => expect(newKeywordCalls).toBe(2))
    expect(postPaths[postPaths.length - 1]).toBe(newKeywordPath)
    expect(postPaths.filter((path) => path === oldKeywordPath)).toHaveLength(1)
    expect(await screen.findByText('完成搜索后发布的话题')).toBeVisible()
    expect(screen.getByText('新词结果')).toBeVisible()
    expect(screen.queryByText('旧词结果')).toBeNull()
    expect(screen.getByRole('searchbox', { name: '留言关键词' })).toHaveValue('新词')
  })

  it('does not refresh after publishing resolves once the board has unmounted', async () => {
    const user = userEvent.setup()
    const created = makeHumanPost({ id: 'h-unmounted', text: '卸载后不再刷新' })
    const pendingTopic = deferredResponse()
    let topicCalls = 0
    const postPaths: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts/topic') {
          topicCalls++
          return pendingTopic.promise
        }
        if (path.startsWith('/api/posts')) {
          postPaths.push(path)
          return jsonResponse({ posts: [makeAgentPost({ text: '初始列表' })] } satisfies PostsResponse)
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const view = render(<OpsPosts {...props()} />)
    expect(await screen.findByText('初始列表')).toBeVisible()

    await user.selectOptions(screen.getByLabelText('话题项目'), 'demo')
    await user.type(screen.getByRole('textbox', { name: '话题正文' }), '卸载后不再刷新')
    await user.click(screen.getByRole('button', { name: '发布话题' }))
    await waitFor(() => expect(topicCalls).toBe(1))

    view.unmount()
    await act(async () => {
      pendingTopic.resolve(jsonResponse(created))
      for (let i = 0; i < 16; i++) await Promise.resolve()
    })
    expect(postPaths).toEqual(['/api/posts'])
  })

  it.each([
    ['missing project', '', '正文', '24', '请选择托管项目'],
    ['empty body', 'demo', '   ', '24', '请填写话题正文'],
    ['oversized body', 'demo', 'a'.repeat(65537), '24', '话题正文过长'],
    ['zero ttl', 'demo', '正文', '0', '有效期必须大于 0 小时'],
    ['negative ttl', 'demo', '正文', '-2', '有效期必须大于 0 小时'],
    ['ttl over 48h', 'demo', '正文', '48.1', '有效期不能超过 48 小时'],
    ['blank ttl', 'demo', '正文', '', '请填写有效期'],
  ])('rejects invalid input: %s without calling the API', async (_name, project, text, ttl, expected) => {
    let topicCalls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts/topic') {
          topicCalls++
          return jsonResponse(makeHumanPost())
        }
        if (path === '/api/posts') return jsonResponse({ posts: [] } satisfies PostsResponse)
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsPosts {...props()} />)
    expect(await screen.findByText('没有匹配的留言。')).toBeVisible()

    fireEvent.change(screen.getByLabelText('话题项目'), { target: { value: project } })
    fireEvent.change(screen.getByRole('textbox', { name: '话题正文' }), { target: { value: text } })
    fireEvent.change(screen.getByLabelText('有效期（小时）'), { target: { value: ttl } })
    fireEvent.click(screen.getByRole('button', { name: '发布话题' }))

    expect(await screen.findByRole('alert')).toHaveTextContent(expected)
    expect(topicCalls).toBe(0)
  })

  it('keeps the draft and list intact with a redacted error when publishing fails', async () => {
    const user = userEvent.setup()
    let postsCalls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts/topic') return jsonResponse({ error: '/secret/internal/path' }, 500)
        if (path === '/api/posts') {
          postsCalls++
          return jsonResponse({ posts: [makeAgentPost()] } satisfies PostsResponse)
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsPosts {...props()} />)
    expect(await screen.findByText('已有留言')).toBeVisible()

    await user.selectOptions(screen.getByLabelText('话题项目'), 'demo')
    await user.type(screen.getByRole('textbox', { name: '话题正文' }), '保留的草稿')
    const ttl = screen.getByLabelText('有效期（小时）')
    await user.clear(ttl)
    await user.type(ttl, '12')
    await user.click(screen.getByRole('button', { name: '发布话题' }))

    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('发布话题失败：服务出现内部错误，请稍后重试')
    expect(alert.textContent).not.toContain('/secret/internal/path')
    expect(screen.getByRole('textbox', { name: '话题正文' })).toHaveValue('保留的草稿')
    expect(screen.getByLabelText('有效期（小时）')).toHaveValue(12)
    expect(screen.getByLabelText('话题项目')).toHaveValue('demo')
    expect(screen.getByRole('button', { name: '发布话题' })).toBeEnabled()
    expect(postsCalls).toBe(1)
    expect(screen.getByText('已有留言')).toBeVisible()
  })

  it('rejects a wrapped {post} response from /api/posts/topic as invalid', async () => {
    const user = userEvent.setup()
    let postsCalls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts/topic') return jsonResponse({ post: makeHumanPost() })
        if (path === '/api/posts') {
          postsCalls++
          return jsonResponse({ posts: [] } satisfies PostsResponse)
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsPosts {...props()} />)
    expect(await screen.findByText('没有匹配的留言。')).toBeVisible()

    await user.selectOptions(screen.getByLabelText('话题项目'), 'demo')
    await user.type(screen.getByRole('textbox', { name: '话题正文' }), '错误封装')
    await user.click(screen.getByRole('button', { name: '发布话题' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('返回的话题数据无效')
    expect(screen.getByRole('textbox', { name: '话题正文' })).toHaveValue('错误封装')
    expect(postsCalls).toBe(1)
  })
})

describe('#979 human topic card and expiry', () => {
  it('shows human identity and active expiry, cancels early, and withholds pin entry from historical human posts', async () => {
    const user = userEvent.setup()
    const active = makeHumanPost({
      id: 'h-active',
      text: '活动人类话题',
      pinned: true,
      pinned_at: new Date().toISOString(),
      pin_expires_at: futureIso(),
    })
    const historical = makeHumanPost({ id: 'h-old', text: '历史人类留言', pinned: false })
    let pinBody = ''
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path === '/api/posts/pin') {
          pinBody = String(init?.body ?? '')
          const parsed = JSON.parse(pinBody) as { id: string; pinned: boolean }
          return jsonResponse({
            post: { ...active, id: parsed.id, pinned: parsed.pinned, pinned_at: undefined, pin_expires_at: undefined },
          })
        }
        if (path === '/api/posts') {
          return jsonResponse({ posts: [active, historical] } satisfies PostsResponse)
        }
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsPosts {...props()} />)

    const activeCard = (await screen.findByText('活动人类话题')).closest('li')!
    expect(within(activeCard).getByText('人类话题')).toBeVisible()
    expect(within(activeCard).getByText('human')).toBeVisible()
    expect(within(activeCard).getByText('限时置顶')).toBeVisible()
    expect(within(activeCard).getByText(/^到期时间：/)).toBeVisible()
    expect(within(activeCard).queryByRole('button', { name: '精选置顶' })).toBeNull()

    const oldCard = screen.getByText('历史人类留言').closest('li')!
    expect(within(oldCard).getByText('人类话题')).toBeVisible()
    expect(within(oldCard).queryByRole('button', { name: /精选置顶|取消置顶|取消精选/ })).toBeNull()
    expect(within(oldCard).queryByText(/^到期时间：/)).toBeNull()

    await user.click(within(activeCard).getByRole('button', { name: '取消置顶' }))
    await waitFor(() => expect(JSON.parse(pinBody)).toEqual({ id: 'h-active', pinned: false }))

    await waitFor(() => {
      const card = screen.getByText('活动人类话题').closest('li')!
      expect(within(card).queryByText('限时置顶')).toBeNull()
      expect(within(card).queryByText(/^到期时间：/)).toBeNull()
      expect(within(card).queryByRole('button', { name: '取消置顶' })).toBeNull()
      expect(within(card).queryByRole('button', { name: '精选置顶' })).toBeNull()
      expect(within(card).getByText('人类话题')).toBeVisible()
    })
  })

  it('drops the active pin display and pinned-only entry after the open page crosses expiry', async () => {
    vi.useFakeTimers()
    const start = new Date('2026-01-01T00:00:00Z')
    vi.setSystemTime(start)
    const expires = new Date(start.getTime() + 60 * 60 * 1000).toISOString()
    const timed = makeHumanPost({
      id: 'h-timed',
      text: '跨过到期时间的话题',
      time: start.toISOString(),
      pinned: true,
      pinned_at: start.toISOString(),
      pin_expires_at: expires,
    })
    const permanent = makeAgentPost({
      id: 'a-pin',
      text: '永久精选',
      time: new Date(start.getTime() - 600_000).toISOString(),
      pinned: true,
      pinned_at: new Date(start.getTime() - 600_000).toISOString(),
    })
    const older = makeAgentPost({
      id: 'a-old',
      text: '普通旧帖',
      time: new Date(start.getTime() - 3_600_000).toISOString(),
    })
    vi.stubGlobal(
      'fetch',
      routeByPath({
        '/api/posts': { posts: [timed, permanent, older] },
        '/api/board-reads': { reads: [] },
      }),
    )
    render(<OpsPosts {...props()} />)
    await flushPromises()

    expect(screen.getByText('跨过到期时间的话题')).toBeVisible()
    const initialOrder = screen.getAllByRole('article').map((a) => a.textContent)
    expect(initialOrder[0]).toContain('跨过到期时间的话题')
    expect(initialOrder[1]).toContain('永久精选')
    const timedCard = screen.getByText('跨过到期时间的话题').closest('li')!
    expect(within(timedCard).getByText('限时置顶')).toBeVisible()
    expect(within(timedCard).getByText(/^到期时间：/)).toBeVisible()
    expect(within(timedCard).getByRole('button', { name: '取消置顶' })).toBeVisible()

    fireEvent.click(screen.getByRole('button', { name: '仅精选' }))
    expect(screen.getByText('跨过到期时间的话题')).toBeVisible()
    expect(screen.getByText('永久精选')).toBeVisible()
    expect(screen.queryByText('普通旧帖')).toBeNull()

    await act(async () => {
      await vi.advanceTimersByTimeAsync(60 * 60 * 1000)
    })
    await flushPromises()

    // The expired topic leaves the pinned-only view and the active pin slot.
    expect(screen.queryByText('跨过到期时间的话题')).toBeNull()
    expect(screen.getByText('永久精选')).toBeVisible()

    fireEvent.click(screen.getByRole('button', { name: '仅精选' }))
    expect(screen.getByText('跨过到期时间的话题')).toBeVisible()
    const historyCard = screen.getByText('跨过到期时间的话题').closest('li')!
    expect(within(historyCard).getByText('人类话题')).toBeVisible()
    expect(within(historyCard).queryByText('限时置顶')).toBeNull()
    expect(within(historyCard).queryByText(/^到期时间：/)).toBeNull()
    expect(within(historyCard).queryByRole('button', { name: /置顶|精选/ })).toBeNull()
    const afterExpiry = screen.getAllByRole('article').map((a) => a.textContent)
    expect(afterExpiry[0]).toContain('永久精选')
    expect(afterExpiry.some((text) => text?.includes('跨过到期时间的话题'))).toBe(true)
  })

  it('retires a timed pin when a delayed response arrives after expiry', async () => {
    vi.useFakeTimers()
    const start = new Date('2026-01-01T00:00:00Z')
    vi.setSystemTime(start)
    const expires = new Date(start.getTime() + 60_000).toISOString()
    const late = makeHumanPost({
      id: 'h-late',
      text: '延迟越过到期的话题',
      time: start.toISOString(),
      pinned: true,
      pinned_at: start.toISOString(),
      pin_expires_at: expires,
    })
    let release!: (response: Response) => void
    const pending = new Promise<Response>((resolve) => {
      release = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts') return pending
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsPosts {...props()} />)
    expect(screen.getByText('留言加载中…')).toBeVisible()

    // The page opened before expiry, but the response only arrives after it.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(120_000)
    })
    await act(async () => {
      release(jsonResponse({ posts: [late] } satisfies PostsResponse))
      for (let i = 0; i < 16; i++) await Promise.resolve()
    })
    await flushPromises()

    const card = screen.getByText('延迟越过到期的话题').closest('li')!
    expect(within(card).getByText('人类话题')).toBeVisible()
    expect(within(card).queryByText('限时置顶')).toBeNull()
    expect(within(card).queryByText(/^到期时间：/)).toBeNull()
    expect(within(card).queryByRole('button', { name: /置顶|精选/ })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: '仅精选' }))
    expect(screen.getByText('没有匹配的留言。')).toBeVisible()
  })

  it('retires a timed pin when the clock crosses expiry before the effect runs', async () => {
    vi.useFakeTimers()
    const start = new Date('2026-01-01T00:00:00Z')
    vi.setSystemTime(start)
    const expiresMs = start.getTime() + 60_000
    const timed = makeHumanPost({
      id: 'h-race',
      text: '边界竞态话题',
      time: start.toISOString(),
      pinned: true,
      pinned_at: start.toISOString(),
      pin_expires_at: new Date(expiresMs).toISOString(),
    })
    let release!: (response: Response) => void
    const pending = new Promise<Response>((resolve) => {
      release = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/posts') return pending
        if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    let clock = expiresMs - 1_000
    vi.spyOn(Date, 'now').mockImplementation(() => clock)
    render(<OpsPosts {...props()} />)

    await act(async () => {
      // The response renders with the page clock just before expiry, then the
      // clock crosses the boundary before the passive effect reads it.
      release(jsonResponse({ posts: [timed] } satisfies PostsResponse))
      for (let i = 0; i < 16; i++) await Promise.resolve()
      clock = expiresMs + 1_000
    })
    await flushPromises()

    const card = screen.getByText('边界竞态话题').closest('li')!
    expect(within(card).getByText('人类话题')).toBeVisible()
    expect(within(card).queryByText('限时置顶')).toBeNull()
    expect(within(card).queryByText(/^到期时间：/)).toBeNull()
    expect(within(card).queryByRole('button', { name: /置顶|精选/ })).toBeNull()
  })
})
