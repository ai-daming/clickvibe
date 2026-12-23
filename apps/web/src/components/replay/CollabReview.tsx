import type { OpsLocateTarget } from '../ops/contracts'
import type {
  ReplayAssignment,
  ReplayFinding,
  ReplayReport,
  ReplayReview,
} from './contracts'
import {
  decisionName,
  findingStatusName,
  reviewKindName,
  severityName,
  shortSha,
} from './format'
import { logTarget } from './locateTargets'
import { Badge, Kv, LocateBtn, Note } from './ui'

// Round-by-round formal review replay (issue #646). Every conclusion shows
// who decided what about which exact version; invitation and reset records
// are labelled as records without verdicts; findings, stale resets and
// legacy/missing history stay explicit.

function findingTone(status: string | undefined): 'ok' | 'off' | 'warn' | 'info' {
  if (status === 'resolved') return 'ok'
  if (status === 'overturned') return 'off'
  if (status === 'open') return 'warn'
  return 'info'
}

function FindingList({ items }: { items: ReplayFinding[] }) {
  return (
    <ul className="space-y-1">
      {items.map((f, i) => (
        <li key={`${f.id ?? i}-${i}`} className="rounded bg-surfaceRaised p-2 text-xs">
          <div className="flex flex-wrap items-center gap-1">
            <span>发现 {f.id || `#${i + 1}（ID 未记录）`}</span>
            <Badge tone={findingTone(f.status)}>{findingStatusName(f.status)}</Badge>
            <Badge tone="info">{severityName(f.severity)}</Badge>
          </div>
          {f.title && <div>{f.title}</div>}
          {f.detail && <div className="text-inkMuted">详情：{f.detail}</div>}
          {f.basis && <div className="text-inkMuted">判定依据：{f.basis}</div>}
        </li>
      ))}
    </ul>
  )
}

function AssignmentList({ items }: { items: ReplayAssignment[] }) {
  return (
    <ul className="space-y-1 text-xs">
      {items.map((a, i) => (
        <li key={`${a.member ?? i}-${i}`} className="rounded bg-surfaceRaised p-2">
          <div className="flex flex-wrap items-center gap-1">
            <span>受邀成员：{a.member || '未记录'}</span>
            <Badge tone="info">{reviewKindName(a.kind)}</Badge>
          </div>
          <Kv label="审查定义">{a.reviewer || '未记录'}</Kv>
          <Kv label="指导版本">{a.guidance || '未记录'}</Kv>
          {a.scope && <Kv label="正式范围">{a.scope}</Kv>}
          {!a.scope && a.kind === 'specialist' && (
            <p className="text-inkMuted">专项范围未记录（旧记录或字段缺失）。</p>
          )}
        </li>
      ))}
    </ul>
  )
}

function versionLine(r: ReplayReview) {
  const hasAny = r.head || r.base || r.digest
  if (!hasAny) {
    return <p className="text-xs text-inkMuted">候选、基线与工单版本均未记录（旧记录）。</p>
  }
  return (
    <div className="space-y-0.5">
      <Kv label="候选版本">
        {r.head ? <span className="font-mono break-all">{r.head}</span> : <span className="text-inkMuted">未记录</span>}
      </Kv>
      <Kv label="基线版本">
        {r.base ? <span className="font-mono break-all">{r.base}</span> : <span className="text-inkMuted">未记录</span>}
      </Kv>
      <Kv label="工单版本">
        {r.digest ? <span className="font-mono break-all">{r.digest}</span> : <span className="text-inkMuted">未记录</span>}
      </Kv>
    </div>
  )
}

