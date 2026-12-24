// Runner lookup for the team detail surfaces: GET /api/status teams carry
// the Runner currently serving each (project, issue). Matching is always by
// both exact identifiers, never the issue number alone, and an incomplete
// list becomes one bounded local notice instead of a guessed owner.
import type { RuntimeStatus } from '../ops/runtimeModel'
import type { TeamNotice, TeamRunnerRef } from './contracts'

export function boundedText(text: string, max = 240): string {
  return text.length > max ? `${text.slice(0, max - 1)}…` : text
}

export function runnerFromStatus(
  status: RuntimeStatus,
  project: string,
  issue: string,
): { runner?: TeamRunnerRef; notice?: TeamNotice } {
  const team = status.teams.find((tm) => tm.project === project && tm.issue === issue)
  const incomplete = Boolean(status.incompleteLists?.teams || status.problems?.teams?.length)
  const incompleteNotice = (): TeamNotice => {
    const details = status.problems?.teams?.length
      ? `：${boundedText(status.problems.teams.join('；'))}`
      : ''
    return {
      section: 'runner',
      message: `Runner 状态列表不完整，暂时无法确认当前 Runner${details}`,
      request: '/api/status',
    }
  }
  if (!team) {
    return incomplete ? { notice: incompleteNotice() } : {}
  }
  const id = typeof team.runner_id === 'string' && team.runner_id.trim()
    ? team.runner_id.trim()
    : undefined
  let name = typeof team.runner_name === 'string' && team.runner_name.trim()
    ? team.runner_name.trim()
    : undefined
  if (!name && id) {
    const runner = status.runners.find((r) => r.id === id)
    if (runner && typeof runner.name === 'string' && runner.name.trim()) {
      name = runner.name.trim()
    }
  }
  if (!id && !name) {
    return incomplete ? { notice: incompleteNotice() } : {}
  }
  return { runner: { ...(id ? { id } : {}), ...(name ? { name } : {}) } }
}
