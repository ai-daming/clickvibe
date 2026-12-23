import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import type { ConvView } from './api/types'
import { jsonResponse, makeConv } from './test/helpers'

afterEach(() => vi.unstubAllGlobals())

const draft = { version: 1, title: '导出报告', body: '完整契约', at: '', duplicates: [{ id: '7', title: '旧需求' }] }
const draftView = (id: string) => makeConv({
  id,
  messages: [{ role: 'assistant', at: '', text: '请核对这个草稿', draft_version: 1 }],
  drafts: [draft],
})

function show(conv: ConvView, enabled = true) {
  const refresh = vi.fn()
  const pane = (snapshot: ConvView) => <ChatPane key={snapshot.project} conv={snapshot} modelEnabled={enabled}
    actionBusy={false} approveIntent={{ current: null }} onRefresh={refresh}
    onActionBusyChange={vi.fn()} onConflict={vi.fn()} onApprovalError={vi.fn()} />
  const view = render(pane(conv))
  return { refresh, update: (snapshot: ConvView) => view.rerender(pane(snapshot)) }
}

describe('ChatPane intake', () => {
  it('requires reviewing refreshed similar issues even when the draft version is unchanged', async () => {
    const original = draftView('changed-candidates')
    const changed = { ...original, drafts: [{ ...draft, duplicates: [{ id: '8', title: '新候选' }] }] }
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(new Response(null, { status: 409 }))
      .mockResolvedValueOnce(jsonResponse(changed))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = show(original)
    await user.click(screen.getByRole('checkbox'))
    await user.click(screen.getByRole('button', { name: '确认新建' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('草稿')
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    view.update(changed)
    expect(screen.getByRole('checkbox')).not.toBeChecked()
    expect(screen.getByRole('button', { name: '确认新建' })).toBeDisabled()
    expect(screen.getByText(/新候选/)).toBeVisible()
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('checks a lost confirmation on its original conversation after changing projects', async () => {
    const original = draftView('pending-confirm')
    const bound = { ...original, issue_id: '42', confirms: { 1: { issue_id: '42', at: '' } } }
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new TypeError())
      .mockResolvedValueOnce(jsonResponse(bound))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = show(original)
    await user.click(screen.getByRole('checkbox'))
    await user.click(screen.getByRole('button', { name: '确认新建' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    view.update({ ...original, project: 'another' })
    expect(screen.queryByRole('button', { name: '核对原操作' })).not.toBeInTheDocument()
    view.update(original)
    expect(screen.getByRole('button', { name: '沿用已有单 #7' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '确认新建' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/已核实.*#42/)).toBeVisible()
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual([
      '/api/conversations/confirm',
      '/api/conversations/pending-confirm',
    ])
    view.update(bound)
    expect(screen.getByRole('button', { name: '回看原讨论' })).toBeVisible()
  })

  it('does not resend a discussion attachment when the message exists after a lost response', async () => {
    const original = makeConv({ id: 'pending-material' })
    const recorded = { ...original, messages: [{
      at: '2025-01-01T01:00:00Z', role: 'user', text: '补充截图', attachments: [{
        id: 'm1', name: 'shot.png', size: 4, content_type: 'image/png', ref: '/api/conversations/pending-material/materials/m1',
      }],
    }] }
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new TypeError())
      .mockResolvedValueOnce(jsonResponse(recorded))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = show(original)
    const composer = screen.getByRole('textbox', { name: '需求讨论输入框' })
    await user.type(composer, '补充截图')
    fireEvent.paste(composer, { clipboardData: { files: [new File(['shot'], 'shot.png', { type: 'image/png' })] } })
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('shot.png')
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/已在原会话核实/)).toBeVisible()
    expect(composer).toHaveValue('')
    view.update(recorded)
    expect(screen.getByRole('link', { name: '下载 shot.png' })).toHaveAttribute('href', '/api/conversations/pending-material/materials/m1?download=1')
    fireEvent.error(screen.getByRole('img', { name: 'shot.png' }))
    expect(screen.getByText('无法预览 shot.png，可下载原文件')).toBeVisible()
    expect(screen.getByRole('link', { name: '下载 shot.png' })).toBeVisible()
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual([
      '/api/conversations/talk',
      '/api/conversations/pending-material',
    ])
  })

  it('leaves confirmation locked when the original read fails, then only retries the original decision', async () => {
    const original = draftView('retry-confirm')
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new TypeError())
      .mockResolvedValueOnce(new Response(null, { status: 503 }))
      .mockResolvedValueOnce(jsonResponse(original))
      .mockResolvedValueOnce(jsonResponse({ issue: { id: '7' } }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    show(original)
    await user.click(screen.getByRole('button', { name: '沿用已有单 #7' }))
    await user.click(await screen.findByRole('button', { name: '核对原操作' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('暂时无法核对')
    expect(screen.queryByRole('button', { name: '重试原操作' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    await user.click(await screen.findByRole('button', { name: '重试原操作' }))
    expect(await screen.findByText(/已收到 Issue #7 的回执/)).toBeVisible()
    const [first, ...recovered] = fetchMock.mock.calls
    expect(recovered.map(([path]) => path)).toEqual([
      '/api/conversations/retry-confirm', '/api/conversations/retry-confirm', '/api/conversations/confirm',
    ])
    expect(recovered[2][1]?.body).toBe(first[1]?.body)
    expect(JSON.parse(first[1]?.body)).toMatchObject({ conversation_id: original.id, version: 1, reuse: '7' })
  })

  it('shows the current action and preserves the full list of recorded steps', async () => {
    const original = makeConv({ id: 'action-log', round: {
      state: 'running', events: [{ phase: '查看附件', summary: '读取需求截图' }, { phase: 'action', summary: '核对相似工单' }],
    } })
    const user = userEvent.setup()
    const view = show(original)
    expect(screen.getByTestId('round-stream')).toHaveTextContent('核对相似工单')
    await user.click(screen.getByText('展开进行中的动作'))
    expect(screen.getByText('读取需求截图')).toBeVisible()
    view.update({ ...original, round: { ...original.round!, state: 'done' } })
    expect(screen.getByTestId('round-stream')).toHaveTextContent('本轮动作已完成')
    expect(screen.getByText('核对相似工单')).toBeVisible()
  })

  it('waits for a running historical round and reads its result without submitting', async () => {
    const terminal = { ...draftView('opening-running'), round: { state: 'done' as const } }
    const original = { ...terminal, drafts: [], round: { state: 'running' as const } }
    const fetchMock = vi.fn().mockResolvedValueOnce(jsonResponse(terminal))
    vi.stubGlobal('fetch', fetchMock)
    const view = show(original)
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '刷新原会话' })).toBeEnabled()
    await waitFor(() => expect(view.refresh).toHaveBeenCalledOnce(), { timeout: 3000 })
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual(['/api/conversations/opening-running'])
    view.update(terminal)
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled()
    expect(screen.getByTestId('draft-card')).toHaveTextContent('导出报告')
  })

  it('shows a draft from explicit start when its assistant message omits the version', () => {
    show({ ...draftView('start-draft'), messages: [{ role: 'assistant', at: '', text: '找到相似工单' }] })
    expect(screen.getByTestId('draft-card')).toHaveTextContent('旧需求')
    expect(screen.getByText('找到相似工单')).toBeVisible()
  })

  it('disables private intake when configured off and keeps the bound issue composer usable', () => {
    const original = draftView('disabled-intake')
    const view = show(original, false)
    expect(screen.getByText(/已有工单仍可查看和留言/)).toBeVisible()
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '确认新建' })).toBeDisabled()
    view.update({ ...original, issue_id: '42' })
    expect(screen.getByRole('textbox', { name: '开发对话输入框' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled()
  })
})
