import { renderToString } from 'react-dom/server'
import { describe, expect, it } from 'vitest'

import type { ApiFailure } from '@/lib/api-error'
import { ActorPanel } from './actor-panel'
import type { ActorForestNode, MailboxMessage, TaskActor, TaskRun } from './task-detail-model'

const ACTOR: TaskActor = {
  id: 'a-1',
  role: 'worker',
  label: 'worker · implement page',
  backend: 'claude',
  model: 'sonnet-4',
  state: 'idle',
  worktree_path: 'worktrees/t-abc',
  base_sha: 'abc1234def',
  target_files: ['src/features/task-detail/task-detail-page.tsx'],
  changed_files: ['src/features/task-detail/task-detail-page.tsx', 'src/lib/http.ts'],
  last_action: 'edit file',
  last_summary: 'Implemented the page skeleton.',
  created_at: '2026-02-10T08:00:00Z',
  updated_at: '2026-02-10T09:30:00Z',
  closed_at: '0001-01-01T00:00:00Z',
}

const MESSAGE: MailboxMessage = {
  id: 5,
  task_id: 't-abc',
  to_actor_id: 'a-1',
  from_actor_id: '',
  kind: 'base_branch_stale',
  interrupt: true,
  status: 'pending',
  created_at: '2026-02-10T09:00:00Z',
  delivered_at: '0001-01-01T00:00:00Z',
}

/** A legacy actor turn from the shared task.runs ID namespace. */
const TURN_NEWEST: TaskRun = {
  id: 15,
  task_id: 't-abc',
  actor_id: 'a-1',
  trigger_kind: 'turn',
  role: 'worker',
  status: 'done',
  backend: 'claude',
  model: 'sonnet-4',
  session_id: 's4',
  pid: 0,
  attempt: 1,
  target_files: [],
  changed_files: [],
  tokens_in: 40,
  tokens_out: 20,
  duration_ms: 61000,
  started_at: '2026-02-10T09:00:00Z',
  finished_at: '2026-02-10T09:01:01Z',
}

function render(props: Partial<Parameters<typeof ActorPanel>[0]> = {}): string {
  return renderToString(
    <ActorPanel
      actors={props.actors ?? [ACTOR]}
      mailbox={props.mailbox ?? [MESSAGE]}
      isLoading={props.isLoading ?? false}
      error={props.error ?? null}
      onRetry={props.onRetry ?? (() => {})}
      onSelectActor={props.onSelectActor}
      onSelectActorRun={props.onSelectActorRun}
      selectedRunId={props.selectedRunId}
      forest={props.forest}
    />,
  )
}

function node(actor: TaskActor, overrides: Partial<ActorForestNode> = {}): ActorForestNode {
  return { actor, turns: [], delegatedRuns: [], children: [], ...overrides }
}

/** renderToString splits adjacent text nodes with comments; strip for text assertions. */
const textOf = (html: string): string => html.replaceAll('<!-- -->', '')

