import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import RunnerManagement from './components/ops/RunnerManagement'
import { jsonResponse } from './test/helpers'

// Issue #1088: Runner 探针与路径配置 management UI over the shipped #1082
// contract. Covers model tier editing (CLI -> model with online-capability
// counts), probe/sandbox details, path add/remove/retest, offline/timeout
// and 422 failure paths, and retention of the last valid state on read/write
// failures.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function fullCLICaps(models: Record<string, string[]>) {
  const tools = ['codex', 'claude', 'pi'].map((name) => ({
    name,
    state: 'available',
    version: `${name}-1.0.0`,
    auth: { state: 'configured' },
    sandbox: { state: 'available' },
  }))
  return {
    platform: { goos: 'linux', goarch: 'amd64' },
    cli_tools: tools,
    model_catalog: Object.entries(models).map(([cli, list]) => ({ cli, models: list })),
  }
}

function runner(id: string, patch: Record<string, unknown> = {}) {
  return {
    id,
    name: id,
    capacity: 2,
    active: 0,
    version: 'dev',
    started_at: '2026-12-20T00:00:00Z',
    last_seen: '2026-12-20T00:05:00Z',
    online: true,
    paths_support: 'paths-v1',
    ...patch,
  }
}

function statusWith(runners: Record<string, unknown>[]) {
  return {
    runners,
    teams: [],
    projects: [],
    project_tasks: [],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
    audit_preservation: { complete: true, pending: 0 },
  }
}

function emptyPaths(id: string, online = true, pathsSupport = online) {
  return {
    runner_id: id,
    online,
    paths_support: pathsSupport,
    revision: 0,
    paths: [],
  }
}

function modelConfig(patch: Record<string, unknown> = {}) {
  return { global: null, projects: {}, runners: {}, ...patch }
}

interface PutCall {
  path: string
  body: unknown
}

