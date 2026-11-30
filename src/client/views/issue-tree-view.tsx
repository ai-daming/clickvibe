import React from 'react'
import type { DaemonIssueRef, DaemonTask } from '../daemon-client.ts'
import { classifyLane } from '../board.ts'
import { getStoreState, refreshBoardAfterMutation, subscribeStore } from '../daemon-store.ts'
import {
  aggregateDirectChildren,
  apiIssueTree,
  collectCandidateParents,
  formatAggregate,
  taskForTreeChild,
  type IssueTree,
  type IssueTreeChild,
} from '../issue-tree.ts'
import { ParentSplitEditor } from './parent-split-editor.tsx'
import { SafeExternalLink, githubIssueUrl } from './task-links.tsx'

function statusPillClass(status: string): string {
  if (status === 'running' || status === 'spec' || status === 'review') return 'cv-pill cv-pill-business'
  if (classifyLane(status) === 'attention') return 'cv-pill cv-pill-warn'
  if (status === 'failed' || status === 'cancelled') return 'cv-pill cv-pill-error'
  if (classifyLane(status) === 'merged') return 'cv-pill cv-pill-success'
  return 'cv-pill cv-pill-muted'
}

function refKey(ref: DaemonIssueRef): string {
  return `${ref.owner}/${ref.repo}#${ref.number}`
}

function refMatches(ref: DaemonIssueRef | null | undefined, root: DaemonIssueRef): boolean {
  return (
    ref !== undefined &&
    ref !== null &&
    ref.owner.toLowerCase() === root.owner.toLowerCase() &&
    ref.repo.toLowerCase() === root.repo.toLowerCase() &&
    ref.number === root.number
  )
}

/** Per-level rows with their own aggregate line (nested levels too). */
function ChildrenList(props: {
  rows: IssueTreeChild[]
  depth: number
  tasks: DaemonTask[]
  onOpenTask: (task: DaemonTask) => void
  onExpand: (child: IssueTreeChild, gen: number) => void
  expansion: Map<string, IssueTree | 'loading' | 'error'>
}) {
  const { rows, depth, tasks, onOpenTask, onExpand, expansion } = props
  return (
    <>
      {depth > 0 ? <div className="cv-wish-meta">{formatAggregate(aggregateDirectChildren(rows))}</div> : null}
      {rows.map((child) => (
        <TreeRow
          key={refKey(child.issue)}
          child={child}
          depth={depth}
          tasks={tasks}
          onOpenTask={onOpenTask}
          onExpand={onExpand}
          expansion={expansion}
        />
      ))}
    </>
  )
}

/** One row (possibly nested). Expansion of the 1-layer contract fetches the child's own tree on demand. */
function TreeRow(props: {
  child: IssueTreeChild
  depth: number
  tasks: DaemonTask[]
  onOpenTask: (task: DaemonTask) => void
  onExpand: (child: IssueTreeChild, gen: number) => void
  expansion: Map<string, IssueTree | 'loading' | 'error'>
}) {
  const { child, depth, tasks, onOpenTask, onExpand, expansion } = props
  const key = refKey(child.issue)
  const sub = expansion.get(key)
  const nested = child.children ?? (typeof sub === 'object' ? sub.children : undefined)
  const localTask = taskForTreeChild(tasks, child)
  return (
    <>
      <div className="cv-task-item" style={{ paddingLeft: `${depth * 16 + 8}px` }}>
        <div className="cv-task-head">
          <SafeExternalLink href={githubIssueUrl(child.issue)}>
            <span className="cv-mono">
              {child.issue.owner}/{child.issue.repo}#{child.issue.number}
            </span>
          </SafeExternalLink>
          {child.issue.title ? <span className="cv-task-title">{child.issue.title}</span> : null}
          <span className={child.status ? statusPillClass(child.status) : 'cv-pill cv-pill-muted'}>
            {child.status ?? '无状态'}
          </span>
        </div>
        <div className="cv-wish-meta">
          {child.depends_on.length > 0 ? (
            <span className="cv-mono">depends: {child.depends_on.map((d) => `#${d}`).join(', ')}</span>
          ) : (
            <span>无依赖</span>
          )}
          {localTask ? <span>{localTask.global_task_id}</span> : <span>本节点无任务</span>}
        </div>
        {child.dependency_error ? <div className="cv-hint">依赖异常：{child.dependency_error}</div> : null}
        <div className="cv-card-links">
          {localTask ? (
            <button type="button" className="cv-card-link-btn" onClick={() => onOpenTask(localTask)}>
              任务详情
            </button>
          ) : null}
          {child.children === undefined ? (
            <button
              type="button"
              className="cv-card-link-btn"
              onClick={() => onExpand(child, 0)}
              disabled={sub === 'loading'}
            >
              {sub === 'loading' ? '加载中…' : typeof sub === 'object' ? '收起下级' : '展开下级'}
            </button>
          ) : null}
        </div>
        {sub === 'error' ? <div className="cv-hint">下级树读取失败，可重试展开。</div> : null}
      </div>
      {nested && nested.length > 0 ? (
        <ChildrenList
          rows={nested}
          depth={depth + 1}
          tasks={tasks}
          onOpenTask={onOpenTask}
          onExpand={onExpand}
          expansion={expansion}
        />
      ) : null}
    </>
  )
}

