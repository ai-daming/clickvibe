import { useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import ProjectPage from './components/ProjectPage'
import type { ProjectScope } from './components/ProjectNav'
import type { Item } from './api/types'
import { makeItem } from './test/helpers'

// Issue #844 rework regressions for the project entry: the graph stays on
// the 工单列表 page with the shared workspace team dialog (opening another
// node's team keeps the selection), and ProjectPage keeps its hook order
// stable across page switches — the list/search memos run above the page
// early-returns, so switching to 项目配置 no longer remounts or crashes.

afterEach(() => {
  vi.restoreAllMocks()
})

function item(id: string): Item {
  return makeItem({
    issue: { id, title: `工单 ${id}`, body: '' },
    status: 'running',
  })
}

function scope(): ProjectScope {
  return {
    project: 'demo',
    info: null,
    read: { error: null, loaded: true, loading: false, returned: ['demo'] },
    select: vi.fn(),
    retry: vi.fn(),
  } as unknown as ProjectScope
}

const base = {
  scope: scope(),
  items: [item('1'), item('2')],
  error: null,
  stale: false,
  loading: false,
  refresh: vi.fn(),
  openIssue: vi.fn(),
}

// #1135: the list/graph view belongs to the 工单列表 route, so the fixture
// owns the view state exactly like the real route contract does (toggle is a
// controlled view report, not internal ProjectPage state).
function GraphFixture(props: Partial<React.ComponentProps<typeof ProjectPage>>) {
  const [view, setView] = useState<'list' | 'graph'>('list')
  return <ProjectPage {...base} page="list" view={view} onViewChange={setView} {...props} />
}

describe('ProjectPage dependency graph entry (#844 rework)', () => {
  it('opens the workspace team dialog from a node card without moving the selection', () => {
    const onOpenTeam = vi.fn()
    render(<GraphFixture onOpenTeam={onOpenTeam} />)
    fireEvent.click(screen.getByTestId('project-toggle-graph'))
    expect(screen.getByTestId('dependency-graph')).toBeTruthy()
    fireEvent.click(screen.getByTestId('graph-node-demo#1'))
    expect(screen.getByTestId('detail-id').textContent).toContain('1')
    fireEvent.click(screen.getByTestId('node-team-button-demo#2'))
    // The shared workspace dialog is targeted at node 2; the selection stays 1.
    expect(onOpenTeam).toHaveBeenCalledWith('demo', '2')
    expect(screen.getByTestId('detail-id').textContent).toContain('1')
  })

  it('switching from the list page to 项目配置 does not violate hook order', () => {
    const { rerender } = render(<GraphFixture />)
    expect(screen.getByTestId('project-toggle-graph')).toBeTruthy()
    // ProjectPage mounts once across page switches; a hook-count change
    // between renders would throw "Rendered more hooks than during the
    // previous render" here.
    rerender(<GraphFixture page="config" />)
    expect(screen.getByTestId('project-config')).toBeTruthy()
    rerender(<GraphFixture page="list" />)
    fireEvent.click(screen.getByTestId('project-toggle-graph'))
    awaitWait()
    expect(screen.getByTestId('dependency-graph')).toBeTruthy()
  })
})

function awaitWait() {
  // No async work in this component; a microtask tick keeps the toggle's
  // re-render deterministic.
  return waitFor(() => expect(screen.getByTestId('project-toggle-graph')).toBeTruthy())
}
