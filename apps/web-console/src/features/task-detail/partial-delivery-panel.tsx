import type { PartialDelivery } from '@/lib/wire-fields'

/**
 * Compact partial-delivery panel. After the merge it states that the source
 * Issue stays open, the requirement is not finished, and the remaining work
 * can be continued with the next-round action; before the delivery lands
 * (decision recorded, PR not yet merged) the same claim stays prospective.
 * The deferred declared evidence names and the Lead-written remaining
 * acceptance work render verbatim — the remaining Markdown is plain
 * preformatted text, never a Markdown-rendered dependency.
 */
export function PartialDeliveryPanel({ partial, merged }: { partial: PartialDelivery; merged: boolean }) {
  return (
    <section
      className="flex flex-col gap-2 rounded-md border border-violet-300 bg-violet-50 p-3 text-sm text-violet-900 dark:border-violet-500/40 dark:bg-violet-500/10 dark:text-violet-200"
      aria-label="部分交付"
      data-testid="partial-delivery-panel"
    >
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <h3 className="font-semibold">部分交付</h3>
        <span className="text-xs font-medium text-violet-800 dark:text-violet-300">Lead 轮次 #{partial.turn_id}</span>
      </div>
      <p className="text-xs">
        {merged
          ? '本轮 PR 已合并，来源 Issue 保持打开：剩余验收事项仍由该 Issue 跟踪，不代表需求已完成。剩余事项可开始下一轮继续处理。'
          : '本轮已同意部分交付：PR 合并时将保持来源 Issue 打开，剩余事项继续在该 Issue 上跟踪。'}
      </p>
      {partial.deferred !== undefined && partial.deferred.length > 0 && (
        <div>
          <p className="text-xs font-medium">经人同意本轮不再要求的验收证据</p>
          <ul className="mt-1 space-y-1 text-xs">
            {partial.deferred.map((name, index) => (
              <li key={JSON.stringify([index, name])} className="wrap-anywhere">
                {name}
              </li>
            ))}
          </ul>
        </div>
      )}
      {partial.remaining !== undefined && (
        <div>
          <p className="text-xs font-medium">剩余验收事项</p>
          <pre className="wrap-anywhere mt-1 whitespace-pre-wrap rounded-md border border-violet-300/60 bg-background p-2 font-mono text-xs dark:border-violet-500/30">
            {partial.remaining}
          </pre>
        </div>
      )}
    </section>
  )
}
