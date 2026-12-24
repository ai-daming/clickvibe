import type { TeamRailProps } from './contracts'
import {
  dataForScope,
  incompleteForMembers,
  runFactsSeconds,
  runFactsStart,
} from './format'
import TeamMemberRow from './TeamMemberRow'
import TeamIssueSummary, { TeamNotices } from './TeamSummary'

function groupTitle(current: boolean): string {
  return current ? '本轮团队' : '上次团队'
}

/** Right-sidebar team surface: issue summary, run groups and per-member
 *  facts/actions. Every group/member stays separately identifiable; data
 *  is accepted only for the exact (project, issue) scope. */
export default function TeamRail({
  project,
  issue,
  data,
  loading,
  error,
  onRetry,
  onOpenTeam,
  onSelectMember,
  onLocate,
}: TeamRailProps) {
  const scope = { project, issue }
  const { data: scoped, mismatch } = dataForScope(data, project, issue)
  const incomplete = incompleteForMembers(scoped, Boolean(error))
  const hasError = Boolean(error)
  const showInitialLoading = Boolean(loading) && !scoped && !hasError && !mismatch
  const showRefreshLoading = Boolean(loading) && Boolean(scoped)

  return (
    <section aria-label="执行团队" data-testid="team-rail" className="space-y-3 text-sm">
      <div className="flex items-center justify-between gap-2">
        <h2 className="text-base font-semibold">执行团队</h2>
        <button
          type="button"
          className="rounded border border-line px-2 py-0.5 text-xs text-accent hover:bg-accentSoft"
          onClick={onOpenTeam}
        >
          查看团队详情
        </button>
      </div>

      {error && (
        <div
          role="alert"
          data-testid="team-rail-error"
          className="space-y-1 rounded-lg bg-danger/10 px-2.5 py-1.5 text-xs text-danger"
        >
          <div className="flex flex-wrap items-center gap-2">
            <span className="break-words">团队读取失败：{error}</span>
            {onRetry && (
              <button
                type="button"
                className="rounded border border-danger/40 px-2 py-0.5"
                onClick={onRetry}
              >
                重试
              </button>
            )}
          </div>
          {scoped && <p className="text-inkMuted">下方保留上次已核实的团队内容。</p>}
        </div>
      )}

      {mismatch && (
        <div
          role="alert"
          data-testid="team-rail-scope-error"
          className="space-y-1 rounded-lg bg-danger/10 px-2.5 py-1.5 text-xs text-danger"
        >
          <div className="flex flex-wrap items-center gap-2">
            <span>团队数据与当前项目/工单不一致，已拒绝展示。</span>
            {onRetry && (
              <button
                type="button"
                className="rounded border border-danger/40 px-2 py-0.5"
                onClick={onRetry}
              >
                重试
              </button>
            )}
          </div>
        </div>
      )}

      {showInitialLoading && (
        <p role="status" data-testid="team-rail-loading" className="text-xs text-inkMuted">
          正在读取团队信息…
        </p>
      )}
      {showRefreshLoading && (
        <p role="status" data-testid="team-rail-refreshing" className="text-xs text-inkMuted">
          正在刷新团队信息…
        </p>
      )}

      {!loading && !hasError && !mismatch && data == null && (
        <p data-testid="team-rail-empty" className="text-xs text-inkMuted">
          暂无团队数据。
        </p>
      )}

      {scoped && (
        <>
          <TeamIssueSummary scope={scope} data={scoped} loading={loading} variant="rail" />
          <TeamNotices data={scoped} />
          {scoped.groups.length === 0 ? (
            <p data-testid="team-rail-members-empty" className="text-xs text-inkMuted">
              {scoped.activeSession
                ? '本轮团队已开始，暂时没有成员上报记录。'
                : '暂无团队成员记录。'}
            </p>
          ) : (
            <div className="space-y-3">
              {scoped.groups.map((group, groupIndex) => (
                <section
                  key={`${group.session}\u001f${group.current ? 'current' : 'past'}\u001f${groupIndex}`}
                  data-testid="team-rail-group"
                  data-session={group.session}
                  data-current={group.current ? 'true' : 'false'}
                  className="space-y-1.5"
                >
                  <div className="flex flex-wrap items-baseline justify-between gap-x-2 gap-y-0.5">
                    <h3 className="text-xs font-semibold">
                      {groupTitle(group.current)}
                      <span className="ml-1 font-normal text-inkMuted">
                        {group.members.length} 人
                      </span>
                    </h3>
                    <span className="break-all font-mono text-[11px] text-inkMuted">
                      {group.session ? `session ${group.session}` : 'session 未记录'}
                    </span>
                  </div>
                  <p className="text-[11px] text-inkMuted" data-testid="team-rail-group-run">
                    {group.current ? '本轮' : '上次'}开始 {runFactsStart(group.run)} ·{' '}
                    {group.current ? '本轮' : '上次'}时长 {runFactsSeconds(group.run)}
                  </p>
                  {group.members.length === 0 ? (
                    <p className="text-xs text-inkMuted">该运行暂无成员记录。</p>
                  ) : (
                    <ul className="space-y-2" aria-label={`${groupTitle(group.current)}成员`}>
                      {group.members.map((member, memberIndex) => (
                        <TeamMemberRow
                          key={`${group.session}\u001f${member.session}\u001f${member.id}\u001f${memberIndex}`}
                          scope={scope}
                          member={member}
                          variant="rail"
                          incomplete={incomplete}
                          onSelect={
                            onSelectMember
                              ? () => onSelectMember({ session: member.session, id: member.id })
                              : undefined
                          }
                          onLocate={onLocate}
                        />
                      ))}
                    </ul>
                  )}
                </section>
              ))}
            </div>
          )}
        </>
      )}
    </section>
  )
}
