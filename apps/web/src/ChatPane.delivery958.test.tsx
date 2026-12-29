import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, within } from '@testing-library/react'
import ChatPane from './components/ChatPane'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { makeConv } from './test/helpers'

// Issue #958 Web acceptance: the requirement dialog renders each settled
// start group's Server-rendered delivery summary verbatim (one per group,
// keyed by facts version), never recomputes facts and never shows a summary
// when the server sent none (unsettled / other group still in flight).
afterEach(() => {
  vi.unstubAllGlobals()
  resetPendingWritesForTest()
})

function renderChat(conv = makeConv()) {
  const callbacks = {
    onRefresh: vi.fn(), readIntakeSnapshot: vi.fn(), onActionBusyChange: vi.fn(), onConflict: vi.fn(), onApprovalError: vi.fn(), onLocate: vi.fn(),
  }
  const approveIntent = { current: null }
  return render(
    <ChatPane
      conv={conv}
      modelEnabled
      actionBusy={false}
      approveIntent={approveIntent}
      detailRead={{ started: () => 0, last: null }}
      {...callbacks}
    />,
  )
}

describe('ChatPane: per-start delivery summary (#958)', () => {
  it('renders the server-rendered summary text verbatim, one card per settled start group, with clickable evidence links', () => {
    const text = '# 交付总结（修订 2）\n已做：\n- 分享（工单 42）：已完成（PR 已合并）\n\n依据：\n- 分享（工单 42） · [工单记录](https://example/42) · [PR](https://example/pr-42)\n部署：PR 已合并，线上部署状态未知（合并不代表已上线）。'
    renderChat(makeConv({
      delivery_summaries: [{ group_id: 'sg-share', version: 'sg-share/261229000000', text }],
    }))
    const wrap = screen.getByTestId('delivery-summaries')
    const cards = screen.getAllByTestId('delivery-summary')
    expect(cards).toHaveLength(1)
    expect(wrap).toHaveTextContent('交付总结（修订 2）')
    expect(cards[0]).toHaveAttribute('data-group-id', 'sg-share')
    expect(cards[0]).toHaveAttribute('data-version', 'sg-share/261229000000')
    // Verbatim text: the merged-never-deployed wording is not rewritten by the client.
    expect(cards[0]).toHaveTextContent('线上部署状态未知（合并不代表已上线）')
    // The evidence anchors are ordinary clickable links (same markdown
    // renderer as every message), not a dead <p> blob.
    const links = within(cards[0]).getAllByRole('link')
    expect(links.map((a) => a.getAttribute('href'))).toEqual(['https://example/42', 'https://example/pr-42'])
  })

  it('shows the interleaved starts as separate summaries and none for an unsettled start', () => {
    renderChat(makeConv({
      delivery_summaries: [
        { group_id: 'sg-share', version: 'sg-share/1', text: '分享总结' },
        { group_id: 'sg-login', version: 'sg-login/2', text: '登录总结' },
      ],
    }))
    const cards = screen.getAllByTestId('delivery-summary')
    expect(cards).toHaveLength(2)
    expect(cards[0]).toHaveTextContent('分享总结')
    expect(cards[1]).toHaveTextContent('登录总结')
    // No summary text means no card (an unsettled group never reads as finished).
    cleanup()
    renderChat(makeConv())
    expect(screen.queryByTestId('delivery-summaries')).not.toBeInTheDocument()
  })
})
