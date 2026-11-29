import { useState } from 'react'
import {
  type DshWorkspaceOption,
  formatRelativeTime,
  type GitHubIssueSummary,
  isWishRunning,
  STATUS_META,
  type WishItem,
  type WorkspacePayload,
  workspaceBasename,
} from '../types.ts'
import { WishList } from './wish-list.tsx'

interface WorkspaceViewProps {
  dshWorkspaces: DshWorkspaceOption[]
  selectedWorkspacePath: string
  workspaceData: WorkspacePayload | null
  workspaceLoading: boolean
  allWishes: WishItem[]
  allLoading: boolean
  onChangeWorkspace: (wsPath: string) => void
  onRefreshWorkspace: () => void
  onSelectGitHubIssue: (repoKey: string, issueNumber: number) => void
  onSelectLocalWish: (wishId: string) => void
  onNewItem: () => void
}

type ScopeTab = 'project' | 'global'
type SourceFilter = 'all' | 'github' | 'local'
type GroupBy = 'readiness' | 'milestone'

function isIssueBlocked(issue: GitHubIssueSummary): boolean {
  return issue.blockedBy.some((dep) => dep.state.toUpperCase() === 'OPEN')
}

function groupGitHubIssues(
  issues: GitHubIssueSummary[],
  groupBy: GroupBy,
): Array<{ key: string; title: string; items: GitHubIssueSummary[] }> {
  if (groupBy === 'milestone') {
    const map = new Map<string, GitHubIssueSummary[]>()
    for (const issue of issues) {
      const title = issue.milestone?.title ?? '无里程碑'
      const list = map.get(title) ?? []
      list.push(issue)
      map.set(title, list)
    }
    return [...map.entries()].map(([title, items]) => ({ key: `ms:${title}`, title, items }))
  }

  const active: GitHubIssueSummary[] = []
  const ready: GitHubIssueSummary[] = []
  const blocked: GitHubIssueSummary[] = []

  for (const issue of issues) {
    if (issue.linkedWish && issue.linkedWish.status !== 'cancelled') active.push(issue)
    else if (isIssueBlocked(issue)) blocked.push(issue)
    else ready.push(issue)
  }

  return [
    { key: 'active', title: 'ClickVibe 推进中', items: active },
    { key: 'ready', title: '依赖已就绪', items: ready },
    { key: 'blocked', title: '被前置依赖阻塞', items: blocked },
  ].filter((g) => g.items.length > 0)
}

