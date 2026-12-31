import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import ChatPane from './components/ChatPane'
import { apiGet } from './api/client'
import type { ConvView } from './api/types'
import { normalizeConvView } from './lib/derive'
import { jsonResponse, makeConv } from './test/helpers'

afterEach(() => vi.unstubAllGlobals())

const draft = { version: 1, title: '导出报告', body: '完整契约', at: '', duplicates: [{ id: '7', title: '旧需求' }] }
const draftView = (id: string) => makeConv({
  id,
  messages: [{ role: 'assistant', at: '', text: '请核对这个草稿', draft_version: 1 }],
  drafts: [draft],
  continued_discussion: false,
})

function show(conv: ConvView, enabled = true) {
  const refresh = vi.fn()
  function Desk({ snapshot }: { snapshot: ConvView }) {
    const [checked, setChecked] = useState<{ origin: ConvView; view: ConvView }>()
    const readIntakeSnapshot = async (id: string) => {
      const view = normalizeConvView(await apiGet<ConvView>(`/api/conversations/${id}`))
      setChecked({ origin: snapshot, view })
      return view
    }
    return <ChatPane key={snapshot.project} conv={checked?.origin === snapshot ? checked.view : snapshot} modelEnabled={enabled}
      actionBusy={false} approveIntent={{ current: null }} onRefresh={refresh} readIntakeSnapshot={readIntakeSnapshot}
      onActionBusyChange={vi.fn()} onConflict={vi.fn()} onApprovalError={vi.fn()} />
  }
  const pane = (snapshot: ConvView) => <Desk snapshot={snapshot} />
  const view = render(pane(conv))
  return { refresh, update: (snapshot: ConvView) => view.rerender(pane(snapshot)) }
}

