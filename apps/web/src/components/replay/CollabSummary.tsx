import RuntimeSnapshot from '../ops/RuntimeSnapshot'
import type { ReplayReport, ReplayRecap } from './contracts'
import { fmtMs, fmtSeconds, roleName, waitKindName } from './format'
import type { TimelineRange } from './timeline'
import { Badge, Kv, safeHref } from './ui'

// Summary of the replay's time & state semantics (issue #646):
// - real elapsed comes only from authoritative events (or the live server
//   run clock), never from summed role durations;
// - recap.phase_ms is per-role cumulative model time and may exceed the
//   wall-clock duration because members run in parallel;
// - wait fields keep their own meaning: first is the start, next is the
//   planned retry instant (never an end), and a missing value is never 0.

function fmtCount(v: number | undefined): string {
  if (v === undefined) return '未记录'
  return String(v)
}

function RecapStats({ recap }: { recap: ReplayRecap }) {
  return (
    <div className="grid gap-1 sm:grid-cols-2">
      <Kv label="模型调用轮次">{fmtCount(recap.model_rounds)}</Kv>
      <Kv label="无进展看门狗中止">{fmtCount(recap.watchdog_terminations)}</Kv>
      <Kv label="上下文轮换">{fmtCount(recap.context_rotations)}</Kv>
      <Kv label="熔断中断">{fmtCount(recap.circuit_breaks)}</Kv>
      <Kv label="连续队列失败">{fmtCount(recap.queue_drifts)}</Kv>
    </div>
  )
}

