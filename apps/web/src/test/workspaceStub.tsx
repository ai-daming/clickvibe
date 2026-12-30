import { useEffect } from 'react'
import type { FocusIssue, OpsLocateTarget } from '../components/ops/contracts'
import type { ProjectRoute } from '../consoleRoute'

// Test double of the workbench shell contract (issue #1135, wave B): the
// route flows in, the navigation events flow out. The real Workspace is
// exercised by wave A's own tests; App-level tests stub it with this
// component so the shell's URL behaviour is asserted in isolation.
export default function WorkspaceStub({
  active,
  route,
  focusIssue,
  onFocusConsumed,
  onProjectNavigate,
  onResolveRoot,
  onLocate,
  onReturnToSystem,
}: {
  active?: boolean
  route?: ProjectRoute
  focusIssue?: FocusIssue | null
  onFocusConsumed?: () => void
  onProjectNavigate?: (route: ProjectRoute) => void
  onResolveRoot?: (project: string) => void
  onLocate?: (target: OpsLocateTarget) => void
  onReturnToSystem?: () => void
}) {
  // Mirror the real workbench's root landing: an active root desk resolves
  // the first available project exactly once per root visit.
  useEffect(() => {
    if (active && !route) onResolveRoot?.('demo')
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, route])
  return (
    <div data-testid="workspace">
      <span data-testid="ws-active">{active ? 'active' : 'inactive'}</span>
      <span data-testid="ws-route">{route ? JSON.stringify(route) : ''}</span>
      <span data-testid="ws-focus">{focusIssue ? `${focusIssue.project}#${focusIssue.issue}` : ''}</span>
      <button type="button" onClick={() => onFocusConsumed?.()}>消费聚焦</button>
      <button type="button" onClick={() => onProjectNavigate?.({ kind: 'project', project: 'demo', page: 'chats' })}>
        导航全部会话
      </button>
      <button
        type="button"
        onClick={() => onProjectNavigate?.({ kind: 'project', project: 'demo', page: 'issues', view: 'graph' })}
      >
        导航依赖图
      </button>
      <button
        type="button"
        onClick={() => onProjectNavigate?.({ kind: 'project', project: 'demo', page: 'chat', chatId: 'c7' })}
      >
        导航对话
      </button>
      <button type="button" onClick={() => onLocate?.({ view: 'logs', locate: { project: 'demo', issue: '42' } })}>
        定位日志
      </button>
      {onReturnToSystem && <button type="button" onClick={onReturnToSystem}>返回系统</button>}
    </div>
  )
}