describe('ActorPanel', () => {
  it('renders actor display fields only', () => {
    const html = render()
    expect(html).toContain('data-testid="panel-actors"')
    expect(html).toContain('data-testid="actor-item"')
    expect(html).toContain('worker · implement page')
    expect(html).toContain('claude · sonnet-4')
    expect(html).toContain('idle')
    expect(html).toContain('worktrees/t-abc')
    expect(html).toContain('Implemented the page skeleton.')
    expect(html).toContain('edit file')
    expect(html).toContain('2026-02-10 09:30 UTC')
    // The display projection never carries sessions, pids or raw payloads.
    expect(html).not.toContain('session')
    expect(html).not.toContain('payload')
    expect(html).not.toContain('pid')
  })

  it('renders mailbox metadata without any message payload', () => {
    const html = render()
    expect(html).toContain('data-testid="mailbox-item"')
    expect(html).toContain('base_branch_stale')
    expect(html).toContain('interrupt')
    expect(html).toContain('data-status="pending"')
    expect(html).toContain('a-1')
    // Zero delivered_at is not rendered as a date.
    expect(html).not.toContain('0001-01-01')
  })

  it('renders delivered messages with their delivery time', () => {
    const html = render({ mailbox: [{ ...MESSAGE, status: 'delivered', delivered_at: '2026-02-10T09:05:00Z' }] })
    expect(html).toContain('delivered')
    expect(html).toContain('2026-02-10 09:05 UTC')
  })

  it('shows empty states without actors or messages', () => {
    const html = render({ actors: [], mailbox: [] })
    expect(html).toContain('data-testid="actors-empty"')
    expect(html).toContain('data-testid="mailbox-empty"')
  })

  it('shows a loading state', () => {
    const html = render({ isLoading: true })
    expect(html).toContain('data-testid="actors-loading"')
    expect(html).not.toContain('data-testid="actor-list"')
  })

  it('surfaces read failures panel-locally with a manual retry button', () => {
    const error: ApiFailure = {
      kind: 'server',
      status: 500,
      code: 'internal_error',
      message: 'internal error with ***redacted***',
    }
    const html = render({ error, isLoading: false })
    expect(html).toContain('data-testid="actors-error"')
    expect(html).toContain('data-testid="actors-retry"')
    expect(html).toContain('HTTP 500 internal_error')
    // The failed panel hides its stale data but the page keeps working.
    expect(html).not.toContain('data-testid="actor-list"')
  })

  it('never auto-leaks failure causes that were not redacted upstream', () => {
    const error: ApiFailure = { kind: 'network', cause: 'request failed before a response was received' }
    const html = render({ error })
    expect(html).toContain('Lost contact with the daemon')
  })

  it('renders plain non-interactive cards when no selection handler is provided', () => {
    const html = render()
    const item = /<li[^>]*data-testid="actor-item"[^>]*>/.exec(html)?.[0] ?? ''
    expect(item).toContain('class="rounded-lg border bg-card p-3"')
    expect(html).not.toContain('aria-pressed')
    expect(html).not.toContain('data-turns')
  })

  it('renders the latest-actor button plus one distinct button per individual turn', () => {
    const turns = [
      { ...TURN_NEWEST, id: 15, status: 'done' },
      { ...TURN_NEWEST, id: 9, status: 'interrupted' },
    ]
    const html = renderToString(
      <ActorPanel
        actors={[ACTOR]}
        mailbox={[]}
        isLoading={false}
        error={null}
        onRetry={() => {}}
        onSelectActor={() => {}}
        onSelectActorRun={() => {}}
        selectedRunId={9}
        forest={[node(ACTOR, { turns })]}
      />,
    )
    // Latest button (newest run first) with phrasing-only content.
    const latest = /<button([^>]*)data-testid="actor-latest"([^>]*)>/.exec(html)
    expect(latest?.[0]).toContain('type="button"')
    expect(latest?.[2] ?? '').toContain('data-run-id="15"')
    expect(textOf(html)).toContain('2 turns')
    // The selected run (9) is pressed on its own turn button, not on latest.
    const latestAttrs = `${latest?.[1] ?? ''}${latest?.[2] ?? ''}`
    expect(latestAttrs).toContain('aria-pressed="false"')
    const turn9 = /<button([^>]*)data-run-id="9"([^>]*)>/.exec(html)
    expect(turn9).not.toBeNull()
    expect(`${turn9?.[1] ?? ''}${turn9?.[2] ?? ''}`).toContain('data-testid="actor-turn"')
    expect(`${turn9?.[1] ?? ''}${turn9?.[2] ?? ''}`).toContain('aria-pressed="true"')
    expect(html).toContain('data-run-id="15"')
    // Buttons are never nested and hold only phrasing elements (no div/p).
    expect(html).not.toMatch(/<(div|p)[^>]*>[^<]*<button|<button[^>]*>\s*<(div|p)[^>]*>/)
    const latestInner = /<button[^>]*data-testid="actor-latest"[^>]*>([\s\S]*?)<\/button>/.exec(html)?.[1] ?? ''
    expect(latestInner).not.toContain('<div')
    expect(latestInner).not.toContain('<p')
    expect(latestInner).not.toContain('<button')
  })

  it('keeps the disabled state for actors without recorded turns', () => {
    const html = renderToString(
      <ActorPanel
        actors={[ACTOR]}
        mailbox={[]}
        isLoading={false}
        error={null}
        onRetry={() => {}}
        onSelectActor={() => {}}
        forest={[node(ACTOR)]}
      />,
    )
    const latest = /<button([^>]*)data-testid="actor-latest"([^>]*)>/.exec(html)
    expect(`${latest?.[1] ?? ''}${latest?.[2] ?? ''}`).toContain('disabled=""')
    expect(`${latest?.[1] ?? ''}${latest?.[2] ?? ''}`).toContain('data-turns="0"')
    expect(html).not.toContain('data-testid="actor-turn"')
  })

  it('shows honest per-turn counts and per-actor totals', () => {
    const { finished_at: _omit, ...unfinishedTurn } = TURN_NEWEST
    const turns = [
      { ...TURN_NEWEST, changed_files: ['src/a.ts'] },
      { ...unfinishedTurn, id: 9, status: 'interrupted', duration_ms: 0, changed_files: [] },
    ]
    const html = renderToString(
      <ActorPanel
        actors={[ACTOR]}
        mailbox={[]}
        isLoading={false}
        error={null}
        onRetry={() => {}}
        onSelectActor={() => {}}
        onSelectActorRun={() => {}}
        selectedRunId={15}
        forest={[node(ACTOR, { turns })]}
      />,
    )
    // Finished turn: recorded duration; interrupted turn without a recorded
    // duration: an honest em dash instead of a fake zero.
    expect(textOf(html)).toContain('1m 01s · 40 in / 20 out · 1 file')
    expect(textOf(html)).toContain('— · 40 in / 20 out')
    // The missing turn duration keeps the actor total unknown.
    expect(textOf(html)).toContain('2 turns · — · 80 in / 40 out · 1 file changed')
  })

  it('marks running turns as active in per-turn counts and actor totals', () => {
    const { finished_at: _omit, ...unfinishedTurn } = TURN_NEWEST
    const turns = [{ ...unfinishedTurn, status: 'running', duration_ms: 0, changed_files: ['src/a.ts'] }]
    const html = renderToString(
      <ActorPanel
        actors={[ACTOR]}
        mailbox={[]}
        isLoading={false}
        error={null}
        onRetry={() => {}}
        onSelectActor={() => {}}
        onSelectActorRun={() => {}}
        selectedRunId={15}
        forest={[node(ACTOR, { turns })]}
      />,
    )
    expect(textOf(html)).toContain('1 turn · active · 40 in / 20 out (recorded so far) · 1 file changed')
  })
})

