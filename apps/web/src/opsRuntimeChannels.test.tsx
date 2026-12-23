import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import OpsRuntime from './components/ops/OpsRuntime'
import { RUNTIME_SUBVIEWS } from './components/ops/contracts'
import { jsonResponse } from './test/helpers'

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

async function channelCards(channels: unknown) {
  vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({ runners: [], teams: [], projects: [], channels })))
  render(<OpsRuntime
    projects={[]} project="" onOpenIssue={() => {}} onProjectChange={() => {}}
    page={RUNTIME_SUBVIEWS[3]}
  />)
  return screen.findAllByTestId('runtime-channel')
}

it('a disconnected Feishu socket leaves observed Intake outcomes visible', async () => {
  const [intake, feishu] = await channelCards({
    intake: { state: 'ok', at: '2026-12-20T00:00:00Z' },
    feishu: { state: 'disconnected' },
  })
  expect(intake).toHaveTextContent('最近调用')
  expect(intake).toHaveTextContent('正常')
  expect(feishu).toHaveTextContent('长连接已断开')
  expect(feishu).toHaveTextContent('飞书长连接接收受影响')
  expect(feishu).not.toHaveTextContent('最近状态时间')
})

it('Intake failure affects new discussion and leaves existing issues available', async () => {
  const [intake, feishu] = await channelCards({
    intake: { state: 'error' },
    feishu: { state: 'webhook' },
  })
  expect(intake).toHaveTextContent('新需求讨论可能受影响')
  expect(screen.getByText('已有工单仍可在项目工作台处理。')).toBeVisible()
  expect(feishu).toHaveTextContent('Webhook')
  expect(feishu).toHaveTextContent('未提供连通性观测')
  expect(screen.queryByText(/延迟|连接组数/)).not.toBeInTheDocument()
})

it('an absent channel is unreported while a malformed timestamp preserves known state', async () => {
  const [intake, feishu] = await channelCards({ feishu: { state: 'connected', at: 'invalid' } })
  expect(intake).toHaveTextContent('未收到状态')
  expect(feishu).toHaveTextContent('长连接已连接')
  expect(feishu).not.toHaveTextContent('invalid')
  expect(feishu).not.toHaveTextContent('未收到状态')
  expect(screen.getByRole('alert')).toHaveTextContent('GET /api/status 部分状态不可用')
  expect(screen.getAllByText('飞书状态时间格式异常')).toHaveLength(1)
})