function installFetch(options: {
  status: () => unknown | Promise<unknown>
  models: () => unknown | Promise<unknown>
  paths: (id: string) => unknown | Promise<unknown>
  onPut?: (path: string, body: unknown) => Response | Promise<Response>
  onDelete?: (path: string) => Response | Promise<Response>
}) {
  const puts: PutCall[] = []
  const deletes: string[] = []
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    expect(init?.cache).toBe('no-store')
    if (method === 'GET') {
      if (path === '/api/status') return jsonResponse(await options.status())
      if (path === '/api/models/config') return jsonResponse(await options.models())
      const m = /^\/api\/runners\/paths\/(.+)$/.exec(path)
      if (m) return jsonResponse(await options.paths(decodeURIComponent(m[1])))
      throw new Error('unexpected GET ' + path)
    }
    const body =
      typeof init?.body === 'string' && init.body ? JSON.parse(init.body) : undefined
    if (method === 'PUT') {
      puts.push({ path, body })
      if (!options.onPut) throw new Error('unexpected PUT ' + path)
      return options.onPut(path, body)
    }
    if (method === 'DELETE') {
      deletes.push(path)
      if (!options.onDelete) throw new Error('unexpected DELETE ' + path)
      return options.onDelete(path)
    }
    throw new Error('unexpected ' + method + ' ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return { fetchMock, puts, deletes }
}

function cardFor(id: string): HTMLElement {
  const card = screen
    .getAllByTestId('management-runner')
    .find((el) => el.getAttribute('data-runner-id') === id)
  if (!card) throw new Error('missing runner card ' + id)
  return card
}

function optionTexts(select: HTMLSelectElement): string[] {
  return Array.from(select.options).map((option) => option.textContent ?? '')
}

const capable = () =>
  runner('runner-a', {
    capabilities: fullCLICaps({ codex: ['gpt-x', 'gpt-y'], claude: ['claude-x'] }),
  })

describe('RunnerManagement #1088', () => {
  it('loads model config, Runner probes, sandbox self-check and pushed paths from the #1082 endpoints', async () => {
    const { fetchMock } = installFetch({
      status: () =>
        statusWith([
          capable(),
          runner('runner-b', {
            capabilities: {
              platform: { goos: 'darwin', goarch: 'arm64' },
              cli_tools: [
                {
                  name: 'codex',
                  state: 'available',
                  version: '0.180.0',
                  auth: { state: 'configured' },
                  sandbox: { state: 'unavailable', reason: 'sandbox-refused' },
                },
              ],
              model_catalog: [{ cli: 'codex', models: ['gpt-x'] }],
            },
          }),
          runner('runner-old', { capabilities: { platform: { goos: 'linux', goarch: 'arm64' } } }),
        ]),
      models: () =>
        modelConfig({
          global: { cli: 'codex', model: 'gpt-x' },
          runners: { 'runner-a': { cli: 'codex', model: 'gpt-x' } },
        }),
      paths: (id) =>
        id === 'runner-a'
          ? {
              runner_id: 'runner-a',
              online: true,
              paths_support: true,
              revision: 2,
              paths: [{ kind: 'toolchain', index: 0, path: '/opt/tools/bin' }],
              last_report: {
                revision: 2,
                current: true,
                at: '2026-12-20T00:06:00Z',
                results: [
                  {
                    kind: 'toolchain',
                    index: 0,
                    state: 'available',
                    tools: [{ name: 'go', version: '1.24.2' }],
                  },
                ],
              },
            }
          : emptyPaths(id),
    })

    render(<RunnerManagement />)
    await screen.findAllByTestId('management-runner')
    await waitFor(() =>
      expect(within(cardFor('runner-a')).getByTestId('path-row')).toHaveTextContent('/opt/tools/bin'),
    )

    const requested = fetchMock.mock.calls.map(([path]) => String(path))
    expect(requested).toContain('/api/status')
    expect(requested).toContain('/api/models/config')
    expect(requested).toContain('/api/runners/paths/runner-a')
    expect(requested).toContain('/api/runners/paths/runner-b')
    expect(requested).toContain('/api/runners/paths/runner-old')

    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')
    const globalCli = screen.getByTestId('global-cli') as HTMLSelectElement
    expect(optionTexts(globalCli)).toContain('codex（1/3 台在线 Runner 可用）')
    expect(globalCli).toHaveValue('codex')
    const globalModel = screen.getByTestId('global-model') as HTMLSelectElement
    expect(optionTexts(globalModel)).toContain('gpt-x（1/3 台在线 Runner 可用）')
    expect(optionTexts(globalModel)).toContain('gpt-y（1/3 台在线 Runner 可用）')

    const a = cardFor('runner-a')
    expect(a).toHaveTextContent('linux/amd64')
    expect(a).toHaveTextContent('生效模型：Runner 默认模型：codex → gpt-x')
    expect(within(a).getByTestId('runner-model-ok')).toBeInTheDocument()
    expect(within(a).getByTestId('cli-probe-codex')).toHaveTextContent('可用')
    expect(within(a).getByTestId('cli-probe-codex')).toHaveTextContent('认证：已配置')
    expect(within(a).getByTestId('cli-probe-codex')).toHaveTextContent('沙箱自检：可用')
    expect(within(a).getByTestId('cli-probe-codex')).toHaveTextContent('gpt-x、gpt-y')
    const pathRow = within(a).getByTestId('path-row')
    expect(pathRow).toHaveTextContent('开发工具 PATH')
    expect(pathRow).toHaveTextContent('可用：go 1.24.2')

    const b = cardFor('runner-b')
    expect(within(b).getByTestId('cli-probe-codex')).toHaveTextContent('沙箱自检：不可用（沙箱拒绝启动）')
    expect(within(b).getByTestId('runner-model-mismatch')).toHaveTextContent('codex 沙箱自检未通过')
    // Top mismatch warning names the failing runners without inventing availability.
    const top = screen.getByTestId('global-model-mismatch')
    expect(top).toHaveTextContent('1/3 台可用')
    expect(top).toHaveTextContent('runner-b')
    expect(top).toHaveTextContent('runner-old')
    expect(top).toHaveTextContent('未上报 AI CLI 探针')

    const old = cardFor('runner-old')
    expect(within(old).getByTestId('management-runner-probes')).toHaveTextContent('AI CLI 探针未上报')
    expect(within(old).getByTestId('runner-model-unknown')).toHaveTextContent('能力未知')
    expect(screen.getByTestId('management-capability-unknown')).toHaveTextContent(
      '有 1 台在线 Runner 未上报 AI CLI 探针',
    )
    expect(screen.getAllByTestId('management-runner-probes')).toHaveLength(3)
  })

  it('saves global and Runner defaults via CLI -> model payloads and clears them with DELETE', async () => {
    const { puts, deletes } = installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: (id) => emptyPaths(id),
      onPut: () => jsonResponse({ ok: true, matched_runners: ['runner-a'] }),
      onDelete: () => jsonResponse({ ok: true, matched_runners: ['runner-a'] }),
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    await screen.findByTestId('management-runner')
    await waitFor(() => expect(screen.getByTestId('global-saved')).toHaveTextContent('未设置'))

    await user.selectOptions(screen.getByTestId('global-cli'), 'codex')
    await user.selectOptions(screen.getByTestId('global-model'), 'gpt-x')
    await user.click(screen.getByTestId('global-save'))
    await waitFor(() =>
      expect(screen.getByTestId('global-model-feedback')).toHaveTextContent('已保存全局兜底模型'),
    )
    expect(puts[0]).toEqual({
      path: '/api/models/config/global',
      body: { model: { cli: 'codex', model: 'gpt-x' } },
    })
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')
    expect(screen.getByTestId('global-model-feedback')).toHaveTextContent('匹配在线 Runner：runner-a')

    const card = cardFor('runner-a')
    await user.selectOptions(within(card).getByLabelText('runner-a Agent CLI'), 'claude')
    await user.selectOptions(within(card).getByLabelText('runner-a 模型'), 'claude-x')
    await user.click(within(card).getByTestId('runner-a-save'))
    await waitFor(() =>
      expect(within(card).getByTestId('runner-a-saved')).toHaveTextContent('claude → claude-x'),
    )
    expect(puts[1]).toEqual({
      path: '/api/models/config/runner/runner-a',
      body: { model: { cli: 'claude', model: 'claude-x' } },
    })
    expect(within(card).getByTestId('runner-model-feedback')).toHaveTextContent(
      '已保存 Runner runner-a 的默认模型',
    )

    await user.click(screen.getByTestId('global-clear'))
    await waitFor(() => expect(screen.getByTestId('global-saved')).toHaveTextContent('未设置'))
    expect(deletes).toContain('/api/models/config/global')

    const updatedCard = cardFor('runner-a')
    await user.click(within(updatedCard).getByTestId('runner-a-clear'))
    await waitFor(() =>
      expect(within(updatedCard).getByTestId('runner-a-saved')).toHaveTextContent('未设置'),
    )
    expect(deletes).toContain('/api/models/config/runner/runner-a')
  })

  it('keeps the last valid model config on 422 capability failure and on timeout', async () => {
    let mode: '422' | 'timeout' = '422'
    installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig({ global: { cli: 'codex', model: 'gpt-x' } }),
      paths: (id) => emptyPaths(id),
      onPut: () => {
        if (mode === 'timeout') {
          throw new DOMException('The operation timed out.', 'TimeoutError')
        }
        return jsonResponse(
          {
            error: '全局兜底模型没有可满足它的在线 Runner',
            runners: [
              {
                runner: 'runner-a',
                state: 'unavailable',
                reason: 'CLI codex 不可用（not-found）',
              },
            ],
          },
          422,
        )
      },
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    await screen.findByTestId('management-runner')
    await waitFor(() =>
      expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x'),
    )

    await user.selectOptions(screen.getByTestId('global-model'), 'gpt-y')
    await user.click(screen.getByTestId('global-save'))
    const rejected = await screen.findByTestId('global-model-feedback')
    expect(rejected).toHaveTextContent('保存被拒绝（能力校验未通过）')
    expect(rejected).toHaveTextContent('全局兜底模型没有可满足它的在线 Runner')
    expect(rejected).toHaveTextContent('runner-a')
    expect(rejected).toHaveTextContent('CLI codex 不可用（not-found）')
    // Saved state is untouched; the failed draft is not promoted to current.
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')

    mode = 'timeout'
    await user.click(screen.getByTestId('global-save'))
    await waitFor(() =>
      expect(screen.getByTestId('global-model-feedback')).toHaveTextContent('保存结果未知'),
    )
    expect(screen.getByTestId('global-model-feedback')).toHaveTextContent('请求超时')
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')
  })

  it('adds, retests and removes custom paths with full-replacement PUTs and real probe results', async () => {
    let phase = 0
    const { puts } = installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => ({
        runner_id: 'runner-a',
        online: true,
        paths_support: true,
        revision: 1,
        paths: [{ kind: 'toolchain', index: 0, path: '/opt/tools/bin' }],
        last_report: {
          revision: 1,
          current: true,
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
          ],
        },
      }),
      onPut: () => {
        phase += 1
        if (phase === 1) {
          return jsonResponse({
            runner_id: 'runner-a',
            revision: 2,
            status: 'probed',
            results: [
              { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
              { kind: 'cli', index: 0, state: 'unavailable', reason: 'path-invalid' },
            ],
          })
        }
        if (phase === 2) {
          return jsonResponse({
            runner_id: 'runner-a',
            revision: 3,
            status: 'probed',
            results: [
              { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
            ],
          })
        }
        if (phase === 3) {
          return jsonResponse({
            runner_id: 'runner-a',
            revision: 4,
            status: 'probed',
            results: [
              { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
            ],
          })
        }
        return jsonResponse({ runner_id: 'runner-a', revision: 5, status: 'probed' })
      },
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    await screen.findAllByTestId('path-row')
    const card = cardFor('runner-a')

    await user.selectOptions(within(card).getByTestId('path-kind'), 'cli')
    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '/bad/pi' } })
    await user.click(within(card).getByTestId('path-add'))

    await waitFor(() => expect(within(card).getAllByTestId('path-row')).toHaveLength(2))
    expect(puts[0]).toEqual({
      path: '/api/runners/paths/runner-a',
      body: {
        paths: [
          { kind: 'toolchain', path: '/opt/tools/bin' },
          { kind: 'cli', path: '/bad/pi' },
        ],
      },
    })
    const rows = within(card).getAllByTestId('path-row')
    expect(rows[0]).toHaveTextContent('可用：go 1.24.2')
    expect(rows[1]).toHaveTextContent('AI CLI 路径')
    expect(rows[1]).toHaveTextContent('/bad/pi')
    expect(rows[1]).toHaveTextContent('不可用：路径无效或不存在')
    expect(within(card).getByTestId('path-feedback')).toHaveTextContent('探测完成（修订 2）')
    expect(within(card).getByTestId('path-input')).toHaveValue('')

    await user.click(within(rows[1]).getByTestId('path-remove'))
    await waitFor(() => expect(within(card).getAllByTestId('path-row')).toHaveLength(1))
    expect(puts[1]).toEqual({
      path: '/api/runners/paths/runner-a',
      body: { paths: [{ kind: 'toolchain', path: '/opt/tools/bin' }] },
    })

    await user.click(within(card).getByTestId('path-retest'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-feedback')).toHaveTextContent('探测完成（修订 4）'),
    )
    expect(puts[2]).toEqual({
      path: '/api/runners/paths/runner-a',
      body: { paths: [{ kind: 'toolchain', path: '/opt/tools/bin' }] },
    })

    await user.click(within(card).getByTestId('path-remove'))
    await waitFor(() =>
      expect(within(card).queryAllByTestId('path-row')).toHaveLength(0),
    )
    expect(puts[3]).toEqual({
      path: '/api/runners/paths/runner-a',
      body: { paths: [] },
    })
    expect(within(card).getByTestId('path-feedback')).toHaveTextContent('已清除全部自定义路径（修订 5）')
  })

  it('offline save reports saved-vs-pending without presenting old results as current', async () => {
    const { puts } = installFetch({
      status: () => statusWith([runner('runner-offline', { online: false })]),
      models: () => modelConfig(),
      paths: () => ({
        runner_id: 'runner-offline',
        online: false,
        paths_support: false,
        revision: 1,
        paths: [{ kind: 'toolchain', index: 0, path: '/old/bin' }],
        last_report: {
          revision: 1,
          current: false,
          at: '2026-12-19T00:00:00Z',
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.23' }] },
          ],
        },
      }),
      onPut: () =>
        jsonResponse({
          runner_id: 'runner-offline',
          revision: 2,
          status: 'offline',
          diagnostic: 'Runner 离线：配置已保存，待其上线后通过路径心跳下发并探测',
        }),
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    await screen.findByTestId('management-runner')
    await screen.findByTestId('path-row')
    const card = cardFor('runner-offline')

    expect(within(card).getByTestId('path-offline-note')).toHaveTextContent('Runner 离线：当前无法立即重测')
    expect(within(card).getAllByTestId('path-result')[0]).toHaveTextContent('当前修订尚无重测结果（未知）')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('不代表当前配置已探测')
    const retest = within(card).getByTestId('path-retest') as HTMLButtonElement
    expect(retest).toBeDisabled()
    expect(retest).toHaveTextContent('立即重测（离线不可用）')
    expect(within(card).getByTestId('path-add')).toHaveTextContent('保存路径（离线待探测）')

    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '/new/bin' } })
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-feedback')).toHaveTextContent('配置已保存（修订 2）'),
    )
    expect(puts[0].body).toEqual({
      paths: [
        { kind: 'toolchain', path: '/old/bin' },
        { kind: 'toolchain', path: '/new/bin' },
      ],
    })
    const feedback = within(card).getByTestId('path-feedback')
    expect(feedback).toHaveTextContent('未执行重测')
    expect(feedback).toHaveTextContent('待其上线后通过路径心跳下发并探测')
    expect(within(card).getAllByTestId('path-row')).toHaveLength(2)
    // The old available observation stays labeled history, never current.
    expect(within(card).getAllByTestId('path-result')[0]).toHaveTextContent('当前修订尚无重测结果（未知）')
    expect(within(card).getAllByTestId('path-result')[0]).not.toHaveTextContent('可用')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('修订 1')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('当前修订 2')
  })

  it('timeout save keeps saved paths with a pending diagnostic and no current probe results', async () => {
    installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => ({
        runner_id: 'runner-a',
        online: true,
        paths_support: true,
        revision: 7,
        paths: [{ kind: 'toolchain', index: 0, path: '/opt/tools/bin' }],
        last_report: {
          revision: 7,
          current: true,
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
          ],
        },
      }),
      onPut: () =>
        jsonResponse({
          runner_id: 'runner-a',
          revision: 8,
          status: 'timeout',
          diagnostic: '重测超时：未在等待窗口内收到匹配修订的重测结果，配置已保存',
        }),
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    const card = await screen.findByTestId('management-runner')
    await within(card).findAllByTestId('path-row')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('可用：go 1.24.2')

    await user.click(within(card).getByTestId('path-retest'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-feedback')).toHaveTextContent('重测超时'),
    )
    expect(within(card).getByTestId('path-feedback')).toHaveTextContent('配置已保存（修订 8）')
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/opt/tools/bin')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('当前修订尚无重测结果（未知）')
    expect(within(card).getByTestId('path-result')).not.toHaveTextContent('可用：go 1.24.2')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('修订 7')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('当前修订 8')
  })

  it('rejects an invalid path (422) while retaining the existing paths and results', async () => {
    installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => ({
        runner_id: 'runner-a',
        online: true,
        paths_support: true,
        revision: 3,
        paths: [{ kind: 'toolchain', index: 0, path: '/good/bin' }],
        last_report: {
          revision: 3,
          current: true,
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
          ],
        },
      }),
      onPut: () =>
        jsonResponse({ error: 'invalid path: control character in path' }, 422),
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    const card = await screen.findByTestId('management-runner')
    await within(card).findByTestId('path-row')
    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '/bad\u0001/bin' } })
    await user.click(within(card).getByTestId('path-add'))

    const error = await within(card).findByTestId('path-error')
    expect(error).toHaveTextContent('路径保存被拒绝：invalid path: control character in path')
    expect(error).toHaveTextContent('配置未修改，保留上次有效状态')
    expect(within(card).getAllByTestId('path-row')).toHaveLength(1)
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/good/bin')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('可用：go 1.24.2')
    // The rejected input stays so it can be corrected.
    expect(within(card).getByTestId('path-input')).toHaveValue('/bad\u0001/bin')
  })

  it('retains the last valid model, Runner and path state across read failures with stale diagnostics', async () => {
    let failModels = false
    let failPaths = false
    let failStatus = false
    installFetch({
      status: () => {
        if (failStatus) return Promise.reject(new Error('status down'))
        return statusWith([capable()])
      },
      models: () => {
        if (failModels) return Promise.reject(new Error('models down'))
        return modelConfig({ global: { cli: 'codex', model: 'gpt-x' } })
      },
      paths: () => {
        if (failPaths) return jsonResponse({ error: 'down' }, 500)
        return {
          runner_id: 'runner-a',
          online: true,
          paths_support: true,
          revision: 1,
          paths: [{ kind: 'toolchain', index: 0, path: '/opt/tools/bin' }],
        }
      },
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    await screen.findByTestId('management-runner')
    await waitFor(() =>
      expect(within(cardFor('runner-a')).getByTestId('path-row')).toHaveTextContent('/opt/tools/bin'),
    )
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')

    failModels = true
    failPaths = true
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() =>
      expect(screen.getByTestId('management-models-error')).toHaveTextContent('模型配置读取失败'),
    )
    expect(screen.getByTestId('management-models-error')).toHaveTextContent('保留上次成功读取的模型配置')
    // Last valid model state and Runner/path state remain visible.
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')
    const card = cardFor('runner-a')
    await waitFor(() =>
      expect(within(card).getByTestId('path-stale-notice')).toHaveTextContent('沿用上次有效读取结果'),
    )
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/opt/tools/bin')

    failStatus = true
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() =>
      expect(screen.getByTestId('management-status-error')).toHaveTextContent('Runner 状态读取失败'),
    )
    expect(screen.getByTestId('management-status-error')).toHaveTextContent('保留上次成功读取的 Runner 状态')
    expect(screen.getAllByTestId('management-runner')).toHaveLength(1)
    expect(within(cardFor('runner-a')).getByTestId('path-row')).toHaveTextContent('/opt/tools/bin')
  })

  it('ignores a stale lower-revision read, downgrades a fresh authoritative report-less same-revision read, and never lets either erase the saved paths', async () => {
    let reads = 0
    installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => {
        reads += 1
        if (reads === 1 || reads >= 3) {
          return {
            runner_id: 'runner-a',
            online: true,
            paths_support: true,
            revision: 2,
            paths: [{ kind: 'toolchain', index: 0, path: '/current/bin' }],
            ...(reads === 1
              ? {
                  last_report: {
                    revision: 2,
                    current: true,
                    results: [
                      {
                        kind: 'toolchain',
                        index: 0,
                        state: 'available',
                        tools: [{ name: 'go', version: '1.24.2' }],
                      },
                    ],
                  },
                }
              : {}),
          }
        }
        return {
          runner_id: 'runner-a',
          online: true,
          paths_support: true,
          revision: 1,
          paths: [{ kind: 'toolchain', index: 0, path: '/older/bin' }],
          last_report: {
            revision: 1,
            current: true,
            results: [
              {
                kind: 'toolchain',
                index: 0,
                state: 'available',
                tools: [{ name: 'go', version: '1.20' }],
              },
            ],
          },
        }
      },
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    const card = await screen.findByTestId('management-runner')
    await within(card).findByTestId('path-row')
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/current/bin')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('可用：go 1.24.2')

    // Stale revision 1 read must not overwrite the newer saved revision 2.
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(reads).toBe(2))
    await waitFor(() =>
      expect(within(card).getByTestId('management-paths')).toHaveTextContent('修订：2'),
    )
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/current/bin')
    expect(within(card).getByTestId('path-row')).not.toHaveTextContent('/older/bin')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('可用：go 1.24.2')

    // A fresh (non-overlapping, thus authoritative) same-revision read
    // without the report is an authoritative absence after a restart: the
    // previously confirmed result is no longer presented as current, but the
    // saved paths and its history note are kept.
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(reads).toBe(3))
    await waitFor(() =>
      expect(within(card).getByTestId('path-result')).toHaveTextContent(
        '当前修订尚无重测结果（未知）',
      ),
    )
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/current/bin')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('修订 2')
  })

  it('applies a later authoritative same-revision read that reports current=false after a restart, but keeps an overlapping read from clobbering a newer write', async () => {
    const currentRead = () => ({
      runner_id: 'runner-a',
      online: true,
      paths_support: true,
      revision: 2,
      paths: [{ kind: 'toolchain', index: 0, path: '/current/bin' }],
      last_report: {
        revision: 2,
        current: true,
        at: '2026-12-20T00:06:00Z',
        results: [
          { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
        ],
      },
    })
    const staleAfterRestartRead = () => ({
      runner_id: 'runner-a',
      online: false,
      paths_support: true,
      revision: 2,
      paths: [{ kind: 'toolchain', index: 0, path: '/current/bin' }],
      last_report: {
        revision: 2,
        current: false,
        at: '2026-12-19T00:06:00Z',
        results: [
          { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
        ],
      },
    })
    // Deferred control so an overlapping read can be held open across a write.
    const gate: { release: ((value: unknown) => void) | null } = { release: null }
    const releaseGate = (value: unknown) => gate.release?.(value)
    let holdNextRead = false
    let readMode: 'current' | 'stale-after-restart' | 'overlapping-old' = 'current'
    const { puts } = installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => {
        if (holdNextRead) {
          holdNextRead = false
          return new Promise((resolve) => {
            gate.release = (value: unknown) => resolve(jsonResponse(value))
          })
        }
        if (readMode === 'current') return currentRead()
        if (readMode === 'stale-after-restart') return staleAfterRestartRead()
        return {
          runner_id: 'runner-a',
          online: true,
          paths_support: true,
          revision: 2,
          paths: [{ kind: 'toolchain', index: 0, path: '/stale-in-flight/bin' }],
          last_report: { revision: 2, current: false, results: [] },
        }
      },
      onPut: (_path, body) =>
        jsonResponse({
          runner_id: 'runner-a',
          revision: 3,
          status: 'probed',
          results: (
            (body as { paths: { kind: string }[] }).paths
          ).map((entry) => ({
            kind: entry.kind,
            index: (body as { paths: { kind: string }[] }).paths
              .filter((e) => e.kind === entry.kind)
              .findIndex((e) => e === entry),
            state: 'available',
            tools: [{ name: entry.kind === 'cli' ? 'pi' : 'go', version: entry.kind === 'cli' ? '1.0' : '1.24.2' }],
          })),
        }),
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    const card = await screen.findByTestId('management-runner')
    await within(card).findByTestId('path-row')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('可用：go 1.24.2')

    // Confirmed bug fix: a later authoritative GET at the same revision with
    // last_report.current=false (server restart / Runner offline window) must
    // be respected — history is retained but no longer shown as current.
    readMode = 'stale-after-restart'
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-result')).not.toHaveTextContent('可用：go 1.24.2'),
    )
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/current/bin')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('当前修订尚无重测结果（未知）')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('修订 2')
    expect(within(card).getByTestId('path-history-note')).toHaveTextContent('当前修订 2')

    // A genuinely overlapping read (started before a write completes) at the
    // same revision cannot overwrite the write's newer saved result. The save
    // flow works while the Runner is offline (save without retest).
    holdNextRead = true
    await user.click(screen.getByTestId('management-refresh'))
    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '/new/cli' } })
    await user.selectOptions(within(card).getByTestId('path-kind'), 'cli')
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-feedback')).toHaveTextContent('探测完成（修订 3）'),
    )
    releaseGate({
      runner_id: 'runner-a',
      online: true,
      paths_support: true,
      revision: 2,
      paths: [{ kind: 'toolchain', index: 0, path: '/stale-in-flight/bin' }],
      last_report: { revision: 2, current: false, results: [] },
    })
    await waitFor(() =>
      expect(within(card).getAllByTestId('path-row')[0]).toHaveTextContent('/current/bin'),
    )
    expect(within(card).getAllByTestId('path-row')).toHaveLength(2)
    expect(within(card).getAllByTestId('path-row')[0]).not.toHaveTextContent('/stale-in-flight/bin')
    expect(within(card).getAllByTestId('path-row')[0]).toHaveTextContent('可用：go 1.24.2')

    // Same revision, no report at all, and the read genuinely overlaps the
    // write (started before it completed): old evidence, so the write's
    // confirmed current result must survive untouched.
    gate.release = null
    holdNextRead = true
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(gate.release).not.toBeNull())
    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '/extra/bin' } })
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() => expect(puts.length).toBe(2))
    releaseGate({
      runner_id: 'runner-a',
      online: true,
      paths_support: true,
      revision: 3,
      paths: [{ kind: 'toolchain', index: 0, path: '/stale-in-flight/bin' }],
    })
    await waitFor(() =>
      expect(within(card).getAllByTestId('path-row')[0]).toHaveTextContent('/current/bin'),
    )
    expect(within(card).getAllByTestId('path-row')[0]).toHaveTextContent('可用：go 1.24.2')
    expect(within(card).getAllByTestId('path-row')).toHaveLength(3)
  })

  it('never submits a [redacted] placeholder path back to the server and refuses the whole full-replacement save with a clear diagnostic', async () => {
    const { puts } = installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => ({
        runner_id: 'runner-a',
        online: true,
        paths_support: true,
        revision: 4,
        paths: [
          { kind: 'toolchain', index: 0, path: '/opt/tools/bin' },
          { kind: 'cli', index: 0, path: '[redacted]' },
        ],
      }),
      onPut: () =>
        jsonResponse({
          runner_id: 'runner-a',
          revision: 5,
          status: 'probed',
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
          ],
        }),
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    const card = await screen.findByTestId('management-runner')
    const rows = await within(card).findAllByTestId('path-row')
    expect(rows[1]).toHaveTextContent('[redacted]')
    expect(rows[1]).toHaveTextContent('已脱敏')
    // Redacted entry shows no probe result as if it were a normal path.
    expect(within(rows[1]).getByTestId('path-result')).toHaveTextContent('当前修订尚无重测结果（未知）')

    // Retest (full replacement containing the redacted entry) is blocked
    // client-side: no PUT is issued and a clear diagnostic is surfaced.
    await user.click(within(card).getByTestId('path-retest'))
    const error = await within(card).findByTestId('path-error')
    expect(error).toHaveTextContent('保存未执行')
    expect(error).toHaveTextContent('[redacted]')
    expect(error).toHaveTextContent('请刷新读取配置')
    expect(puts).toHaveLength(0)

    // Typing the placeholder literally is refused the same way.
    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '[redacted]' } })
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-error')).toHaveTextContent('保存未执行'),
    )
    expect(puts).toHaveLength(0)

    // Removing the redacted entry itself is permitted (its full replacement
    // contains no redacted path), letting the user escape the blocked state.
    const freshRows = within(card).getAllByTestId('path-row')
    const rmBtn = within(freshRows[1]).getByTestId('path-remove') as HTMLButtonElement
    fireEvent.click(rmBtn)
    await waitFor(() =>
      expect(within(card).getByTestId('path-feedback')).toHaveTextContent('探测完成（修订 5）'),
    )
    expect(puts).toHaveLength(1)
    expect(puts[0]).toEqual({
      path: '/api/runners/paths/runner-a',
      body: { paths: [{ kind: 'toolchain', path: '/opt/tools/bin' }] },
    })
  })

  it('reports unknown path-save outcomes without implying rollback or blind retry and guides to the refresh workflow', async () => {
    let failPut = true
    const { puts } = installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => ({
        runner_id: 'runner-a',
        online: true,
        paths_support: true,
        revision: 1,
        paths: [{ kind: 'toolchain', index: 0, path: '/good/bin' }],
        last_report: {
          revision: 1,
          current: true,
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
          ],
        },
      }),
      onPut: () => {
        if (failPut) return Promise.reject(new TypeError('Failed to fetch'))
        return jsonResponse({
          runner_id: 'runner-a',
          revision: 2,
          status: 'probed',
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
            { kind: 'toolchain', index: 1, state: 'available', tools: [{ name: 'node', version: '22' }] },
          ],
        })
      },
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    const card = await screen.findByTestId('management-runner')
    await within(card).findByTestId('path-row')
    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '/next/bin' } })
    await user.click(within(card).getByTestId('path-add'))

    const error = await within(card).findByTestId('path-error')
    expect(error).toHaveTextContent('保存/重测结果未知')
    expect(error).toHaveTextContent('页面保留上次有效配置与探测结果')
    expect(error).toHaveTextContent('请刷新确认后再决定是否重试')
    // No rollback language, and the previous state remains visible untouched.
    expect(error).not.toHaveTextContent('已回滚')
    expect(within(card).getByTestId('path-row')).toHaveTextContent('/good/bin')
    expect(within(card).getByTestId('path-result')).toHaveTextContent('可用：go 1.24.2')
    // Nothing was silently retried: exactly one PUT happened for one click.
    await waitFor(() => expect(within(card).getByTestId('path-add')).toBeEnabled())
    failPut = false
    // Until a successful authoritative read confirms the server state, a
    // further full replacement is refused client-side without any PUT.
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-error')).toHaveTextContent('保存未执行'),
    )
    expect(within(card).getByTestId('path-error')).toHaveTextContent('结果未知')
    expect(within(card).getByTestId('path-error')).toHaveTextContent('刷新成功后才能再次保存')
    expect(puts).toHaveLength(1)

    // A successful refresh is the authority: it clears the block and the
    // confirmed state, after which the save goes through normally.
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(within(card).queryByTestId('path-error')).toBeNull())
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-feedback')).toHaveTextContent('探测完成（修订 2）'),
    )
    expect(puts).toHaveLength(2)
  })

  it('a models read that began before a successful save cannot undo the saved tier (global and per-Runner)', async () => {
    const gate: { release: ((value: unknown) => void) | null } = { release: null }
    const releaseGate = (value: unknown) => { gate.release?.(value); gate.release = null }
    let holdNextRead = false
    installFetch({
      status: () => statusWith([capable()]),
      models: () => {
        if (holdNextRead) {
          holdNextRead = false
          return new Promise((resolve) => {
            gate.release = (value: unknown) => resolve(jsonResponse(value))
          })
        }
        return modelConfig()
      },
      paths: (id) => emptyPaths(id),
      onPut: () => jsonResponse({ ok: true, matched_runners: ['runner-a'] }),
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    await screen.findByTestId('management-runner')
    await waitFor(() => expect(screen.getByTestId('global-saved')).toHaveTextContent('未设置'))

    // Hold a models GET open, then save the global tier while it is in flight.
    holdNextRead = true
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(gate.release).not.toBeNull())
    await user.selectOptions(screen.getByTestId('global-cli'), 'codex')
    await user.selectOptions(screen.getByTestId('global-model'), 'gpt-x')
    await user.click(screen.getByTestId('global-save'))
    await waitFor(() =>
      expect(screen.getByTestId('global-model-feedback')).toHaveTextContent('已保存全局兜底模型'),
    )
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')

    // The delayed GET still reports the pre-save config: it must not undo
    // the saved global tier.
    releaseGate(modelConfig())
    await waitFor(() => expect(gate.release).toBeNull())
    expect(screen.queryByTestId('management-models-error')).toBeNull()
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')

    // Same overlap for a per-Runner default: the old GET cannot clear it.
    gate.release = null
    holdNextRead = true
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(gate.release).not.toBeNull())
    const card = cardFor('runner-a')
    await user.selectOptions(within(card).getByLabelText('runner-a Agent CLI'), 'claude')
    await user.selectOptions(within(card).getByLabelText('runner-a 模型'), 'claude-x')
    await user.click(within(card).getByTestId('runner-a-save'))
    await waitFor(() =>
      expect(within(card).getByTestId('runner-model-feedback')).toHaveTextContent(
        '已保存 Runner runner-a 的默认模型',
      ),
    )
    expect(within(card).getByTestId('runner-a-saved')).toHaveTextContent('claude → claude-x')

    releaseGate(
      modelConfig({ global: { cli: 'codex', model: 'gpt-x' } }),
    )
    await waitFor(() => expect(gate.release).toBeNull())
    expect(screen.getByTestId('global-saved')).toHaveTextContent('codex → gpt-x')
    expect(within(cardFor('runner-a')).getByTestId('runner-a-saved')).toHaveTextContent(
      'claude → claude-x',
    )
  })

  it('a deferred path read begun before a failed (unknown-outcome) PUT cannot unlock saving; a fresh successful read does', async () => {
    const gate: { release: ((value: unknown) => void) | null } = { release: null }
    const releaseGate = (value: unknown) => { gate.release?.(value); gate.release = null }
    let holdNextRead = false
    let failPut = true
    installFetch({
      status: () => statusWith([capable()]),
      models: () => modelConfig(),
      paths: () => {
        if (holdNextRead) {
          holdNextRead = false
          return new Promise((resolve) => {
            gate.release = (value: unknown) => resolve(jsonResponse(value))
          })
        }
        return {
          runner_id: 'runner-a',
          online: true,
          paths_support: true,
          revision: 1,
          paths: [{ kind: 'toolchain', index: 0, path: '/good/bin' }],
          last_report: {
            revision: 1,
            current: true,
            results: [
              {
                kind: 'toolchain',
                index: 0,
                state: 'available',
                tools: [{ name: 'go', version: '1.24.2' }],
              },
            ],
          },
        }
      },
      onPut: () => {
        if (failPut) return Promise.reject(new TypeError('Failed to fetch'))
        return jsonResponse({
          runner_id: 'runner-a',
          revision: 2,
          status: 'probed',
          results: [
            { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
            { kind: 'toolchain', index: 1, state: 'available', tools: [{ name: 'node', version: '22' }] },
          ],
        })
      },
    })
    const user = userEvent.setup()
    render(<RunnerManagement />)
    const card = await screen.findByTestId('management-runner')
    await within(card).findByTestId('path-row')

    // Begin a read, then let an unknown-outcome PUT complete while it hangs.
    holdNextRead = true
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(gate.release).not.toBeNull())
    fireEvent.change(within(card).getByTestId('path-input'), { target: { value: '/next/bin' } })
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-error')).toHaveTextContent('保存/重测结果未知'),
    )

    // The read that began before the failed PUT resolves afterwards. It is
    // older evidence: it must not clear the unknown-write safety gate.
    releaseGate({
      runner_id: 'runner-a',
      online: true,
      paths_support: true,
      revision: 1,
      paths: [{ kind: 'toolchain', index: 0, path: '/good/bin' }],
      last_report: {
        revision: 1,
        current: true,
        results: [
          { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
        ],
      },
    })
    await waitFor(() => expect(gate.release).toBeNull())
    // Saving is still blocked: the gate survives the stale read.
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-error')).toHaveTextContent('保存未执行'),
    )
    expect(within(card).getByTestId('path-error')).toHaveTextContent('结果未知')
    expect(within(card).getByTestId('path-error')).toHaveTextContent('刷新成功后才能再次保存')

    // A fresh successful read (started after the unknown write) reconciles
    // the state and unlocks saving.
    failPut = false
    await user.click(screen.getByTestId('management-refresh'))
    await waitFor(() => expect(within(card).queryByTestId('path-error')).toBeNull())
    await user.click(within(card).getByTestId('path-add'))
    await waitFor(() =>
      expect(within(card).getByTestId('path-feedback')).toHaveTextContent('探测完成（修订 2）'),
    )
  })

  it('shows an explicit unknown state instead of "unset" when the initial model read fails', async () => {
    installFetch({
      status: () => statusWith([capable()]),
      models: () => Promise.reject(new Error('models down')),
      paths: (id) => emptyPaths(id),
    })
    render(<RunnerManagement />)
    await screen.findByTestId('management-runner')
    const error = await screen.findByTestId('management-models-error')
    expect(error).toHaveTextContent('模型配置读取失败（GET /api/models/config）')
    expect(screen.getByTestId('global-model-section')).toHaveTextContent('当前已保存状态未知，不能视为未设置')
    expect(screen.queryByTestId('global-saved')).toBeNull()
  })
})