describe('ActorPanel actor forest', () => {
  const LEAD = { ...ACTOR, id: 'lead-1', role: 'lead', label: 'lead · orchestration' }
  const REVIEWER = { ...ACTOR, id: 'reviewer-1', role: 'reviewer', label: 'reviewer · gate' }

  it('nests the child actor li inside the resolved parent actor li', () => {
    const html = renderToString(
      <ActorPanel
        actors={[LEAD, ACTOR, REVIEWER]}
        mailbox={[]}
        isLoading={false}
        error={null}
        onRetry={() => {}}
        onSelectActor={() => {}}
        forest={[
          node(LEAD, {
            turns: [{ ...TURN_NEWEST, id: 3 }],
            children: [node(REVIEWER, { turns: [{ ...TURN_NEWEST, id: 20 }] })],
          }),
          node(ACTOR, { turns: [{ ...TURN_NEWEST, id: 15 }] }),
        ]}
      />,
    )
    const leadAt = html.indexOf('data-actor-id="lead-1"')
    const reviewerAt = html.indexOf('data-actor-id="reviewer-1"')
    const workerAt = html.indexOf('data-actor-id="a-1"')
    expect(leadAt).toBeGreaterThan(-1)
    // The reviewer li renders after (inside) the lead li and carries depth 1.
    expect(reviewerAt).toBeGreaterThan(leadAt)
    expect(html).toContain('data-testid="actor-children"')
    expect(html).toMatch(/data-actor-id="reviewer-1" data-depth="1"/)
    // The worker stays an independent root at depth 0.
    expect(workerAt).toBeGreaterThan(-1)
    expect(html).toMatch(/data-actor-id="a-1" data-depth="0"/)
    // Every actor renders exactly once.
    expect(html.match(/data-actor-id="reviewer-1"/g)).toHaveLength(1)
    // Buttons are never nested inside each other.
    const leadButton = /<button[^>]*data-testid="actor-latest"[^>]*>[\s\S]*?<\/button>/.exec(html)?.[0] ?? ''
    expect(leadButton.slice(leadButton.indexOf('>') + 1)).not.toContain('<button')
  })

  it('renders actorless delegated runs as selectable legacy run items with honest counts', () => {
    const delegated: TaskRun = {
      ...TURN_NEWEST,
      id: 20,
      actor_id: '',
      trigger_kind: 'task',
      role: 'reviewer',
      duration_ms: 305000,
      finished_at: '2026-02-10T09:25:05Z',
      tokens_in: 860,
      tokens_out: 160,
      changed_files: ['src/a.ts', 'src/b.ts'],
    }
    const html = renderToString(
      <ActorPanel
        actors={[LEAD]}
        mailbox={[]}
        isLoading={false}
        error={null}
        onRetry={() => {}}
        onSelectActor={() => {}}
        onSelectActorRun={() => {}}
        selectedRunId={20}
        forest={[node(LEAD, { turns: [{ ...TURN_NEWEST, id: 3 }], delegatedRuns: [delegated] })]}
      />,
    )
    expect(html).toContain('data-testid="actor-delegated"')
    expect(html).toMatch(/data-testid="actor-delegated" data-run-id="20"/)
    expect(html).toContain('aria-pressed="true"')
    expect(textOf(html)).toContain('Run #20')
    expect(textOf(html)).toContain('5m 05s · 860 in / 160 out')
  })
})
