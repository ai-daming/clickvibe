import type { TeamDetailData, TeamMemberSummary, TeamRunGroup } from './contracts'
import type { UsageDetailView } from '../ops/usageContract'

export function makeMember(
  patch: Partial<TeamMemberSummary> & { session: string; id: string },
): TeamMemberSummary {
  return { role: 'worker', ...patch }
}

export function makeGroup(patch: Partial<TeamRunGroup> & { session: string }): TeamRunGroup {
  return {
    current: false,
    members: [],
    run: {
      session: patch.session,
      start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start' },
      seconds: 300,
    },
    ...patch,
  }
}

export function makeUsageDetail(patch: Partial<UsageDetailView> = {}): UsageDetailView {
  const base: UsageDetailView = {
    project: 'demo',
    issue: '42',
    channel: 'team',
    role: 'worker',
    agent: 'w1',
    record_channel: 'team',
    record_key: 'sess-1',
    record_kind: 'journal',
    fact: {
      model: 'gpt-5',
      provider: 'OpenAI',
      occurred_at: '2026-03-01T02:00:00Z',
      input_tokens: 100,
      output_tokens: 20,
    },
  }
  return {
    ...base,
    ...patch,
    fact: { ...base.fact, ...(patch.fact ?? {}) },
  }
}

export function makeTeamData(patch: Partial<TeamDetailData> = {}): TeamDetailData {
  return {
    project: 'demo',
    issue: '42',
    runner: { id: 'r1', name: 'linux-01' },
    firstStart: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start' },
    runSeconds: 600,
    usage: {
      requests: 2,
      reported: 2,
      true_zero: 0,
      missing: 0,
      input_tokens: 300,
      output_tokens: 60,
    },
    groups: [],
    ...patch,
  }
}