/**
 * Tree mode of the global board (#199). Repo options come from the shared
 * daemon-store snapshot (configured managed repos + health), so a managed
 * repo with zero tasks is selectable; candidates from the passed tasks
 * (stable identity) drive the default parent list. Only the selected actual
 * root is fetched, once per selection; stale roots reset immediately so a
 * wrong parent can never be edited; superseded nested fetches are ignored.
 */
export function IssueTreeView(props: {
  tasks: DaemonTask[]
  staleIds: Set<string>
  onOpenTask: (task: DaemonTask) => void
}) {
  const { tasks, staleIds, onOpenTask } = props
  const store = React.useSyncExternalStore(subscribeStore, getStoreState)
  // Candidates keyed by the tasks identity the parent view passes (stable
  // between snapshots unless tasks actually change).
  const candidates = React.useMemo(() => collectCandidateParents(tasks), [tasks])

  // Configured managed repos + health from the shared snapshot.
  const repoHealth = React.useMemo(() => {
    const map = new Map<string, boolean>()
    for (const node of store.snapshot?.nodes ?? []) {
      const healthy = node.ok && node.node_info?.healthy !== false
      for (const repo of node.node_info?.repos ?? []) {
        const prev = map.get(repo.toLowerCase())
        map.set(repo.toLowerCase(), prev === true || healthy)
      }
    }
    return map
  }, [store.snapshot])
  const repos = React.useMemo(() => {
    const set = new Set<string>()
    for (const repo of repoHealth.keys()) set.add(repo)
    for (const c of candidates) set.add(c.repo)
    for (const t of tasks) set.add(t.repo)
    return [...set].sort()
  }, [repoHealth, candidates, tasks])

  const [repo, setRepo] = React.useState<string | null>(candidates[0]?.repo ?? repos[0] ?? null)
  const [manualInput, setManualInput] = React.useState('')
  // Stable selection identity: only user actions change it; snapshot-driven
  // prop identity changes never re-trigger the fetch effect.
  const [selected, setSelected] = React.useState<DaemonIssueRef | null>(null)
  const [tree, setTree] = React.useState<IssueTree | null>(null)
  const [loading, setLoading] = React.useState(false)
  const [error, setError] = React.useState<string | null>(null)
  const [expansion, setExpansion] = React.useState<Map<string, IssueTree | 'loading' | 'error'>>(new Map())
  const genRef = React.useRef(0)

  const repoCandidates = React.useMemo(
    () => candidates.filter((c) => c.repo.toLowerCase() === (repo ?? '').toLowerCase()),
    [candidates, repo],
  )

  const fetchTree = React.useCallback((ref: DaemonIssueRef) => {
    const gen = ++genRef.current
    setLoading(true)
    setError(null)
    apiIssueTree(ref)
      .then((next) => {
        if (gen !== genRef.current) return // superseded
        setTree(next)
        setExpansion(new Map())
      })
      .catch((err) => {
        if (gen !== genRef.current) return
        setTree(null)
        setError(err instanceof Error ? err.message : String(err))
      })
      .finally(() => {
        if (gen === genRef.current) setLoading(false)
      })
  }, [])

  // Stable signature of the local tasks relevant to the selected root: their
  // own issues or parent refs pointing at the root, keyed by status+revision.
  // A change here means the daemon tree may have moved (status transitions,
  // #194 counts) and justifies ONE same-root background refetch.
  const relevantSignature = React.useMemo(() => {
    if (!selected) return ''
    return tasks
      .filter((t) => refMatches(t.issue, selected) || refMatches(t.parent_issue, selected))
      .map((t) => `${t.global_task_id}:${t.status}:${t.revision ?? ''}`)
      .sort()
      .join('|')
  }, [tasks, selected])

  // What was last fetched: root key + signature. Exactly one fetch per new
  // selection and one per signature change on the SAME root; never per render.
  const lastFetchRef = React.useRef<{ root: string; sig: string } | null>(null)
  React.useEffect(() => {
    if (!selected) {
      // Root switch/clear: drop the stale tree so no wrong parent is editable.
      genRef.current += 1
      lastFetchRef.current = null
      setTree(null)
      setExpansion(new Map())
      setError(null)
      setLoading(false)
      return
    }
    const rootId = refKey(selected)
    const prev = lastFetchRef.current
    if (prev && prev.root === rootId) {
      if (prev.sig === relevantSignature) return // nothing relevant moved
      if (loading) {
        // Refresh already in flight; it picks up the newer data. Remember the
        // latest signature so completion doesn't immediately re-fetch again.
        lastFetchRef.current = { root: rootId, sig: relevantSignature }
        return
      }
      // Same-root background refresh: keep the old tree displayed while the
      // fresh one loads (editor/frozen state untouched — same parent).
      lastFetchRef.current = { root: rootId, sig: relevantSignature }
      fetchTree(selected)
      return
    }
    // New selection: exactly one first fetch.
    lastFetchRef.current = { root: rootId, sig: relevantSignature }
    fetchTree(selected)
  }, [selected, relevantSignature, loading, fetchTree])

  const onExpand = (child: IssueTreeChild, _gen: number) => {
    const key = refKey(child.issue)
    const current = expansion.get(key)
    if (current === 'loading') return
    if (typeof current === 'object') {
      setExpansion((prev) => {
        const next = new Map(prev)
        next.delete(key)
        return next
      })
      return
    }
    const gen = genRef.current
    setExpansion((prev) => new Map(prev).set(key, 'loading'))
    apiIssueTree(child.issue)
      .then((sub) => {
        // Ignore superseded nested fetches (root switched meanwhile).
        if (gen !== genRef.current) return
        setExpansion((prev) => new Map(prev).set(key, sub))
      })
      .catch(() => {
        if (gen !== genRef.current) return
        setExpansion((prev) => new Map(prev).set(key, 'error'))
      })
  }

  const repoKey = (repo ?? '').toLowerCase()
  const repoOnline = repoHealth.get(repoKey) ?? false
  const hasNodeForRepo = repoHealth.has(repoKey)
  const rootTask = selected ? tasks.find((t) => t.issue && refKey(t.issue) === refKey(selected)) : undefined
  // Writes are disabled whenever the owning node is offline — including a
  // discussion-only parent with no local task (repo known but node unhealthy).
  const rootOffline =
    !hasNodeForRepo || !repoOnline || (rootTask !== undefined && staleIds.has(rootTask.global_task_id))

  const submitManual = () => {
    const num = Number(manualInput.trim())
    if (!Number.isInteger(num) || num <= 0 || !repo) return
    const [owner, ...rest] = repo.split('/')
    const name = rest.join('/')
    if (!owner || !name) return
    setSelected({ owner, repo: name, number: num })
    setManualInput('')
  }

  return (
    <div className="cv-board">
      <div className="cv-group-head">
        <span>父 Issue 树</span>
        <span className="cv-header-actions">
          {repoCandidates.length > 0 ? (
            <select
              aria-label="选择父 Issue"
              value={
                repoCandidates.some((c) => selected && c.issue.number === selected.number)
                  ? (selected?.number ?? '')
                  : ''
              }
              onChange={(ev) => {
                const value = ev.target.value
                const hit = value === '' ? undefined : repoCandidates.find((c) => String(c.issue.number) === value)
                setSelected(hit ? hit.issue : null)
              }}
            >
              <option value="">选择父 Issue…</option>
              {repoCandidates.map((c) => (
                <option key={c.issue.number} value={c.issue.number}>
                  #{c.issue.number}
                  {c.issue.title ? ` ${c.issue.title}` : ''}
                </option>
              ))}
            </select>
          ) : null}
          {repo ? (
            <>
              <input
                aria-label="父 Issue 编号"
                placeholder="父 Issue #"
                value={manualInput}
                onChange={(ev) => setManualInput(ev.target.value)}
                onKeyDown={(ev) => {
                  if (ev.key === 'Enter') submitManual()
                }}
              />
              <button type="button" className="cv-icon-btn" onClick={submitManual} disabled={!manualInput.trim()}>
                查看
              </button>
            </>
          ) : null}
          <select
            aria-label="仓库"
            value={repo ?? ''}
            onChange={(ev) => {
              setRepo(ev.target.value)
              setSelected(null)
            }}
          >
            {repos.map((r) => (
              <option key={r} value={r}>
                {r}
              </option>
            ))}
          </select>
          {selected ? (
            <button type="button" className="cv-icon-btn" onClick={() => fetchTree(selected)} disabled={loading}>
              刷新
            </button>
          ) : null}
        </span>
      </div>

      {selected && !hasNodeForRepo ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>仓库 {repo} 未在任何节点上托管：数据只读，创建/拆分已停用。</span>
        </div>
      ) : null}
      {selected && hasNodeForRepo && !repoOnline ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>仓库 {repo} 所在节点离线：数据只读，创建/拆分已停用；节点恢复后自动可用。</span>
        </div>
      ) : null}
      {selected && rootTask !== undefined && staleIds.has(rootTask.global_task_id) ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>该父 Issue 所在节点离线：以下为最后在线数据（只读），刷新可能失败。</span>
        </div>
      ) : null}
      {loading ? <div className="cv-hint">正在读取 Issue 树…</div> : null}
      {error ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>读取 Issue 树失败：{error}</span>
          {selected ? (
            <button type="button" className="cv-icon-btn" onClick={() => fetchTree(selected)}>
              重试
            </button>
          ) : null}
        </div>
      ) : null}
      {!selected && !loading && !error ? (
        <div className="cv-empty">
          <span className="cv-empty-title">尚未选择父 Issue</span>
          <span className="cv-empty-desc">
            从上方选择一个带父子关系的 Issue，或输入托管仓库内已存在的父 Issue 编号（父 Issue
            可以只是讨论，无本节点任务）。
          </span>
        </div>
      ) : null}
      {selected && !loading && !error && tree !== null ? (
        <>
          <div className="cv-wish-meta">
            <span className="cv-mono">
              {tree.issue.owner}/{tree.issue.repo}#{tree.issue.number}
            </span>
            <span>{formatAggregate(aggregateDirectChildren(tree.children))}</span>
          </div>
          <div className="cv-group-list">
            {tree.children.length === 0 ? (
              <div className="cv-empty">
                <span className="cv-empty-title">该 Issue 暂无原生 Sub-Issues</span>
                <span className="cv-empty-desc">可在下方“Sub-Issues 拆分”中批量创建。</span>
              </div>
            ) : (
              tree.children.map((child) => (
                <TreeRow
                  key={refKey(child.issue)}
                  child={child}
                  depth={0}
                  tasks={tasks}
                  onOpenTask={onOpenTask}
                  onExpand={onExpand}
                  expansion={expansion}
                />
              ))
            )}
          </div>
          {rootTask ? (
            <div className="cv-card-links">
              <span className="cv-hint">该父 Issue 已有本节点任务：</span>
              <button type="button" className="cv-card-link-btn" onClick={() => onOpenTask(rootTask)}>
                打开任务详情（含拆分编辑器）
              </button>
            </div>
          ) : (
            <section aria-label="Sub-Issues 拆分">
              <div className="cv-group-head">
                <span>Sub-Issues 拆分（父 Issue 批量建单）</span>
              </div>
              <ParentSplitEditor
                parentIssue={selected}
                aiAvailable={false}
                offline={rootOffline}
                onRefresh={() => {
                  refreshBoardAfterMutation()
                  // One same-root tree refetch after a batch outcome so newly
                  // created children appear; display/editor state is retained
                  // (same parent identity, fetchTree keeps the old tree while loading).
                  fetchTree(selected)
                }}
              />
            </section>
          )}
        </>
      ) : null}
    </div>
  )
}
