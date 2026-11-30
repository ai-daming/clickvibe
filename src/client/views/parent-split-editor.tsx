import React from 'react'
import type { DaemonIssueRef, DaemonTask } from '../daemon-client.ts'
import { newDraftRef, normalizeDraft, toRequestItems, validateDraft, type DraftItem } from '../sub-issues-draft.ts'
import { BatchSubmitter, type BatchSubmitOutcome, type BatchSubmitError } from '../sub-issues-batch.ts'
import { requestSplitAdvice } from '../ai-split-advice.ts'
import { SafeExternalLink, githubIssueUrl } from './task-links.tsx'
import { ParentSplitRow } from './parent-split-row.tsx'

function parentKey(ref: DaemonIssueRef): string {
  return `${ref.owner}/${ref.repo}#${ref.number}`.toLowerCase()
}

function draftStorageKey(ref: DaemonIssueRef): string {
  return `cv199:draft:${parentKey(ref)}`
}

function loadDraft(ref: DaemonIssueRef): DraftItem[] | null {
  try {
    const raw = window.sessionStorage.getItem(draftStorageKey(ref))
    if (!raw) return null
    const parsed = JSON.parse(raw) as unknown
    if (!Array.isArray(parsed)) return null
    return normalizeDraft(parsed as Array<Partial<DraftItem>>)
  } catch {
    return null
  }
}

function saveDraft(ref: DaemonIssueRef, items: DraftItem[]): void {
  try {
    window.sessionStorage.setItem(draftStorageKey(ref), JSON.stringify(items))
  } catch {
    // storage blocked: the in-memory draft keeps working
  }
}

const doneStorageKey = (ref: DaemonIssueRef) => `cv199:done:${parentKey(ref)}`

function loadLastOutcome(ref: DaemonIssueRef): BatchSubmitOutcome | null {
  try {
    const raw = window.sessionStorage.getItem(doneStorageKey(ref))
    if (!raw) return null
    const parsed = JSON.parse(raw) as Partial<BatchSubmitOutcome>
    if (parsed.status !== 'created' || !Array.isArray(parsed.confirmed)) return null
    return { status: 'created', confirmed: parsed.confirmed, pending: [], replayed: false }
  } catch {
    return null
  }
}

function saveLastOutcome(ref: DaemonIssueRef, outcome: BatchSubmitOutcome | null): void {
  try {
    if (outcome === null) window.sessionStorage.removeItem(doneStorageKey(ref))
    else window.sessionStorage.setItem(doneStorageKey(ref), JSON.stringify(outcome))
  } catch {
    // storage blocked: outcome only lives in memory
  }
}

/**
 * Parent-detail split editor (#199): human-editable draft rows, optional AI
 * advice from the EXACT bound parent DSH discussion, mandatory review, then
 * ONE explicit idempotent batch submit (never an automatic GitHub write).
 * Confirmed vs pending (202) shown recoverably; retry always replays the
 * exact frozen key + payload; offline disables all mutations.
 */
