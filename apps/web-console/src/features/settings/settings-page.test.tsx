import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { describe, expect, it } from 'vitest'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { useSessionStore } from '@/session/store'
import { type CapacityState, capacityEditorOptions } from './capacity-state'
import { loadRepoDraft } from './repo-draft'
import { repoEditorOptions } from './repo-editor-state'
import { SettingsPage } from './settings-page'

const node: NodeInfo = {
  node_id: 'qa-node',
  version: '1.2.3',
  healthy: true,
  slots: { used: 1, capacity: 3 },
  draining: false,
  drain_mode: '',
  active_runners: 1,
  unattached_runners: 0,
  repos: ['ai-daming/clickvibe'],
  backends: { codex: true },
}

const WRITE_NOTICE = {
  error: true,
  text: 'Save node capacity failed (HTTP 500). fixture capacity storage failure The save outcome is uncertain.',
}

// renderToStaticMarkup resolves zustand reads through the server snapshot,
// i.e. the store's initial session id; the static markup therefore renders
// the session-scoped entries seeded under that id.
const staticSessionId = useSessionStore.getInitialState().sessionId

function renderWith(
  state: CapacityState | undefined,
  info: NodeInfo = node,
  repoConfig?: Parameters<typeof loadRepoDraft>[0],
): string {
  const cache = new QueryClient()
  cache.setQueryData(NODE_INFO_KEY, info)
  if (state) cache.setQueryData<CapacityState>(capacityEditorOptions(staticSessionId).queryKey, state)
  if (repoConfig) {
    cache.setQueryData(repoEditorOptions(staticSessionId, info.repos[0]!).queryKey, {
      draft: loadRepoDraft(repoConfig),
    })
  }
  return renderToStaticMarkup(
    <QueryClientProvider client={cache}>
      <MemoryRouter initialEntries={['/settings']}>
        <SettingsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

function tag(html: string, testid: string): string {
  const match = new RegExp(`<[^>]*data-testid="${testid}"[^>]*>`).exec(html)
  return match?.[0] ?? ''
}

describe('SettingsPage capacity form state', () => {
  it('blocks save and input while an outcome awaits readback and offers the effective-capacity check', () => {
    const html = renderWith({ draft: '7', needsCheck: true, requested: 7, notice: WRITE_NOTICE })
    expect(tag(html, 'node-capacity-input')).toContain('disabled=""')
    expect(html).toContain('value="7"')
    expect(tag(html, 'node-capacity-save')).toContain('disabled=""')
    expect(html).toContain('Save capacity')
    const check = tag(html, 'node-capacity-check')
    expect(html).toContain('Check effective capacity')
    expect(check).not.toContain('disabled=""')
    expect(tag(html, 'node-capacity-result')).toMatch(/role="alert"/)
    expect(html).toContain('fixture capacity storage failure')
    expect(html).not.toContain('data-testid="node-capacity-readback"')
  })

  it('keeps the block for a draining readback with separate feedback and the retained write diagnostic', () => {
    const html = renderWith({
      draft: '7',
      needsCheck: true,
      requested: 7,
      notice: WRITE_NOTICE,
      readback: {
        error: true,
        text: 'The node is draining, so the effective capacity is 0 and the configured limit is hidden. Check again after undraining.',
      },
    })
    expect(tag(html, 'node-capacity-save')).toContain('disabled=""')
    expect(html).toContain('Check effective capacity')
    expect(tag(html, 'node-capacity-result')).toMatch(/role="alert"/)
    expect(html).toContain('fixture capacity storage failure')
    expect(tag(html, 'node-capacity-readback')).toMatch(/role="alert"/)
    expect(html).toContain('the configured limit is hidden')
  })

  it('releases the block after a mismatch readback with retained draft and both diagnostics', () => {
    const html = renderWith({
      draft: '7',
      notice: WRITE_NOTICE,
      readback: {
        error: true,
        text: 'The observed effective capacity is 3. You submitted 7. Review the draft before saving again.',
      },
    })
    expect(tag(html, 'node-capacity-input')).not.toContain('disabled=""')
    expect(tag(html, 'node-capacity-save')).not.toContain('disabled=""')
    expect(html).toContain('Save capacity')
    expect(html).not.toContain('data-testid="node-capacity-check"')
    expect(tag(html, 'node-capacity-result')).toMatch(/role="alert"/)
    expect(html).toContain('fixture capacity storage failure')
    expect(tag(html, 'node-capacity-readback')).toMatch(/role="alert"/)
    expect(html).toContain('The observed effective capacity is 3')
  })

  it('labels the pending save and disables the form while the PUT is in flight', () => {
    const html = renderWith({ draft: '7', saving: true })
    expect(html).toContain('value="7"')
    expect(tag(html, 'node-capacity-input')).toContain('disabled=""')
    expect(tag(html, 'node-capacity-save')).toContain('disabled=""')
    expect(html).toContain('Saving capacity…')
    expect(html).not.toContain('data-testid="node-capacity-check"')
    expect(html).not.toContain('data-testid="node-capacity-result"')
    expect(html).not.toContain('data-testid="node-capacity-readback"')
  })

  it('does not offer readback for a settled clean success or a definite failure, and keeps Node capacity saved', () => {
    for (const state of [
      { notice: { error: false, text: 'Node capacity saved.' } },
      { draft: '7', notice: { error: true, text: 'Save node capacity failed (HTTP 400). Rejected limit.' } },
    ]) {
      const html = renderWith(state)
      expect(html).not.toContain('data-testid="node-capacity-check"')
      expect(tag(html, 'node-capacity-save')).not.toContain('disabled=""')
      expect(html).toContain('Save capacity')
      expect(tag(html, 'node-capacity-input')).not.toContain('disabled=""')
      expect(tag(html, 'node-capacity-result')).toContain('data-testid="node-capacity-result"')
      expect(html).not.toContain('data-testid="node-capacity-readback"')
    }
  })

  it('falls back to the observed limit when no draft exists', () => {
    const html = renderWith(undefined)
    expect(html).toContain('value="3"')
    const draining = renderWith(undefined, {
      ...node,
      draining: true,
      drain_mode: 'stage',
      slots: { used: 1, capacity: 0 },
    })
    expect(draining).toContain('data-testid="capacity-drain-hint"')
    expect(draining).toContain('Effective capacity is 0 while draining.')
  })
})

describe('Settings branch configuration', () => {
  it('renders the default and rules as literal read-only text outside the override editor', () => {
    const html = renderWith(undefined, node, {
      etag: '"loaded"',
      config: { base_branch: 'integration', protected_branches: ['release/**', 'release/<stable>'], enabled: true },
    })
    const branchConfig = /<dl[^>]*aria-label="Effective branch configuration"[^>]*>(.*?)<\/dl>/s.exec(html)?.[1]
    expect(branchConfig).toContain('Default branch')
    expect(branchConfig).toContain('integration')
    expect(branchConfig).toContain('Protected branch rules')
    expect(branchConfig).toContain('release/**')
    expect(branchConfig).toContain('release/&lt;stable&gt;')
    expect(branchConfig).not.toMatch(/<input|<textarea/)
    const editor = /<textarea[^>]*>(.*?)<\/textarea>/s.exec(html)?.[1]
    expect(editor).toContain('&quot;enabled&quot;: true')
    expect(editor).not.toMatch(/protected_branches|base_branch|integration/)
  })

  it('keeps the editor available for a legacy config without branch metadata', () => {
    const html = renderWith(undefined, node, { etag: '"legacy"', config: { required_label: 'qa' } })
    expect(html).toContain('No rules reported')
    expect(tag(html, 'repo-config-editor')).not.toContain('readonly=""')
    expect(html).toContain('&quot;required_label&quot;: &quot;qa&quot;')
  })
})
