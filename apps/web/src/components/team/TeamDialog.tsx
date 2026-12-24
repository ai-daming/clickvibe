import { useEffect, useState } from 'react'
import TeamMemberDetail from './TeamMemberDetail'
import type {
  TeamDetailData,
  TeamDialogProps,
  TeamMemberKey,
  TeamMemberSummary,
} from './contracts'
import {
  dataForScope,
  incompleteForMembers,
  memberHeading,
  memberUsageDetails,
  runFactsSeconds,
  runFactsStart,
  usageErrorForMember,
} from './format'
import TeamMemberRow from './TeamMemberRow'
import TeamIssueSummary, { TeamNotices } from './TeamSummary'

function findMember(
  data: TeamDetailData | null,
  key: TeamMemberKey | null,
): TeamMemberSummary | null {
  if (!data || !key) return null
  for (const group of data.groups) {
    for (const member of group.members) {
      if (member.session === key.session && member.id === key.id) return member
    }
  }
  return null
}

function groupTitle(current: boolean): string {
  return current ? '本轮团队' : '上次团队'
}

/** Standalone team dialog (list / graph / rail): overview with every
 *  actual member and run group, drilling into TeamMemberDetail keyed by
 *  exact project + issue + session + member id so no state crosses people
 *  or scopes. */
