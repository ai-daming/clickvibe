import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { type ReactElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { describe, expect, it } from 'vitest'
import { type BoardAgent, type BoardList } from '@/api/board'
import type { BoardAgentRef, BoardEdge } from './board-activity-data'
import { AgentRow } from './board-agent'
import {
  AgentAvatar,
  appendChainPage,
  applyChainBoundary,
  BOARD_CHAIN_PAGE_BOUND,
  BoardActivitySlot,
  type BoardActivityViewProps,
  BoardEmptyPanel,
  BoardFailurePanel,
  type BoardReplayCutoff,
  boardAgentTitle,
  boardDisplayName,
  boardDuplicateTitles,
  boardPostAuthorName,
  boardReadRetry,
  boardShortId,
  boardTrustedName,
  boardUrl,
  describeBoardFailure,
  formatBoardTime,
  ReplayEdgeSummary,
  replaySummaryEdgesQuery,
  replaySummaryKey,
  SafeBody,
  useBoardChain,
  walkBoardChainPages,
} from './board-shared'

/** Board-shared presentation: safe text, stable avatars, phase failures, chain restore. */

function render(client: QueryClient, element: ReactElement, initialEntries: string[] = ['/board/agents']): string {
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={initialEntries}>{element}</MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('SafeBody', () => {
  it('keeps the original whitespace and newlines of untrusted bodies', () => {
    const html = renderToStaticMarkup(
      <SafeBody text={'第一行\n\n  缩进行\t制表符 <script>alert(1)</script>'} testId="safe-body" />,
    )
    expect(html).toContain('data-testid="safe-body"')
    // Layout keeps whitespace; React escapes the markup injection attempt.
    expect(html).toContain('第一行')
    expect(html).toContain('\n\n  缩进行\t制表符')
    expect(html).not.toContain('<script>')
    expect(html).toContain('&lt;script&gt;')
    expect(html).toContain('whitespace-pre-wrap')
  })
})

describe('AgentAvatar', () => {
  it('derives a stable color from the opaque id, not from the name or label', () => {
    const hueOf = (html: string): number => {
      const match = html.match(/oklch\(0\.58 0\.12 (\d+)\)/)
      expect(match).not.toBeNull()
      return Number(match?.[1])
    }
    const one = renderToStaticMarkup(<AgentAvatar agent={{ id: 'worker:w-1', name: '甲' }} />)
    const again = renderToStaticMarkup(<AgentAvatar agent={{ id: 'worker:w-1', name: '改名后的甲' }} />)
    // Same opaque id → the same hue, whatever the verified display name says.
    expect(hueOf(again)).toBe(hueOf(one))
    const other = renderToStaticMarkup(<AgentAvatar agent={{ id: 'worker:w-2', name: '甲' }} />)
    expect(hueOf(other)).not.toBe(hueOf(one))
    expect(one).toMatch(/oklch\(0\.58 0\.12 \d+\)/)
    expect(one).toContain('>甲<')
  })

  it('falls back to the stable id when the verified profile name is empty', () => {
    const html = renderToStaticMarkup(<AgentAvatar agent={{ id: 'worker:x-9', name: '' }} />)
    expect(html).toContain('>W<')
    expect(boardDisplayName({ id: 'worker:x-9', name: '' })).toBe('worker:x-9')
    expect(boardDisplayName({ id: 'worker:x-9', name: '命名后' })).toBe('命名后')
  })
})

describe('board recognition titles (#509)', () => {
  const named = { id: 'worker:qa-identity-a', name: 'QA-Agent-A', label: 'qa-worker-a' }
  const idAsName = { id: 'worker:run-42', name: 'worker:run-42', label: 'qa-worker-b' }
  const unnamedLabeled = { id: 'worker:qa-task-x:run-7f3', name: '', label: 'qa-worker-shared' }
  const unnamedLabeledSibling = { id: 'worker:qa-task-x:run-9c2', name: '', label: 'qa-worker-shared' }
  const unnamedBare = { id: 'worker:660e8400-e29b-41d4-a716-446655440000', name: '', label: '' }

  it('keeps the trusted profile name as the primary title', () => {
    expect(boardTrustedName(named)).toBe('QA-Agent-A')
    expect(boardAgentTitle(named)).toBe('QA-Agent-A')
    expect(boardAgentTitle(named)).not.toContain('qa-identity-a')
  })

  it('never treats the wire id fallback as a trusted name', () => {
    expect(boardTrustedName(idAsName)).toBe('')
    expect(boardTrustedName({ id: 'worker:run-42', name: '' })).toBe('')
  })

  it('falls back to the work label with a short id tail, not the long id', () => {
    expect(boardShortId(unnamedLabeled.id)).toBe('run-7f3')
    expect(boardAgentTitle(unnamedLabeled)).toBe('qa-worker-shared · run-7f3')
    expect(boardAgentTitle(unnamedLabeled)).not.toContain(unnamedLabeled.id)
  })

  it('caps very long id tails so the title stays compact', () => {
    expect(boardShortId(unnamedBare.id)).toBe('…446655440000')
  })

  it('keeps a distinguishable fallback without name and label', () => {
    expect(boardAgentTitle(unnamedBare)).toBe('未命名 · …446655440000')
    expect(boardAgentTitle(idAsName)).toBe('qa-worker-b · run-42')
  })

  it('keeps same-task same-label identities apart by their id tails', () => {
    const first = boardAgentTitle(unnamedLabeled)
    const second = boardAgentTitle(unnamedLabeledSibling)
    expect(first).not.toBe(second)
    expect(boardDuplicateTitles([unnamedLabeled, unnamedLabeledSibling]).has(first)).toBe(false)
  })

  it('flags repeated titles in one list so colliding rows fall back to the full id line', () => {
    const twins = [
      { id: 'worker:qa-identity-a', name: '甲', label: '' },
      { id: 'worker:qa-identity-b', name: '甲', label: '' },
      { id: 'worker:qa-identity-c', name: '乙', label: '' },
    ]
    expect(boardDuplicateTitles(twins)).toEqual(new Set(['甲']))
    expect(boardAgentTitle(twins[0]!, { numbered: false })).toBe('甲')
  })

  it('flags equal id tails of same-label nameless ids so rows fall back to the full id line', () => {
    const first = { id: 'worker:project-aaaaaaaa-9999-4000-8f01-466adbbccdde', name: '', label: 'cv-worker' }
    const second = { id: 'worker:project-aaaaaaaa-9999-4000-8f02-466adbbccdde', name: '', label: 'cv-worker' }
    expect(boardShortId(first.id)).toBe('…466adbbccdde')
    expect(boardShortId(first.id)).toBe(boardShortId(second.id))
    expect(boardAgentTitle(first)).toBe(boardAgentTitle(second))
    expect(boardDuplicateTitles([first, second])).toEqual(new Set([boardAgentTitle(first)]))
    expect(boardAgentTitle(first, { numbered: false })).toBe('cv-worker')
  })

  it('treats whitespace-only names and labels as blank', () => {
    expect(boardTrustedName({ id: 'worker:run-7', name: '   ' })).toBe('')
    expect(boardTrustedName({ id: 'worker:run-7', name: ' worker:run-7 ' })).toBe('')
    expect(boardAgentTitle({ id: 'worker:run-7', name: '   ', label: '  ' })).toBe('未命名 · run-7')
    expect(boardAgentTitle({ id: 'worker:run-7', name: ' QA ', label: '' })).toBe('QA')
  })

  it('directory rows keep the original display name, truncation and label meta', () => {
    const directoryAgent: BoardAgent = {
      id: 'agent:dir-1',
      name: '甲',
      role: 'worker',
      repo: 'alpha',
      issue: 7,
      task_id: 't-1',
      label: 'board',
      posts: 2,
      reads: 3,
      quotes: 1,
    }
    const html = render(new QueryClient(), <AgentRow agent={directoryAgent} onOpen={() => undefined} />)
    expect(html.match(/data-testid="board-agent-row"/g)).toHaveLength(1)
    expect(html).toContain('<span class="truncate text-sm font-medium text-foreground">甲</span>')
    expect(html).toContain('<span class="truncate text-xs text-muted-foreground">worker · alpha · #7 · board</span>')
    expect(html).toContain(
      '<span class="shrink-0 text-xs text-muted-foreground" data-testid="board-agent-row-counts">留言 2 · 读取 3 · 引用 1</span>',
    )
    expect(html).not.toContain('data-testid="board-agent-row-title"')
    expect(html).not.toContain('flex-wrap')
    const unnamedHtml = render(
      new QueryClient(),
      <AgentRow agent={{ ...directoryAgent, id: 'worker:dir-2', name: '', label: '' }} onOpen={() => undefined} />,
    )
    expect(unnamedHtml).toContain('<span class="truncate text-sm font-medium text-foreground">worker:dir-2</span>')
  })
})

describe('formatBoardTime', () => {
  it('formats RFC3339 for display only and never invents a value', () => {
    expect(formatBoardTime('2026-02-10T10:05:00Z')).toMatch(/^\d{4}-\d{2}-\d{2} \d{2}:\d{2}$/)
    // Invalid input passes through unchanged instead of becoming a fake date.
    expect(formatBoardTime('not-a-timestamp')).toBe('not-a-timestamp')
  })
})

describe('describeBoardFailure', () => {
  it('names the phase and keeps the bounded single-line cause', () => {
    expect(describeBoardFailure({ kind: 'network', cause: 'timed out after 15s' })).toContain('网络原因')
    expect(describeBoardFailure({ kind: 'network', cause: 'timed out after 15s' })).toContain('timed out after 15s')
    expect(describeBoardFailure({ kind: 'server', status: 502, code: '', message: 'store read failed' })).toContain(
      '服务器 502',
    )
    expect(describeBoardFailure({ kind: 'server', status: 502, code: '', message: 'store read failed' })).toContain(
      'store read failed',
    )
    expect(describeBoardFailure({ kind: 'malformed', status: 200, message: 'Expected items array' })).toContain(
      '响应格式异常',
    )
    expect(describeBoardFailure({ kind: 'unauthorized', code: 'unauthorized' })).toContain('登录状态已过期')
    expect(describeBoardFailure({ kind: 'network', cause: 'a\nb' })).not.toContain('\n')
  })
})

describe('BoardFailurePanel', () => {
  it('renders a retry action for transient failures only', () => {
    const retryable = renderToStaticMarkup(
      <BoardFailurePanel failure={{ kind: 'network', cause: 'timed out' }} onRetry={() => {}} />,
    )
    expect(retryable).toContain('role="alert"')
    expect(retryable).toContain('data-testid="board-failure-retry"')
    expect(retryable).toContain('重试')

    const final401 = renderToStaticMarkup(
      <BoardFailurePanel failure={{ kind: 'unauthorized', code: 'unauthorized' }} onRetry={() => {}} />,
    )
    expect(final401).toContain('登录状态已过期')
    expect(final401).not.toContain('board-failure-retry')

    const finalMalformed = renderToStaticMarkup(
      <BoardFailurePanel failure={{ kind: 'malformed', status: 200, message: 'bad shape' }} onRetry={() => {}} />,
    )
    expect(finalMalformed).not.toContain('board-failure-retry')
  })

  it('never renders an error as an empty list', () => {
    const html = renderToStaticMarkup(
      <BoardFailurePanel failure={{ kind: 'server', status: 500, code: '', message: 'boom' }} onRetry={() => {}} />,
    )
    expect(html).toContain('board-failure-message')
    expect(html).not.toContain('board-empty')
  })
})

describe('BoardEmptyPanel', () => {
  it('distinguishes true emptiness from empty search results', () => {
    const empty = renderToStaticMarkup(<BoardEmptyPanel title="还没有留言" />)
    expect(empty).toContain('data-testid="board-empty"')
    expect(empty).not.toContain('board-no-results')
    const noResults = renderToStaticMarkup(<BoardEmptyPanel results title="没有匹配的留言" />)
    expect(noResults).toContain('data-testid="board-no-results"')
    expect(noResults).not.toContain('data-testid="board-empty"')
  })
})

describe('boardUrl', () => {
  it('skips absent params and encodes the rest', () => {
    expect(boardUrl('/board/agents', { repo: undefined, agent: undefined })).toBe('/board/agents')
    expect(boardUrl('/board/agents', { repo: 'a/b', agent: 'worker:x y' })).toBe(
      '/board/agents?repo=a%2Fb&agent=worker%3Ax+y', // URLSearchParams form encoding; Go decodes + as space
    )
  })
})

describe('BoardActivitySlot', () => {
  it('renders an honest reserved mount until the activity worker integrates', () => {
    const client = new QueryClient()
    const html = render(
      client,
      <BoardActivitySlot
        nav={{ openPost: () => {}, openAgent: () => {}, openRead: () => {}, openPair: () => {} }}
        label="双人记录时间线组件尚未接入。"
        testId="board-activity-slot-pair"
      />,
    )
    expect(html).toContain('data-testid="board-activity-slot-pair"')
    expect(html).toContain('尚未接入')
  })

  it('mounts the injected component with scope and the agreed callbacks', () => {
    const client = new QueryClient()
    let seen: BoardActivityViewProps | undefined
    const Stub = (props: BoardActivityViewProps) => {
      seen = props
      return (
        <span data-testid="stub-activity">
          {String(props.repo)}|{String(props.agent)}|{String(props.peer)}
        </span>
      )
    }
    const html = render(
      client,
      <BoardActivitySlot
        view={Stub}
        nav={{ openPost: () => {}, openAgent: () => {}, openRead: () => {}, openPair: () => {} }}
        repo="ai-daming/clickvibe"
        agent="worker:a"
        peer="worker:b"
        label="unused"
      />,
    )
    expect(html).toContain('data-testid="stub-activity"')
    expect(seen?.repo).toBe('ai-daming/clickvibe')
    expect(seen?.agent).toBe('worker:a')
    expect(seen?.peer).toBe('worker:b')
    expect(typeof seen?.openPost).toBe('function')
    expect(typeof seen?.openAgent).toBe('function')
    expect(typeof seen?.openRead).toBe('function')
    expect(typeof seen?.openPair).toBe('function')
  })
})

describe('useBoardChain', () => {
  interface Row {
    id: number
  }

  function ChainProbe({ scopeKey, targetCursor }: { scopeKey: string[]; targetCursor: string | undefined }) {
    const chain = useBoardChain<Row>({
      scopeKey,
      targetCursor,
      fetchPage: async (cursor) => ({
        items: [{ id: cursor === '' ? 1 : 2 }],
        nextCursor: cursor === '' ? 'c2' : undefined,
        total: 2,
      }),
    })
    if (chain.isPending) return <span data-testid="probe-loading" />
    if (chain.error !== null) return <span data-testid="probe-error" />
    return (
      <span data-testid="probe-data">
        {chain.items.map((row) => row.id).join(',')}
        {chain.hasMore ? '|more' : '|end'}
      </span>
    )
  }

  it('renders the aggregate stored for the exact URL cursor (exact back restore)', () => {
    const client = new QueryClient()
    // Restoring cursor c1 re-walks pages under this aggregate key; the seeded
    // value stands for pages 1..K and the boundary c2.
    client.setQueryData([...['scope'], 'chain', 'c1'], { items: [{ id: 1 }, { id: 2 }], nextCursor: 'c2', total: 2 })
    const html = render(client, <ChainProbe scopeKey={['scope']} targetCursor="c1" />)
    expect(html).toContain('data-testid="probe-data"')
    expect(html).toContain('1,2|more')
    // A different cursor is a different cache entry: no cross-scope leak.
    const other = render(client, <ChainProbe scopeKey={['scope']} targetCursor="cX" />)
    expect(other).toContain('data-testid="probe-loading"')
  })

  it('treats a missing cursor as the first page and keeps end-of-list explicit', () => {
    const client = new QueryClient()
    client.setQueryData([...['scope'], 'chain', 'end'], { items: [{ id: 1 }], nextCursor: undefined, total: 1 })
    const html = render(client, <ChainProbe scopeKey={['scope']} targetCursor={undefined} />)
    expect(html).toContain('1|end')
  })

  it('does not render one scope chain under another scope key', () => {
    const client = new QueryClient()
    client.setQueryData(['scope-a', 'chain', 'end'], { items: [{ id: 7 }], nextCursor: undefined })
    const a = render(client, <ChainProbe scopeKey={['scope-a']} targetCursor={undefined} />)
    expect(a).toContain('7|end')
    const b = render(client, <ChainProbe scopeKey={['scope-b']} targetCursor={undefined} />)
    // Pending, never A's items.
    expect(b).toContain('data-testid="probe-loading"')
    expect(b).not.toContain('7|end')
  })
})

describe('walkBoardChainPages (multi-page chain regression)', () => {
  interface Row {
    id: number
  }

  /** Server-side fixture: count chained pages, one row each; page k fetches at cursor c(k). */
  function chainFixture(count: number, total = count) {
    const pages = new Map<string, BoardList<Row>>()
    for (let i = 0; i < count; i += 1) {
      const cursor = i === 0 ? '' : `c${i + 1}`
      const next = i === count - 1 ? undefined : `c${i + 2}`
      pages.set(cursor, { items: [{ id: i + 1 }], nextCursor: next, total })
    }
    const fetched: string[] = []
    return {
      loadPage: async (cursor: string) => {
        fetched.push(cursor)
        const page = pages.get(cursor)
        if (page === undefined) throw new Error(`unexpected page fetch: ${cursor}`)
        return page
      },
      fetched,
    }
  }

  function walk(targetCursor: string | undefined, loadPage: (cursor: string) => Promise<BoardList<Row>>) {
    return walkBoardChainPages<Row>({ targetCursor, signal: new AbortController().signal, loadPage })
  }

  it('loads exactly one page for a fresh list and keeps the traversable cursor', async () => {
    const fixture = chainFixture(5)
    const data = await walk(undefined, fixture.loadPage)
    // Regression: a fresh list used to walk up to 50 pages eagerly.
    expect(fixture.fetched).toEqual([''])
    expect(data.items.map((row) => row.id)).toEqual([1])
    expect(data.nextCursor).toBe('c2')
    expect(data.reachedBound).toBeFalsy()
  })

  it('restores a cursor by re-walking exactly the pages before that boundary', async () => {
    const fixture = chainFixture(5)
    const data = await walk('c3', fixture.loadPage)
    expect(fixture.fetched).toEqual(['', 'c2'])
    expect(data.items.map((row) => row.id)).toEqual([1, 2])
    expect(data.nextCursor).toBe('c3')
    expect(data.total).toBe(5)
  })

  it('stops at the true end of the list when the boundary is the last page', async () => {
    const fixture = chainFixture(2)
    const data = await walk('c3', fixture.loadPage)
    expect(fixture.fetched).toEqual(['', 'c2'])
    expect(data.items.map((row) => row.id)).toEqual([1, 2])
    expect(data.nextCursor).toBeUndefined()
  })

  it('keeps the traversable cursor when the walk bound stops before the target', async () => {
    const fixture = chainFixture(BOARD_CHAIN_PAGE_BOUND + 10)
    const data = await walk(`c${BOARD_CHAIN_PAGE_BOUND + 11}`, fixture.loadPage)
    // Regression: the bound used to discard nextCursor, making the rest of
    // the list unreachable.
    expect(fixture.fetched).toHaveLength(BOARD_CHAIN_PAGE_BOUND)
    expect(data.items).toHaveLength(BOARD_CHAIN_PAGE_BOUND)
    expect(data.nextCursor).toBe(`c${BOARD_CHAIN_PAGE_BOUND + 1}`)
    expect(data.reachedBound).toBe(true)
  })

  it('ends a self-referential cursor walk without spinning', async () => {
    const pages = new Map<string, BoardList<Row>>([
      ['', { items: [{ id: 1 }], nextCursor: 'c2', total: 2 }],
      ['c2', { items: [{ id: 2 }], nextCursor: 'c2', total: 2 }],
    ])
    const fetched: string[] = []
    const data = await walk('c9', async (cursor) => {
      fetched.push(cursor)
      return pages.get(cursor) as BoardList<Row>
    })
    expect(fetched).toEqual(['', 'c2'])
    expect(data.items.map((row) => row.id)).toEqual([1, 2])
    expect(data.nextCursor).toBeUndefined()
    expect(data.reachedBound).toBe(true)
  })
})

describe('appendChainPage', () => {
  it('merges the page, advances the boundary and clears the bound marker', () => {
    const appended = appendChainPage(
      { items: [{ id: 1 }], nextCursor: 'c2', total: 5, reachedBound: true },
      { items: [{ id: 2 }], nextCursor: 'c3', total: 5 },
      'c2',
    )
    expect(appended.items.map((row) => row.id)).toEqual([1, 2])
    expect(appended.nextCursor).toBe('c3')
    expect(appended.total).toBe(5)
    expect(appended.reachedBound).toBeUndefined()
  })

  it('ends the list when a page hands back its own cursor', () => {
    const appended = appendChainPage(
      { items: [{ id: 1 }], nextCursor: 'c2', total: 2 },
      { items: [{ id: 2 }], nextCursor: 'c2', total: 2 },
      'c2',
    )
    expect(appended.nextCursor).toBeUndefined()
  })

  it('keeps the previous total when the page omits one', () => {
    const appended = appendChainPage(
      { items: [{ id: 1 }], nextCursor: 'c2', total: 4 },
      { items: [{ id: 2 }], nextCursor: undefined, total: undefined },
      'c2',
    )
    expect(appended.total).toBe(4)
  })
})

describe('applyChainBoundary', () => {
  it('records a string boundary and removes the param at the list end', () => {
    const params = new URLSearchParams('out_cursor=c1&repo=r')
    applyChainBoundary(params, 'out_cursor', 'c9')
    expect(params.get('out_cursor')).toBe('c9')
    applyChainBoundary(params, 'out_cursor', undefined)
    expect(params.has('out_cursor')).toBe(false)
    expect(params.get('repo')).toBe('r')
  })
})

describe('boardReadRetry failure paths', () => {
  it('retries only bounded pure-read failures and keeps 4xx final', () => {
    expect(boardReadRetry(0, { kind: 'network', cause: 'timed out' })).toBe(true)
    expect(boardReadRetry(1, { kind: 'network', cause: 'timed out' })).toBe(true)
    expect(boardReadRetry(2, { kind: 'network', cause: 'timed out' })).toBe(false)
    expect(boardReadRetry(0, { kind: 'server', status: 503, code: '', message: 'overloaded' })).toBe(true)
    expect(boardReadRetry(0, { kind: 'server', status: 404, code: '', message: 'nope' })).toBe(false)
    expect(boardReadRetry(0, { kind: 'server', status: 409, code: '', message: 'conflict' })).toBe(false)
    // A proxy 5xx with a non-JSON body surfaces as malformed but stays retryable.
    expect(boardReadRetry(0, { kind: 'malformed', status: 502, message: 'bad gateway body' })).toBe(true)
    expect(boardReadRetry(0, { kind: 'malformed', status: 400, message: 'bad request body' })).toBe(false)
    expect(boardReadRetry(0, { kind: 'malformed', status: 200, message: 'bad shape' })).toBe(false)
    // 401 is a final answer, never a refetch loop.
    expect(boardReadRetry(0, { kind: 'unauthorized', code: 'unauthorized' })).toBe(false)
    // Unknown causes behave like network failures — bounded, not infinite.
    expect(boardReadRetry(0, new TypeError('boom'))).toBe(true)
    expect(boardReadRetry(2, new TypeError('boom'))).toBe(false)
  })
})

describe('replaySummaryEdgesQuery / replaySummaryKey', () => {
  it('keeps the inclusive cutoff, the selected agent/peer and the contract guard', () => {
    expect(replaySummaryEdgesQuery({ repo: 'r', agent: 'a', peer: 'b', cutoff: 'evt-9' })).toEqual({
      repo: 'r',
      agent: 'a',
      peer: 'b',
      through: 'evt-9',
      limit: 30,
    })
    // Peer requires agent; live (undefined cutoff) reads through-free.
    expect(replaySummaryEdgesQuery({ peer: 'b', cutoff: undefined })).toEqual({
      repo: undefined,
      agent: undefined,
      peer: undefined,
      through: undefined,
      limit: 30,
    })
    expect(replaySummaryKey({ repo: 'r', agent: 'a', peer: undefined, cutoff: undefined })).toEqual([
      'board',
      'edges',
      'replay',
      'r',
      'a',
      '',
      'live',
    ])
    expect(replaySummaryKey({ repo: 'r', agent: 'a', cutoff: null })).toEqual([
      'board',
      'edges',
      'replay',
      'r',
      'a',
      '',
      'null',
    ])
  })
})

describe('ReplayEdgeSummary', () => {
  const REPO = 'alpha'
  const ref = (id: string, name: string): BoardAgentRef => ({
    id,
    name,
    role: 'worker',
    repo: REPO,
    issue: '',
    task_id: '',
    label: '',
  })
  const A = ref('agent:a', '甲')
  const B = ref('agent:b', '乙')
  const C = ref('agent:c', '丙')

  function edge(from: BoardAgentRef, to: BoardAgentRef, reads: number, quotes: number): BoardEdge {
    return { from, to, reads, distinct_posts: Math.min(reads, 2), returned_posts: reads, quotes }
  }

  function summaryClient(): QueryClient {
    return new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity, refetchOnMount: false, gcTime: Infinity } },
    })
  }

  function seedSummary(
    client: QueryClient,
    scope: { repo?: string; agent?: string; peer?: string },
    cutoff: BoardReplayCutoff,
    data: { items: BoardEdge[]; nextCursor?: string | undefined; total?: number | undefined },
  ) {
    client.setQueryData([...replaySummaryKey({ ...scope, cutoff }), 'chain', 'end'], {
      items: data.items,
      nextCursor: data.nextCursor,
      total: data.total,
    })
  }

  function renderSummary(
    client: QueryClient,
    props: { repo?: string; agent?: string; peer?: string; cutoff: BoardReplayCutoff },
  ) {
    return render(
      client,
      <ReplayEdgeSummary
        repo={props.repo}
        agent={props.agent}
        peer={props.peer}
        cutoff={props.cutoff}
        testId="summary"
      />,
    )
  }

  it('renders zero before the first event without any query', () => {
    const client = summaryClient()
    const html = renderSummary(client, { repo: REPO, agent: 'agent:a', cutoff: null })
    expect(html).toContain('data-testid="summary-zero"')
    expect(html).toContain('回放尚未开始')
    expect(html).toContain('0 条关系（读取 0 · 引用 0）')
    expect(html).not.toContain('data-testid="summary-loading"')
    expect(html).not.toContain('data-testid="summary-counts"')
  })

  it('names the scope and keeps reads and quotes distinct', () => {
    const client = summaryClient()
    seedSummary(client, { repo: REPO, agent: 'agent:a' }, 'evt-9', {
      items: [edge(A, B, 2, 0), edge(C, A, 0, 3)],
      total: 2,
    })
    const html = renderSummary(client, { repo: REPO, agent: 'agent:a', cutoff: 'evt-9' })
    expect(html).toContain('data-testid="summary-counts"')
    expect(html).toContain('甲 共 2 条关系（读取 2 · 引用 3）')
    expect(html).not.toContain('data-testid="summary-more"')
  })

  it('names both selected sides of a pair scope', () => {
    const client = summaryClient()
    seedSummary(client, { repo: REPO, agent: 'agent:a', peer: 'agent:b' }, 'evt-3', {
      items: [edge(A, B, 1, 1), edge(B, A, 2, 0)],
      total: 2,
    })
    const html = renderSummary(client, { repo: REPO, agent: 'agent:a', peer: 'agent:b', cutoff: 'evt-3' })
    expect(html).toContain('甲 ↔ 乙 共 2 条关系（读取 3 · 引用 1）')
  })

  it('agrees with live data at the final cutoff for the same unfiltered scope', () => {
    const client = summaryClient()
    // The server answers through=<last event> with exactly the live set.
    const live = { items: [edge(A, B, 3, 1), edge(C, A, 0, 2)], nextCursor: undefined, total: 2 }
    seedSummary(client, { repo: REPO, agent: 'agent:a' }, undefined, live)
    seedSummary(client, { repo: REPO, agent: 'agent:a' }, 'evt-final', live)
    const liveHtml = renderSummary(client, { repo: REPO, agent: 'agent:a', cutoff: undefined })
    const finalHtml = renderSummary(client, { repo: REPO, agent: 'agent:a', cutoff: 'evt-final' })
    const countsOf = (html: string) => html.match(/data-testid="summary-counts"[^>]*>([^<]*)</)?.[1]
    expect(countsOf(finalHtml)).toContain('共 2 条关系（读取 3 · 引用 3）')
    expect(countsOf(liveHtml)).toBe(countsOf(finalHtml))
  })

  it('never retains earlier counters while a different cutoff is loading', () => {
    const client = summaryClient()
    seedSummary(client, { repo: REPO, agent: 'agent:a' }, 'evt-10', {
      items: [edge(A, B, 5, 0)],
      total: 1,
    })
    const html = renderSummary(client, { repo: REPO, agent: 'agent:a', cutoff: 'evt-11' })
    expect(html).toContain('data-testid="summary-loading"')
    expect(html).toContain('正在按回放位置统计关系')
    expect(html).not.toContain('读取 5')
    expect(html).not.toContain('data-testid="summary-counts"')
  })

  it('does not render one scope summary under another scope key', () => {
    const client = summaryClient()
    seedSummary(client, { repo: REPO, agent: 'agent:a', peer: 'agent:b' }, 'evt-3', {
      items: [edge(A, B, 1, 0)],
      total: 1,
    })
    const personal = renderSummary(client, { repo: REPO, agent: 'agent:a', cutoff: 'evt-3' })
    expect(personal).toContain('data-testid="summary-loading"')
    expect(personal).not.toContain('甲 共 1 条关系')
  })

  it('offers in-memory load-more while the prefix page is partial', () => {
    const client = summaryClient()
    seedSummary(client, { repo: REPO, agent: 'agent:a' }, 'evt-9', {
      items: [edge(A, B, 1, 0), edge(C, A, 1, 0)],
      nextCursor: 'cursor-page-2',
      total: 5,
    })
    const html = renderSummary(client, { repo: REPO, agent: 'agent:a', cutoff: 'evt-9' })
    expect(html).toContain('data-testid="summary-more"')
    expect(html).toContain('加载更多关系')
    expect(html).toContain('已加载前 2 条')
  })
})

describe('board posts author text (#534)', () => {
  it('prefers the trusted display name over the task label', () => {
    expect(boardPostAuthorName({ id: 'worker:w-1', name: '命名 Agent', label: 'board-post-author' })).toBe('命名 Agent')
  })

  it('falls back to the task label when the name is empty or the internal worker id', () => {
    expect(boardPostAuthorName({ id: 'worker:W-ML6USJN5GDU73KJV', name: '', label: 'board-post-author' })).toBe(
      'board-post-author',
    )
    expect(
      boardPostAuthorName({ id: 'worker:W-ML6USJN5GDU73KJV', name: 'worker:W-ML6USJN5GDU73KJV', label: 'qa' }),
    ).toBe('qa')
    expect(boardPostAuthorName({ id: 'worker:w-2', name: '   ', label: '  ' })).toBe('未命名 Agent')
  })

  it('keeps agents with equal display texts independent (matching stays on the id)', () => {
    const first = { id: 'worker:w-a', name: '', label: 'same-label' }
    const second = { id: 'worker:w-b', name: '', label: 'same-label' }
    expect(boardPostAuthorName(first)).toBe(boardPostAuthorName(second))
    expect(first.id).not.toBe(second.id)
  })
})
