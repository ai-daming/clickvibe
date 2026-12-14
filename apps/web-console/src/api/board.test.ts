import { describe, expect, it, vi } from 'vitest'

import {
  BOARD_OBSERVE_PATH,
  type BoardAgent,
  type BoardEdge,
  type BoardEvent,
  type BoardPost,
  boardAgentPath,
  boardEdgesPath,
  boardEventsPath,
  boardPostEventsPath,
  boardPostPath,
  boardPostsPath,
  boardReadPath,
  createBoardDataSource,
  fetchBoardAgent,
  fetchBoardAgents,
  fetchBoardEdges,
  fetchBoardEvents,
  fetchBoardPost,
  fetchBoardPostEvents,
  fetchBoardPosts,
  fetchBoardProjects,
  fetchBoardRead,
} from './board'

/**
 * Contract tests for the board observation reads (lead-briefs/board-contract.md):
 * wire shapes are validated strictly, URLs stay same-origin absolute paths on
 * the observe prefix, failures keep their phase with a bounded single-line
 * cause, and superseded scopes never reach the network.
 */

const SECRET = 'board-secret-value'

function agentRef(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: 'worker:w-abc123',
    name: 'Board Worker',
    role: 'worker',
    repo: 'ai-daming/clickvibe',
    issue: 484,
    task_id: 'task-1',
    label: 'board-store',
    ...overrides,
  }
}

function agent(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return { ...agentRef(overrides), posts: 3, reads: 7, quotes: 1, ...overrides }
}

function postRef(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: 41,
    author: agentRef(),
    published_at: '2026-02-10T10:00:00.123456789Z',
    ...overrides,
  }
}

function event(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    event_key: 'ev-0001',
    kind: 'read',
    at: '2026-02-10T11:30:00.987654321Z',
    actor: agentRef(),
    returned_posts: [postRef()],
    ...overrides,
  }
}

function post(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: 41,
    author: agentRef(),
    published_at: '2026-02-10T10:00:00.123456789Z',
    body: '第一条留言\n保留换行的原文',
    readers: 5,
    body_truncated: false,
    ...overrides,
  }
}

function edge(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    from: agentRef(),
    to: agentRef({ id: 'worker:w-other', name: 'Other Worker', label: 'board-console' }),
    reads: 2,
    distinct_posts: 2,
    returned_posts: 3,
    quotes: 0,
    ...overrides,
  }
}

function envelope(items: unknown, extra: Record<string, unknown> = {}): Record<string, unknown> {
  return { items, ...extra }
}

function jsonFetch(body: unknown, status = 200): typeof fetch {
  return async () => new Response(JSON.stringify(body), { status })
}

function failureOf(
  run: Promise<unknown>,
): Promise<{ kind: string; status?: number; message?: string; cause?: string }> {
  return run.then(
    () => {
      throw new Error('expected the request to fail')
    },
    (error: unknown) => error as { kind: string; status?: number; message?: string; cause?: string },
  )
}

function lastCall(fetchImpl: ReturnType<typeof vi.fn>): [string, RequestInit] {
  const calls = fetchImpl.mock.calls as [string, RequestInit][]
  return calls[calls.length - 1] as [string, RequestInit]
}

describe('fetchBoardProjects', () => {
  it('returns the visible repo allowlist strings and never touches remote', async () => {
    const fetchImpl = vi.fn(jsonFetch(['ai-daming/clickvibe', 'ai-daming/other']))
    await expect(fetchBoardProjects({ fetchImpl })).resolves.toEqual(['ai-daming/clickvibe', 'ai-daming/other'])
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(`${BOARD_OBSERVE_PATH}/projects`)
  })

  it('accepts an empty allowlist as a real empty answer', async () => {
    await expect(fetchBoardProjects({ fetchImpl: jsonFetch([]) })).resolves.toEqual([])
  })

  it('fails bounded and malformed when the payload is not repo name strings', async () => {
    const failure = await failureOf(fetchBoardProjects({ fetchImpl: jsonFetch(['ok', 7]) }))
    expect(failure.kind).toBe('malformed')
    expect(failure.message).toContain('repo name strings')
    const failure2 = await failureOf(fetchBoardProjects({ fetchImpl: jsonFetch({ items: 'no' }) }))
    expect(failure2.kind).toBe('malformed')
  })
})

