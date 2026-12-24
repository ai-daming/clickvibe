import { describe, expect, it } from 'vitest'
import type { Item } from './api/types'
import { normalizeStatus } from './components/ops/runtimeModel'
import { parseReplayReport } from './components/replay/parse'
import { buildTeamDetailData } from './components/team/teamModel'
import { runnerFromStatus } from './components/team/teamRunner'
import { parseUsageSummary, summarizeUsageRows } from './components/team/usageFacts'
import type { UsageRowView } from './components/ops/usageContract'

function baseReport(patch: Record<string, unknown> = {}): Record<string, any> {
  const out: Record<string, any> = {
    project: 'demo',
    issue: '42',
    members: [],
    review: { rounds: [], ready: false },
    ...patch,
  }
  return out
}

function item(patch: Partial<Item> = {}): Item {
  return {
    project: 'demo',
    issue: { id: '42', title: 'work', body: 'goal' },
    status: 'running',
    pr: { id: '', branch: '', head: '', base: '' },
    ...patch,
  }
}

function parsed(raw: Record<string, unknown>) {
  const report = parseReplayReport(raw, 'demo', '42')
  if (!report) throw new Error('expected report to parse')
  return report
}

const usageRow = (patch: Partial<UsageRowView> = {}): UsageRowView => ({
  requests: 1,
  reported: 1,
  true_zero: 0,
  missing: 0,
  input_tokens: 10,
  output_tokens: 2,
  costs: [],
  cost_unknown: 0,
  ...patch,
})

