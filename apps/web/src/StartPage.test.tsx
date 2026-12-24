import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import StartPage from './components/StartPage'
import type { TalkTurn } from './api/types'
import { jsonResponse, projectsResponse } from './test/helpers'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

const turn: TalkTurn = { conversation_id: 'c9', reply: '好的' }

describe('StartPage', () => {
  it('shows the selected project identity and the private discussion label', () => {
    render(<StartPage
      project="demo"
      info={{ name: 'demo', kind: 'github', repo: 'team/product', base: 'release/v4', manual: false, require_spec: false, queue: [] }}
      modelEnabled
      onCreated={vi.fn()}
    />)
    expect(screen.getByRole('heading', { name: '在 demo 新建需求' })).toBeVisible()
    const identity = screen.getByTestId('start-project-identity')
    expect(identity).toHaveTextContent('仓库 team/product')
    expect(identity).toHaveTextContent('目标分支 release/v4')
    expect(screen.getByText('需求讨论 · 私有')).toBeVisible()
  })

  it('uses the selected project and sends the talk with a client_ref', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      const body = JSON.parse(String(init?.body))
      expect(body).toMatchObject({ conversation_id: '', project: 'demo', text: '做一个登出按钮' })
      expect(body.client_ref).toBeTruthy()
      return jsonResponse(turn)
    })
    vi.stubGlobal('fetch', fetchMock)
    const onCreated = vi.fn()
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled={true} onCreated={onCreated} />)
    expect(screen.getByRole('heading', { name: '在 demo 新建需求' })).toBeInTheDocument()
    await user.type(screen.getByLabelText('需求描述'), '做一个登出按钮')
    await user.click(screen.getByRole('button', { name: /发送/ }))
    await vi.waitFor(() => expect(onCreated).toHaveBeenCalledWith(turn))
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('sends with Cmd/Ctrl+Enter', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(turn)),
    )
    const onCreated = vi.fn()
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled={true} onCreated={onCreated} />)
    await user.type(screen.getByLabelText('需求描述'), '加个暗色主题{Control>}{Enter}')
    await vi.waitFor(() => expect(onCreated).toHaveBeenCalled())
  })

  it('rejects more than 10 attachments and over 50 MiB totals without sending', async () => {
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled={true} onCreated={vi.fn()} />)
    const input = screen.getByLabelText('选择要上传的文件') as HTMLInputElement
    const mk = (n: number, size: number) => new File([new ArrayBuffer(size)], `f${n}.txt`, { type: 'text/plain' })
    await user.upload(input, Array.from({ length: 11 }, (_, i) => mk(i, 10)))
    expect(screen.getByRole('alert')).toHaveTextContent('附件上限 10 个')
    await user.upload(input, [mk(0, 50 * 1024 * 1024 + 1)])
    expect(screen.getByRole('alert')).toHaveTextContent('50 MiB')
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('adds a pasted screenshot to the pending list and sends it with the talk', async () => {
    let sentForm: FormData | null = null
    const fetchMock = vi.fn(async (_path: string, init?: RequestInit) => {
      sentForm = init?.body as FormData
      return jsonResponse(turn)
    })
    vi.stubGlobal('fetch', fetchMock)
    const onCreated = vi.fn()
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled={true} onCreated={onCreated} />)
    const textarea = screen.getByLabelText('需求描述')
    await user.type(textarea, '看看这张截图')
    const shot = new File([new ArrayBuffer(8)], 'shot.png', { type: 'image/png' })
    fireEvent.paste(textarea, {
      clipboardData: { files: [shot], items: [], getData: () => '' },
    })
    expect(screen.getByText(/shot\.png/)).toBeInTheDocument()
    expect(screen.getByText(/1 项 ·/)).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: /发送/ }))
    await vi.waitFor(() => expect(onCreated).toHaveBeenCalledWith(turn))
    expect(sentForm).toBeInstanceOf(FormData)
    const files = (sentForm as unknown as FormData).getAll('files')
    expect(files).toHaveLength(1)
    expect((files[0] as File).name).toBe('shot.png')
  })

  it('rejects an over-limit pasted batch whole and keeps the existing list', () => {
    render(<StartPage project="demo" modelEnabled={true} onCreated={vi.fn()} />)
    const textarea = screen.getByLabelText('需求描述')
    const files = Array.from({ length: 11 }, (_, i) => new File(['x'], `p${i}.txt`, { type: 'text/plain' }))
    fireEvent.paste(textarea, {
      clipboardData: { files, items: [], getData: () => '' },
    })
    expect(screen.getByRole('alert')).toHaveTextContent('附件上限 10 个')
    expect(screen.queryByLabelText('待发送文件')).not.toBeInTheDocument()
  })

  it('shows a clear notice and blocks sending when intake is unavailable', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/projects')) return jsonResponse(projectsResponse(false))
      throw new Error('unexpected: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<StartPage project="demo" modelEnabled={false} onCreated={vi.fn()} />)
    expect(screen.getByRole('alert')).toHaveTextContent('需求讨论暂时不可用')
    expect(screen.getByLabelText('需求描述')).toBeDisabled()
    expect(screen.getByRole('button', { name: /发送/ })).toBeDisabled()
  })

  it('keeps the typed text when the send fails and shows a redacted error', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_path: string, init?: RequestInit) => init?.method === 'POST'
        ? new Response('boom', { status: 500, headers: { 'Content-Type': 'application/json' } })
        : jsonResponse({ conversations: [] })),
    )
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled={true} onCreated={vi.fn()} />)
    await user.type(screen.getByLabelText('需求描述'), '重要草稿内容')
    await user.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByRole('alert')).toHaveTextContent('内部错误')
    expect(screen.getByLabelText('需求描述')).toHaveValue('重要草稿内容')
    expect(await screen.findByText(/未找到匹配的原会话/)).toBeVisible()
    expect(screen.getByRole('button', { name: /发送需求/ })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '已核对，允许重新发起' }))
  })

  it('recovers the exact conversation after a lost attachment send response using only a read', async () => {
    let ref: string
    const fetchMock = vi.fn(async (_path: string, init?: RequestInit) => {
      if (init?.method === 'POST') {
        const form = init.body as FormData
        ref = JSON.parse(String(form.get('payload'))).client_ref
        expect((form.get('files') as File).name).toBe('材料.txt')
        throw new TypeError('connection lost')
      }
      return jsonResponse({ conversations: [
        { id: 'other-project', project: 'other', round: { ref, state: 'running' } },
        { id: 'other-round', project: 'demo', round: { ref: 'different', state: 'done' } },
        { id: 'c9', project: 'demo', round: { ref, state: 'failed' } },
      ] })
    })
    vi.stubGlobal('fetch', fetchMock)
    const onCreated = vi.fn()
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled onCreated={onCreated} />)
    const textarea = screen.getByLabelText('需求描述')
    await user.type(textarea, '和材料一起讨论')
    fireEvent.drop(textarea, { dataTransfer: { files: [new File(['a'], '材料.txt')] } })
    await user.click(screen.getByRole('button', { name: /发送需求/ }))
    expect(await screen.findByText(/首轮讨论失败/)).toBeVisible()
    expect(textarea).toHaveValue('和材料一起讨论')
    expect(screen.getByText(/材料\.txt/)).toBeVisible()
    await user.click(screen.getByRole('button', { name: '打开原会话' }))
    expect(onCreated).toHaveBeenCalledWith(expect.objectContaining({ conversation_id: 'c9' }))
    expect(fetchMock.mock.calls.map(([path, init]) => [path, init?.method])).toEqual([
      ['/api/conversations/talk', 'POST'],
      ['/api/conversations', undefined],
    ])
  })

  it('allows another read when verification fails and requires an explicit check before starting again', async () => {
    const fetchMock = vi.fn(async (_path: string, init?: RequestInit) => {
      if (init?.method === 'POST') throw new TypeError('connection lost')
      if (fetchMock.mock.calls.length === 2) throw new TypeError('read failed')
      return jsonResponse({ conversations: [{ id: 'legacy', project: 'demo' }] })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled onCreated={vi.fn()} />)
    await user.type(screen.getByLabelText('需求描述'), '待核查的需求')
    const send = screen.getByRole('button', { name: /发送需求/ })
    await user.click(send)
    expect(await screen.findByText(/读取原会话失败/)).toBeVisible()
    expect(send).toBeDisabled()
    expect(screen.queryByRole('button', { name: '已核对，允许重新发起' })).toBeNull()
    await user.click(screen.getByRole('button', { name: '核对原会话' }))
    await user.click(await screen.findByRole('button', { name: '已核对，允许重新发起' }))
    expect(send).toBeEnabled()
    expect(fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST')).toHaveLength(1)
  })

  it.each([200, 503])('keeps a pending first send (%s) scoped to its project when switching away and back', async (status) => {
    let ref: string
    let committed = false
    let finishSend!: (response: Response) => void
    const pending = new Promise<Response>((resolve) => { finishSend = resolve })
    const fetchMock = vi.fn(async (_path: string, init?: RequestInit) => {
      if (init?.method === 'POST') {
        ref = JSON.parse(String((init.body as FormData).get('payload'))).client_ref
        return pending
      }
      const conversations = committed ? [{ id: 'c9', project: 'demo', round: { ref, state: 'done' } }] : []
      return jsonResponse({ conversations })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const onCreated = vi.fn()
    const { rerender } = render(<StartPage project="demo" modelEnabled onCreated={onCreated} />)
    await user.type(screen.getByLabelText('需求描述'), 'demo 的草稿')
    await user.upload(screen.getByLabelText('选择要上传的文件'), new File(['a'], 'only-demo.txt'))
    await user.click(screen.getByRole('button', { name: /发送需求/ }))
    rerender(<StartPage project="other" modelEnabled onCreated={onCreated} />)
    expect(screen.getByLabelText('需求描述')).toHaveValue('')
    expect(screen.queryByText(/only-demo\.txt/)).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '核对原会话' })).toBeNull()
    rerender(<StartPage project="demo" modelEnabled onCreated={onCreated} />)
    await user.click(await screen.findByRole('button', { name: '核对原会话' }))
    expect(await screen.findByText(/原请求仍在发送/)).toBeVisible()
    expect(screen.queryByRole('button', { name: '已核对，允许重新发起' })).toBeNull()
    committed = true
    finishSend(status === 200 ? jsonResponse(turn) : jsonResponse({}, status))
    await user.click(screen.getByRole('button', { name: '核对原会话' }))
    expect(onCreated).not.toHaveBeenCalled()
    await user.click(await screen.findByRole('button', { name: '打开原会话' }))
    expect(onCreated).toHaveBeenCalledTimes(1)
    expect(onCreated).toHaveBeenCalledWith(expect.objectContaining({ conversation_id: 'c9' }))
    expect(fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST')).toHaveLength(1)
  })

  it('preserves files and allows correction after an explicit upload rejection', async () => {
    const fetchMock = vi.fn(async () => new Response(null, { status: 413 }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<StartPage project="demo" modelEnabled onCreated={vi.fn()} />)
    await user.upload(screen.getByLabelText('选择要上传的文件'), new File(['a'], 'too-big.txt'))
    const send = screen.getByRole('button', { name: /发送需求/ })
    await user.click(send)
    expect(await screen.findByRole('alert')).toHaveTextContent('附件')
    expect(screen.getByText(/too-big\.txt/)).toBeVisible()
    expect(send).toBeEnabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})
