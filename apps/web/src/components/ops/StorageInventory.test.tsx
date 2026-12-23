import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import { useState } from 'react'
import userEvent from '@testing-library/user-event'
import { StorageInventory } from './StorageInventory'
import type { StorageInventoryEntry, StorageInventoryGroup, StorageInventoryView } from '../../api/types'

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

  it('historical rows without scope keep their other fields and stay out of project filters', async () => {
    const user = userEvent.setup()
    renderView({
      inventory: inventory({
        groups: [
          { kind: 'cache', allocated_bytes: 3 * gib } as StorageInventoryGroup,
          { scope: { source: 'server', project: 'demo' }, kind: 'issue_archive', allocated_bytes: gib },
        ],
        entries: [
          { kind: 'cache', retention: 'unknown', reason: '',
            logical_bytes: null, stored_bytes: null, allocated_bytes: 3 * gib } as StorageInventoryEntry,
          { scope: { source: 'server', project: 'demo', issue: '643' }, kind: 'issue_archive',
            retention: 'permanent', reason: 'archived_issue_evidence',
            logical_bytes: 1024, stored_bytes: 576, allocated_bytes: gib },
        ],
      }),
    })
    // Full range: the scope-less historical rows are still listed, without
    // crashing on the missing scope, alongside the attributed rows.
    expect(within(groupTable()).getByText('范围未指定')).toBeInTheDocument()
    expect(within(entryTable()).getByText('范围未指定')).toBeInTheDocument()
    expect(within(groupTable()).getByText('Server 本机 · demo')).toBeInTheDocument()
    // The project selector gains no bogus empty-name option from them.
    const options = within(screen.getByLabelText('项目')).getAllByRole('option')
    expect(options.map((o) => o.textContent)).toEqual(['全部项目', 'demo', 'other'])
    // Filtering by a project must not admit the scope-less rows.
    await user.selectOptions(screen.getByLabelText('项目'), 'demo')
    expect(within(groupTable()).queryByText('范围未指定')).toBeNull()
    expect(within(entryTable()).queryByText('范围未指定')).toBeNull()
  })

  it('lockedProject with no current project admits no rows instead of all of them', () => {
    renderView({ project: '', lockedProject: true })
    expect(within(groupTable()).getByText('当前项目暂无可核实归属的分组占用。')).toBeInTheDocument()
    expect(within(entryTable()).getByText('当前项目暂无可核实归属的占用明细。共享缓存与系统占用不归入单个项目。')).toBeInTheDocument()
    expect(within(groupTable()).queryByText('Server 本机 · demo')).toBeNull()
  })

  it('growth text follows the sampling rule: single day or unknown span is not credible', () => {
    renderView({
      inventory: inventory({
        groups: [
          { scope: { source: 'server', project: 'demo' }, kind: 'issue_archive', allocated_bytes: gib,
            growth: { days_7: { measured_days: 1, bytes_per_day: 1024 }, days_30: { measured_days: 2, bytes_per_day: 2048 } } },
          { scope: { source: 'runner-1', project: 'demo' }, kind: 'workspace', allocated_bytes: gib,
            growth: { days_7: { measured_days: undefined, bytes_per_day: 512 } as never, days_30: { measured_days: 0, bytes_per_day: 256 } } },
        ],
        entries: [],
      }),
    })
    const groups = within(groupTable())
    // One measured day backs no daily average, even with a numeric rate.
    expect(groups.getByText('样本不足（实测 1 天）')).toBeInTheDocument()
    // Two measured days are enough; the rate is shown with its coverage.
    expect(groups.getByText('+2 KiB/天（实测 2 天）')).toBeInTheDocument()
    // A numeric rate without measured_days, and a zero-day window, are not credible.
    expect(groups.getAllByText('未知（样本不足，实测天数未知）').length).toBe(1)
    expect(groups.getByText('未知（样本不足，实测 0 天）')).toBeInTheDocument()
  })
})
