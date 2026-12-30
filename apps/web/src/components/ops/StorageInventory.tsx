import { useId, useState } from 'react'
import type { ReactNode } from 'react'
import type {
  StorageGrowthWindow,
  StorageInventoryView,
  StorageLogBudgetView,
} from '../../api/types'
import type { OpsViewProps } from './contracts'
import { asArray, fmtBytes, fmtPct, fmtTime, retentionReasonLabel, scopeText, pendingText } from './storageDisplay'

const KIND_NAMES: Record<string, string> = {
  online_events: '在线事件',
  issue_archive: '工单日志归档',
  native_sessions: '原生会话记录',
  system_evidence: '系统留证',
  index: '索引',
  artifacts: '成果材料',
  workspace: '工作区',
  cache: '缓存',
  temporary_copy: '临时副本',
}

const RETENTION_NAMES: Record<string, string> = {
  permanent: '永久保留',
  expiring: '限期保留',
  rebuildable: '可重建',
  unknown: '留存规则未知',
}

function growthText(window?: StorageGrowthWindow): string {
  if (!window) return '未知'
  const { bytes_per_day: rate, measured_days: days } = window
  // Same sampling rule as the collector: a daily rate only becomes credible
  // once the first and last samples are at least a day apart, so a single
  // measured day can never back one. Historical rows may omit measured_days;
  // a numeric rate without a known span is likewise not a credible average.
  const measured = typeof days === 'number' && Number.isFinite(days) ? days : null
  const trusted = typeof rate === 'number' && Number.isFinite(rate) && measured !== null && measured >= 2
  const coverage = measured !== null ? `实测 ${measured} 天` : '实测天数未知'
  if (!trusted) {
    return measured === 1
      ? `样本不足（${coverage}）`
      : `未知（样本不足，${coverage}）`
  }
  const sign = rate < 0 ? '−' : rate > 0 ? '+' : ''
  return `${sign}${fmtBytes(Math.abs(rate))}/天（${coverage}）`
}

export function LogBudget({ budget }: { budget?: StorageLogBudgetView }) {
  const used = budget?.allocated_bytes
  const limit = budget?.limit_bytes
  const allocated = fmtBytes(used)
  const pct = typeof used === 'number' && limit ? (100 * used) / limit : null
  return (
    <section aria-label="本机日志预算" className="rounded-lg border border-line px-3 py-3 text-sm">
      <h3 className="font-semibold">本机日志预算</h3>
      {budget ? (
        <>
          <div className="mt-2 grid gap-2 sm:grid-cols-2">
            <div className="rounded-md border border-line p-3">
              <p className="text-xs text-inkMuted">预算 {fmtBytes(limit)}</p>
              <p className="mt-1 text-lg font-semibold tabular-nums">
                实占{allocated === '未知' ? '未知' : ` ${allocated} · ${fmtPct(pct)}`}
              </p>
              <p className="mt-1 text-xs text-inkMuted">
                {budget.at ? `采集于 ${fmtTime(budget.at)}` : '采集时间未知'}
              </p>
            </div>
            <div className="rounded-md border border-line p-3">
              <p className="text-xs text-inkMuted">预计触及预算</p>
              <p className="mt-1 font-semibold">
                {budget.projected_limit_at ? fmtTime(budget.projected_limit_at) : '触线时间未知'}
              </p>
              <p className="mt-1 text-xs text-inkMuted">
                使用达到 {fmtPct(budget.warning_pct)} 或预计 {budget.warning_days} 天内触线时提醒。
              </p>
            </div>
          </div>
          <dl className="my-2 grid gap-2 tabular-nums sm:grid-cols-2">
            <div><dt className="text-xs text-inkMuted">7 天日均实占变化</dt><dd>{growthText(budget.growth?.days_7)}</dd></div>
            <div><dt className="text-xs text-inkMuted">30 天日均实占变化</dt><dd>{growthText(budget.growth?.days_30)}</dd></div>
          </dl>
          <p className="text-xs text-inkMuted">
            日均变化与触线日期随实测更新。预算只计入 Server 本机在线事件、工单日志归档、原生会话与系统留证，用于容量规划。
            整机磁盘余量、inode 与构建缓存有各自的告警。到达预算后仍保留证据和唯一原件。
          </p>
        </>
      ) : <p className="text-inkMuted">当前接口未提供本机日志预算和 7／30 天实占趋势。</p>}
    </section>
  )
}

