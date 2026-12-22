import type { OpsViewProps } from './contracts'

// Placeholder for the 存储与回收 view (issue #628 downstream wave): GET
// /api/storage with no-store, 30s auto refresh + manual refresh, growth
// trend, reclaim records and the always-visible capacity alerts. No data
// wiring yet.
export default function OpsStorage(_props: OpsViewProps) {
  return (
    <section aria-label="存储与回收">
      <h2 className="text-base font-semibold">存储与回收</h2>
      <p className="mt-2 text-sm text-inkMuted">
        展示存储增长趋势、回收记录与醒目的容量告警。
      </p>
      <p className="mt-1 text-sm text-inkMuted">该视图正在建设中。</p>
    </section>
  )
}