describe('fetchBoardAgents', () => {
  it('reads the list envelope with scope params and normalizes null items to []', async () => {
    const fetchImpl = vi.fn(jsonFetch(envelope([agent()], { next_cursor: 'cur-2', total: 12 })))
    const list = await fetchBoardAgents(
      { repo: 'ai-daming/clickvibe', q: '留言板 worker', cursor: 'cur-1' },
      { fetchImpl },
    )
    expect(list.items).toHaveLength(1)
    expect(list.items[0]).toMatchObject({ id: 'worker:w-abc123', posts: 3 })
    expect(list.nextCursor).toBe('cur-2')
    expect(list.total).toBe(12)
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(
      `${BOARD_OBSERVE_PATH}/agents?repo=ai-daming%2Fclickvibe&q=${encodeURIComponent('留言板 worker').replaceAll('%20', '+')}&cursor=cur-1&limit=30`,
    )
  })

  it('normalizes a Go nil slice to an empty array with no cursor', async () => {
    const list = await fetchBoardAgents({ repo: 'ai-daming/clickvibe' }, { fetchImpl: jsonFetch(envelope(null)) })
    expect(list.items).toEqual([])
    expect(list.nextCursor).toBeUndefined()
    expect(list.total).toBeUndefined()
  })

  it('rejects an agent row missing the trusted identity fields but keeps an explicit null issue', async () => {
    const failure = await failureOf(fetchBoardAgents({ repo: 'r' }, { fetchImpl: jsonFetch(envelope([{ id: 'x' }])) }))
    expect(failure.kind).toBe('malformed')
    const negative = await failureOf(
      fetchBoardAgents({ repo: 'r' }, { fetchImpl: jsonFetch(envelope([agent({ posts: -1 })])) }),
    )
    expect(negative.kind).toBe('malformed')
    const badIssue = await failureOf(
      fetchBoardAgents({ repo: 'r' }, { fetchImpl: jsonFetch(envelope([agent({ issue: 'not-a-number' })])) }),
    )
    expect(badIssue.kind).toBe('malformed')
    await expect(
      fetchBoardAgents({ repo: 'r' }, { fetchImpl: jsonFetch(envelope([agent({ issue: null })])) }),
    ).resolves.toMatchObject({ items: [expect.objectContaining({ issue: null })] })
  })
})

describe('fetchBoardAgent', () => {
  it('reads the plain detail object with an encoded opaque id and selected repo', async () => {
    const fetchImpl = vi.fn(jsonFetch(agent({ id: 'worker:spaced id', issue: null })))
    const detail = await fetchBoardAgent('worker:spaced id', 'ai-daming/clickvibe', { fetchImpl })
    expect(detail.id).toBe('worker:spaced id')
    expect(detail.issue).toBeNull()
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(`${BOARD_OBSERVE_PATH}/agents/worker%3Aspaced%20id?repo=ai-daming%2Fclickvibe`)
    expect(boardAgentPath('worker:x', 'repo-a')).toBe(`${BOARD_OBSERVE_PATH}/agents/worker%3Ax?repo=repo-a`)
    expect(boardAgentPath('worker:x')).toBe(`${BOARD_OBSERVE_PATH}/agents/worker%3Ax`)
  })
})

