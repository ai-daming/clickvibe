import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  indexArchive,
  loadArchiveRecords,
  looksLikeDigest,
  PrivateArchiveError,
  type PrivateArchiveRecord,
} from './privateArchiveModel'
import {
  RelatedArchiveSections,
  TargetArchiveRecord,
} from './PrivateArchiveRelatedView'
import { usageLocatorRangeText } from './usageModel'

// UsagePrivateArchive is the Web-private-conversation drill-down mounted by
// the usage view for one UsageDetail record (#646). It is deliberately
// independent of OpsUsage: it takes flat locator props and owns its own
// on-demand reads, failures, cancellation and stale-response isolation.
//
// - Only recordChannel === 'web' is read. Feishu private conversations keep
//   their original channel and are never expanded here; team records are not
//   part of the private archive at all. No wider visibility is attempted.
// - The target record is located by exact record_key inside the requested
//   Web conversation through the existing owner-only archive endpoint. The
//   server still enforces owner identity; every returned record is also
//   validated against scope.channel=web + scope.conversation here.
// - Related messages, decisions/receipts and attachment records are fetched
//   on demand by kind with the same cursor pagination. A failed, cancelled or
//   superseded load never leaves partial data presented as complete.
// - Attachment downloads are offered only when the conversation's loaded
//   archive actually holds the matching Attachment record (the same basis
//   server/intakearchive.go enforces); a digest mentioned by a call record is
//   not treated as download authorization by itself.

export interface UsagePrivateArchiveProps {
  recordChannel?: string
  recordConversation?: string
  recordKey?: string
  recordKind?: string
  callKind?: string
  project?: string
  issue?: string
  recordTime?: string
}

type LoadStatus = 'idle' | 'loading' | 'done' | 'error' | 'cancelled'

interface TargetState {
  locatorId: string
  status: LoadStatus
  record: PrivateArchiveRecord | null
  inspected: number
  error: string | null
}

interface RelatedState {
  locatorId: string
  status: LoadStatus
  records: PrivateArchiveRecord[]
  complete: boolean
  progress: number
  error: string | null
}

function emptyTarget(locatorId: string): TargetState {
  return { locatorId, status: 'idle', record: null, inspected: 0, error: null }
}

function emptyRelated(locatorId: string): RelatedState {
  return { locatorId, status: 'idle', records: [], complete: false, progress: 0, error: null }
}

function errorMessage(err: unknown): string {
  if (err instanceof PrivateArchiveError) return err.message
  return '读取私有归档失败，结果不完整且未显示任何内容。'
}

