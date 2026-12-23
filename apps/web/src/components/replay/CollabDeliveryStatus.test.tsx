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
            approval: { head: OLD },
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('等待人工批准')
    expect(strip).toHaveTextContent('可能为旧候选保留')
    expect(strip).toHaveTextContent('不判作当前已批准')
    expect(strip).not.toHaveTextContent('绑定当前候选')
    // The recorded delivery details below the strip stay viewable.
    expect(screen.getByTestId('collab-delivery')).toBeInTheDocument()
    expect(screen.getByTestId('collab-approval')).toHaveTextContent(OLD)
  })

  it('names the inherited approval binding when it differs from the current candidate', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            approval: { head: OLD },
            pr: { id: '#9', branch: 'b', head: HEAD, base: BASE, merged: false, closed: false },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent(OLD.slice(0, 12))
    expect(strip).toHaveTextContent(HEAD.slice(0, 12))
    expect(strip).toHaveTextContent('不同')
    expect(strip).toHaveTextContent('按继承/旧候选核对')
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
    expect(strip).toHaveTextContent('不表示平台回执未知')
    expect(strip).not.toHaveTextContent('待核实')
  })

  it('shows a platform-write pending step as pending verification', () => {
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
    expect(strip).toHaveTextContent('待核实')
    expect(strip).toHaveTextContent('publish')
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
    expect(strip).toHaveTextContent('已合入（平台记录）；队列记录仍在（队列重验中）')
    expect(strip).not.toHaveTextContent('等待合并')
    const lane = screen.getByTestId('collab-lane')
    expect(lane).toHaveTextContent('队列记录（平台已合入）')
    expect(lane).not.toHaveTextContent('合并队列中的候选')
  })
})
