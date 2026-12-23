import type { OpsLocateTarget } from '../ops/contracts'
import { fmtMs, shortSha } from './format'
import { eventTimeMs } from './logEvents'
import { logTarget } from './locateTargets'
import type { TimelineRange } from './timeline'
import { describeTimelineEvent, type TimelineGroup } from './timelineDescribe'
import type { TimelineState } from './useReplayTimeline'
import { Badge, LocateBtn, Note } from './ui'

// The single-issue timeline section (issue #646). It fetches nothing until
// requested; the surrounding collaboration replay stays rendered while this
// section loads, fails, is cancelled or reports archive gaps.

function groupTone(g: TimelineGroup): 'ok' | 'off' | 'warn' | 'info' | undefined {
  switch (g) {
    case 'intake':
      return 'ok'
    case 'rework':
      return 'off'
    case 'wait':
    case 'approval':
      return 'warn'
    case 'review':
    case 'delivery':
    case 'channel':
      return 'info'
    default:
      return undefined
  }
}

function RangeBlock({
  range,
  state,
}: {
  range: TimelineRange | null
  state: TimelineState
}) {
  return (
    <div className="rounded-lg bg-surfaceRaised p-2 text-xs ring-1 ring-line" data-testid="collab-timeline-range">
      <div className="flex flex-wrap items-center gap-2">
        <span>已加载 {state.events.length} 条记录</span>
        {state.coverage?.snapshot && <span className="font-mono">快照 {shortSha(state.coverage.snapshot)}</span>}
        {state.coverage?.through && <span>覆盖截至 {state.coverage.through}</span>}
        {state.complete === true && !state.nextCursor && state.dropped === 0 && (
          <Badge tone="ok">索引范围完整</Badge>
        )}
        {state.complete === true && state.nextCursor && <Badge tone="info">当前页无缺口（更早记录未加载）</Badge>}
        {state.complete === false && <Badge tone="warn">范围不完整：存在缺口</Badge>}
        {state.legacy && <Badge tone="warn">旧版接口：完整性未知</Badge>}
      </div>
      {range && (
        <div className="mt-1 space-y-0.5">
          {range.elapsedMs !== undefined ? (
            <div data-testid="collab-timeline-elapsed">
              真实经过（按日志事件）：{fmtMs(range.elapsedMs)}
              {range.startAt && range.endAt ? ` · ${range.startAt} → ${range.endAt}` : ''}
            </div>
          ) : (
            <div data-testid="collab-timeline-elapsed">真实经过：未计算出</div>
          )}
          <div className="text-inkMuted">{range.note}</div>
        </div>
      )}
      {state.complete === false && state.incomplete && state.incomplete.length > 0 && (
        <ul className="mt-1 list-disc space-y-0.5 pl-5 text-inkMuted" data-testid="collab-timeline-gaps">
          {state.incomplete.map((g, i) => (
            <li key={`${g.scope}-${i}`}>
              未扫描范围 {g.scope}：{g.reason}
              {g.from || g.to ? `（${g.from || '时间未知'} ~ ${g.to || '时间未知'}）` : ''}
            </li>
          ))}
        </ul>
      )}
      {state.complete === false && !(state.incomplete && state.incomplete.length > 0) && (
        <p className="mt-1 text-inkMuted">服务端标记范围不完整，但未给出具体缺口（未伪报完整）。</p>
      )}
      {state.legacy && (
        <p className="mt-1 text-inkMuted">旧版日志接口未提供覆盖范围与完整性信息，不能确认记录完整。</p>
      )}
      {state.dropped > 0 && (
        <p className="mt-1 text-inkMuted">解析时跳过 {state.dropped} 条异常记录（未展示，不代表不存在）。</p>
      )}
      {state.nextCursor && (
        <p className="mt-1 text-inkMuted">仍有更早的日志记录未加载；加载完整前不能确认工单起点与完整经过。</p>
      )}
    </div>
  )
}

