import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import ProjectTaskOverview from './ProjectTaskOverview'
import { normalizeStatus, projectTaskTotals } from './runtimeModel'

// Issue #982: per-project running / queued-available counts at the top of
// 「Runner 与 Team」, with a totals footer. Unknown counts are never shown
// as 0; a column with any unknown cell has no complete total.

afterEach(cleanup)

// Issue acceptance example: 甲/乙/丙 running 4/2/1, available 12/5/0 —
// totals 7 and 17; after 甲 moves one issue from queued to running the
// same rows read 5/11 with totals 8 and 16.
const EXAMPLE = [
  { project: '甲', running: 4, available: 12 },
  { project: '乙', running: 2, available: 5 },
  { project: '丙', running: 1, available: 0 },
]

describe('ProjectTaskOverview', () => {
  it('renders one row per configured project with real zeros and complete totals', () => {
    render(<ProjectTaskOverview rows={EXAMPLE} />)
    const table = screen.getByTestId('project-tasks')
    const rows = screen.getAllByTestId('project-task-row')
    expect(rows).toHaveLength(3)
    expect(rows[0]).toHaveTextContent('甲')
    expect(rows[0]).toHaveTextContent('4')
    expect(rows[0]).toHaveTextContent('12')
    expect(rows[2]).toHaveTextContent('0')
    const total = screen.getByTestId('project-task-total')
    expect(total).toHaveTextContent('7')
    expect(total).toHaveTextContent('17')
    expect(table).toHaveTextContent('合计')
  })

  it('moves a queued issue to running after a refresh: 甲 4/12 → 5/11, totals 7/17 → 8/16', () => {
    const { rerender } = render(<ProjectTaskOverview rows={EXAMPLE} />)
    expect(screen.getByTestId('project-task-total')).toHaveTextContent('7')
    expect(screen.getByTestId('project-task-total')).toHaveTextContent('17')
    rerender(<ProjectTaskOverview rows={[
      { project: '甲', running: 5, available: 11 },
      { project: '乙', running: 2, available: 5 },
      { project: '丙', running: 1, available: 0 },
    ]} />)
    expect(screen.getAllByTestId('project-task-row')[0]).toHaveTextContent('5')
    expect(screen.getAllByTestId('project-task-row')[0]).toHaveTextContent('11')
    expect(screen.getByTestId('project-task-total')).toHaveTextContent('8')
    expect(screen.getByTestId('project-task-total')).toHaveTextContent('16')
  })

  it('marks an unknown availability cell with the server diagnostic and keeps totals honest', () => {
    render(<ProjectTaskOverview rows={[
      { project: '甲', running: 4, available: 12 },
      { project: '乙', running: 2, available: undefined, availableError: '可用工单读取失败' },
    ]} />)
    expect(screen.getAllByTestId('project-task-available-unknown')).toHaveLength(1)
    expect(screen.getByTestId('project-task-available-error')).toHaveTextContent('可用工单读取失败')
    // The affected cell is "—", not 0; the available total is incomplete so
    // it also shows "—" while the running total stays complete.
    expect(screen.getByTestId('project-task-total-running')).toHaveTextContent('6')
    expect(screen.getByTestId('project-task-total-available')).toHaveTextContent('—')
    expect(screen.getByTestId('project-task-total-available')).not.toHaveTextContent('17')
  })

  it('shows an unknown running count as — and drops only the running total', () => {
    render(<ProjectTaskOverview rows={[
      { project: '甲', running: 4, available: 12 },
      { project: '乙', available: 5 },
    ]} />)
    expect(screen.getByTestId('project-task-total-running')).toHaveTextContent('—')
    expect(screen.getByTestId('project-task-total-available')).toHaveTextContent('17')
  })

  it('distinguishes a missing project_tasks field from an empty project set', () => {
    const { rerender } = render(<ProjectTaskOverview rows={undefined} />)
    expect(screen.getByTestId('project-tasks-missing')).toHaveTextContent('数据未返回')
    expect(screen.queryByTestId('project-tasks')).not.toBeInTheDocument()
    rerender(<ProjectTaskOverview rows={[]} />)
    expect(screen.getByTestId('project-tasks-empty')).toHaveTextContent('暂无已配置项目')
    expect(screen.queryByTestId('project-tasks-missing')).not.toBeInTheDocument()
  })
})

describe('normalizeStatus project_tasks', () => {
  it('keeps the overview unknown when the plain endpoint omits project_tasks', () => {
    const status = normalizeStatus({ runners: [], teams: [], projects: [], channels: {} })
    expect(status).not.toBeNull()
    expect(status?.project_tasks).toBeUndefined()
  })

  it('reads a valid opt-in list including explicit zeros', () => {
    const status = normalizeStatus({
      runners: [], teams: [], projects: [], channels: {},
      project_tasks: [
        { project: '甲', running: 4, available: 12 },
        { project: '丙', running: 1, available: 0 },
      ],
    })
    expect(status?.project_tasks).toEqual([
      { project: '甲', running: 4, available: 12, availableError: undefined },
      { project: '丙', running: 1, available: 0, availableError: undefined },
    ])
    expect(projectTaskTotals(status?.project_tasks ?? [])).toEqual({ running: 5, available: 12 })
  })

  it('reports malformed rows and degrades only the affected cells to unknown', () => {
    const status = normalizeStatus({
      runners: [], teams: [], projects: [], channels: {},
      project_tasks: [
        { project: '甲', running: 4, available: 12 },
        { running: 2, available: 5 },
        { project: '乙', running: -1, available: 'many', available_error: '可用工单读取失败' },
      ],
    })
    expect(status?.project_tasks).toEqual([
      { project: '甲', running: 4, available: 12, availableError: undefined },
      { project: '乙', running: undefined, available: undefined, availableError: '可用工单读取失败' },
    ])
    expect(status?.problems?.project_tasks).toEqual([
      '项目任务概况第 2 行缺少有效项目标识',
      '项目 乙 的执行中工单数格式异常',
      '项目 乙 的排队待领取工单数格式异常',
    ])
    expect(projectTaskTotals(status?.project_tasks ?? [])).toEqual({ running: undefined, available: undefined })
  })
})
