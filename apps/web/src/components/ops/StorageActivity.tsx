import type {
  CleanupBatchView,
  RetentionView,
  StorageFailureView,
  StorageHistoryView,
  StorageScopeRef,
} from '../../api/types'
import {
  asArray, fmtBytes, fmtTime, matchesScope, pendingText, reasonText, retentionReasonLabel, scopeText,
} from './storageDisplay'

const FAILURE_NAMES: Record<StorageFailureView['kind'], string> = {
  collection_stale: '采集已过期',
  collection_failed: '采集失败',
  permission_denied: '读取权限不足',
  disk_pressure: '磁盘空间紧张',
  inode_pressure: 'inode 紧张',
  write_failed: '写入受阻',
  reclaim_failed: '回收失败',
  history_unavailable: '历史读取失败',
}

const HISTORY_NAMES = {
  version_change: '版本变更',
  config_change: '配置变更',
  process_fault: '进程故障',
  archive_gap: '归档缺口',
  supplement: '补送',
  recovery: '恢复',
  reclaim: '回收',
}

const OUTCOME_NAMES: Record<string, string> = {
  failed: '失败',
  interrupted: '已中断',
  completed: '已完成',
  pending: '待处理',
  started: '已开始',
  reconciled: '已复核',
}

const CLEANUP_SCOPES: Record<string, string> = {
  server_artifact: '成果材料',
  server_copy: 'Server 临时副本',
}

export type StorageLocation = {
  section: 'preview' | 'history' | 'runs'
  scope?: StorageScopeRef
  batch?: string
}

export const storageJumpClass = 'max-w-full break-words rounded-md border border-line px-2 py-1 text-xs font-medium'
const panelClass = 'rounded-lg border border-line px-3 py-3 text-sm focus-visible:ring-2'
const focusClass = 'focus-visible:ring-2'
type Jump = (target: StorageLocation) => void

export function StorageAlertLinks({ scope, onJump }: { scope?: StorageScopeRef; onJump: Jump }) {
  return (
    <div className="flex flex-wrap gap-2">
      <button type="button" className={storageJumpClass} onClick={() => onJump({ section: 'preview', scope })}>
        查看清理预览
      </button>
      <button type="button" className={storageJumpClass} onClick={() => onJump({ section: 'history', scope })}>
        查看系统历史
      </button>
    </div>
  )
}

export function StorageFailures({ failures, onJump }: { failures?: StorageFailureView[]; onJump: Jump }) {
  const records = asArray(failures)
  if (!records.length) return null
  return (
    <section aria-label="当前异常与安全处置" className={panelClass}>
      <h3 className="font-semibold">当前异常与安全处置</h3>
      <p className="mt-1 text-xs text-inkMuted">
        优先保护在途任务、待补送数据和唯一原件。先核对预览中的可重建项与到期副本。
        永久数据容量不足时，评估扩容或核实转存后再处理。
      </p>
      <ul className="mt-2 divide-y divide-line">
        {records.map((failure, index) => (
          <li key={index} className="flex flex-wrap items-start justify-between gap-2 py-2">
            <div className="min-w-0 break-words">
              <p role="alert" className="font-medium text-danger">
                {(FAILURE_NAMES[failure.kind] ?? failure.kind) || '异常类型未知'} · {scopeText(failure.scope)}
              </p>
              <p className="text-xs text-inkMuted">{fmtTime(failure.at)} · {pendingText(failure.pending_supplement)}</p>
              {failure.reason && <p>{reasonText(failure.reason)}</p>}
              {failure.kind === 'write_failed' && <p>本次写入未确认保存，可在历史中核对补送与恢复结果。</p>}
              {(failure.kind === 'history_unavailable' || failure.kind === 'collection_stale'
                || failure.kind === 'collection_failed' || failure.kind === 'permission_denied') && (
                <p>采集或读取失败时不能认定相关占用已经释放，请以已核实的执行记录为准。</p>
              )}
              {failure.safe_action && <p>安全处置：{failure.safe_action}</p>}
            </div>
            <StorageAlertLinks scope={failure.scope} onJump={onJump} />
          </li>
        ))}
      </ul>
    </section>
  )
}

function LocationNote({ location, onClear }: { location: StorageLocation | null; onClear: () => void }) {
  if (!location?.scope && !location?.batch) return null
  return (
    <div className="my-2 flex flex-wrap items-center gap-2 text-xs">
      <span className="min-w-0 break-words text-inkMuted">
        定位范围：{scopeText(location.scope)}{location.batch ? ` · 批次 ${location.batch}` : ''}
      </span>
      <button type="button" onClick={onClear} className={storageJumpClass}>清除定位</button>
    </div>
  )
}

