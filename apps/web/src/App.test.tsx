import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, projectsResponse } from './test/helpers'

// The shell from #626 keeps its two halves; issue #1135 makes the address
// bar the single authority: the shell boots on the loaded URL, the workbench
// stub resolves the root landing, and every entry switch is a URL route.
// All API reads are mocked here and the workspace is stubbed (its own
// contract is covered by wave A's tests).

vi.mock('./components/Workspace', async () => ({ default: (await import('./test/workspaceStub')).default }))

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  window.history.replaceState({}, '', '/')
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
    // The workbench stub resolves the root landing: the URL lands on the
    // resolved project's semantic address without polluting the back stack.
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo'))
    expect(screen.getByTestId('ws-route')).toHaveTextContent('"page":"home"')
  })

  it('switches to the ops area and back through URL routes', async () => {
    stubFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    expect(window.location.pathname).toBe('/system/overview')
    expect(screen.getByLabelText('运维与观察')).toBeInTheDocument()
    expect(screen.getByTestId('workspace').parentElement).toHaveAttribute('hidden')
    await user.click(screen.getByRole('tab', { name: '工作台' }))
    expect(window.location.pathname).toBe('/projects/demo')
    expect(screen.getByTestId('workspace').parentElement).not.toHaveAttribute('hidden')
  })
})
