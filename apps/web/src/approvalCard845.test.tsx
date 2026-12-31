import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import Workspace from './components/Workspace'
import type { ApprovalContext, Item } from './api/types'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

// V4 scenario 13 (#845): the delivery approval lives in the execution
// timeline as one card with one approve entry. First screen answers "why
// do I need to approve"; expanding reveals the layered evidence for the
// exact candidate on screen. Ordinary comments never approve, a candidate
// change prompts a re-read, and queue / merge receipts stay distinct.

const baseline = 'f00dbabe1234567890abcdef1234567890abcdef'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function renderChat(
  conv = makeConv({ issue_id: '42' }),
  item?: Item,
  options: { targetBranch?: string } = {},
) {
  const callbacks = {
    onRefresh: vi.fn(), onActionBusyChange: vi.fn(), onConflict: vi.fn(), onApprovalError: vi.fn(), onLocate: vi.fn(),
    readIntakeSnapshot: vi.fn(async () => undefined),
  }
  const approveIntent = { current: null }
  const pane = (nextConv: typeof conv, nextItem = item, branch = options.targetBranch) => (
    <ChatPane
      conv={nextConv}
      item={nextItem}
      standalone
      modelEnabled
      actionBusy={false}
      approveIntent={approveIntent}
      targetBranch={branch}
      {...callbacks}
    />
  )
  const view = render(pane(conv))
  return {
    ...callbacks,
    approveIntent,
    update: (n: typeof conv, i: Item | undefined = item, branch = options.targetBranch) =>
      view.rerender(pane(n, i, branch)),
  }
}

function approvalItem(
  approval?: ApprovalContext,
  url?: string,
  candidate: { head?: string; base?: string } = {},
): Item {
  return makeItem({
    status: 'approval',
    pr: {
      id: 'p1',
      branch: 'candidate',
      head: candidate.head ?? 'abcd1234ef56',
      base: candidate.base ?? baseline,
      ...(url ? { url } : {}),
    },
    ...(approval ? { approval } : {}),
  })
}

const fullApproval: ApprovalContext = {
  reason: '候选命中受保护路径 .github/workflows/ci.yml',
  source: '首次交付',
  head: 'abcd1234ef56',
  base: baseline,
  stats: { files: 3, additions: 20, deletions: 4 },
  files: [
    { path: 'apps/web/src/components/ChatPane.tsx', additions: 12, deletions: 3 },
    { path: 'assets/logo.bin', additions: 0, deletions: 0, binary: true },
    { path: 'README.md', additions: 8, deletions: 1 },
  ],
  delivery_summary: '新增执行动态审批卡',
  review_summary: '独立审查通过',
  ci_status: 'passed',
}

