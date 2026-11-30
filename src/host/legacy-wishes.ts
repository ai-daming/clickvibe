import { existsSync } from 'node:fs'
import path from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import { resolveClickVibeHome } from '../config/store.ts'
import { normalizeRepoRef } from '../config/daemon-nodes.ts'

export interface LegacyWishSummary {
  wish_id: string
  title: string
  status: string
  /** GitHub ref only (e.g. "owner/repo#123") — no prompt/contract payload. */
  github_ref?: string
  updated_at: string
  /** True only when a stage run genuinely reports a running stage. */
  potentially_in_flight: boolean
  running_stages: Array<{ id: string; stage: string; started_at: string }>
  /** Set when stage rows could not be parsed: in-flight status is then unknown, treated as in-flight. */
  integrity_warning?: boolean
}

export interface LegacyWishDetail extends LegacyWishSummary {
  workspace: string
  pack_id: string
  created_at: string
  events: Array<{ seq: number; type: string; created_at: string }>
  runs: Array<{ id: string; stage: string; status: string; started_at: string; finished_at?: string }>
}

export interface LegacyHistory<T> {
  ok: boolean
  db_path?: string
  wishes?: T[]
  error?: { code: 'not_found' | 'malformed'; message: string }
}

function openLegacyDb(homeDir?: string): { db?: DatabaseSync; dbPath: string; error?: LegacyHistory<never>['error'] } {
  const dbPath = path.join(resolveClickVibeHome(homeDir), 'state.sqlite')
  if (!existsSync(dbPath)) {
    return { dbPath, error: { code: 'not_found', message: 'no legacy database found' } }
  }
  try {
    return { dbPath, db: new DatabaseSync(dbPath, { readOnly: true }) }
  } catch {
    // Never include OS error detail (may contain paths/perm info beyond need).
    return { dbPath, error: { code: 'malformed', message: 'legacy database cannot be opened read-only' } }
  }
}

function parseWishRow(raw: string): { wish?: Record<string, unknown>; malformed?: boolean } {
  try {
    const value = JSON.parse(raw) as unknown
    if (value && typeof value === 'object' && !Array.isArray(value)) {
      return { wish: value as Record<string, unknown> }
    }
    return { malformed: true }
  } catch {
    return { malformed: true }
  }
}