export default function UsagePrivateArchive(props: UsagePrivateArchiveProps) {
  const channel = (props.recordChannel ?? '').trim()
  const conversation = props.recordConversation ?? ''
  const key = props.recordKey ?? ''
  const recordKind = (props.recordKind ?? '').trim()
  const isWeb = channel === 'web'
  const usable = isWeb && conversation !== '' && key !== ''
  const locatorId = [channel, conversation, key].join('\u001f')
  const locatorRange = usageLocatorRangeText({
    project: props.project,
    issue: props.issue,
    recordChannel: channel,
    recordConversation: conversation,
    recordKey: key,
    recordKind,
    occurredAt: props.recordTime,
  })

  const targetGen = useRef(0)
  const relatedGen = useRef(0)
  const targetCtrl = useRef<AbortController | null>(null)
  const relatedCtrl = useRef<AbortController | null>(null)

  const [targetState, setTargetState] = useState<TargetState>(() => emptyTarget(locatorId))
  const [relatedState, setRelatedState] = useState<RelatedState>(() => emptyRelated(locatorId))

  // Scope change / unmount: old data, errors and in-flight requests die
  // immediately. The render-time locator gate below also prevents one frame
  // of the previous scope from appearing under new props.
  useEffect(() => {
    targetGen.current += 1
    relatedGen.current += 1
    targetCtrl.current?.abort()
    targetCtrl.current = null
    relatedCtrl.current?.abort()
    relatedCtrl.current = null
    setTargetState((prev) =>
      prev.locatorId === locatorId &&
      prev.status === 'idle' &&
      prev.record === null &&
      prev.inspected === 0 &&
      prev.error === null
        ? prev
        : emptyTarget(locatorId),
    )
    setRelatedState((prev) =>
      prev.locatorId === locatorId &&
      prev.status === 'idle' &&
      prev.records.length === 0 &&
      prev.progress === 0 &&
      prev.error === null
        ? prev
        : emptyRelated(locatorId),
    )
    return () => {
      targetGen.current += 1
      relatedGen.current += 1
      targetCtrl.current?.abort()
      targetCtrl.current = null
      relatedCtrl.current?.abort()
      relatedCtrl.current = null
    }
  }, [locatorId])

  const target = targetState.locatorId === locatorId ? targetState : emptyTarget(locatorId)
  const related = relatedState.locatorId === locatorId ? relatedState : emptyRelated(locatorId)

  const loadTarget = useCallback(async () => {
    if (!usable) return
    const mine = ++targetGen.current
    targetCtrl.current?.abort()
    const ctrl = new AbortController()
    targetCtrl.current = ctrl
    setTargetState({ locatorId, status: 'loading', record: null, inspected: 0, error: null })
    try {
      const res = await loadArchiveRecords(
        conversation,
        { kind: recordKind || undefined, key },
        ctrl.signal,
        (n) => {
          if (targetGen.current !== mine) return
          setTargetState((prev) =>
            prev.locatorId === locatorId && prev.status === 'loading'
              ? { ...prev, inspected: n }
              : prev,
          )
        },
      )
      if (targetGen.current !== mine) return
      setTargetState({
        locatorId,
        status: 'done',
        record: res.records[0] ?? null,
        inspected: res.inspected,
        error: null,
      })
    } catch (err) {
      if (targetGen.current !== mine) return
      if (err instanceof PrivateArchiveError && err.kind === 'cancelled') return
      setTargetState({
        locatorId,
        status: 'error',
        record: null,
        inspected: 0,
        error: errorMessage(err),
      })
    } finally {
      if (targetCtrl.current === ctrl) targetCtrl.current = null
    }
  }, [usable, locatorId, conversation, key, recordKind])

  const loadRelated = useCallback(async () => {
    if (!isWeb || conversation === '') return
    const mine = ++relatedGen.current
    relatedCtrl.current?.abort()
    const ctrl = new AbortController()
    relatedCtrl.current = ctrl
    setRelatedState({
      locatorId,
      status: 'loading',
      records: [],
      complete: false,
      progress: 0,
      error: null,
    })
    try {
      const kinds = ['message', 'decision', 'attachment'] as const
      const all: PrivateArchiveRecord[] = []
      let base = 0
      for (const kind of kinds) {
        const res = await loadArchiveRecords(conversation, { kind }, ctrl.signal, (n) => {
          if (relatedGen.current !== mine) return
          setRelatedState((prev) =>
            prev.locatorId === locatorId && prev.status === 'loading'
              ? { ...prev, progress: base + n }
              : prev,
          )
        })
        if (relatedGen.current !== mine) return
        all.push(...res.records)
        base = all.length
        setRelatedState((prev) =>
          prev.locatorId === locatorId && prev.status === 'loading'
            ? { ...prev, progress: base }
            : prev,
        )
      }
      if (relatedGen.current !== mine) return
      setRelatedState({
        locatorId,
        status: 'done',
        records: all,
        complete: true,
        progress: all.length,
        error: null,
      })
    } catch (err) {
      if (relatedGen.current !== mine) return
      if (err instanceof PrivateArchiveError && err.kind === 'cancelled') return
      setRelatedState({
        locatorId,
        status: 'error',
        records: [],
        complete: false,
        progress: 0,
        error: errorMessage(err),
      })
    } finally {
      if (relatedCtrl.current === ctrl) relatedCtrl.current = null
    }
  }, [isWeb, locatorId, conversation])

  const cancelTarget = useCallback(() => {
    targetGen.current += 1
    targetCtrl.current?.abort()
    targetCtrl.current = null
    setTargetState({ locatorId, status: 'cancelled', record: null, inspected: 0, error: null })
  }, [locatorId])

  const cancelRelated = useCallback(() => {
    relatedGen.current += 1
    relatedCtrl.current?.abort()
    relatedCtrl.current = null
    setRelatedState({
      locatorId,
      status: 'cancelled',
      records: [],
      complete: false,
      progress: 0,
      error: null,
    })
  }, [locatorId])

  // Once the target record is located, load the conversation's related
  // messages / decisions / attachments in the background (still only after
  // the user asked for the archive). A failed or cancelled related load
  // never clears the already located target and never claims completeness.
  useEffect(() => {
    if (!usable) return
    if (target.status === 'done' && target.record && related.status === 'idle') {
      void loadRelated()
    }
  }, [usable, target.status, target.record, related.status, loadRelated])

  const relatedIndex = useMemo(() => indexArchive(related.records), [related.records])
  const authorized = useMemo(() => {
    const out = new Map(relatedIndex.authorized)
    const rec = target.record
    if (rec && rec.kind === 'attachment' && looksLikeDigest(rec.attachment?.digest)) {
      if (!out.has(rec.attachment.digest)) out.set(rec.attachment.digest, rec)
    }
    return out
  }, [relatedIndex, target.record])

  const relatedReady = related.status === 'done' && related.complete
  const targetCall =
    target.status === 'done' && target.record?.kind === 'call' ? target.record.call ?? null : null

  if (!isWeb) {
    const note =
      channel === 'feishu'
        ? '飞书私聊保留原渠道：请回到原飞书私聊查看归档原始记录；Web 控制台不加载、不展开，也不扩大私有原文的可见范围。'
        : `仅 Web 私有会话可按需查看归档原文；当前记录渠道：${channel || '未标注'}，不扩大原始可见范围。`
    return (
      <section aria-label="私有会话归档" data-testid="private-archive" className="space-y-2">
        <h3 className="text-sm font-medium">私有会话归档原文</h3>
        <p className="text-xs text-inkMuted" data-testid="private-archive-channel-note">
          {note}
        </p>
        <p className="text-xs text-inkMuted" data-testid="private-archive-locator-range">
          可定位范围：{locatorRange}。
        </p>
      </section>
    )
  }

  if (!usable) {
    return (
      <section aria-label="私有会话归档" data-testid="private-archive" className="space-y-2">
        <h3 className="text-sm font-medium">私有会话归档原文</h3>
        <p className="text-xs text-inkMuted" data-testid="private-archive-locator-missing">
          该用量明细缺少 Web 私有会话或记录定位信息，无法读取归档原文。
        </p>
        <p className="text-xs text-inkMuted" data-testid="private-archive-locator-range">
          可定位范围：{locatorRange}。
        </p>
      </section>
    )
  }

  return (
    <section aria-label="私有会话归档" data-testid="private-archive" className="space-y-2">
      <h3 className="text-sm font-medium">私有会话归档原文</h3>
      <p className="text-xs text-inkMuted" data-testid="private-archive-locator">
        会话 <span className="break-all font-mono">{conversation}</span> · 记录{' '}
        <span className="break-all font-mono">{key}</span>
        {recordKind && ` · 类型 ${recordKind}`}
        {props.callKind && ` · 调用 ${props.callKind}`}
        {props.project && ` · ${props.project}`}
        {props.issue && ` #${props.issue}`}
        {props.recordTime && ` · ${props.recordTime}`}
      </p>

      <div className="flex flex-wrap items-center gap-2">
        {(target.status === 'idle' ||
          target.status === 'error' ||
          target.status === 'cancelled') && (
          <button
            type="button"
            onClick={() => void loadTarget()}
            className="rounded-md border border-line px-2 py-1 text-xs"
          >
            {target.status === 'idle' ? '查看归档原文' : '重新加载目标记录'}
          </button>
        )}
        {target.status === 'loading' && (
          <button
            type="button"
            onClick={cancelTarget}
            className="rounded-md border border-line px-2 py-1 text-xs"
          >
            取消加载
          </button>
        )}
        {target.status !== 'idle' &&
          target.status !== 'loading' &&
          (related.status === 'idle' ||
            related.status === 'error' ||
            related.status === 'cancelled') && (
            <button
              type="button"
              onClick={() => void loadRelated()}
              className="rounded-md border border-line px-2 py-1 text-xs"
            >
              {related.status === 'idle'
                ? '加载会话相关消息、决定与附件'
                : '重新加载相关记录'}
            </button>
          )}
        {related.status === 'loading' && (
          <button
            type="button"
            onClick={cancelRelated}
            className="rounded-md border border-line px-2 py-1 text-xs"
          >
            取消加载相关记录
          </button>
        )}
      </div>

      {target.status === 'loading' && (
        <p role="status" className="text-xs text-inkMuted" data-testid="private-archive-target-progress">
          正在定位归档记录… 已检查 {target.inspected} 条，尚未完成。
        </p>
      )}
      {target.status === 'cancelled' && (
        <p role="status" className="text-xs text-inkMuted" data-testid="private-archive-target-cancelled">
          已取消目标记录加载，未显示任何归档内容（结果不完整）。
        </p>
      )}
      {target.status === 'error' && (
        <div role="alert" className="rounded bg-danger/10 px-2 py-1 text-xs text-danger" data-testid="private-archive-target-error">
          {target.error}
        </div>
      )}
      {target.status === 'done' &&
        (target.record ? (
          <>
            <p className="text-xs text-inkMuted" data-testid="private-archive-target-located">
              已按会话与记录 key 定位到归档记录（已检查 {target.inspected} 条）。
            </p>
            <TargetArchiveRecord
              record={target.record}
              conversation={conversation}
              byKey={relatedIndex.byKey}
              authorized={authorized}
              relatedReady={relatedReady}
            />
          </>
        ) : (
          <p role="status" className="text-xs text-inkMuted" data-testid="private-archive-target-missing">
            归档查询已完整结束（已检查 {target.inspected} 条），未找到记录 {key}
            ；该记录可能从未归档或已缺失，未显示任何原文。
          </p>
        ))}

      {related.status === 'loading' && (
        <p role="status" className="text-xs text-inkMuted" data-testid="private-archive-related-progress">
          正在加载会话相关消息、决定与回执… 已加载 {related.progress} 条，尚未完成。
        </p>
      )}
      {related.status === 'cancelled' && (
        <p role="status" className="text-xs text-inkMuted" data-testid="private-archive-related-cancelled">
          已取消相关记录加载，相关结果不完整，未显示任何相关归档内容。
        </p>
      )}
      {related.status === 'error' && (
        <div role="alert" className="rounded bg-danger/10 px-2 py-1 text-xs text-danger" data-testid="private-archive-related-error">
          {related.error}
        </div>
      )}
      {related.status === 'done' && related.complete && (
        <>
          <p className="text-xs text-inkMuted" data-testid="private-archive-related-complete">
            会话相关记录已完整加载：共 {related.records.length} 条（消息 {relatedIndex.messages.length}
            、决定/回执 {relatedIndex.decisions.length}、附件 {relatedIndex.attachmentRecords.length}）。
          </p>
          <RelatedArchiveSections
            index={relatedIndex}
            conversation={conversation}
            targetCall={targetCall}
            projectIssue={props.issue}
          />
        </>
      )}
      {related.status === 'done' && !related.complete && (
        <p role="status" className="text-xs text-inkMuted" data-testid="private-archive-related-incomplete">
          相关记录加载未完成（已加载 {related.records.length} 条）。
        </p>
      )}
    </section>
  )
}