export default function TeamDialog({
  project,
  issue,
  data,
  loading,
  error,
  onRetry,
  onClose,
  initialMember,
  onLocate,
  onOpenIssue,
}: TeamDialogProps) {
  const initialSession = initialMember?.session ?? ''
  const initialId = initialMember?.id ?? ''
  const [selected, setSelected] = useState<TeamMemberKey | null>(() =>
    initialMember ? { session: initialMember.session, id: initialMember.id } : null,
  )

  // A different issue scope or initial member resets the open member.
  useEffect(() => {
    setSelected(initialMember ? { session: initialMember.session, id: initialMember.id } : null)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [project, issue, initialSession, initialId])

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault()
        onClose()
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose])

  const scope = { project, issue }
  const { data: scoped, mismatch } = dataForScope(data, project, issue)
  const incomplete = incompleteForMembers(scoped, Boolean(error))
  const activeMember = findMember(scoped, selected)
  const usageDetails =
    activeMember && scoped && scoped.usageDetails !== undefined
      ? memberUsageDetails(scoped.usageDetails, scope, activeMember)
      : undefined
  const usageError =
    activeMember && scoped ? usageErrorForMember(scoped, activeMember) : null
  const detailKey = activeMember
    ? `${project}\u001f${issue}\u001f${activeMember.session}\u001f${activeMember.id}`
    : ''
  const totalMembers = scoped
    ? scoped.groups.reduce((sum, group) => sum + group.members.length, 0)
    : 0
  const showInitialLoading = Boolean(loading) && !scoped && !error && !mismatch
  const showRefreshLoading = Boolean(loading) && Boolean(scoped)
  const dialogLabel = activeMember
    ? `成员详情 · ${memberHeading(activeMember)} · ${project} #${issue}`
    : `团队详情 · ${project} #${issue}`

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/30 p-0 sm:p-4"
      data-testid="team-dialog-backdrop"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose()
      }}
    >
      <section
        role="dialog"
        aria-modal="true"
        aria-label={dialogLabel}
        data-testid="team-dialog"
        className="flex h-full max-h-[100dvh] w-full flex-col overflow-hidden bg-surfaceRaised shadow-xl ring-1 ring-line sm:h-auto sm:max-h-[90vh] sm:max-w-2xl sm:rounded-xl"
      >
        <header className="flex shrink-0 items-start justify-between gap-2 border-b border-line px-4 py-3">
          <div className="min-w-0">
            <h2 className="break-words text-base font-semibold">
              {activeMember
                ? `成员详情 · ${memberHeading(activeMember)}`
                : `团队详情 · ${issue ? `#${issue}` : '工单未记录'}`}
            </h2>
            <p className="break-words text-xs text-inkMuted">
              项目 {project || '未记录'} · 工单 {issue ? `#${issue}` : '未记录'}
            </p>
          </div>
          <div className="flex shrink-0 flex-wrap items-center justify-end gap-1.5">
            {activeMember && (
              <button
                type="button"
                className="rounded border border-line px-2 py-0.5 text-xs hover:text-ink"
                onClick={() => setSelected(null)}
              >
                返回团队概览
              </button>
            )}
            {onOpenIssue && project && issue && (
              <button
                type="button"
                className="rounded border border-line px-2 py-0.5 text-xs hover:text-ink"
                onClick={() => onOpenIssue(project, issue)}
              >
                打开工单
              </button>
            )}
            <button
              type="button"
              className="rounded border border-line px-2 py-0.5 text-xs hover:text-ink"
              onClick={onClose}
            >
              关闭
            </button>
          </div>
        </header>

        <div
          className="min-h-0 flex-1 space-y-3 overflow-y-auto px-4 py-3"
          data-testid="team-dialog-body"
        >
          <TeamIssueSummary scope={scope} data={scoped} loading={loading} variant="dialog" />

          {error && (
            <div
              role="alert"
              data-testid="team-dialog-error"
              className="space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-xs text-danger"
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
              data-testid="team-dialog-scope-error"
              className="space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-xs text-danger"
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
            <p role="status" data-testid="team-dialog-loading" className="text-xs text-inkMuted">
              正在读取团队信息…
            </p>
          )}
          {showRefreshLoading && (
            <p role="status" data-testid="team-dialog-refreshing" className="text-xs text-inkMuted">
              正在刷新团队信息…
            </p>
          )}
          {!loading && !error && !mismatch && data == null && (
            <p data-testid="team-dialog-empty" className="text-xs text-inkMuted">
              暂无团队数据。
            </p>
          )}

          {scoped && <TeamNotices data={scoped} />}

          {activeMember ? (
            <TeamMemberDetail
              key={detailKey}
              project={project}
              issue={issue}
              member={activeMember}
              usageDetails={usageDetails}
              usageLoading={Boolean(loading)}
              usageError={usageError}
              onClose={() => setSelected(null)}
              onLocate={onLocate}
              onOpenIssue={onOpenIssue}
            />
          ) : scoped ? (
            scoped.groups.length === 0 ? (
              <p data-testid="team-dialog-members-empty" className="text-xs text-inkMuted">
                {scoped.activeSession
                  ? '本轮团队已开始，暂时没有成员上报记录。'
                  : '暂无团队成员记录。'}
              </p>
            ) : (
              <div className="space-y-3" data-testid="team-dialog-overview">
                <div className="flex flex-wrap items-baseline justify-between gap-2">
                  <h3 className="text-sm font-semibold">团队成员 · {totalMembers} 人</h3>
                  <span className="text-xs text-inkMuted">每人最近 3 条动作 · 最新在前</span>
                </div>
                {scoped.groups.map((group, groupIndex) => (
                  <section
                    key={`${group.session}\u001f${group.current ? 'current' : 'past'}\u001f${groupIndex}`}
                    data-testid="team-dialog-group"
                    data-session={group.session}
                    data-current={group.current ? 'true' : 'false'}
                    className="space-y-1.5"
                  >
                    <div className="flex flex-wrap items-baseline justify-between gap-x-2 gap-y-0.5">
                      <h4 className="text-xs font-semibold">
                        {groupTitle(group.current)}
                        <span className="ml-1 font-normal text-inkMuted">
                          {group.members.length} 人
                        </span>
                      </h4>
                      <span className="break-all font-mono text-[11px] text-inkMuted">
                        {group.session ? `session ${group.session}` : 'session 未记录'}
                      </span>
                    </div>
                    <p className="text-[11px] text-inkMuted" data-testid="team-dialog-group-run">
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
                            variant="dialog"
                            incomplete={incomplete}
                            onSelect={() =>
                              setSelected({ session: member.session, id: member.id })
                            }
                            onLocate={onLocate}
                          />
                        ))}
                      </ul>
                    )}
                  </section>
                ))}
              </div>
            )
          ) : null}
        </div>
      </section>
    </div>
  )
}
