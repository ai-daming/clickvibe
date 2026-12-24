import { apiPost } from '../api/client'
import { newClientRef } from '../lib/attachments'
import { conflictMessage } from '../lib/writeintent'

// The two buttons operate on one candidate. Workspace replaces this object
// on selection or candidate change, so a late result only touches its own ID.
export interface ApprovalProps {
  approveIntent: { current: string | null }
  actionBusy: boolean
  onActionBusyChange: (busy: boolean) => void
  onConflict: (message: string | null) => void
  onApprovalError: (message: string | null) => void
  onRefresh: () => void
}

type Props = ApprovalProps & { project: string; issue: string; head: string; waitId: string }

export default function ApproveButton({
  project, issue, head, waitId, actionBusy, onActionBusyChange, approveIntent, onConflict, onApprovalError, onRefresh,
}: Props) {
  async function approve() {
    if (actionBusy) return
    onActionBusyChange(true)
    onConflict(null)
    onApprovalError(null)
    try {
      approveIntent.current ??= newClientRef()
      await apiPost('/api/actions', {
        project, issue, head, action: 'approve', expected_status: 'approval', expected_wait_id: waitId, request_id: approveIntent.current,
      })
      approveIntent.current = null
      onRefresh()
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        onConflict(conflict)
        onRefresh()
      } else {
        onApprovalError(err instanceof Error ? err.message : '批准失败，请稍后重试')
      }
    } finally {
      onActionBusyChange(false)
    }
  }
  return (
    <button type="button" disabled={actionBusy} onClick={() => void approve()} className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
      批准交付
    </button>
  )
}
