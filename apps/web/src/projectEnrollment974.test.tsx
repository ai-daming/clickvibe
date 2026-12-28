import { afterEach, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ProjectPage from './components/ProjectPage'
import type { HistoryPageResponse, Item } from './api/types'
import { jsonResponse, makeItem } from './test/helpers'

// Issue #974: the project issue list (开放/历史/全部 and search) drops rows
// the server flagged with pre_enrollment — created at or before the
// project's verified enrollment boundary — on the shared /api/items
// payload. Every other consumer of the same read keeps the original facts:
// 待我处理 renders the flagged row too, and the history scope
// keeps paging through a page whose loaded records are all flagged (the
// server's next_cursor is preserved on annotation-only pages).
// Issue #1042: the dependency graph joins the list's boundary — flagged
// rows are not nodes and known refs to them stay out of the counts and
// entries, while a live wait on a flagged target keeps its 正在等待 entry;
// the history failure notice counts only eligible loaded records.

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

function openItem(id: string, pre = false): Item {
  return makeItem({
    issue: { id, title: `工单 ${id}`, body: '' },
    status: 'available',
    ...(pre ? { pre_enrollment: true } : {}),
  })
}

function historyRow(id: string, pre = false): Item {
  return makeItem({
    issue: { id, title: `历史工单 ${id}`, body: '' },
    status: 'closed',
    outcome: 'closed',
    ...(pre ? { pre_enrollment: true } : {}),
  })
}

function page(items: Item[], next?: string, extra: Partial<HistoryPageResponse> = {}): HistoryPageResponse {
  return { items, next_cursor: next, ...extra }
}

// Issue #1042: the graph follows the list's enrollment boundary — a mixed
// scope hides the flagged row entirely (no node, no edge, no dependency
// count or entry), while a live wait on it still shows via the detail's
// 正在等待 entry.
it('the dependency graph hides flagged rows and their known refs; the live wait stays visible', async () => {
  const user = userEvent.setup()
  const visible = {
    ...openItem('new'),
    blocked_by: ['demo#old'],
    waiting_for: ['demo#old'],
  }
  renderList([openItem('old', true), visible])
  await user.click(screen.getByTestId('project-toggle-graph'))
  expect(screen.getByTestId('dependency-graph')).toBeInTheDocument()
  // The flagged issue is not a node and the boundary is a graph rule here.
  expect(screen.queryByTestId('graph-node-demo#old')).not.toBeInTheDocument()
  expect(screen.getByTestId('graph-node-demo#new')).toBeInTheDocument()
  await user.click(screen.getByTestId('graph-node-demo#new'))
  // The known ref to the flagged row is excluded from entries; only the
  // live wait on the hidden target remains, via the existing unconfirmed
  // entry with its 实际等待 label.
  expect(screen.getByTestId('detail-upstream').textContent).toContain('上游（1）')
  const un = screen.getByTestId('detail-unconfirmed-demo#old')
  expect(un.textContent).toContain('实际等待')
  // The live dependency wait on the hidden target stays queryable.
  expect(screen.getByTestId('detail-waiting').textContent).toContain('demo#old')
})

it('the dependency graph is empty when only flagged open rows exist', async () => {
  const user = userEvent.setup()
  renderList([openItem('old', true), openItem('old2', true)])
  await user.click(screen.getByTestId('project-toggle-graph'))
  expect(screen.getByTestId('dependency-graph').textContent).toContain('当前范围暂无开放工单')
})

it('hides pre-enrollment rows in the open scope without touching status options', async () => {
  const user = userEvent.setup()
  // The flagged row carries its own distinct status: if it ever leaked
  // into statusOptions it would add a selectable entry the list cannot show.
  const flagged = { ...openItem('old', true), status: 'paused' }
  renderList([flagged, openItem('new')])
  // The flagged row is not in the list.
  expect(screen.queryByTestId('ops-item-demo-old')).not.toBeInTheDocument()
  expect(screen.getByTestId('ops-item-demo-new')).toBeInTheDocument()
  // Status options are derived from the eligible rows only: the flagged
  // row's paused status contributes no option, so it can never be selected.
  const values = Array.from(screen.getByLabelText('状态筛选').querySelectorAll('option')).map((o) => o.value)
  expect(values).toContain('available')
  expect(values).not.toContain('paused')
  await user.selectOptions(screen.getByLabelText('状态筛选'), 'available')
  expect(screen.getByTestId('ops-item-demo-new')).toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-old')).not.toBeInTheDocument()
})

it('search over the open scope never resurrects a pre-enrollment row', async () => {
  const user = userEvent.setup()
  renderList([openItem('old', true), openItem('new')])
  await user.type(screen.getByLabelText('搜索当前项目工单'), '工单 old')
  expect(screen.queryByTestId('ops-item-demo-old')).not.toBeInTheDocument()
})

it('the 全部 scope drops flagged history records and keeps paging through an annotation-only page', async () => {
  const paths: string[] = []
  const fetchMock = vi.fn(async (path: string) => {
    paths.push(path)
    if (path === '/api/items/history?project=demo&cursor=') {
      // Every loaded record is pre-enrollment: the page renders empty for
      // the list but its next_cursor must survive so paging continues.
      return jsonResponse(page([historyRow('h1', true)], 'tok-2'))
    }
    if (path === '/api/items/history?project=demo&cursor=tok-2') {
      return jsonResponse(page([historyRow('h2')]))
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([openItem('old', true), openItem('new')])
  await user.click(screen.getByTestId('scope-all'))
  // Page 1 arrived flagged-only: nothing new is shown beyond the eligible
  // open row, but 加载更多历史 is offered.
  expect(await screen.findByTestId('history-more')).toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-h1')).not.toBeInTheDocument()
  expect(screen.getByTestId('ops-item-demo-new')).toBeInTheDocument()
  await user.click(screen.getByTestId('history-more'))
  // Page 2 crosses the boundary-annotated page and shows its eligible row.
  expect(await screen.findByTestId('ops-item-demo-h2')).toBeInTheDocument()
  expect(paths).toEqual(['/api/items/history?project=demo&cursor=', '/api/items/history?project=demo&cursor=tok-2'])
  // The flagged records never appear in any scope.
  expect(screen.queryByTestId('ops-item-demo-h1')).not.toBeInTheDocument()
  expect(screen.queryByTestId('ops-item-demo-old')).not.toBeInTheDocument()
})

// Issue #1042: rows without the flag keep the original graph facts — they
// are nodes and their known dependency edges count as before.
it('the dependency graph keeps unflagged rows and their edges intact', async () => {
  const user = userEvent.setup()
  const downstream = { ...openItem('new'), blocked_by: ['demo#base'] }
  renderList([openItem('base'), downstream])
  await user.click(screen.getByTestId('project-toggle-graph'))
  expect(screen.getByTestId('graph-node-demo#base')).toBeInTheDocument()
  expect(screen.getByTestId('graph-node-demo#new')).toBeInTheDocument()
  expect(screen.getByTestId('node-degrees-demo#new').textContent).toContain('↑1')
})

it('history next-page failure counts only eligible loaded rows (历史 scope)', async () => {
  const paths: string[] = []
  let fail = true
  const fetchMock = vi.fn(async (path: string) => {
    paths.push(path)
    if (path === '/api/items/history?project=demo&cursor=') {
      // Two flagged and one eligible record on the loaded page: the
      // failure notice must claim one kept record, not three.
      return jsonResponse(page([historyRow('h1', true), historyRow('h2', true), historyRow('h3')], 'tok-2'))
    }
    if (path === '/api/items/history?project=demo&cursor=tok-2') {
      if (fail) throw new Error('网络异常')
      return jsonResponse(page([historyRow('h4')]))
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([])
  await user.click(screen.getByTestId('scope-history'))
  expect(await screen.findByTestId('ops-item-demo-h3')).toBeInTheDocument()
  await user.click(screen.getByTestId('history-more'))
  const alert = await screen.findByTestId('history-more-error')
  expect(alert.textContent).toContain('已保留已加载的 1 条')
  expect(alert.textContent).toContain('网络异常')
  // Recovery continues from the preserved cursor: no re-fetch of page 1,
  // and the recovered record appears exactly once.
  fail = false
  await user.click(alert.querySelector('button')!)
  expect(await screen.findByTestId('ops-item-demo-h4')).toBeInTheDocument()
  expect(screen.getAllByTestId('ops-item-demo-h3')).toHaveLength(1)
  expect(paths).toEqual([
    '/api/items/history?project=demo&cursor=',
    '/api/items/history?project=demo&cursor=tok-2',
    '/api/items/history?project=demo&cursor=tok-2',
  ])
})

it('history next-page failure keeps zero records when the loaded page is all flagged (全部 scope)', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/items/history?project=demo&cursor=') {
      return jsonResponse(page([historyRow('h1', true), historyRow('h2', true)], 'tok-2'))
    }
    if (path === '/api/items/history?project=demo&cursor=tok-2') {
      throw new Error('网络异常')
    }
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  renderList([openItem('new')])
  await user.click(screen.getByTestId('scope-all'))
  expect(await screen.findByTestId('history-more')).toBeInTheDocument()
  await user.click(screen.getByTestId('history-more'))
  const alert = await screen.findByTestId('history-more-error')
  expect(alert.textContent).toContain('已保留已加载的 0 条')
  expect(alert.textContent).toContain('网络异常')
})

it('TodoPage over the shared items keeps the flagged row visible', async () => {
  render(
    <ProjectPage
      page="todo"
      scope={scopeOf()}
      // Todo rows come straight from the shared read; the conversation
      // question makes both rows pending todos, including the flagged one.
      items={[
        { ...openItem('old', true), status: 'running', question_id: 'q1' },
        { ...openItem('new'), status: 'running', question_id: 'q2' },
      ]}
      error={null}
      stale={false}
      loading={false}
      refresh={() => {}}
      openIssue={vi.fn()}
    />,
  )
  expect(screen.getByTestId('todo-row-demo-old')).toBeInTheDocument()
  expect(screen.getByTestId('todo-row-demo-new')).toBeInTheDocument()
})
