import { AlertDialog } from '@base-ui/react/alert-dialog'
import { Menu } from '@base-ui/react/menu'
import { useQueryClient } from '@tanstack/react-query'
import { Activity, Ellipsis, TriangleAlert } from 'lucide-react'
import { useRef, useState } from 'react'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { drainNode, hardStopNode, scanNode, undrainNode } from '@/api/node-controls'
import { useNodeInfo } from '@/api/use-node-info'
import { ResyncRecoveryBadge } from '@/components/resync-recovery-badge'
import { Button } from '@/components/ui/button'
import { asApiFailure, describeControlFailure, isUncertainWrite } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { ThemeSelect } from '@/theme/theme-control'
import { isCurrentSession, refreshNodeInfo, useControlMutation } from './control-session'
import { useKnownCapacity } from './known-capacity'

const labels = {
  stage: 'Drain (stage)',
  task: 'Drain (task)',
  undrain: 'Undrain',
  scan: 'Scan',
  shutdown: 'Hard Stop',
}
type Action = keyof typeof labels

export function NodeToolbar() {
  const sessionId = useSessionStore((state) => state.sessionId)
  return <SessionToolbar key={sessionId} sessionId={sessionId} />
}

function SessionToolbar({ sessionId }: { sessionId: number }) {
  const token = useSessionStore((state) => state.token)
  const recovery = useSessionStore((state) => state.resync)
  const session = { sessionId, token }
  const { data } = useNodeInfo()
  const knownCapacity = useKnownCapacity(session, data)
  const cache = useQueryClient()
  const [outcome, setOutcome] = useState<{ error: boolean; text: string } | null>(null)
  const [confirming, setConfirming] = useState(false)
  const [stopping, setStopping] = useState(false)
  const cancel = useRef<HTMLButtonElement>(null)
  const more = useRef<HTMLButtonElement>(null)
  const { busy, start } = useControlMutation(session, ['node-controls'], async (token, action: Action) => {
    switch (action) {
      case 'stage':
      case 'task':
        return drainNode({ token }, action)
      case 'undrain':
        return undrainNode({ token })
      case 'scan':
        return scanNode({ token })
      case 'shutdown':
        return hardStopNode({ token })
    }
  })

  async function run(action: Action) {
    const pending = start(action)
    if (!pending) return
    setConfirming(false)
    setOutcome(null)
    try {
      const result = await pending
      if (!isCurrentSession(session)) return
      if ('draining' in result) {
        const capacity = result.draining ? 0 : knownCapacity
        if (capacity !== undefined && useSessionStore.getState().resync === null) {
          cache.setQueryData<NodeInfo>(
            NODE_INFO_KEY,
            (current) =>
              current && {
                ...current,
                draining: result.draining,
                drain_mode: result.drain_mode,
                slots: { ...current.slots, capacity },
              },
          )
        }
        void refreshNodeInfo(cache, session)
      }
      if (action === 'shutdown') setStopping(true)
      setOutcome({
        error: false,
        text:
          action === 'scan'
            ? 'Scan queued.'
            : action === 'shutdown'
              ? 'Hard Stop accepted.'
              : `${labels[action]} accepted.`,
      })
    } catch (cause) {
      if (!isCurrentSession(session)) return
      const failure = asApiFailure(cause, token ?? '')
      const uncertain = isUncertainWrite(failure)
      if (uncertain && (action === 'stage' || action === 'task' || action === 'undrain')) {
        void refreshNodeInfo(cache, session)
      }
      setOutcome({
        error: true,
        text: describeControlFailure(
          labels[action],
          failure,
          uncertain ? 'Check daemon state before trying again.' : '',
        ),
      })
    }
  }

  const disabled = busy || stopping || !data
  return (
    <section
      aria-label="Node controls"
      data-testid="node-toolbar"
      className="min-w-0 shrink-0 space-y-2 border-b bg-card px-3 py-2 sm:px-4"
    >
      <div className="flex min-w-0 flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
        <NodeMetrics node={data} />
        <span className="contents sm:hidden">
          <ResyncRecoveryBadge />
        </span>
      </div>
      {recovery && (
        <p
          role="status"
          data-testid="mobile-recovery-cause"
          className="wrap-anywhere text-xs text-muted-foreground sm:hidden"
        >
          {recovery.cause}
        </p>
      )}
      <div className="flex min-w-0 flex-wrap items-center gap-1.5">
        {data?.draining && (
          <Button
            variant="outline"
            className="max-sm:px-3"
            disabled={disabled}
            data-testid="node-undrain"
            onClick={() => void run('undrain')}
          >
            Undrain
          </Button>
        )}
        {data?.drain_mode !== 'stage' && (
          <Button
            variant="outline"
            className="max-sm:px-3"
            disabled={disabled}
            data-testid="node-drain-stage"
            onClick={() => void run('stage')}
          >
            Drain (stage)
          </Button>
        )}
        {data?.drain_mode !== 'task' && (
          <Button
            variant="outline"
            className="max-sm:px-3"
            disabled={disabled}
            data-testid="node-drain-task"
            onClick={() => void run('task')}
          >
            Drain (task)
          </Button>
        )}
        <Button
          variant="outline"
          className="max-sm:px-3"
          disabled={disabled}
          data-testid="node-scan"
          onClick={() => void run('scan')}
        >
          Scan
        </Button>
        <Menu.Root>
          <Menu.Trigger
            render={<Button variant="outline" size="icon" />}
            ref={more}
            disabled={disabled}
            aria-label="More node actions"
            data-testid="node-more-actions"
          >
            <Ellipsis aria-hidden className="size-4" />
          </Menu.Trigger>
          <Menu.Portal>
            <Menu.Positioner sideOffset={4} align="end" className="z-30">
              <Menu.Popup className="rounded-md border bg-card p-1 shadow-lg">
                <Menu.Item
                  className="flex min-h-10 cursor-pointer items-center rounded px-3 text-sm font-medium text-red-700 outline-none data-highlighted:bg-muted dark:text-red-400"
                  data-testid="node-hard-stop"
                  onClick={() => setConfirming(true)}
                >
                  Hard Stop
                </Menu.Item>
              </Menu.Popup>
            </Menu.Positioner>
          </Menu.Portal>
        </Menu.Root>
      </div>
      {/* Mobile-only theme control: the sidebar select is desktop-only, so
          signed-in mobile users reach it here on every section. */}
      <div className="sm:hidden">
        <ThemeSelect testId="theme-select-mobile" />
      </div>
      {outcome && (
        <p
          role={outcome.error ? 'alert' : 'status'}
          className="wrap-anywhere text-sm"
          data-testid="node-control-result"
        >
          {outcome.text}
        </p>
      )}
      <AlertDialog.Root open={confirming} onOpenChange={setConfirming}>
        <AlertDialog.Portal>
          <AlertDialog.Backdrop className="fixed inset-0 z-40 bg-black/50" />
          <AlertDialog.Popup
            initialFocus={cancel}
            finalFocus={more}
            className="fixed left-1/2 top-1/2 z-50 w-[calc(100%-2rem)] max-w-md -translate-x-1/2 -translate-y-1/2 rounded-lg border bg-card p-4 shadow-xl"
            data-testid="node-hard-stop-dialog"
          >
            <AlertDialog.Title className="text-lg font-semibold">Hard Stop node?</AlertDialog.Title>
            <AlertDialog.Description className="mt-2 text-sm text-muted-foreground">
              The daemon will shut down and send SIGKILL to running child processes.
            </AlertDialog.Description>
            <div className="mt-4 flex flex-wrap justify-end gap-2">
              <AlertDialog.Close render={<Button variant="outline" />} ref={cancel} data-testid="node-hard-stop-cancel">
                Cancel
              </AlertDialog.Close>
              <Button
                variant="destructive"
                disabled={disabled}
                onClick={() => void run('shutdown')}
                data-testid="node-hard-stop-confirm"
              >
                Confirm Hard Stop
              </Button>
            </div>
          </AlertDialog.Popup>
        </AlertDialog.Portal>
      </AlertDialog.Root>
    </section>
  )
}