export default function CollabTimeline({
  project,
  issue,
  state,
  range,
  onLoad,
  onLoadOlder,
  onCancel,
  onLocate,
}: {
  project: string
  issue: string
  state: TimelineState
  range: TimelineRange | null
  onLoad: () => void
  onLoadOlder: () => void
  onCancel: () => void
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const loading = state.status === 'loading'
  const rows = state.events.map((ev) => describeTimelineEvent(ev))
  return (
    <section aria-label="工单时间线" className="space-y-2" data-testid="collab-timeline">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-sm font-medium">工单时间线（消息 → 建单 → 并行执行 → 等待/返工 → 审查 → 交付）</h3>
        {state.status === 'idle' && (
          <button
            type="button"
            onClick={onLoad}
            className="rounded-md bg-accent px-3 py-1 text-xs text-white hover:opacity-90"
          >
            加载工单时间线
          </button>
        )}
        {state.status === 'ready' && (
          <div className="flex flex-wrap gap-2">
            <button
              type="button"
              onClick={onLoad}
              disabled={state.olderLoading}
              className="rounded-md border border-line px-2 py-1 text-xs disabled:opacity-50"
            >
              刷新时间线
            </button>
            {state.olderLoading && (
              <button
                type="button"
                onClick={onCancel}
                className="rounded-md border border-line px-2 py-1 text-xs"
              >
                取消
              </button>
            )}
          </div>
        )}
      </div>
      <p className="text-xs text-inkMuted">
        按需读取本工单日志（每次最近 200 条，可继续加载更早记录）；正文与原件不在此展开，行内可跳转到日志或原件。读取失败、取消或存在归档缺口时只影响本区，不阻断上方复盘。
      </p>

      {state.status === 'idle' && (
        <p className="text-sm text-inkMuted">时间线尚未加载（未采集不按 0：真实经过等待上方显示为尚未计算）。</p>
      )}

      {loading && (
        <div className="flex flex-wrap items-center gap-2 text-sm text-inkMuted" data-testid="collab-timeline-loading">
          <span>正在读取日志时间线…</span>
          <button type="button" onClick={onCancel} className="rounded-md border border-line px-2 py-1 text-xs">
            取消加载
          </button>
        </div>
      )}

      {state.status === 'cancelled' && (
        <div className="space-y-2" data-testid="collab-timeline-cancelled">
          <Note tone="warn">{state.notice ?? '已取消加载日志时间线；本次结果未展示，完整性未知。'}</Note>
          <button
            type="button"
            onClick={onLoad}
            className="rounded-md border border-line px-2 py-1 text-xs"
          >
            重新加载时间线
          </button>
        </div>
      )}

      {state.status === 'error' && (
        <div className="space-y-2" data-testid="collab-timeline-error">
          <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
            读取日志时间线失败：{state.error || '未知错误'}
          </div>
          <p className="text-xs text-inkMuted">失败仅限时间线区；上方协作复盘、成员与审查保持可用。未展示任何不完整结果。</p>
          <button type="button" onClick={onLoad} className="rounded-md border border-line px-2 py-1 text-xs">
            重试时间线
          </button>
        </div>
      )}

      {state.status === 'ready' && (
        <>
          <RangeBlock range={range} state={state} />
          {state.notice && <Note tone="warn">{state.notice}</Note>}
          {state.olderError && (
            <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-xs text-danger">
              加载更早记录失败：{state.olderError}（当前只显示已加载部分，完整性未知）
            </div>
          )}
          {state.nextCursor && (
            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={onLoadOlder}
                disabled={state.olderLoading}
                className="rounded-md border border-line px-2 py-1 text-xs disabled:opacity-50"
              >
                {state.olderLoading ? '正在加载更早记录…' : '加载更早记录'}
              </button>
              {state.olderLoading && (
                <button type="button" onClick={onCancel} className="rounded-md border border-line px-2 py-1 text-xs">
                  取消
                </button>
              )}
            </div>
          )}

          {rows.length === 0 ? (
            <p className="text-sm text-inkMuted">
              没有已加载的日志记录（可能确实为空，或历史已被压缩/缺口未扫描；请结合上方完整性提示判断）。
            </p>
          ) : (
            <ol className="space-y-2" data-testid="collab-timeline-list">
              {rows.map((row) => {
                const ts = eventTimeMs(row.ev)
                return (
                  <li
                    key={row.ev.id}
                    data-testid="collab-timeline-row"
                    data-group={row.group}
                    className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line"
                  >
                    <div className="flex flex-wrap items-center gap-2 text-xs">
                      <span className="font-mono" title={row.ev.time}>
                        {row.ev.time || '时间未记录'}
                      </span>
                      {ts === null && <Badge tone="warn">时间异常/未记录</Badge>}
                      <Badge tone={groupTone(row.group)}>{row.groupLabel}</Badge>
                      <span className="font-medium">{row.title}</span>
                      <span className="ml-auto font-mono text-inkMuted" title={row.ev.id}>
                        #{shortSha(row.ev.id)}
                      </span>
                    </div>
                    {row.ev.archive_phase && (
                      <div className="text-xs text-inkMuted">归档阶段：{row.ev.archive_phase}</div>
                    )}
                    {row.details.length > 0 && (
                      <ul className="mt-1 space-y-0.5 text-xs">
                        {row.details.map((d, i) => (
                          <li key={i} className="break-words">
                            {d}
                          </li>
                        ))}
                      </ul>
                    )}
                    {row.ev.attachments && row.ev.attachments.length > 0 && (
                      <ul className="mt-1 space-y-1 text-xs">
                        {row.ev.attachments.map((att) => (
                          <li key={att.digest} className="flex flex-wrap items-center gap-2">
                            <span className="font-mono" title={att.digest}>
                              附件 {shortSha(att.digest)}
                            </span>
                            <span>类型：{att.kind || '未记录'}</span>
                            <span>留存状态：{att.status || '未记录'}</span>
                            {att.pinned && <Badge tone="ok">已长期保留</Badge>}
                            <LocateBtn
                              label="按附件定位日志"
                              target={logTarget(project, issue, { digest: att.digest })}
                              onLocate={onLocate}
                            />
                          </li>
                        ))}
                      </ul>
                    )}
                    <div className="mt-1">
                      <LocateBtn
                        label="在日志中定位此记录"
                        title="带着该事件的定位参数跳到日志视图，查看原文/导出"
                        target={logTarget(project, issue, row.locate)}
                        onLocate={onLocate}
                      />
                    </div>
                  </li>
                )
              })}
            </ol>
          )}
        </>
      )}
    </section>
  )
}
