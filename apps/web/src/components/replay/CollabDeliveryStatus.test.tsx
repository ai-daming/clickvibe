import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import CollabDelivery from './CollabDelivery'
import type { ReplayReport } from './contracts'

// Issue #846: the delivery status strip must render inside the issue-detail
// replay section for every state — including when the delivery record and
// the queue slot are both gone — so each fact keeps its own explicit hint
// and the section stays discoverable within the issue view.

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
  it('renders the four-fact strip when no delivery or lane record exists', () => {
    render(<CollabDelivery report={report({})} />)
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('人工审批')
    expect(strip).toHaveTextContent('合并队列')
    expect(strip).toHaveTextContent('实际合入')
    expect(strip).toHaveTextContent('平台回执')
    expect(strip).toHaveTextContent('队列消失不判作已合入')
  })

  it('renders the strip above the recorded delivery facts and keeps per-fact hints', () => {
    render(
      <CollabDelivery
        report={report({
          delivery: {
            hold: 'approval',
            pr: { id: '#9', branch: 'b', head: 'h'.repeat(40), base: 'd'.repeat(40) },
          },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('等待人工批准')
    expect(strip).toHaveTextContent('未记录在合并队列')
    expect(strip).toHaveTextContent('未记录：队列消失不判作已合入')
    // The recorded facts below the strip stay viewable.
    expect(screen.getByTestId('collab-delivery')).toBeInTheDocument()
  })

  it('marks queue waiting with the recorded stage and a pending receipt step', () => {
    render(
      <CollabDelivery
        report={report({
          lane: { stage: 'checks', head: 'h'.repeat(40) },
          delivery: { pending: 'publish' },
        })}
      />,
    )
    const strip = screen.getByTestId('collab-delivery-status')
    expect(strip).toHaveTextContent('等待合并（阶段 checks）')
    expect(strip).toHaveTextContent('待核实')
    expect(strip).toHaveTextContent('publish')
  })
})
