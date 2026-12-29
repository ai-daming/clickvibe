import type { Item } from '../api/types'

export type IssueRunClock = Pick<Item, 'run_seconds' | 'run_started_at' | 'run_until'>

export function nonNegativeSeconds(value: unknown): number {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? Math.floor(value) : 0
}

function instant(value: string | undefined): number {
  return typeof value === 'string' ? Date.parse(value) : Number.NaN
}

export function hasOpenRun(clock: IssueRunClock): boolean {
  return Number.isFinite(instant(clock.run_started_at))
}

export function hasRunClock(clock: IssueRunClock): boolean {
  const seconds = clock.run_seconds
  return (typeof seconds === 'number' && Number.isFinite(seconds) && seconds >= 0) || hasOpenRun(clock)
}

/** Settled seconds plus whole seconds in the authoritative open segment. */
export function runSecondsAt(clock: IssueRunClock, now: number): number {
  const settled = nonNegativeSeconds(clock.run_seconds)
  const start = instant(clock.run_started_at)
  if (!Number.isFinite(start) || !Number.isFinite(now)) return settled
  const until = instant(clock.run_until)
  const end = Number.isFinite(until) ? Math.min(now, until) : now
  return settled + Math.max(0, Math.floor((end - start) / 1000))
}

/** Copy these fields together, including absent fields that stop a clock. */
export function itemRunClock(item: Item): IssueRunClock {
  return {
    run_seconds: item.run_seconds,
    run_started_at: item.run_started_at,
    run_until: item.run_until,
  }
}
