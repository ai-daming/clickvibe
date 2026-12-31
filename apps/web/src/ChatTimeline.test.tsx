import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { Message } from './api/types'
import ChatHeader from './components/ChatHeader'
import ChatTimeline from './components/ChatTimeline'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

const stamp = (minute: string) => `2026-12-24T01:${minute}:00Z`
const message = (minute: string, role: string, text: string): Message => ({ at: stamp(minute), role, text })

afterEach(() => vi.unstubAllGlobals())

describe('V4 issue thread', () => {
  it('keeps original discussion, real transition times and Lead comments in one execution history', async () => {
    const creation = message('02', 'server', '已创建 Issue #42。等待 Team 领取。')
    const start = message('04', 'server', '✅ Issue #42 已由 linux-01 上的 Team 领取，开始干活了。')
    const end = message('40', 'server', '本次执行结束。#42 正在等待你的答复。')
    const conv = makeConv({
      issue_id: '42',
      confirms: { 1: { issue_id: '42', at: stamp('02') } },
      messages: [message('01', 'user', '我想增加导出功能'), creation, start, end],
    })
    const item = makeItem({ status: 'needs_input', detail: '需要包含历史数据吗？' })
    const user = userEvent.setup()
    render(<ChatTimeline conv={conv} item={item} standalone hideLastDraftText={false} issueMessages={[
      creation, start, message('05', 'user', '开发怎么样了？'),
      message('06', 'lead', '正在核对格式'), end, message('42', 'user', '包含历史数据'),
    ]} />)

    const execution = screen.getByRole('tabpanel', { name: '执行动态' })
    expect(within(execution).getAllByText(start.text)).toHaveLength(1)
    const transitions = within(execution).getAllByTestId('thread-transition')
    expect(transitions.map((node) => node.querySelector('time')?.dateTime)).toEqual([stamp('04'), stamp('40')])
    expect(screen.getByTestId('issue-divider').querySelector('time')?.dateTime).toBe(stamp('02'))
    expect(within(execution).getByText('正在核对格式').closest('.msg-lead')).toHaveTextContent('Lead')
    expect(within(execution).getByText('需要包含历史数据吗？')).toBeVisible()
    await user.click(screen.getByRole('button', { name: '回看原讨论' }))
    expect(screen.getByText('我想增加导出功能')).toBeVisible()
    expect(existingBefore('我想增加导出功能', '开发怎么样了？')).toBe(true)
    expect(existingBefore(end.text, '包含历史数据')).toBe(true)
  })

  it('opens an external issue with actual review, body and dependencies, scoped to its project', async () => {
    const fetchMock = vi.fn(async (_path: string) => jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } }))
    vi.stubGlobal('fetch', fetchMock)
    const onLocate = vi.fn()
    const conv = makeConv({ id: 'external', kind: 'development', issue_id: '42', messages: [
      message('03', 'user', '发现问题了吗？'), message('05', 'lead', 'Reviewer 还在核对'),
    ] })
    const item = makeItem({
      issue: { id: '42', title: '外部工单', body: '## 实际正文', url: 'https://github.com/foo/bar/issues/42' },
      blocked_by: ['other#42'],
      progress: { stage: '独立审查中', pulse: '团队正在独立审查本次改动。', needs_action: false },
    })
    const user = userEvent.setup()
    const { rerender } = render(<ChatTimeline conv={conv} item={item} standalone hideLastDraftText={false} onLocate={onLocate} />)
    expect(screen.getByRole('tab', { name: '执行动态', selected: true })).toBeVisible()
    expect(screen.getByText('独立评审中')).toBeVisible()
    expect(screen.getByText('Reviewer 还在核对')).toBeVisible()
    expect(screen.queryByText(/已通过|已读/)).toBeNull()
    expect(screen.queryByTestId('issue-divider')).toBeNull()
    expect(screen.queryByRole('button', { name: '回看原讨论' })).toBeNull()
    expect(fetchMock).not.toHaveBeenCalled()

    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    const body = screen.getByRole('tabpanel', { name: '工单正文' })
    expect(within(body).getByRole('heading', { name: '实际正文' })).toBeVisible()
    expect(within(body).getByRole('link', { name: '查看 GitHub Issue' })).toHaveAttribute('href', item.issue.url)
    expect(within(body).getByText('other#42')).toBeVisible()

    await user.click(screen.getByRole('tab', { name: '协作记录' }))
    await user.click(await screen.findByRole('button', { name: '查看本工单日志' }))
    expect(fetchMock.mock.calls[0]?.[0]).toBe('/api/logs/collaboration?project=demo&issue=42')
    expect(onLocate).toHaveBeenCalledWith({ view: 'logs', locate: { project: 'demo', issue: '42' } })

    rerender(<ChatTimeline conv={{ ...conv, project: 'other', messages: [] }} item={item} standalone hideLastDraftText={false} onLocate={onLocate} />)
    expect(screen.getByRole('tab', { name: '执行动态', selected: true })).toBeVisible()
    expect(screen.queryByText('Reviewer 还在核对')).toBeNull()
    expect(screen.queryByText('工单复盘 · demo #42')).toBeNull()
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(screen.queryByText('实际正文')).toBeNull()
  })

  it('uses external issue dates only when reported and leaves the discussion available when collaboration fails', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({}, 500)))
    const conv = makeConv({ kind: 'development', issue_id: '42', messages: [
      message('01', 'user', '✅ Issue #42 已由 Team 领取，开始干活了。'),
      message('03', 'lead', '实际回复'),
    ] })
    const issue = { id: '42', title: '外部工单', body: '', created_at: stamp('00') }
    const item = makeItem({ issue, run_started_at: stamp('02') })
    const user = userEvent.setup()
    render(<ChatTimeline conv={conv} item={item} standalone hideLastDraftText={false} />)

    expect(screen.getByTestId('issue-divider').querySelector('time')?.dateTime).toBe(stamp('00'))
    const transition = screen.getByTestId('thread-transition')
    expect(transition).toHaveTextContent('本段执行开始')
    expect(transition.querySelector('time')?.dateTime).toBe(stamp('02'))
    expect(existingBefore('本段执行开始', '实际回复')).toBe(true)
    screen.getByRole('tab', { name: '执行动态' }).focus()
    await user.keyboard('[ArrowRight]')
    expect(screen.getByRole('tab', { name: '协作记录', selected: true })).toHaveFocus()
    expect(await screen.findByRole('alert')).toBeVisible()
    await user.keyboard('[ArrowLeft]')
    expect(screen.getByText('实际回复')).toBeVisible()
  })
})

