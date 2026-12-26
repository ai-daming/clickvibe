import { afterEach, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ProjectPage from './components/ProjectPage'
import type { HistoryPageResponse, Item } from './api/types'
import { jsonResponse, makeItem } from './test/helpers'

// Issue #978: the 历史 → 已交付 list must present the server's
// delivered-only order (final completed-delivery time, newest first)
// exactly as returned. The Web layer never reorders: these tests pin the
// user-visible order over HTTP fixtures whose ids or update times point
// the other way, and cover cross-page ties, continuation failure with
// retry, refresh with a newly delivered ticket, and the partial-coverage
// indication on the delivered-only read.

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

function delivered(id: string, patch: Partial<Item> = {}): Item {
  return makeItem({
    issue: { id, title: `已交付工单 ${id}`, body: '' },
    status: '',
    pr: { id: '', branch: '', head: '', base: '' },
    outcome: 'delivered',
    ...patch,
  })
}

function page(items: Item[], next?: string, extra: Partial<HistoryPageResponse> = {}): HistoryPageResponse {
  return { items, next_cursor: next, ...extra }
}

/** DOM order of the rendered 历史 rows for project demo. */
function rowOrder(): string[] {
  return Array.from(document.querySelectorAll('[data-testid^="ops-item-demo-"]')).map(
    (n) => n.getAttribute('data-testid')!.replace('ops-item-demo-', ''),
  )
}

it('已交付 keeps the server-returned delivered-only order even when ids and update times point the other way', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered') {
      // #701 was created first but delivered today; #702 was created later
      // (bigger id, later created_at), delivered yesterday, and has just
      // received a comment; #703 is the oldest delivery. Newest delivery
      // must render first despite all other signals pointing elsewhere.
      return jsonResponse(
        page([
          delivered('701', { issue: { id: '701', title: '已交付工单 701', body: '', created_at: '2025-05-01T00:00:00Z' } }),
          delivered('702', { issue: { id: '702', title: '已交付工单 702（刚收到新评论）', body: '', created_at: '2025-05-02T00:00:00Z' } }),
          delivered('703', { issue: { id: '703', title: '已交付工单 703', body: '', created_at: '2025-04-28T00:00:00Z' } }),
        ]),
      )
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  await screen.findByTestId('ops-item-demo-701')
  // The request carried the delivered filter and no client-side reordering
  // moved a record whose id or recent update implies a different position.
  expect(fetchMock).toHaveBeenCalledWith('/api/items/history?project=demo&cursor=&outcome=delivered', expect.anything())
  expect(rowOrder()).toEqual(['701', '702', '703'])
  for (const id of ['701', '702', '703']) {
    const badge = screen
      .getAllByTestId('status-badge')
      .find((node) => node.closest(`[data-testid="ops-item-demo-${id}"]`))!
    expect(badge.textContent).toBe('已交付')
  }
})

it('cross-page ties keep delivery order with no duplicates and no gaps while paging', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return jsonResponse(page([delivered('811'), delivered('812')], 'tok-2'))
    // #812 shares its delivery time with #813 across the page boundary and
    // is echoed once more at the head of the next page.
    if (path === '/api/items/history?project=demo&cursor=tok-2&outcome=delivered')
      return jsonResponse(page([delivered('812'), delivered('813'), delivered('814')]))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  await screen.findByTestId('ops-item-demo-811')
  await user.click(screen.getByTestId('history-more'))
  await screen.findByTestId('ops-item-demo-814')
  // Tie order is preserved across pages; the echoed #812 keeps exactly one
  // copy at its original position and no tied record is missing.
  expect(rowOrder()).toEqual(['811', '812', '813', '814'])
  expect(screen.getAllByTestId('ops-item-demo-812')).toHaveLength(1)
})

it('a failed delivered continuation keeps the loaded order and retry appends in the correct order', async () => {
  let failedOnce = false
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return jsonResponse(page([delivered('821'), delivered('822')], 'tok-2'))
    if (path === '/api/items/history?project=demo&cursor=tok-2&outcome=delivered') {
      if (!failedOnce) {
        failedOnce = true
        throw new Error('exit status 1')
      }
      return jsonResponse(page([delivered('823'), delivered('824')]))
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  await screen.findByTestId('ops-item-demo-821')
  await user.click(screen.getByTestId('history-more'))
  const alert = await screen.findByTestId('history-more-error')
  expect(alert.textContent).toContain('下一页历史读取失败，已保留已加载的 2 条')
  // The failed continuation keeps the already loaded delivered order.
  expect(rowOrder()).toEqual(['821', '822'])
  expect(screen.getByTestId('history-more')).toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: '继续读取' }))
  await screen.findByTestId('ops-item-demo-824')
  // The retried page appended behind the kept records in delivered order.
  expect(rowOrder()).toEqual(['821', '822', '823', '824'])
  expect(screen.queryByTestId('history-more-error')).not.toBeInTheDocument()
})

it('refresh on 已交付 reloads the first page and puts the newly delivered ticket first', async () => {
  let read = 0
  const fetchMock = vi.fn(async (path: string) => {
    if (path !== '/api/items/history?project=demo&cursor=&outcome=delivered') throw new Error('unexpected: ' + path)
    read++
    if (read === 1) return jsonResponse(page([delivered('831'), delivered('832')]))
    // While the list was open, #833 finished delivering: the refreshed
    // first page now leads with it.
    return jsonResponse(page([delivered('833'), delivered('831'), delivered('832')]))
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  await screen.findByTestId('ops-item-demo-831')
  expect(rowOrder()).toEqual(['831', '832'])
  await user.click(screen.getByRole('button', { name: '刷新' }))
  await waitFor(() => expect(rowOrder()).toEqual(['833', '831', '832']))
  expect(read).toBe(2)
})

it('the delivered-only read surfaces partial coverage instead of posing as complete history', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=&outcome=delivered')
      return jsonResponse(page([delivered('841')], '', { partial: true, reason: '归档来源仅覆盖最近 90 天' }))
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  await user.selectOptions(screen.getByTestId('history-outcome-filter'), 'delivered')
  await screen.findByTestId('ops-item-demo-841')
  const note = screen.getByTestId('history-partial')
  expect(note.textContent).toContain('已知历史')
  expect(note.textContent).toContain('归档来源仅覆盖最近 90 天')
  expect(rowOrder()).toEqual(['841'])
})
