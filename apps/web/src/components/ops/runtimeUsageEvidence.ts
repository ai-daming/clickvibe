import type { UsageDetailView, UsageFactView } from './usageContract'
import type { CredentialSelectionView, UsageRuntimeExecutionView, UsageRuntimeTeamView } from './usageRuntimeContract'

export function executionAttempts(execution: UsageRuntimeExecutionView) {
  return execution.attempts?.length ? execution.attempts : [execution.selection]
}

export function executionKey(execution: UsageRuntimeExecutionView) {
  const first = executionAttempts(execution)[0]
  return JSON.stringify([
    first.source, first.project, first.issue, first.device, first.record_channel,
    first.record_conversation, first.record_key, first.launch, first.id,
  ])
}

/** Mirrors usage.Fact.Key. The key is only meaningful inside the archived record scope. */
function requestKey(fact: UsageFactView) {
  if (!fact.cli && !fact.native_session_id) return ''
  const rank = ['native-session', 'stdout-stream', 'terminal'].indexOf(fact.origin ?? '')
  const identity = fact.request_id ? `req:${fact.request_id}`
    : fact.message_id ? `msg:${fact.message_id}`
      : `idx:${rank === -1 ? 3 : rank}:${fact.index ?? 0}`
  return [fact.cli ?? '', fact.native_session_id ?? '', identity].join('\x1f')
}

export function sameArchiveScope(detail: UsageDetailView, selection: CredentialSelectionView) {
  return Boolean(selection.record_channel && selection.record_key &&
    detail.record_channel === selection.record_channel &&
    detail.record_key === selection.record_key &&
    (detail.project ?? '') === (selection.project ?? '') &&
    (detail.issue ?? '') === (selection.issue ?? '') &&
    (detail.record_conversation ?? '') === (selection.record_conversation ?? '') &&
    (!selection.device || !detail.device || detail.device === selection.device) &&
    (selection.source !== 'team' || selection.launch.member === detail.agent))
}

export function hasRequestEvidence(detail: UsageDetailView, selection: CredentialSelectionView) {
  const key = requestKey(detail.fact)
  return Boolean(key && selection.request_keys?.includes(key) && sameArchiveScope(detail, selection))
}

export function requestEvidenceTokens(details: UsageDetailView[]) {
  const sum = (field: 'input_tokens' | 'output_tokens' | 'cache_read_tokens' | 'cache_write_tokens') => {
    let total: number | undefined
    for (const { fact } of details) {
      const tokens = fact[field]
      if (typeof tokens === 'number') total = (total ?? 0) + tokens
    }
    return total
  }
  return {
    input: sum('input_tokens'),
    output: sum('output_tokens'),
    read: sum('cache_read_tokens'),
    write: sum('cache_write_tokens'),
  }
}

export function locatableAttempts(attempts: CredentialSelectionView[]) {
  return attempts.filter((selection) => selection.record_channel && selection.record_key &&
    selection.request_keys?.length &&
    (selection.source === 'team'
      ? selection.project && selection.issue && selection.launch.member
      : selection.source === 'intake' && selection.record_conversation))
}

export function memberExecutions(
  executions: UsageRuntimeExecutionView[],
  team: UsageRuntimeTeamView,
  member: string,
) {
  const { session, instance } = team.snapshot ?? {}
  if (!session || !team.runner_id) return []
  return executions.filter(({ selection }) =>
    selection.source === 'team' &&
    selection.device === team.runner_id &&
    selection.project === team.project &&
    selection.issue?.replace(/^#/, '') === team.issue.replace(/^#/, '') &&
    selection.launch.session === session &&
    selection.launch.member === member &&
    (!instance || instance === selection.launch.instance),
  )
}
