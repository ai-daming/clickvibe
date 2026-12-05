import type { RepoUsage } from '@/api/stats'

/**
 * Deterministic, locale-independent formatting for the stats cards. Values
 * are rendered without environment-dependent separators so QA matches and
 * SSR output stay stable.
 */

/** Group thousands with `,` without relying on ICU/locale behavior. */
export function formatCount(value: number): string {
  const rounded = Math.round(value)
  const sign = rounded < 0 ? '-' : ''
  const digits = Math.abs(rounded).toString()
  return sign + digits.replace(/\B(?=(\d{3})+(?!\d))/g, ',')
}

export function formatPercent(fraction: number): string {
  return `${Math.round(fraction * 100)}%`
}

/** One-decimal number: 1.25 → "1.3". */
export function formatAverage(value: number): string {
  return (Math.round(value * 10) / 10).toFixed(1)
}

/** One decimal, times sign: 1.25 → "1.3×", 0 → "0.0×" (a meaningful zero). */
export function formatRatio(ratio: number): string {
  return `${formatAverage(ratio)}×`
}

/** Concise wall-clock duration: 900000 → "15m", 4500 → "5s", 500 → "500ms". */
export function formatDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  const totalSeconds = Math.round(ms / 1000)
  if (totalSeconds < 60) return `${totalSeconds}s`
  const minutes = Math.floor(totalSeconds / 60)
  if (minutes < 60) {
    const seconds = totalSeconds % 60
    return seconds === 0 ? `${minutes}m` : `${minutes}m ${seconds}s`
  }
  const hours = Math.floor(minutes / 60)
  if (hours < 48) {
    const rest = minutes % 60
    return rest === 0 ? `${hours}h` : `${hours}h ${rest}m`
  }
  return `${Math.floor(hours / 24)}d ${hours % 24}h`
}

/** Deterministic UTC rendering of the daemon's ISO window start. */
export function formatWindowFrom(from: string): string {
  const date = new Date(from)
  if (Number.isNaN(date.getTime())) return ''
  return `${date.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}

export interface TokenTotals {
  input: number
  output: number
  overall: number
}

/** Sum input/output/overall tokens across the window's usage rows. */
export function sumTokenTotals(usage: readonly RepoUsage[]): TokenTotals {
  let input = 0
  let output = 0
  for (const row of usage) {
    input += row.tokens_in
    output += row.tokens_out
  }
  return { input, output, overall: input + output }
}
