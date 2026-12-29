import { describe, expect, it, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import EnvBlockCard from './EnvBlockCard'
import { ApiError } from '../api/client'
import type { EnvBlock } from '../api/types'

// Issue #1027: the original issue page's environment-block card. It must
// separate a real network error from a proved missing tool, state required
// vs actual conditions (auto-provisionable tools never ask for manual
// configuration), show the affected stage/commands, and offer the in-place
// re-verify through the existing POST /api/actions pipeline — one request
// per click, unknown outcomes never read as success, and stale bindings
// refuse as a conflict without re-dispatching.

function block(partial: Partial<EnvBlock> = {}): EnvBlock {
  return {
    stage: 'claim',
    kind: 'missing',
    detail: '构建工具版本不满足要求',
    conditions: [
      { tool: 'go', required: '>= 1.22', actual: '1.21.5' },
      { tool: 'node-cache', required: '已验证下载', auto_provisionable: true },
    ],
    commands: [{ stage: 'checks', argv: ['go', 'build', './...'], note: '构建失败' }],
    recoverable: true,
    reverify: { action: 'env_reverify', expected_status: 'dev', expected_wait_id: 'wait-1' },
    updated_at: '2026-02-11T08:00:00Z',
    ...partial,
  }
}

const POST = '/api/actions'

function actionsCalls(mock: ReturnType<typeof vi.fn>): { body: Record<string, unknown>; init: RequestInit }[] {
  return mock.mock.calls
    .filter(([path]) => path === POST)
    .map(([path, init]) => ({ path: path as string, body: JSON.parse(String(init?.body)), init: init as RequestInit }))
}

async function renderCard(props: Partial<Parameters<typeof EnvBlockCard>[0]> = {}) {
  const onRecheck = vi.fn()
  render(<EnvBlockCard project="demo" issue="42" block={props.block ?? block()} onRecheck={props.onRecheck ?? onRecheck} />)
  return { onRecheck }
}

describe('EnvBlockCard (#1027)', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('renders stage, kind, required/actual conditions and affected commands', () => {
    renderCard()
    expect(screen.getByTestId('env-block-stage')).toHaveTextContent('领取 / 开发')
    expect(screen.getByText('环境阻塞 · 缺少工具或依赖')).toBeTruthy()
    expect(screen.getByTestId('env-block-conditions')).toHaveTextContent('go：需要 >= 1.22，实际 1.21.5')
    expect(screen.getByTestId('env-block-commands')).toHaveTextContent('go build ./...')
  })

  it('auto-provisionable conditions never ask for manual configuration', () => {
    renderCard()
    expect(screen.getByTestId('env-block-conditions')).toHaveTextContent('node-cache：机器会自动准备，无需手动配置')
  })

  it('distinguishes a real network error from missing tools', () => {
    renderCard({ block: block({ kind: 'network_error', conditions: [] }) })
    expect(screen.getByText('环境阻塞 · 网络错误')).toBeTruthy()
    renderCard({ block: block({ kind: 'runner_offline', conditions: [] }) })
    expect(screen.getAllByText('环境阻塞 · Runner 暂不在线')[0]).toBeTruthy()
    renderCard({ block: block({ kind: 'unknown_condition', conditions: [] }) })
    expect(screen.getAllByText('环境阻塞 · 条件未知')[0]).toBeTruthy()
    renderCard({ block: block({ kind: 'platform_mismatch', conditions: [] }) })
    expect(screen.getAllByText('环境阻塞 · 平台不匹配')[0]).toBeTruthy()
  })

  it('renders the platform-verify sub-block with target, candidates, command and untested reason', () => {
    renderCard({
      block: block({
        stage: 'verify',
        conditions: [],
        commands: [],
        verify: {
          platform: 'linux/arm64',
          candidates: ['runner-a', 'runner-b'],
          commands: [{ stage: 'verify', argv: ['make', 'verify'] }],
          untested_reason: '无候选机器声明该平台',
          outcome: 'unavailable',
        },
      }),
    })
    const verify = screen.getByTestId('env-block-verify')
    expect(verify).toHaveTextContent('目标平台：linux/arm64')
    expect(verify).toHaveTextContent('候选：runner-a、runner-b')
    expect(verify).toHaveTextContent('未验证原因：无候选机器声明该平台')
    expect(screen.getByTestId('env-block-verify-outcome')).toHaveTextContent('暂无可匹配的 Runner')
  })

  it('posts one env_reverify action per click with the pinned binding, then re-reads the real status', async () => {
    const user = userEvent.setup()
    const post = vi.fn((_path: string, _init?: RequestInit) =>
      Promise.resolve(new Response(JSON.stringify({ accepted: true, state: 'dispatched' }), { status: 200, headers: { 'Content-Type': 'application/json' } })),
    )
    vi.stubGlobal('fetch', post)
    const { onRecheck } = await renderCard()
    await user.click(screen.getByTestId('env-block-reverify'))
    await waitFor(() => expect(onRecheck).toHaveBeenCalledTimes(1), { timeout: 5000 })
    const calls = actionsCalls(post)
    expect(calls).toHaveLength(1)
    expect(calls[0].body).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'env_reverify',
      expected_status: 'dev',
      expected_wait_id: 'wait-1',
    })
    expect(String(calls[0].body.request_id)).not.toBe('')
  })

  it('omits absent bindings and carries the verify-scope record binding when offered', async () => {
    const user = userEvent.setup()
    const post = vi.fn(() =>
      Promise.resolve(new Response(JSON.stringify({ accepted: true, state: 'dispatched' }), { status: 200, headers: { 'Content-Type': 'application/json' } })),
    )
    vi.stubGlobal('fetch', post)
    renderCard({
      block: block({
        stage: 'verify',
        reverify: { action: 'env_reverify', verify_request_id: 'vr-9' },
      }),
    })
    await user.click(screen.getByTestId('env-block-reverify'))
    await waitFor(() => expect(actionsCalls(post)).toHaveLength(1), { timeout: 5000 })
    const body = actionsCalls(post)[0].body
    expect(body.action).toBe('env_reverify')
    expect(body.verify_request_id).toBe('vr-9')
    expect('expected_status' in body).toBe(false)
    expect('expected_wait_id' in body).toBe(false)
  })

  it('never issues a second request while one is in flight', async () => {
    const user = userEvent.setup()
    let release: (() => void) | null = null as (() => void) | null
    const post = vi.fn((_path: string, _init?: RequestInit) =>
      new Promise<Response>((resolve) => {
        release = () => resolve(new Response(JSON.stringify({ accepted: true, state: 'dispatched' }), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      }),
    )
    vi.stubGlobal('fetch', post)
    await renderCard()
    const button = screen.getByTestId('env-block-reverify')
    await user.click(button)
    await user.click(button)
    await user.click(button)
    expect(actionsCalls(post)).toHaveLength(1)
    expect(button).toHaveAttribute('disabled')
    release?.()
    await waitFor(() => expect(screen.getByTestId('env-block-reverify')).not.toHaveAttribute('disabled'), { timeout: 5000 })
  })

  it('shows no success on timeout and offers a read-only recheck only', async () => {
    const user = userEvent.setup()
    const onRecheck = vi.fn()
    const post = vi.fn(() => Promise.reject(new ApiError(0, '请求超时，请检查网络后重试')))
    vi.stubGlobal('fetch', post)
    render(<EnvBlockCard project="demo" issue="42" block={block()} onRecheck={onRecheck} />)
    await user.click(screen.getByTestId('env-block-reverify'))
    const error = await waitFor(() => screen.getByTestId('env-block-error'), { timeout: 5000 })
    expect(error).toHaveTextContent('复查结果未知')
    expect(screen.queryByTestId('env-block-notice')).toBeNull()
    expect(onRecheck).not.toHaveBeenCalled()
    // The read-only recheck is the only next step; no automatic republish.
    await user.click(screen.getByTestId('env-block-recheck'))
    expect(onRecheck).toHaveBeenCalledTimes(1)
    expect(actionsCalls(post)).toHaveLength(1)
  })

  it('renders a stale binding as a definite conflict, without dispatching again', async () => {
    const user = userEvent.setup()
    const onRecheck = vi.fn()
    const post = vi.fn(() =>
      Promise.resolve(new Response('{"error":"conflict"}', { status: 409, headers: { 'Content-Type': 'application/json' } })),
    )
    vi.stubGlobal('fetch', post)
    render(<EnvBlockCard project="demo" issue="42" block={block()} onRecheck={onRecheck} />)
    await user.click(screen.getByTestId('env-block-reverify'))
    await waitFor(() => expect(screen.getByTestId('env-block-error')).toHaveTextContent('状态冲突'), { timeout: 5000 })
    expect(screen.queryByTestId('env-block-notice')).toBeNull()
    expect(onRecheck).toHaveBeenCalledTimes(1)
  })

  it('reports an unchanged condition without a repeat download notice', async () => {
    const user = userEvent.setup()
    const onRecheck = vi.fn()
    const post = vi.fn(() =>
      Promise.resolve(new Response(JSON.stringify({ accepted: true, state: 'unchanged' }), { status: 200, headers: { 'Content-Type': 'application/json' } })),
    )
    vi.stubGlobal('fetch', post)
    render(<EnvBlockCard project="demo" issue="42" block={block()} onRecheck={onRecheck} />)
    await user.click(screen.getByTestId('env-block-reverify'))
    await waitFor(() => expect(screen.getByTestId('env-block-notice')).toHaveTextContent('条件未变化'), { timeout: 5000 })
    expect(onRecheck).toHaveBeenCalledTimes(1)
  })

  it('never reads an unaccepted settlement as success', async () => {
    const user = userEvent.setup()
    const post = vi.fn(() =>
      Promise.resolve(new Response(JSON.stringify({ accepted: false, detail: '等待中已出现新租约' }), { status: 200, headers: { 'Content-Type': 'application/json' } })),
    )
    vi.stubGlobal('fetch', post)
    await renderCard()
    await user.click(screen.getByTestId('env-block-reverify'))
    await waitFor(() => expect(screen.getByTestId('env-block-error')).toHaveTextContent('复查未执行：等待中已出现新租约'), { timeout: 5000 })
    expect(screen.queryByTestId('env-block-notice')).toBeNull()
  })

  it('renders no re-verify affordance when the Server attached no offer', () => {
    renderCard({ block: block({ reverify: undefined }) })
    expect(screen.queryByTestId('env-block-reverify')).toBeNull()
  })

  it('ignores a reverify offer with a foreign action name', () => {
    renderCard({ block: block({ reverify: { action: 'mystery' } }) })
    expect(screen.queryByTestId('env-block-reverify')).toBeNull()
  })
})
