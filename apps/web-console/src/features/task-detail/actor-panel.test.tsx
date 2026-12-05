import { renderToString } from 'react-dom/server'
import { describe, expect, it } from 'vitest'

import type { ApiFailure } from '@/lib/api-error'
import { ActorPanel } from './actor-panel'
import type { MailboxMessage, TaskActor } from './task-detail-model'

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

function render(props: Partial<Parameters<typeof ActorPanel>[0]> = {}): string {
  return renderToString(
    <ActorPanel
      actors={props.actors ?? [ACTOR]}
      mailbox={props.mailbox ?? [MESSAGE]}
      isLoading={props.isLoading ?? false}
      error={props.error ?? null}
      onRetry={props.onRetry ?? (() => {})}
    />,
  )
}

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
})
