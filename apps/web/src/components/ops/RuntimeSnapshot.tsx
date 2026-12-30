import type { MemberSnapshotView } from '../../api/types'
import PixelAvatar from '../PixelAvatar'
import {
  formatDuration,
  isCount,
  isRecord,
  isValidMemberSnapshot,
  memberRoleName,
  memberStateName,
} from './runtimeModel'

// RuntimeSnapshot renders the frozen TeamSnapshot contract shared by the
// runtime overview (teams[].snapshot) and a single issue's collaboration
// view. Every value is rendered as React text, never as raw HTML. Only a
// running member reports elapsed time and watchdog headroom: an in-flight
// tool is watchdog-exempt, otherwise the remaining headroom follows from
// idle time. Other states state their latest activity without inventing a
// remaining time.

function Kv({ label, value }: { label: string; value: string }) {
  return (
    <div className="text-xs">
      <span className="text-inkMuted">{label}：</span>
      <span className="break-words">{value}</span>
    </div>
  )
}

function Badge({ children, tone }: { children: string; tone?: 'ok' | 'off' | 'warn' }) {
  const cls =
    tone === 'ok'
      ? 'bg-ok/10 text-ok'
      : tone === 'off'
        ? 'bg-danger/10 text-danger'
        : tone === 'warn'
          ? 'bg-accentSoft text-accent'
          : 'bg-surface text-inkMuted ring-1 ring-line'
  return <span className={`rounded-full px-2 py-0.5 text-xs ${cls}`}>{children}</span>
}

function stateTone(state: string): 'ok' | 'off' | 'warn' | undefined {
  if (state === 'running') return 'ok'
  if (state === 'queued') return 'warn'
  if (state === 'idle' || state === 'stopped') return 'off'
  return undefined
}

function MemberCard({
  member,
  watchdog,
  rotateBytes,
}: {
  member: MemberSnapshotView
  watchdog?: number
  rotateBytes?: number
}) {
  const running = member.state === 'running'
  const activityLabel =
    running && member.tool_active ? '当前活动（脱敏摘要）' : '最近活动（脱敏摘要）'
  return (
    <div className="rounded-lg bg-surface p-2 ring-1 ring-line">
      <div className="mb-1 flex flex-wrap items-center gap-1">
        <PixelAvatar name={member.id} role={member.role} />
        <span className="text-sm font-medium break-all">{member.id}</span>
        <Badge tone="warn">{memberRoleName(member)}</Badge>
        <Badge tone={stateTone(member.state)}>{memberStateName(member)}</Badge>
      </div>
      {running && <Kv label="本轮耗时" value={formatDuration(member.elapsed_seconds)} />}
      <Kv label={activityLabel} value={member.activity || '未上报'} />
      {running && member.tool_active && (
        <Kv
          label="无进展超时"
          value={`工具执行中（不计无进展超时）· 已空闲 ${formatDuration(member.idle_seconds)}`}
        />
      )}
      {running && !member.tool_active && (
        <Kv
          label="无进展超时"
          value={`已无进展 ${formatDuration(member.idle_seconds)}${
            watchdog === undefined ? '' : ` · 剩余 ${formatDuration(Math.max(0, watchdog - member.idle_seconds))}`
          }`}
        />
      )}
      {rotateBytes !== undefined && rotateBytes > 0 ? (
        <Kv
          label="上下文进度"
          value={`${member.context_bytes} / ${rotateBytes} 字节（${Math.floor(
            (member.context_bytes * 100) / rotateBytes,
          )}%）· 已轮换 ${member.rotations} 次`}
        />
      ) : (
        <Kv
          label="上下文"
          value={`${member.context_bytes} 字节 · 已轮换 ${member.rotations} 次${rotateBytes === 0 ? '（未设轮换阈值）' : ''}`}
        />
      )}
    </div>
  )
}

export default function RuntimeSnapshot({ snapshot }: { snapshot: unknown }) {
  if (!isRecord(snapshot)) {
    return (
      <div role="note" className="rounded-lg bg-danger/10 px-2 py-1 text-xs text-danger">
        运行状态内容异常，已拒绝展示。
      </div>
    )
  }
  const used = isCount(snapshot.used_seconds) ? formatDuration(snapshot.used_seconds) : '未知'
  const limit = isCount(snapshot.limit_seconds)
    ? snapshot.limit_seconds > 0 ? formatDuration(snapshot.limit_seconds) : '无上限'
    : '未知'
  const watchdog = isCount(snapshot.watchdog_seconds) ? snapshot.watchdog_seconds : undefined
  const rotateBytes = isCount(snapshot.rotate_bytes) ? snapshot.rotate_bytes : undefined
  const incomplete = used === '未知' || limit === '未知' || watchdog === undefined ||
    rotateBytes === undefined || typeof snapshot.paused !== 'boolean'
  const members: unknown[] | undefined = Array.isArray(snapshot.members) ? snapshot.members : undefined
  return (
    <div className="mt-2 rounded-lg bg-surface p-2 ring-1 ring-line" data-testid="runtime-snapshot">
      <div className="mb-1 flex flex-wrap items-center gap-2">
        <span className="text-sm font-medium">运行状态</span>
        {snapshot.paused === true && <Badge tone="warn">时长已暂停</Badge>}
      </div>
      {incomplete && <p role="note" className="text-xs text-danger">运行状态的时长或诊断设置缺失或格式异常。</p>}
      <Kv label="已运行 / 时长上限" value={`${used} / ${limit}`} />
      <Kv label="无进展自动中止上限" value={watchdog === undefined ? '未知' : formatDuration(watchdog)} />
      {!members ? (
        <div role="note" className="mt-1 text-xs text-danger">运行状态的成员列表缺失或格式异常。</div>
      ) : members.length ? (
        <div className="mt-2 grid grid-cols-[repeat(auto-fit,minmax(min(100%,13rem),1fr))] gap-2">
          {members.map((member, index) => {
            if (isValidMemberSnapshot(member)) {
              return <MemberCard key={index} member={member} watchdog={watchdog} rotateBytes={rotateBytes} />
            }
            const label = isRecord(member) && typeof member.id === 'string' && member.id
              ? member.id
              : `#${index + 1}`
            return <p key={index} role="note" className="text-xs text-danger [overflow-wrap:anywhere]">成员 {label} 的运行记录格式异常。</p>
          })}
        </div>
      ) : (
        <div className="mt-1 text-xs text-inkMuted">运行状态中没有成员记录。</div>
      )}
    </div>
  )
}
