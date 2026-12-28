import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ConversationList from './components/ConversationList'
import Workspace from './components/Workspace'
import { flushInitialLoad, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item } from './api/types'

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('ConversationList: work-start groups (#953)', () => {
  const items: Item[] = [
    // #1006/F1: a real reply todo carries a verified question body.
    makeItem({ issue: { id: '42', title: '登录页记住我', body: '' }, status: 'needs_input', question_id: 'q-42', result: { kind: 'needs_input', question: '继续使用记住我方案吗？', wait_id: 'q-42' } }),
    makeItem({ issue: { id: '7', title: '导出日历', body: '' }, status: 'approval' }),
  ]
  const itemOf = (c: ConvView) => items.find((i) => i.issue.id === c.issue_id)
  const itemFor = (project: string, issue: string) =>
    items.find((i) => i.project === project && i.issue.id === issue)
  const grouped = makeConv({
    id: 'multi',
    issue_id: '42',
    issues: [{ id: '42' }, { id: '7' }],
  })

  it('keeps single-issue conversations flat', () => {
    render(
      <ConversationList
        conversations={[makeConv({ id: 'one', issue_id: '42' })]}
        itemOf={itemOf}
        selectedId={null}
        onSelect={() => {}}
        modelEnabled={true}
        itemFor={itemFor}
      />,
    )
    expect(screen.queryByRole('button', { name: /开工分组/ })).not.toBeInTheDocument()
    expect(screen.getByRole('listitem')).toHaveTextContent('#42 登录页记住我')
  })

  it('expands multi-issue work-start groups with latest status and todos, and opens a group', async () => {
    const user = userEvent.setup()
    const onSelect = vi.fn()
    const onOpenGroup = vi.fn()
    render(
      <ConversationList
        conversations={[grouped]}
        itemOf={itemOf}
        selectedId={null}
        onSelect={onSelect}
        modelEnabled={true}
        itemFor={itemFor}
        onOpenGroup={onOpenGroup}
      />,
    )
    const toggle = screen.getByRole('button', { name: /展开 .* 的开工分组/ })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    // Collapsed: only the count hint, no group rows.
    expect(screen.queryByText(/待办：/)).not.toBeInTheDocument()
    await user.click(toggle)
    const groups = screen.getAllByRole('button', { name: /#7/ })
    expect(screen.getByLabelText('#42 登录页记住我 的开工分组')).toBeInTheDocument()
    expect(screen.getByText('待办：待答复')).toBeInTheDocument()
    expect(screen.getByText('待办：待审批')).toBeInTheDocument()
    await user.click(groups[0])
    expect(onOpenGroup).toHaveBeenCalledWith(grouped, '7')
    expect(onSelect).not.toHaveBeenCalled()
    // Collapse again.
    await user.click(screen.getByRole('button', { name: /收起 .* 的开工分组/ }))
    expect(screen.queryByLabelText('#42 登录页记住我 的开工分组')).not.toBeInTheDocument()
    expect(screen.queryByText(/待办：/)).not.toBeInTheDocument()
  })

  it('a group without a desk fact says so instead of guessing a status', async () => {
    const user = userEvent.setup()
    render(
      <ConversationList
        conversations={[grouped]}
        itemOf={() => undefined}
        selectedId={null}
        onSelect={() => {}}
        modelEnabled={true}
        // No facts at all: associations from #952 still form the groups,
        // but only the conversation's own issue_id keeps a list label.
        itemFor={() => undefined}
      />,
    )
    await user.click(screen.getByRole('button', { name: /展开 .* 的开工分组/ }))
    expect(screen.getAllByText('已绑定工单').length).toBeGreaterThan(0)
    expect(screen.getAllByText('状态未知').length).toBe(1)
    expect(screen.queryByText(/待办：/)).not.toBeInTheDocument()
  })

  it('groups never take facts from another project', async () => {
    const user = userEvent.setup()
    const betaConv = makeConv({
      id: 'beta-1',
      project: 'beta',
      issue_id: '42',
      issues: [{ id: '42' }, { id: '7' }],
    })
    render(
      <ConversationList
        conversations={[betaConv]}
        itemOf={() => undefined}
        selectedId={null}
        onSelect={() => {}}
        modelEnabled={true}
        // The same issue numbers exist in project demo only; the beta
        // conversation must not read them.
        itemFor={(project, issue) =>
          project === 'demo' ? items.find((i) => i.issue.id === issue) : undefined
        }
      />,
    )
    await user.click(screen.getByRole('button', { name: /展开 .* 的开工分组/ }))
    expect(screen.queryByText('登录页记住我')).not.toBeInTheDocument()
    expect(screen.queryByText('导出日历')).not.toBeInTheDocument()
    expect(screen.queryByText(/待办：/)).not.toBeInTheDocument()
    expect(screen.getAllByText('已绑定工单').length).toBeGreaterThan(0)
    expect(screen.getAllByText('状态未知').length).toBe(1)
  })

  it('finds an archived conversation by issue title in history', async () => {
    const user = userEvent.setup()
    const convs = [
      makeConv({ id: 'live', messages: [{ at: '', role: 'user', text: '别的需求。' }] }),
      makeConv({ id: 'old', issue_id: '42', archived_at: '2025-06-01T00:00:00Z' }),
    ]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: convs })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: items })
      if (path.startsWith('/api/issues/discussion?')) return jsonResponse({ item: items[0], messages: [] })
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path.includes('/api/conversations/old')) return jsonResponse(convs[1])
      throw new Error('unexpected: ' + path)
    }))
    render(<Workspace />)
    await flushInitialLoad()
    expect(screen.getAllByRole('listitem').length).toBeGreaterThan(0)
    await user.click(screen.getByRole('button', { name: '全部会话' }))
    await screen.findByRole('searchbox')
    await user.type(screen.getByRole('searchbox'), '登录页')
    const results = document.querySelector('.cv-conversation-results')
    expect(results).not.toBeNull()
    expect(within(results as HTMLElement).getByRole('button', { name: /#42 登录页记住我/ })).toBeInTheDocument()
    expect(within(results as HTMLElement).queryByRole('button', { name: /别的需求/ })).not.toBeInTheDocument()
    // Reopening the archived conversation restores it instead of ending the dialogue.
    await user.click(within(results as HTMLElement).getByRole('button', { name: /#42 登录页记住我/ }))
    await screen.findByLabelText('需求讨论输入框')
    expect(screen.getByLabelText('对话')).toBeInTheDocument()
  })

  it('a stale response of a previous project never feeds the new project list', async () => {
    const user = userEvent.setup()
    const betaConv = makeConv({ id: 'beta-1', project: 'beta', messages: [{ at: '', role: 'user', text: 'beta 需求。' }] })
    let calls = 0
    const pendingRelease: { current: (() => void) | null } = { current: null }
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse({ projects: ['demo', 'beta'], model_enabled: true })
      if (path === '/api/conversations') {
        // First read (demo) hangs; the read after the switch answers with
        // both projects' rows so the client-side project filter is proven.
        calls += 1
        if (calls === 1) {
          return new Promise<Response>((resolve) => {
            pendingRelease.current = () => resolve(jsonResponse({ conversations: [makeConv({ id: 'demo-1', messages: [{ at: '', role: 'user', text: 'demo 需求。' }] })] }))
          })
        }
        return jsonResponse({ conversations: [betaConv, makeConv({ id: 'demo-1', messages: [{ at: '', role: 'user', text: 'demo 需求。' }] })] })
      }
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: items })
      if (path.startsWith('/api/items?project=beta')) return jsonResponse({ items: [] })
      throw new Error('unexpected: ' + path)
    }))
    render(<Workspace />)
    await screen.findByRole('button', { name: '新建需求' })
    // Switch while demo's slow fetch is still in flight; beta must show
    // only its own conversation, then the late demo answer must not leak.
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await screen.findByText('beta 需求。')
    expect(screen.queryByText('demo 需求。')).not.toBeInTheDocument()
    pendingRelease.current?.()
    await screen.findByText('beta 需求。')
    expect(screen.queryByText('demo 需求。')).not.toBeInTheDocument()
  })
})
