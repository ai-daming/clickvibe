import { useCallback, useEffect, useState } from 'react'
import {
  apiCancelWish,
  apiCreateGitHubIssue,
  apiCreateWish,
  apiDeleteWish,
  apiGetGitHubIssue,
  apiGetWorkspace,
  apiPublishToGitHub,
  apiRetryWish,
  apiStartExecute,
  apiStartGitHubIssue,
  apiSubmitDecisions,
  apiTriggerGrill,
  apiUpdateConfig,
  useClickVibeData,
} from './api.ts'
import { openWishInDshConversation, useDshWorkspaceContext } from './dsh-bridge.ts'
import { consumeComposerSeed, usePanelState } from './panel-state.ts'
import type { GitHubIssueDetailPayload, RoleBinding, RoleName, WishItem, WorkspacePayload } from './types.ts'
import { GitHubIssueDetailView } from './views/github-issue-detail.tsx'
import { SettingsView } from './views/settings-view.tsx'
import { WishComposer } from './views/wish-composer.tsx'
import { WishDetail } from './views/wish-detail.tsx'
import { WorkspaceView } from './views/workspace-view.tsx'

type ViewMode = 'workspace' | 'local-detail' | 'github-issue' | 'compose' | 'settings'

function buildDiscussionDraft(wish: WishItem): string {
  const lines = [`我们来讨论 ClickVibe 事项「${wish.title}」（${wish.id}）：`, '', wish.prompt]
  if (wish.blockedReason) {
    lines.push('', `当前阻塞原因：${wish.blockedReason}`)
  } else if (wish.decisionPackage?.summary) {
    lines.push('', `Planner 调研摘要：${wish.decisionPackage.summary}`)
  }
  return lines.join('\n')
}

