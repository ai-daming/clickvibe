import type { OpsViewProps } from './contracts'

// Placeholder for the 运行态 view (issue #628 downstream wave): GET
// /api/status with no-store, 10s auto refresh + manual refresh, runner
// capacity, active leases, merge queue and channel health. No data wiring
// yet.
export default function OpsRuntime(_props: OpsViewProps) {
  return (
    <section aria-label="运行态">
      <h2 className="text-base font-semibold">运行态</h2>
      <p className="mt-2 text-sm text-inkMuted">
        展示项目配置摘要、Runner 容量、活跃租约、合并队列与渠道健康。
      </p>
      <p className="mt-1 text-sm text-inkMuted">该视图正在建设中。</p>
    </section>
  )
}
