// Per-member drill-down inside the V4 team dialog (#841).
//
// The dialog owns the member list, scope matching and usage filtering; this
// view renders one actual member instance's already-resolved facts: full
// visible action content, current vs. last-reported model, current-round
// vs. cumulative time, reported/missing usage, per-request call time/model/
// source with the existing authorized original reader, and viewable message
// originals read on demand through the same /api/logs/event entry.
//
// Unknown facts stay explicit (a missing snapshot is not "stopped", an
// absent duration/usage is not zero, a missing action list is only called
// "尚未执行" when no work fact and no pending/failed usage read exists).
// Every stateful child is keyed by the exact (project, issue, session, id)
// scope so switching member or scope cannot carry over an open original,
// error or stale usage row.

import type { ReactNode } from 'react'
import { ArrowLeft } from 'lucide-react'
import UsageDetailCard from '../ops/UsageDetailCard'
import { detailKey } from '../ops/usageModel'
import type { ReplayMemberAction } from '../replay/contracts'
import { logTarget, usageTarget } from '../replay/locateTargets'
import { Badge, LocateBtn } from '../replay/ui'
import type { TeamMemberDetailProps, TeamMemberSummary } from './contracts'
import {
  actionKindLabel,
  durationText,
  latestModelView,
  memberActionsEmptyView,
  memberDisplayName,
  memberRoleLabel,
  memberScopeKey,
  memberStateView,
  orderMemberActions,
  scopeMemberUsageDetails,
  usageSummaryView,
} from './memberDetailModel'
import TeamMemberConversation from './TeamMemberConversation'

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="min-w-0 text-xs">
      <dt className="text-inkMuted">{label}</dt>
      <dd className="min-w-0 break-words">{children}</dd>
    </div>
  )
}

function memberLogLocate(member: TeamMemberSummary) {
  return { session: member.session, agent: member.id }
}

function actionLocate(member: TeamMemberSummary, action: ReplayMemberAction) {
  return {
    session: member.session,
    agent: member.id,
    ...(action.kind ? { kind: action.kind } : {}),
    ...(action.to ? { to: action.to } : {}),
    ...(action.round && action.round > 0 ? { delegation: action.round } : {}),
  }
}

function actionEmptyDetail(action: ReplayMemberAction): string {
  if (action.kind === 'message') {
    return '消息正文不在动作摘要中；如协作报告提供了该成员的消息定位，可在下方可见消息中按需读取原文。'
  }
  if (action.kind === 'command') {
    return '命令与输出不经摘要展示，请从原始日志查看。'
  }
  return '该动作未记录可显示的摘要。'
}

