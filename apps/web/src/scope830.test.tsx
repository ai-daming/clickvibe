import { afterEach, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  window.history.replaceState(null, '', '/')
  resetPendingWritesForTest()
})

function setup() {
  const calls: string[] = []
  const projects = ['alpha', 'beta']
  const conversations = projects.map((project) => makeConv({ id: project, project, issue_id: '42' }))
  const items = projects.map((project) =>
    makeItem({ project, issue: { id: '42', title: project + ' 的任务', body: '' } }),
  )
  const sends: { project: string; issue: string; text: string }[] = []
  let delayed: Promise<Response> | null = null
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      calls.push(path)
      const base = path.split('?')[0]
      if (base === '/api/projects') return jsonResponse({ projects, model_enabled: true, version: 'v1.0' })
      if (base === '/api/status')
        return jsonResponse({ projects: projects.map((name) => ({ name, base: name + '-branch' })) })
      if (base === '/api/items') return jsonResponse({ items })
      if (base === '/api/conversations') return jsonResponse({ conversations })
      if (base === '/api/conversations/talk') {
        sends.push(JSON.parse(String(init?.body)))
        return jsonResponse({ conversation_id: 'beta' })
      }
      if (base === '/api/issues/discussion') return jsonResponse({ messages: [] })
      if (base === '/api/conversations/alpha' && delayed) return delayed
      const c = conversations.find((v) => base === '/api/conversations/' + v.id)
      if (c) return jsonResponse(c)
      throw new Error(path)
    }),
  )
  render(<App />)
  return {
    calls,
    sends,
    delay: (response: Promise<Response>) => {
      delayed = response
    },
  }
}

it('keeps project scope, branch, attachments and targets consistent even after a late reply', async () => {
  const user = userEvent.setup()
  const { delay, sends } = setup()
  const pick = await screen.findByLabelText('选择项目')
  expect(pick).toHaveValue('alpha')
  expect(await screen.findByText('alpha-branch')).toBeInTheDocument()
  expect(screen.queryByText('#42 beta 的任务')).toBeNull()
  await user.type(screen.getByLabelText('需求描述'), 'alpha draft')
  await user.upload(screen.getByLabelText('选择要上传的文件'), new File(['a'], 'a.txt'))
  await user.selectOptions(pick, 'beta')
  expect(screen.getByLabelText('需求描述')).toHaveValue('')
  expect(screen.queryByText(/a\.txt/)).toBeNull()
  await user.selectOptions(screen.getByLabelText('选择项目'), 'alpha')
  let release!: (r: Response) => void
  delay(
    new Promise((r) => {
      release = r
    }),
  )
  await user.click(await screen.findByRole('button', { name: /#42 alpha 的任务/ }))
  await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
  await user.click(await screen.findByRole('button', { name: /#42 beta 的任务/ }))
  const input = await screen.findByLabelText('需求讨论输入框')
  await user.type(input, 'beta reply')
  await act(async () => release(jsonResponse(makeConv({ id: 'alpha', project: 'alpha', issue_id: '42' }))))
  expect(input).toHaveValue('beta reply')
  await user.click(screen.getByRole('button', { name: '发送' }))
  // #953: the reply goes to the beta conversation; the project scope and
  // the target stay consistent with the opened conversation.
  await waitFor(() => expect(sends).toMatchObject([{ project: 'beta', conversation_id: 'beta', text: 'beta reply' }]))
  expect(sends[0]).not.toHaveProperty('issue')
})

it('searches only within the current project and preserves the separate system filter on return', async () => {
  const user = userEvent.setup()
  const { calls } = setup()
  await user.click(await screen.findByRole('button', { name: /搜索项目内工单/ }))
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: '42' } })
  expect(await screen.findByTestId('ops-item-alpha-42')).toBeVisible()
  expect(screen.queryByTestId('ops-item-beta-42')).toBeNull()
  expect(calls.some((c) => c.startsWith('/api/items?project=alpha'))).toBe(true)
  await user.click(screen.getByRole('tab', { name: '系统与管理' }))
  await user.selectOptions(await screen.findByLabelText('项目筛选'), 'beta')
  await user.click(screen.getByRole('tab', { name: '工作台' }))
  expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')
  await user.click(screen.getByRole('tab', { name: '系统与管理' }))
  expect(await screen.findByLabelText('项目筛选')).toHaveValue('beta')
  await user.click(await screen.findByTestId('ops-item-beta-42'))
  expect(await screen.findByLabelText('需求讨论输入框')).toBeInTheDocument()
  expect(screen.getByLabelText('选择项目')).toHaveValue('beta')
})

it.each([200, 503])('does not offer a composer when no project can be selected (%i)', async (status) => {
  localStorage.setItem('cv-workbench-project', 'removed')
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => jsonResponse({ projects: [] }, status)),
  )
  render(<App />)
  expect(await screen.findByRole('alert')).toHaveTextContent(status === 200 ? '暂无可用项目' : '读取项目失败')
  expect(screen.queryByLabelText('需求描述')).toBeNull()
})

it('falls back from the root to the first directory project when the remembered one is gone', async () => {
  // The remembered selection is not an address (#1135): the root lands on
  // the first current project instead of demanding an explicit choice.
  localStorage.setItem('cv-workbench-project', 'removed')
  const user = userEvent.setup()
  setup()
  await waitFor(() => expect(screen.getByLabelText('选择项目')).toHaveValue('alpha'))
  expect(screen.queryByRole('alert')).toBeNull()
  expect(window.location.pathname).toBe('/projects/alpha')
  await user.type(screen.getByLabelText('需求描述'), '直接新建')
  expect(await screen.findByText('在 alpha 新建需求')).toBeVisible()
})

it('requires re-entry when an explicit link names a project the directory dropped', async () => {
  localStorage.setItem('cv-workbench-project', 'removed')
  window.history.replaceState(null, '', '/projects/removed')
  const user = userEvent.setup()
  setup()
  expect(await screen.findByRole('alert')).toHaveTextContent('原项目已不可用')
  expect(screen.queryByLabelText('需求描述')).toBeNull()
  expect(window.location.pathname).toBe('/projects/removed')
  await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
  expect(await screen.findByText('在 beta 新建需求')).toBeVisible()
})

it('clears the previous target while opening another conversation and rejects a mismatched project', async () => {
  const { delay } = setup()
  const user = userEvent.setup()
  let release!: (r: Response) => void
  delay(
    new Promise((r) => {
      release = r
    }),
  )
  await user.click(await screen.findByRole('button', { name: /#42 alpha 的任务/ }))
  expect(screen.queryByLabelText('需求描述')).toBeNull()
  await act(async () => release(jsonResponse(makeConv({ id: 'alpha', project: 'beta', issue_id: '42' }))))
  expect(await screen.findByRole('alert')).toHaveTextContent('会话与当前项目不匹配')
  expect(screen.queryByLabelText('需求讨论输入框')).toBeNull()
})

it('switches the visible list to the new project and identifies the opened issue in the main panel', async () => {
  const user = userEvent.setup()
  setup()
  await user.click(await screen.findByRole('button', { name: '工单列表' }))
  expect(await screen.findByTestId('ops-item-alpha-42')).toBeVisible()
  await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
  await user.click(await screen.findByTestId('ops-item-beta-42'))
  expect(await screen.findByRole('heading', { name: '#42 beta 的任务' })).toBeVisible()
  expect(screen.queryByText(/alpha 的任务/)).toBeNull()
})
