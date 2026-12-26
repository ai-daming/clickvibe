import { afterEach, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ProjectPage from './components/ProjectPage'
import type { HistoryPageResponse, Item } from './api/types'
import { jsonResponse, makeItem } from './test/helpers'

// Issue #843: the 历史 / 全部 list scopes over GET /api/items/history —
// paged project history with evidence-backed terminal outcomes, dedup by
// project+issue id, scope-local search that can keep paging, partial
// 「已知历史」 coverage and failure paths that keep loaded records.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

function scopeOf(project = 'demo') {
  return { project } as never
}

function renderList(items: Item[], props: Record<string, unknown> = {}) {
  return render(
    <ProjectPage
      page="list"
      scope={scopeOf()}
      items={items}
      error={null}
      stale={false}
      loading={false}
      refresh={() => {}}
      openIssue={vi.fn()}
      {...props}
    />,
  )
}

function historyItem(id: string, patch: Partial<Item> = {}): Item {
  return makeItem({ issue: { id, title: `历史工单 ${id}`, body: '' }, status: '', pr: { id: '', branch: '', head: '', base: '' }, ...patch })
}

function page(items: Item[], next?: string, extra: Partial<HistoryPageResponse> = {}): HistoryPageResponse {
  return { items, next_cursor: next, ...extra }
}

it('keeps the default open scope untouched: no history request, status filter intact', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path.startsWith('/api/items/history')) throw new Error('history must not be fetched in the open scope')
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const open = makeItem({ issue: { id: '900', title: '开放工单', body: '' }, status: 'running' })
  const user = userEvent.setup()
  renderList([open])
  expect(screen.getByTestId('ops-item-demo-900')).toBeInTheDocument()
  // Scope control defaults to 开放.
  expect(screen.getByTestId('scope-open')).toHaveAttribute('aria-pressed', 'true')
  await user.click(screen.getByTestId('scope-history'))
  await waitFor(() => expect(fetchMock).toHaveBeenCalled())
  await user.click(screen.getByTestId('scope-open'))
  // Back on the open scope the open row is the only one rendered again.
  expect(screen.getByTestId('ops-item-demo-900')).toBeInTheDocument()
  expect(screen.queryByTestId('scope-history-note')).not.toBeInTheDocument()
})