export function StorageHistory({ history, runs, id, location, onClear, onJump }: {
  history?: StorageHistoryView
  runs?: CleanupBatchView[]
  id: string
  location: StorageLocation | null
  onClear: () => void
  onJump: Jump
}) {
  const eventsKnown = history != null && Array.isArray(history.events)
  // A history record without a scope can never be proven to belong to the
  // located scope, so it is only shown unfiltered.
  const visible = asArray(history?.events).filter((event) =>
    event != null && (!location?.scope
      || (event.scope != null && matchesScope(event.scope, location.scope))))
  // Cross-source safety: two sources may share an issue number or a batch
  // id, so the jump is only offered when the execution record's complete
  // scope equals the event's scope; otherwise the batch is reported as not
  // returned instead of jumping to another source's record.
  const runBatches = asArray(runs)
  const runForEvent = (event: { scope?: StorageScopeRef; cleanup_batch?: string }) =>
    event.cleanup_batch
      ? runBatches.find((b) => b != null && b.batch === event.cleanup_batch
        && sameScope(cleanupScope(b), event.scope))
      : undefined
  return (
    <section id={id} tabIndex={-1} aria-label="系统与回收历史" className={panelClass}>
      <h3 className="font-semibold">系统与回收历史</h3>
      <LocationNote location={location} onClear={onClear} />
      {!history && <p className="text-inkMuted">当前接口未提供已持久化的系统历史，不能据此认定占用已经释放。</p>}
      {history && !eventsKnown && <p className="text-inkMuted">历史事件列表缺失，无法展示；读取异常时不能认定占用已经释放。</p>}
      {history?.truncated && <p className="text-xs text-inkMuted">本次历史显示已截断，历史留存独立于本页。</p>}
      {history && eventsKnown && !visible.length && <p className="text-inkMuted">当前范围暂无返回的系统历史。</p>}
      <ul className="mt-1 divide-y divide-line">
        {visible.map((event, eventIndex) => (
          <li key={`${event.id || 'event'}-${eventIndex}`} className="break-words py-2">
            <p className="font-medium">
              {(HISTORY_NAMES[event.kind] ?? event.kind) || '未知事件'}
              {event.outcome ? ` · ${OUTCOME_NAMES[event.outcome] ?? event.outcome}` : ''}
              {event.version ? ` · 版本 ${event.version}` : ''}
            </p>
            <p className="text-xs text-inkMuted">{fmtTime(event.at)} · {scopeText(event.scope)}</p>
            {event.detail && <p>{event.detail}</p>}
            {event.cleanup_batch && (runForEvent(event)
              ? <button type="button" className={`mt-1 ${storageJumpClass}`}
                  onClick={() => onJump({ section: 'runs', scope: event.scope, batch: event.cleanup_batch })}>
                  查看执行批次 {event.cleanup_batch}
                </button>
              : <p className="text-xs text-inkMuted">批次 {event.cleanup_batch} · 执行明细未随本次接口返回</p>
            )}
          </li>
        ))}
      </ul>
    </section>
  )
}

function cleanupScope(batch: CleanupBatchView): StorageScopeRef {
  // The #640 projection contains Server-managed batches only.
  return { source: 'server', project: batch.project, issue: batch.issue }
}

// Exact scope equality: a partial or missing scope can never prove that an
// execution record belongs to a history event from another source/project.
function sameScope(a?: StorageScopeRef, b?: StorageScopeRef): boolean {
  if (!a || !b) return false
  return String(a.source ?? '') === String(b.source ?? '')
    && String(a.project ?? '') === String(b.project ?? '')
    && String(a.issue ?? '') === String(b.issue ?? '')
}

// Server semantics (apps/internal/protocol/retention.go,
// apps/internal/server/storage_history.go): a reconciled execution record
// is an interrupted run observed against the real disk after a restart,
// and a started record with a failure is interrupted as well. A started
// record without either is a live write-ahead record whose result does not
// exist yet — the Server's own history refuses to record a reclaim event
// for it, so this view must not present its numbers as an actual release.
// A record without a known state cannot be concluded either.
function runInterrupted(batch: CleanupBatchView): boolean {
  return !!batch.reconciled || (batch.state === 'started' && !!batch.failure)
}

function runConcluded(batch: CleanupBatchView): boolean {
  return runInterrupted(batch) || batch.state === 'completed' || batch.state === 'failed'
    || batch.state === 'reconciled'
}

function runOutcome(batch: CleanupBatchView): string {
  if (runInterrupted(batch)) return OUTCOME_NAMES.interrupted
  if (batch.state === 'started') return '执行中'
  if (batch.state === 'completed') return batch.failure ? OUTCOME_NAMES.failed : OUTCOME_NAMES.completed
  if (batch.state === 'failed') return OUTCOME_NAMES.failed
  if (batch.state === 'reconciled') return OUTCOME_NAMES.reconciled
  return (batch.state && (OUTCOME_NAMES[batch.state] ?? batch.state)) || '状态未知'
}