describe('RunnerManagement #1132 runtime-missing', () => {
  it('shows 不可用（缺少运行依赖） with one shared hint per CLI, keeps legacy sandbox-refused wording and degrades unknown reasons without echoing them', async () => {
    installFetch({
      status: () =>
        statusWith([
          runner('runner-rt', {
            capabilities: {
              platform: { goos: 'linux', goarch: 'amd64' },
              cli_tools: [
                {
                  name: 'codex',
                  state: 'unavailable',
                  reason: 'runtime-missing',
                  version: 'codex-1.0.0',
                  auth: { state: 'configured' },
                  sandbox: { state: 'unavailable', reason: 'runtime-missing' },
                },
              ],
              model_catalog: [{ cli: 'codex', models: ['gpt-x'] }],
            },
          }),
          runner('runner-sb', {
            capabilities: {
              platform: { goos: 'linux', goarch: 'amd64' },
              cli_tools: [
                {
                  name: 'codex',
                  state: 'unavailable',
                  reason: 'sandbox-refused',
                  auth: { state: 'configured' },
                  sandbox: { state: 'unavailable', reason: 'sandbox-refused' },
                },
              ],
              model_catalog: [{ cli: 'codex', models: ['gpt-x'] }],
            },
          }),
          runner('runner-unknown', {
            capabilities: {
              platform: { goos: 'linux', goarch: 'amd64' },
              cli_tools: [
                {
                  name: 'claude',
                  state: 'unavailable',
                  reason: 'future-reason',
                  auth: { state: 'configured' },
                  sandbox: { state: 'unavailable', reason: 'future-reason' },
                },
                {
                  name: 'pi',
                  state: 'available',
                  version: 'pi-1.0.0',
                  auth: { state: 'configured' },
                  sandbox: { state: 'available' },
                },
              ],
              model_catalog: [{ cli: 'claude', models: [] }],
            },
          }),
        ]),
      models: () => modelConfig(),
      paths: (id) => emptyPaths(id),
    })

    render(<RunnerManagement />)
    await screen.findAllByTestId('management-runner')

    // runtime-missing: fixed reason name, one deduplicated hint per CLI even
    // when the tool and its sandbox both carry the reason, no negotiation
    // marker anywhere.
    const rt = cardFor('runner-rt')
    expect(within(rt).getByTestId('cli-probe-codex')).toHaveTextContent('不可用（缺少运行依赖）')
    expect(within(rt).getAllByTestId('cli-runtime-hint-codex')).toHaveLength(1)
    expect(within(rt).getByTestId('cli-runtime-hint-codex')).toHaveTextContent(
      '检查此 CLI 所需的运行时（例如 Node.js）是否已安装',
    )
    expect(rt).not.toHaveTextContent('runtime-missing')

    // Legacy sandbox-refused wording is unchanged and carries no hint.
    const sb = cardFor('runner-sb')
    expect(within(sb).getByTestId('cli-probe-codex')).toHaveTextContent('不可用（沙箱拒绝启动）')
    expect(within(sb).queryByTestId('cli-runtime-hint-codex')).toBeNull()

    // Unknown unavailable reason: safe fixed Chinese degrade, unavailable
    // state kept, valid sibling data kept, raw input never echoed.
    const unknown = cardFor('runner-unknown')
    expect(within(unknown).getByTestId('cli-probe-claude')).toHaveTextContent('不可用（原因未记录）')
    expect(within(unknown).queryByTestId('cli-runtime-hint-claude')).toBeNull()
    expect(unknown).not.toHaveTextContent('future-reason')
    expect(within(unknown).getByTestId('cli-probe-pi')).toHaveTextContent('可用')
  })

  it('guides the path workflow with one runtime-missing hint per path row and keeps other reasons untouched', async () => {
    installFetch({
      status: () => statusWith([runner('runner-a')]),
      models: () => modelConfig(),
      paths: (id) =>
        id === 'runner-a'
          ? {
              runner_id: 'runner-a',
              online: true,
              paths_support: true,
              revision: 3,
              paths: [
                { kind: 'toolchain', index: 0, path: '/opt/tools/bin' },
                { kind: 'cli', index: 0, path: '~/.local/bin' },
              ],
              last_report: {
                revision: 3,
                current: true,
                at: '2026-12-20T00:06:00Z',
                results: [
                  { kind: 'toolchain', index: 0, state: 'unavailable', reason: 'runtime-missing' },
                  { kind: 'cli', index: 0, state: 'unavailable', reason: 'path-invalid' },
                ],
              },
            }
          : emptyPaths(id),
    })

    render(<RunnerManagement />)
    await screen.findAllByTestId('management-runner')
    await waitFor(() =>
      expect(within(cardFor('runner-a')).getAllByTestId('path-result')[0]).toHaveTextContent(
        '不可用：缺少运行依赖',
      ),
    )

    const rows = within(cardFor('runner-a')).getAllByTestId('path-row')
    expect(within(rows[0]).getByTestId('path-result')).toHaveTextContent('不可用：缺少运行依赖')
    expect(within(rows[0]).getAllByTestId('path-runtime-hint')).toHaveLength(1)
    expect(within(rows[0]).getByTestId('path-runtime-hint')).toHaveTextContent(
      '『AI CLI 路径』用于配置 CLI 本身',
    )
    expect(within(rows[1]).getByTestId('path-result')).toHaveTextContent('不可用：路径无效或不存在')
    expect(within(rows[1]).queryByTestId('path-runtime-hint')).toBeNull()
  })
})
