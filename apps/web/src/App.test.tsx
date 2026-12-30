import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, projectsResponse } from './test/helpers'

// The shell from #626 keeps its two views; the workspace view now mounts
// the real workbench from #627. All API reads are mocked here.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function stubFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path.startsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.startsWith('/api/conversations')) return jsonResponse({ conversations: [] })
      if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
      throw new Error('unexpected fetch: ' + path)
    }),
  )
}

describe('App shell', () => {
  it('renders the logo and the five navigation entries', async () => {
    stubFetch()
    render(<App />)
    expect(screen.getByRole('img', { name: 'ClickVibe 标志' })).toBeInTheDocument()
    for (const entry of ['工作台', 'Runner 与 Team', '留言板', '团队与规范', '系统与管理']) {
      expect(screen.getByRole('tab', { name: entry })).toBeInTheDocument()
    }
    // The workspace boots: the starter page is the default landing.
    expect(await screen.findByRole('button', { name: /新建需求/ })).toBeInTheDocument()
  })

  it('switches to the ops placeholder and back', async () => {
    stubFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    expect(screen.getByLabelText('运维与观察')).toBeInTheDocument()
    expect(screen.queryByRole('complementary', { name: '会话列表' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('tab', { name: '工作台' }))
    expect(screen.getByLabelText('会话列表')).toBeInTheDocument()
  })
})
