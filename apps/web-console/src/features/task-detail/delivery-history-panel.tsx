import { ExternalLink } from 'lucide-react'
import type { DeliveryHistoryRound } from '@/lib/wire-fields'
import { formatTimestamp, httpsReviewLink } from './task-detail-model'

/**
 * Finished partial rounds of a continued task, oldest first: per round the
 * number, a link to its merged PR, the remaining acceptance work written at
 * the time, the evidence deferred then, and when it merged. Shown in every
 * state while the task carries a history — while the next round runs, after a
 * later merge, and in paused states — next to the current round's
 * partial-delivery panel. The remaining Markdown renders as plain
 * preformatted text, never a Markdown-rendered dependency.
 */
export function DeliveryHistoryPanel({ history }: { history: readonly DeliveryHistoryRound[] }) {
  return (
    <section
      className="flex flex-col gap-2 rounded-md border border-violet-300 bg-violet-50 p-3 text-sm text-violet-900 dark:border-violet-500/40 dark:bg-violet-500/10 dark:text-violet-200"
      aria-label="交付历史"
      data-testid="delivery-history-panel"
    >
      <h3 className="font-semibold">交付历史</h3>
      <p className="text-xs">本任务此前各轮已合并的部分交付记录，按先后顺序排列。</p>
      <ul className="flex min-w-0 flex-col gap-2">
        {history.map((round) => {
          const prLink = httpsReviewLink(round.pr_url)
          return (
            <li
              key={round.round}
              className="flex min-w-0 flex-col gap-1 text-xs"
              data-testid="delivery-history-round"
              data-round={round.round}
            >
              <div className="flex min-w-0 flex-wrap items-center gap-2">
                <span className="font-medium">第 {round.round} 轮</span>
                {prLink !== undefined ? (
                  <a
                    href={prLink}
                    target="_blank"
                    rel="noreferrer"
                    className="inline-flex items-center gap-0.5 text-primary hover:underline"
                    data-testid="delivery-history-pr-link"
                    data-round={round.round}
                  >
                    PR #{round.pr_number}
                    <ExternalLink aria-hidden className="size-3" />
                  </a>
                ) : (
                  <span>PR #{round.pr_number}</span>
                )}
                <span>合并于 {formatTimestamp(round.merged_at)}</span>
              </div>
              {round.deferred !== undefined && round.deferred.length > 0 && (
                <div>
                  <p className="font-medium">经人同意本轮不再要求的验收证据</p>
                  <ul className="mt-1 space-y-1">
                    {round.deferred.map((name, index) => (
                      <li key={JSON.stringify([index, name])} className="wrap-anywhere">
                        {name}
                      </li>
                    ))}
                  </ul>
                </div>
              )}
              {round.remaining !== undefined && (
                <div>
                  <p className="font-medium">剩余验收事项</p>
                  <pre className="wrap-anywhere mt-1 whitespace-pre-wrap rounded-md border border-violet-300/60 bg-background p-2 font-mono text-xs dark:border-violet-500/30">
                    {round.remaining}
                  </pre>
                </div>
              )}
            </li>
          )
        })}
      </ul>
    </section>
  )
}