function ReviewRoundCard({
  project,
  issue,
  review,
  index,
  approval,
  onLocate,
}: {
  project: string
  issue: string
  review: ReplayReview
  index: number
  approval?: number
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const isApproval = approval !== undefined && review.round === approval
  const isInvite = review.decision === 'invite'
  const isReset = review.decision === 'reset'
  const roundLabel = review.round !== undefined ? `第 ${review.round} 轮` : '轮次未记录'
  return (
    <li
      className={`rounded-lg p-3 text-xs ring-1 ${
        isApproval ? 'bg-ok/5 ring-ok' : 'bg-surface ring-line'
      }`}
      data-testid="collab-review-round"
    >
      <div className="flex flex-wrap items-center gap-1">
        <strong className="text-sm">{roundLabel}</strong>
        <Badge tone={isApproval ? 'ok' : isInvite || isReset ? 'warn' : 'info'}>
          {decisionName(review.decision)}
        </Badge>
        {!isInvite && !isReset && <Badge tone="info">{reviewKindName(review.kind)}</Badge>}
        {isApproval && <Badge tone="ok">当前支持的交付批准</Badge>}
        {review.object && <Badge tone="warn">部分对象结论（不构成整份候选批准）</Badge>}
        {review.invite !== undefined && <span>回应邀请批次：第 {review.invite} 轮</span>}
      </div>

      <div className="mt-1 grid gap-0.5 sm:grid-cols-2">
        <Kv label="审查者">{review.reviewer || '未记录'}</Kv>
        <Kv label="成员">{review.member || '未记录'}</Kv>
        <Kv label="指导版本">{review.guidance || '未记录'}</Kv>
        <Kv label="记录类型">
          {isInvite ? '评审邀请（不构成结论）' : isReset ? '设计重置（不构成结论）' : reviewKindName(review.kind)}
        </Kv>
      </div>

      <div className="mt-1">{versionLine(review)}</div>

      {(review.scope || review.assigned) && (
        <div className="mt-1 space-y-0.5">
          {review.scope && <Kv label="实际覆盖范围">{review.scope}</Kv>}
          {review.assigned && <Kv label="受邀正式范围">{review.assigned}</Kv>}
        </div>
      )}

      {review.object && (
        <div className="mt-1 space-y-0.5">
          <Kv label="审阅对象">{review.object}</Kv>
          <Kv label="对象内容摘要">
            {review.object_digest ? (
              <span className="font-mono break-all">{review.object_digest}</span>
            ) : (
              <span className="text-inkMuted">未记录</span>
            )}
          </Kv>
        </div>
      )}

      <p className="mt-1 whitespace-pre-wrap break-words">
        {review.message || (
          <span className="text-inkMuted">
            {isInvite ? '邀请说明未记录' : isReset ? '重置说明未记录' : '结论正文未记录'}
          </span>
        )}
      </p>

      {review.acceptance && <Kv label="验收情况">{review.acceptance}</Kv>}
      {review.evidence && <Kv label="验证依据">{review.evidence}</Kv>}
      {review.architecture && <Kv label="架构判断">{review.architecture}</Kv>}

      {isInvite && (
        <div className="mt-2">
          <div className="font-medium">邀请名单</div>
          {review.assignments && review.assignments.length > 0 ? (
            <AssignmentList items={review.assignments} />
          ) : (
            <p className="text-inkMuted">邀请名单未记录。</p>
          )}
        </div>
      )}

      {review.findings && review.findings.length > 0 && (
        <div className="mt-2">
          <div className="font-medium">本轮发现</div>
          <FindingList items={review.findings} />
        </div>
      )}

      <div className="mt-2 flex flex-wrap gap-2">
        <LocateBtn
          label="按审查结论定位日志"
          target={logTarget(project, issue, {
            kind: 'decision',
            agent: review.member || review.reviewer,
            ...(review.head ? { candidate: review.head } : {}),
          })}
          onLocate={onLocate}
        />
      </div>
      <span className="sr-only">轮次序号 {index + 1}</span>
    </li>
  )
}

export default function CollabReview({
  report,
  onLocate,
}: {
  report: ReplayReport
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const { project, issue, review } = report
  const approvalRound =
    review.approval !== undefined
      ? review.rounds.find((r) => r.round === review.approval)
      : undefined
  return (
    <section aria-label="逐轮正式审查" className="space-y-2" data-testid="collab-review">
      <h3 className="text-sm font-medium">逐轮正式审查</h3>

      {review.legacy_delivery && (
        <Note tone="warn" testId="collab-legacy-delivery">
          旧版单审查员交付记录：决策记录没有逐轮审查历史，交付依据仅作历史事实保留，当前不构成有效批准。
        </Note>
      )}

      <div className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line" data-testid="collab-review-status">
        {review.ready ? (
          <>
            <div className="flex flex-wrap items-center gap-2">
              <Badge tone="ok">审查已就绪，可批准交付</Badge>
              {review.approval !== undefined ? (
                <span className="text-xs">
                  当前支持交付的批准轮次：第 {review.approval} 轮
                  {approvalRound ? ` · ${approvalRound.reviewer || approvalRound.member || '审查者未记录'}` : ''}
                  {approvalRound?.head ? ` · 候选 ${shortSha(approvalRound.head)}` : ' · 候选版本未记录'}
                </span>
              ) : (
                <span className="text-xs text-inkMuted">标记已就绪，但支持交付的批准轮次未记录。</span>
              )}
            </div>
          </>
        ) : (
          <div className="space-y-1">
            <Badge tone="warn">审查尚未就绪</Badge>
            {review.reasons && review.reasons.length > 0 ? (
              <ul className="list-disc space-y-0.5 pl-5 text-xs" data-testid="collab-review-reasons">
                {review.reasons.map((reason, i) => (
                  <li key={i}>{reason}</li>
                ))}
              </ul>
            ) : (
              <p className="text-xs text-inkMuted">未给出阻塞原因（旧记录或字段缺失，未推断）。</p>
            )}
          </div>
        )}
      </div>

      {review.rounds.length === 0 ? (
        <p className="text-sm text-inkMuted">暂无逐轮正式审查记录。</p>
      ) : (
        <ol className="space-y-2">
          {review.rounds.map((r, i) => (
            <ReviewRoundCard
              key={`${r.round ?? 'none'}-${i}`}
              project={project}
              issue={issue}
              review={r}
              index={i}
              approval={review.approval}
              onLocate={onLocate}
            />
          ))}
        </ol>
      )}

      <div className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
        <div className="text-xs font-medium">受管发现（按共享规则重放的最新判定）</div>
        {review.findings === undefined ? (
          <p className="text-xs text-inkMuted">受管发现未记录（旧记录可能缺失）。</p>
        ) : review.findings.length === 0 ? (
          <p className="text-xs text-inkMuted">没有受管发现记录。</p>
        ) : (
          <div className="mt-1">
            <FindingList items={review.findings} />
          </div>
        )}
      </div>

      {review.stale_resets && review.stale_resets.length > 0 && (
        <div className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line" data-testid="collab-stale-resets">
          <div className="text-xs font-medium">对当前候选已过期的重置（解除结论绑定在旧版本，不适用于当前版本）</div>
          <div className="mt-1">
            <FindingList items={review.stale_resets} />
          </div>
        </div>
      )}
    </section>
  )
}
