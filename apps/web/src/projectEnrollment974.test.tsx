import { afterEach, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ProjectPage from './components/ProjectPage'
import type { HistoryPageResponse, Item } from './api/types'
import { jsonResponse, makeItem } from './test/helpers'

// Issue #974: the project issue list (开放/历史/全部 and search) drops rows
// the server flagged with pre_enrollment — created at or before the
// project's verified enrollment boundary — on the shared /api/items
// payload. Every other consumer of the same read keeps the original facts:
// the dependency graph renders the flagged row too, and the history scope
// keeps paging through a page whose loaded records are all flagged (the
// server's next_cursor is preserved on annotation-only pages).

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

it('the dependency graph keeps the original facts: flagged rows render as nodes', async () => {
  const user = userEvent.setup()
  renderList([openItem('old', true), openItem('new')])
  await user.click(screen.getByTestId('project-toggle-graph'))
  expect(screen.getByTestId('dependency-graph')).toBeInTheDocument()
  // The pre-enrollment issue stays a graph node — the boundary is a list
  // rule, never a dependency or detail rule.
  expect(screen.getByTestId('graph-node-demo#old')).toBeInTheDocument()
  expect(screen.getByTestId('graph-node-demo#new')).toBeInTheDocument()
})

it('TodoPage over the shared items keeps the flagged row visible', async () => {
  const user = userEvent.setup()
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
