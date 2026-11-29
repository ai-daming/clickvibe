import { formatRelativeTime, isWishRunning, STATUS_META, type WishItem, workspaceBasename } from '../types.ts'

interface WishListProps {
  wishes: WishItem[]
  loading: boolean
  onSelect: (wishId: string) => void
  onNewWish: () => void
}

interface WishGroup {
  key: string
  title: string
  items: WishItem[]
}

function groupWishes(wishes: WishItem[]): WishGroup[] {
  const awaiting: WishItem[] = []
  const active: WishItem[] = []
  const blocked: WishItem[] = []
  const done: WishItem[] = []

  for (const w of wishes) {
    if (w.status === 'awaiting_decision') awaiting.push(w)
    else if (w.status === 'blocked') blocked.push(w)
    else if (w.status === 'delivered' || w.status === 'cancelled') done.push(w)
    else active.push(w)
  }

  return [
    { key: 'awaiting', title: '待你拍板', items: awaiting },
    { key: 'active', title: '进行中 / 待启动', items: active },
    { key: 'blocked', title: '阻塞需介入', items: blocked },
    { key: 'done', title: '已完成', items: done },
  ].filter((g) => g.items.length > 0)
}

export function WishList(props: WishListProps) {
  if (props.loading) {
    return <div className="cv-hint">正在加载事项…</div>
  }

  if (props.wishes.length === 0) {
    return (
      <div className="cv-empty">
        <div className="cv-empty-title">暂无本地事项</div>
        <div className="cv-empty-desc">
          在 DSH 对话输入框点「✦ 发起事项」，或点下方按钮新建。Planner 会先只读调研现场，再把关键取舍整理成决策卡。
        </div>
        <button type="button" className="cv-btn cv-btn-primary" onClick={props.onNewWish}>
          + 新建事项
        </button>
      </div>
    )
  }

  const groups = groupWishes(props.wishes)

  return (
    <>
      {groups.map((group) => (
        <section key={group.key}>
          <div className="cv-group-head">
            <span>{group.title}</span>
            <span>{group.items.length}</span>
          </div>
          <div className="cv-group-list">
            {group.items.map((wish) => {
              const meta = STATUS_META[wish.status]
              const running = isWishRunning(wish.status)
              const tasks = wish.contract?.tasks ?? []
              const passedCount = tasks.filter((t) => t.status === 'passed').length
              const lastVerdict = wish.reviewVerdicts[wish.reviewVerdicts.length - 1]
              const isGithub = wish.source?.channel === 'github'
              const snippet =
                wish.status === 'awaiting_decision'
                  ? wish.decisionPackage?.summary || `有 ${wish.decisionPackage?.questions.length ?? 0} 项待拍板`
                  : wish.status === 'blocked'
                    ? wish.blockedReason
                    : lastVerdict?.decisionBrief || lastVerdict?.summary || wish.prompt

              return (
                <button
                  key={wish.id}
                  type="button"
                  className="cv-wish-card"
                  data-urgent={wish.status === 'awaiting_decision' ? 'true' : 'false'}
                  onClick={() => props.onSelect(wish.id)}
                >
                  <div className="cv-wish-card-top">
                    <span className="cv-wish-title">{wish.title}</span>
                    <span className={`cv-pill cv-pill-${meta.tone}`}>
                      {running ? <span className="cv-pulse-dot" /> : null}
                      {meta.label}
                    </span>
                  </div>

                  {snippet ? <div className="cv-wish-snippet">{snippet}</div> : null}

                  <div className="cv-wish-meta">
                    <span className="cv-tag">{isGithub ? 'GitHub' : '本地'}</span>
                    <span title={wish.workspace}>{workspaceBasename(wish.workspace)}</span>
                    {tasks.length > 0 ? (
                      <>
                        <span>·</span>
                        <span>
                          任务 {passedCount}/{tasks.length}
                        </span>
                      </>
                    ) : null}
                    {wish.status === 'awaiting_decision' && wish.decisionPackage ? (
                      <>
                        <span>·</span>
                        <span>{wish.decisionPackage.questions.length} 个决策点</span>
                      </>
                    ) : null}
                    <span style={{ marginLeft: 'auto' }}>{formatRelativeTime(wish.updatedAt)}</span>
                  </div>
                </button>
              )
            })}
          </div>
        </section>
      ))}
    </>
  )
}