function CleanupCard({ batch, run, id }: { batch: CleanupBatchView; run: boolean; id?: string }) {
  const entries = asArray(batch.entries)
  const title = run ? '清理执行' : '清理预览'
  const batchName = batch.batch || '批次号未知'
  const concluded = run && runConcluded(batch)
  return (
    <article id={id} tabIndex={id ? -1 : undefined} aria-label={`${title}批次 ${batchName}`}
      className={`break-words py-2 ${focusClass}`}>
      <p className="font-medium">
        {CLEANUP_SCOPES[batch.scope] ?? (batch.scope || '类型未知')} · {scopeText(cleanupScope(batch))}
        {run && ` · ${runOutcome(batch)}`}
        {run && batch.reconciled && ' · 已复核'}
      </p>
      <p className="text-xs text-inkMuted">{fmtTime(batch.at)}{run ? ` · 批次 ${batchName}` : ''}</p>
      <p className={`mt-1 tabular-nums ${run ? 'text-inkMuted' : ''}`}>
        预计回收内容 {fmtBytes(batch.estimated_bytes)} · 预计释放实占 {fmtBytes(batch.estimated_allocated_bytes)}
      </p>
      {run && concluded && (
        <p className="tabular-nums">
          实际释放内容 {fmtBytes(batch.released_bytes)} · 已核实释放实占 {fmtBytes(batch.released_allocated_bytes)}
        </p>
      )}
      {run && !concluded && <p className="text-xs text-inkMuted">执行结果尚未确认，释放量尚未核实。</p>}
      {batch.failure && <p className="text-danger">失败：{reasonText(batch.failure)}</p>}
      {entries.length > 0 && (
        <details className="mt-2 rounded-md border border-line px-2 py-1">
          <summary className="cursor-pointer text-xs font-medium">条目明细（{entries.length} 项）</summary>
          <ul className="divide-y divide-line">
            {entries.map((entry, entryIndex) => (
              <li className="py-2" key={entryIndex}>
                <p className="font-medium">{entry.path || entry.target || '目标未记录'}</p>
                <p>
                  {!run && (entry.reclaimable ? '符合回收条件 · ' : '保留 · ')}
                  {retentionReasonLabel(entry.reason)}
                  {entry.eligible_at ? ` · 最早可回收 ${fmtTime(entry.eligible_at)}` : ''}
                </p>
                <p className="text-xs text-inkMuted tabular-nums">
                  {concluded
                    ? `实际释放内容 ${fmtBytes(entry.released_bytes)} · 已核实释放实占 ${fmtBytes(entry.released_allocated_bytes)}`
                    : entry.reclaimable || run
                      ? `预计回收内容 ${fmtBytes(entry.estimated_bytes)} · 预计释放实占 ${fmtBytes(entry.estimated_allocated_bytes)}`
                      : `保留内容 ${fmtBytes(entry.estimated_bytes)}`}
                </p>
                {entry.failure && <p className="text-danger">失败：{reasonText(entry.failure)}</p>}
              </li>
            ))}
          </ul>
        </details>
      )}
    </article>
  )
}

export function StorageCleanup({ retention, run, id, location, onClear }: {
  retention?: RetentionView
  run?: boolean
  id: string
  location: StorageLocation | null
  onClear: () => void
}) {
  const source = run ? retention?.runs : retention?.batches
  const listKnown = retention != null && Array.isArray(source)
  const batches = asArray(source).filter((b) =>
    b != null && matchesScope(cleanupScope(b), location?.scope)
      && (!location?.batch || b.batch === location.batch),
  )
  const title = run ? '清理执行记录' : '清理预览'
  return (
    <section id={id} tabIndex={-1} aria-label={title} className={panelClass}
      data-testid={run ? undefined : 'storage-retention'}>
      <h3 className="font-semibold">{title}</h3>
      <LocationNote location={location} onClear={onClear} />
      {!retention && <p className="text-inkMuted">当前接口未提供{title}，不能据此认定占用已经释放。</p>}
      {retention && !listKnown && <p className="text-inkMuted">{title}列表缺失，不能据此认定占用已经释放。</p>}
      {retention && listKnown && !batches.length && <p className="text-inkMuted">当前范围暂无返回的{title}。</p>}
      <div className="divide-y divide-line">
        {batches.map((batch, index) => (
          // Preview batches may repeat the same ownership scope (e.g. the
          // server copy sweep) and even the same batch id/time, so the
          // rendered position keeps the React key unique.
          <CleanupCard key={`${run ? 'run' : 'preview'}-${batch.batch || ''}-${batch.at || ''}-${index}`}
            batch={batch} run={!!run} id={location?.batch && batches.length === 1 ? `${id}-batch` : undefined} />
        ))}
      </div>
    </section>
  )
}
