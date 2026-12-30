import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, within } from '@testing-library/react'
import OpsArea from './components/ops/OpsArea'
import { jsonResponse } from './test/helpers'

// Issue #1064: Runner capability display through the real console route
// (OpsArea → Runner 与 Team → GET /api/status?project_tasks=1). Online
// Runners show platform, observed model logins and Intake state; unknown
// with a fixed reason is distinct from absent/legacy unknown, unavailable
// is definitive, malformed payloads degrade locally with a bounded warning,
// and offline/contact-unknown cards never present history as live availability.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function runner(id: string, patch: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id,
    name: id,
    capacity: 2,
    active: 0,
    version: 'dev',
    started_at: '2026-12-20T00:00:00Z',
    last_seen: '2026-12-20T00:05:00Z',
    online: true,
    ...patch,
  }
}

function statusWith(runners: Record<string, unknown>[]): Record<string, unknown> {
  return {
    runners,
    teams: [],
    projects: [],
    project_tasks: [],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
    audit_preservation: { complete: true, pending: 0 },
  }
}

async function renderRunnerRoute(status: Record<string, unknown>) {
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse({ projects: [], version: 'dev' })
    if (path === '/api/status?project_tasks=1') {
      expect(init?.cache).toBe('no-store')
      return jsonResponse(status)
    }
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  render(
    <OpsArea
      onOpenIssue={() => {}}
      scope={{ project: '', page: 'runner-team' }}
    />,
  )
  await screen.findAllByTestId('runtime-runner')
  return fetchMock
}

function runnerCard(id: string): HTMLElement {
  const card = screen
    .getAllByTestId('runtime-runner')
    .find(el => within(el).queryAllByText(id).length > 0)
  if (!card) throw new Error(`missing runner card ${id}`)
  return card
}