function InventoryTable({ title, columns, children }: {
  title: string
  columns: string[]
  children: ReactNode
}) {
  return (
    <div className="mt-3 overflow-x-auto" role="group" aria-label={title} tabIndex={0}>
      <table className="w-full border-collapse text-left tabular-nums [&_td]:border-t [&_td]:border-line [&_td]:p-2 [&_td]:align-top [&_th]:p-2">
        <caption className="pb-1 text-left font-semibold">{title}</caption>
        <thead className="text-xs text-inkMuted">
          <tr>{columns.map((label) => <th key={label} scope="col">{label}</th>)}</tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  )
}

export function StorageInventory({ inventory, projects, project, onProjectChange, onOpenIssue, lockedProject }: {
  inventory?: StorageInventoryView
} & Pick<OpsViewProps, 'projects' | 'project' | 'onProjectChange' | 'onOpenIssue' | 'lockedProject'>) {
  const [kind, setKind] = useState('')
  const [reason, setReason] = useState('')
  const filterId = useId()
  // Project page context: the scope is fixed to the current project, so the
  // selector is hidden and only rows whose scope.project matches verifiably
  // are shown. Shared caches and system-wide usage never carry a project,
  // so they are never attributed to the project here.
  const groups = asArray(inventory?.groups)
  const entries = asArray(inventory?.entries)
  const rows = [...groups, ...entries]
  // Historical rows may lack scope entirely; they keep their other known
  // fields and are shown only under the full range, never attributed to a
  // project. With lockedProject an empty project admits no rows at all.
  const projectOptions = [...new Set([...projects, project, ...rows.map((row) => row.scope?.project ?? '')])]
    .filter(Boolean).sort()
  const match = (row: (typeof rows)[number]) =>
    (lockedProject
      ? project !== '' && row.scope?.project === project
      : (!project || row.scope?.project === project)) && (!kind || row.kind === kind)
  const visibleGroups = groups.filter(match)
  const matchingEntries = entries.filter(match)
  const reasonOptions = [...new Set(matchingEntries.map((entry) => entry.reason).filter(Boolean))]
  const selectedReason = reasonOptions.includes(reason) ? reason : ''
  const visibleEntries = matchingEntries.filter((entry) => !selectedReason || entry.reason === selectedReason)

  const heading = lockedProject ? '当前项目占用明细' : '按项目和类型查看占用'
  return (
    <section aria-label={heading} className="rounded-lg border border-line px-3 py-3 text-sm">
      <h3 className="font-semibold">{heading}</h3>
      {inventory ? (
        <>
          <p className="mt-1 text-xs text-inkMuted">
            采集于 {fmtTime(inventory.at)}。实占按来源和数据归属去重，分组合计来自完整范围。
          </p>
          {lockedProject && (
            <p className="mt-1 text-xs text-inkMuted">
              仅显示可核实归属到项目 {project || '（未选择）'} 的占用。共享缓存、系统占用等无项目归属的数据不归入单个项目，
              请在系统与管理查看。
            </p>
          )}
          {!lockedProject && project && (
            <p className="mt-1 text-xs text-inkMuted">
              已按项目 {project} 筛选；共享缓存、系统占用等无项目归属的占用不计入该项目，分组合计仍来自完整范围。
            </p>
          )}
          {inventory.stale && <p className="mt-1 font-medium text-danger">采集已过期，以下为上次快照。</p>}
          {inventory.truncated && <p className="mt-1 text-inkMuted">明细已截断，分组合计仍按完整范围展示。</p>}
          <div className="mt-2 flex flex-wrap gap-3">
            {!lockedProject && (
              <div className="flex items-center gap-2">
                <label htmlFor={`${filterId}-project`}>项目</label>
                <select id={`${filterId}-project`} className="min-w-28 rounded-md border border-line bg-transparent px-2 py-1" value={project}
                  onChange={(event) => {
                    setReason('')
                    onProjectChange(event.target.value)
                  }}>
                  <option value="">全部项目</option>
                  {projectOptions.map((p) => <option key={p}>{p}</option>)}
                </select>
              </div>
            )}
            <div className="flex items-center gap-2">
              <label htmlFor={`${filterId}-kind`}>存储类型</label>
              <select id={`${filterId}-kind`} className="min-w-28 rounded-md border border-line bg-transparent px-2 py-1" value={kind}
                onChange={(event) => {
                  setReason('')
                  setKind(event.target.value)
                }}>
                <option value="">全部类型</option>
                {Object.entries(KIND_NAMES).map(([key, label]) => <option key={key} value={key}>{label}</option>)}
              </select>
            </div>
            <div className="flex items-center gap-2">
              <label htmlFor={`${filterId}-reason`}>留存原因</label>
              <select id={`${filterId}-reason`} className="min-w-28 rounded-md border border-line bg-transparent px-2 py-1"
                value={selectedReason} onChange={(event) => setReason(event.target.value)}>
                <option value="">全部原因</option>
                {reasonOptions.map((value) => (
                  <option key={value} value={value}>{retentionReasonLabel(value)}</option>
                ))}
              </select>
            </div>
          </div>
          {selectedReason && <p className="mt-1 text-xs text-inkMuted">留存原因只筛选占用明细，分组合计仍涵盖该组的全部留存类型。</p>}
          <InventoryTable title="分组实占" columns={['来源与项目', '类型', '实际占盘', '7 天日均', '30 天日均']}>
            {visibleGroups.map((row) => (
              <tr key={JSON.stringify([row.scope, row.kind])}>
                <td>{scopeText(row.scope)}</td>
                <td>{KIND_NAMES[row.kind] ?? row.kind}</td>
                <td className="whitespace-nowrap font-semibold">{fmtBytes(row.allocated_bytes)}</td>
                <td>{growthText(row.growth?.days_7)}</td>
                <td>{growthText(row.growth?.days_30)}</td>
              </tr>
            ))}
            {!visibleGroups.length && (
              <tr><td colSpan={5}>
                {lockedProject
                  ? '当前项目暂无可核实归属的分组占用。'
                  : '当前筛选范围暂无分组数据。'}
              </td></tr>
            )}
          </InventoryTable>
          <InventoryTable title="最大工单及其他占用明细"
            columns={['来源与工单', '类型', '压缩前', '压缩后／当前文件', '实际占盘', '留存与积压']}>
            {visibleEntries.map((row) => {
              const { project: p, issue } = row.scope ?? {}
              return (
                <tr key={JSON.stringify([row.scope, row.kind, row.retention, row.reason, row.expires_at])}>
                  <td>
                    <div>{scopeText(row.scope)}</div>
                    {p && issue && (
                      <button type="button" className="underline underline-offset-2"
                        onClick={() => onOpenIssue(p, issue)} aria-label={`打开 ${p} #${issue}`}>
                        打开工单
                      </button>
                    )}
                  </td>
                  <td>{KIND_NAMES[row.kind] ?? row.kind}</td>
                  <td className="whitespace-nowrap">{fmtBytes(row.logical_bytes)}</td>
                  <td className="whitespace-nowrap">{fmtBytes(row.stored_bytes)}</td>
                  <td className="whitespace-nowrap font-semibold">{fmtBytes(row.allocated_bytes)}</td>
                  <td>
                    <div>{RETENTION_NAMES[row.retention] ?? RETENTION_NAMES.unknown}</div>
                    <div className="text-xs text-inkMuted">原因：{retentionReasonLabel(row.reason)}</div>
                    {row.retention === 'expiring' || row.expires_at
                      ? <div className="text-xs text-inkMuted">到期日：{fmtTime(row.expires_at)}</div>
                      : null}
                    <div className="text-xs text-inkMuted">{pendingText(row.pending_supplement)}</div>
                  </td>
                </tr>
              )
            })}
            {!visibleEntries.length && (
              <tr><td colSpan={6}>
                {lockedProject
                  ? '当前项目暂无可核实归属的占用明细。共享缓存与系统占用不归入单个项目。'
                  : '当前筛选范围暂无占用明细。'}
              </td></tr>
            )}
          </InventoryTable>
        </>
      ) : <p className="text-inkMuted">当前接口未提供项目、类型和工单占用明细。</p>}
    </section>
  )
}
