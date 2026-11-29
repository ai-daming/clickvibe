import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import type { StageRun, Wish, WishEvent } from '../core/types.ts'

export interface WishStore {
  createWish(wish: Wish): void
  getWish(id: string): Wish | undefined
  listWishes(): Wish[]
  saveWish(wish: Wish): void
  deleteWish(id: string): boolean
  appendEvent(wishId: string, type: string, payload: Record<string, unknown>, createdAt?: string): WishEvent
  listEvents(wishId: string, afterSeq?: number): WishEvent[]
  saveRun(run: StageRun): void
  getRun(id: string): StageRun | undefined
  listRuns(wishId: string): StageRun[]
  reconcileInterruptedRuns(now?: string): number
  close(): void
}

export class SqliteWishStore implements WishStore {
  private readonly db: DatabaseSync

  constructor(dbPath: string) {
    if (dbPath !== ':memory:') {
      mkdirSync(path.dirname(dbPath), { recursive: true })
    }
    this.db = new DatabaseSync(dbPath)
    this.db.exec(`
      PRAGMA journal_mode = WAL;
      PRAGMA synchronous = NORMAL;
      CREATE TABLE IF NOT EXISTS wishes (
        id TEXT PRIMARY KEY,
        data TEXT NOT NULL,
        updated_at TEXT NOT NULL
      );
      CREATE TABLE IF NOT EXISTS wish_events (
        seq INTEGER PRIMARY KEY AUTOINCREMENT,
        wish_id TEXT NOT NULL,
        type TEXT NOT NULL,
        payload TEXT NOT NULL,
        created_at TEXT NOT NULL
      );
      CREATE INDEX IF NOT EXISTS idx_wish_events_wish_seq ON wish_events (wish_id, seq);
      CREATE TABLE IF NOT EXISTS stage_runs (
        id TEXT PRIMARY KEY,
        wish_id TEXT NOT NULL,
        status TEXT NOT NULL,
        data TEXT NOT NULL,
        started_at TEXT NOT NULL
      );
      CREATE INDEX IF NOT EXISTS idx_stage_runs_wish ON stage_runs (wish_id, started_at);
    `)
  }

  createWish(wish: Wish): void {
    this.db
      .prepare('INSERT INTO wishes (id, data, updated_at) VALUES (?, ?, ?)')
      .run(wish.id, JSON.stringify(wish), wish.updatedAt)
  }

  getWish(id: string): Wish | undefined {
    const row = this.db.prepare('SELECT data FROM wishes WHERE id = ?').get(id) as { data: string } | undefined
    return row ? (JSON.parse(row.data) as Wish) : undefined
  }

  listWishes(): Wish[] {
    const rows = this.db.prepare('SELECT data FROM wishes ORDER BY updated_at DESC').all() as { data: string }[]
    return rows.map((row) => JSON.parse(row.data) as Wish)
  }

  saveWish(wish: Wish): void {
    this.db
      .prepare(
        'INSERT INTO wishes (id, data, updated_at) VALUES (?, ?, ?) ON CONFLICT(id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at',
      )
      .run(wish.id, JSON.stringify(wish), wish.updatedAt)
  }

  deleteWish(id: string): boolean {
    const res = this.db.prepare('DELETE FROM wishes WHERE id = ?').run(id)
    this.db.prepare('DELETE FROM wish_events WHERE wish_id = ?').run(id)
    this.db.prepare('DELETE FROM stage_runs WHERE wish_id = ?').run(id)
    return Number(res.changes) > 0
  }

  appendEvent(
    wishId: string,
    type: string,
    payload: Record<string, unknown>,
    createdAt: string = new Date().toISOString(),
  ): WishEvent {
    const result = this.db
      .prepare('INSERT INTO wish_events (wish_id, type, payload, created_at) VALUES (?, ?, ?, ?)')
      .run(wishId, type, JSON.stringify(payload), createdAt)
    return {
      seq: Number(result.lastInsertRowid),
      wishId,
      type,
      payload,
      createdAt,
    }
  }

  listEvents(wishId: string, afterSeq = 0): WishEvent[] {
    const rows = this.db
      .prepare(
        'SELECT seq, wish_id, type, payload, created_at FROM wish_events WHERE wish_id = ? AND seq > ? ORDER BY seq ASC',
      )
      .all(wishId, afterSeq) as Array<{
      seq: number
      wish_id: string
      type: string
      payload: string
      created_at: string
    }>
    return rows.map((row) => ({
      seq: row.seq,
      wishId: row.wish_id,
      type: row.type,
      payload: JSON.parse(row.payload) as Record<string, unknown>,
      createdAt: row.created_at,
    }))
  }

  saveRun(run: StageRun): void {
    this.db
      .prepare(
        'INSERT INTO stage_runs (id, wish_id, status, data, started_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET status = excluded.status, data = excluded.data',
      )
      .run(run.id, run.wishId, run.status, JSON.stringify(run), run.startedAt)
  }

  getRun(id: string): StageRun | undefined {
    const row = this.db.prepare('SELECT data FROM stage_runs WHERE id = ?').get(id) as { data: string } | undefined
    return row ? (JSON.parse(row.data) as StageRun) : undefined
  }

  listRuns(wishId: string): StageRun[] {
    const rows = this.db
      .prepare('SELECT data FROM stage_runs WHERE wish_id = ? ORDER BY started_at ASC')
      .all(wishId) as { data: string }[]
    return rows.map((row) => JSON.parse(row.data) as StageRun)
  }

  reconcileInterruptedRuns(now: string = new Date().toISOString()): number {
    const running = this.db.prepare("SELECT data FROM stage_runs WHERE status = 'running'").all() as { data: string }[]
    let count = 0
    for (const row of running) {
      const run = JSON.parse(row.data) as StageRun
      const updatedRun: StageRun = {
        ...run,
        status: 'failed',
        error: 'interrupted_by_restart',
        finishedAt: now,
      }
      this.saveRun(updatedRun)
      const wish = this.getWish(run.wishId)
      if (wish && wish.activeRunId === run.id) {
        const updatedWish: Wish = {
          ...wish,
          activeRunId: undefined,
          status: 'blocked',
          blockedReason: `Stage ${run.stage} was interrupted by host restart and requires resume`,
          updatedAt: now,
        }
        this.saveWish(updatedWish)
        this.appendEvent(wish.id, 'run.interrupted', { runId: run.id, stage: run.stage }, now)
      }
      count += 1
    }
    return count
  }

  close(): void {
    this.db.close()
  }
}
