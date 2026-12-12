import { BellRing } from 'lucide-react'
import { needsAttention, retryAttentionRecovery, useCockpitStore } from '@/features/cockpit/event-cache'
import {
  AttentionRecoveryNotice,
  byRecentUpdate,
  failureMessage,
  TaskList,
  TasksErrorCard,
} from '@/features/cockpit/task-bits'
import { useTasks } from '@/features/cockpit/use-tasks'
import { RecommendationsLink } from './worker-recommendations'

/**
 * `/attention`: the focused view over the same shared tasks query — every
 * task whose state means an open human decision, newest first.
 */
export function AttentionPage() {
  const query = useTasks()
  const attentions = query.data?.attentions
  const recoveryFailures = useCockpitStore((state) => state.attentionRecoveryFailures)
  const recoveryBusy = useCockpitStore((state) => state.attentionRecoveryBusy)
  const attention = (query.data?.tasks ?? []).filter((task) => needsAttention(task, attentions)).sort(byRecentUpdate)

  return (
    <div className="mx-auto w-full max-w-3xl p-4 sm:p-6" data-testid="attention-page">
      <div className="mb-4 flex min-w-0 items-center gap-2">
        <BellRing aria-hidden className="size-5 shrink-0 text-primary" />
        <h1 className="text-lg font-semibold">Attention</h1>
        <RecommendationsLink />
      </div>

      {query.isPending && query.error === null ? (
        <p className="mb-4 text-sm text-muted-foreground" data-testid="attention-loading">
          Loading attention queue…
        </p>
      ) : query.error !== null ? (
        <TasksErrorCard
          message={failureMessage(query.error)}
          onRetry={() => void query.refetch()}
          testId="attention-error"
        />
      ) : attention.length === 0 ? (
        <p className="text-sm text-muted-foreground" data-testid="attention-empty">
          No tasks are waiting on a human decision right now.
        </p>
      ) : (
        <TaskList tasks={attention} attentions={attentions} />
      )}
      <AttentionRecoveryNotice
        failures={recoveryFailures}
        busy={recoveryBusy}
        onRetry={() => retryAttentionRecovery()}
      />
    </div>
  )
}
