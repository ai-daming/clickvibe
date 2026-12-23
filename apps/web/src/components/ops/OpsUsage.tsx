import { describeLocate } from './locate'
import type { OpsViewProps } from './contracts'

// OpsUsage — 模型用量 view, placeholder of wave 1 (issue #646 skeleton).
// File boundary: THIS file owns the usage entry. Its later implementation
// (compare usage/cost by time, project, issue, role, model, device and
// provider; show missing reports; drill down to a single attempt, failed
// switch and the original artifact) lives here or in files it imports —
// it must NOT duplicate the log list (reuse ../ops/LogList) and must not
// re-implement locate (reuse ./locate). Reads ride /api/logs prefixed
// usage queries agreed upstream; nothing is fetched in this wave.

export default function OpsUsage({ initialLocate }: OpsViewProps) {
  return (
    <section aria-label="模型用量" className="space-y-4">
      <h2 className="text-base font-semibold">模型用量</h2>
      {initialLocate && (
        <p className="text-sm text-inkMuted">定位参数：{describeLocate(initialLocate)}</p>
      )}
      <p className="text-sm text-inkMuted">
        用量与费用视图尚未实现；本页是后续用量视图的占位边界，定位参数已可从日志与工单入口带入。
      </p>
    </section>
  )
}
