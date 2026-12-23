import { useCallback, useEffect, useId, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type {
  ReclaimFact,
  RunnerStorageView,
  StorageResponse,
  StorageScopeRef,
  StorageTrendPoint,
} from '../../api/types'
import type { OpsViewProps } from './contracts'
import { LogBudget, StorageInventory } from './StorageInventory'
import {
  StorageAlertLinks,
  StorageCleanup,
  StorageFailures,
  StorageHistory,
  type StorageLocation,
} from './StorageActivity'
import { asArray, fmtBytes, fmtPct, fmtTime, reasonText, scopeText } from './storageDisplay'

const REFRESH_MS = 30_000

const STATE_NAMES: Record<string, string> = {
  measured: '实测',
  estimated: '估算',
  excluded: '已排除',
  missing: '缺失',
  unknown: '未知',
}

const ALERT_NAMES: Record<string, string> = {
  admin_total: '运行目录总占用超过 30 GiB',
  build_cache: '专用构建缓存超过 10 GiB',
  workspace: '单任务工作区超过 5 GiB',
  dead_residue: '已确认死亡的任务残留超过 2 小时',
  reclaim_failures: '自动回收连续失败达到 3 次',
  disk: '整盘空间或 inode 使用率超过 80%',
  deployment: '部署清理',
  log_budget: '本机日志预算规划提醒',
}

function stateText(state?: string): string {
  return STATE_NAMES[state ?? ''] ?? '未知'
}

function finiteNonNegative(v: unknown): number | null {
  return typeof v === 'number' && Number.isFinite(v) && v >= 0 ? v : null
}

function byteCount(v: unknown): number | null {
  const n = finiteNonNegative(v)
  return n !== null && n <= Number.MAX_SAFE_INTEGER ? n : null
}

/** Trend values: with a state field the state wins (unknown/missing ⇒
 * null, never a fabricated 0); legacy data without a state reads the
 * number. */
function trendValue(v: number | null | undefined, state?: string | null): number | null {
  if (state !== undefined && state !== null && state !== '') {
    if (state !== 'measured' && state !== 'estimated') return null
  }
  return finiteNonNegative(v)
}

function trendTotal(p: StorageTrendPoint | null | undefined): number | null {
  if (!p) return null
  const st = p.total_state
  if (st && st !== 'measured' && st !== 'estimated') return null
  return byteCount(p.total_bytes) ?? byteCount(p.admin_bytes)
}

// Calendar days follow the original acquisition timezone (the ISO offset of
// generated_at), so the window does not drift with the browser timezone.
function isoOffsetMinutes(iso: string): number {
  const m = /([+-])(\d{2}):?(\d{2})$/.exec(iso)
  return m ? (m[1] === '-' ? -1 : 1) * (+m[2] * 60 + +m[3]) : 0
}

function serviceDayKey(iso: string, offMin: number): string {
  const d = new Date(Date.parse(iso) + offMin * 60000)
  return `${d.getUTCFullYear()}-${d.getUTCMonth() + 1}-${d.getUTCDate()}`
}

/** Last 7 calendar days ending at `endIso`; each day shows its last valid
 * sample, missing days are reported as such. */
function dailyTrend(
  trend: StorageTrendPoint[],
  endIso: string,
): { label: string; point: StorageTrendPoint | null }[] {
  if (!trend.length) return []
  if (isNaN(Date.parse(endIso))) return []
  const off = isoOffsetMinutes(endIso)
  const byDay = new Map<string, StorageTrendPoint>()
  for (const p of trend) {
    if (!p || typeof p.at !== 'string' || isNaN(new Date(p.at).getTime())) continue
    const key = serviceDayKey(p.at, off)
    const cur = byDay.get(key)
    if (!cur || Date.parse(cur.at) <= Date.parse(p.at)) byDay.set(key, p)
  }
  const end = new Date(Date.parse(endIso) + off * 60000)
  const days: { label: string; point: StorageTrendPoint | null }[] = []
  for (let i = 0; i < 7; i++) {
    const day = new Date(
      Date.UTC(end.getUTCFullYear(), end.getUTCMonth(), end.getUTCDate() - (6 - i)),
    )
    const key = `${day.getUTCFullYear()}-${day.getUTCMonth() + 1}-${day.getUTCDate()}`
    const [y, m, d] = key.split('-').map(Number)
    days.push({
      label: new Date(y, m - 1, d).toLocaleDateString(),
      point: byDay.get(key) ?? null,
    })
  }
  return days
}

function diskPct(r: RunnerStorageView): number | null {
  const d = r?.disk
  if (!d || d.state !== 'measured') return null
  const total = byteCount(d.total_bytes)
  const free = byteCount(d.free_bytes)
  if (!total || free === null || free > total) return null
  return (100 * (total - free)) / total
}

function inodePct(r: RunnerStorageView): number | null {
  const d = r?.disk
  if (!d || d.state !== 'measured') return null
  const total = byteCount(d.inodes_total)
  const free = byteCount(d.inodes_free)
  if (!total || free === null || free > total) return null
  return (100 * (total - free)) / total
}

function factLine(name: string, f: ReclaimFact): string {
  let s = `${name}：最近 ${fmtTime(f.at)}${f.stale ? '（已过期）' : ''}，实际释放 ${
    typeof f.freed_bytes === 'number' ? fmtBytes(f.freed_bytes) : '未知'
  }，预计可回收 ${
    typeof f.reclaimable_bytes === 'number' ? fmtBytes(f.reclaimable_bytes) : '未知'
  }`
  if (f.consecutive_failures > 0) s += `，连续失败 ${f.consecutive_failures} 次`
  const r = reasonText(f.reason)
  if (r) s += `，原因：${r}`
  return s
}

function isCollectionFailure(f: {
  kind?: string
  scope?: StorageScopeRef | null
} | null | undefined): boolean {
  return f != null &&
    (f.kind === 'collection_failed' || f.kind === 'collection_stale' || f.kind === 'permission_denied')
}

export default function OpsStorage(props: OpsViewProps) {
  // Project mode (lockedProject + a selected project) shows only the
  // occupancy that the storage API attributes to this project. Shared
  // caches and Server/Runner scope facts stay on the system view so the
  // same shared bytes are never counted into a project. A locked project
  // view without a project must never fall back to the system scope.
  const locked = !!props.lockedProject
  const currentProject = props.project
  const projectMode = locked && !!currentProject
  const lockedNoProject = locked && !currentProject
  const inProject = (scope?: StorageScopeRef | null) =>
    !!currentProject && scope?.project === currentProject
  const [data, setData] = useState<StorageResponse | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [updatedAt, setUpdatedAt] = useState<string | null>(null)
  const gen = useRef(0)
  const timer = useRef<ReturnType<typeof setInterval> | null>(null)
  const sectionId = useId()
  const [location, setLocation] = useState<StorageLocation | null>(null)
  const clearLocation = () => setLocation(null)

  useEffect(() => {
    if (!location) return
    const id = `${sectionId}-${location.section}`
    const batch = location.batch && document.getElementById(`${id}-batch`)
    const target = batch || document.getElementById(id)
    target?.focus()
  }, [location, sectionId])

  // A locate belongs to the scope it was clicked in; switching project must
  // not leave the old scope filtering (and hiding) the new project's rows.
  useEffect(() => {
    setLocation(null)
  }, [currentProject, locked])

  const stop = useCallback(() => {
    if (timer.current) clearInterval(timer.current)
    timer.current = null
    gen.current++ // invalidate any in-flight response
  }, [])

  const refresh = useCallback(() => {
    const mine = ++gen.current
    apiGet<StorageResponse>('/api/storage')
      .then((d) => {
        if (mine !== gen.current) return
        setData(d)
        setError(null)
        setUpdatedAt(new Date().toLocaleTimeString())
      })
      .catch((err) => {
        if (mine !== gen.current) return
        // Keep the previously rendered data and alerts; only the error
        // line changes.
        setError(err instanceof Error ? err.message : '存储视图加载失败')
      })
  }, [])

  useEffect(() => {
    if (lockedNoProject) {
      stop()
      return
    }
    refresh()
    timer.current = setInterval(refresh, REFRESH_MS)
    return stop
  }, [refresh, stop, lockedNoProject])

  const runners = asArray(data?.runners).filter((r): r is RunnerStorageView => r != null)
  const notes = asArray(data?.notes).filter((n): n is string => typeof n === 'string')
  const trend = asArray(data?.trend).filter((p): p is StorageTrendPoint => p != null)
  const lastTrendAt = [...trend].reverse().find((p) =>
    typeof p.at === 'string' && !isNaN(Date.parse(p.at)))?.at
  const endIso = data?.generated_at && !isNaN(Date.parse(data.generated_at))
    ? data.generated_at
    : (lastTrendAt ?? '')
  const days = data ? dailyTrend(trend, endIso) : []
  const covered = days.filter((d) => d.point).length
  const git = data?.git ?? {}
  const gitNames = Object.keys(git).sort()

  // Project-scoped projections of the same response: every section keeps
  // its existing component interface; only the data passed in narrows.
  // Missing array/list fields stay missing (not []), so Activity can still
  // report an unavailable list instead of claiming a known empty result.
  const alerts = projectMode
    ? (data && Array.isArray(data.alerts)
        ? data.alerts.filter((a) => a != null && inProject(a.scope))
        : data?.alerts)
    : data?.alerts
  const failures = projectMode
    ? (data && Array.isArray(data.failures)
        ? data.failures.filter((f) => f != null && inProject(f.scope))
        : data?.failures)
    : data?.failures
  const inventory = data?.inventory && projectMode
    ? {
        ...data.inventory,
        // No global groups in project mode: only groups the API attributes
        // to this project, never the unattributed shared/machine totals.
        groups: Array.isArray(data.inventory.groups)
          ? data.inventory.groups.filter((g) => g != null && inProject(g.scope))
          : data.inventory.groups,
        entries: Array.isArray(data.inventory.entries)
          ? data.inventory.entries.filter((e) => e != null && inProject(e.scope))
          : data.inventory.entries,
      }
    : data?.inventory
  const retention = data?.retention && projectMode
    ? {
        ...data.retention,
        batches: Array.isArray(data.retention.batches)
          ? data.retention.batches.filter((b) => b != null && b.project === currentProject)
          : data.retention.batches,
        runs: Array.isArray(data.retention.runs)
          ? data.retention.runs.filter((b) => b != null && b.project === currentProject)
          : data.retention.runs,
      }
    : data?.retention
  const history = data?.history && projectMode
    ? {
        ...data.history,
        events: Array.isArray(data.history.events)
          ? data.history.events.filter((e) => e != null && inProject(e.scope))
          : data.history.events,
      }
    : data?.history

  const projectGroupRows = projectMode && inventory && Array.isArray(inventory.groups)
    ? inventory.groups.filter((g) => g != null)
    : null
  let projectTotal: string | null = null
  if (projectMode && data) {
    if (!inventory) {
      projectTotal = '未知（当前接口未提供目录清单）'
    } else if (!projectGroupRows) {
      projectTotal = '未知（分组清单未随本次采集返回）'
    } else if (!projectGroupRows.length) {
      // An empty group list alone does not prove the project uses 0 bytes:
      // missing per-entry records, a failed collection, or a stale snapshot
      // all leave the current total unknown. Server-wide collection failures
      // carry no project scope and are filtered out of the project failure
      // list, so inspect the original failure list too. Only a complete, fresh
      // listing with neither groups nor entries is a real 0.
      const projectEntries = Array.isArray(inventory.entries)
        ? inventory.entries.filter((e) => e != null).length
        : null
      const rawFailures = Array.isArray(data.failures) ? data.failures : []
      const projectCollectionBroken = rawFailures.some(
        (f) => isCollectionFailure(f) && inProject(f.scope))
      const serverCollectionBroken = rawFailures.some(
        (f) => isCollectionFailure(f) &&
          f.scope?.source === 'server' && !f.scope?.project)
      const collectionBroken =
        projectCollectionBroken || serverCollectionBroken || !!inventory.stale
      projectTotal = projectEntries === null
        ? '未知（占用明细未随本次采集返回，不能确认 0 占用）'
        : projectEntries > 0
          ? `未知（无分组合计，但清单中存在该项目的 ${projectEntries} 条实占条目）`
          : collectionBroken
            ? projectCollectionBroken
              ? '未知（该项目采集未成功，不能确认 0 占用）'
              : '未知（Server 目录采集未成功或已过期，不能确认 0 占用）'
            : '0 B（当前目录清单中无该项目的实占分组）'
    } else {
      let known = 0
      let knownGroups = 0
      let hasUnknown = false
      for (const g of projectGroupRows) {
        const bytes = byteCount(g.allocated_bytes)
        if (bytes === null) hasUnknown = true
        else {
          known += bytes
          knownGroups++
        }
      }
      projectTotal = !hasUnknown
        ? fmtBytes(known)
        : knownGroups === 0
          ? '未知（分组合计未随本次采集返回）'
          : `至少 ${fmtBytes(known)}（部分分组实占未知，未计入合计）`
    }
  }
  const inventoryStale = !!inventory?.stale

  const totalState = data?.total_state
  const totalBytes = data
    ? (totalState && totalState !== 'measured' && totalState !== 'estimated'
        ? null
        : byteCount(data.total_bytes))
    : null
  const totalStateLabel = totalState
    ? stateText(totalState)
    : totalBytes === null ? '未知' : '实测'
  const alertList = asArray(alerts)

  return (
    <section aria-label="存储与回收" data-testid="ops-storage">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-baseline gap-1">
          <h2 className="text-base font-semibold">
            存储与回收
            {projectMode && (
              <span data-testid="storage-project-title"> · {currentProject}</span>
            )}
            {lockedNoProject && (
              <span data-testid="storage-project-title"> · 未选择项目</span>
            )}
          </h2>
        </div>
        <div className="flex items-center gap-2">
          {updatedAt && !lockedNoProject && (
            <span className="text-xs text-inkMuted">
              更新于 {updatedAt}，每 30 秒自动刷新
            </span>
          )}
          <button
            type="button"
            onClick={refresh}
            disabled={lockedNoProject}
            className="rounded-md border border-line px-2 py-1 text-sm disabled:opacity-50"
          >
            手动刷新
          </button>
        </div>
      </div>

      {!lockedNoProject && error && (
        <div role="alert" className="mt-2 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          存储视图加载失败：{error}。{data && '已保留上次数据。'}可点击手动刷新重试。
        </div>
      )}
      {!lockedNoProject && !data && !error && (
        <p className="mt-2 text-sm text-inkMuted">正在读取存储数据……</p>
      )}
      {lockedNoProject && (
        <p className="mt-2 text-sm text-inkMuted" data-testid="storage-locked-no-project">
          锁定在项目范围，但当前没有选中的项目，因此不显示系统或共享存储数据。请选择一个项目后查看可归属的占用。
        </p>
      )}

      {projectMode && (
        <p className="mt-2 text-xs text-inkMuted" data-testid="storage-project-scope">
          项目 {currentProject}：只显示可归属到该项目的占用与回收事实。Server 与各 Runner 运行目录及共享缓存占用不计入项目，目录清单由 Server 采集，请在系统存储查看共享范围。
        </p>
      )}
      {projectMode && data && projectTotal !== null && (
        <p className="mt-1 text-sm tabular-nums" data-testid="storage-project-total">
          项目可归属实占合计：{projectTotal}
          {inventoryStale ? '（采集已过期，为上次快照）' : ''}
        </p>
      )}

      {!lockedNoProject && alertList.length > 0 && (
        <div className="mt-3 divide-y divide-line rounded-lg border border-line px-3 py-1" data-testid="storage-alerts">
          {alertList.map((a, i) => (
            <div key={i} className="flex flex-wrap items-start justify-between gap-2 py-2">
              <div className="min-w-0 break-words">
                <p role="alert" className={`text-sm font-semibold ${a.kind === 'log_budget' ? '' : 'text-danger'}`}>
                  {ALERT_NAMES[a.kind] ?? a.kind} · {a.label}
                  {a.detail ? `：${a.detail}` : ''}
                </p>
                {a.scope && <p className="text-xs text-inkMuted">{scopeText(a.scope)}</p>}
              </div>
              <StorageAlertLinks scope={a.scope} onJump={setLocation} />
            </div>
          ))}
        </div>
      )}

      {data && !lockedNoProject && (
        <div className="mt-3 space-y-3">
          {!projectMode && notes.length > 0 && (
            <div className="text-xs text-inkMuted" data-testid="storage-notes">
              {notes.map((n, i) => <p key={i}>{n}</p>)}
            </div>
          )}
          <p className="text-xs text-inkMuted" data-testid="storage-inventory-source">
            目录清单由 Server 采集，实占按来源与 inode 去重；远程 Runner 另显示其各自上报的运行目录总量。
          </p>
          <StorageFailures failures={failures} onJump={setLocation} />
          <StorageInventory inventory={inventory} {...props} />
          <StorageCleanup retention={retention} id={`${sectionId}-preview`}
            location={location?.section === 'preview' ? location : null} onClear={clearLocation} />
          <StorageHistory history={history} runs={retention?.runs} id={`${sectionId}-history`}
            location={location?.section === 'history' ? location : null} onClear={clearLocation} onJump={setLocation} />
          <StorageCleanup retention={retention} id={`${sectionId}-runs`} run
            location={location?.section === 'runs' ? location : null} onClear={clearLocation} />

          {!projectMode && (
            <>
          <LogBudget budget={data.log_budget} />
          <div className="rounded-lg border border-line px-3 py-2 text-sm" data-testid="storage-system-total">
            <h3 className="font-semibold">
              系统共享总占用（Server 与各 Runner 运行目录 + 去重后共享缓存）
            </h3>
            <p>
              总量（{totalStateLabel}）：{totalBytes === null ? '未知' : fmtBytes(totalBytes)}
            </p>
            <p className="text-xs text-inkMuted">
              跨项目共享，不归属单一项目。Server 目录清单由 Server 采集，Runner 运行目录由各 Runner 上报，共享缓存按缓存标识去重。
              {data.server?.stale ? ' Server 目录采集已过期，等待下一轮采集。' : ''}
              {runners.some((r) => r.stale) ? ' 部分 Runner 上报已过期，数值为上次上报。' : ''}
            </p>
          </div>

          <div className="rounded-lg border border-line px-3 py-2 text-sm">
            <h3 className="font-semibold">Runner 存储明细（各 Runner 上报的运行目录与磁盘）</h3>
            {!runners.length && (
              <p className="text-inkMuted">尚无 Runner 存储采集数据：采集数据每 10 分钟上报一次。</p>
            )}
            {runners.map((r) => (
              <div key={r.id} className="mt-2">
                <p className="font-medium">
                  Runner {r.id || '编号未知'}
                  {r.stale ? '（采集已过期）' : ''} · 运行目录总占用（{stateText(r.admin_state)}）：{' '}
                  {r.admin_state === 'measured' || r.admin_state === 'estimated'
                    ? fmtBytes(r.admin_bytes)
                    : '未知'}
                </p>
                <p>
                  磁盘 {fmtPct(diskPct(r))} · 磁盘余量 {fmtBytes(r.disk?.state === 'measured' ? r.disk.free_bytes : null)}
                  {' · '}inode {fmtPct(inodePct(r))}
                </p>
                <p>
                  最近回收：{r.last_reclaim_at ? fmtTime(r.last_reclaim_at) : '暂无回收时间'}
                  {r.freed_bytes === null || r.freed_bytes === undefined
                    ? '，实际释放未知'
                    : `，实际释放 ${fmtBytes(r.freed_bytes)}`}
                </p>
                {r.consecutive_failures > 0 && (
                  <p>
                    连续回收失败 {r.consecutive_failures} 次
                    {r.last_failure ? `：${reasonText(r.last_failure)}` : ''}
                  </p>
                )}
                {r.truncated && <p>条目清单已按上限截断，可能还有未列出的残留。</p>}
              </div>
            ))}
          </div>

          <div className="rounded-lg border border-line px-3 py-2 text-sm" data-testid="storage-trend">
            <h3 className="font-semibold">
              系统共享总量、磁盘与缓存的 7 天趋势（每日最后一个有效样本）
            </h3>
            <p className="text-xs text-inkMuted">
              总量为 Server 与各 Runner 运行目录加去重共享缓存；磁盘与 inode 取各 Runner 中的最大使用率；跨项目共享，不归属单一项目。
            </p>
            {!days.length && (
              <p className="text-inkMuted">历史趋势数据不足，按实际采集展示，不足以判断趋势。</p>
            )}
            {days.map((d, i) => {
              if (!d.point) {
                return (
                  <p key={i} className="text-inkMuted">
                    {d.label}：无采样（缺失）
                  </p>
                )
              }
              const p = d.point
              const total = trendTotal(p)
              const cache = trendValue(p.build_cache_bytes, p.cache_state)
              const diskSt = p.disk_state ?? ''
              const inodeSt = p.inode_state ?? diskSt
              return (
                <p key={i}>
                  {d.label}：总量{' '}
                  {total === null ? '未知' : fmtBytes(total)}
                  {' · '}构建缓存 {fmtBytes(cache)}
                  {' · '}磁盘 {fmtPct(trendValue(p.disk_used_pct, diskSt))}
                  {' · '}inode {fmtPct(trendValue(p.inode_used_pct, inodeSt))}
                </p>
              )
            })}
            {days.length > 0 && (
              <p className="text-inkMuted">
                覆盖天数 {covered}/7 天{covered < 7 ? '（其余缺失）' : ''}
              </p>
            )}
            {days.length > 0 && covered <= 1 && (
              <p className="text-inkMuted" data-testid="storage-trend-insufficient">
                {covered === 1
                  ? '仅 1 天有实测样本，已保留该日实测值，但不足以判断趋势。'
                  : '没有可用采样，不足以判断趋势。'}
              </p>
            )}
          </div>

          <div className="rounded-lg border border-line px-3 py-2 text-sm" data-testid="storage-reclaim">
            <h3 className="font-semibold">回收记录（Server 维护的部署与 Git 回收事实）</h3>
            {data.deploy ? (
              <p>{factLine('部署回收（release-gc）最近一轮（整个安装范围）', data.deploy)}</p>
            ) : (
              <p className="text-inkMuted">
                尚无部署回收事实记录：回收或维护尚未运行，或事实文件不可读。
              </p>
            )}
            {!gitNames.length && (
              <p className="text-inkMuted">
                尚无 Git 维护回收事实记录：回收或维护尚未运行，或事实文件不可读。
              </p>
            )}
            {gitNames.map((name) => (
              <p key={name}>{factLine(`Git 维护回收 ${name}`, git[name])}</p>
            ))}
          </div>
            </>
          )}
        </div>
      )}
    </section>
  )
}
