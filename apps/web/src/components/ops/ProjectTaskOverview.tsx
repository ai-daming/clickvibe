import type { RuntimeProjectTask } from './runtimeModel'
import { projectTaskTotals } from './runtimeModel'

// Issue #982: the「项目任务概况」table at the top of「Runner 与 Team」. One
// row per configured project with its running and queued-available counts,
// and a totals footer. Unknown counts render as "—" (never as 0); a
// per-project availability diagnostic is shown in that cell, and a column
// with any unknown cell shows "—" instead of a partial total.
export default function ProjectTaskOverview({ rows }: { rows?: RuntimeProjectTask[] }) {
  return (
    <section aria-label="项目任务概况" className="space-y-2">
      <h3 className="text-sm font-semibold">项目任务概况</h3>
      {rows === undefined ? (
        <p className="text-sm text-inkMuted" data-testid="project-tasks-missing">
          项目任务概况数据未返回，当前无法统计各项目的执行中和排队待领取工单。
        </p>
      ) : !rows.length ? (
        <p className="text-sm text-inkMuted" data-testid="project-tasks-empty">
          暂无已配置项目。
        </p>
      ) : (
        <table data-testid="project-tasks" className="w-full max-w-xl text-sm">
          <thead>
            <tr className="text-left text-xs text-inkMuted">
              <th scope="col" className="py-1 pr-3 font-medium">项目</th>
              <th scope="col" className="py-1 pr-3 font-medium">执行中</th>
              <th scope="col" className="py-1 pr-3 font-medium">排队待领取</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((row) => (
              <tr key={row.project} data-testid="project-task-row" className="border-t border-line">
                <th scope="row" className="py-1 pr-3 text-left font-normal break-all">{row.project}</th>
                <td data-testid="project-task-running" className="py-1 pr-3 tabular-nums">
                  {row.running === undefined ? '—' : row.running}
                </td>
                <td className="py-1 pr-3 tabular-nums">
                  {row.available === undefined ? (
                    <span className="flex flex-col">
                      <span data-testid="project-task-available-unknown">—</span>
                      {row.availableError && (
                        <span data-testid="project-task-available-error" className="text-xs text-danger">
                          {row.availableError}
                        </span>
                      )}
                    </span>
                  ) : row.available}
                </td>
              </tr>
            ))}
          </tbody>
          <tfoot>
            {(() => {
              const totals = projectTaskTotals(rows)
              return (
                <tr data-testid="project-task-total" className="border-t border-line font-medium">
                  <th scope="row" className="py-1 pr-3 text-left">合计</th>
                  <td data-testid="project-task-total-running" className="py-1 pr-3 tabular-nums">
                    {totals.running === undefined ? '—' : totals.running}
                  </td>
                  <td data-testid="project-task-total-available" className="py-1 pr-3 tabular-nums">
                    {totals.available === undefined ? '—' : totals.available}
                  </td>
                </tr>
              )
            })()}
          </tfoot>
        </table>
      )}
    </section>
  )
}
