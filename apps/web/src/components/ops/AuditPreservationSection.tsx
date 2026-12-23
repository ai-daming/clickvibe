import type { AuditGapView } from '../../api/types'
import AuditDecisions from './AuditDecisions'
import type { RuntimeViewProps } from './contracts'
import { formatTime, type RuntimeAudit } from './runtimeModel'

export default function AuditPreservationSection({ status, onOpenIssue, onLocate }: RuntimeViewProps) {
  const audit = status.audit_preservation
  const problems = status.problems?.audit
  return (
    <div className="space-y-4">
      <section
        aria-label="审计留证概况"
        data-testid="runtime-audit"
        className="space-y-3 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
      >
        <h3 className="text-sm font-semibold">保全概况</h3>
        {audit
          ? <PreservationFacts audit={audit} hasProblems={Boolean(problems?.length)} onOpenIssue={onOpenIssue} />
          : !problems?.length && <p className="text-sm text-inkMuted">未收到审计留证快照。</p>}
      </section>
      <AuditDecisions onOpenIssue={onOpenIssue} onLocate={onLocate} />
    </div>
  )
}

function PreservationFacts({
  audit, hasProblems, onOpenIssue,
}: {
  audit: RuntimeAudit
  hasProblems: boolean
  onOpenIssue: RuntimeViewProps['onOpenIssue']
}) {
  const { pending, complete, unpreserved, last_unpreserved: last, diagnostic, gaps = [], truncated } = audit
  const hasPendingCount = pending !== undefined && pending > 0
  const hasPendingDetails = gaps.length > 0 || truncated
  const hasUnpreserved = Boolean(unpreserved || last)
  return (
    <>
      {(hasPendingCount || hasPendingDetails) && (
        <section className="space-y-2">
          <p data-testid="runtime-audit-pending" className="rounded-md bg-accentSoft px-3 py-2 text-sm text-accent">
            审计保全暂存{hasPendingCount ? ` ${pending} 条` : '明细'}
          </p>
          {gaps.map((gap, index) => (
            <AuditGapRow
              key={index}
              gap={gap}
              label={gap.preserved_at ? '已保全待补' : '保全状态未确认'}
              onOpenIssue={onOpenIssue}
            />
          ))}
          {truncated && (
            <p className="text-xs text-inkMuted" data-testid="runtime-audit-truncated">
              暂存记录超过显示上限，本次显示 {gaps.length} 条明细。
            </p>
          )}
        </section>
      )}
      {hasUnpreserved && (
        <section className="space-y-2">
          <p data-testid="runtime-audit-unpreserved" className="rounded-md bg-danger/10 px-3 py-2 text-sm text-danger">
            审计无法保全{unpreserved ? ` ${unpreserved} 条` : ''}：事实未落盘，进程重启后无法重建，请查看诊断。
          </p>
          {last && <AuditGapRow gap={last} label="最近一次无法保全" onOpenIssue={onOpenIssue} />}
        </section>
      )}
      {diagnostic && (
        <p data-testid="runtime-audit-diagnostic" className="break-words rounded-md bg-danger/10 px-3 py-2 text-sm text-danger">
          审计保全状态异常：{diagnostic}
        </p>
      )}
      {pending === 0 && !hasPendingDetails && !hasUnpreserved && !diagnostic && !hasProblems && (
        <p className="text-sm text-inkMuted">
          {complete ? '审计留证完整：没有待补或无法保全的事实。' : '审计留证状态未完整确认。'}
        </p>
      )}
    </>
  )
}

function AuditGapRow({
  gap, label, onOpenIssue,
}: {
  gap: AuditGapView
  label: string
  onOpenIssue: RuntimeViewProps['onOpenIssue']
}) {
  const { scope, event_id: eventId, preserved_at: preserved, at, reason } = gap
  const unrouted = !scope || scope === '*' || (scope.startsWith('issue:') && !scope.includes('#'))
  const source = !unrouted && /^([^#]+)#([1-9]\d*)$/.exec(scope)
  const time = preserved || at
  return (
    <div data-testid="runtime-audit-gap" className="space-y-1 rounded-md bg-surface px-3 py-2 text-xs">
      <div className="flex flex-wrap items-center gap-2">
        <span className="font-medium">{label}</span>
        {unrouted && <span className="font-medium">未归属 · 系统范围</span>}
        {scope && scope !== '*' && <span className="break-all text-inkMuted">{scope}</span>}
        {eventId && <code className="break-all">{eventId}</code>}
      </div>
      {time && <p className="text-inkMuted">{preserved ? '保全时间' : '时间'}：{formatTime(time)}</p>}
      <p className="break-words">原因：{reason}</p>
      {source && (
        <button type="button" className="min-h-8 text-accent hover:underline" onClick={() => onOpenIssue(source[1], source[2])}>
          打开来源工单
        </button>
      )}
    </div>
  )
}
