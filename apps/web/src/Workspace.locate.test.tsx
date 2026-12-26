import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { useState } from 'react'
import Workspace from './components/Workspace'
import type { OpsLocateTarget } from './components/ops/contracts'
import { jsonResponse, makeItem } from './test/helpers'

vi.mock('./components/Canvas', () => ({
  default: ({ onLocate }: { onLocate?: (target: OpsLocateTarget) => void }) => (
    <div>
      <button type="button" onClick={() => onLocate?.({ view: 'logs', locate: { project: 'beta', issue: '42' } })}>
        locate foreign project
      </button>
      <button type="button" onClick={() => onLocate?.({ view: 'collab', project: 'beta', issue: '42' })}>
        locate collab
      </button>
    </div>
  ),
}))

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('Workspace locate handoff', () => {
  const item = makeItem({ issue: { id: '42', title: '跨项目工单', body: '' } })

  it.each([
    ['foreign project', { view: 'logs', locate: { project: 'beta', issue: '42' } }],
    ['collab', { view: 'collab', project: 'beta', issue: '42' }],
  ] as [string, OpsLocateTarget][])('closes narrow details when handing off a %s locate', async (_name, target) => {
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/projects') return jsonResponse({ projects: ['demo', 'beta'] })
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path === '/api/items?project=demo') return jsonResponse({ items: [item] })
        if (path.startsWith('/api/issues/discussion?')) {
          // A real bound session: the server-returned conversation id is the
          // verified association (#952), so the desk keeps the conversation
          // view instead of opening the source-less ticket detail.
          return jsonResponse({ id: 'c-bound-42', continued_discussion: true, item, messages: [] })
        }
        if (path.startsWith('/api/logs/collaboration?')) {
          return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
        }
        return jsonResponse({})
      }),
    )
    const onLocate = vi.fn()
    function Desk() {
      const [focus, setFocus] = useState<{ project: string; issue: string; nonce: number } | null>({
        project: 'demo',
        issue: '42',
        nonce: 1,
      })
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} onLocate={onLocate} />
    }
    render(<Desk />)
    await waitFor(
      () => expect(screen.getByRole('button', { name: '进展与详情面板' })).toBeInTheDocument(),
      { timeout: 3000 },
    )
    const toggle = screen.getByRole('button', { name: '进展与详情面板' })
    fireEvent.click(toggle)
    expect(screen.getByRole('dialog', { name: '进展与详情' })).toBeInTheDocument()
    const label = target.view === 'collab' ? 'locate collab' : 'locate foreign project'
    fireEvent.click(screen.getByRole('button', { name: label }))
    expect(onLocate).toHaveBeenCalledWith(target)
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })
})
