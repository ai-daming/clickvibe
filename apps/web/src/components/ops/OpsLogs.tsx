import type { OpsViewProps } from './contracts'

// Placeholder for the 原始日志 view (issue #628 downstream wave): GET
// /api/logs with project / issue / profile / kind / agent / session /
// since / limit filters, NDJSON export, artifact pin and the collaboration
// review replay. No data wiring yet.
export default function OpsLogs(_props: OpsViewProps) {
  return (
    <section aria-label="原始日志">
      <h2 className="text-base font-semibold">原始日志</h2>
      <p className="mt-2 text-sm text-inkMuted">
        按项目、Issue、Worker 档案、类型、Agent、session、起始时间与条数筛选日志，
        支持导出与协作复盘。
      </p>
      <p className="mt-1 text-sm text-inkMuted">该视图正在建设中。</p>
    </section>
  )
}