export default function TeamMemberDetail({
  project,
  issue,
  member,
  usageDetails,
  usageLoading,
  usageError,
  onClose,
  onLocate,
  onOpenIssue,
}: TeamMemberDetailProps) {
  const memberKey = memberScopeKey(project, issue, member)
  const displayName = memberDisplayName(member)
  const state = memberStateView(member)
  const model = latestModelView(member.latestModel)
  const actions = orderMemberActions(member.actions)
  const conversation = member.conversation ?? []
  const rawDetailsCount = usageDetails?.length ?? 0
  const details = scopeMemberUsageDetails(project, issue, member, usageDetails)
  const ignoredDetails = rawDetailsCount - details.length
  const usageSummary = member.usage ? usageSummaryView(member.usage) : null
  const emptyActions = memberActionsEmptyView(member, {
    usageDetailsCount: details.length,
    usageLoading,
    usageError,
  })
  const scopeLabel = `${project || '项目未记录'} · ${issue ? `#${issue}` : '工单未记录'}`
  const identityMissing = !member.specialist && !member.name && !member.version
  const hasLinks = Boolean((onOpenIssue && project && issue) || onLocate)

  return (
    <section
      aria-label={`成员详情 · ${displayName}`}
      data-testid="team-member-detail"
      className="min-w-0 space-y-4 [overflow-wrap:anywhere]"
    >
      <div className="flex flex-wrap items-center gap-2">
        <button
          type="button"
          data-testid="team-member-back"
          onClick={onClose}
          className="inline-flex items-center gap-1 rounded border border-line px-2 py-1 text-xs hover:text-ink"
        >
          <ArrowLeft size={14} aria-hidden="true" />
          返回概览
        </button>
        <span className="text-xs text-inkMuted">{scopeLabel}</span>
      </div>

      <header className="min-w-0 space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
        <div className="flex flex-wrap items-center gap-2">
          <h2 className="min-w-0 break-words text-base font-semibold">{displayName}</h2>
          <Badge tone="info">{memberRoleLabel(member)}</Badge>
          {member.active && <Badge tone="ok">当前在岗</Badge>}
        </div>
        {member.goal && (
          <p className="break-words text-xs">
            <span className="text-inkMuted">目标：</span>
            <span>{member.goal}</span>
          </p>
        )}
        <p className="break-all text-xs text-inkMuted">
          成员 ID {member.id || '未记录'} · 运行标记 {member.session || '未记录（历史记录）'}
        </p>
        <dl className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,10rem),1fr))] gap-2">
          <Fact label="角色">{memberRoleLabel(member)}</Fact>
          <Fact label="指导定义">{member.specialist || '未记录'}</Fact>
          <Fact label="身份版本">{member.version || '未记录'}</Fact>
          <Fact label="显示名">{member.name || '未记录'}</Fact>
        </dl>
        {identityMissing && (
          <p className="text-xs text-inkMuted">
            成员身份事件未记录：定义、显示名与版本均缺失，未按成员名称推断身份。
          </p>
        )}
        {(!member.id || !member.session) && (
          <p className="text-xs text-inkMuted">
            历史记录缺少{!member.id ? '成员 ID' : '运行标记'}；不与同名成员或其他运行合并。
          </p>
        )}
        {hasLinks && (
          <div className="flex flex-wrap items-center gap-2">
            {onOpenIssue && project && issue && (
              <button
                type="button"
                className="rounded border border-line px-2 py-0.5 text-xs hover:text-ink"
                onClick={() => onOpenIssue(project, issue)}
              >
                打开工单
              </button>
            )}
            <LocateBtn
              label="按成员定位日志"
              target={logTarget(project, issue, memberLogLocate(member))}
              onLocate={onLocate}
            />
            <LocateBtn
              label="查看该成员模型用量"
              target={usageTarget(project, issue, {
                ...(member.id ? { agent: member.id } : {}),
              })}
              onLocate={onLocate}
            />
          </div>
        )}
      </header>

      <section
        aria-label="当前状态与统计"
        data-testid="member-current-state"
        className="min-w-0 space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
      >
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-sm font-semibold">当前状态与统计</h3>
          <span className="text-xs text-inkMuted">现状与下面的历史动作分开显示</span>
        </div>
        <dl className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,11rem),1fr))] gap-2">
          <Fact label="当前状态">
            <Badge tone={state.tone}>{state.label}</Badge>
            {state.note && <span className="mt-1 block text-inkMuted">{state.note}</span>}
          </Fact>
          <Fact label="活动（脱敏摘要）">{member.activity?.trim() || '未记录'}</Fact>
          <Fact label="工具执行">
            {member.toolActive === true
              ? '进行中'
              : member.toolActive === false
                ? '未占用'
                : '未记录'}
          </Fact>
          <Fact label={model.label}>
            <span className="block break-all font-medium">{model.model}</span>
            {model.provider && (
              <span className="mt-0.5 block text-inkMuted">供应商 {model.provider}</span>
            )}
            <span className="mt-0.5 block text-inkMuted">{model.source}</span>
          </Fact>
          <Fact label="本轮耗时（实时快照）">
            {typeof member.elapsedSeconds === 'number'
              ? durationText(member.elapsedSeconds)
              : '当前快照未记录'}
          </Fact>
          <Fact label="累计执行时长（归档）">
            {typeof member.cumulativeSeconds === 'number'
              ? durationText(member.cumulativeSeconds)
              : '未记录（无法证明）'}
          </Fact>
          <Fact label="已报用量（该成员累计）">
            {usageSummary ? (
              <>
                <span className="block">{usageSummary.counts}</span>
                <span className="mt-0.5 block text-inkMuted">{usageSummary.tokens}</span>
                {(usageSummary.partialMissing || usageSummary.allMissing) && (
                  <span className="mt-1 flex flex-wrap items-center gap-1">
                    <Badge tone="warn">
                      {usageSummary.allMissing ? '全部缺报' : '部分缺报'}
                    </Badge>
                    <span className="text-inkMuted">仅已报部分计入用量，缺报不计入。</span>
                  </span>
                )}
                {usageSummary.anyTokenUnknown && (
                  <span className="mt-1 block text-inkMuted">
                    部分 Token 字段未报告（未知，未计入 Token 总量）。
                  </span>
                )}
                {usageSummary.gaps.length > 0 && (
                  <span className="mt-1 block text-inkMuted">
                    读取缺口 {usageSummary.gaps.length} 项：
                    {usageSummary.gaps.join('；')}
                  </span>
                )}
              </>
            ) : (
              <span>未记录已报用量（缺报，未计入消耗）</span>
            )}
          </Fact>
        </dl>
      </section>

      <section
        aria-label="最近动作"
        data-testid="member-actions"
        className="min-w-0 space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
      >
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-sm font-semibold">最近动作</h3>
          <span className="text-xs text-inkMuted">
            仅列本人动作，按记录时间倒序，完整显示可见摘要
          </span>
        </div>
        {actions.length === 0 ? (
          <div data-testid="member-actions-empty">
            <p className="text-sm text-inkMuted">{emptyActions.text}</p>
            {emptyActions.note && (
              <p className="mt-1 text-xs text-inkMuted">{emptyActions.note}</p>
            )}
            {!Array.isArray(member.actions) && (
              <p className="mt-1 text-xs text-inkMuted">
                协作报告未提供该成员的动作列表；旧记录或归档不完整时无法确认是否有工作。
              </p>
            )}
          </div>
        ) : (
          <ol className="space-y-2">
            {actions.map((action, index) => {
              const time = (action.time ?? '').trim()
              const text = (action.text ?? '').trim()
              return (
                <li
                  key={`${memberKey}\u001f${action.id ?? ''}\u001f${index}`}
                  className="min-w-0 space-y-1 rounded-lg bg-surface p-2 ring-1 ring-line"
                  data-testid="member-action"
                >
                  <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
                    {time ? (
                      <time dateTime={time} className="break-all">
                        {time}
                      </time>
                    ) : (
                      <span>时间未记录</span>
                    )}
                    <Badge>{actionKindLabel(action.kind)}</Badge>
                    {action.to && <span className="break-all">→ {action.to}</span>}
                    {action.round && action.round > 0 && <span>第 {action.round} 轮</span>}
                  </div>
                  {text ? (
                    <p
                      className="whitespace-pre-wrap break-words text-sm"
                      data-testid="member-action-text"
                    >
                      {action.text}
                    </p>
                  ) : (
                    <p className="text-xs text-inkMuted">{actionEmptyDetail(action)}</p>
                  )}
                  <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
                    {action.id ? (
                      <span className="break-all font-mono">事件 {action.id}</span>
                    ) : (
                      <span>旧记录缺少事件 ID，无法精确定位该动作原文。</span>
                    )}
                    <LocateBtn
                      label="定位动作日志"
                      target={logTarget(project, issue, actionLocate(member, action))}
                      onLocate={onLocate}
                    />
                  </div>
                </li>
              )
            })}
          </ol>
        )}
      </section>

      <TeamMemberConversation
        project={project}
        issue={issue}
        member={member}
        memberKey={memberKey}
        conversation={conversation}
        onLocate={onLocate}
      />

      <section
        aria-label="模型调用明细与原文"
        data-testid="member-usage"
        className="min-w-0 space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
      >
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-sm font-semibold">模型调用明细与原文</h3>
          <span className="text-xs text-inkMuted">
            {scopeLabel} · 成员 {member.id || '未记录'} · 运行 {member.session || '未记录'}
          </span>
        </div>
        {usageLoading && (
          <p role="status" data-testid="member-usage-loading" className="text-xs text-inkMuted">
            正在读取该成员的用量明细；已核实的成员事实保持可见。
          </p>
        )}
        {usageError && (
          <div
            role="alert"
            data-testid="member-usage-error"
            className="break-words rounded-lg bg-danger/10 px-3 py-2 text-xs text-danger"
          >
            用量明细读取失败 · {scopeLabel} · 成员 {member.id || '未记录'}（运行{' '}
            {member.session || '未记录'}）：{usageError}
          </div>
        )}
        {ignoredDetails > 0 && (
          <p role="note" data-testid="member-usage-ignored" className="text-xs text-inkMuted">
            有 {ignoredDetails} 条调用明细与本成员/本轮范围不一致，已忽略，未计入本成员展示。
          </p>
        )}
        {details.length > 0 ? (
          <ul className="space-y-2" data-testid="member-usage-details">
            {details.map((detail) => (
              <UsageDetailCard
                key={`${memberKey}\u001f${detailKey(detail)}`}
                detail={detail}
                onLocate={onLocate}
                onOpenIssue={onOpenIssue}
              />
            ))}
          </ul>
        ) : usageLoading || usageError ? (
          <p className="text-xs text-inkMuted">
            调用明细{usageLoading ? '尚未读取完成' : '读取失败'}，不能据此确认该成员是否调用过模型；已核实的动作与汇总仍保留。
          </p>
        ) : member.usage && (member.usage.requests ?? 0) > 0 ? (
          <p className="text-xs text-inkMuted" data-testid="member-usage-empty">
            用量汇总记录 {member.usage.requests} 次请求，但当前响应没有提供可展示的逐条调用明细（可能超出明细上限或旧记录未提供）。
          </p>
        ) : (
          <p className="text-xs text-inkMuted" data-testid="member-usage-empty">
            暂无可查看的模型调用记录。
          </p>
        )}
      </section>
    </section>
  )
}
