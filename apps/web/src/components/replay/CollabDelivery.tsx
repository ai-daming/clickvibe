import type { OpsLocateTarget } from '../ops/contracts'
import type {
  ReplayApproval,
  ReplayDelivery,
  ReplayLane,
  ReplayReport,
} from './contracts'
import { approvalStateLabel, decisionName, deliveryFacts, holdName, shortSha } from './format'
import { logTarget } from './locateTargets'
import { Badge, Kv, LocateBtn, Note, safeHref } from './ui'

// Delivery facts, approval versions and receipts (issue #646). The
// collaboration DTO carries the recorded delivery/approval credentials;
// platform receipts and delivery audit records stay in the log history and
// are reachable through the onLocate entry. A recorded request/window is
// never shown as a confirmed receipt.

function sourceName(s: string | undefined): string {
  switch (s) {
    case 'web':
      return '网页控制台（web）'
    case 'feishu':
      return '飞书（feishu）'
    case 'github':
      return 'GitHub'
    case undefined:
    case '':
      return '未记录'
    default:
      return s
  }
}

function ApprovalCard({
  project,
  issue,
  approval,
  label,
  onLocate,
}: {
  project: string
  issue: string
  approval: ReplayApproval
  label: string
  onLocate?: (target: OpsLocateTarget) => void
}) {
  return (
    <div className="rounded bg-surfaceRaised p-2 ring-1 ring-line" data-testid="collab-approval">
      <div className="text-xs font-medium">{label}</div>
      <div className="mt-1 grid gap-0.5 sm:grid-cols-2">
        <Kv label="批准绑定候选">
          {approval.head ? (
            <span className="font-mono break-all">{approval.head}</span>
          ) : (
            <span className="text-inkMuted">未记录</span>
          )}
        </Kv>
        <Kv label="批准绑定基线">
          {approval.base ? (
            <span className="font-mono break-all">{approval.base}</span>
          ) : (
            <span className="text-inkMuted">未记录</span>
          )}
        </Kv>
        <Kv label="批准渠道">{sourceName(approval.source)}</Kv>
        <Kv label="批准操作者">{approval.actor || '未记录'}</Kv>
        <Kv label="请求标识">{approval.request_id || '未记录'}</Kv>
        <Kv label="渠道消息回执 ID">{approval.message_id || '未记录'}</Kv>
      </div>
      <div className="mt-1 flex flex-wrap gap-2">
        {approval.message_id && (
          <LocateBtn
            label="按回执消息定位日志"
            target={logTarget(project, issue, { messageId: approval.message_id })}
            onLocate={onLocate}
          />
        )}
        {approval.head && (
          <LocateBtn
            label="查看该版本审批动作日志"
            target={logTarget(project, issue, { kind: 'approve', candidate: approval.head })}
            onLocate={onLocate}
          />
        )}
      </div>
    </div>
  )
}


function LaneFacts({
  lane,
  project,
  issue,
  onLocate,
}: {
  lane: ReplayLane
  project: string
  issue: string
  onLocate?: (target: OpsLocateTarget) => void
}) {
  return (
    <div className="space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line" data-testid="collab-lane">
      <div className="flex flex-wrap items-center gap-2">
        <Badge tone="warn">合并队列中的候选</Badge>
        {lane.stage && <span className="text-xs">阶段：{lane.stage}</span>}
        {lane.note && <span className="text-xs text-inkMuted">队列说明：{lane.note}</span>}
      </div>
      <div className="grid gap-0.5 sm:grid-cols-2">
        <Kv label="队列候选 head">
          {lane.head ? (
            <span className="font-mono break-all">{lane.head}</span>
          ) : (
            <span className="text-inkMuted">未记录</span>
          )}
        </Kv>
        <Kv label="队列候选基线">
          {lane.base ? (
            <span className="font-mono break-all">{lane.base}</span>
          ) : (
            <span className="text-inkMuted">未记录</span>
          )}
        </Kv>
        <Kv label="队列分支">{lane.branch || '未记录'}</Kv>
        <Kv label="入队依据审查">
          {lane.review ? `第 ${lane.review.round ?? '未记录'} 轮 · ${decisionName(lane.review.decision)}` : '未记录'}
        </Kv>
      </div>
      {lane.review && (
        <div className="text-xs">
          {lane.review.head && (
            <Kv label="审查候选">
              <span className="font-mono break-all">{lane.review.head}</span>
            </Kv>
          )}
          {lane.review.message && <p className="break-words">{lane.review.message}</p>}
        </div>
      )}
      {lane.approval ? (
        <ApprovalCard
          project={project}
          issue={issue}
          approval={lane.approval}
          label="队列候选中继的审批凭据"
          onLocate={onLocate}
        />
      ) : (
        <p className="text-xs text-inkMuted">
          未记录队列候选的审批凭据（旧记录或无需人工批准；未记录不等于已批准）。
        </p>
      )}
      <div className="flex flex-wrap gap-2">
        {lane.head && (
          <LocateBtn
            label="查看队列候选交付日志"
            target={logTarget(project, issue, { kind: 'delivery', candidate: lane.head })}
            onLocate={onLocate}
          />
        )}
        <LocateBtn
          label="查看入队/交付审计日志"
          target={logTarget(project, issue, { kind: 'delivery', to: 'lane/noted' })}
          onLocate={onLocate}
        />
      </div>
    </div>
  )
}

