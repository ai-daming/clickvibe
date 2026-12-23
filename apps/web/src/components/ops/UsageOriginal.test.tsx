import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import UsageOriginal from './UsageOriginal'
import { jsonResponse } from '../../test/helpers'

// Usage original drill-down scope hygiene (#646 / #848): a locator that
// changes to another project/issue/record never keeps the previous record's
// journal or error, late responses are dropped, missing precise anchors
// state the actual locatable range, and a proven archive digest stays
// verifiable even when a journal summary lists no matching file.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('UsageOriginal locator scope and diagnostics', () => {
  it('shows the recorded locatable range when scope is missing and never guesses the selected project', () => {
    const fetchFn = vi.fn(async () => {
      throw new Error('unexpected fetch')
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <UsageOriginal
        issue="42"
        recordChannel="team"
        recordKey="team-shared"
        recordEventId="evt-shared"
        recordDigest={'c'.repeat(64)}
        recordRel="usage.json"
        factFile="session.jsonl"
        factLine={7}
      />,
    )
    const basis = screen.getByTestId('usage-original-missing-basis')
    expect(basis).toHaveTextContent('缺少项目或工单范围')
    expect(basis).toHaveTextContent('可定位范围')
    expect(basis).toHaveTextContent('工单 #42')
    expect(basis).toHaveTextContent('记录键 team-shared')
    expect(basis).toHaveTextContent('原件事件 evt-shared')
    expect(basis).toHaveTextContent('事实引用 session.jsonl:7')
    expect(fetchFn).not.toHaveBeenCalled()
    expect(screen.queryByRole('button')).not.toBeInTheDocument()
  })

  it('clears the previous journal and loads the new project issue on locator change', async () => {
    const digestA = 'a'.repeat(64)
    const digestB = 'b'.repeat(64)
    const fetchFn = vi.fn(async (path: string) => {
      const url = new URL(path, 'http://x')
      if (url.searchParams.get('project') === 'demo') {
        return jsonResponse({
          journal: {
            files: [{ rel: 'usage.json', digest: digestA, status: 'online' }],
            gaps: [],
          },
        })
      }
      return jsonResponse({
        journal: {
          files: [{ rel: 'usage.json', digest: digestB, status: 'missing' }],
          gaps: [],
        },
      })
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    const view = render(
      <UsageOriginal
        project="demo"
        issue="42"
        recordEventId="evt-demo"
        recordDigest={digestA}
        recordRel="usage.json"
      />,
    )
    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    expect(await screen.findAllByTestId('usage-original-file')).toHaveLength(1)
    expect(screen.getByTestId('usage-original')).toHaveTextContent('在线')

    view.rerender(
      <UsageOriginal
        project="other"
        issue="43"
        recordEventId="evt-other"
        recordDigest={digestB}
        recordRel="usage.json"
      />,
    )
    expect(screen.queryByTestId('usage-original-file')).not.toBeInTheDocument()
    expect(screen.getByTestId('usage-original')).not.toHaveTextContent('在线')
    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    const next = await screen.findByTestId('usage-original-file')
    expect(next).toHaveTextContent('缺失')
    expect(next).not.toHaveTextContent('在线')
    const paths = fetchFn.mock.calls.map((c) => String(c[0]))
    expect(paths).toContain('/api/logs/event?project=other&issue=43&id=evt-other')
  })

  it('drops a late response from the previous record after the locator switches', async () => {
    const digestA = 'a'.repeat(64)
    const digestB = 'b'.repeat(64)
    let releaseFirst!: (r: Response) => void
    const firstPending = new Promise<Response>((resolve) => {
      releaseFirst = resolve
    })
    let firstSignal: AbortSignal | undefined
    const fetchFn = vi.fn(async (path: string, init?: RequestInit) => {
      if (path.includes('project=demo')) {
        firstSignal = init?.signal ?? undefined
        return firstPending
      }
      return jsonResponse({
        journal: {
          files: [{ rel: 'usage.json', digest: digestB, status: 'online' }],
          gaps: [],
        },
      })
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    const view = render(
      <UsageOriginal
        project="demo"
        issue="42"
        recordEventId="evt-demo"
        recordDigest={digestA}
        recordRel="usage.json"
      />,
    )
    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    expect(screen.getByRole('button', { name: '加载原件信息…' })).toBeDisabled()

    view.rerender(
      <UsageOriginal
        project="other"
        issue="43"
        recordEventId="evt-other"
        recordDigest={digestB}
        recordRel="usage.json"
      />,
    )
    expect(firstSignal?.aborted).toBe(true)
    releaseFirst(
      jsonResponse({
        journal: {
          files: [{ rel: 'usage.json', digest: digestA, status: 'online' }],
          gaps: [],
        },
      }),
    )
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.queryByTestId('usage-original-file')).not.toBeInTheDocument()
    expect(screen.getByTestId('usage-original')).not.toHaveTextContent('已取消')
    expect(screen.getByTestId('usage-original')).not.toHaveTextContent('在线')

    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    const file = await screen.findByTestId('usage-original-file')
    expect(file).toHaveTextContent('在线')
    expect(within(screen.getByTestId('usage-original')).getByTestId('usage-original-file')).toHaveTextContent(
      digestB.slice(0, 12),
    )
  })

  it('keeps digest verification available and states the range when the journal lists no matching file', async () => {
    const digest = 'd'.repeat(64)
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs/event?')) {
        return jsonResponse({
          journal: {
            files: [{ rel: 'other.json', digest: 'e'.repeat(64), status: 'online' }],
            gaps: [],
          },
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    render(
      <UsageOriginal
        project="demo"
        issue="42"
        recordEventId="evt-demo"
        recordDigest={digest}
        recordRel="usage.json"
        factFile="session.jsonl"
        factLine={7}
      />,
    )
    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    const noMatch = await screen.findByTestId('usage-original-no-match')
    expect(noMatch).toHaveTextContent('日志摘要未列出匹配的原件')
    expect(noMatch).toHaveTextContent('可定位范围')
    expect(noMatch).toHaveTextContent('项目 demo')
    expect(noMatch).toHaveTextContent('原件事件 evt-demo')
    expect(noMatch).toHaveTextContent('事实引用 session.jsonl:7')
    expect(
      screen.getByRole('button', { name: '按记录摘要核对并下载原件' }),
    ).toBeInTheDocument()
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: '加载原件信息…' })).not.toBeInTheDocument(),
    )
  })
})
