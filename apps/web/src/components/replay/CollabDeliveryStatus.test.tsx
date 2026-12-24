import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import CollabDelivery from './CollabDelivery'
import type { ReplayReport } from './contracts'

// Issue #846: the delivery status strip must render inside the issue-detail
// replay section for every state — including when the delivery record and
// the queue slot are both gone — so each fact keeps its own explicit hint
// and the section stays discoverable within the issue view.

const HEAD = 'a'.repeat(40)
const OLD = 'b'.repeat(40)
const BASE = 'd'.repeat(40)
const OTHER_BASE = 'e'.repeat(40)

function report(partial: Partial<ReplayReport>): ReplayReport {
  return {
    project: 'demo',
    issue: '42',
    members: [],
    review: { rounds: [], ready: false },
    notes: [],
    ...partial,
  }
}

describe('CollabDelivery status strip (#846)', () => {
  it('renders the four-fact strip for missing delivery and lane records', () => {
    render(<CollabDelivery report={report({})} />)
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('人工审批')
    expect(strip).toHaveTextContent('未记录人工批准凭据')
    expect(strip).toHaveTextContent('合并队列')
    expect(strip).toHaveTextContent('未记录在合并队列')
    expect(strip).toHaveTextContent('实际合入')
    expect(strip).toHaveTextContent('队列消失不判作已合入')
    expect(strip).toHaveTextContent('平台回执')
    expect(strip).toHaveTextContent('未记录待核实回执')
    expect(screen.getByTestId('collab-delivery-section')).toHaveTextContent('尚无交付记录')
  })

  it('keeps an approval hold waiting over an old candidate approval and still shows recorded facts', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            hold: 'approval',
            approval: { head: OLD, base: BASE },
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('等待人工批准')
    expect(strip).toHaveTextContent(OLD.slice(0, 12))
    expect(strip).toHaveTextContent(BASE.slice(0, 12))
    expect(strip).not.toHaveTextContent('已批准（')
    // The recorded delivery details below the strip stay viewable.
    expect(screen.getByTestId('collab-delivery')).toBeInTheDocument()
    expect(screen.getByTestId('collab-approval')).toHaveTextContent(OLD)
  })

  it('states the approved binding head and base even when the current head matches', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            approval: { head: HEAD, base: OTHER_BASE },
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent(HEAD.slice(0, 12))
    expect(strip).toHaveTextContent(OTHER_BASE.slice(0, 12))
    expect(strip).not.toHaveTextContent('当前候选')
    expect(screen.getByTestId('collab-approval')).toHaveTextContent(OTHER_BASE)
  })

  it('states a missing approval base explicitly without inferring current validity', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            approval: { head: HEAD },
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent(HEAD.slice(0, 12))
    expect(strip).toHaveTextContent('基线 未记录')
    expect(strip).not.toHaveTextContent('当前候选')
  })

  it('keeps a pre-merge needs_input failure neutral instead of claiming a platform write', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            hold: 'needs_input',
            pending: 'merge',
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('合入结果待核实')
    expect(strip).not.toHaveTextContent('尚未合入')
    expect(strip).toHaveTextContent('合入步骤待核实')
    expect(strip).toHaveTextContent('无法确认合入请求是否已发出')
    expect(strip).not.toHaveTextContent('平台写入')
    const detail = screen.getByTestId('collab-delivery')
    expect(detail).toHaveTextContent('等待答复')
    expect(detail).toHaveTextContent('尚有步骤待补：merge')
    expect(detail).toHaveTextContent('合入结果待核实')
    expect(detail).not.toHaveTextContent('尚未合入')
    expect(screen.getByTestId('collab-delivery-pr')).not.toHaveTextContent('尚未合入')
  })

  it('keeps a recorded merge ahead of a leftover merge pending marker', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            hold: 'needs_input',
            pending: 'merge',
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: true, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('已合入（平台记录）')
    expect(strip).toHaveTextContent('平台已合入；残留待办标记「merge」')
    expect(strip).not.toHaveTextContent('待核实')
    expect(strip).not.toHaveTextContent('无法确认合入请求是否已发出')
    const detail = screen.getByTestId('collab-delivery')
    expect(detail).toHaveTextContent('已合入')
    expect(detail).not.toHaveTextContent('合入结果待核实')
  })

  it('shows queue re-verification and an internal pending step without claiming a platform receipt is unknown', () => {
    render(
      <CollabDelivery
        report={report({
          lane: { stage: 'verify', head: HEAD },
          delivery: { pending: 'checks', pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false } },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('等待合并（队列重验中）')
    expect(strip).toHaveTextContent('待办步骤「checks」')
    expect(strip).toHaveTextContent('等待托管检查')
    expect(strip).not.toHaveTextContent('待核实')
  })

  it('keeps a platform-step pending marker as pending verification without claiming a write was issued', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            pending: 'publish',
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('待核实：步骤「publish」（无法确认请求是否已发出）')
    expect(strip).not.toHaveTextContent('平台写入')
  })

  it('does not show a surviving lane slot as still queued when the platform recorded the merge', () => {
    render(
      <CollabDelivery
        report={report({
          lane: { stage: 'verify', head: HEAD },
          delivery: {
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: true, closed: true },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('已合入（平台记录）；残留队列记录（队列重验中）')
    expect(strip).not.toHaveTextContent('等待合并')
    const lane = screen.getByTestId('collab-lane')
    expect(lane).toHaveTextContent('队列记录（平台已合入）')
    expect(lane).not.toHaveTextContent('合并队列中的候选')
  })
})