function asString(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

function summaryFromWish(wish: Record<string, unknown>): LegacyWishSummary {
  const source = (wish.source && typeof wish.source === 'object' ? wish.source : {}) as Record<string, unknown>
  const channel = asString(source.channel)
  const githubRef = channel === 'github' ? asString(source.ref) || undefined : undefined
  return {
    wish_id: asString(wish.id),
    title: asString(wish.title),
    status: asString(wish.status),
    github_ref: githubRef,
    updated_at: asString(wish.updatedAt),
    potentially_in_flight: false,
    running_stages: [],
  }
}

function readRunningStages(db: DatabaseSync, wishId: string, summary: LegacyWishSummary): void {
  let rows: { data: string }[]
  try {
    rows = db.prepare('SELECT data FROM stage_runs WHERE wish_id = ? AND status = ?').all(wishId, 'running') as {
      data: string
    }[]
  } catch {
    summary.integrity_warning = true
    summary.potentially_in_flight = true
    return
  }
  for (const row of rows) {
    const parsed = parseWishRow(row.data)
    if (!parsed.wish) {
      // Invalid stage rows must not be hidden as safe: mark integrity and treat conservatively.
      summary.integrity_warning = true
      summary.potentially_in_flight = true
      continue
    }
    const run = parsed.wish
    if (asString(run.status) === 'running') {
      summary.running_stages.push({
        id: asString(run.id),
        stage: asString(run.stage),
        started_at: asString(run.startedAt),
      })
    }
  }
  if (summary.running_stages.length > 0) summary.potentially_in_flight = true
}

/** Read-only list of legacy wishes. Never writes, never mutates. */
export function readLegacyHistory(homeDir?: string): LegacyHistory<LegacyWishSummary> {
  const { dbPath, db, error } = openLegacyDb(homeDir)
  if (!db || error) return { ok: false, db_path: dbPath, error }
  try {
    const tables = db
      .prepare("SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('wishes', 'stage_runs')")
      .all() as Array<{ name: string }>
    const names = new Set(tables.map((t) => t.name))
    if (!names.has('wishes') || !names.has('stage_runs')) {
      return {
        ok: false,
        db_path: dbPath,
        error: { code: 'malformed', message: 'legacy database missing expected tables' },
      }
    }
    const wishRows = db.prepare('SELECT data FROM wishes ORDER BY updated_at DESC').all() as { data: string }[]
    const wishes: LegacyWishSummary[] = []
    for (const row of wishRows) {
      const parsed = parseWishRow(row.data)
      if (!parsed.wish) {
        // One malformed wish row fails the read explicitly (shape unknown, nothing guessed).
        return {
          ok: false,
          db_path: dbPath,
          error: { code: 'malformed', message: 'legacy wish row is not a valid record' },
        }
      }
      const summary = summaryFromWish(parsed.wish)
      readRunningStages(db, summary.wish_id, summary)
      wishes.push(summary)
    }
    return { ok: true, db_path: dbPath, wishes }
  } finally {
    db.close()
  }
}

/** Read-only detail: full record fields plus stage history and events. */
export function readLegacyWishDetail(wishId: string, homeDir?: string): LegacyHistory<LegacyWishDetail> {
  const history = readLegacyHistory(homeDir)
  if (!history.ok || !history.wishes) return history as LegacyHistory<LegacyWishDetail>
  const summary = history.wishes.find((w) => w.wish_id === wishId)
  if (!summary) {
    return { ok: false, db_path: history.db_path, error: { code: 'not_found', message: 'legacy wish not found' } }
  }
  const { dbPath, db, error } = openLegacyDb(homeDir)
  if (!db || error) return { ok: false, db_path: dbPath, error }
  try {
    const wishRow = db.prepare('SELECT data FROM wishes WHERE id = ?').get(wishId) as { data: string } | undefined
    const parsed = wishRow ? parseWishRow(wishRow.data) : { malformed: true }
    if (!parsed.wish) {
      return {
        ok: false,
        db_path: dbPath,
        error: { code: 'malformed', message: 'legacy wish row is not a valid record' },
      }
    }
    const wish = parsed.wish
    const eventRows = db
      .prepare('SELECT seq, type, created_at FROM wish_events WHERE wish_id = ? ORDER BY seq ASC')
      .all(wishId) as Array<{ seq: number; type: string; created_at: string }>
    const runRows = db
      .prepare('SELECT data, started_at FROM stage_runs WHERE wish_id = ? ORDER BY started_at ASC')
      .all(wishId) as Array<{ data: string; started_at: string }>
    const runs: LegacyWishDetail['runs'] = []
    for (const row of runRows) {
      const runParsed = parseWishRow(row.data)
      if (!runParsed.wish) continue // malformed run rows omitted from detail; flagged in summary integrity
      const run = runParsed.wish
      runs.push({
        id: asString(run.id),
        stage: asString(run.stage),
        status: asString(run.status),
        started_at: asString(run.startedAt) || asString(row.started_at),
        finished_at: typeof run.finishedAt === 'string' ? run.finishedAt : undefined,
      })
    }
    return {
      ok: true,
      db_path: dbPath,
      wishes: [
        {
          ...summary,
          workspace: asString(wish.workspace),
          pack_id: asString(wish.packId),
          created_at: asString(wish.createdAt),
          events: eventRows.map((e) => ({ seq: e.seq, type: e.type, created_at: e.created_at })),
          runs,
        },
      ],
    }
  } finally {
    db.close()
  }
}

export type LegacyWriteGuard =
  | { status: 'safe' }
  | { status: 'blocked'; wish_id: string; reason: string }
  | { status: 'unknown'; reason: string }

/**
 * Legacy in-flight guard for repo writes (use issue identity where possible).
 * - No legacy DB at all → genuinely safe (nothing ever ran locally).
 * - Malformed/unknowable legacy state → explicit refusal, never a silent pass.
 * - Any legacy wish linked to this GitHub repo potentially in flight → blocked.
 * The old host must be stopped before rollout; this guard is the belt to
 * that suspenders. Read access stays fully isolated from this check.
 */
export function checkLegacyWriteGuard(repo: string, homeDir?: string): LegacyWriteGuard {
  const history = readLegacyHistory(homeDir)
  if (history.ok) {
    const repoKey = normalizeRepoRef(repo)
    const match = (history.wishes ?? []).find(
      (w) =>
        w.potentially_in_flight &&
        w.github_ref !== undefined &&
        normalizeRepoRef(w.github_ref.split('#')[0]) === repoKey,
    )
    if (match) {
      return {
        status: 'blocked',
        wish_id: match.wish_id,
        reason:
          'a legacy wish linked to this repo is potentially in flight; ensure the old host is stopped and the wish settled before writing',
      }
    }
    return { status: 'safe' }
  }
  if (history.error?.code === 'not_found') return { status: 'safe' }
  return {
    status: 'unknown',
    reason: 'legacy history is malformed; refusing write because prior execution state cannot be ruled out',
  }
}
