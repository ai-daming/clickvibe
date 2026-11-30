/**
 * #199 DSH client bridge for the daemon Issue tree + batch Sub-Issues ops.
 *
 * Wire shapes mirror docs/contracts/daemon-api.openapi.yaml (IssueTree,
 * BatchSubIssuesRequest, CreatedSubIssue, PendingSubIssue). The host route
 * (/clickvibe/api/daemon/request) validates repo owner and forwards both ops;
 * the browser never sees node tokens.
 *
 * Aggregate counts use the EXACT #194 status mapping (classifyLane): `merged`
 * only counts the daemon's server-verified `merged` status, `running` follows
 * the same lane classification as the kanban, `waiting` is exactly
 * `waiting_dependency`. Unknown statuses stay visible without ever counting
 * as merged/running/waiting.
 */

import { daemonRequestOp, type DaemonIssueRef, type DaemonTask } from './daemon-client.ts'
import { classifyLane } from './board.ts'

/** One child row of GET /tree (1-layer contract). */
export interface IssueTreeChild {
  issue: DaemonIssueRef
  depends_on: number[]
  task?: { node_id: string; local_id: string; global_task_id: string } | null
  status?: string | null
  /** Backwards-compatible optional nesting: newer daemons may embed children. */
  children?: IssueTreeChild[]
  /** Present when a Depends-on edge could not be resolved/verified. */
  dependency_error?: string
}

export interface IssueTree {
  issue: DaemonIssueRef
  children: IssueTreeChild[]
}

export interface BatchSubIssuesItem {
  ref: string
  title: string
  body?: string
  depends_on?: number[]
  depends_on_refs?: string[]
}

export interface CreatedSubIssue {
  ref: string
  title: string
  issue: DaemonIssueRef
  depends_on: number[]
}

export interface PendingSubIssue {
  ref: string
  title: string
  reason: 'github_timeout' | 'depends_on_unverified' | string
  depends_on?: number[]
  depends_on_refs?: string[]
}

export interface BatchSubIssuesResult {
  parent_issue: DaemonIssueRef
  created: CreatedSubIssue[]
  pending_verification?: PendingSubIssue[]
}

/** GET /api/v1/issues/{owner}/{repo}/{num}/tree via the validated op route. */
export function apiIssueTree(ref: { owner: string; repo: string; number: number }): Promise<IssueTree> {
  return daemonRequestOp<IssueTree>('issue_tree', {
    owner: ref.owner,
    repo: ref.repo,
    number: ref.number,
  })
}

/** POST /api/v1/issues/{owner}/{repo}/{num}/sub-issues/batch (idempotent). */
export function apiBatchSubIssues(
  ref: { owner: string; repo: string; number: number },
  payload: { items: BatchSubIssuesItem[] },
  options?: { idempotencyKey?: string },
): Promise<BatchSubIssuesResult> {
  return daemonRequestOp<BatchSubIssuesResult>(
    'sub_issues_batch',
    { owner: ref.owner, repo: ref.repo, number: ref.number, payload },
    { idempotencyKey: options?.idempotencyKey },
  )
}

export interface TreeAggregate {
  /** Direct children counted. */
  total: number
  /** Server-verified merged only — never derived locally from PR state. */
  merged: number
  /** Same lane classification as the #194 kanban (spec/review count as running). */
  running: number
  /** Exactly `waiting_dependency`. */
  waiting: number
  /** Visible but unmapped statuses (never silently dropped, never miscounted). */
  unknown: number
}

/**
 * Aggregate DIRECT children of one parent. The exact #194 mapping: merged
 * requires the daemon's `merged` status; running uses classifyLane; waiting
 * is `waiting_dependency`; everything else is unknown-visible.
 */
export function aggregateDirectChildren(children: ReadonlyArray<Pick<IssueTreeChild, 'status'>>): TreeAggregate {
  const agg: TreeAggregate = { total: children.length, merged: 0, running: 0, waiting: 0, unknown: 0 }
  for (const child of children) {
    const status = child.status ?? ''
    if (status === 'merged') {
      agg.merged += 1
    } else if (status === 'waiting_dependency') {
      agg.waiting += 1
    } else if (classifyLane(status) === 'running') {
      agg.running += 1
    } else {
      agg.unknown += 1
    }
  }
  return agg
}

/** Compact aggregate line, e.g. `3/5 merged · 1 running · 1 waiting`. */
export function formatAggregate(agg: TreeAggregate): string {
  const parts = [`${agg.merged}/${agg.total} merged`]
  if (agg.running > 0) parts.push(`${agg.running} running`)
  if (agg.waiting > 0) parts.push(`${agg.waiting} waiting`)
  if (agg.unknown > 0) parts.push(`${agg.unknown} other`)
  return parts.join(' · ')
}

/**
 * Collect candidate parent issues from the passed tasks: every task's
 * parent_issue ref, plus any task's own issue that is referenced as a parent
 * by another task (a parent driven as a task). Pure; unit-testable.
 */
export function collectCandidateParents(
  tasks: ReadonlyArray<Pick<DaemonTask, 'repo' | 'issue' | 'parent_issue'>>,
): Array<{ repo: string; issue: DaemonIssueRef }> {
  const out = new Map<string, DaemonIssueRef>()
  const keyOf = (ref: DaemonIssueRef) => `${ref.owner}/${ref.repo}#${ref.number}`.toLowerCase()
  const parents = new Set<string>()
  for (const task of tasks) {
    if (task.parent_issue) {
      parents.add(keyOf(task.parent_issue))
      out.set(keyOf(task.parent_issue), task.parent_issue)
    }
  }
  for (const task of tasks) {
    if (task.issue && parents.has(keyOf(task.issue))) out.set(keyOf(task.issue), task.issue)
  }
  return [...out.values()].map((issue) => ({ repo: `${issue.owner}/${issue.repo}`, issue }))
}

/** Locate the local task for a tree child's task identity, if present. */
export function taskForTreeChild(
  tasks: ReadonlyArray<DaemonTask>,
  child: Pick<IssueTreeChild, 'issue' | 'task'>,
): DaemonTask | undefined {
  if (child.task) return tasks.find((t) => t.global_task_id === child.task?.global_task_id)
  const key = `${child.issue.owner}/${child.issue.repo}#${child.issue.number}`.toLowerCase()
  return tasks.find((t) => {
    const ref = t.issue
    return ref && `${ref.owner}/${ref.repo}#${ref.number}`.toLowerCase() === key
  })
}