describe('fetchBoardEdges', () => {
  it('reads directed edges with agent/direction/kind/peer filters and page bounds', async () => {
    const fetchImpl = vi.fn(jsonFetch(envelope([edge()], { next_cursor: 'e2', total: 3 })))
    const list = await fetchBoardEdges(
      { repo: 'r', agent: 'worker:a', peer: 'worker:b', direction: 'out', kind: 'read', cursor: 'e1', limit: 30 },
      { fetchImpl },
    )
    expect(list.items[0]).toMatchObject({ reads: 2, distinct_posts: 2, returned_posts: 3, quotes: 0 })
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(
      `${BOARD_OBSERVE_PATH}/edges?repo=r&agent=worker%3Aa&peer=worker%3Ab&kind=read&direction=out&cursor=e1&limit=30`,
    )
    expect(boardEdgesPath({ agent: 'worker:x', direction: 'in', through: 'ev-9' })).toBe(
      `${BOARD_OBSERVE_PATH}/edges?agent=worker%3Ax&direction=in&through=ev-9&limit=30`,
    )
  })

  it('rejects an edge whose nested AgentRef is broken', async () => {
    const failure = await failureOf(
      fetchBoardEdges({ agent: 'a' }, { fetchImpl: jsonFetch(envelope([edge({ to: { id: 'x' } })])) }),
    )
    expect(failure.kind).toBe('malformed')
  })
})

describe('fetchBoardEvents', () => {
  it('reads events with returned posts in the original order and never re-sorts them', async () => {
    const ordered = [postRef({ id: 9 }), postRef({ id: 4 }), postRef({ id: 12 })]
    const fetchImpl = vi.fn(jsonFetch(envelope([event({ returned_posts: ordered })], { total: 1 })))
    const list = await fetchBoardEvents({ repo: 'r', agent: 'a', sort: 'asc', direction: 'own' }, { fetchImpl })
    expect((list.items[0] as BoardEvent).returned_posts.map((p) => p.id)).toEqual([9, 4, 12])
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(`${BOARD_OBSERVE_PATH}/events?repo=r&agent=a&direction=own&sort=asc&limit=30`)
    expect(boardEventsPath({ agent: 'a', peer: 'b', kind: 'quote', sort: 'desc' })).toBe(
      `${BOARD_OBSERVE_PATH}/events?agent=a&peer=b&kind=quote&sort=desc&limit=30`,
    )
  })

  it('keeps quote target links and optional read ids on the event', async () => {
    const quoteEvent = event({
      kind: 'quote',
      post: postRef({ id: 50 }),
      target: postRef({ id: 41 }),
      returned_posts: [],
    })
    const list = await fetchBoardEvents({ agent: 'a' }, { fetchImpl: jsonFetch(envelope([quoteEvent], { total: 0 })) })
    const item = list.items[0] as BoardEvent
    expect(item.post?.id).toBe(50)
    expect(item.target?.id).toBe(41)
    expect(list.total).toBe(0)
  })

  it('fails malformed on an unknown event kind', async () => {
    const failure = await failureOf(
      fetchBoardEvents({ agent: 'a' }, { fetchImpl: jsonFetch(envelope([event({ kind: 'like' })])) }),
    )
    expect(failure.kind).toBe('malformed')
    expect(failure.message).toContain('post, read, or quote')
  })
})

describe('fetchBoardRead', () => {
  it('fetches the original ordered read record by numeric id', async () => {
    const fetchImpl = vi.fn(jsonFetch(event({ read_id: 17 })))
    const detail = await fetchBoardRead(17, { fetchImpl })
    expect(detail.read_id).toBe(17)
    expect((detail as BoardEvent).returned_posts[0]?.id).toBe(41)
    expect(boardReadPath(17)).toBe(`${BOARD_OBSERVE_PATH}/reads/17`)
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(`${BOARD_OBSERVE_PATH}/reads/17`)
  })
})

describe('fetchBoardPosts', () => {
  it('reads bounded previews with sort and search filters', async () => {
    const fetchImpl = vi.fn(jsonFetch(envelope([post({ body_truncated: true })], { next_cursor: 'p2', total: 30 })))
    const list = await fetchBoardPosts(
      { repo: 'r', agent: 'a', q: '#484', sort: 'readers', cursor: 'p1' },
      { fetchImpl },
    )
    const item = list.items[0] as BoardPost
    expect(item.body_truncated).toBe(true)
    expect(item.readers).toBe(5)
    expect(list.nextCursor).toBe('p2')
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(
      `${BOARD_OBSERVE_PATH}/posts?repo=r&agent=a&q=${encodeURIComponent('#484')}&sort=readers&cursor=p1&limit=30`,
    )
    expect(boardPostsPath({ q: 'x', sort: 'oldest' })).toBe(`${BOARD_OBSERVE_PATH}/posts?q=x&sort=oldest&limit=30`)
  })

  it('defaults body_truncated to false and rejects non-integer readers', async () => {
    const ok = await fetchBoardPosts(
      { repo: 'r' },
      { fetchImpl: jsonFetch(envelope([post({ body_truncated: undefined })])) },
    )
    expect((ok.items[0] as BoardPost).body_truncated).toBe(false)
    const failure = await failureOf(
      fetchBoardPosts({ repo: 'r' }, { fetchImpl: jsonFetch(envelope([post({ readers: 1.5 })])) }),
    )
    expect(failure.kind).toBe('malformed')
  })
})

