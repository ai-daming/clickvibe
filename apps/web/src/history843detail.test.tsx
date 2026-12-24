import { afterEach, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatHeader from './components/ChatHeader'
import ChatPane from './components/ChatPane'
import Canvas from './components/Canvas'
import { makeConv, makeItem } from './test/helpers'

// Issue #843: a history/terminal detail keeps 讨论 and the delivery
// evidence visible but offers no execution entry — the header action menu
// and the 批准交付 control are both gated on the evidence-backed outcome.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

const noopApproval = {
  actionBusy: false,
  approveIntent: { current: null },
  onActionBusyChange: () => {},
  onConflict: () => {},
  onApprovalError: () => {},
  onRefresh: () => {},
}

function terminalItem(patch = {}) {
  return makeItem({
    issue: { id: '851', title: '已交付历史 851', body: '' },
    status: '',
    pr: { id: 'p', branch: 'b', head: 'abc123def456', base: 'dev' },
    outcome: 'delivered',
    ...patch,
  })
}

it('hides every execution entry from the header menu on a terminal detail', async () => {
  const user = userEvent.setup()
  const onAction = vi.fn()
  render(<ChatHeader conv={makeConv({ issue_id: '851' })} item={terminalItem()} modelEnabled actionBusy={false} onAction={onAction} />)
  await user.click(screen.getByRole('button', { name: '更多操作' }))
  const menu = screen.getByRole('menu')
  expect(within(menu).queryByRole('menuitem', { name: '暂停' })).not.toBeInTheDocument()
  expect(within(menu).queryByRole('menuitem', { name: '恢复' })).not.toBeInTheDocument()
  expect(within(menu).queryByRole('menuitem', { name: '记录部分交付' })).not.toBeInTheDocument()
  expect(within(menu).queryByRole('menuitem', { name: '取消工单' })).not.toBeInTheDocument()
  expect(within(menu).getByText('当前无可用工单操作')).toBeInTheDocument()
  expect(onAction).not.toHaveBeenCalled()
})

it('hides the approval control on a legacy approval status with a terminal outcome, keeps it without one', () => {
  const item = terminalItem({ status: 'approval' })
  const view = render(
    <ChatPane
      conv={makeConv({ issue_id: item.issue.id, kind: 'development' })}
      item={item}
      modelEnabled
      issueMessages={[]}
      {...noopApproval}
      readIntakeSnapshot={vi.fn()}
    />,
  )
  // Evidence-backed terminal: the approval control must not appear.
  expect(screen.queryByTestId('decision-approve')).not.toBeInTheDocument()
  // The same record without an outcome (plain open record) keeps the control.
  const openItem = { ...item, outcome: undefined }
  view.rerender(
    <ChatPane
      conv={makeConv({ issue_id: item.issue.id, kind: 'development' })}
      item={openItem}
      modelEnabled
      issueMessages={[]}
      {...noopApproval}
      readIntakeSnapshot={vi.fn()}
    />,
  )
  expect(screen.getByTestId('decision-approve')).toBeInTheDocument()
})

it('renders the canvas delivery card from evidence and never offers 批准交付 on a terminal record', () => {
  const item = terminalItem({ status: 'approval' })
  render(
    <Canvas conv={makeConv({ issue_id: item.issue.id, kind: 'development' })} item={item} {...noopApproval} />,
  )
  const delivery = screen.getByTestId('canvas-delivery')
  expect(delivery).toHaveTextContent('已交付')
  expect(within(delivery).queryByRole('button', { name: '批准交付' })).not.toBeInTheDocument()
})
