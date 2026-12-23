import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type {
  ReclaimFact,
  RunnerStorageView,
  StorageResponse,
  StorageTrendPoint,
} from '../../api/types'
import type { OpsViewProps } from './contracts'

// 存储与回收 view (issue #628): GET /api/storage with no-store (the shared
// api client), 30s auto refresh + manual refresh. Growth trend is grouped
// by calendar day (last valid sample per day, last 7 days), reclaim
// records cover the deploy fact, per-project git facts and the retention
// preview/run batches, and capacity alerts are always rendered visibly
// (role="alert") — never hidden. A failed refresh keeps the previously
// rendered data and alerts on screen and only surfaces a redacted error
// line; the data is only cleared when the view has never loaded.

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
}

// Fixed safe reason phrases known from the Server/Runner; unknown reasons
// are shown as-is, never guessed.
const REASON_ZH: Record<string, string> = {
  missing: '目录不存在',
  'walk failed': '遍历失败',
  'statfs failed': '磁盘空间采集失败',
  'reclaim failed': '回收失败',
  'prune failed': 'Git 清理失败',
  'gc failed': 'Git gc 失败',
  'collection failed': '采集失败',
  'branch advanced': '分支已推进',
  'deploy blocked': '部署被阻止',
  'active lease: mutations deferred': '活跃租约：变更延后',
  pinned: '已显式 pin 长期保留',
  issue_active: '工单仍在执行',
  'ok': '',
}

function reasonText(reason?: string): string {
  if (!reason || reason === 'ok') return ''
  const zh = REASON_ZH[reason]
  return zh ? `${zh}（${reason}）` : reason
}

function fmtBytes(n: number | null | undefined): string {
  if (typeof n !== 'number' || !Number.isSafeInteger(n) || n < 0) return '未知'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let v = n
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${i === 0 ? v : Math.round(v * 10) / 10} ${units[i]}`
}

function fmtPct(v: number | null | undefined): string {
  if (typeof v !== 'number' || !isFinite(v) || v < 0) return '未知'
  return `${Math.round(v * 10) / 10}%`
}

function fmtTime(iso: string | null | undefined): string {
  if (!iso || isNaN(new Date(iso).getTime())) return '未知'
  return new Date(iso).toLocaleString()
}

function stateText(state?: string): string {
  return STATE_NAMES[state ?? ''] ?? '未知'
}

function asArray<T>(v: T[] | null | undefined): T[] {
  return Array.isArray(v) ? v : []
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

export default function OpsStorage(_props: OpsViewProps) {
  const [data, setData] = useState<StorageResponse | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [updatedAt, setUpdatedAt] = useState<string | null>(null)
  const gen = useRef(0)
  const timer = useRef<ReturnType<typeof setInterval> | null>(null)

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
  const alerts = asArray(data?.alerts)
  const notes = asArray(data?.notes)
  const trend = asArray(data?.trend)
  const endIso = data?.generated_at ?? trend[trend.length - 1]?.at ?? ''
  const days = data ? dailyTrend(trend, endIso) : []
  const covered = days.filter((d) => d.point).length
  const git = data?.git ?? {}
  const gitNames = Object.keys(git).sort()
  const retention = data?.retention

  return (
    <section aria-label="存储与回收" data-testid="ops-storage">
      <div className="flex items-center justify-between">
        <h2 className="text-base font-semibold">存储与回收</h2>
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
          存储视图加载失败：{error}。已保留上次数据，可点击手动刷新重试。
        </div>
      )}
      {!data && !error && <p className="mt-2 text-sm text-inkMuted">正在读取存储数据……</p>}

      {/* 告警必须醒目可见，绝不被默认隐藏。 */}
      {alerts.length > 0 && (
        <div className="mt-3 rounded-lg bg-danger/10 px-3 py-2" data-testid="storage-alerts">
          {alerts.map((a, i) => (
            <p key={i} role="alert" className="text-sm font-semibold text-danger">
              {ALERT_NAMES[a.kind] ?? a.kind} — {a.label}
              {a.detail ? `：${a.detail}` : ''}
            </p>
          ))}
          <p className="mt-1 text-xs text-inkMuted">告警仅提示，不改变交付、并发、审批或队列判定。</p>
        </div>
      )}

      {data && (
        <div className="mt-3 space-y-3">
          <div className="rounded-lg border border-line px-3 py-2 text-sm">
            <h3 className="font-semibold">全局总占用</h3>
            <p>
              总量（{stateText(data.total_state)}）：{' '}
              {data.total_state === 'measured' || data.total_state === 'estimated'
                ? fmtBytes(data.total_bytes)
                : '未知'}
            </p>
          </div>

          <div className="rounded-lg border border-line px-3 py-2 text-sm">
            <h3 className="font-semibold">Runner 存储明细</h3>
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
                  磁盘 {fmtPct(diskPct(r))} · inode {fmtPct(inodePct(r))}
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
            <h3 className="font-semibold">最近 7 天趋势（每日最后一个有效样本）</h3>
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
            <h3 className="font-semibold">回收记录</h3>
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

          {retention && (
            <div className="rounded-lg border border-line px-3 py-2 text-sm" data-testid="storage-retention">
              <h3 className="font-semibold">清理预览与执行记录</h3>
              {asArray(retention.batches).map((b) => (
                <p key={b.batch || b.at}>
                  清理预览批次 {b.scope || '未知范围'}
                  {b.project ? ` · ${b.project}` : ''}
                  {b.issue ? ` #${b.issue}` : ''} · {fmtTime(b.at)} · 预计可回收合计{' '}
                  {fmtBytes(b.estimated_bytes)}
                  {b.failure ? ` · 失败：${b.failure}` : ''}
                </p>
              ))}
              {!asArray(retention.batches).length && (
                <p className="text-inkMuted">尚无清理预览条目。</p>
              )}
              {asArray(retention.runs).map((b) => (
                <p key={b.batch || b.at}>
                  清理执行 {b.scope || '未知范围'}
                  {b.project ? ` · ${b.project}` : ''}
                  {b.issue ? ` #${b.issue}` : ''} · {fmtTime(b.at)} · 实际释放合计{' '}
                  {typeof b.released_bytes === 'number' ? fmtBytes(b.released_bytes) : '未知'}
                  {b.failure ? ` · 失败：${b.failure}` : ''}
                </p>
              ))}
              {!asArray(retention.runs).length && (
                <p className="text-inkMuted">尚无清理执行记录。</p>
              )}
            </div>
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