it('loads history pages for the current project, shows terminal outcomes and filters other projects', async () => {
  const paths: string[] = []
  const fetchMock = vi.fn(async (path: string) => {
    paths.push(path)
    if (path === '/api/items/history?project=demo&cursor=') {
      return jsonResponse(
        page([
          historyItem('701', { outcome: 'delivered', status: 'closed' }),
          historyItem('702', { outcome: 'closed' }),
          historyItem('703', { outcome: 'cancelled' }),
          historyItem('704', { project: 'beta' }), // same run, foreign project: never shown
        ]),
      )
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  expect(await screen.findByTestId('ops-item-demo-701')).toBeInTheDocument()
  expect(fetchMock).toHaveBeenCalledWith('/api/items/history?project=demo&cursor=', expect.anything())
  expect(screen.queryByTestId('ops-item-beta-704')).not.toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-704')).not.toBeInTheDocument()
  const badgeText = (id: string) =>
    screen
      .getAllByTestId('status-badge')
      .find((node) => node.closest(`[data-testid="ops-item-demo-${id}"]`))!.textContent
  expect(badgeText('701')).toBe('已交付')
  expect(badgeText('702')).toBe('已关闭')
  expect(badgeText('703')).toBe('已取消')
})

it('pages through cursor continuations and deduplicates overlapping records in 历史', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([historyItem('801'), historyItem('802')], 'tok-2'))
    if (path === '/api/items/history?project=demo&cursor=tok-2')
      return jsonResponse(page([historyItem('802'), historyItem('803')]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await screen.findByTestId('ops-item-demo-801')
  expect(screen.getByTestId('history-more')).toBeInTheDocument()
  await user.click(screen.getByTestId('history-more'))
  expect(await screen.findByTestId('ops-item-demo-803')).toBeInTheDocument()
  expect(screen.getAllByTestId('issue-id').filter((n) => n.textContent === '#802')).toHaveLength(1)
  expect(screen.queryByTestId('history-more')).not.toBeInTheDocument()
})

it('merges 全部 from open and history deduplicated by project+issue id, open record preferred', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(
        page([
          historyItem('900', { issue: { id: '900', title: '历史副本 900', body: '' }, outcome: 'delivered' }),
          historyItem('901', { outcome: 'closed' }),
        ]),
      )
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const open = makeItem({ issue: { id: '900', title: '开放工单 900', body: '' }, status: 'running' })
  const user = userEvent.setup()
  renderList([open])
  await user.click(screen.getByTestId('scope-all'))
  await screen.findByTestId('ops-item-demo-901')
  const row = screen.getByTestId('ops-item-demo-900')
  expect(within(row).getByText('开放工单 900')).toBeInTheDocument()
  expect(screen.queryByText('历史副本 900')).not.toBeInTheDocument()
  // Exactly one row per issue id.
  expect(screen.getAllByTestId('ops-item-demo-900')).toHaveLength(1)
})

it('keeps loaded records and the cursor when a continuation fails, then continues after retry', async () => {
  let failSecond = true
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([historyItem('811')], 'tok-fail'))
    if (path === '/api/items/history?project=demo&cursor=tok-fail') {
      if (failSecond) return jsonResponse({ error: 'boom' }, 500)
      return jsonResponse(page([historyItem('812')]))
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await screen.findByTestId('ops-item-demo-811')
  await user.click(screen.getByTestId('history-more'))
  const alert = await screen.findByTestId('history-more-error')
  expect(alert).toHaveTextContent('已保留已加载的 1 条')
  // Records stay, no "empty" or "complete" conclusion.
  expect(screen.getByTestId('ops-item-demo-811')).toBeInTheDocument()
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
  failSecond = false
  await user.click(within(alert).getByRole('button', { name: '继续读取' }))
  expect(await screen.findByTestId('ops-item-demo-812')).toBeInTheDocument()
  expect(screen.queryByTestId('history-more-error')).not.toBeInTheDocument()
})

it('reports a failed first page with a working retry instead of an empty history', async () => {
  let fail = true
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=') {
      if (fail) return jsonResponse({ error: 'boom' }, 500)
      return jsonResponse(page([historyItem('821')]))
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  const alert = await screen.findByTestId('history-first-error')
  expect(alert).toHaveTextContent('读取历史工单失败')
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
  fail = false
  await user.click(within(alert).getByRole('button', { name: '重试' }))
  expect(await screen.findByTestId('ops-item-demo-821')).toBeInTheDocument()
})

it('marks partial source coverage as 已知历史 with the returned reason', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([historyItem('831')], undefined, { partial: true, reason: '早期归档未覆盖 2024 年' }))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  const note = await screen.findByTestId('history-partial')
  expect(note).toHaveTextContent('已知历史')
  expect(note).toHaveTextContent('早期归档未覆盖 2024 年')
  expect(screen.getByTestId('ops-item-demo-831')).toBeInTheDocument()
})

it('searches inside the selected scope and keeps paging to find more matches', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([historyItem('841', { issue: { id: '841', title: '导出 CSV', body: '' } })], 'tok-2'))
    if (path === '/api/items/history?project=demo&cursor=tok-2')
      return jsonResponse(page([historyItem('842', { issue: { id: '842', title: 'CSV 导出增强', body: '' } })]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await screen.findByTestId('ops-item-demo-841')
  await user.type(screen.getByRole('searchbox', { name: '搜索当前项目工单' }), 'csv')
  // Scope-local match only; the open scope has no rows here.
  expect(screen.getByTestId('ops-item-demo-841')).toBeInTheDocument()
  expect(screen.getByTestId('history-search-note')).toHaveTextContent('搜索只覆盖已加载的记录')
  await user.click(screen.getByTestId('history-more'))
  expect(await screen.findByTestId('ops-item-demo-842')).toBeInTheDocument()
  expect(screen.getAllByRole('button', { name: /CSV/ }).length).toBe(2)
})

