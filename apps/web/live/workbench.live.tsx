import { transferableAbortController } from 'node:util'
import { expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from '../src/App'

// All product requests reach the real HTTP handler. Only the Team's
// claim/start/ask/finish calls are driven by the Go fixture.
it('answers a paused ticket and a live question from the workbench', async () => {
  const origin = process.env.WORKBENCH_SERVER!
  const realFetch = globalThis.fetch
  const lost = process.env.WORKBENCH_LOSS === 'true'
  let dropNext = false
  const ids: string[] = []
  const posts: string[] = []
  const failures: string[] = []
  const user = userEvent.setup()
  const timeout = { timeout: 8000 }
  let offsets = 0
  vi.stubGlobal('fetch', async (path: string, init: RequestInit = {}) => {
    if (init.method === 'POST') {
      posts.push(path)
      ids.push(JSON.parse(String(init.body)).request_id)
    }
    const headers = new Headers(init.headers)
    headers.set('Authorization', 'Basic ' + btoa('admin:pw'))
    try {
      // Bridge jsdom's signal to the native signal required by Node fetch.
      const controller = transferableAbortController()
      init.signal?.addEventListener('abort', () => controller.abort(init.signal?.reason), { once: true })
      const res = await realFetch(origin + path, { ...init, headers, signal: controller.signal })
      if (!res.ok) throw Error(path + ' ' + res.status + ' ' + await res.text())
      if (dropNext && init.method === 'POST') {
        dropNext = false
        await res.arrayBuffer()
        // The Server committed successfully but the browser got no response.
        return Promise.reject(new TypeError('connection lost'))
      }
      if (!path.startsWith('/api/conversations/') || init.method === 'POST') return res
      // Keep the instant, but represent confirmation in a different
      // zone from the conversation, regardless of the machine's TZ.
      const data = await res.json()
      for (const receipt of Object.values(data.confirms ?? {}) as { at: string }[]) {
        const west = receipt.at.endsWith('+08:00')
        const shifted = Date.parse(receipt.at) + (west ? -7 : 8) * 3600000
        receipt.at = new Date(shifted).toISOString().replace('Z', west ? '-07:00' : '+08:00')
        offsets++
      }
      return Response.json(data)
    } catch (err) {
      failures.push(String(err))
      throw err
    }
  })
  const advance = async (step: string) => {
    const res = await realFetch(origin + '/fixture/' + step, { method: 'POST' })
    if (!res.ok) throw Error(step + ': ' + await res.text())
  }
  const timeline = (after?: string) => {
    const divider = screen.getAllByTestId('issue-divider')
    expect(divider).toHaveLength(1)
    expect(divider[0]).toHaveTextContent(/已创建 Issue #/)
    const chat = within(screen.getByRole('region', { name: '对话' }))
    const before = chat.getByText('请支持分页')
    expect(before.compareDocumentPosition(divider[0]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    if (after) {
      const message = chat.getByText(after)
      expect(divider[0].compareDocumentPosition(message) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    }
  }
  const reopen = async () => {
    await user.click(await screen.findByRole('button', { name: /分页导出/ }, timeout))
    await screen.findByLabelText('开发对话输入框', {}, timeout)
  }
  try {
    let app = render(<App />)
    const projects = await screen.findByLabelText('选择项目', {}, timeout)
    await user.selectOptions(projects, await within(projects).findByRole('option', { name: 'example' }, timeout))
    await user.type(screen.getByLabelText('需求描述'), '请支持分页')
    await user.keyboard('{Control>}{Enter}{/Control}')
    await user.click(await screen.findByRole('button', { name: '确认建单' }, timeout))
    await screen.findByLabelText('开发对话输入框', {}, timeout)
    timeline()
    expect(offsets).toBeGreaterThan(0)
    expect(posts).toEqual(['/api/conversations/talk', '/api/conversations/confirm'])

    for (const [step, question, answer, endpoint] of [
      ['pause', '需要哪种格式？', '导出 CSV', '/api/actions'],
      ['ask', '每页多少条？', '每页五十条', '/api/conversations/talk'],
    ]) {
      app.unmount()
      await advance(step)
      app = render(<App />)
      await reopen()
      const waiting = await screen.findByTestId('decision-waiting', {}, timeout)
      expect(waiting).toHaveTextContent('等待你的答复')
      // A paused result carries the question in item.detail. A live
      // question is a Lead comment, fetched separately from /api/items.
      if (step === 'pause') expect(waiting).toHaveTextContent(question)
      else await waitFor(() => timeline(question), timeout)
      posts.length = ids.length = 0
      dropNext = lost
      await user.type(screen.getByLabelText('开发对话输入框'), answer)
      expect(screen.getByLabelText('开发对话输入框')).toHaveValue(answer)
      await user.click(screen.getByRole('button', { name: '发送' }))
      if (lost) {
        await screen.findByRole('alert', {}, timeout)
        expect(dropNext).toBe(false)
        expect(screen.getByLabelText('开发对话输入框')).toHaveValue(answer)
        expect(ids[0]).toBeTruthy()
        await user.click(screen.getByRole('button', { name: '发送' }))
      }
      await waitFor(() => {
        expect(screen.queryByRole('alert')).toBeNull()
        expect(screen.queryByTestId('decision-waiting')).toBeNull()
        timeline(answer)
      }, timeout)
      expect(posts).toEqual(lost ? [endpoint, endpoint] : [endpoint])
      if (lost) expect(ids[1]).toBe(ids[0])
      app.unmount()
      app = render(<App />)
      await reopen()
      await waitFor(() => timeline(answer), timeout)
      if (step === 'ask') timeline(question)
      expect(screen.queryByTestId('decision-waiting')).toBeNull()
    }
    expect(failures).toEqual([])
  } finally {
    if (failures.length) console.error(failures)
    vi.unstubAllGlobals()
  }
})
