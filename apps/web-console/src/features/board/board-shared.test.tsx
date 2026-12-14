import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { type ReactElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { describe, expect, it } from 'vitest'
import {
  AgentAvatar,
  BoardActivitySlot,
  BoardEmptyPanel,
  BoardFailurePanel,
  SafeBody,
  type BoardActivityViewProps,
  boardDisplayName,
  boardUrl,
  describeBoardFailure,
  formatBoardTime,
  useBoardChain,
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