it('opens a history issue and its team dialog from the row without execution actions', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(
        page([
          historyItem('851', {
            outcome: 'delivered',
            status: 'closed',
            progress: {
              stage: '已交付',
              pulse: '',
              needs_action: false,
              members: [{ role: 'worker', id: 'w1', state: 'idle' }],
            },
          }),
        ]),
      )
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const onOpen = vi.fn()
  const onOpenTeam = vi.fn()
  const user = userEvent.setup()
  renderList([], { onOpenIssue: onOpen, openIssue: onOpen, onOpenTeam })
  await user.click(screen.getByTestId('scope-history'))
  const row = await screen.findByTestId('ops-item-demo-851')
  // 讨论 and 团队 entrances stay available on the terminal row.
  await user.click(within(row).getByTestId('open-issue'))
  expect(onOpen).toHaveBeenCalledWith('demo', '851')
  await user.click(within(row).getByTestId('open-team'))
  expect(onOpenTeam).toHaveBeenCalledWith('demo', '851')
  // No execution control is rendered from the row.
  expect(within(row).queryByRole('button', { name: /批准|取消|暂停/ })).not.toBeInTheDocument()
})

it('merges 全部 so an open host record carrying a history outcome keeps the terminal badge and no execution entry', async () => {
  const open = makeItem({ issue: { id: '842', title: '开放中的 842', body: '' } })
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(
        page([
          historyItem('842', { outcome: 'cancelled' }),
          historyItem('843', { outcome: 'delivered' }),
        ]),
      )
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([open])
  await user.click(screen.getByTestId('scope-all'))
  // Same project+number appears exactly once, with the history record's
  // verified terminal outcome winning the badge.
  const merged = await screen.findByTestId('ops-item-demo-842')
  expect(screen.getAllByTestId('ops-item-demo-842').length).toBe(1)
  expect(within(merged).getByTestId('status-badge')).toHaveTextContent('已取消')
  expect(within(merged).queryByRole('button', { name: /批准|取消|暂停/ })).not.toBeInTheDocument()
  const delivered = screen.getByTestId('ops-item-demo-843')
  expect(within(delivered).getByTestId('status-badge')).toHaveTextContent('已交付')
})

it('keeps the 已知历史 note when a later page reports complete coverage', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([historyItem('860')], 'c1', { partial: true, reason: '来源仅保留近 90 天' }))
    if (path === '/api/items/history?project=demo&cursor=c1')
      return jsonResponse(page([historyItem('861')], undefined, { partial: false, reason: '' }))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await screen.findByTestId('ops-item-demo-860')
  expect(screen.getByTestId('history-partial')).toHaveTextContent('来源仅保留近 90 天')
  await user.click(screen.getByTestId('history-more'))
  expect(await screen.findByTestId('ops-item-demo-861')).toBeInTheDocument()
  // A complete later page must not clear the earlier partial report.
  expect(screen.getByTestId('history-partial')).toHaveTextContent('来源仅保留近 90 天')
})

it('discards a late history response from the previous project after switching projects', async () => {
  let resolveDemo: ((r: Response) => void) | null = null
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return new Promise<Response>((resolve) => {
        resolveDemo = resolve
      })
    if (path === '/api/items/history?project=other&cursor=')
      return jsonResponse(page([{ ...historyItem('900'), project: 'other' }]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  const view = renderList([])
  await user.click(screen.getByTestId('scope-history'))
  // Switch the current project before the demo response arrives.
  view.rerender(
    <ProjectPage
      page="list"
      scope={scopeOf('other')}
      items={[]}
      error={null}
      stale={false}
      loading={false}
      refresh={() => {}}
      openIssue={vi.fn()}
    />,
  )
  const otherRow = await screen.findByTestId('ops-item-other-900')
  resolveDemo!(jsonResponse(page([historyItem('850')])))
  await new Promise((resolve) => setTimeout(resolve, 20))
  // The superseded response never renders the old project's records.
  expect(screen.queryByTestId('ops-item-demo-850')).not.toBeInTheDocument()
  expect(otherRow).toBeInTheDocument()
})

// #843 acceptance gap 2: an empty first batch or an unmatched search never
// reads as complete while a cursor remains or the source reported partial
// coverage; and a failed open read in 全部 keeps the verified history with
// the failure reason visible.
it('does not conclude 暂无历史工单 when the first batch is empty but a cursor remains', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=') return jsonResponse(page([], 'tok-2'))
    if (path === '/api/items/history?project=demo&cursor=tok-2')
      return jsonResponse(page([historyItem('871')]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  const note = await screen.findByText('已加载的范围内暂无工单，可继续加载更多历史。')
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
  expect(screen.getByTestId('history-more')).toBeInTheDocument()
  await user.click(screen.getByTestId('history-more'))
  expect(await screen.findByTestId('ops-item-demo-871')).toBeInTheDocument()
  expect(note).not.toBeInTheDocument()
})

it('does not conclude 没有匹配的工单 on an unmatched search while more pages remain', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([historyItem('872', { issue: { id: '872', title: '导出 CSV', body: '' } })], 'tok-2'))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await screen.findByTestId('ops-item-demo-872')
  await user.type(screen.getByRole('searchbox', { name: '搜索当前项目工单' }), '不存在的标题')
  expect(await screen.findByText('已加载的范围内没有匹配的工单，可继续加载更多后再查找。')).toBeInTheDocument()
  expect(screen.queryByText('没有匹配的工单')).not.toBeInTheDocument()
  // Paging stays available to find matches beyond the loaded range.
  expect(screen.getByTestId('history-search-note')).toBeInTheDocument()
  expect(screen.getByTestId('history-more')).toBeInTheDocument()
})

it('does not conclude completeness on partial coverage even with no matches and no cursor', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([], undefined, { partial: true, reason: '来源仅保留近 90 天' }))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await screen.findByTestId('history-partial')
  expect(await screen.findByText(/已知历史范围内暂无工单；来源仅部分覆盖/)).toBeInTheDocument()
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
})