describe('Runner capability display on the console route (#1064)', () => {
  it('shows online platform, observed logins and Intake, keeping unknown+reason distinct from legacy unknown', async () => {
    const fetchMock = await renderRunnerRoute(statusWith([
      runner('runner-linux', {
        capabilities: {
          platform: { goos: 'linux', goarch: 'amd64' },
          model_logins: [
            { id: 'openai', state: 'ready' },
            { id: 'anthropic', state: 'unknown', reason: 'probe-failed' },
            { id: 'zhipu', state: 'unavailable' },
          ],
          intake: { state: 'unknown', reason: 'probe-unsupported' },
        },
      }),
      runner('runner-empty', {
        capabilities: {
          platform: { goos: 'darwin', goarch: 'arm64' },
          model_logins: [],
          intake: { state: 'ready' },
        },
      }),
      runner('runner-old'),
      runner('runner-partial', {
        capabilities: { platform: { goos: 'linux', goarch: 'arm64' } },
      }),
    ]))

    expect(fetchMock).toHaveBeenCalledWith(
      '/api/status?project_tasks=1',
      expect.objectContaining({ cache: 'no-store' }),
    )

    const linux = runnerCard('runner-linux')
    expect(linux).toHaveTextContent('能力状态（本次在线上报）')
    expect(linux).toHaveTextContent('平台：linux/amd64')
    expect(linux).toHaveTextContent(
      '模型登录：openai：可用 · anthropic：未知（探测失败） · zhipu：不可用',
    )
    expect(linux).toHaveTextContent('Intake：未知（该 Runner 无法观测）')
    expect(linux).not.toHaveTextContent('能力状态未上报')
    // Issue #1084 follow-up: compact per-probe health chips on the card.
    expect(linux).toHaveTextContent('探针健康')
    expect(linux).toHaveTextContent('openai 可用')
    expect(linux).toHaveTextContent('anthropic 未知（探测失败）')
    expect(linux).toHaveTextContent('zhipu 不可用')
    expect(linux).toHaveTextContent('Intake 未知（该 Runner 无法观测）')

    const empty = runnerCard('runner-empty')
    expect(empty).toHaveTextContent('平台：darwin/arm64')
    expect(empty).toHaveTextContent('模型登录：无（已观测）')
    expect(empty).toHaveTextContent('Intake：可用')

    const old = runnerCard('runner-old')
    expect(old).toHaveTextContent('能力状态未上报（旧版 Runner 或 Server）')
    expect(old).toHaveTextContent('探针健康')
    expect(old).toHaveTextContent('探针状态未上报')
    expect(old).toHaveTextContent('平台：未知')
    expect(old).toHaveTextContent('模型登录：未知')
    expect(old).toHaveTextContent('Intake：未知')
    expect(old).not.toHaveTextContent('不可用')

    const partial = runnerCard('runner-partial')
    expect(partial).toHaveTextContent('平台：linux/arm64')
    expect(partial).toHaveTextContent('探针健康')
    expect(partial).toHaveTextContent('本次上报未包含探针状态')
    expect(partial).toHaveTextContent('模型登录：未知')
    expect(partial).toHaveTextContent('Intake：未知')
    expect(partial).not.toHaveTextContent('能力状态未上报')

    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('never presents offline or contact-unknown history as live availability', async () => {
    await renderRunnerRoute(statusWith([
      runner('runner-offline-history', {
        online: false,
        capabilities: {
          platform: { goos: 'linux', goarch: 'amd64' },
          model_logins: [{ id: 'openai', state: 'ready' }],
          intake: { state: 'unavailable' },
        },
      }),
      runner('runner-offline-empty', { online: false }),
      runner('runner-contact-unknown', {
        online: undefined,
        capabilities: {
          platform: { goos: 'darwin', goarch: 'arm64' },
          model_logins: [{ id: 'anthropic', state: 'unknown', reason: 'probe-failed' }],
          intake: { state: 'ready' },
        },
      }),
    ]))

    const history = runnerCard('runner-offline-history')
    expect(history).toHaveTextContent('能力状态 · 最近一次上报（历史，不代表当前实时可用）')
    expect(history).toHaveTextContent(
      'Runner 当前离线，以下仅为最近一次上报的历史记录，不代表当前实时可用。',
    )
    expect(history).toHaveTextContent('平台：linux/amd64')
    expect(history).toHaveTextContent('模型登录：openai：最近上报可用')
    expect(history).toHaveTextContent('Intake：最近上报不可用')
    // Issue #1084 follow-up: the same chips are shown but flagged as
    // last-reported history, not live availability.
    expect(history).toHaveTextContent('最近上报 · 历史，不代表当前可用')
    expect(history).toHaveTextContent('openai 可用')
    expect(history).toHaveTextContent('Intake 不可用')
    expect(history).not.toHaveTextContent('能力状态（本次在线上报）')
    expect(history).not.toHaveTextContent('openai：可用')

    const offlineEmpty = runnerCard('runner-offline-empty')
    expect(offlineEmpty).toHaveTextContent('最近一次上报（历史，不代表当前实时可用）')
    expect(offlineEmpty).toHaveTextContent(
      'Runner 当前离线且未上报能力状态：平台、模型登录与 Intake 状态未知。',
    )
    expect(offlineEmpty).toHaveTextContent('探针健康')
    expect(offlineEmpty).toHaveTextContent('离线 · 探针状态未知')
    expect(offlineEmpty).not.toHaveTextContent('最近上报可用')

    const contactUnknown = runnerCard('runner-contact-unknown')
    expect(contactUnknown).toHaveTextContent(
      '能力状态 · 最近一次上报（联系状态未上报，不代表当前实时可用）',
    )
    expect(contactUnknown).toHaveTextContent(
      'Runner 当前联系状态未上报，以下仅为最近一次上报的历史记录，不代表当前实时可用。',
    )
    expect(contactUnknown).toHaveTextContent('模型登录：anthropic：最近上报未知（探测失败）')
    expect(contactUnknown).toHaveTextContent('Intake：最近上报可用')
    expect(contactUnknown).toHaveTextContent('最近上报 · 历史，不代表当前可用')
    expect(contactUnknown).toHaveTextContent('anthropic 未知（探测失败）')
    expect(contactUnknown).toHaveTextContent('Intake 可用')
    expect(contactUnknown).not.toHaveTextContent('能力状态（本次在线上报）')

    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('shows the optional entries block with platform-verify as local isolated-command startup only', async () => {
    const fetchMock = await renderRunnerRoute(statusWith([
      runner('runner-entries', {
        capabilities: {
          platform: { goos: 'linux', goarch: 'amd64' },
          entries: [
            { id: 'platform-verify', state: 'ready' },
          ],
        },
      }),
      runner('runner-entries-probe-failed', {
        capabilities: {
          entries: [
            { id: 'platform-verify', state: 'unknown', reason: 'probe-failed' },
          ],
        },
      }),
      runner('runner-entries-empty', {
        capabilities: { entries: [] },
      }),
      runner('runner-entries-malformed', {
        capabilities: {
          entries: [
            { id: 'intake', state: 'ready' },
            { id: 'platform-verify', state: 'ready' },
            { id: 'platform-verify', state: 'unavailable' },
            { id: 'evil', state: 'ready' },
            { id: 'platform-verify', state: 'unknown' },
          ],
        },
      }),
    ]))

    expect(fetchMock).toHaveBeenCalled()

    const ok = runnerCard('runner-entries')
    expect(ok).toHaveTextContent('附加入口：平台核验命令启动：可用')
    // Issue #1084 follow-up: the entry probe also appears as a chip.
    expect(ok).toHaveTextContent('平台核验命令启动 可用')

    const probeFailed = runnerCard('runner-entries-probe-failed')
    expect(probeFailed).toHaveTextContent('附加入口：平台核验命令启动：未知（探测失败）')

    const empty = runnerCard('runner-entries-empty')
    expect(empty).toHaveTextContent('附加入口：无（已观测）')

    // intake never travels inside entries; duplicates, unknown ids and
    // state/reason violations are all rejected, keeping only the valid
    // first platform-verify observation.
    const malformed = runnerCard('runner-entries-malformed')
    expect(malformed).toHaveTextContent('附加入口：平台核验命令启动：可用')
    expect(malformed).not.toHaveTextContent('evil')
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('runner-entries-malformed')
    expect(alert).toHaveTextContent('入口能力')
  })

  it('labels offline entry history as last-reported, not live availability', async () => {
    await renderRunnerRoute(statusWith([
      runner('runner-offline-entries', {
        online: false,
        capabilities: {
          entries: [{ id: 'platform-verify', state: 'ready' }],
        },
      }),
    ]))

    const card = runnerCard('runner-offline-entries')
    expect(card).toHaveTextContent('附加入口：平台核验命令启动：最近上报可用')
    expect(card).not.toHaveTextContent('能力状态（本次在线上报）')
  })

  it('degrades malformed capability payloads to unknown with bounded local warnings and no leaked fields', async () => {
    await renderRunnerRoute(statusWith([
      runner('runner-mixed', {
        capabilities: {
          platform: { goos: 'Linux', goarch: 'amd64' },
          model_logins: [
            { id: 'openai', state: 'ready', reason: 'probe-failed' },
            { id: 'anthropic', state: 'unknown' },
            { id: 'evil', state: 'ready' },
            { id: 'zhipu', state: 'ready' },
            { id: 'zhipu', state: 'unavailable' },
          ],
          intake: { state: 'unknown', reason: 'free text from host' },
          token: 'CV_SERVER_TOKEN=secret',
          path: '/home/private/user',
        },
      }),
      runner('runner-all-bad', {
        capabilities: {
          model_logins: [{ id: 'evil', state: 'ready' }],
          intake: { state: 'ready', reason: 'probe-unsupported' },
        },
      }),
      runner('runner-not-object', { capabilities: 'not-an-object' }),
    ]))

    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('runner-mixed')
    expect(alert).toHaveTextContent('平台能力、模型登录能力、Intake 能力')
    expect(alert).toHaveTextContent('runner-all-bad')
    expect(alert).toHaveTextContent('runner-not-object')
    expect(alert).toHaveTextContent('能力状态')

    const mixed = runnerCard('runner-mixed')
    expect(mixed).toHaveTextContent('平台：未知')
    expect(mixed).toHaveTextContent('模型登录：zhipu：可用')
    expect(mixed).toHaveTextContent('Intake：未知')
    expect(mixed).not.toHaveTextContent('openai')
    expect(mixed).not.toHaveTextContent('anthropic')
    expect(mixed).not.toHaveTextContent('evil')
    expect(mixed).not.toHaveTextContent('secret')
    expect(mixed).not.toHaveTextContent('/home/private')

    const allBad = runnerCard('runner-all-bad')
    expect(allBad).toHaveTextContent('模型登录：未知')
    expect(allBad).not.toHaveTextContent('无（已观测）')
    expect(allBad).toHaveTextContent('Intake：未知')

    const notObject = runnerCard('runner-not-object')
    expect(notObject).toHaveTextContent('平台：未知')
    expect(notObject).toHaveTextContent('模型登录：未知')
    expect(notObject).toHaveTextContent('Intake：未知')
    expect(notObject).not.toHaveTextContent('能力状态未上报')
  })
})