function NodeMetrics({ node }: { node: NodeInfo | undefined }) {
  if (!node) return <span>Node status unavailable</span>
  return (
    <>
      <span
        className={
          node.healthy
            ? 'font-medium text-emerald-700 dark:text-emerald-400'
            : 'font-medium text-red-700 dark:text-red-400'
        }
      >
        {node.healthy ? 'Healthy' : 'Unhealthy'}
      </span>
      <span className="inline-flex items-center gap-1 tabular-nums" data-testid="header-slots">
        <Activity aria-hidden className="size-3.5" />
        {node.slots.used}/{node.slots.capacity} slots
      </span>
      <span data-testid="header-active-runners">{node.active_runners} active runners</span>
      <span
        data-testid="header-drain-state"
        className={node.draining ? 'font-semibold text-amber-800 dark:text-amber-400' : undefined}
      >
        {node.draining ? `Draining (${node.drain_mode || 'unknown mode'})` : 'Accepting tasks'}
      </span>
      {node.unattached_runners > 0 && (
        <span
          role="alert"
          data-testid="node-unattached-alert"
          className="inline-flex items-center gap-1 rounded-md border border-red-400 bg-red-100 px-2 py-1 font-semibold text-red-900 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300"
        >
          <TriangleAlert aria-hidden className="size-4 shrink-0" />
          {node.unattached_runners} unattached {node.unattached_runners === 1 ? 'runner' : 'runners'}
        </span>
      )}
    </>
  )
}