it('keeps verified history and shows the failure reason when the open read fails in 全部', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([historyItem('873', { outcome: 'closed' })]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([], { error: '开放列表读取超时', stale: true })
  await user.click(screen.getByTestId('scope-all'))
  await screen.findByTestId('ops-item-demo-873')
  const alert = screen.getByTestId('all-open-error')
  expect(alert).toHaveTextContent('开放工单刷新失败')
  expect(alert).toHaveTextContent('开放列表读取超时')
  // The verified history record stays fully visible.
  expect(screen.getByTestId('ops-item-demo-873')).toBeInTheDocument()
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
  expect(screen.queryByText('没有匹配的工单')).not.toBeInTheDocument()
})

it('shows no complete-sounding empty wording when the open read fails with zero loaded rows in 全部', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(page([]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([], { error: '开放列表读取超时', stale: false })
  await user.click(screen.getByTestId('scope-all'))
  const alert = await screen.findByTestId('all-open-error')
  expect(alert).toHaveTextContent('开放工单读取失败')
  expect(alert).toHaveTextContent('开放列表读取超时')
  // The failure notice stands alone; the list must not claim an empty result.
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
  expect(screen.queryByText('没有匹配的工单')).not.toBeInTheDocument()
})

// Issue #977: the 历史 scope's outcome filter (已交付 / 已关闭 / 已取消) over
// GET /api/items/history?outcome=…, with clearing back to all terminal states,
// server-side skipping of unmatched pages, late-response isolation across
// filter switches, scope-local search under a filter, and detail entries.

it('filters 历史 by each outcome and clears back to all terminal states', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=')
      return jsonResponse(
        page([
          historyItem('911', { outcome: 'delivered', status: 'closed' }),
          historyItem('912', { outcome: 'closed' }),
          historyItem('913', { outcome: 'cancelled' }),
        ]),
      )
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return jsonResponse(page([historyItem('911', { outcome: 'delivered', status: 'closed' })]))
    if (path === '/api/items/history?project=demo&cursor=&outcome=closed')
      return jsonResponse(page([historyItem('912', { outcome: 'closed' })]))
    if (path === '/api/items/history?project=demo&cursor=&outcome=cancelled')
      return jsonResponse(page([historyItem('913', { outcome: 'cancelled' })]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await screen.findByTestId('ops-item-demo-911')
  const select = screen.getByTestId('history-outcome-filter')
  // 已交付
  await user.selectOptions(select, 'delivered')
  expect(await screen.findByTestId('ops-item-demo-911')).toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-912')).not.toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-913')).not.toBeInTheDocument()
  // 已关闭
  await user.selectOptions(select, 'closed')
  expect(await screen.findByTestId('ops-item-demo-912')).toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-911')).not.toBeInTheDocument()
  // 已取消
  await user.selectOptions(select, 'cancelled')
  expect(await screen.findByTestId('ops-item-demo-913')).toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-912')).not.toBeInTheDocument()
  // 清除筛选：all three states again.
  await user.selectOptions(select, '')
  expect(await screen.findByTestId('ops-item-demo-911')).toBeInTheDocument()
  expect(screen.getByTestId('ops-item-demo-912')).toBeInTheDocument()
  expect(screen.getByTestId('ops-item-demo-913')).toBeInTheDocument()
  expect(screen.getAllByTestId('ops-item-demo-911')).toHaveLength(1)
})