describe('fetchBoardPost', () => {
  it('fetches the full body detail with the selected repo preserved', async () => {
    const fetchImpl = vi.fn(jsonFetch(post()))
    const detail = await fetchBoardPost(41, 'ai-daming/clickvibe', { fetchImpl })
    expect(detail.body).toContain('保留换行')
    expect(boardPostPath(41, 'ai-daming/clickvibe')).toBe(`${BOARD_OBSERVE_PATH}/posts/41?repo=ai-daming%2Fclickvibe`)
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(`${BOARD_OBSERVE_PATH}/posts/41?repo=ai-daming%2Fclickvibe`)
  })
})

describe('fetchBoardPostEvents', () => {
  it('pages each trace kind with the optional server sort', async () => {
    const fetchImpl = vi.fn(jsonFetch(envelope([event()], { total: 2 })))
    const list = await fetchBoardPostEvents(41, { repo: 'r', kind: 'before', sort: 'asc', cursor: 'b1' }, { fetchImpl })
    expect(list.items).toHaveLength(1)
    expect(boardPostEventsPath(41, { kind: 'readers' })).toBe(
      `${BOARD_OBSERVE_PATH}/posts/41/events?kind=readers&limit=30`,
    )
    expect(boardPostEventsPath(41, { repo: 'r', kind: 'quotes', sort: 'desc' })).toBe(
      `${BOARD_OBSERVE_PATH}/posts/41/events?kind=quotes&repo=r&sort=desc&limit=30`,
    )
    const [path] = lastCall(fetchImpl)
    expect(path).toBe(`${BOARD_OBSERVE_PATH}/posts/41/events?kind=before&repo=r&sort=asc&cursor=b1&limit=30`)
  })

  it('requires a kind', () => {
    expect(() =>
      // @ts-expect-error kind is mandatory on the wire contract
      boardPostEventsPath(41, { repo: 'r' }),
    ).toThrow()
  })
})

describe('createBoardDataSource', () => {
  it('adapts fetchEvents/fetchEdges to the activity worker signature over the shared envelope', async () => {
    const fetchImpl = vi.fn(async (path: string) => {
      if (path.includes('/edges')) {
        return new Response(JSON.stringify(envelope([edge()], { next_cursor: 'e-next', total: 2 })), { status: 200 })
      }
      return new Response(JSON.stringify(envelope([event()], { total: 1 })), { status: 200 })
    })
    const source = createBoardDataSource({ fetchImpl: fetchImpl as unknown as typeof fetch })
    const events = await source.fetchEvents({ repo: 'r', agent: 'a', peer: 'b' })
    expect(events.items).toHaveLength(1)
    expect(events.total).toBe(1)
    const [eventsPath] = (fetchImpl.mock.calls as [string][])[0] as [string]
    expect(eventsPath).toBe(`${BOARD_OBSERVE_PATH}/events?repo=r&agent=a&peer=b&limit=30`)
    const edges = await source.fetchEdges({ repo: 'r', agent: 'a', peer: 'b', through: 'ev-0005' })
    expect(edges.items[0]).toMatchObject({ reads: 2, distinct_posts: 2 })
    expect(edges.nextCursor).toBe('e-next')
    const [edgesPath] = (fetchImpl.mock.calls as [string][])[1] as [string]
    expect(edgesPath).toBe(`${BOARD_OBSERVE_PATH}/edges?repo=r&agent=a&peer=b&through=ev-0005&limit=30`)
  })
})