function DeliveryFacts({
  delivery,
  project,
  issue,
  onLocate,
}: {
  delivery: ReplayDelivery
  project: string
  issue: string
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const pr = delivery.pr
  const prHref = safeHref(pr?.url)
  const review = delivery.review
  return (
    <div className="space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line" data-testid="collab-delivery">
      <div className="flex flex-wrap items-center gap-2">
        <Badge tone={delivery.hold ? 'warn' : 'info'}>{holdName(delivery.hold)}</Badge>
        {delivery.hold && <span className="text-xs">交付保持状态：{delivery.hold}</span>}
        {delivery.pending && <Badge tone="warn">尚有步骤待补：{delivery.pending}</Badge>}
      </div>

      {delivery.partial && <p className="text-xs">部分交付说明：{delivery.partial}</p>}

      <Kv label="待补/待恢复步骤">
        {delivery.pending ? (
          <span>待补步骤「{delivery.pending}」尚未确认，需读取平台事实核对，不重复写入。</span>
        ) : (
          <span className="text-inkMuted">未记录（字段缺省不推断已完成）</span>
        )}
      </Kv>

      <div className="border-t border-line pt-2">
        <div className="text-xs font-medium">交付 PR 与平台事实</div>
        {pr ? (
          <div className="mt-1 space-y-0.5" data-testid="collab-delivery-pr">
            <div className="grid gap-0.5 sm:grid-cols-2">
              <Kv label="PR">{pr.id || '未记录'}</Kv>
              <Kv label="分支">{pr.branch || '未记录'}</Kv>
              <Kv label="候选 head">
                {pr.head ? (
                  <span className="font-mono break-all">{pr.head}</span>
                ) : (
                  <span className="text-inkMuted">未记录</span>
                )}
              </Kv>
              <Kv label="合并基线">
                {pr.base ? (
                  <span className="font-mono break-all">{pr.base}</span>
                ) : (
                  <span className="text-inkMuted">未记录</span>
                )}
              </Kv>
            </div>
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <span>平台记录状态：</span>
              {pr.merged === true && <Badge tone="ok">已合入</Badge>}
              {pr.merged === false && <Badge tone="info">尚未合入</Badge>}
              {pr.merged === undefined && <Badge tone="info">合入状态未记录</Badge>}
              {pr.closed === true && <Badge tone="info">工单已关闭</Badge>}
              {pr.closed === undefined && <Badge tone="info">关闭状态未记录</Badge>}
            </div>
            {pr.url && (
              <p className="text-xs">
                记录链接：
                {prHref ? (
                  <a href={prHref} target="_blank" rel="noopener noreferrer" className="text-accent underline">
                    {pr.url}
                  </a>
                ) : (
                  <span className="break-all">{pr.url}</span>
                )}
              </p>
            )}
          </div>
        ) : (
          <p className="text-xs text-inkMuted" data-testid="collab-delivery-pr">
            未记录交付 PR 事实（可能尚未发布 PR，或旧记录未采集）。
          </p>
        )}
      </div>

      <div className="border-t border-line pt-2">
        <div className="text-xs font-medium">交付依据的审查结论</div>
        {review ? (
          <div className="mt-1 space-y-0.5 text-xs" data-testid="collab-delivery-review">
            <div className="flex flex-wrap items-center gap-1">
              <span>第 {review.round ?? '未记录'} 轮 · {decisionName(review.decision)}</span>
              {review.reviewer && <span>· 审查者 {review.reviewer}</span>}
              {review.member && <span>· 成员 {review.member}</span>}
            </div>
            {review.head && (
              <Kv label="审查候选">
                <span className="font-mono break-all">{review.head}</span>
              </Kv>
            )}
            {review.message && <p className="break-words">{review.message}</p>}
          </div>
        ) : (
          <p className="text-xs text-inkMuted">未记录交付时依据的审查记录（旧记录可能缺失）。</p>
        )}
      </div>

      <div className="border-t border-line pt-2">
        <div className="text-xs font-medium">人工审批版本与回执凭据</div>
        <p className="text-xs text-inkMuted" data-testid="collab-approval-state">
          {approvalStateLabel(delivery)}
        </p>
        {delivery.approval ? (
          <div className="mt-1">
            <ApprovalCard
              project={project}
              issue={issue}
              approval={delivery.approval}
              label="当前交付记录的审批凭据"
              onLocate={onLocate}
            />
          </div>
        ) : null}
        {delivery.approvals && delivery.approvals.length > 0 && (
          <div className="mt-2 space-y-1">
            <div className="text-xs text-inkMuted">历史人工批准（候选替换后保留的记录）</div>
            {delivery.approvals.map((a, i) => (
              <ApprovalCard
                key={`${a.head ?? ''}-${i}`}
                project={project}
                issue={issue}
                approval={a}
                label={`历史批准 ${i + 1}`}
                onLocate={onLocate}
              />
            ))}
          </div>
        )}
        {!delivery.approval && !(delivery.approvals && delivery.approvals.length > 0) && (
          <p className="text-xs text-inkMuted">
            未记录人工批准凭据（可能无需人工批准，或旧记录未采集）；不显示为“已批准”或 0。
          </p>
        )}
        {delivery.approval && !(delivery.approvals && delivery.approvals.length > 0) && (
          <p className="text-xs text-inkMuted">历史人工批准列表未记录（可能仅有当前凭据或旧记录缺失）。</p>
        )}
      </div>

      <div className="border-t border-line pt-2">
        <div className="text-xs font-medium">平台回执与交付链审计（位于日志历史）</div>
        <p className="text-xs text-inkMuted">
          交付链审计与渠道回执记录在原始日志中：写入窗口/请求（attempt）不等于回执，未确认（unconfirmed）待读取核对，只有已确认（confirmed）才是读取核实的平台结果。
        </p>
        <div className="mt-1 flex flex-wrap gap-2">
          <LocateBtn
            label="查看交付链审计日志"
            target={logTarget(project, issue, {
              kind: 'delivery',
              candidate: pr?.head || undefined,
            })}
            onLocate={onLocate}
          />
          <LocateBtn
            label="查看审批动作日志"
            target={logTarget(project, issue, { kind: 'approve' })}
            onLocate={onLocate}
          />
          <LocateBtn
            label="查看渠道回执日志"
            target={logTarget(project, issue, { kind: 'channel' })}
            onLocate={onLocate}
          />
          {pr?.head && (
            <LocateBtn
              label="按候选版本定位日志"
              target={logTarget(project, issue, { candidate: pr.head })}
              onLocate={onLocate}
            />
          )}
        </div>
      </div>
    </div>
  )
}

// Issue #846: a four-fact status strip (approval / queue / merge / receipt)
// rendered even when no delivery record exists, so a vanished queue slot is
// never read as a completed delivery and each fact keeps its own explicit
// missing-state hint.
function DeliveryStatusStrip({
  delivery,
  lane,
}: {
  delivery: ReplayDelivery | undefined
  lane: ReplayLane | undefined
}) {
  const facts = deliveryFacts(delivery, lane)
  return (
    <div
      className="grid gap-0.5 rounded bg-surface p-2 ring-1 ring-line sm:grid-cols-2"
      data-testid="collab-delivery-status"
    >
      {facts.map((f) => (
        <Kv key={f.label} label={f.label}>
          <Badge tone={f.tone}>{f.value}</Badge>
        </Kv>
      ))}
    </div>
  )
}

export default function CollabDelivery({
  report,
  onLocate,
}: {
  report: ReplayReport
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const { project, issue, delivery, lane } = report
  return (
    <section aria-label="交付与审批" className="space-y-2" data-testid="collab-delivery-section">
      <h3 className="text-sm font-medium">交付、审批版本与回执</h3>
      <DeliveryStatusStrip delivery={delivery} lane={lane} />
      {delivery ? (
        <DeliveryFacts delivery={delivery} project={project} issue={issue} onLocate={onLocate} />
      ) : lane ? (
        <Note>交付事实已随候选转入合并队列，原交付记录已保存为下方队列候选。</Note>
      ) : (
        <Note>
          尚无交付记录（可能尚未交付，或旧记录未采集）；未记录不等于“未批准”或“0”。
        </Note>
      )}
      {lane && <LaneFacts lane={lane} project={project} issue={issue} onLocate={onLocate} />}
      {delivery && delivery.hold === 'approval' && !delivery.approval && (
        <Note tone="warn">当前交付等待人工批准，但未记录到可核验的批准凭据；请求不等于回执。</Note>
      )}
      {delivery?.pr && delivery.pr.head && (
        <div className="text-xs text-inkMuted">
          当前交付候选：<span className="font-mono">{shortSha(delivery.pr.head)}</span>
        </div>
      )}
    </section>
  )
}