it('surfaces matches directly under the final HTTP contract, appending only matching records without duplicates', async () => {
  const requested: string[] = []
  const fetchMock = vi.fn(async (path: string) => {
    requested.push(path)
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      // The server already scanned past the unmatched pages: the first
      // filtered read returns matching records plus a continuation cursor.
      return jsonResponse(page([historyItem('921', { outcome: 'delivered', status: 'closed' })], 'tok-922'))
    if (path === '/api/items/history?project=demo&cursor=tok-922&outcome=delivered')
      return jsonResponse(page([historyItem('922', { outcome: 'delivered', status: 'closed' })]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  // The matched delivered record appears without any manual paging.
  expect(await screen.findByTestId('ops-item-demo-921')).toBeInTheDocument()
  expect(screen.queryByTestId('history-more-error')).not.toBeInTheDocument()
  await user.click(screen.getByTestId('history-more'))
  expect(await screen.findByTestId('ops-item-demo-922')).toBeInTheDocument()
  // Continuation reuses the server's cursor and carries the active filter.
  expect(requested).toContain('/api/items/history?project=demo&cursor=tok-922&outcome=delivered')
  // Each matching record appears exactly once.
  expect(screen.getAllByTestId('ops-item-demo-921')).toHaveLength(1)
  expect(screen.getAllByTestId('ops-item-demo-922')).toHaveLength(1)
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
})

it('discards a late filtered response from the previous project after switching projects', async () => {
  let resolveDelivered: ((r: Response) => void) | null = null
  const paths: string[] = []
  const fetchMock = vi.fn(async (path: string) => {
    paths.push(path)
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return new Promise<Response>((resolve) => {
        resolveDelivered = resolve
      })
    if (path === '/api/items/history?project=other&cursor=&outcome=delivered')
      return jsonResponse(page([{ ...historyItem('963', { outcome: 'delivered', status: 'closed' }), project: 'other' }]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const onOpen = vi.fn()
  const user = userEvent.setup()
  const view = renderList([], { openIssue: onOpen })
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  // Switch the current project before the demo response arrives.
  view.rerender(
    <ProjectPage
      page="list"
      scope={scopeOf('other')}
      items={[]}
      error={null}
      stale={false}
      loading={false}
      refresh={() => {}}
      openIssue={onOpen}
    />,
  )
  const otherRow = await screen.findByTestId('ops-item-other-963')
  // The new project's read keeps the active outcome filter.
  expect(paths).toContain('/api/items/history?project=other&cursor=&outcome=delivered')
  resolveDelivered!(jsonResponse(page([historyItem('952', { outcome: 'delivered', status: 'closed' })])))
  await new Promise((resolve) => setTimeout(resolve, 20))
  // The superseded filtered response never renders the old project's records;
  // the current project's detail entry targets the right issue.
  expect(screen.queryByTestId('ops-item-demo-952')).not.toBeInTheDocument()
  expect(otherRow).toBeInTheDocument()
  // The kept row survives the superseded response; its detail entry targets
  // the current project's issue.
  const keptRow = screen.getByTestId('ops-item-other-963')
  await user.click(within(keptRow).getByTestId('open-issue'))
  expect(onOpen).toHaveBeenCalledWith('other', '963')
})

it('distinguishes failure, partial coverage and truly empty wording under an active filter', async () => {
  let failFirst = true
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=cancelled') {
      if (failFirst) return jsonResponse({ error: '扫描中断' }, 500)
      return jsonResponse(page([], undefined, { partial: true, reason: '来源仅保留近 90 天' }))
    }
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered') return jsonResponse(page([]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  // First filtered read fails: the alert names the cause, no empty wording.
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'cancelled')
  const alert = await screen.findByTestId('history-first-error')
  expect(alert).toHaveTextContent('读取历史工单失败')
  // The client normalizes a 500 body into the generic service-error message.
  expect(alert).toHaveTextContent('服务出现内部错误')
  expect(screen.queryByText('暂无历史工单')).not.toBeInTheDocument()
  // Partial source coverage under the same filter: the note stays specific.
  failFirst = false
  await user.click(within(alert).getByRole('button', { name: '重试' }))
  const note = await screen.findByTestId('history-partial')
  expect(note).toHaveTextContent('已知历史')
  expect(note).toHaveTextContent('来源仅保留近 90 天')
  expect(await screen.findByText('已知历史范围内暂无工单；来源仅部分覆盖，未列出的记录不可见。')).toBeInTheDocument()
  // A completely empty matching set without cursor or partiality reads as
  // plainly empty, distinct from the two cases above.
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  expect(await screen.findByText('暂无历史工单')).toBeInTheDocument()
  expect(screen.queryByTestId('history-first-error')).not.toBeInTheDocument()
  expect(screen.queryByTestId('history-partial')).not.toBeInTheDocument()
})

it('discards a late response from the previous outcome filter after switching filters', async () => {
  let resolveDelivered: ((r: Response) => void) | null = null
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return new Promise<Response>((resolve) => {
        resolveDelivered = resolve
      })
    if (path === '/api/items/history?project=demo&cursor=&outcome=closed')
      return jsonResponse(page([historyItem('931', { outcome: 'closed' })]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  // Switch to 已关闭 before the delivered response arrives.
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'closed')
  const closedRow = await screen.findByTestId('ops-item-demo-931')
  resolveDelivered!(jsonResponse(page([historyItem('932', { outcome: 'delivered' })])))
  await new Promise((resolve) => setTimeout(resolve, 20))
  // The superseded delivered response never renders.
  expect(screen.queryByTestId('ops-item-demo-932')).not.toBeInTheDocument()
  expect(closedRow).toBeInTheDocument()
})

it('searches under an active outcome filter over the loaded matching records only', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=cancelled')
      return jsonResponse(
        page([
          historyItem('941', { outcome: 'cancelled', issue: { id: '941', title: '导出 CSV', body: '' } }),
          historyItem('942', { outcome: 'delivered', issue: { id: '942', title: 'CSV 导出增强', body: '' } }),
        ]),
      )
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'cancelled')
  await screen.findByTestId('ops-item-demo-941')
  await user.type(screen.getByRole('searchbox', { name: '搜索当前项目工单' }), 'csv')
  // Only the cancelled CSV record matches; the delivered one stays out.
  expect(screen.getByTestId('ops-item-demo-941')).toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-942')).not.toBeInTheDocument()
})

it('keeps a detail entry correct for a filtered history record', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return jsonResponse(page([historyItem('951', { outcome: 'delivered', status: 'closed' })]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const onOpen = vi.fn()
  const user = userEvent.setup()
  renderList([], { openIssue: onOpen })
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  const row = await screen.findByTestId('ops-item-demo-951')
  await user.click(within(row).getByTestId('open-issue'))
  expect(onOpen).toHaveBeenCalledWith('demo', '951')
})

it('keeps filtered records visible on a continuation failure and continues after retry', async () => {
  let fail = true
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return jsonResponse(page([historyItem('961', { outcome: 'delivered', status: 'closed' })], 'tok-fail'))
    if (path === '/api/items/history?project=demo&cursor=tok-fail&outcome=delivered') {
      if (fail) return jsonResponse({ error: 'boom' }, 500)
      return jsonResponse(page([historyItem('962', { outcome: 'delivered', status: 'closed' })]))
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  await screen.findByTestId('ops-item-demo-961')
  await user.click(screen.getByTestId('history-more'))
  const alert = await screen.findByTestId('history-more-error')
  expect(alert).toHaveTextContent('已保留已加载的 1 条')
  expect(screen.getByTestId('ops-item-demo-961')).toBeInTheDocument()
  fail = false
  await user.click(within(alert).getByRole('button', { name: '继续读取' }))
  expect(await screen.findByTestId('ops-item-demo-962')).toBeInTheDocument()
})
