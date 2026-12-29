import { useEffect, useRef, useState } from 'react'
import { AlertTriangle } from 'lucide-react'
import { ApiError, apiPost } from '../api/client'
import type { EnvBlock, EnvCondition, EnvReverifyResult } from '../api/types'
import { newClientRef } from '../lib/attachments'
import { conflictMessage, outcomeUnknown } from '../lib/writeintent'

// The existing desk-action route; no new endpoint is introduced.
const POST_PATH = '/api/actions'

// Issue #1027: the environment-block card on the original issue page. It
// renders the facts the Server projected onto Item.env_block — stage,
// kind, affected commands, required-vs-actual conditions, and the platform
// verify block — and offers the in-place re-verify through the existing
// POST /api/actions env_reverify pipeline (same authentication, status/wait
// binding and request-id idempotency as reply/approve). It adds no route,
// channel or permission, never replays a project script, and never shows
// success for a timed-out or expired request: an unknown outcome asks for a
// read-only recheck, and a settled response re-reads the real status.

const KIND_LABEL: Record<string, string> = {
  missing: '缺少工具或依赖',
  platform_mismatch: '平台不匹配',
  unknown_condition: '条件未知',
  runner_offline: 'Runner 暂不在线',
  network_error: '网络错误',
}

const STAGE_LABEL: Record<string, string> = {
  claim: '领取 / 开发',
  queue: '队列补验',
  verify: '平台补验',
}

const OUTCOME_LABEL: Record<string, string> = {
  pending: '复查待判定',
  unavailable: '暂无可匹配的 Runner',
  available: '已可补验',
}

export function envKindLabel(kind: string): string {
  return KIND_LABEL[kind] ?? '环境阻塞'
}

export function envStageLabel(stage: string): string {
  return STAGE_LABEL[stage] ?? stage
}

// One required-vs-actual fact line. An auto-provisionable condition is
// stated as machine work — the user is never asked to configure it by hand.
export function conditionText(c: EnvCondition): string {
  if (c.auto_provisionable) return `${c.tool}：机器会自动准备，无需手动配置`
  const required = c.required ? `需要 ${c.required}` : '要求未知'
  const actual = c.actual ? `，实际 ${c.actual}` : '，实际未知'
  return `${c.tool}：${required}${actual}`
}

// Issue #1027 acceptance: the copy states who handles the block and which
// work can continue. Derived only from the projected fields (kind, stage,
// conditions, recoverable) — the same facts the dispatch gate proved — never
// from an invented status.
export function guidanceText(block: EnvBlock): string {
  const manual = (block.conditions ?? []).filter((c) => !c.auto_provisionable && !c.satisfied)
  let who: string
  switch (block.kind) {
    case 'runner_offline':
      who = '处理方：Runner 上线后由系统自动派发，无需人工操作。'
      break
    case 'platform_mismatch':
      who = '处理方：需要一台声明目标平台的机器，机器侧声明后自动继续。'
      break
    case 'network_error':
      who = '处理方：系统按既有退避自动重试，无需重复派发。'
      break
    case 'missing':
      who = manual.length > 0
        ? `处理方：具备 ${manual.map((c) => c.tool).join('、')} 的机器接手后自动继续。`
        : '处理方：机器会自动准备所列工具，无需手动配置。'
      break
    default:
      who = '处理方：待一次真实运行或补验判定后自动更新。'
  }
  const scope =
    block.stage === 'queue' ? '此阻塞只影响合并队列补验'
    : block.stage === 'verify' ? '此阻塞只影响跨平台补验'
    : '此阻塞只影响本次开发派发'
  const cont = block.recoverable
    ? '条件恢复后此阻塞随之清除。'
    : '该阻塞不随复查自动清除。'
  return `${who} ${cont} 等待期间可继续在本工单留言或提问；${scope}，不依赖该环境的其他工作不受影响。`
}

// The logical identity of the re-verify scope, taken from the backend-bound
// bindings (not from object references): the same expected status/wait id and
// verify record on the same ticket is the same scope across refreshes; a
// replaced offer is a different scope. An absent offer is its own scope.
function offerScopeKey(
  project: string,
  issue: string,
  offer?: { action: string; expected_status?: string; expected_wait_id?: string; verify_request_id?: string },
): string {
  if (!offer || offer.action !== 'env_reverify') return `${project}/${issue}/none`
  return [project, issue, offer.expected_status ?? '', offer.expected_wait_id ?? '', offer.verify_request_id ?? ''].join('/')
}

interface Props {
  project: string
  issue: string
  block: EnvBlock
  /** A settled or unknown-outcome re-verify re-reads the real status. */
  onRecheck?: () => void
}

