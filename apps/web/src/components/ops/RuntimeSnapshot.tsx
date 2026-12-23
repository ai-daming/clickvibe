import type { MemberSnapshotView, TeamSnapshotView } from '../../api/types'
import {
  formatDuration,
  isValidTeamSnapshot,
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
  snap,
  member,
}: {
  snap: TeamSnapshotView
  member: MemberSnapshotView
}) {
  const running = member.state === 'running'
  const activityLabel =
    running && member.tool_active ? '当前活动（脱敏摘要）' : '最近活动（脱敏摘要）'
  return (
    <div className="rounded-lg bg-surface p-2 ring-1 ring-line">
      <div className="mb-1 flex flex-wrap items-center gap-1">
        <span className="text-sm font-medium break-all">{member.id}</span>
        <Badge tone="warn">{memberRoleName(member)}</Badge>
        <Badge tone={stateTone(member.state)}>{memberStateName(member)}</Badge>
      </div>
      {running && <Kv label="本轮耗时" value={formatDuration(member.elapsed_seconds)} />}
      <Kv label={activityLabel} value={member.activity || '无'} />
      {running && member.tool_active && (
        <Kv
          label="无进展超时"
          value={`工具执行中（不计无进展超时）· 已空闲 ${formatDuration(member.idle_seconds)}`}
        />
      )}
      {running && !member.tool_active && (
        <Kv
          label="无进展超时"
          value={`已无进展 ${formatDuration(member.idle_seconds)} · 剩余 ${formatDuration(
            Math.max(0, snap.watchdog_seconds - member.idle_seconds),
          )}`}
        />
      )}
      {snap.rotate_bytes > 0 ? (
        <Kv
          label="上下文进度"
          value={`${member.context_bytes} / ${snap.rotate_bytes} 字节（${Math.floor(
            (member.context_bytes * 100) / snap.rotate_bytes,
          )}%）· 已轮换 ${member.rotations} 次`}
        />
      ) : (
        <Kv
          label="上下文"
          value={`${member.context_bytes} 字节 · 已轮换 ${member.rotations} 次（未设轮换阈值）`}
        />
      )}
    </div>
  )
}

export default function RuntimeSnapshot({ snapshot }: { snapshot: TeamSnapshotView }) {
  if (!isValidTeamSnapshot(snapshot)) {
    return (
      <div role="note" className="rounded-lg bg-danger/10 px-2 py-1 text-xs text-danger">
        运行状态内容异常，已拒绝展示。
      </div>
    )
  }
  return (
    <div className="mt-2 rounded-lg bg-surface p-2 ring-1 ring-line" data-testid="runtime-snapshot">
      <div className="mb-1 flex flex-wrap items-center gap-2">
        <span className="text-sm font-medium">运行状态</span>
        {snapshot.paused && <Badge tone="warn">时长已暂停</Badge>}
      </div>
      <Kv
        label="已运行 / 时长上限"
        value={`${formatDuration(snapshot.used_seconds)} / ${
          snapshot.limit_seconds > 0 ? formatDuration(snapshot.limit_seconds) : '无上限'
        }`}
      />
      <Kv label="无进展自动中止上限" value={formatDuration(snapshot.watchdog_seconds)} />
      {snapshot.members.length ? (
        <div className="mt-2 grid gap-2 sm:grid-cols-2">
          {snapshot.members.map((m, i) => (
            <MemberCard key={`${m.id}-${i}`} snap={snapshot} member={m} />
          ))}
        </div>
      ) : (
        <div className="mt-1 text-xs text-inkMuted">运行状态中没有成员记录。</div>
      )}
    </div>
  )
}