describe('ChatPane intake', () => {
  it.each([false, true])('requires reviewing refreshed candidates at the same draft version (reuse=%s)', async (reuse) => {
    const original = draftView(`changed-candidates-${reuse}`)
    const changed = { ...original, drafts: [{ ...draft, duplicates: [{ id: '8', title: '新候选' }] }] }
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(new Response(null, { status: 409 }))
      .mockResolvedValueOnce(jsonResponse(changed))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    show(original)
    await user.click(screen.getByRole('checkbox'))
    await user.click(screen.getByRole('button', { name: reuse ? '沿用已有单 #7' : '确认新建' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('草稿')
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/草稿或开工授权已更新，请重新核对/)).toBeVisible()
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
    // #1145: the checked bound view stays a pure requirements conversation;
    // the produced ticket shows up only as its read-only record.
    expect(await screen.findByTestId('conv-issues')).toHaveTextContent('#42')
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual([
      '/api/conversations/confirm',
      '/api/conversations/pending-confirm',
    ])
  })

  it('preserves a discussion attachment for manual review after a lost response and navigation', async () => {
    const original = makeConv({ id: 'pending-material', continued_discussion: false })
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
    view.update({ ...original, project: 'another' })
    expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toHaveValue('')
    expect(screen.queryByRole('button', { name: '移除 shot.png' })).not.toBeInTheDocument()
    view.update(original)
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    const edit = await screen.findByRole('button', { name: '已核对，继续编辑' })
    expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toHaveValue('补充截图')
    expect(screen.getByRole('button', { name: '移除 shot.png' })).toBeDisabled()
    expect(screen.getByRole('link', { name: '下载 shot.png' })).toHaveAttribute('href', '/api/conversations/pending-material/materials/m1?download=1')
    fireEvent.error(screen.getByRole('img', { name: 'shot.png' }))
    expect(screen.getByText('无法预览 shot.png，可下载原文件')).toBeVisible()
    expect(screen.getByRole('link', { name: '下载 shot.png' })).toBeVisible()
    await user.click(edit)
    await user.click(screen.getByRole('button', { name: '移除 shot.png' }))
    expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toHaveValue('补充截图')
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual([
      '/api/conversations/talk',
      '/api/conversations/pending-material',
    ])
  })

  it('checks a queued 499 without resending while its conversation is running', async () => {
    const original = makeConv({ id: 'queued-talk', continued_discussion: false })
    const recorded: ConvView = { ...original, messages: [{
      role: 'user', at: '2026-12-24T00:00:00Z', text: '排队补充', request_id: 'q-server-only',
    }] }
    const running = { ...recorded, round: { state: 'running' as const } }
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ error: '本条消息已记录，本次等待被取消' }, 499))
      .mockResolvedValueOnce(jsonResponse(running))
      .mockResolvedValueOnce(jsonResponse(recorded))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    show(original)
    const composer = screen.getByRole('textbox', { name: '需求讨论输入框' })
    const send = screen.getByRole('button', { name: '发送' })
    await user.type(composer, '排队补充')
    await user.click(send)
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(send).toBeDisabled()
    const check = screen.getByRole('button', { name: '核对原操作' })
    await user.click(check)
    expect(await screen.findByText(/原会话仍在处理/)).toBeVisible()
    expect(composer).toHaveValue('排队补充')
    expect(screen.queryByRole('button', { name: '已核对，继续编辑' })).not.toBeInTheDocument()
    expect(send).toBeDisabled()
    await user.click(check)
    await user.click(await screen.findByRole('button', { name: '已核对，继续编辑' }))
    expect(send).toBeEnabled()
    expect(composer).toHaveValue('排队补充')
    await user.clear(composer)
    expect(fetchMock.mock.calls.map(([path, init]) => [init?.method ?? 'GET', path])).toEqual([
      ['POST', '/api/conversations/talk'], ['GET', '/api/conversations/queued-talk'], ['GET', '/api/conversations/queued-talk'],
    ])
  })

  it('clears only the original pane restored during a successful send', async () => {
    const original = makeConv({ id: 'late-talk-receipt' })
    let finish!: (response: Response) => void
    const fetchMock = vi.fn(() => new Promise<Response>((resolve) => { finish = resolve }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = show(original)
    const composer = () => screen.getByRole('textbox', { name: '需求讨论输入框' })
    await user.type(composer(), '等待回执的补充')
    fireEvent.paste(composer(), { clipboardData: { files: [new File(['text'], 'original.txt')] } })
    await user.click(screen.getByRole('button', { name: '发送' }))
    view.update({ ...original, project: 'another' })
    expect(composer()).toHaveValue('')
    view.update(original)
    expect(composer()).toHaveValue('等待回执的补充')
    expect(composer()).toBeDisabled()
    expect(screen.getByRole('button', { name: '移除 original.txt' })).toBeDisabled()
    await act(async () => finish(jsonResponse({ conversation_id: original.id })))
    expect(composer()).toHaveValue('')
    expect(composer()).toBeEnabled()
    expect(screen.queryByRole('button', { name: '移除 original.txt' })).not.toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledOnce()
  })

  it.each([false, true])('keeps unconfirmed input out of the issue composer at binding (explicit check=%s)', async (checkBinding) => {
    const original = makeConv({ id: `talk-bound-${checkBinding}`, continued_discussion: false })
    const bound = { ...original, issue_id: '42', messages: [{
      role: 'user', at: '2026-12-24T00:00:00Z', text: '同文补充',
    }] }
    const fetchMock = vi.fn().mockRejectedValueOnce(new TypeError()).mockResolvedValueOnce(jsonResponse(bound))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = show(original)
    await user.type(screen.getByRole('textbox', { name: '需求讨论输入框' }), '同文补充')
    await user.click(screen.getByRole('button', { name: '发送' }))
    if (checkBinding) {
      await user.click(await screen.findByRole('button', { name: '核对原操作' }))
    } else {
      view.update(bound)
    }
    // #1145: binding no longer switches the conversation into the ticket
    // surface — it stays pure Intake, keeps the composer recipient and the
    // unresolved talk's explicit-check recovery (which holds the composer
    // until settled), and there is still no public-comment fallback.
    expect(await screen.findByTestId('conv-issues')).toHaveTextContent('#42')
    expect(screen.queryByRole('tablist', { name: '工单内容' })).toBeNull()
    expect(screen.queryByTestId('discussion-unavailable')).toBeNull()
    expect(await screen.findByRole('button', { name: '核对原操作' })).toBeVisible()
    expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toBeDisabled()
    const expectedPaths = ['/api/conversations/talk']
    if (checkBinding) expectedPaths.push(`/api/conversations/${original.id}`)
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual(expectedPaths)
  })

  it.each(['talk', 'new'])('ends a refused reuse after checking and lets the user choose %s', async (choice) => {
    const original = draftView(`closed-candidate-${choice}`)
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ error: '该 Issue 已关闭，不能再沿用' }, 409))
      .mockResolvedValueOnce(jsonResponse({}, 503))
      .mockResolvedValueOnce(jsonResponse({ ...original, round: { state: 'running' } }))
      .mockResolvedValueOnce(jsonResponse(original))
      .mockResolvedValueOnce(jsonResponse({ conversation_id: original.id, issue: { id: '42' } }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    show(original)
    const composer = screen.getByRole('textbox', { name: '需求讨论输入框' })
    const create = screen.getByRole('button', { name: '确认新建' })
    await user.type(composer, '我想补充候选差异')
    await user.click(screen.getByRole('checkbox'))
    await user.click(screen.getByRole('button', { name: '沿用已有单 #7' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('沿用 #7失败')
    const check = screen.getByRole('button', { name: '核对原操作' })
    await user.click(check)
    expect(await screen.findByText(/暂时无法核对/)).toBeVisible()
    expect(composer).toBeDisabled()
    expect(create).toBeDisabled()
    await user.click(check)
    expect(await screen.findByText(/原会话仍在处理/)).toBeVisible()
    expect(composer).toBeDisabled()
    expect(create).toBeDisabled()
    await user.click(check)
    expect(await screen.findByText(/沿用 #7 未完成/)).toBeVisible()
    expect(screen.queryByRole('button', { name: '重试原操作' })).not.toBeInTheDocument()
    expect(composer).toBeEnabled()
    expect(composer).toHaveValue('我想补充候选差异')
    expect(create).toBeDisabled()
    const endpoint = choice === 'talk' ? '/api/conversations/talk' : '/api/conversations/confirm'
    if (choice === 'talk') {
      await user.click(screen.getByRole('button', { name: '发送' }))
      expect(composer).toHaveValue('')
    } else {
      expect(screen.getByRole('checkbox')).not.toBeChecked()
      await user.click(screen.getByRole('checkbox'))
      await user.click(create)
      expect(await screen.findByText(/已收到 Issue #42 的回执/)).toBeVisible()
    }
    expect(fetchMock.mock.calls.map(([path, init]) => [init?.method ?? 'GET', path])).toEqual([
      ['POST', '/api/conversations/confirm'],
      ...Array.from({ length: 3 }, () => ['GET', `/api/conversations/${original.id}`]),
      ['POST', endpoint],
    ])
    expect(JSON.parse(fetchMock.mock.calls[0][1].body)).toMatchObject({ conversation_id: original.id, version: 1, reuse: '7' })
    expect(JSON.parse(fetchMock.mock.calls[4][1].body)).toEqual(choice === 'talk'
      ? { project: original.project, conversation_id: original.id, text: '我想补充候选差异', attachments: [] }
      : { conversation_id: original.id, version: 1, ack: ['7'] })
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

  it('disables private intake when configured off and keeps ticket operations usable', () => {
    const original = draftView('disabled-intake')
    const view = show(original, false)
    expect(screen.getByText(/讨论服务或模型未启用/)).toBeVisible()
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '确认新建' })).toBeDisabled()
    // #999: a bound conversation keeps its continued-discussion route —
    // the composer stays usable (still gated on the disabled model for
    // actual sends), with no discussion-stopped notice.
    view.update({ ...original, issue_id: '42' })
    expect(screen.queryByTestId('discussion-unavailable')).toBeNull()
    expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
  })
})