export function ParentSplitEditor(props: {
  parentIssue: DaemonIssueRef
  aiAvailable: boolean
  dshSessionId?: string
  offline: boolean
  onRefresh: () => void
}) {
  const { parentIssue, aiAvailable, dshSessionId, offline } = props
  // One submitter per parent (its frozen key/payload lives per parent).
  const submittersRef = React.useRef(new Map<string, BatchSubmitter>())
  const pKey = parentKey(parentIssue)
  if (!submittersRef.current.has(pKey)) submittersRef.current.set(pKey, new BatchSubmitter(parentIssue))
  const submitter = submittersRef.current.get(pKey) as BatchSubmitter
  // Async callbacks resolve against the parent they were started for.
  const pKeyRef = React.useRef(pKey)
  pKeyRef.current = pKey
  const aiAbortRef = React.useRef<AbortController | null>(null)
  React.useEffect(() => {
    return () => {
      aiAbortRef.current?.abort()
      aiAbortRef.current = null
    }
  }, [])

  const [items, setItems] = React.useState<DraftItem[]>(() => loadDraft(parentIssue) ?? [])
  const [dirty, setDirty] = React.useState(false)
  const [confirming, setConfirming] = React.useState(false)
  const [busy, setBusy] = React.useState(false)
  const [aiBusy, setAiBusy] = React.useState(false)
  const [error, setError] = React.useState<string | null>(null)
  const [notice, setNotice] = React.useState<string | null>(null)
  const [outcome, setOutcome] = React.useState<BatchSubmitOutcome | null>(() => loadLastOutcome(parentIssue))
  const [pendingAdvice, setPendingAdvice] = React.useState<DraftItem[] | null>(null)
  const [malformedRefs, setMalformedRefs] = React.useState(new Set<string>())
  // Monotonic edit version: AI results compare against the version captured
  // before the request, so edits made while awaiting are never overwritten.
  const editVersionRef = React.useRef(0)

  React.useEffect(() => {
    aiAbortRef.current?.abort()
    aiAbortRef.current = null
    setItems(loadDraft(parentIssue) ?? [])
    setOutcome(loadLastOutcome(parentIssue))
    setPendingAdvice(null)
    setMalformedRefs(new Set())
    setError(null)
    setNotice(null)
    setConfirming(false)
    setAiBusy(false)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pKey])

  React.useEffect(() => {
    if (dirty) saveDraft(parentIssue, items)
  }, [items, dirty, parentIssue])

  const frozen = submitter.frozenBatch
  const validation = validateDraft(normalizeDraft(items))
  const hasMalformed = malformedRefs.size > 0
  // A frozen batch replays its own payload; fresh submissions need valid rows
  // and no malformed dependency input anywhere.
  const canSubmit = (frozen !== null || validation.ok) && !hasMalformed

  const edit = (mutate: (prev: DraftItem[]) => DraftItem[]) => {
    editVersionRef.current += 1
    setDirty(true)
    setItems(mutate)
  }

  const runAiAdvice = () => {
    if (!aiAvailable || !dshSessionId || aiBusy) return
    const controller = new AbortController()
    aiAbortRef.current = controller
    const versionAtStart = editVersionRef.current
    const parentAtStart = pKey
    setAiBusy(true)
    setError(null)
    requestSplitAdvice({
      sessionId: dshSessionId,
      parent: {
        owner: parentIssue.owner,
        repo: parentIssue.repo,
        number: parentIssue.number,
        title: parentIssue.title,
      },
      signal: controller.signal,
    })
      .then((result) => {
        if (pKeyRef.current !== parentAtStart) return // parent switched mid-flight
        setAiBusy(false)
        aiAbortRef.current = null
        if (!result.ok) {
          if (result.reason !== '建议请求已取消。') setError(result.reason)
          return
        }
        if (editVersionRef.current !== versionAtStart) {
          // Never silently overwrite newer editor edits: present as adoptable.
          setPendingAdvice(result.items)
          setNotice(
            `AI 建议已返回（${result.items.length} 条），但草稿在此期间被编辑过；可下方选择采用（覆盖当前草稿）或忽略。`,
          )
          return
        }
        edit(() => result.items)
        setNotice(`AI 建议已填入 ${result.items.length} 条草稿（仅草稿，尚未创建任何 Issue）。`)
      })
      .catch((err) => {
        if (pKeyRef.current !== parentAtStart) return
        setAiBusy(false)
        aiAbortRef.current = null
        setError(`AI 建议请求失败：${err instanceof Error ? err.message : String(err)}`)
      })
  }

  const submitBatch = () => {
    if (offline || busy || !canSubmit) return
    const normalized = normalizeDraft(items)
    const parentAtSubmit = pKey
    setBusy(true)
    setError(null)
    // Frozen replay path ignores `items` and uses the exact frozen payload.
    submitter
      .submit(parentIssue, toRequestItems(normalized))
      .then((result) => {
        if (pKeyRef.current !== parentAtSubmit) return // parent switched mid-flight
        setBusy(false)
        setConfirming(false)
        const res = result as BatchSubmitOutcome | BatchSubmitError
        if ('kind' in res) {
          setError(
            res.kind === 'rejected'
              ? `批次被服务端拒绝（未产生部分创建，可修改后重新提交）：${res.message}`
              : `批次请求未完成（已冻结相同 key 与内容，可重试且不会重复创建）：${res.message}`,
          )
          return
        }
        setOutcome(res)
        if (res.status === 'created') {
          // Persist explicit success across reopen: prevents an accidental
          // easy duplicate batch after the in-memory result is lost.
          saveLastOutcome(parentIssue, res)
          setNotice(`批次完成：已创建 ${res.confirmed.length} 个 Sub-Issues。`)
          props.onRefresh()
        } else {
          setNotice(
            `部分创建：已确认 ${res.confirmed.length} 个，${res.pending.length} 个待核对；请用相同 key 与内容重试（不会重复创建）。`,
          )
          props.onRefresh()
        }
      })
      .catch(() => {
        if (pKeyRef.current !== parentAtSubmit) return
        setBusy(false)
        setError('批次请求异常，已保留冻结的 key 与内容，可安全重试。')
      })
  }

  const done = outcome !== null && outcome.status === 'created' && frozen === null
  // While a batch is frozen or in flight, rows/AI/add are locked so the draft
  // cannot drift from the frozen payload; retry stays available.
  const locked = frozen !== null || busy

  return (
    <div>
      <div className="cv-wish-meta">
        <SafeExternalLink href={githubIssueUrl(parentIssue)}>
          <span className="cv-mono">
            {parentIssue.owner}/{parentIssue.repo}#{parentIssue.number}
          </span>
          {parentIssue.title ? ` ${parentIssue.title}` : ''}
        </SafeExternalLink>
      </div>
      {offline ? <div className="cv-hint">节点离线：拆分与提交已停用（只读）。</div> : null}
      {notice ? (
        <div className="cv-banner cv-banner-info" role="status">
          <span>{notice}</span>
          <button type="button" className="cv-icon-btn" onClick={() => setNotice(null)}>
            ✕
          </button>
        </div>
      ) : null}
      {error ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>{error}</span>
          <button type="button" className="cv-icon-btn" onClick={() => setError(null)}>
            ✕
          </button>
        </div>
      ) : null}
      {frozen ? (
        <div className="cv-task-item">
          <div className="cv-hint">
            存在冻结的批次请求（key {frozen.idempotencyKey}，{frozen.items.length} 条）：重试将以完全相同的 key
            与内容重放，绝不二次创建。
          </div>
        </div>
      ) : null}

      <div className="cv-card-links">
        <button
          type="button"
          className="cv-card-link-btn"
          onClick={() =>
            edit((prev) => [...prev, { ref: newDraftRef(), title: '', body: '', depends_on: [], depends_on_refs: [] }])
          }
          disabled={offline || done || locked}
        >
          添加条目
        </button>
        {aiAvailable && dshSessionId ? (
          <button
            type="button"
            className="cv-card-link-btn"
            onClick={runAiAdvice}
            disabled={offline || aiBusy || done || locked}
          >
            {aiBusy ? 'AI 建议生成中…' : 'AI 建议拆分为 Sub-Issues'}
          </button>
        ) : null}
        {aiBusy ? <span className="cv-hint">建议生成中：仅生成草稿，不会执行任何 GitHub 写操作。</span> : null}
        {pendingAdvice ? (
          <button
            type="button"
            className="cv-card-link-btn"
            onClick={() => {
              const advice = pendingAdvice
              setPendingAdvice(null)
              edit(() => advice)
              setNotice(`已采用 AI 建议（${advice.length} 条），可继续编辑后审查提交。`)
            }}
            disabled={offline || locked}
          >
            采用 AI 建议（覆盖当前草稿，{pendingAdvice.length} 条）
          </button>
        ) : null}
        {(items.length > 0 || frozen !== null) && !done ? (
          <button
            type="button"
            className="cv-card-link-btn"
            onClick={() => setConfirming(true)}
            disabled={offline || busy}
          >
            {busy
              ? '提交中…'
              : frozen !== null
                ? `重试核对（相同 key 与内容，${frozen.items.length} 条）`
                : `审查并批量创建（${items.length} 条）`}
          </button>
        ) : null}
        {done ? (
          <button
            type="button"
            className="cv-card-link-btn"
            onClick={() => {
              setOutcome(null)
              saveLastOutcome(parentIssue, null)
              setMalformedRefs(new Set())
              edit(() => [])
              setNotice('可开始一个全新批次。')
            }}
            disabled={offline}
          >
            开始新批次
          </button>
        ) : null}
      </div>

      {confirming ? (
        <div className="cv-banner cv-banner-error" role="alertdialog" aria-label="确认批量创建 Sub-Issues">
          <span>
            {frozen !== null
              ? `将以完全相同的冻结 key 与内容（${frozen.items.length} 条）重放请求进行核对，绝不二次创建。确认执行？`
              : `将向 ${parentIssue.owner}/${parentIssue.repo}#${parentIssue.number} 批量创建 ${normalizeDraft(items).length} 个原生 Sub-Issues 并写入 Depends-on 依赖（写入 GitHub）。已逐条审查无误？`}
          </span>
          <div className="cv-header-actions">
            <button type="button" className="cv-icon-btn" onClick={submitBatch} disabled={busy}>
              {busy ? '提交中…' : '确认批量创建'}
            </button>
            <button type="button" className="cv-icon-btn" onClick={() => setConfirming(false)} disabled={busy}>
              取消
            </button>
          </div>
        </div>
      ) : null}

      {validation.errors.length > 0 ? (
        <div className="cv-task-item">
          {validation.errors.map((e) => (
            <div key={e} className="cv-hint">
              校验：{e}
            </div>
          ))}
        </div>
      ) : null}
      {hasMalformed ? <div className="cv-hint">存在非法依赖输入，修正后才能提交。</div> : null}

      {outcome ? (
        <div className="cv-task-item">
          <div className="cv-task-head">
            <span>上次批次结果</span>
            <span className={outcome.status === 'created' ? 'cv-pill cv-pill-success' : 'cv-pill cv-pill-warn'}>
              {outcome.status === 'created' ? '全部创建' : '部分待核对'}
            </span>
          </div>
          {outcome.confirmed.map((c) => (
            <div key={c.ref} className="cv-hint">
              ✓ {c.ref} →{' '}
              <SafeExternalLink href={githubIssueUrl(c.issue)}>
                {c.issue.owner}/{c.issue.repo}#{c.issue.number}
              </SafeExternalLink>
            </div>
          ))}
          {outcome.pending.map((p) => (
            <div key={p.ref} className="cv-hint">
              待核对：{p.ref}（{p.reason}）— 以相同 key 与内容重试后仅核对该项
            </div>
          ))}
        </div>
      ) : null}

      {items.length === 0 ? (
        <div className="cv-hint">
          {aiAvailable && dshSessionId
            ? '点击“AI 建议拆分为 Sub-Issues”从绑定的父 Issue DSH 讨论生成草稿，或手动添加条目。'
            : '手动添加条目（该父 Issue 未绑定可用的 DSH 讨论，AI 建议不可用）。'}
        </div>
      ) : (
        items.map((item, i) => (
          <ParentSplitRow
            key={item.ref}
            index={i}
            item={item}
            disabled={offline || done || locked}
            onChange={(next) => edit((prev) => prev.map((it) => (it.ref === item.ref ? next : it)))}
            onRemove={() => {
              edit((prev) => prev.filter((it) => it.ref !== item.ref))
              setMalformedRefs((prev) => {
                const next = new Set(prev)
                next.delete(item.ref)
                return next
              })
            }}
            onMalformed={(malformed) =>
              setMalformedRefs((prev) => {
                const next = new Set(prev)
                if (malformed) next.add(item.ref)
                else next.delete(item.ref)
                return next.size === prev.size ? prev : next
              })
            }
          />
        ))
      )}
    </div>
  )
}

/**
 * Mount point for TaskProcessView (#199): a thin wrapper so the process view
 * keeps one import/one render. The batch target is ALWAYS the selected
 * task's own Issue — a child can itself be a parent of its own children, and
 * a sibling batch must never be filed under an ancestor just because
 * task.parent_issue exists. AI advice uses the task's exact dsh_session_id
 * (the discussion actually bound to that issue); offline disables mutations.
 * Parents without a local task keep the board tree draft path.
 */
export function TaskSplitEditorMount(props: {
  task: DaemonTask
  offline: boolean
  sessionId?: string
  onRefresh: () => void
}) {
  const { task, offline, sessionId, onRefresh } = props
  if (!task.issue) return null
  return (
    <section aria-label="Sub-Issues 拆分">
      <div className="cv-group-head">
        <span>Sub-Issues 拆分（父 Issue 批量建单）</span>
      </div>
      <ParentSplitEditor
        parentIssue={task.issue}
        aiAvailable={!offline && Boolean(sessionId)}
        dshSessionId={sessionId}
        offline={offline}
        onRefresh={onRefresh}
      />
    </section>
  )
}