export function WorkspaceView(props: WorkspaceViewProps) {
  const [scope, setScope] = useState<ScopeTab>('project')
  const [sourceFilter, setSourceFilter] = useState<SourceFilter>('all')
  const [groupBy, setGroupBy] = useState<GroupBy>('readiness')

  const wsInfo = props.workspaceData?.workspace
  const hasGitHub = Boolean(wsInfo?.github)
  const ghIssues = props.workspaceData?.githubIssues ?? []
  const localItems = props.workspaceData?.localItems ?? []

  const globalActiveCount = props.allWishes.filter(
    (w) => w.status === 'awaiting_decision' || isWishRunning(w.status) || w.status === 'blocked',
  ).length

  const showGitHub = hasGitHub && (sourceFilter === 'all' || sourceFilter === 'github')
  const showLocal = !hasGitHub || sourceFilter === 'all' || sourceFilter === 'local'
  const groupedIssues = groupGitHubIssues(ghIssues, groupBy)

  return (
    <>
      <div className="cv-scope-bar">
        <div className="cv-segmented" role="tablist" aria-label="视图范围">
          <button
            type="button"
            role="tab"
            aria-selected={scope === 'project'}
            className="cv-seg-btn"
            data-active={scope === 'project' ? 'true' : 'false'}
            onClick={() => setScope('project')}
          >
            当前项目
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={scope === 'global'}
            className="cv-seg-btn"
            data-active={scope === 'global' ? 'true' : 'false'}
            onClick={() => setScope('global')}
          >
            全局事项
            {globalActiveCount > 0 ? <span className="cv-seg-count">{globalActiveCount}</span> : null}
          </button>
        </div>

        {scope === 'project' ? (
          <div className="cv-ws-context">
            <div className="cv-row">
              {props.dshWorkspaces.length > 1 ? (
                <select
                  className="cv-select"
                  aria-label="当前工作区"
                  value={props.selectedWorkspacePath}
                  onChange={(e) => props.onChangeWorkspace(e.target.value)}
                >
                  {props.dshWorkspaces.map((ws) => (
                    <option key={ws.workspaceId} value={ws.path}>
                      {ws.isCurrent ? '● ' : ''}
                      {ws.title}
                    </option>
                  ))}
                </select>
              ) : (
                <div className="cv-ws-name" title={props.selectedWorkspacePath}>
                  {wsInfo?.name ||
                    (props.selectedWorkspacePath ? workspaceBasename(props.selectedWorkspacePath) : '未选中项目')}
                </div>
              )}
              <button
                type="button"
                className="cv-icon-btn"
                title="刷新当前项目 Issues 与状态"
                disabled={props.workspaceLoading || !props.selectedWorkspacePath}
                onClick={props.onRefreshWorkspace}
              >
                ↻
              </button>
            </div>

            {wsInfo ? (
              <div className="cv-wish-meta">
                {wsInfo.github ? (
                  <span className="cv-pill cv-pill-business cv-mono">{wsInfo.github.repoKey}</span>
                ) : (
                  <span className="cv-pill cv-pill-muted">本地项目</span>
                )}
                {wsInfo.branch ? <span className="cv-tag cv-mono">⎇ {wsInfo.branch}</span> : null}
                {wsInfo.github ? (
                  <span className="cv-hint">{ghIssues.length} Open Issues</span>
                ) : (
                  <span className="cv-hint">{localItems.length} 本地事项</span>
                )}
              </div>
            ) : null}
          </div>
        ) : null}
      </div>

      {scope === 'global' ? (
        <WishList
          wishes={props.allWishes}
          loading={props.allLoading}
          onSelect={(wishId) => {
            const target = props.allWishes.find((w) => w.id === wishId)
            const ghRef = target?.source?.channel === 'github' ? target.source.ref?.match(/^([^#]+)#(\d+)$/) : null
            if (ghRef) {
              props.onSelectGitHubIssue(ghRef[1], Number(ghRef[2]))
            } else {
              props.onSelectLocalWish(wishId)
            }
          }}
          onNewWish={props.onNewItem}
        />
      ) : !props.selectedWorkspacePath ? (
        <div className="cv-empty">
          <div className="cv-empty-title">请先在左侧选择一个项目</div>
          <div className="cv-empty-desc">
            在 DSH 左侧边栏打开任意项目会话后，ClickVibe 会自动读取该项目的 GitHub Issues 或本地事项。
          </div>
          <button type="button" className="cv-btn cv-btn-primary" onClick={props.onNewItem}>
            + 手动发起事项
          </button>
        </div>
      ) : props.workspaceLoading && !props.workspaceData ? (
        <div className="cv-hint">正在读取项目上下文与 Issues…</div>
      ) : (
        <>
          {hasGitHub ? (
            <div className="cv-filter-bar">
              <div className="cv-row">
                {(['all', 'github', 'local'] as SourceFilter[]).map((key) => (
                  <button
                    key={key}
                    type="button"
                    className="cv-filter-pill"
                    data-active={sourceFilter === key ? 'true' : 'false'}
                    onClick={() => setSourceFilter(key)}
                  >
                    {key === 'all'
                      ? `全部 (${ghIssues.length + localItems.length})`
                      : key === 'github'
                        ? `GitHub (${ghIssues.length})`
                        : `本地 (${localItems.length})`}
                  </button>
                ))}
              </div>
              {showGitHub && ghIssues.length > 0 ? (
                <select
                  className="cv-select cv-select-compact"
                  aria-label="Issue 分组方式"
                  value={groupBy}
                  onChange={(e) => setGroupBy(e.target.value as GroupBy)}
                >
                  <option value="readiness">按推进/依赖</option>
                  <option value="milestone">按里程碑</option>
                </select>
              ) : null}
            </div>
          ) : null}

          {props.workspaceData?.githubError ? (
            <div className="cv-card cv-card-error">
              <div className="cv-section-title">GitHub Issues 加载失败</div>
              <div className="cv-hint">{props.workspaceData.githubError}</div>
            </div>
          ) : null}

          {showGitHub ? (
            ghIssues.length === 0 ? (
              !props.workspaceData?.githubError ? (
                <div className="cv-empty">
                  <div className="cv-empty-title">当前仓库暂无 Open Issues</div>
                  <div className="cv-empty-desc">
                    你可以直接新建一条事项（支持同步创建为 GitHub Issue，或先作为本地事项调研）。
                  </div>
                  <button type="button" className="cv-btn cv-btn-primary" onClick={props.onNewItem}>
                    + 新建事项
                  </button>
                </div>
              ) : null
            ) : (
              groupedIssues.map((group) => (
                <section key={group.key}>
                  <div className="cv-group-head">
                    <span>{group.title}</span>
                    <span>{group.items.length}</span>
                  </div>
                  <div className="cv-group-list">
                    {group.items.map((issue) => {
                      const linked = issue.linkedWish
                      const linkedMeta = linked ? STATUS_META[linked.status] : null
                      const running = linked ? isWishRunning(linked.status) : false
                      const blockedDeps = issue.blockedBy.filter((d) => d.state.toUpperCase() === 'OPEN')
                      const urgent = linked?.status === 'awaiting_decision'

                      return (
                        <button
                          key={issue.number}
                          type="button"
                          className="cv-wish-card"
                          data-urgent={urgent ? 'true' : 'false'}
                          onClick={() => props.onSelectGitHubIssue(wsInfo!.github!.repoKey, issue.number)}
                        >
                          <div className="cv-wish-card-top">
                            <span className="cv-wish-title">
                              <span className="cv-gh-num cv-mono">#{issue.number}</span> {issue.title}
                            </span>
                            {linkedMeta ? (
                              <span className={`cv-pill cv-pill-${linkedMeta.tone}`}>
                                {running ? <span className="cv-pulse-dot" /> : null}
                                {linkedMeta.label}
                              </span>
                            ) : blockedDeps.length > 0 ? (
                              <span className="cv-pill cv-pill-warn">待 #{blockedDeps[0].number}</span>
                            ) : (
                              <span className="cv-pill cv-pill-muted">就绪</span>
                            )}
                          </div>

                          {issue.labels.length > 0 ? (
                            <div className="cv-row-wrap">
                              {issue.labels.slice(0, 4).map((l) => (
                                <span key={l} className="cv-tag">
                                  {l}
                                </span>
                              ))}
                            </div>
                          ) : null}

                          <div className="cv-wish-meta">
                            {issue.milestone ? <span>{issue.milestone.title}</span> : null}
                            {issue.commentsCount > 0 ? (
                              <>
                                {issue.milestone ? <span>·</span> : null}
                                <span>{issue.commentsCount} 评论</span>
                              </>
                            ) : null}
                            {linked?.contract ? (
                              <>
                                <span>·</span>
                                <span>
                                  任务 {linked.contract.tasks.filter((t) => t.status === 'passed').length}/
                                  {linked.contract.tasks.length}
                                </span>
                              </>
                            ) : null}
                            <span style={{ marginLeft: 'auto' }}>{formatRelativeTime(issue.updatedAt)}</span>
                          </div>
                        </button>
                      )
                    })}
                  </div>
                </section>
              ))
            )
          ) : null}

          {showLocal ? (
            hasGitHub ? (
              localItems.length > 0 || sourceFilter === 'local' ? (
                <section>
                  {sourceFilter === 'all' ? (
                    <div className="cv-group-head">
                      <span>本地事项（未发到 GitHub）</span>
                      <span>{localItems.length}</span>
                    </div>
                  ) : null}
                  <WishList
                    wishes={localItems}
                    loading={false}
                    onSelect={props.onSelectLocalWish}
                    onNewWish={props.onNewItem}
                  />
                </section>
              ) : null
            ) : (
              <WishList
                wishes={localItems}
                loading={false}
                onSelect={props.onSelectLocalWish}
                onNewWish={props.onNewItem}
              />
            )
          ) : null}
        </>
      )}
    </>
  )
}
