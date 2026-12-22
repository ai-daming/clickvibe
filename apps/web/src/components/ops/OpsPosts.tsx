import type { OpsViewProps } from './contracts'

// Placeholder for the 留言板 view (issue #628 downstream wave): GET
// /api/posts with keyword search, read-only. No data wiring yet.
export default function OpsPosts(_props: OpsViewProps) {
  return (
    <section aria-label="留言板">
      <h2 className="text-base font-semibold">留言板</h2>
      <p className="mt-2 text-sm text-inkMuted">按关键词检索并只读展示留言板内容。</p>
      <p className="mt-1 text-sm text-inkMuted">该视图正在建设中。</p>
    </section>
  )
}