function existingBefore(first: string, next: string) {
  return Boolean(screen.getByText(first).compareDocumentPosition(screen.getByText(next)) & Node.DOCUMENT_POSITION_FOLLOWING)
}

describe('V4 issue actions', () => {
  it('shows the real stage and status, confirms partial delivery with a remaining-work description', async () => {
    const onAction = vi.fn(async () => true)
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({
      progress: { stage: '独立审查中', pulse: '团队正在独立审查本次改动。', needs_action: false },
    })
    const user = userEvent.setup()
    const { rerender } = render(<ChatHeader conv={conv} item={item} standalone modelEnabled actionBusy={false} onAction={onAction} />)
    expect(screen.getByRole('heading', { name: '#42 登录页记住我' })).toBeVisible()
    expect(screen.getByText('独立评审中')).toBeVisible()
    expect(screen.getByText('进行中')).toBeVisible()

    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '记录部分交付' }))
    expect(onAction).not.toHaveBeenCalled()
    const submit = screen.getByRole('button', { name: '确认记录部分交付' })
    expect(submit).toBeDisabled()
    await user.type(screen.getByRole('textbox', { name: '剩余事项' }), '  补齐历史数据  ')
    await user.click(submit)
    expect(onAction).toHaveBeenCalledTimes(1)
    expect(onAction).toHaveBeenCalledWith('partial', '补齐历史数据')

    rerender(<ChatHeader conv={conv} item={makeItem({ status: 'closed', issue: { ...item.issue, closed: true } })} standalone modelEnabled actionBusy={false} onAction={onAction} />)
    expect(screen.queryByRole('menuitem', { name: '记录部分交付' })).toBeNull()
    expect(screen.getByText('已关闭')).toBeVisible()
  })

  it('retains unconfirmed partial-delivery text and requires a fresh confirmation when the candidate changes', async () => {
    const onAction = vi.fn(async () => false)
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'approval' })
    const user = userEvent.setup()
    const { rerender } = render(<ChatHeader conv={conv} item={item} standalone modelEnabled actionBusy={false} onAction={onAction} />)
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '记录部分交付' }))
    await user.type(screen.getByRole('textbox', { name: '剩余事项' }), '补齐历史数据')
    await user.click(screen.getByRole('button', { name: '确认记录部分交付' }))
    expect(screen.getByRole('textbox', { name: '剩余事项' })).toHaveValue('补齐历史数据')

    rerender(<ChatHeader conv={conv} item={{ ...item, pr: { ...item.pr, head: 'new-head' } }} standalone modelEnabled actionBusy={false} onAction={onAction} />)
    expect(screen.getByRole('button', { name: '确认记录部分交付' })).toBeDisabled()
    expect(screen.getByRole('textbox', { name: '剩余事项' })).toHaveValue('补齐历史数据')
    expect(onAction).toHaveBeenCalledTimes(1)

    rerender(<ChatHeader conv={{ ...conv, project: 'other' }} item={{ ...item, project: 'other' }} standalone modelEnabled actionBusy={false} onAction={onAction} />)
    expect(screen.queryByRole('textbox', { name: '剩余事项' })).toBeNull()
  })
})
