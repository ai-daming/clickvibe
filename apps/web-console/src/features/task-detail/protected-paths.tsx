import { useQueryClient } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'
import { type ApiFailure, asApiFailure, describeControlFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { fetchApprovalPaths, readApprovalPathsPreview, taskDetailKey } from './task-detail-api'
import type { ApprovalPaths, TaskDetailData } from './task-detail-model'

export function ProtectedPathsEvidence({ detail, snapshotFresh }: { detail: TaskDetailData; snapshotFresh: boolean }) {
  const sessionId = useSessionStore((state) => state.sessionId)
  const ready = useSessionStore((state) => state.phase === 'ready')
  const attention = detail.attention
  if (
    !ready ||
    detail.state !== 'ready_to_merge' ||
    attention?.kind !== 'ready_to_merge' ||
    attention.status !== 'open' ||
    attention.task_id !== detail.id ||
    !Number.isSafeInteger(attention.revision) ||
    attention.revision <= 0 ||
    attention.revision > detail.revision
  )
    return null

  const preview = readApprovalPathsPreview(attention.protected_paths)
  if (preview === null) return null

  // Reset the optional read when its approval context changes or the detail
  // is revalidating. The preview remains part of the cached approval card.
  return (
    <ProtectedPathsSection
      key={JSON.stringify([sessionId, detail.id, detail.revision, attention.id, attention.revision, snapshotFresh])}
      detail={detail}
      revision={attention.revision}
      sessionId={sessionId}
      preview={preview}
      canRead={snapshotFresh && preview.paths.length < preview.total}
    />
  )
}

type ReadState = { kind: 'idle' | 'loading' } | { kind: 'error'; message: string } | { kind: 'loaded'; paths: string[] }

function ProtectedPathsSection({
  detail,
  revision,
  sessionId,
  preview,
  canRead,
}: {
  detail: TaskDetailData
  revision: number
  sessionId: number
  preview: ApprovalPaths
  canRead: boolean
}) {
  const cache = useQueryClient()
  const activeRead = useRef<AbortController | null>(null)
  const [read, setRead] = useState<ReadState>({ kind: 'idle' })
  useEffect(() => () => activeRead.current?.abort(), [])

  async function load() {
    // The cookie is browser-owned. Only apply evidence in this mount's
    // ready session and while it still shows the current approval snapshot.
    const isCurrent = () => {
      const current = useSessionStore.getState()
      const query = cache.getQueryState<TaskDetailData>(taskDetailKey(detail.id))
      return (
        current.phase === 'ready' &&
        current.sessionId === sessionId &&
        query?.status === 'success' &&
        query.fetchStatus === 'idle' &&
        !query.isInvalidated &&
        query.data === detail
      )
    }
    if (!canRead || activeRead.current !== null || !isCurrent()) return

    const controller = new AbortController()
    activeRead.current = controller
    setRead({ kind: 'loading' })
    try {
      const full = await fetchApprovalPaths(detail.id, revision, undefined, controller.signal)
      if (full.total !== preview.total || !preview.paths.every((path, i) => path === full.paths[i])) {
        throw {
          kind: 'malformed',
          status: 200,
          message: 'The saved list did not match this approval preview.',
        } satisfies ApiFailure
      }
      if (!controller.signal.aborted && isCurrent()) setRead({ kind: 'loaded', paths: full.paths })
    } catch (cause) {
      if (!controller.signal.aborted && isCurrent()) {
        const message = describeControlFailure('Loading saved protected paths', asApiFailure(cause))
        setRead({ kind: 'error', message })
      }
    } finally {
      activeRead.current = null
    }
  }

  const paths = read.kind === 'loaded' ? read.paths : preview.paths
  return (
    <section aria-label="Protected paths" data-testid="protected-paths" className="mt-2 min-w-0 text-xs">
      <h3 className="font-medium">Protected paths ({preview.total})</h3>
      {paths.length < preview.total && (
        <p className="mt-1">
          Showing {paths.length} of {preview.total} matched paths.
        </p>
      )}
      {paths.length > 0 && (
        <ul className="mt-1 max-h-48 list-disc space-y-0.5 overflow-y-auto pl-4">
          {paths.map((path, index) => (
            // Redaction can make distinct paths identical.
            <li key={`${index}:${path}`}>
              <code className="wrap-anywhere whitespace-break-spaces">{path}</code>
            </li>
          ))}
        </ul>
      )}
      {read.kind === 'error' && (
        <p role="status" className="wrap-anywhere mt-1">
          {read.message}
        </p>
      )}
      {read.kind === 'loading' && (
        <p role="status" className="mt-1">
          Loading saved protected paths…
        </p>
      )}
      {canRead && read.kind !== 'loaded' && (
        <button
          type="button"
          className="mt-1.5 min-h-8 rounded-md border border-current px-2 font-medium hover:bg-accent disabled:opacity-50"
          disabled={read.kind === 'loading'}
          onClick={() => void load()}
        >
          {read.kind === 'error' ? 'Retry loading paths' : 'Read full saved list'}
        </button>
      )}
    </section>
  )
}