export default function EnvBlockCard({ project, issue, block, onRecheck }: Props) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  // Unknown outcome: keep the pinned request identity so a read-only recheck
  // is the only next step — never an automatic republish.
  const [unknown, setUnknown] = useState(false)
  // The offer the user saw, pinned at send time. A later block change (new
  // status or wait identity) cannot be disturbed by this click: the Server
  // verifies the pinned binding and refuses it as a conflict.
  const pinned = useRef<{
    requestId: string
    expectedStatus: string
    expectedWaitID: string
    verifyRequestID: string
  } | null>(null)

  const offer = block.reverify && block.reverify.action === 'env_reverify' ? block.reverify : undefined
  const scope = offerScopeKey(project, issue, offer)
  // The scope this mounted card currently renders, and the scope the last
  // commit rendered. Both are backend-derived identities, so a refresh that
  // re-reads the same offer never counts as a scope change.
  const scopeRef = useRef(scope)
  const lastScopeRef = useRef(scope)
  scopeRef.current = scope

  useEffect(() => {
    const prev = lastScopeRef.current
    lastScopeRef.current = scope
    if (prev === scope) {
      // Same backend scope: a fresh authoritative read of the very offer
      // the user acted on. It releases the unknown-outcome pin (the next
      // click is informed, never blind) and clears the unknown error, but
      // keeps the settled receipt and the pinned request identity — a
      // re-submit reuses the old idempotency key and binding instead of
      // issuing a new write. If the re-read fails, the same block stays
      // mounted and the pin holds — release happens only after a real read
      // confirmed.
      setUnknown(false)
      setError('')
      return
    }
    // A different scope (replaced offer / candidate, or another ticket):
    // every kept receipt and guard of the old scope is dropped, so no old
    // async receipt can surface as the new state's result.
    pinned.current = null
    setError('')
    setNotice('')
    setUnknown(false)
    // A fresh authoritative block (any confirmed parent read) triggers this
    // release; the scope refs decide whether it is the same offer or a
    // replaced one.
  }, [project, issue, block])

  async function reverify() {
    if (!offer || busy) return
    setError('')
    setNotice('')
    setBusy(true)
    const keep = pinned.current
    const requestId = keep?.requestId ?? newClientRef()
    // Retry pins exactly what the first click bound; a first click binds
    // what the user currently sees.
    const expectedStatus = keep?.expectedStatus ?? offer.expected_status ?? ''
    const expectedWaitID = keep?.expectedWaitID ?? offer.expected_wait_id ?? ''
    const verifyRequestID = keep?.verifyRequestID ?? offer.verify_request_id ?? ''
    pinned.current = { requestId, expectedStatus, expectedWaitID, verifyRequestID }
    // Identity of the scope this request was bound to. If the card moved to
    // another scope while the request was in flight, the settled result
    // belongs to the old scope and must never be written onto the new one.
    const sentScope = scope
    const stale = () => scopeRef.current !== sentScope
    try {
      // Bindings travel only when present: an absent expected_status/wait_id
      // is omitted instead of degrading into an empty expectation, and the
      // verify-scope record binding rides verify_request_id when the offer
      // carries one.
      const body: Record<string, unknown> = {
        project,
        issue,
        action: offer.action,
        request_id: requestId,
      }
      if (expectedStatus !== '') body.expected_status = expectedStatus
      if (expectedWaitID !== '') body.expected_wait_id = expectedWaitID
      if (verifyRequestID !== '') body.verify_request_id = verifyRequestID
      const result = await apiPost<EnvReverifyResult>(POST_PATH, body)
      if (stale()) return
      pinned.current = null
      if (result.accepted) {
        // Settled: name the outcome and re-read the real status so a
        // recovered condition loses its stale reason with the block itself.
        if (result.state === 'unchanged') setNotice('复查结果：条件未变化，无需重复下载或派发。')
        else if (result.state === 'invariant') setNotice(`复查结果：该阻塞不可通过复查清除。${result.detail ?? ''}`)
        else setNotice('复查结果：已重新判定，以下状态为最新读取。')
        onRecheck?.()
      } else {
        // Defensive: an unaccepted settlement must never read as success.
        setError(`复查未执行：${result.detail || '原因未知，请核对工单最新状态'}`)
        onRecheck?.()
      }
    } catch (err) {
      if (stale()) return
      const conflict = conflictMessage(err)
      if (conflict) {
        // A definite refusal: the pinned binding is dead (page expired or a
        // newer state took over). No success is shown; the user re-reads.
        pinned.current = null
        setUnknown(false)
        setError(`${conflict}。未重新派发，请核对工单最新状态后再复查。`)
        onRecheck?.()
      } else if (outcomeUnknown(err)) {
        // Timeout or network failure: the outcome is unknown, never a
        // success. Keep the request identity; only a read-only recheck.
        setUnknown(true)
        setError('复查结果未知（请求超时或网络异常）。请只读核对工单状态；同一复查不会因核对而重复派发。')
      } else {
        pinned.current = null
        setUnknown(false)
        setError(err instanceof ApiError && err.message ? `复查失败：${err.message}` : '复查失败，请稍后重试')
      }
    } finally {
      setBusy(false)
    }
  }

  return (
    <section
      className="rounded-xl border border-line bg-surfaceRaised p-3 ring-1 ring-line"
      data-testid="env-block-card"
      aria-label="环境阻塞"
    >
      <h3 className="flex items-center gap-1.5 text-base font-semibold">
        {/* Neutral tone on purpose: an unclaimed issue blocked on runner_offline
            or platform_mismatch is a dispatch condition, never a run failure. */}
        <AlertTriangle size={15} aria-hidden="true" className="text-inkMuted" />
        环境阻塞 · {envKindLabel(block.kind)}
      </h3>
      <p className="mt-1 text-xs text-inkMuted" data-testid="env-block-stage">
        影响阶段：{envStageLabel(block.stage)}
        {block.detail ? ` · ${block.detail}` : ''}
      </p>

      {block.conditions && block.conditions.length > 0 && (
        <div className="mt-2">
          <p className="text-sm font-medium">所需与实际条件</p>
          <ul className="mt-1 space-y-1" data-testid="env-block-conditions">
            {block.conditions.map((c, i) => (
              <li key={`${c.tool}:${i}`} className="text-xs text-inkMuted">
                {conditionText(c)}
                {c.origin ? <span className="ml-1 opacity-70">（{c.origin}）</span> : null}
              </li>
            ))}
          </ul>
        </div>
      )}

      {block.commands && block.commands.length > 0 && (
        <div className="mt-2">
          <p className="text-sm font-medium">受影响的命令</p>
          <ul className="mt-1 space-y-1" data-testid="env-block-commands">
            {block.commands.map((cmd, i) => (
              <li key={i} className="text-xs text-inkMuted">
                {cmd.stage ? `[${cmd.stage}] ` : ''}
                <code className="rounded bg-surface px-1">{(cmd.argv ?? []).join(' ')}</code>
                {cmd.note ? ` · ${cmd.note}` : ''}
              </li>
            ))}
          </ul>
        </div>
      )}

      {block.verify && (
        <div className="mt-2 rounded-lg bg-surface px-2 py-1.5" data-testid="env-block-verify">
          <p className="text-sm font-medium">平台补验</p>
          {block.verify.platform && (
            <p className="mt-0.5 text-xs text-inkMuted">目标平台：{block.verify.platform}</p>
          )}
          {block.verify.candidates && block.verify.candidates.length > 0 && (
            <p className="mt-0.5 text-xs text-inkMuted">候选：{block.verify.candidates.join('、')}</p>
          )}
          {block.verify.commands && block.verify.commands.length > 0 && (
            <p className="mt-0.5 text-xs text-inkMuted">
              命令：
              {block.verify.commands.map((cmd, i) => (
                <code key={i} className="mr-1 rounded bg-surfaceRaised px-1">{(cmd.argv ?? []).join(' ')}</code>
              ))}
            </p>
          )}
          {block.verify.untested_reason && (
            <p className="mt-0.5 text-xs text-inkMuted">未验证原因：{block.verify.untested_reason}</p>
          )}
          {block.verify.outcome && (
            <p className="mt-0.5 text-xs text-inkMuted" data-testid="env-block-verify-outcome">
              复查结果：{OUTCOME_LABEL[block.verify.outcome] ?? block.verify.outcome}
            </p>
          )}
        </div>
      )}

      {/* Issue #1027 acceptance: the copy states who handles the block and
          which work can continue, derived only from the projected fields. */}
      <p className="mt-2 text-xs text-inkMuted" data-testid="env-block-guidance">{guidanceText(block)}</p>

      {error && <p role="alert" className="mt-2 text-xs text-danger" data-testid="env-block-error">{error}</p>}
      {notice && <p role="status" className="mt-2 text-xs text-inkMuted" data-testid="env-block-notice">{notice}</p>}

      <div className="mt-2 flex flex-wrap items-center gap-2">
        {offer && (
          <button
            type="button"
            className="cv-button"
            data-testid="env-block-reverify"
            // An unknown outcome pins the card to the read-only recheck:
            // the re-verify re-enables only when a fresh authoritative
            // block (a confirmed read) arrives, so the next click is never
            // a blind republish.
            disabled={busy || unknown}
            onClick={() => void reverify()}
          >
            {busy ? '复查中…' : unknown ? '等待只读核对' : '就地复查'}
          </button>
        )}
        {unknown && (
          <button type="button" className="cv-button" data-testid="env-block-recheck" onClick={() => onRecheck?.()}>
            只读核对工单
          </button>
        )}
        {block.recoverable && !offer && (
          <p className="text-xs text-inkMuted">条件可能已变化，恢复后此阻塞会随之清除。</p>
        )}
      </div>
    </section>
  )
}
