import type { RuntimeProjectTask } from './runtimeModel'
import { projectTaskTotals } from './runtimeModel'

export default function ProjectTaskOverview(
  { rows, incomplete = false }: { rows?: RuntimeProjectTask[]; incomplete?: boolean },
) {
  const totals = rows && !incomplete ? projectTaskTotals(rows) : undefined
  return (
    <section aria-label="项目任务概况" className="space-y-2">
      <h3 className="text-sm font-semibold">项目任务概况</h3>
      {rows === undefined ? (
        <p className="text-sm text-inkMuted" data-testid="project-tasks-missing">
          {incomplete
            ? '项目任务概况数据异常，当前无法统计各项目的工单。'
            : '项目任务概况数据未返回，当前无法统计各项目的工单。'}
        </p>
      ) : !rows.length ? (
        <p
          className="text-sm text-inkMuted"
          data-testid={incomplete ? 'project-tasks-invalid' : 'project-tasks-empty'}
        >
          {incomplete
            ? '项目任务概况数据异常，当前无法统计各项目的工单。'
            : '暂无已配置项目。'}
        </p>
      ) : (
        <table data-testid="project-tasks" className="w-full max-w-xl text-sm">
          <thead>
            <tr className="text-left text-xs text-inkMuted">
              <th scope="col" className="py-1 pr-3 font-medium">项目</th>
              <th scope="col" className="py-1 pr-3 font-medium">执行中</th>
              <th scope="col" className="py-1 pr-3 font-medium">待领取</th>
              <th scope="col" className="py-1 pr-3 font-medium">等待依赖</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((row) => (
              <tr key={row.project} data-testid="project-task-row" className="border-t border-line">
                <th scope="row" className="py-1 pr-3 text-left font-normal break-all">{row.project}</th>
                <td data-testid="project-task-running" className="py-1 pr-3 tabular-nums">
                  {row.running === undefined ? (
                    <span className="flex flex-col">
                      <span data-testid="project-task-running-unknown">—</span>
                      <span data-testid="project-task-running-error" className="text-xs text-danger">
                        缺少 {row.project} 的执行中工单数。
                      </span>
                    </span>
                  ) : row.running}
                </td>
                <td className="py-1 pr-3 tabular-nums">
                  {row.available === undefined ? (
                    <span className="flex flex-col">
                      <span data-testid="project-task-available-unknown">—</span>
                      <span data-testid="project-task-available-error" className="text-xs text-danger">
                        {row.availableError ?? `缺少 ${row.project} 的排队待领取工单数。`}
                      </span>
                    </span>
                  ) : row.available}
                </td>
                <td className="py-1 pr-3 tabular-nums">
                  {row.waitingDependencies === undefined ? (
                    <span className="flex flex-col">
                      <span aria-label="未知">—</span>
                      <span className="break-all text-xs text-danger">
                        {row.project}：{row.waitingDependenciesError ?? '缺少等待依赖工单数。'}
                      </span>
                    </span>
                  ) : row.waitingDependencies}
                </td>
              </tr>
            ))}
          </tbody>
          <tfoot>
            <tr data-testid="project-task-total" className="border-t border-line font-medium">
              <th scope="row" className="py-1 pr-3 text-left">合计</th>
              <td data-testid="project-task-total-running" className="py-1 pr-3 tabular-nums">
                {totals?.running ?? '—'}
              </td>
              <td data-testid="project-task-total-available" className="py-1 pr-3 tabular-nums">
                {totals?.available ?? '—'}
              </td>
              <td className="py-1 pr-3 tabular-nums">
                {totals?.waitingDependencies ?? '—'}
              </td>
            </tr>
          </tfoot>
        </table>
      )}
      {incomplete && rows !== undefined && rows.length > 0 && (
        <p className="text-xs text-danger" data-testid="project-tasks-incomplete">
          部分项目行无法识别、重复或缺失，合计不含这些项目，不是完整合计；详见上方错误提示。
        </p>
      )}
    </section>
  )
}