describe('V4 scenario 13: delivery approval card in the execution timeline', () => {
  it('shows project, issue, target branch, candidate, reason and the approve entry on the first screen', () => {
    vi.stubGlobal('fetch', vi.fn())
    renderChat(makeConv({ issue_id: '42' }), approvalItem(fullApproval, 'https://github.com/ai-daming/clickvibe/pull/9'), {
      targetBranch: 'release/v4-approval',
    })
    const card = screen.getByTestId('delivery-approval-card')
    expect(card).toHaveTextContent('项目 demo')
    expect(card).toHaveTextContent('Issue #42')
    // Full target branch comes from the project status, never PR.base (SHA).
    expect(screen.getByTestId('delivery-target-branch')).toHaveTextContent('目标分支 release/v4-approval')
    expect(screen.getByTestId('delivery-target-branch')).not.toHaveTextContent(baseline.slice(0, 12))
    expect(card).toHaveTextContent('abcd1234ef56')
    expect(card).toHaveTextContent('待人工批准原因：候选命中受保护路径 .github/workflows/ci.yml')
    expect(card).toHaveTextContent('批准仅对当前候选 abcd1234ef 生效；工单留言不会批准交付。')
    // First screen keeps the evidence folded; the approve entry is unique.
    const details = card.querySelector('details')
    expect(details?.open).toBe(false)
    expect(screen.getAllByRole('button', { name: '批准交付' })).toHaveLength(1)
    // Responsive: the header and action row wrap on narrow screens.
    expect(card.querySelector('.flex-wrap')).not.toBeNull()
  })

  it('shows an explicit placeholder when the project target branch is unavailable', () => {
    vi.stubGlobal('fetch', vi.fn())
    renderChat(makeConv({ issue_id: '42' }), approvalItem(fullApproval))
    expect(screen.getByTestId('delivery-target-branch')).toHaveTextContent('目标分支 暂不可用')
  })

  it('reads the target branch from the selected project status rather than the PR baseline SHA', async () => {
    const item = approvalItem(fullApproval)
    const conv = makeConv({ id: 'issue:demo#42', project: 'demo', issue_id: '42' })
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/status') return jsonResponse({ projects: [{ name: 'demo', base: 'release/v4-approval' }] })
      if (path === '/api/conversations') return jsonResponse({ conversations: [] })
      if (path === '/api/items') return jsonResponse({ items: [item] })
      if (path.startsWith('/api/issues/discussion')) return jsonResponse({ ...conv, messages: [], item })
      if (path.startsWith('/api/logs/collaboration')) return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      throw new Error('unexpected fetch: ' + path)
    }))
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const branch = await screen.findByTestId('delivery-target-branch')
    await vi.waitFor(() => expect(branch).toHaveTextContent('目标分支 release/v4-approval'))
    expect(branch).not.toHaveTextContent(baseline.slice(0, 12))
  })

  it('expands to per-file changes for the bound candidate, protected paths, review/CI facts, PR and review entries', async () => {
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [{ at: '2025-01-01T00:00:00Z', reviewer: 'reviewer', conclusion: '通过' }], ready: true } })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), approvalItem(fullApproval, 'https://github.com/ai-daming/clickvibe/pull/9'), { targetBranch: 'main' })
    const card = screen.getByTestId('delivery-approval-card')
    await user.click(within(card).getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))

    const panel = screen.getByTestId('approval-evidence')
    // The evidence is bound to the exact candidate and baseline SHA on screen.
    expect(panel).toHaveTextContent('依据对应候选：abcd1234ef56（基线 SHA f00dbabe1234）')
    expect(panel).toHaveTextContent('改动统计：3 个文件，+20 / −4')
    const files = within(panel).getByRole('list', { name: '当前候选逐文件变更' })
    expect(Array.from(files.querySelectorAll('li')).map((li) => li.textContent)).toEqual([
      'apps/web/src/components/ChatPane.tsx +12 / −3',
      'assets/logo.bin（二进制文件，不计行数）',
      'README.md +8 / −1',
    ])
    expect(panel).toHaveTextContent('受保护路径')
    expect(panel).toHaveTextContent('Reviewer 审查结论：独立审查通过')
    expect(panel).toHaveTextContent('托管 CI：通过')
    expect(within(panel).getByRole('link', { name: '查看候选 PR' })).toHaveAttribute(
      'href',
      'https://github.com/ai-daming/clickvibe/pull/9',
    )
    // The review record entry switches to the collaboration tab.
    await user.click(within(panel).getByRole('button', { name: '查看审查记录' }))
    expect(screen.getByRole('tabpanel', { name: '协作记录' })).toBeVisible()
    expect(screen.getByRole('tab', { name: '协作记录', selected: true })).toBeVisible()
  })

  it('when the approval read failed entirely, keeps usable entries and invents no stats, files or links', () => {
    vi.stubGlobal('fetch', vi.fn())
    // Legacy / degraded record: no approval facts at all and no PR url.
    renderChat(makeConv({ issue_id: '42' }), approvalItem(undefined))
    const card = screen.getByTestId('delivery-approval-card')
    expect(card).toHaveTextContent('待人工批准原因：项目要求人工批准（审批依据暂不可用）')
    const user = userEvent.setup()
    return user.click(within(card).getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）')).then(() => {
      const panel = screen.getByTestId('approval-evidence')
      expect(panel).toHaveTextContent('改动统计：暂不可用')
      expect(panel).toHaveTextContent('逐文件变更：暂不可用')
      expect(panel).toHaveTextContent('交付摘要：暂不可用')
      expect(panel).toHaveTextContent('Reviewer 审查结论：暂不可用')
      expect(panel).toHaveTextContent('托管 CI：暂不可用')
      expect(panel).toHaveTextContent('PR 链接：暂不可用')
      expect(within(panel).queryAllByRole('link')).toHaveLength(0)
      // The reason placeholder must not invent a cause either.
      expect(panel).toHaveTextContent('审批原因：审批依据暂不可用')
    })
  })

  it('when per-file detail is unavailable, says why and keeps the stats and the PR link', async () => {
    vi.stubGlobal('fetch', vi.fn())
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), approvalItem({
      ...fullApproval,
      files: undefined,
      detail_unavailable: '上游 diff 服务超时',
    }, 'https://github.com/ai-daming/clickvibe/pull/9'))
    await user.click(screen.getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))
    const panel = screen.getByTestId('approval-evidence')
    expect(panel).toHaveTextContent('逐文件变更：暂不可用（上游 diff 服务超时）')
    expect(panel).toHaveTextContent('改动统计：3 个文件，+20 / −4')
    expect(within(panel).getByRole('link', { name: '查看候选 PR' })).toBeInTheDocument()
  })

  it('explains that a legacy record has no per-file detail instead of treating it as empty or generic failure', async () => {
    vi.stubGlobal('fetch', vi.fn())
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), approvalItem(
      { ...fullApproval, files: undefined, detail_unavailable: undefined },
      'https://github.com/ai-daming/clickvibe/pull/9',
    ))
    await user.click(screen.getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))
    const panel = screen.getByTestId('approval-evidence')
    expect(within(panel).getByTestId('files-unavailable')).toHaveTextContent('逐文件变更：该记录未提供文件明细')
    expect(panel).toHaveTextContent('改动统计：3 个文件，+20 / −4')
    expect(within(panel).getByRole('link', { name: '查看候选 PR' })).toBeInTheDocument()
    expect(within(panel).queryByRole('list', { name: '当前候选逐文件变更' })).not.toBeInTheDocument()
  })

  it('distinguishes measured zero changes from missing detail', () => {
    vi.stubGlobal('fetch', vi.fn())
    const item = approvalItem({ ...fullApproval, files: [], stats: { files: 0, additions: 0, deletions: 0 } })
    const { update } = renderChat(makeConv({ issue_id: '42' }), item)
    expect(screen.getByTestId('approval-evidence')).toHaveTextContent('改动统计：0 个文件，+0 / −0')
    expect(screen.getByRole('list', { name: '当前候选逐文件变更' })).toBeEmptyDOMElement()
    // Missing stats still read as unavailable, not as zero.
    update(makeConv({ issue_id: '42' }), approvalItem({ reason: '项目要求人工审批' }))
    const panel = screen.getByTestId('approval-evidence')
    expect(panel).toHaveTextContent('改动统计：暂不可用')
    expect(within(panel).getByTestId('files-unavailable')).toHaveTextContent('该记录未提供文件明细')
  })

  it('isolates old evidence and prompts a re-read when the candidate head changed', () => {
    vi.stubGlobal('fetch', vi.fn())
    const item = approvalItem({ ...fullApproval, head: 'old0000candidate' }, 'https://github.com/ai-daming/clickvibe/pull/9')
    renderChat(makeConv({ issue_id: '42' }), item)
    const card = screen.getByTestId('delivery-approval-card')
    const alert = screen.getByTestId('candidate-changed')
    expect(alert).toHaveTextContent('审批依据对应旧候选：候选 old0000candi')
    expect(alert).toHaveTextContent('旧依据不适用于当前候选')
    expect(alert).toHaveTextContent('请刷新后重新核对')
    // Old reason, stats and files are not presented as the current basis.
    expect(card).not.toHaveTextContent(fullApproval.reason!)
    expect(card).not.toHaveTextContent('apps/web/src/components/ChatPane.tsx')
    expect(screen.queryByTestId('approval-evidence')).not.toBeInTheDocument()
    expect(screen.getByTestId('stale-evidence')).toBeInTheDocument()
    expect(screen.getByTestId('stale-evidence')).toHaveTextContent('旧候选的审批依据已隔离')
    expect(screen.getByRole('link', { name: '查看当前候选 PR' })).toHaveAttribute(
      'href',
      'https://github.com/ai-daming/clickvibe/pull/9',
    )
    // The approve action still binds to the candidate the user sees.
    expect(screen.getAllByRole('button', { name: '批准交付' })).toHaveLength(1)
  })

  it('isolates old evidence and prompts a re-read when the baseline changed with the same head', () => {
    vi.stubGlobal('fetch', vi.fn())
    const item = approvalItem({
      ...fullApproval,
      base: 'oldbase0000000000000000000000000000000000',
    }, 'https://github.com/ai-daming/clickvibe/pull/9')
    renderChat(makeConv({ issue_id: '42' }), item)
    const card = screen.getByTestId('delivery-approval-card')
    const alert = screen.getByTestId('candidate-changed')
    expect(alert).toHaveTextContent('基线 oldbase00000')
    expect(alert).toHaveTextContent('旧依据不适用于当前候选')
    expect(card).not.toHaveTextContent(fullApproval.reason!)
    expect(card).not.toHaveTextContent('apps/web/src/components/ChatPane.tsx')
    expect(screen.queryByTestId('approval-evidence')).not.toBeInTheDocument()
    expect(screen.getByTestId('stale-evidence')).toBeInTheDocument()
  })

  it('approves the exact candidate once, then shows the queue receipt without an approve entry', async () => {
    const writes: Record<string, unknown>[] = []
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/actions') {
        writes.push(JSON.parse(String(init?.body)))
        status = 'queue'
        return jsonResponse({ ok: true })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    const base = approvalItem(fullApproval)
    const { update } = renderChat(makeConv({ issue_id: '42' }), base)
    await user.click(screen.getByRole('button', { name: '批准交付' }))
    await vi.waitFor(() => expect(writes).toHaveLength(1))
    const { request_id, ...payload } = writes[0]
    expect(request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    // expected_wait_id is always sent (#876): an explicit empty string
    // expects no current wait identity instead of no expectation.
    expect(payload).toEqual({ project: 'demo', issue: '42', expected_status: 'approval', expected_wait_id: '', head: 'abcd1234ef56', base: baseline, action: 'approve' })
    // The refreshed snapshot moves to the merge queue: 排队 distinct from
    // both 审批通过 and 合入, with no approve entry left.
    update(makeConv({ issue_id: '42' }), { ...base, status: 'queue' })
    expect(screen.getByTestId('delivery-status')).toHaveTextContent('等待合入')
    expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0)
    expect(screen.queryByTestId('approval-evidence')).not.toBeInTheDocument()
  })

  it('distinguishes the merged receipt and never re-offers approval on a delivered ticket', () => {
    vi.stubGlobal('fetch', vi.fn())
    const base = approvalItem(fullApproval)
    // A real merge receipt (evidence-backed outcome) reads 已交付; a bare
    // closed+merged record stays 已关闭 per #843 — no 已交付 guess.
    renderChat(makeConv({ issue_id: '42' }), { ...base, status: 'closed', outcome: 'delivered', pr: { ...base.pr, merged: true } })
    expect(screen.getByTestId('delivery-status')).toHaveTextContent('已交付')
    expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0)
  })

  it('never marks a legacy closed+merged record without delivery evidence as 已交付', () => {
    vi.stubGlobal('fetch', vi.fn())
    const base = approvalItem(fullApproval)
    renderChat(makeConv({ issue_id: '42' }), { ...base, status: 'closed', pr: { ...base.pr, merged: true } })
    expect(screen.getByTestId('delivery-status')).toHaveTextContent('已关闭')
    expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0)
  })

  it('wraps a long target branch on narrow screens instead of clipping it', () => {
    vi.stubGlobal('fetch', vi.fn())
    const longBranch = 'release/' + 'approval-candidate-'.repeat(12) + 'final'
    renderChat(makeConv({ issue_id: '42' }), approvalItem(fullApproval), { targetBranch: longBranch })
    const branch = screen.getByTestId('delivery-target-branch')
    expect(branch).toHaveTextContent(`目标分支 ${longBranch}`)
    expect(branch).toHaveClass('[overflow-wrap:anywhere]')
  })

  it('shows a measured zero-file candidate when Go omits files on an all-zero record', () => {
    vi.stubGlobal('fetch', vi.fn())
    // Go's encoding/json omits omitempty Files when the slice is empty: the
    // decoded payload has no files key at all, while stats are measured zeros
    // and there is no failure reason.
    const omitted: ApprovalContext = JSON.parse(JSON.stringify({
      ...fullApproval,
      files: undefined,
      detail_unavailable: undefined,
      stats: { files: 0, additions: 0, deletions: 0 },
    })) as ApprovalContext
    expect('files' in omitted).toBe(false)
    expect(omitted.detail_unavailable).toBeUndefined()
    renderChat(makeConv({ issue_id: '42' }), approvalItem(omitted, 'https://github.com/ai-daming/clickvibe/pull/9'))
    const panel = screen.getByTestId('approval-evidence')
    expect(panel).toHaveTextContent('改动统计：0 个文件，+0 / −0')
    expect(panel).toHaveTextContent('当前候选逐文件变更（0 个文件）')
    expect(within(panel).getByRole('list', { name: '当前候选逐文件变更' })).toBeEmptyDOMElement()
    expect(within(panel).queryByTestId('files-unavailable')).not.toBeInTheDocument()
    expect(within(panel).getByRole('link', { name: '查看候选 PR' })).toBeInTheDocument()
  })

  it('prompts a re-read and folds new evidence when polling moves approval A to matching candidate B', async () => {
    vi.stubGlobal('fetch', vi.fn())
    const user = userEvent.setup()
    const headA = 'aaaa11112222bbbb'
    const headB = 'bbbb33334444cccc'
    const approvalA: ApprovalContext = {
      ...fullApproval,
      head: headA,
      reason: '候选 A 命中受保护路径',
      files: [{ path: 'apps/web/src/a.tsx', additions: 1, deletions: 0 }],
    }
    const approvalB: ApprovalContext = {
      ...fullApproval,
      head: headB,
      reason: '候选 B 命中受保护路径',
      review_summary: '候选 B 独立审查通过',
      files: [{ path: 'apps/web/src/b.tsx', additions: 2, deletions: 0 }],
    }
    const itemA = approvalItem(approvalA, 'https://github.com/ai-daming/clickvibe/pull/9', { head: headA })
    const itemB = approvalItem(approvalB, 'https://github.com/ai-daming/clickvibe/pull/10', { head: headB })
    const { update } = renderChat(makeConv({ issue_id: '42' }), itemA, { targetBranch: 'main' })
    const card = screen.getByTestId('delivery-approval-card')
    await user.click(within(card).getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))
    expect(screen.getByTestId('approval-evidence')).toHaveTextContent('审批原因：候选 A 命中受保护路径')
    expect(card.querySelector('details')?.open).toBe(true)

    update(makeConv({ issue_id: '42' }), itemB)
    const alert = screen.getByTestId('candidate-changed')
    expect(alert).toHaveAttribute('role', 'status')
    expect(alert).toHaveTextContent('审批候选已更新')
    expect(alert).toHaveTextContent('旧候选 aaaa11112222')
    expect(alert).toHaveTextContent('当前候选 bbbb33334444')
    expect(alert).toHaveTextContent('请重新核对当前候选的审批依据后再批准')
    // B's evidence matches B, but the expanded view is folded for a re-read.
    expect(card.querySelector('details')?.open).toBe(false)
    expect(card).toHaveTextContent('批准仅对当前候选 bbbb333344 生效')

    await user.click(within(card).getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))
    const panel = screen.getByTestId('approval-evidence')
    expect(panel).toHaveTextContent('依据对应候选：bbbb33334444')
    expect(panel).toHaveTextContent('审批原因：候选 B 命中受保护路径')
    expect(panel).toHaveTextContent('apps/web/src/b.tsx +2 / −0')
    expect(panel).not.toHaveTextContent('候选 A 命中受保护路径')
    expect(panel).not.toHaveTextContent('apps/web/src/a.tsx')
    expect(within(panel).getByRole('link', { name: '查看候选 PR' })).toHaveAttribute(
      'href',
      'https://github.com/ai-daming/clickvibe/pull/10',
    )
  })

  it('prompts a re-read when polling changes only the baseline to one with matching evidence', async () => {
    vi.stubGlobal('fetch', vi.fn())
    const user = userEvent.setup()
    const head = 'cccc55556666dddd'
    const oldBase = '0ldba5e000000000000000000000000000000000'
    const newBase = 'a11ba5e00000000000000000000000000000000'
    const approvalA: ApprovalContext = { ...fullApproval, head, base: oldBase, reason: '旧基线依据' }
    const approvalB: ApprovalContext = {
      ...fullApproval, head, base: newBase, reason: '新基线依据', files: [{ path: 'docs/baseline.md', additions: 1, deletions: 1 }],
    }
    const itemA = approvalItem(approvalA, 'https://github.com/ai-daming/clickvibe/pull/9', { head, base: oldBase })
    const itemB = approvalItem(approvalB, 'https://github.com/ai-daming/clickvibe/pull/9', { head, base: newBase })
    const { update } = renderChat(makeConv({ issue_id: '42' }), itemA, { targetBranch: 'main' })
    const card = screen.getByTestId('delivery-approval-card')

    update(makeConv({ issue_id: '42' }), itemB)
    const alert = screen.getByTestId('candidate-changed')
    expect(alert).toHaveTextContent('审批候选已更新')
    expect(alert).toHaveTextContent('旧候选 cccc55556666 / 基线 0ldba5e00000')
    expect(alert).toHaveTextContent('当前候选 cccc55556666 / 基线 a11ba5e00000')
    expect(alert).toHaveTextContent('请重新核对当前候选的审批依据后再批准')
    expect(card.querySelector('details')?.open).toBe(false)
    await user.click(within(card).getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))
    const panel = screen.getByTestId('approval-evidence')
    expect(panel).toHaveTextContent('依据对应候选：cccc55556666（基线 SHA a11ba5e00000）')
    expect(panel).toHaveTextContent('审批原因：新基线依据')
    expect(panel).toHaveTextContent('docs/baseline.md +1 / −1')
    expect(panel).not.toHaveTextContent('旧基线依据')
  })

  it('does not treat the same issue number in another project as a candidate change', async () => {
    vi.stubGlobal('fetch', vi.fn())
    const user = userEvent.setup()
    const headA = 'aaaa11112222bbbb'
    const headB = 'bbbb33334444cccc'
    const itemA = approvalItem(
      { ...fullApproval, head: headA, reason: '项目 demo 的审批依据' },
      'https://github.com/ai-daming/clickvibe/pull/9',
      { head: headA },
    )
    const itemB = {
      ...approvalItem(
        { ...fullApproval, head: headB, reason: '另一个项目的审批依据' },
        'https://github.com/other/repo/pull/1',
        { head: headB },
      ),
      project: 'other',
      issue: { id: '42', title: '另一个项目的同号工单', body: '' },
    }
    const { update } = renderChat(
      makeConv({ id: 'issue:demo#42', project: 'demo', issue_id: '42' }),
      itemA,
      { targetBranch: 'main' },
    )
    update(
      makeConv({ id: 'issue:other#42', project: 'other', issue_id: '42' }),
      itemB,
      'release/other',
    )
    const card = screen.getByTestId('delivery-approval-card')
    expect(card).toHaveTextContent('项目 other · Issue #42')
    expect(screen.queryByTestId('candidate-changed')).not.toBeInTheDocument()
    expect(card.querySelector('details')?.open).toBe(false)
    await user.click(within(card).getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))
    const panel = screen.getByTestId('approval-evidence')
    expect(panel).toHaveTextContent('审批原因：另一个项目的审批依据')
    expect(panel).toHaveTextContent('依据对应候选：bbbb33334444')
    expect(panel).not.toHaveTextContent('项目 demo 的审批依据')
  })

  it('sending an ordinary comment never approves and leaves the card untouched', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'dev-1', reply: '' })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const base = approvalItem(fullApproval)
    const { update } = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), base)
    await user.type(screen.getByLabelText('需求讨论输入框'), '这个候选的测试结果如何？')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledWith('/api/conversations/talk', expect.anything()))
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(0)
    // The card and its approve entry are unchanged by the message.
    update(makeConv({ issue_id: '42', continued_discussion: true, messages: [{ at: '2025-01-01T01:00:00Z', role: 'user', text: '这个候选的测试结果如何？' }] }), base)
    expect(screen.getByTestId('delivery-status')).toHaveTextContent('待批准')
    expect(screen.getAllByRole('button', { name: '批准交付' })).toHaveLength(1)
  })
})

