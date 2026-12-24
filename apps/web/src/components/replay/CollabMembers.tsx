import type { OpsLocateTarget } from '../ops/contracts'
import type {
  ReplayArtifact,
  ReplayDelegation,
  ReplayMember,
  ReplayReport,
} from './contracts'
import { roleName, shortSha } from './format'
import { logTarget, usageTarget } from './locateTargets'
import { Badge, Kv, LocateBtn, Note } from './ui'

// Members and their delegation rounds (issue #646). Instances stay keyed by
// (session, id) exactly as the Server projects them: same-named members of
// different runs are never merged, and a missing identity or review linkage
// is shown as missing instead of guessed.

function roundIsRework(r: ReplayDelegation): boolean {
  return r.round > 1 || (r.failures ?? 0) > 0 || r.stopped === true
}

function ArtifactLine({
  project,
  issue,
  member,
  art,
  onLocate,
}: {
  project: string
  issue: string
  member: ReplayMember
  art: ReplayArtifact
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const retention = art.artifact_status ?? art.status
  return (
    <li className="flex flex-wrap items-center gap-2 text-xs">
      <span>共享原件：{art.file || '文件名未记录'}</span>
      <span className="font-mono" title={art.digest}>
        摘要 {art.digest ? shortSha(art.digest) : '未记录'}
      </span>
      {art.round !== undefined && <span>第 {art.round} 轮</span>}
      <span>留存状态：{retention || '未记录'}</span>
      {art.artifact_pinned && <Badge tone="ok">已长期保留</Badge>}
      {art.digest && (
        <LocateBtn
          label="按原件定位日志"
          target={logTarget(project, issue, {
            digest: art.digest,
            session: member.session,
            agent: member.id,
          })}
          onLocate={onLocate}
        />
      )}
    </li>
  )
}

function MemberCard({
  project,
  issue,
  member,
  hasReviewHistory,
  onLocate,
}: {
  project: string
  issue: string
  member: ReplayMember
  hasReviewHistory: boolean
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const rounds = member.rounds ?? []
  const identityMissing = !member.specialist && !member.name && !member.version
  const isReviewer = member.role === 'reviewer'
  return (
    <li className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line" data-testid="collab-member">
      <div className="flex flex-wrap items-center gap-2">
        <strong>{member.name || `成员 ${member.id}`}</strong>
        <span className="text-xs text-inkMuted">
          {roleName(member.role)} · 成员 ID {member.id}
        </span>
        {member.active && <Badge tone="ok">当前在岗</Badge>}
        {member.name && <span className="text-xs text-inkMuted">显示名：{member.name}</span>}
      </div>

      <div className="mt-1 space-y-0.5">
        <Kv label="指导定义">{member.specialist || '未记录'}</Kv>
        <Kv label="身份版本">{member.version || '未记录'}</Kv>
        {identityMissing && (
          <p className="text-xs text-inkMuted">成员身份事件未记录：定义、显示名与版本均未知，未按名称推断。</p>
        )}
      </div>

      <div className="mt-1 flex flex-wrap items-center gap-2">
        <LocateBtn
          label="按成员定位日志"
          target={logTarget(project, issue, { session: member.session, agent: member.id })}
          onLocate={onLocate}
        />
        <LocateBtn
          label="查看该成员模型用量"
          target={usageTarget(project, issue, { agent: member.id })}
          onLocate={onLocate}
        />
      </div>

      {isReviewer && (
        <div className="mt-2 text-xs" data-testid="collab-member-reviews">
          {member.reviews?.length ? (
            <span>关联正式审查轮次：{member.reviews.map((n) => `第 ${n} 轮`).join('、')}</span>
          ) : hasReviewHistory ? (
            <span className="text-inkMuted">未记录到正式审查轮次关联（旧记录可能缺失关联，未按名称推断）</span>
          ) : (
            <span className="text-inkMuted">暂无正式审查轮次记录</span>
          )}
        </div>
      )}

      {rounds.length > 0 && (
        <ul className="mt-2 space-y-2">
          {rounds.map((r) => {
            const rework = roundIsRework(r)
            return (
              <li key={r.round} className="rounded-lg bg-surface p-2 ring-1 ring-line" data-testid="collab-round">
                <div className="flex flex-wrap items-center gap-1 text-xs">
                  <span className="font-medium">
                    {r.round === 0 ? '未派工轮次（0）' : `第 ${r.round} 轮`}
                  </span>
                  {r.assigned && <Badge tone="info">已派工</Badge>}
                  {r.done && <Badge tone="ok">已提交</Badge>}
                  {r.assigned && !r.done && <Badge tone="warn">未提交</Badge>}
                  {r.failures !== undefined && r.failures > 0 && (
                    <Badge tone="off">失败 {r.failures} 次</Badge>
                  )}
                  {r.stopped && <Badge tone="off">已中止</Badge>}
                  {rework && <Badge tone="warn">返工信号</Badge>}
                  {r.commands !== undefined && r.commands > 0 && (
                    <span className="text-inkMuted">命令进度记录 {r.commands} 条</span>
                  )}
                </div>
                <div className="mt-1 space-y-0.5">
                  <Kv label="任务">
                    {r.task || <span className="text-inkMuted">任务文本未记录</span>}
                  </Kv>
                  <Kv label="结果">
                    {r.summary || <span className="text-inkMuted">结果摘要未记录</span>}
                  </Kv>
                  <Kv label="提交">
                    {r.commits?.length ? (
                      <span className="font-mono">{r.commits.map(shortSha).join('、')}</span>
                    ) : r.done ? (
                      <span className="text-inkMuted">提交 SHA 未记录</span>
                    ) : (
                      <span className="text-inkMuted">未记录</span>
                    )}
                  </Kv>
                </div>
                <div className="mt-1">
                  <LocateBtn
                    label="定位本轮日志"
                    target={logTarget(project, issue, {
                      session: member.session,
                      agent: member.id,
                      delegation: r.round > 0 ? r.round : undefined,
                    })}
                    onLocate={onLocate}
                  />
                </div>
              </li>
            )
          })}
        </ul>
      )}

      {member.adoptions && member.adoptions.length > 0 && (
        <div className="mt-2">
          <div className="text-xs font-medium">采纳进入候选</div>
          <ul className="mt-1 space-y-1 text-xs">
            {member.adoptions.map((a, i) => (
              <li key={`${a.candidate ?? ''}-${i}`} className="flex flex-wrap items-center gap-2">
                <span className="font-mono" title={a.candidate}>
                  候选 {a.candidate ? shortSha(a.candidate) : '未记录'}
                </span>
                {a.round !== undefined && <span>第 {a.round} 轮</span>}
                {a.commits?.length ? <span>提交 {a.commits.map(shortSha).join('、')}</span> : null}
                {a.candidate && (
                  <LocateBtn
                    label="按候选定位日志"
                    target={logTarget(project, issue, { candidate: a.candidate })}
                    onLocate={onLocate}
                  />
                )}
              </li>
            ))}
          </ul>
        </div>
      )}

      {member.artifacts && member.artifacts.length > 0 && (
        <div className="mt-2">
          <div className="text-xs font-medium">共享原件</div>
          <ul className="mt-1 space-y-1">
            {member.artifacts.map((a, i) => (
              <ArtifactLine
                key={`${a.digest ?? a.file ?? ''}-${i}`}
                project={project}
                issue={issue}
                member={member}
                art={a}
                onLocate={onLocate}
              />
            ))}
          </ul>
        </div>
      )}

      {member.messages && member.messages.length > 0 && (
        <div className="mt-2">
          <div className="text-xs font-medium">消息往来（仅方向计数，不展示正文）</div>
          <ul className="mt-1 space-y-1 text-xs">
            {member.messages.map((l) => (
              <li key={l.with} className="flex flex-wrap items-center gap-2">
                <span>
                  与 {l.with}：发出 {l.sent ?? '未记录'} 条 · 收到 {l.received ?? '未记录'} 条
                </span>
                <LocateBtn
                  label="按成员消息定位日志"
                  target={logTarget(project, issue, {
                    kind: 'message',
                    session: member.session,
                    agent: member.id,
                  })}
                  onLocate={onLocate}
                />
              </li>
            ))}
          </ul>
        </div>
      )}
    </li>
  )
}

export default function CollabMembers({
  report,
  onLocate,
}: {
  report: ReplayReport
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const { project, issue } = report
  const groups: { session: string; members: ReplayMember[] }[] = []
  const bySession = new Map<string, ReplayMember[]>()
  for (const m of report.members) {
    const key = m.session ?? ''
    let list = bySession.get(key)
    if (!list) {
      list = []
      bySession.set(key, list)
      groups.push({ session: key, members: list })
    }
    list.push(m)
  }

  return (
    <section aria-label="成员与派工轮次" className="space-y-2" data-testid="collab-members">
      <h3 className="text-sm font-medium">成员与派工轮次</h3>
      {report.unattributed !== undefined && report.unattributed > 0 && (
        <Note tone="warn" testId="collab-unattributed">
          另有 {report.unattributed} 条无法归属到具体运行的历史事件（缺少运行标记）；按历史不足保留，未并入同名成员。
        </Note>
      )}
      {report.members.length === 0 ? (
        <p className="text-sm text-inkMuted">
          {report.unattributed
            ? '没有可归属到具体运行的成员记录；历史事件无法归属，不代表没有工作。'
            : '暂无成员记录（可能尚未开始，或旧记录缺少成员事实）。'}
        </p>
      ) : (
        <>
          {groups.length > 1 && (
            <p className="text-xs text-inkMuted">
              同一工单的不同运行（session）分开显示，同名成员不合并。
            </p>
          )}
          {groups.map((g) => {
            const active = g.session !== '' && g.session === report.active_session
            return (
              <div key={g.session || 'none'} className="space-y-2" data-testid="collab-session-group">
                <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
                  <span className="font-mono">运行标记 {g.session || '未记录（历史记录）'}</span>
                  {active && <Badge tone="ok">当前运行</Badge>}
                  <span>本运行记录 {g.members.length} 名成员（可能并行执行；成员级起止未记录时不推算并行重叠时长）</span>
                </div>
                <ul className="space-y-2">
                  {g.members.map((m) => (
                    <MemberCard
                      key={`${m.session ?? ''}/${m.id}`}
                      project={project}
                      issue={issue}
                      member={m}
                      hasReviewHistory={report.review.rounds.length > 0}
                      onLocate={onLocate}
                    />
                  ))}
                </ul>
              </div>
            )
          })}
        </>
      )}
      <p className="text-xs text-inkMuted">
        返工信号按派工轮次判定：第 2 轮起，或该轮出现失败/中止；正式审查要求修改与设计重置见审查区。缺失字段不补零。
      </p>
    </section>
  )
}
