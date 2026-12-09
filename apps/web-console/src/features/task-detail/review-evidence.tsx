import { httpsReviewLink, type ReviewBinding, type ReviewRequirement, type TaskDetailData } from './task-detail-model'

function FrozenReview({ binding, prUrl }: { binding: ReviewBinding; prUrl: string | undefined }) {
  const link = httpsReviewLink(prUrl)
  return (
    <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-2 gap-y-1 text-xs">
      <dt>PR</dt>
      <dd>
        {link ? (
          <a href={link} target="_blank" rel="noreferrer" className="underline">
            #{binding.pr_number}
          </a>
        ) : (
          <>#{binding.pr_number}</>
        )}
      </dd>
      <dt>HEAD</dt>
      <dd>
        <code className="wrap-anywhere">{binding.candidate_sha}</code>
      </dd>
      <dt>基线</dt>
      <dd>
        <code className="wrap-anywhere">
          {binding.base_branch} · {binding.base_sha}
        </code>
      </dd>
      <dt>Issue 摘要</dt>
      <dd>
        <code className="wrap-anywhere">{binding.issue_digest}</code>
      </dd>
    </dl>
  )
}

export function Requirements({ items }: { items: ReviewRequirement[] | null }) {
  return items?.length ? (
    <ul className="space-y-1 text-xs">
      {items.map(({ kind, name, command, description, complete, deficit }) => (
        <li key={JSON.stringify([kind, name, command])} className="wrap-anywhere">
          <span className="font-medium">
            {complete ? '已完成' : '待完成'} · {name}
          </span>
          {' · '}
          {kind === 'manual' ? '手动验证' : kind === 'ci' ? 'CI' : kind}
          {command && (
            <>
              {' '}
              · <code>{command}</code>
            </>
          )}
          {description && <p className="whitespace-pre-wrap">{description}</p>}
          {!complete && deficit && <p>{deficit}</p>}
        </li>
      ))}
    </ul>
  ) : null
}

const panel = 'flex flex-col gap-2 rounded-md border border-border p-3 text-sm'

export function ReviewEvidence({ detail, onSelectRun }: { detail: TaskDetailData; onSelectRun: (id: number) => void }) {
  const takeover = detail.attention?.review_takeover
  const verification = detail.attention?.review_verification
  const audit = detail.human_review
  return (
    <>
      {takeover && (
        <section className={panel} aria-label="独立审查中断，等待接手" data-testid="review-takeover-evidence">
          <h3 className="font-semibold">独立审查中断，等待接手</h3>
          <FrozenReview
            binding={takeover}
            prUrl={detail.pr_number === takeover.pr_number ? detail.pr_url : undefined}
          />
          <p className="wrap-anywhere">{takeover.reason}</p>
          <Requirements items={takeover.requirements} />
          {detail.runs.some((run) => run.id === takeover.run_id) && (
            <button type="button" className="self-start text-xs underline" onClick={() => onSelectRun(takeover.run_id)}>
              查看审查日志 #{takeover.run_id}
            </button>
          )}
        </section>
      )}
      {verification && (
        <section className={panel} aria-label="审查验收项">
          <h3 className="font-semibold">审查验收项</h3>
          <FrozenReview
            binding={verification}
            prUrl={detail.pr_number === verification.pr_number ? detail.pr_url : undefined}
          />
          <Requirements items={verification.requirements} />
        </section>
      )}
      {detail.review_verification_pending && !(detail.state === 'merged' && detail.external_merge) && (
        <p className={panel}>既有审批缺少 Issue 版本绑定，等待重新验证。</p>
      )}
      {audit && (
        <section className={panel} aria-label="人工独立审查记录" data-testid="human-review-evidence">
          <h3 className="font-semibold">人工独立审查记录</h3>
          <p>{audit.accepted ? '已通过' : audit.verdict === 'changes_requested' ? '要求修改' : '证据不足'}</p>
          {audit.requested_verdict && audit.requested_verdict !== audit.verdict && (
            <p>提交结论 · {audit.requested_verdict}</p>
          )}
          <p>
            审查人 #{audit.submitter_id} · 待办 #{audit.attention_id} · 版本 {audit.revision}
          </p>
          <FrozenReview binding={audit} prUrl={detail.pr_number === audit.pr_number ? detail.pr_url : undefined} />
          {audit.summary && <p className="whitespace-pre-wrap wrap-anywhere">{audit.summary}</p>}
          <Requirements items={audit.requirements} />
          {audit.manual_evidence?.length ? (
            <ul className="space-y-1 text-xs">
              {audit.manual_evidence.map((item, index) => {
                const link = httpsReviewLink(item.evidence_url)
                return (
                  <li key={JSON.stringify([index, item.name])} className="wrap-anywhere">
                    {item.name} · <code>{item.command}</code> · {item.result} · <code>{item.candidate_sha}</code>
                    {link && (
                      <>
                        {' '}
                        ·{' '}
                        <a href={link} target="_blank" rel="noreferrer" className="underline">
                          查看证据
                        </a>
                      </>
                    )}
                  </li>
                )
              })}
            </ul>
          ) : null}
        </section>
      )}
    </>
  )
}