export function ClickVibePanel(props: { onClose: () => void }) {
  const [view, setView] = useState<ViewMode>('workspace')
  const [selectedWishId, setSelectedWishId] = useState<string | null>(null)
  const [selectedGhIssue, setSelectedGhIssue] = useState<{ repoKey: string; number: number } | null>(null)
  const [ghDetail, setGhDetail] = useState<GitHubIssueDetailPayload | null>(null)
  const [ghDetailLoading, setGhDetailLoading] = useState(false)
  const [composerSeed, setComposerSeed] = useState<{ prompt?: string; workspace?: string }>({})
  const [busy, setBusy] = useState(false)
  const [notice, setNotice] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)

  const { workspaces: dshWorkspaces, activeWorkspace } = useDshWorkspaceContext()
  const [manualWorkspacePath, setManualWorkspacePath] = useState<string | null>(null)
  const activeWsPath = manualWorkspacePath ?? activeWorkspace?.path ?? ''

  const [workspaceData, setWorkspaceData] = useState<WorkspacePayload | null>(null)
  const [workspaceLoading, setWorkspaceLoading] = useState(false)

  // Reset manual override whenever DSH's left-sidebar active project changes.
  useEffect(() => {
    setManualWorkspacePath(null)
  }, [activeWorkspace?.path])

  const panelSnap = usePanelState()
  const { wishes, detail, config, loading, liveLogs, refreshWishes, refreshConfig } = useClickVibeData(
    view === 'local-detail' ? selectedWishId : null,
  )

  const loadWorkspace = useCallback(
    async (forceRefresh = false) => {
      if (!activeWsPath) {
        setWorkspaceData(null)
        return
      }
      setWorkspaceLoading(true)
      try {
        const data = await apiGetWorkspace(activeWsPath, forceRefresh)
        setWorkspaceData(data)
      } catch (err) {
        setError(err instanceof Error ? err.message : String(err))
      } finally {
        setWorkspaceLoading(false)
      }
    },
    [activeWsPath],
  )

  useEffect(() => {
    void loadWorkspace(false)
  }, [loadWorkspace, wishes])

  const loadGitHubIssueDetail = useCallback(async (repoKey: string, num: number) => {
    setGhDetailLoading(true)
    try {
      const next = await apiGetGitHubIssue(repoKey, num)
      setGhDetail(next)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setGhDetailLoading(false)
    }
  }, [])

  useEffect(() => {
    if (view !== 'github-issue' || !selectedGhIssue) return
    void loadGitHubIssueDetail(selectedGhIssue.repoKey, selectedGhIssue.number)
  }, [view, selectedGhIssue, wishes, loadGitHubIssueDetail])

  useEffect(() => {
    if (!panelSnap.composerSeed) return
    setComposerSeed({
      prompt: panelSnap.composerSeed.prompt,
      workspace: panelSnap.composerSeed.workspace ?? activeWsPath,
    })
    setView('compose')
    consumeComposerSeed()
  }, [panelSnap.composerSeed, activeWsPath])

  useEffect(() => {
    if (!notice) return
    const timer = setTimeout(() => setNotice(null), 4000)
    return () => clearTimeout(timer)
  }, [notice])

  const selectedWish = detail?.wish ?? wishes.find((w) => w.id === selectedWishId) ?? null
  const linkedGhWish = selectedGhIssue
    ? (wishes.find(
        (w) =>
          w.source?.channel === 'github' && w.source?.ref === `${selectedGhIssue.repoKey}#${selectedGhIssue.number}`,
      ) ?? null)
    : null
  const awaitingCount = wishes.filter((w) => w.status === 'awaiting_decision').length

  async function runAction(label: string | null, fn: () => Promise<void>) {
    setBusy(true)
    setError(null)
    try {
      await fn()
      if (label) setNotice(label)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <aside className="cv-panel" aria-label="ClickVibe 2.0 事项与交付面板">
      <header className="cv-header">
        <div className="cv-header-left">
          <span className="cv-brand">ClickVibe</span>
          {awaitingCount > 0 ? <span className="cv-pill cv-pill-warn">{awaitingCount} 待拍板</span> : null}
        </div>
        <div className="cv-header-actions">
          <button
            type="button"
            className="cv-icon-btn"
            data-active={view === 'compose' ? 'true' : 'false'}
            title="新建事项"
            onClick={() => {
              setComposerSeed({ workspace: activeWsPath })
              setView('compose')
            }}
          >
            + 新建
          </button>
          <button
            type="button"
            className="cv-icon-btn"
            data-active={view === 'settings' ? 'true' : 'false'}
            title="角色与模型设置"
            onClick={() => setView(view === 'settings' ? 'workspace' : 'settings')}
          >
            设置
          </button>
          <button type="button" className="cv-icon-btn" title="关闭面板" onClick={props.onClose}>
            ✕
          </button>
        </div>
      </header>

      {error ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>{error}</span>
          <button type="button" className="cv-icon-btn" onClick={() => setError(null)}>
            ✕
          </button>
        </div>
      ) : null}

      {notice ? (
        <div className="cv-banner cv-banner-info" role="status">
          <span>{notice}</span>
          <button type="button" className="cv-icon-btn" onClick={() => setNotice(null)}>
            ✕
          </button>
        </div>
      ) : null}

      <div className="cv-body">
        {view === 'compose' ? (
          <WishComposer
            packs={config?.packs ?? []}
            defaultPack={config?.config.defaultPack ?? 'general-dag'}
            workspaceInfo={workspaceData?.workspace}
            initialPrompt={composerSeed.prompt}
            initialWorkspace={composerSeed.workspace ?? activeWsPath}
            busy={busy}
            onCancel={() => setView('workspace')}
            onSubmitLocal={async (input) => {
              await runAction(input.autoGrill ? '已创建本地事项，Planner 正在调研…' : '已保存为本地事项', async () => {
                const created = await apiCreateWish(input)
                await refreshWishes()
                setSelectedWishId(created.id)
                setView('local-detail')
              })
            }}
            onSubmitGitHub={async (input) => {
              await runAction(input.autoGrill ? '已创建 GitHub Issue 并启动调研…' : '已创建 GitHub Issue', async () => {
                const res = await apiCreateGitHubIssue(input)
                await Promise.all([refreshWishes(), loadWorkspace(true)])
                setSelectedGhIssue({ repoKey: res.repoKey, number: res.issue.number })
                setView('github-issue')
              })
            }}
          />
        ) : view === 'settings' ? (
          <SettingsView
            config={config}
            busy={busy}
            onBack={() => setView('workspace')}
            onRefreshProbe={async () => {
              await runAction('已重新检测本机 CLI 与模型', async () => {
                await refreshConfig(true)
              })
            }}
            onApplyPreset={async (presetId) => {
              await runAction('已应用预设并热生效', async () => {
                await apiUpdateConfig({ presetId })
                await refreshConfig()
              })
            }}
            onSaveRole={async (role: RoleName, binding: RoleBinding) => {
              await runAction(`已更新 ${role} 配置并热生效`, async () => {
                await apiUpdateConfig({ roles: { [role]: binding } })
                await refreshConfig()
              })
            }}
            onSavePolicy={async (patch) => {
              await runAction('已更新全局交付策略', async () => {
                await apiUpdateConfig(patch)
                await refreshConfig()
              })
            }}
          />
        ) : view === 'github-issue' && selectedGhIssue ? (
          <GitHubIssueDetailView
            repoKey={selectedGhIssue.repoKey}
            data={ghDetail}
            linkedWish={linkedGhWish}
            loading={ghDetailLoading}
            liveLogs={linkedGhWish ? (liveLogs[linkedGhWish.id] ?? []) : []}
            busy={busy}
            onBack={() => {
              setSelectedGhIssue(null)
              setGhDetail(null)
              setView('workspace')
            }}
            onSelectIssueNumber={(num) => {
              setGhDetail(null)
              setSelectedGhIssue({ repoKey: selectedGhIssue.repoKey, number: num })
            }}
            onStartGrill={async () => {
              await runAction('已启动 Planner 调研该 Issue…', async () => {
                await apiStartGitHubIssue({
                  workspace: activeWsPath,
                  repoKey: selectedGhIssue.repoKey,
                  issueNumber: selectedGhIssue.number,
                  autoGrill: true,
                })
                await refreshWishes()
              })
            }}
            onSubmitDecisions={async (wishId, answers) => {
              await runAction('已提交拍板，正在编译并锁定契约…', async () => {
                await apiSubmitDecisions(wishId, answers)
                await refreshWishes()
              })
            }}
            onStartExecute={async (wishId) => {
              await runAction('已进入无人值守 DAG 执行…', async () => {
                await apiStartExecute(wishId)
                await refreshWishes()
              })
            }}
            onCancel={async (wishId) => {
              await runAction('已停止当前运行', async () => {
                await apiCancelWish(wishId)
                await refreshWishes()
              })
            }}
            onRetry={async (wishId) => {
              await runAction('正在重试当前阶段…', async () => {
                await apiRetryWish(wishId)
                await refreshWishes()
              })
            }}
            onPublishToGitHub={async (wishId) => {
              await runAction('已同步进展评论到 GitHub Issue', async () => {
                await apiPublishToGitHub(wishId)
                await loadGitHubIssueDetail(selectedGhIssue.repoKey, selectedGhIssue.number)
              })
            }}
            onDiscussInDsh={async () => {
              await runAction(null, async () => {
                const issue = ghDetail?.issue
                const draft = issue
                  ? `我们来讨论 GitHub Issue #${issue.number}：${issue.title}\n${issue.url}\n\n${issue.body || ''}`
                  : `我们来讨论 ${selectedGhIssue.repoKey}#${selectedGhIssue.number}`
                const res = await openWishInDshConversation(activeWsPath, draft)
                if (!res.ok) throw new Error(res.error)
                if (res.warning) setNotice(res.warning)
                else setNotice('已在 DSH 对话中预填 Issue 上下文')
              })
            }}
          />
        ) : view === 'local-detail' && selectedWish ? (
          <WishDetail
            wish={selectedWish}
            detail={detail}
            liveLogs={liveLogs[selectedWish.id] ?? []}
            busy={busy}
            onBack={() => {
              setSelectedWishId(null)
              setView('workspace')
            }}
            onSubmitDecisions={async (answers) => {
              await runAction('已提交拍板，正在编译并锁定契约…', async () => {
                await apiSubmitDecisions(selectedWish.id, answers)
                await refreshWishes()
              })
            }}
            onTriggerGrill={async () => {
              await runAction('已启动 Planner 调研澄清…', async () => {
                await apiTriggerGrill(selectedWish.id)
                await refreshWishes()
              })
            }}
            onStartExecute={async () => {
              await runAction('已进入无人值守 DAG 执行…', async () => {
                await apiStartExecute(selectedWish.id)
                await refreshWishes()
              })
            }}
            onCancel={async () => {
              await runAction('已停止当前运行', async () => {
                await apiCancelWish(selectedWish.id)
                await refreshWishes()
              })
            }}
            onRetry={async () => {
              await runAction('正在重试当前阶段…', async () => {
                await apiRetryWish(selectedWish.id)
                await refreshWishes()
              })
            }}
            onDelete={async () => {
              await runAction('已删除事项', async () => {
                await apiDeleteWish(selectedWish.id)
                setSelectedWishId(null)
                setView('workspace')
                await refreshWishes()
              })
            }}
            onDiscussInDsh={async () => {
              await runAction(null, async () => {
                const res = await openWishInDshConversation(selectedWish.workspace, buildDiscussionDraft(selectedWish))
                if (!res.ok) throw new Error(res.error)
                if (res.warning) setNotice(res.warning)
                else setNotice('已在 DSH 对话中预填讨论上下文')
              })
            }}
          />
        ) : (
          <WorkspaceView
            dshWorkspaces={dshWorkspaces}
            selectedWorkspacePath={activeWsPath}
            workspaceData={workspaceData}
            workspaceLoading={workspaceLoading}
            allWishes={wishes}
            allLoading={loading}
            onChangeWorkspace={(wsPath) => {
              setManualWorkspacePath(wsPath)
            }}
            onRefreshWorkspace={() => void loadWorkspace(true)}
            onSelectGitHubIssue={(repoKey, issueNumber) => {
              setGhDetail(null)
              setSelectedGhIssue({ repoKey, number: issueNumber })
              setView('github-issue')
            }}
            onSelectLocalWish={(wishId) => {
              setSelectedWishId(wishId)
              setView('local-detail')
            }}
            onNewItem={() => {
              setComposerSeed({ workspace: activeWsPath })
              setView('compose')
            }}
          />
        )}
      </div>
    </aside>
  )
}