describe('V4 scenario 13: approval card visibility on long histories', () => {
  const history = Array.from({ length: 40 }, (_, i) => ({
    at: `2025-01-01T00:${String(i).padStart(2, '0')}:00Z`,
    role: i % 2 ? 'assistant' : 'user',
    text: `历史消息 ${i}`,
  }))

  it('keeps ordinary chat following the newest message', () => {
    vi.stubGlobal('fetch', vi.fn())
    vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(2000)
    vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(400)
    const base = approvalItem(fullApproval)
    const running = { ...base, status: 'running' }
    const conv = makeConv({ issue_id: '42', messages: history })
    const { update } = renderChat(conv, running)
    const flow = screen.getByTestId('chat-flow')
    expect(flow.scrollTop).toBe(2000)
    update(makeConv({ issue_id: '42', messages: [...history, { at: '2025-01-01T01:00:00Z', role: 'assistant', text: '新进展' }] }), running)
    expect(flow.scrollTop).toBe(2000)
  })

  it('brings the approval card into the first screen when entering approval and keeps it readable after expanding', async () => {
    vi.stubGlobal('fetch', vi.fn())
    vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(2000)
    vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(400)
    const base = approvalItem(fullApproval)
    const running = { ...base, status: 'running' }
    const conv = makeConv({ issue_id: '42', messages: history })
    const user = userEvent.setup()
    const { update } = renderChat(conv, running, { targetBranch: 'main' })
    const flow = screen.getByTestId('chat-flow')
    expect(flow.scrollTop).toBe(2000)

    // Entering pending approval jumps to the card at the top of the flow.
    update(conv, base)
    expect(flow.scrollTop).toBe(0)
    const card = screen.getByTestId('delivery-approval-card')
    expect(flow.firstElementChild).toBe(card)
    expect(card.querySelector('details')?.open).toBe(false)

    // Expanding keeps the card anchored and the evidence readable in flow.
    await user.click(within(card).getByText('展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）'))
    expect(card.querySelector('details')?.open).toBe(true)
    expect(flow.scrollTop).toBe(0)
    expect(screen.getByTestId('approval-evidence')).toHaveTextContent('当前候选逐文件变更')
    expect(card.closest('.overflow-hidden')).toBeNull()

    // A new message while reading the approval does not yank the view away.
    update(makeConv({ issue_id: '42', messages: [...history, { at: '2025-01-01T01:00:00Z', role: 'assistant', text: '新进展' }] }), base)
    expect(flow.scrollTop).toBe(0)
  })

  it('returns to the card when the candidate changes while approval is open', () => {
    vi.stubGlobal('fetch', vi.fn())
    vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(2000)
    vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(400)
    const base = approvalItem(fullApproval)
    const conv = makeConv({ issue_id: '42', messages: history })
    const { update } = renderChat(conv, base, { targetBranch: 'main' })
    const flow = screen.getByTestId('chat-flow')
    expect(flow.scrollTop).toBe(0)
    flow.scrollTop = 800
    update(conv, { ...base, pr: { ...base.pr, head: 'newcandidate1234' } })
    expect(flow.scrollTop).toBe(0)
  })
})
