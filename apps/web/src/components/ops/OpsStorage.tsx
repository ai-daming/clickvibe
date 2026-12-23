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

/** Trend values: with a state field the state wins (unknown/missing ⇒
 * null, never a fabricated 0); legacy data without a state reads the
 * number. */
function trendValue(v: number | null | undefined, state?: string | null): number | null {
  if (state !== undefined && state !== null && state !== '') {
    return state === 'measured' || state === 'estimated'
      ? typeof v === 'number'
        ? v
        : null
      : null
  }
  return typeof v === 'number' ? v : null
}

function trendTotal(p: StorageTrendPoint): number | null {
  const st = p.total_state
  if (st && st !== 'measured' && st !== 'estimated') return null
  if (typeof p.total_bytes === 'number') return p.total_bytes
  return typeof p.admin_bytes === 'number' ? p.admin_bytes : null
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
  const off = isoOffsetMinutes(endIso)
  const byDay = new Map<string, StorageTrendPoint>()
  for (const p of trend) {
    if (isNaN(new Date(p.at).getTime())) continue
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
  const d = r.disk
  if (!d || d.state !== 'measured' || d.total_bytes <= 0) return null
  return (100 * (d.total_bytes - d.free_bytes)) / d.total_bytes
}

function inodePct(r: RunnerStorageView): number | null {
  const d = r.disk
  if (!d || d.state !== 'measured' || d.inodes_total <= 0) return null
  return (100 * (d.inodes_total - d.inodes_free)) / d.inodes_total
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

export default function OpsStorage(props: OpsViewProps) {
  // Project mode (lockedProject + a selected project) shows only the
  // occupancy that the storage API attributes to this project. Shared
  // caches, whole-machine and Runner facts stay on the system view so the
  // same shared bytes are never counted into a project.
  const projectMode = !!props.lockedProject && !!props.project
  const currentProject = props.project
  const inProject = (scope?: StorageScopeRef | null) =>
    !!scope && scope.project === currentProject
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
    refresh()
    timer.current = setInterval(refresh, REFRESH_MS)
    return stop
  }, [refresh, stop])

  const runners = asArray(data?.runners)
  const alertsAll = asArray(data?.alerts)
  const notes = asArray(data?.notes)
  const trend = asArray(data?.trend)
  const endIso = data?.generated_at ?? trend[trend.length - 1]?.at ?? ''
  const days = data ? dailyTrend(trend, endIso) : []
  const covered = days.filter((d) => d.point).length
  const git = data?.git ?? {}
  const gitNames = Object.keys(git).sort()

  // Project-scoped projections of the same response: every section keeps
  // its existing component interface; only the data passed in narrows.
  const alerts = projectMode ? alertsAll.filter((a) => inProject(a.scope)) : alertsAll
  const failures = projectMode
    ? asArray(data?.failures).filter((f) => inProject(f.scope))
    : data?.failures
  const inventory = data?.inventory && projectMode
    ? {
        ...data.inventory,
        // No global groups in project mode: only groups the API attributes
        // to this project, never the unattributed shared/machine totals.
        groups: asArray(data.inventory.groups).filter((g) => inProject(g.scope)),
        entries: asArray(data.inventory.entries).filter((e) => inProject(e.scope)),
      }
    : data?.inventory
  const retention = data?.retention && projectMode
    ? {
        ...data.retention,
        batches: asArray(data.retention.batches).filter((b) => b.project === currentProject),
        runs: asArray(data.retention.runs).filter((b) => b.project === currentProject),
      }
    : data?.retention
  const history = data?.history && projectMode
    ? { ...data.history, events: asArray(data.history.events).filter((e) => inProject(e.scope)) }
    : data?.history
  const projectGroups = projectMode ? asArray(inventory?.groups) : []
  const knownAllocated = projectGroups.reduce(
    (sum, g) => (typeof g.allocated_bytes === 'number' ? sum + g.allocated_bytes : sum),
    0,
  )
  const hasUnknownAllocated = projectGroups.some((g) => typeof g.allocated_bytes !== 'number')

  return (
    <section aria-label="存储与回收" data-testid="ops-storage">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-base font-semibold">
          {projectMode ? `存储与回收 · ${currentProject}` : '存储与回收'}
        </h2>
        <div className="flex items-center gap-2">
          {updatedAt && (
            <span className="text-xs text-inkMuted">
              更新于 {updatedAt}，每 30 秒自动刷新
            </span>
          )}
          <button
            type="button"
            onClick={refresh}
            className="rounded-md border border-line px-2 py-1 text-sm"
          >
            手动刷新
          </button>
        </div>
      </div>

      {error && (
        <div role="alert" className="mt-2 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          存储视图加载失败：{error}。{data && '已保留上次数据。'}可点击手动刷新重试。
        </div>
      )}
      {!data && !error && <p className="mt-2 text-sm text-inkMuted">正在读取存储数据……</p>}

      {projectMode && (
        <p className="mt-2 text-xs text-inkMuted" data-testid="storage-project-scope">
          项目 {currentProject}：只显示可归属到该项目的占用与回收事实。整机、Server、Runner 与共享缓存占用不计入项目，请在系统存储查看。
        </p>
      )}
      {projectMode && projectGroups.length > 0 && (
        <p className="mt-1 text-sm tabular-nums" data-testid="storage-project-total">
          项目可归属实占合计：
          {hasUnknownAllocated
            ? knownAllocated > 0
              ? `至少 ${fmtBytes(knownAllocated)}（部分分组实占未知，未计入合计）`
              : '未知（分组合计未随本次采集返回）'
            : fmtBytes(knownAllocated)}
        </p>
      )}

      {alerts.length > 0 && (
        <div className="mt-3 divide-y divide-line rounded-lg border border-line px-3 py-1" data-testid="storage-alerts">
          {alerts.map((a, i) => (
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

      {data && (
        <div className="mt-3 space-y-3">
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
          <div className="rounded-lg border border-line px-3 py-2 text-sm">
            <h3 className="font-semibold">整机总占用（Server 本机，跨项目共享）</h3>
            <p>
              总量（{stateText(data.total_state)}）：{' '}
              {data.total_state === 'measured' || data.total_state === 'estimated'
                ? fmtBytes(data.total_bytes)
                : '未知'}
            </p>
          </div>

          <div className="rounded-lg border border-line px-3 py-2 text-sm">
            <h3 className="font-semibold">Runner 存储明细（各 Runner 本机）</h3>
            {!runners.length && (
              <p className="text-inkMuted">尚无 Runner 存储采集数据：采集数据每 10 分钟上报一次。</p>
            )}
            {runners.map((r) => (
              <div key={r.id} className="mt-2">
                <p className="font-medium">
                  Runner {r.id}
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
              运行目录、磁盘与缓存的 7 天趋势（每日最后一个有效样本；整机范围，含共享缓存，不归属单一项目）
            </h3>
            {!days.length && <p className="text-inkMuted">历史趋势数据不足，按实际采集展示。</p>}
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
          </div>

          <div className="rounded-lg border border-line px-3 py-2 text-sm" data-testid="storage-reclaim">
            <h3 className="font-semibold">回收记录（Server 本机回收事实）</h3>
            {data.deploy ? (
              <p>{factLine('部署回收（release-gc）最近一轮', data.deploy)}</p>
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

          {notes.map((n, i) => (
            <p key={i} className="text-xs text-inkMuted">
              {n}
            </p>
          ))}
        </div>
      )}
    </section>
  )
}