describe('replay runtime parsing', () => {
  it('parses the shared RuntimeReport and keeps every missing fact absent', () => {
    const report = parsed(
      baseReport({
        runtime: {
          first_start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start', session: 's1' },
          runs: [
            { session: 's1', start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start', session: 's1' }, seconds: 12 },
            { session: 's2', start_missing: 'unproven' },
          ],
          members: [
            {
              session: 's1',
              id: 'dev',
              role: 'worker',
              seconds: 150,
              usage: { requests: 2, reported: 2, true_zero: 0, missing: 0, input_tokens: 30 },
              latest_model: {
                model: 'zai/glm-5.3',
                provider: 'zai',
                source: 'last-reported',
                occurred_at: '2026-03-01T02:00:00Z',
                session: 's1',
                instance: 'inst-a',
              },
            },
          ],
          usage: {
            generated: '2026-03-01T03:00:00Z',
            time_zone: 'UTC',
            rows: [{ requests: 2, reported: 2, true_zero: 0, missing: 0, input_tokens: 30 }],
            details: [
              {
                project: 'demo',
                issue: '42',
                record_channel: 'team',
                record_key: 's1',
                agent: 'dev',
                fact: { occurred_at: '2026-03-01T02:00:00Z', model: 'zai/glm-5.3', input_tokens: 30 },
              },
            ],
            gaps: [{ scope: 'journal:x', reason: 'unreadable' }],
          },
          gaps: [{ scope: 'events:demo#42', reason: 'partial', from: '2026-03-01T00:00:00Z' }],
        },
      }),
    )
    expect(report.notes).toEqual([])
    expect(report.runtime?.first_start).toEqual({
      started_at: '2026-03-01T01:00:00Z',
      kind: 'team-start',
      session: 's1',
    })
    expect(report.runtime?.start_missing).toBeUndefined()
    expect(report.runtime?.runs).toEqual([
      { session: 's1', start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start', session: 's1' }, seconds: 12 },
      { session: 's2', start_missing: 'unproven' },
    ])
    expect(report.runtime?.members?.[0]).toMatchObject({
      session: 's1',
      id: 'dev',
      role: 'worker',
      seconds: 150,
      latest_model: { model: 'zai/glm-5.3', source: 'last-reported' },
    })
    expect(report.runtime?.members?.[0].usage?.input_tokens).toBe(30)
    expect(report.runtime?.members?.[0].usage?.output_tokens).toBeUndefined()
    expect(report.runtime?.usage?.details).toHaveLength(1)
    expect(report.runtime?.usage?.gaps).toEqual([{ scope: 'journal:x', reason: 'unreadable' }])
    expect(report.runtime?.gaps).toEqual([
      { scope: 'events:demo#42', reason: 'partial', from: '2026-03-01T00:00:00Z' },
    ])
  })

  it('keeps older replay payloads compatible and degrades malformed runtime pieces locally', () => {
    const legacy = parsed(baseReport({ members: [{ id: 'lead', session: 's1', role: 'lead' }] }))
    expect(legacy.runtime).toBeUndefined()
    expect(legacy.notes).toEqual([])

    const bad = parsed(
      baseReport({
        runtime: {
          first_start: { started_at: 'not-a-time', kind: 'team-start' },
          start_missing: 'unstarted',
          runs: [
            { session: 's1', seconds: -1 },
            { session: 's2', start: { started_at: '2026-03-01T01:00:00Z', kind: 'queue-verification' }, seconds: 0 },
            'bad-run',
          ],
          members: [
            { id: 'dev', session: 's1', seconds: 9, latest_model: { model: 'm', source: 'wrong' } },
            { session: 's1' },
            {
              id: 'api',
              session: 's1',
              usage: { requests: 'bad' },
            },
          ],
          usage: { rows: 'bad' },
          gaps: [{ scope: 'x', reason: 'y' }, { scope: 1 }],
        },
      }),
    )
    expect(bad.runtime?.first_start).toBeUndefined()
    expect(bad.runtime?.start_missing).toBe('unstarted')
    expect(bad.runtime?.runs).toEqual([
      { session: 's1' },
      {
        session: 's2',
        start: { started_at: '2026-03-01T01:00:00Z', kind: 'queue-verification' },
        seconds: 0,
      },
    ])
    expect(bad.runtime?.members).toEqual([
      { id: 'dev', session: 's1', seconds: 9 },
      { id: 'api', session: 's1' },
    ])
    expect(bad.runtime?.usage).toBeUndefined()
    expect(bad.runtime?.gaps).toEqual([{ scope: 'x', reason: 'y' }])
    expect(bad.notes).toEqual(
      expect.arrayContaining([
        '首次开始字段异常，已跳过',
        '部分运行轮次字段异常，已按未记录处理',
        '部分运行轮次记录异常，已跳过',
        '成员 dev 的最近模型字段异常，已跳过',
        '成员 api 的用量摘要字段异常，已跳过',
        '部分成员运行事实记录异常，已跳过',
        '运行用量数据异常，已跳过',
        '部分运行记录缺口字段异常，已跳过',
      ]),
    )
  })

  it('keeps verified runtime usage rows/details when a sibling entry is malformed', () => {
    const report = parsed(
      baseReport({
        runtime: {
          usage: {
            generated: 'g',
            time_zone: 'UTC',
            rows: [
              { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 0 },
              { requests: 'bad' },
            ],
            details: [
              {
                project: 'demo',
                issue: '42',
                record_channel: 'team',
                record_key: 's1',
                agent: 'dev',
                fact: { occurred_at: '2026-03-01T02:00:00Z', input_tokens: 0 },
              },
              { project: 'demo', issue: '42', fact: 'bad' },
            ],
            gaps: [{ scope: 'journal:x', reason: 'unreadable' }, { scope: 1 }],
          },
        },
      }),
    )
    expect(report.runtime?.usage?.rows).toHaveLength(1)
    expect(report.runtime?.usage?.rows?.[0].input_tokens).toBe(0)
    expect(report.runtime?.usage?.details).toHaveLength(1)
    expect(report.runtime?.usage?.details?.[0].agent).toBe('dev')
    expect(report.runtime?.usage?.gaps).toEqual([{ scope: 'journal:x', reason: 'unreadable' }])
    expect(report.notes).toEqual(
      expect.arrayContaining([
        '部分运行用量汇总行字段异常，已跳过',
        '部分运行用量明细字段异常，已跳过',
        '部分运行用量缺口字段异常，已跳过',
      ]),
    )

    const allRowsBad = parsed(
      baseReport({ runtime: { usage: { rows: [{ requests: 'bad' }] } } }),
    )
    expect(allRowsBad.runtime?.usage).toBeUndefined()
    expect(allRowsBad.runtime).toBeUndefined()
    expect(allRowsBad.notes).toEqual(
      expect.arrayContaining(['部分运行用量汇总行字段异常，已跳过', '运行用量数据异常，已跳过']),
    )
  })

  it('skips a non-object runtime without disturbing the replay and notes an empty one', () => {
    const wrong = parsed(baseReport({ runtime: 'broken', members: [{ id: 'lead', session: 's1' }] }))
    expect(wrong.runtime).toBeUndefined()
    expect(wrong.members).toHaveLength(1)
    expect(wrong.notes).toContain('运行数据字段异常，已跳过')

    const empty = parsed(baseReport({ runtime: {} }))
    expect(empty.runtime).toBeUndefined()
    expect(empty.notes).toContain('运行数据字段为空或异常，已跳过')
  })
})

describe('team detail merging', () => {
  const raw = baseReport({
    active_session: 's2',
    unattributed: 2,
    archive_incomplete: true,
    members: [
      {
        id: 'dev',
        session: 's1',
        role: 'worker',
        specialist: 'designer',
        name: '设计师',
        version: 'v1',
        actions: [
          { id: 'a1', kind: 'done', time: '2026-03-01T01:10:00Z', text: 'old done' },
          { id: 'a2', kind: 'command', time: '2026-03-01T01:20:00Z' },
        ],
      },
      {
        id: 'api',
        session: 's2',
        role: 'worker',
        actions: [
          { id: 'b1', kind: 'command', time: '2026-03-01T02:10:00Z' },
          { id: 'b2', kind: 'done', time: '2026-03-01T02:30:00Z', text: 'done' },
          { id: 'b3', kind: 'message', time: '2026-03-01T02:20:00Z', to: 'lead' },
          { id: 'b4', kind: 'asked', time: '2026-03-01T02:25:00Z', text: 'question' },
        ],
        conversation: [
          { id: 'm1', time: '2026-03-01T02:20:00Z', from: 'api', to: 'lead' },
        ],
      },
      {
        id: 'dev',
        session: 's2',
        role: 'worker',
        specialist: 'designer',
        name: '设计师',
        version: 'v1',
        actions: [
          { id: 'c1', kind: 'command', time: '2026-03-01T03:00:00Z' },
          { id: 'c2', kind: 'done', time: '2026-03-01T03:10:00Z', text: 'new done' },
        ],
      },
    ],
    runtime: {
      first_start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start', session: 's1' },
      runs: [
        { session: 's1', start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start', session: 's1' } },
        { session: 's2', start: { started_at: '2026-03-01T02:00:00Z', kind: 'team-start', session: 's2' }, seconds: 30 },
      ],
      members: [
        {
          session: 's1',
          id: 'dev',
          role: 'worker',
          seconds: 30,
          usage: { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 10 },
          latest_model: { model: 'zai/glm-5.1', source: 'last-reported', session: 's1' },
        },
        {
          session: 's2',
          id: 'dev',
          role: 'worker',
          seconds: 60,
          usage: { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 20 },
          latest_model: {
            model: 'zai/glm-5.3',
            provider: 'zai',
            source: 'snapshot',
            session: 's2',
            instance: 'inst-2',
          },
        },
        {
          session: 's2',
          id: 'cli',
          role: 'worker',
          seconds: 1,
          usage: { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 5 },
        },
      ],
      usage: {
        generated: '2026-03-01T04:00:00Z',
        time_zone: 'UTC',
        rows: [
          { project: 'demo', issue: '42', requests: 2, reported: 2, true_zero: 0, missing: 0, input_tokens: 30, cost_unknown: 0 },
          { project: 'beta', issue: '42', requests: 9, reported: 9, true_zero: 0, missing: 0, input_tokens: 99, cost_unknown: 0 },
        ],
        details: [
          {
            project: 'demo',
            issue: '42',
            record_channel: 'team',
            record_key: 's2',
            agent: 'dev',
            fact: { occurred_at: '2026-03-01T03:00:00Z', model: 'zai/glm-5.3', input_tokens: 20 },
          },
          {
            project: 'beta',
            issue: '42',
            record_channel: 'team',
            record_key: 's2',
            agent: 'dev',
            fact: { occurred_at: '2026-03-01T03:00:00Z', model: 'other', input_tokens: 99 },
          },
        ],
        gaps: [{ scope: 'journal:x', reason: 'unreadable' }],
      },
      gaps: [{ scope: 'events:demo#42', reason: 'partial' }],
    },
    snapshot: {
      session: 's2',
      used_seconds: 900,
      limit_seconds: 3600,
      paused: false,
      watchdog_seconds: 300,
      rotate_bytes: 100000,
      members: [
        {
          id: 'dev',
          role: 'worker',
          state: 'running',
          activity: 'cv_exec',
          elapsed_seconds: 45,
          idle_seconds: 5,
          tool_active: true,
          context_bytes: 100,
          rotations: 0,
          model: 'zai/glm-5.3',
          provider: 'zai',
        },
        {
          id: 'api',
          role: 'worker',
          state: 'idle',
          elapsed_seconds: 0,
          idle_seconds: 60,
          tool_active: false,
          context_bytes: 50,
          rotations: 0,
        },
        {
          id: 'probe',
          role: 'reviewer',
          state: 'running',
          elapsed_seconds: 12,
          idle_seconds: 1,
          tool_active: false,
          context_bytes: 0,
          rotations: 0,
        },
      ],
    },
    progress: {
      stage: '执行中',
      pulse: '团队正在执行任务',
      needs_action: false,
      members: [{ id: 'dev', role: 'worker', state: 'idle', elapsed_seconds: 999 }],
    },
  })

  it('merges rounds/members strictly by (session, id), keeps current live facts from the snapshot and preserves verified data on local gaps', () => {
    const report = parsed(raw)
    const data = buildTeamDetailData({ project: 'demo', issue: '42', report })

    expect(data.project).toBe('demo')
    expect(data.issue).toBe('42')
    expect(data.activeSession).toBe('s2')
    expect(data.archiveIncomplete).toBe(true)
    expect(data.unattributed).toBe(2)
    expect(data.firstStart?.session).toBe('s1')
    expect(data.gaps).toEqual([{ scope: 'events:demo#42', reason: 'partial' }])
    expect(data.snapshot?.session).toBe('s2')
    expect(data.groups.map((g) => g.session)).toEqual(['s2', 's1'])
    expect(data.groups[0].current).toBe(true)
    expect(data.groups[1].current).toBe(false)
    expect(data.groups[0].run?.seconds).toBe(30)
    expect(data.groups[1].run?.seconds).toBeUndefined()

    const currentDev = data.groups[0].members.find((m) => m.id === 'dev')
    const oldDev = data.groups[1].members.find((m) => m.id === 'dev')
    expect(currentDev).toBeDefined()
    expect(oldDev).toBeDefined()
    expect(currentDev).not.toBe(oldDev)
    expect(currentDev).toMatchObject({
      session: 's2',
      id: 'dev',
      role: 'worker',
      specialist: 'designer',
      name: '设计师',
      version: 'v1',
      state: 'running',
      activity: 'cv_exec',
      toolActive: true,
      elapsedSeconds: 45,
      cumulativeSeconds: 60,
      latestModel: { model: 'zai/glm-5.3', provider: 'zai', source: 'snapshot', session: 's2', instance: 'inst-2' },
    })
    expect(currentDev?.usage?.input_tokens).toBe(20)
    expect(currentDev?.actions?.map((a) => a.id)).toEqual(['c2', 'c1'])
    expect(oldDev).toMatchObject({ session: 's1', cumulativeSeconds: 30 })
    expect(oldDev?.state).toBeUndefined()
    expect(oldDev?.activity).toBeUndefined()
    expect(oldDev?.toolActive).toBeUndefined()
    expect(oldDev?.elapsedSeconds).toBeUndefined()
    expect(oldDev?.latestModel).toMatchObject({ model: 'zai/glm-5.1', source: 'last-reported' })
    expect(oldDev?.actions?.map((a) => a.id)).toEqual(['a2', 'a1'])

    const api = data.groups[0].members.find((m) => m.id === 'api')
    expect(api).toMatchObject({ state: 'idle', elapsedSeconds: 0, toolActive: false })
    // Newest actions sorted descending, capped at three, never padded.
    expect(api?.actions?.map((a) => a.id)).toEqual(['b2', 'b4', 'b3'])
    expect(api?.conversation).toHaveLength(1)

    // A CLI launch-only member is still a real, separate member of its run.
    const cli = data.groups[0].members.find((m) => m.id === 'cli')
    expect(cli).toMatchObject({ session: 's2', id: 'cli', role: 'worker', cumulativeSeconds: 1 })
    expect(cli?.state).toBeUndefined()
    expect(cli?.actions).toBeUndefined()

    // A snapshot member absent from the archive is still visible in the
    // active run, with only the live facts the snapshot proves.
    const probe = data.groups[0].members.find((m) => m.id === 'probe')
    expect(probe).toMatchObject({ session: 's2', id: 'probe', role: 'reviewer', state: 'running', elapsedSeconds: 12 })

    // Issue usage fallback derives from in-scope rows only; foreign rows
    // and details are excluded with a local notice.
    expect(data.usage?.requests).toBe(2)
    expect(data.usage?.input_tokens).toBe(30)
    expect(data.usage?.gaps).toEqual([{ scope: 'journal:x', reason: 'unreadable' }])
    expect(data.usageDetails).toHaveLength(1)
    expect(data.usageDetails?.[0].agent).toBe('dev')
    expect(data.notices?.some((n) => n.section === 'usage' && n.message.includes('不属于当前项目/工单'))).toBe(true)
  })

  it('ignores a stale or unbound snapshot and does not fall back to progress derived from it', () => {
    const staleRaw = structuredClone(raw)
    staleRaw.snapshot.session = 's1'
    const stale = buildTeamDetailData({ project: 'demo', issue: '42', report: parsed(staleRaw) })
    expect(stale.snapshot).toBeUndefined()
    const currentDev = stale.groups[0].members.find((m) => m.id === 'dev')
    expect(currentDev?.state).toBeUndefined()
    expect(currentDev?.activity).toBeUndefined()
    expect(currentDev?.toolActive).toBeUndefined()
    expect(currentDev?.elapsedSeconds).toBeUndefined()
    // The stale snapshot's current-model claim is not displayed as current.
    expect(currentDev?.latestModel).toBeUndefined()
    expect(stale.notices?.some((n) => n.section === 'snapshot' && n.message.includes('其他运行'))).toBe(true)
    expect(stale.notices?.some((n) => n.section === 'snapshot' && n.message.includes('模型'))).toBe(true)

    const unboundRaw = structuredClone(raw)
    delete unboundRaw.active_session
    const unbound = buildTeamDetailData({ project: 'demo', issue: '42', report: parsed(unboundRaw) })
    expect(unbound.snapshot).toBeUndefined()
    const unboundCurrent = unbound.groups.find((g) => g.session === 's2')
    expect(unboundCurrent?.members.find((m) => m.id === 'dev')?.latestModel).toBeUndefined()
    expect(unbound.notices?.some((n) => n.section === 'snapshot' && n.message.includes('缺少当前运行标记'))).toBe(true)
  })

  it('degrades malformed snapshots to provable progress for the active session only', () => {
    const progressRaw = baseReport({
      active_session: 's2',
      members: [
        { id: 'dev', session: 's2', role: 'worker' },
        { id: 'dev', session: 's1', role: 'worker' },
      ],
      snapshot: 'bad-snapshot',
      progress: {
        stage: '执行中',
        pulse: '团队正在执行任务',
        needs_action: false,
        members: [
          { id: 'dev', role: 'worker', state: 'running', activity: 'cv_exec', elapsed_seconds: 12 },
          { id: 'ghost', role: 'worker', state: 'idle', elapsed_seconds: 3 },
        ],
      },
    })
    const data = buildTeamDetailData({ project: 'demo', issue: '42', report: parsed(progressRaw) })
    expect(data.snapshot).toBeUndefined()
    const currentGroup = data.groups.find((g) => g.session === 's2')
    const oldGroup = data.groups.find((g) => g.session === 's1')
    expect(currentGroup?.members[0]).toMatchObject({
      id: 'dev',
      state: 'running',
      activity: 'cv_exec',
      elapsedSeconds: 12,
    })
    expect(currentGroup?.members[0].toolActive).toBeUndefined()
    // Progress has no session marker and never leaks onto an earlier run,
    // nor invents a member that the archive never registered.
    expect(oldGroup?.members[0].state).toBeUndefined()
    expect(currentGroup?.members.map((m) => m.id)).toEqual(['dev'])
    expect(data.notices?.some((n) => n.section === 'snapshot' && n.message.includes('快照'))).toBe(true)
  })

  it('uses matching Item facts as fallback, prefers verified report facts, and ignores a foreign same-number Item', () => {
    const report = parsed(
      baseReport({
        runtime: {
          start_missing: 'unstarted',
          usage: {
            generated: 'g',
            time_zone: 'UTC',
            rows: [{ requests: 2, reported: 2, true_zero: 0, missing: 0, input_tokens: 20 }],
            details: [],
          },
        },
      }),
    )
    const localItem = item({
      first_start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start', session: 's1' },
      start_missing: 'unstarted',
      run_seconds: 0,
      run_started_at: '2026-03-01T05:00:00Z',
      usage: {
        requests: 7,
        reported: 7,
        true_zero: 0,
        missing: 0,
        input_tokens: 70,
        gaps: [{ scope: 'journal:y', reason: 'missing' }],
      },
    })
    const merged = buildTeamDetailData({ project: 'demo', issue: '42', item: localItem, report })
    // Verified Item start is not lost just because the runtime projection
    // could not prove one; first start and start_missing stay exclusive.
    expect(merged.firstStart?.started_at).toBe('2026-03-01T01:00:00Z')
    expect(merged.startMissing).toBeUndefined()
    expect(merged.runSeconds).toBe(0)
    expect(merged.runStartedAt).toBe('2026-03-01T05:00:00Z')
    expect(merged.usage?.requests).toBe(7)
    expect(merged.usage?.gaps).toEqual([{ scope: 'journal:y', reason: 'missing' }])

    const foreign = item({
      project: 'beta',
      issue: { id: '42', title: 'other', body: 'other' },
      first_start: { started_at: '2026-03-01T01:00:00Z', kind: 'team-start', session: 's1' },
      run_seconds: 999,
      usage: { requests: 99, reported: 99, true_zero: 0, missing: 0 },
    })
    const ignored = buildTeamDetailData({ project: 'demo', issue: '42', item: foreign, report })
    expect(ignored.firstStart).toBeUndefined()
    expect(ignored.startMissing).toBe('unstarted')
    expect(ignored.runSeconds).toBeUndefined()
    expect(ignored.usage?.requests).toBe(2)

    const malformed = buildTeamDetailData({
      project: 'demo',
      issue: '42',
      item: item({
        first_start: { started_at: 'bad', kind: 'team-start' },
        start_missing: 'bogus' as never,
        usage: { requests: 'bad' } as never,
      }),
      report: parsed(baseReport()),
    })
    expect(malformed.firstStart).toBeUndefined()
    expect(malformed.startMissing).toBeUndefined()
    expect(malformed.usage).toBeUndefined()
    expect(malformed.notices?.map((n) => n.section)).toEqual(
      expect.arrayContaining(['runtime', 'usage']),
    )
  })
})

describe('Runner source from /api/status', () => {
  it('matches exact project+issue and resolves the Runner name from the runners list', () => {
    const status = normalizeStatus({
      runners: [{ id: 'r1', name: 'Builder One', capacity: 2, active: 1, version: 'v1' }],
      teams: [
        { project: 'demo', issue: '42', runner_id: 'r1' },
        { project: 'beta', issue: '42', runner_id: 'r2', runner_name: 'Other' },
      ],
      projects: [],
      channels: {},
    })
    expect(status).not.toBeNull()
    expect(runnerFromStatus(status!, 'demo', '42')).toEqual({
      runner: { id: 'r1', name: 'Builder One' },
    })
    expect(runnerFromStatus(status!, 'gamma', '42')).toEqual({})
  })

  it('reports an incomplete or malformed Runner list locally without inventing an owner', () => {
    const status = normalizeStatus({
      runners: [],
      teams: [{ project: 'demo', issue: '42' }, { project: 'demo' }],
      projects: [],
      channels: {},
    })
    const derived = runnerFromStatus(status!, 'demo', '42')
    expect(derived.runner).toBeUndefined()
    expect(derived.notice).toMatchObject({
      section: 'runner',
      request: '/api/status',
    })
    expect(derived.notice?.message).toContain('不完整')
  })
})

describe('usage fact helpers', () => {
  it('sums issue rows without turning unknown token sums or cost amounts into zero', () => {
    const summary = summarizeUsageRows(
      [
        usageRow({ requests: 2, reported: 1, true_zero: 1, input_tokens: 0, output_tokens: undefined, cost_unknown: 1, costs: [{ currency: 'USD', basis: 'actual', requests: 1, amount: 0.5 }] }),
        usageRow({ requests: 1, reported: 0, true_zero: 0, missing: 1, input_tokens: undefined, output_tokens: 4, cost_unknown: 0, costs: [{ currency: 'USD', basis: 'actual', requests: 1, amount: 0.25 }] }),
      ],
      [{ scope: 'journal:z', reason: 'unreadable' }],
    )
    expect(summary).toMatchObject({
      requests: 3,
      reported: 1,
      true_zero: 1,
      missing: 1,
      input_tokens: 0,
      output_tokens: 4,
      cost_unknown: 1,
      costs: [{ currency: 'USD', basis: 'actual', requests: 2, amount: 0.75 }],
      gaps: [{ scope: 'journal:z', reason: 'unreadable' }],
    })
  })

  it('keeps a verified usage summary row when only its gap list is malformed', () => {
    const parsedSummary = parseUsageSummary({
      requests: 1,
      reported: 1,
      true_zero: 0,
      missing: 0,
      input_tokens: 5,
      gaps: 'broken',
    })
    expect(parsedSummary.invalid).toBe(false)
    expect(parsedSummary.gapsDropped).toBe(true)
    expect(parsedSummary.summary).toMatchObject({ requests: 1, input_tokens: 5 })
    expect(parsedSummary.summary?.gaps).toBeUndefined()
  })
})