describe('failure phases', () => {
  it('keeps 401 unauthorized final without retry advice', async () => {
    const failure = await failureOf(
      fetchBoardPosts(
        { repo: 'r' },
        { fetchImpl: jsonFetch({ error: { code: 'unauthorized', message: 'session expired' } }, 401) },
      ),
    )
    expect(failure.kind).toBe('unauthorized')
  })

  it('maps 500 with a daemon code to a retryable server failure with the bounded cause', async () => {
    const failure = await failureOf(
      fetchBoardAgents(
        { repo: 'r' },
        {
          fetchImpl: jsonFetch({ error: { code: 'store_read_failed', message: `sqlite busy near ${SECRET}` } }, 500),
          secrets: [SECRET],
        },
      ),
    )
    expect(failure.kind).toBe('server')
    expect(failure.status).toBe(500)
    expect((failure as { code?: string }).code).toBe('store_read_failed')
    expect(failure.message).toContain('sqlite busy')
    expect(failure.message).not.toContain(SECRET)
    expect(failure.message?.length ?? 0).toBeLessThanOrEqual(200)
  })

  it('treats an HTML proxy error page as a bounded malformed/server answer, not results', async () => {
    const html = async () =>
      new Response('<html>502 Bad Gateway</html>', { status: 502, headers: { 'Content-Type': 'text/html' } })
    const failure = await failureOf(fetchBoardProjects({ fetchImpl: html as unknown as typeof fetch }))
    expect(failure.kind).toBe('malformed')
    expect(failure.message).toBe('Expected a Daemon JSON error response.')
  })

  it('maps a network rejection to a single-line bounded network cause', async () => {
    const boom = (async () => {
      throw new Error(`connect ECONNREFUSED (secret ${SECRET})\nsecond line`)
    }) as unknown as typeof fetch
    const failure = await failureOf(fetchBoardProjects({ fetchImpl: boom, secrets: [SECRET] }))
    expect(failure.kind).toBe('network')
    expect((failure as { cause?: string }).cause).not.toContain(SECRET)
    expect((failure as { cause?: string }).cause).not.toContain('\n')
  })

  it('never reaches the network when the caller already aborted (stale scope wins)', async () => {
    const controller = new AbortController()
    controller.abort()
    const fetchImpl = vi.fn(jsonFetch(envelope([agent()])))
    await expect(fetchBoardAgents({ repo: 'r' }, { fetchImpl, signal: controller.signal })).rejects.toMatchObject({
      name: 'AbortError',
    })
    expect(fetchImpl).not.toHaveBeenCalled()
  })

  it('propagates a caller abort issued after dispatch', async () => {
    const controller = new AbortController()
    const hanging: typeof fetch = (_path, init) =>
      new Promise((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
      })
    const run = fetchBoardPosts({ repo: 'r' }, { fetchImpl: hanging, signal: controller.signal })
    controller.abort()
    await expect(run).rejects.toMatchObject({ name: 'AbortError' })
  })
})

describe('type-level wire shapes', () => {
  it('treats BoardAgent/BoardEdge/BoardEvent/BoardPost as wire-shaped records', () => {
    const sampleAgent: BoardAgent = {
      id: 'worker:w',
      name: 'n',
      role: 'worker',
      repo: 'r',
      issue: null,
      task_id: '',
      label: '',
      posts: 0,
      reads: 0,
      quotes: 0,
    }
    const sampleEdge: BoardEdge = {
      from: sampleAgent,
      to: sampleAgent,
      reads: 0,
      distinct_posts: 0,
      returned_posts: 0,
      quotes: 0,
    }
    const sampleEvent: BoardEvent = {
      event_key: 'e',
      kind: 'read',
      at: '2026-02-10T00:00:00Z',
      actor: sampleAgent,
      returned_posts: [],
    }
    const samplePost: BoardPost = {
      id: 1,
      author: sampleAgent,
      published_at: '2026-02-10T00:00:00Z',
      body: '',
      readers: 0,
      body_truncated: false,
    }
    expect([sampleAgent, sampleEdge, sampleEvent, samplePost]).toHaveLength(4)
  })
})
