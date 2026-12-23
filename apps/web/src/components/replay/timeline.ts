// Timeline range summary and pagination merge (issue #646). Real elapsed
// is only computed from authoritative team-start and deliver-confirmed
// events over a complete loaded range; it is never derived from the
// per-role cumulative model time.
import type { ReplayLogEvent } from './logEvents'
import { eventTimeMs } from './logEvents'

export const TIMELINE_PAGE_SIZE = 200

export interface TimelineRange {
  loaded: number
  oldestMs?: number
  newestMs?: number
  startAt?: string
  endAt?: string
  elapsedMs?: number
  state: 'complete' | 'gapped' | 'partial' | 'legacy' | 'unknown'
  note: string
}

/**
 * Summarise the loaded timeline range. Real elapsed is computed only from
 * authoritative events (team `start` to `deliver/confirmed`), never from
 * the per-role cumulative model time.
 */
export function summarizeTimeline(
  events: ReplayLogEvent[],
  opts: { complete?: boolean; legacy: boolean; hasMore: boolean; dropped: number },
): TimelineRange {
  let oldestMs: number | undefined
  let newestMs: number | undefined
  let startAt: string | undefined
  let startMs: number | undefined
  let endAt: string | undefined
  let endMs: number | undefined
  for (const ev of events) {
    const ms = eventTimeMs(ev)
    if (ms === null) continue
    if (oldestMs === undefined || ms < oldestMs) oldestMs = ms
    if (newestMs === undefined || ms > newestMs) newestMs = ms
    if (ev.kind === 'start' && ev.agent === 'team' && ev.role === 'system') {
      if (startMs === undefined || ms < startMs) {
        startMs = ms
        startAt = ev.time
      }
    }
    if (ev.kind === 'delivery' && ev.to === 'deliver/confirmed') {
      if (endMs === undefined || ms > endMs) {
        endMs = ms
        endAt = ev.time
      }
    }
  }
  const range: TimelineRange = {
    loaded: events.length,
    oldestMs,
    newestMs,
    startAt,
    endAt,
    state: 'unknown',
    note: '',
  }
  if (opts.hasMore) {
    range.state = opts.complete === false ? 'gapped' : 'partial'
    range.note = '仍有更早的日志记录尚未加载，不能确认完整起点；加载更早记录后再确认工单真实经过。'
    return range
  }
  if (startMs === undefined || endMs === undefined) {
    range.state = opts.legacy ? 'legacy' : opts.complete === false ? 'gapped' : 'unknown'
    const missing =
      startMs === undefined && endMs === undefined
        ? '未找到团队启动事件与交付完成确认事件'
        : startMs === undefined
          ? '未找到团队启动事件（旧记录或压缩归档可能缺失）'
          : '未找到交付完成确认事件（可能尚未交付或历史缺失）'
    range.note = `${missing}，无法计算真实经过；缺失不按 0 处理。`
    return range
  }
  if (endMs < startMs) {
    range.state = 'unknown'
    range.note = '交付完成事件早于团队启动事件，时段异常，未计算真实经过。'
    return range
  }
  range.elapsedMs = endMs - startMs
  if (opts.legacy) {
    range.state = 'legacy'
    range.note = '按已读取的团队启动与交付完成事件计算；旧版接口未提供完整性信息，可能不是完整经过。'
  } else if (opts.complete === false) {
    range.state = 'gapped'
    range.note = '按已读取的团队启动与交付完成事件计算；归档存在未扫描缺口，区间可能不完整。'
  } else if (opts.dropped > 0) {
    // Skipped unparseable records mean the interval cannot be proven whole.
    range.state = 'gapped'
    range.note = `按已读取的团队启动与交付完成事件计算；另有 ${opts.dropped} 条解析异常记录被跳过，不能确认区间完整。`
  } else {
    range.state = 'complete'
    range.note = '按团队启动事件至交付完成确认事件计算（真实经过，不等于模型累计耗时或等待时长）。'
  }
  return range
}

// Merge an older page in front of the current rows, de-duplicating by id.
// The operator drives paging one cursor at a time, so no cap ever silently
// drops records here: every skipped record would falsely let the range
// present itself as complete.
export function mergeOlderEvents(current: ReplayLogEvent[], older: ReplayLogEvent[]): ReplayLogEvent[] {
  const seen = new Set(current.map((e) => e.id))
  const merged: ReplayLogEvent[] = []
  for (const ev of older) {
    if (seen.has(ev.id)) continue
    seen.add(ev.id)
    merged.push(ev)
  }
  return merged.concat(current)
}
