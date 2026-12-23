import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import { useState } from 'react'
import userEvent from '@testing-library/user-event'
import { StorageInventory } from './StorageInventory'
import type { StorageInventoryView } from '../../api/types'

// StorageInventory attribution tests (issue #850): the system view keeps a
// project filter separate from the full-range group totals, and the project
// page (lockedProject) shows only verifiably attributable rows — shared
// caches and system-wide usage are never attributed to a single project.

const gib = 1024 ** 3

function inventory(overrides: Partial<StorageInventoryView> = {}): StorageInventoryView {
  return {
    at: '2025-06-02T10:00:00+08:00',
    stale: false,
    truncated: false,
    groups: [
      { scope: { source: 'server', project: 'demo' }, kind: 'issue_archive', allocated_bytes: gib },
      // Shared runner build cache: no project, must never count for a project.
      { scope: { source: 'runner-1' }, kind: 'cache', allocated_bytes: 2 * gib },
      { scope: { source: 'runner-1', project: 'demo' }, kind: 'workspace', allocated_bytes: 4 * gib },
    ],
    entries: [
      { scope: { source: 'server', project: 'demo', issue: '643' }, kind: 'issue_archive',
        retention: 'permanent', reason: 'archived_issue_evidence',
        logical_bytes: 1024, stored_bytes: 576, allocated_bytes: gib },
      // Same shared cache exposed as an entry without a project.
      { scope: { source: 'runner-1' }, kind: 'cache', retention: 'rebuildable',
        reason: 'runner_go_build_cache', logical_bytes: null, stored_bytes: 2 * gib,
        allocated_bytes: 2 * gib },
    ],
    ...overrides,
  }
}

function renderView(over: {
  inventory?: StorageInventoryView
  project?: string
  lockedProject?: boolean
  onProjectChange?: (p: string) => void
} = {}) {
  const onProjectChange = over.onProjectChange ?? vi.fn()
  const onOpenIssue = vi.fn()
  const initial = 'inventory' in over ? over.inventory : inventory()
  function Harness() {
    const [project, setProject] = useState(over.project ?? '')
    return (
      <StorageInventory
        inventory={initial}
        projects={['demo', 'other']}
        project={project}
        lockedProject={over.lockedProject}
        onProjectChange={setProject}
        onOpenIssue={onOpenIssue}
      />
    )
  }
  render(<Harness />)
  return { onProjectChange, onOpenIssue }
}

function groupTable() {
  return screen.getByRole('group', { name: '分组实占' })
}

function entryTable() {
  return screen.getByRole('group', { name: '最大工单及其他占用明细' })
}

afterEach(() => vi.restoreAllMocks())

describe('StorageInventory attribution', () => {
  it('system view lists shared cache under its machine scope, not under any project', () => {
    renderView()
    const groups = within(groupTable())
    expect(groups.getByText('runner-1')).toBeInTheDocument()
    expect(groups.getByText('Server 本机 · demo')).toBeInTheDocument()
  })

  it('filtering by project hides shared cache rows but keeps full-range totals wording', async () => {
    renderView({ project: 'demo' })
    const user = userEvent.setup()
    expect(screen.getByText(/已按项目 demo 筛选/)).toBeInTheDocument()
    const groups = within(groupTable())
    // Shared cache (no project) is not shown as a project row.
    expect(groups.queryByText('runner-1')).toBeNull()
    expect(groups.getByText('Server 本机 · demo')).toBeInTheDocument()
    // The selector still allows switching back to the full range.
    await user.selectOptions(screen.getByLabelText('项目'), '')
    expect(screen.queryByText(/已按项目 demo 筛选/)).toBeNull()
    expect(within(groupTable()).getByText('runner-1')).toBeInTheDocument()
  })

  it('lockedProject hides the selector and shows only verifiable project rows', () => {
    renderView({ project: 'demo', lockedProject: true })
    expect(screen.getByRole('heading', { name: '当前项目占用明细' })).toBeInTheDocument()
    expect(screen.queryByLabelText('项目')).toBeNull()
    expect(screen.getByText(/仅显示可核实归属到项目 demo 的占用/)).toBeInTheDocument()
    const entries = within(entryTable())
    expect(entries.getByText('Server 本机 · demo #643')).toBeInTheDocument()
    // Shared cache entry without a project is not attributed here.
    expect(entries.queryByText('runner-1')).toBeNull()
    expect(within(groupTable()).queryByText('runner-1')).toBeNull()
  })

  it('lockedProject empty state explains that shared usage is not project-attributable', () => {
    renderView({
      project: 'other',
      lockedProject: true,
      inventory: inventory({
        groups: [{ scope: { source: 'runner-1' }, kind: 'cache', allocated_bytes: 2 * gib }],
        entries: [{ scope: { source: 'runner-1' }, kind: 'cache', retention: 'rebuildable',
          reason: 'runner_go_build_cache', logical_bytes: null, stored_bytes: 2 * gib,
          allocated_bytes: 2 * gib }],
      }),
    })
    expect(within(groupTable()).getByText('当前项目暂无可核实归属的分组占用。')).toBeInTheDocument()
    expect(
      within(entryTable()).getByText(
        '当前项目暂无可核实归属的占用明细。共享缓存与系统占用不归入单个项目。',
      ),
    ).toBeInTheDocument()
  })

  it('lockedProject still opens the current project issues', async () => {
    const user = userEvent.setup()
    const { onOpenIssue } = renderView({ project: 'demo', lockedProject: true })
    await user.click(screen.getByRole('button', { name: '打开 demo #643' }))
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '643')
  })

  it('missing inventory shows the fallback text without fabricating numbers', () => {
    renderView({ inventory: undefined })
    expect(screen.getByText('当前接口未提供项目、类型和工单占用明细。')).toBeInTheDocument()
    expect(groupTable).toThrow()
  })
})
