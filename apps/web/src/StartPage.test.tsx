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
  it('remembers the last chosen project and sends the talk with a client_ref', async () => {
    localStorage.setItem('cv-workbench-project', 'demo')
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
    render(<StartPage projects={['demo', 'beta']} modelEnabled={true} onCreated={onCreated} />)
    // Last choice preselected
    expect(screen.getByLabelText('选择项目')).toHaveValue('demo')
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
    render(<StartPage projects={['demo']} modelEnabled={true} onCreated={onCreated} />)
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await user.type(screen.getByLabelText('需求描述'), '加个暗色主题{Control>}{Enter}')
    await vi.waitFor(() => expect(onCreated).toHaveBeenCalled())
  })

  it('rejects more than 10 attachments and over 50 MiB totals without sending', async () => {
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<StartPage projects={['demo']} modelEnabled={true} onCreated={vi.fn()} />)
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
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
    render(<StartPage projects={['demo']} modelEnabled={true} onCreated={onCreated} />)
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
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
    render(<StartPage projects={['demo']} modelEnabled={true} onCreated={vi.fn()} />)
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
    render(<StartPage projects={['demo']} modelEnabled={false} onCreated={vi.fn()} />)
    expect(screen.getByRole('alert')).toHaveTextContent('需求讨论暂时不可用')
    expect(screen.getByLabelText('需求描述')).toBeDisabled()
    expect(screen.getByRole('button', { name: /发送/ })).toBeDisabled()
  })

  it('keeps the typed text when the send fails and shows a redacted error', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response('boom', { status: 500, headers: { 'Content-Type': 'application/json' } })),
    )
    const user = userEvent.setup()
    render(<StartPage projects={['demo']} modelEnabled={true} onCreated={vi.fn()} />)
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await user.type(screen.getByLabelText('需求描述'), '重要草稿内容')
    await user.click(screen.getByRole('button', { name: /发送/ }))
    expect(await screen.findByRole('alert')).toHaveTextContent('内部错误')
    expect(screen.getByLabelText('需求描述')).toHaveValue('重要草稿内容')
  })
})