export default function CollabSummary({
  report,
  range,
  timelineStatus,
}: {
  report: ReplayReport
  range: TimelineRange | null
  timelineStatus: string
}) {
  const p = report.progress
  const snap = report.snapshot
  const recap = report.recap
  const wait = report.wait
  const issueHref = safeHref(p?.issue_url)
  const prHref = safeHref(p?.pr_url)

  const running = snap ? snap.members.filter((m) => m.state === 'running').length : 0
  const queued = snap ? snap.members.filter((m) => m.state === 'queued').length : 0
  const idle = snap ? snap.members.filter((m) => m.state === 'idle').length : 0
  const stopped = snap ? snap.members.filter((m) => m.state === 'stopped').length : 0

  return (
    <div className="space-y-3" data-testid="collab-summary">
      {p && (
        <div className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
          <div className="flex flex-wrap items-center gap-2">
            <strong>{p.stage}</strong>
            {p.terminal === true && <Badge tone="ok">已完成终态</Badge>}
            {p.needs_action ? <Badge tone="warn">需要人工操作</Badge> : <Badge tone="info">无需人工操作</Badge>}
          </div>
          <p className="mt-1 text-inkMuted">{p.pulse}</p>
          {p.active_at && <p className="text-xs text-inkMuted">最近活跃：{p.active_at}</p>}
          {(issueHref || prHref) && (
            <div className="mt-1 flex flex-wrap gap-3 text-xs">
              {issueHref && (
                <a href={issueHref} target="_blank" rel="noopener noreferrer" className="text-accent underline">
                  查看 GitHub Issue
                </a>
              )}
              {prHref && (
                <a href={prHref} target="_blank" rel="noopener noreferrer" className="text-accent underline">
                  查看 PR
                </a>
              )}
            </div>
          )}
          {p.milestones && p.milestones.length > 0 && (
            <div className="mt-2">
              <div className="text-xs text-inkMuted">最近里程碑（服务端摘要，最新在前）</div>
              <ul className="mt-1 space-y-0.5 text-xs">
                {p.milestones.map((m, i) => (
                  <li key={`${m.at}-${i}`}>
                    <span className="font-mono">{m.at}</span> · {m.actor} · {m.summary}
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      )}

      {report.latest_event && (
        <div className="text-xs text-inkMuted" data-testid="collab-latest-event">
          最近归档事件：
          {report.latest_event.time || '时间未记录'} · {report.latest_event.kind || '类型未记录'} ·{' '}
          {report.latest_event.agent || '执行者未记录'}
        </div>
      )}

      <section
        aria-label="耗时与等待口径"
        data-testid="collab-timing"
        className="space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
      >
        <h3 className="text-sm font-medium">耗时与等待口径</h3>

        <div className="space-y-1">
          <div className="text-xs">
            <span className="text-inkMuted">真实经过：</span>
            {range ? (
              range.elapsedMs !== undefined ? (
                <span data-testid="collab-real-elapsed">
                  {fmtMs(range.elapsedMs)}
                  {range.startAt && range.endAt ? `（${range.startAt} 至 ${range.endAt}）` : ''}
                </span>
              ) : (
                <span data-testid="collab-real-elapsed">未计算出真实经过</span>
              )
            ) : (
              <span data-testid="collab-real-elapsed">
                {timelineStatus === 'loading'
                  ? '正在加载日志时间线…'
                  : timelineStatus === 'idle'
                    ? '尚未加载日志时间线（未采集不按 0：需读取团队启动与交付完成事件）'
                    : '未计算出真实经过'}
              </span>
            )}
          </div>
          {range && <p className="text-xs text-inkMuted">{range.note}</p>}
          {snap && (
            <p className="text-xs text-inkMuted">
              当前运行活跃计时（服务端快照）：{fmtSeconds(snap.used_seconds)} /{' '}
              {snap.limit_seconds > 0 ? fmtSeconds(snap.limit_seconds) : '无上限'}
              {snap.paused ? ' · 时长已暂停' : ''}；这是本轮运行计时，不是模型累计耗时。
            </p>
          )}
        </div>

        <div className="border-t border-line pt-2">
          <div className="text-xs font-medium">累计模型调用耗时（按角色分别求和）</div>
          {recap?.phase_ms && Object.keys(recap.phase_ms).length > 0 ? (
            <div className="mt-1 grid gap-1 sm:grid-cols-3" data-testid="collab-cumulative">
              <Kv label="Lead 累计">{fmtMs(recap.phase_ms.lead)}</Kv>
              <Kv label="Worker 累计">{fmtMs(recap.phase_ms.worker)}</Kv>
              <Kv label="Reviewer 累计">{fmtMs(recap.phase_ms.reviewer)}</Kv>
            </div>
          ) : (
            <p className="text-xs text-inkMuted" data-testid="collab-cumulative">
              耗时汇总未记录（旧记录或未配对到模型调用，未采集不按 0）。
            </p>
          )}
          <p className="mt-1 text-xs text-inkMuted">
            累计值按角色求和，可因并行成员超过真实经过时间；它不是工单经过时长，也不用于倒推等待时长。
          </p>
        </div>

        <div className="border-t border-line pt-2">
          <div className="text-xs font-medium">成员并行与等待（服务端实时快照）</div>
          {snap ? (
            <>
              <p className="text-xs" data-testid="collab-parallel">
                执行中 {running} 人 · 排队等待 {queued} 人 · 空闲 {idle} 人 · 已停止 {stopped} 人
              </p>
              <RuntimeSnapshot snapshot={snap} />
            </>
          ) : report.active_session ? (
            <p className="text-xs text-inkMuted">存在进行中的运行，但尚未收到运行状态快照；成员并行/等待状态未知。</p>
          ) : (
            <p className="text-xs text-inkMuted">当前没有进行中的运行快照（历史运行需通过日志时间线查看事件顺序）。</p>
          )}
        </div>

        <div className="border-t border-line pt-2">
          <div className="text-xs font-medium">自动等待（持久化退避事实）</div>
          {wait ? (
            <div className="mt-1 space-y-1" data-testid="collab-wait">
              <Kv label="等待类型">{waitKindName(wait.kind)}</Kv>
              <Kv label="重试序号">{wait.count === undefined ? '未记录' : `第 ${wait.count} 次`}</Kv>
              {wait.reason && <Kv label="原因">{wait.reason}</Kv>}
              <Kv label="本次等待开始">
                {wait.first ? (
                  wait.first
                ) : (
                  <span className="text-inkMuted">未记录</span>
                )}
              </Kv>
              <Kv label="计划再试时刻（不是结束时间）">
                {wait.next ? (
                  wait.next
                ) : (
                  <span className="text-inkMuted">未记录</span>
                )}
              </Kv>
              {wait.explicit_until && <Kv label="明确截止时间">{wait.explicit_until}</Kv>}
              {wait.progress && <Kv label="等待进度">{wait.progress}</Kv>}
              {wait.rewrite && (
                <Kv label="重写重试标记">
                  已记录（仅在一次已证实未发出的外部写入后允许重发一次，不代表回执）
                </Kv>
              )}
              {wait.fault && <Badge tone="warn">故障等待</Badge>}
              {wait.approval && <Badge tone="warn">等待人工批准</Badge>}
              <p className="text-xs text-inkMuted">
                等待结束时间未记录时不推算等待时长；next 只是计划再试时刻。
              </p>
            </div>
          ) : (
            <p className="text-xs text-inkMuted" data-testid="collab-wait">
              未记录当前自动等待（字段缺省表示未记录或当前无等待，不能据此断言从未等待）。
            </p>
          )}
        </div>

        <div className="border-t border-line pt-2">
          <div className="text-xs font-medium">运行与守卫统计</div>
          {recap ? (
            <div className="mt-1">
              <RecapStats recap={recap} />
            </div>
          ) : (
            <p className="text-xs text-inkMuted">运行统计未记录（旧记录可能缺失，未采集不按 0）。</p>
          )}
          {recap?.phase_ms && (
            <p className="mt-1 text-xs text-inkMuted">
              参与累计的角色：{Object.keys(recap.phase_ms).map(roleName).join('、')}
            </p>
          )}
        </div>
      </section>
    </div>
  )
}
