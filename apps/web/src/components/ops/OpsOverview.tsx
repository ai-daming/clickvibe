import type { OpsViewProps } from './contracts'

// Placeholder for the 工单总览 view (issue #628 downstream wave): filter
// items by project, show status and redacted stall reasons, jump into the
// workspace via onOpenIssue. No data wiring yet.
export default function OpsOverview(_props: OpsViewProps) {
  return (
    <section aria-label="工单总览">
      <h2 className="text-base font-semibold">工单总览</h2>
      <p className="mt-2 text-sm text-inkMuted">
        按项目筛选工单、查看状态与脱敏停滞原因摘要，并可跳转至需求工作台。
      </p>
      <p className="mt-1 text-sm text-inkMuted">该视图正在建设中。</p>
    </section>
  )
}
