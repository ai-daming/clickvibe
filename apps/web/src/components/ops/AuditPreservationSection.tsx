import type { AuditGapView } from '../../api/types'
import type { RuntimeViewProps } from './contracts'
import { formatTime } from './runtimeModel'

// 审计留证 (#706 ported): redacted facts only, rendered as React text, never
// raw HTML. Absent on a legacy server means no section at all. Warn lines
// distinguish facts held for supplement (recovered automatically, no external
// action redone) from unpreserved facts that a restart cannot rebuild.
function auditGapRow(g: AuditGapView, key: number) {
  const at = g.preserved_at || g.at
  const atText = at
    ? `${g.preserved_at ? '保全时间' : '时间'}：${formatTime(at)}`
    : ''
  return (
    <div key={key} data-testid="runtime-audit-gap" className="rounded-md bg-surface px-2 py-1 text-xs">
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="text-inkMuted">{g.scope === '*' ? '未路由（*）' : g.scope}</span>
        {g.event_id && <code className="break-all">{g.event_id}</code>}
      </div>
      {atText && <div className="text-inkMuted">{atText}</div>}
      <div className="break-words">原因：{g.reason}</div>
    </div>
  )
}

export default function AuditPreservationSection({ status }: RuntimeViewProps) {
  const audit = status.audit_preservation
  if (audit === undefined) return null
  const pending = audit.pending || 0
  const unpreserved = audit.unpreserved || 0
  const diag = typeof audit.diagnostic === 'string' ? audit.diagnostic : ''
  const gaps = Array.isArray(audit.gaps) ? audit.gaps : []
  return (
    <section
      aria-label="审计留证"
      data-testid="runtime-audit"
      className="space-y-2 rounded-lg bg-surface p-3 ring-1 ring-line"
    >
      <h3 className="text-sm font-semibold">审计留证</h3>
      {audit.complete && pending === 0 && unpreserved === 0 && !diag ? (
        <p className="text-sm text-inkMuted">审计留证完整：没有待补或无法保全的事实。</p>
      ) : (
        <div className="space-y-2">
          {pending > 0 && (
            <div
              data-testid="runtime-audit-pending"
              className="rounded-md bg-accentSoft px-2 py-1 text-sm text-accent"
            >
              审计待补 {pending} 条：事实已保全，归档恢复后自动补齐，不重做外部动作。
            </div>
          )}
          {pending > 0 && gaps.map((g, i) => auditGapRow(g, i))}
          {pending > 0 && audit.truncated && (
            <div className="text-xs text-inkMuted" data-testid="runtime-audit-truncated">
              待补记录超过显示上限，仅列出前 {gaps.length} 条。
            </div>
          )}
          {(unpreserved > 0 || audit.last_unpreserved) && (
            <>
              <div
                data-testid="runtime-audit-unpreserved"
                className="rounded-md bg-danger/10 px-2 py-1 text-sm text-danger"
              >
                审计无法保全 {`${unpreserved > 0 ? unpreserved : 1} 条：事实未落盘，进程重启后无法重建，请查看诊断。`}
              </div>
              {audit.last_unpreserved && auditGapRow(audit.last_unpreserved, -1)}
            </>
          )}
          {diag && (
            <div data-testid="runtime-audit-diagnostic" className="rounded-md bg-danger/10 px-2 py-1 text-sm text-danger">
              审计保全状态异常：{diag}
            </div>
          )}
          {pending === 0 && unpreserved === 0 && !diag && !audit.complete && (
            <div className="rounded-md bg-accentSoft px-2 py-1 text-sm text-accent">
              审计留证状态未完整确认。
            </div>
          )}
        </div>
      )}
    </section>
  )
}
