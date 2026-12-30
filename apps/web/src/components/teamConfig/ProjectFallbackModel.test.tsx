import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import { StrictMode } from 'react'
import userEvent from '@testing-library/user-event'
import ProjectFallbackModel from './ProjectFallbackModel'
import { ApiError } from '../../api/client'
import { jsonResponse } from '../../test/helpers'
import type { IdentityModel, ModelsConfigResult } from '../../api/team'

// #1087 project fallback-model panel: reads the echoed project view tier,
// writes/clears through the real #1082 routes, reuses the online CLI/model
// observations, keeps per-project drafts across switches, locks in-flight
// writes, and surfaces the Server capability-gate 422 diagnostics while
// retrying the latest draft.

const api = vi.hoisted(() => ({
  setProjectDefaultModel: vi.fn(),
  clearProjectDefaultModel: vi.fn(),
}))

vi.mock('../../api/team', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../api/team')>()
  return { ...actual, ...api }
})

const savedResult: ModelsConfigResult = { ok: true, matched_runners: ['runner-a'] }

function statusWith(runners: Record<string, unknown>[] = []): Record<string, unknown> {
  return {
    runners,
    teams: [],
    projects: [],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
  }
}

function deferred<T>(): { promise: Promise<T>; resolve: (v: T) => void; reject: (e: Error) => void } {
  let resolve!: (v: T) => void
  let reject!: (e: Error) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

beforeEach(() => {
  api.setProjectDefaultModel.mockReset()
  api.clearProjectDefaultModel.mockReset()
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => jsonResponse(statusWith())),
  )
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderPanel(overrides: {
  project?: string | null
  loaded?: boolean
  stored?: IdentityModel | null
  loadError?: string | null
  disabled?: boolean
  onCommitted?: (project: string, model: IdentityModel | null) => void
  onBusyChange?: (busy: boolean) => void
} = {}) {
  const props = {
    project: overrides.project === undefined ? 'demo' : overrides.project,
    loaded: overrides.loaded ?? true,
    stored: overrides.stored === undefined ? null : overrides.stored,
    loadError: overrides.loadError ?? null,
    onCommitted: overrides.onCommitted ?? vi.fn(),
    onBusyChange: overrides.onBusyChange,
    disabled: overrides.disabled ?? false,
  }
  const view = render(<ProjectFallbackModel {...props} />)
  return { ...view, props }
}

describe('ProjectFallbackModel', () => {
  it('shows the stored project fallback and saves the latest online-selected CLI/model', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'runner-a',
              online: true,
              capabilities: {
                cli_tools: [{ name: 'codex', state: 'available' }],
                model_catalog: [{ cli: 'codex', models: ['gpt-x', 'gpt-y'] }],
              },
            },
          ]),
        ),
      ),
    )
    api.setProjectDefaultModel.mockResolvedValue(savedResult)
    const onCommitted = vi.fn()
    renderPanel({ stored: { cli: 'codex', model: 'gpt-x' }, onCommitted })

    expect(screen.getByText('本项目兜底模型（demo）')).toBeTruthy()
    const modelSelect = (await screen.findByTestId('model-model-select')) as HTMLSelectElement
    expect(modelSelect.value).toBe('gpt-x')
    expect(screen.getByRole('option', { name: 'gpt-y（1 台在线观测可用）' })).toBeTruthy()
    // Both linked selects carry the inherit/no-project-fallback empty option.
    expect(screen.getAllByRole('option', { name: '留空（使用下层兜底模型）' })).toHaveLength(2)

    const user = userEvent.setup()
    await user.selectOptions(modelSelect, 'gpt-y')
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))

    await waitFor(() => {
      expect(api.setProjectDefaultModel).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'gpt-y' })
    })
    expect(api.clearProjectDefaultModel).not.toHaveBeenCalled()
    expect(onCommitted).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'gpt-y' })
    expect(await screen.findByTestId('project-fallback-success')).toHaveTextContent('匹配在线 Runner：runner-a')
  })

  it('clears through DELETE and never PUTs a null model', async () => {
    api.clearProjectDefaultModel.mockResolvedValue({ ok: true, matched_runners: [] })
    const onCommitted = vi.fn()
    renderPanel({ stored: { cli: 'codex', model: 'gpt-x' }, onCommitted })
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: '清除本项目兜底' }))
    await waitFor(() => {
      expect(api.clearProjectDefaultModel).toHaveBeenCalledWith('demo')
    })
    expect(api.setProjectDefaultModel).not.toHaveBeenCalled()
    expect(onCommitted).toHaveBeenCalledWith('demo', null)
    expect(await screen.findByTestId('project-fallback-success')).toHaveTextContent('已清除本项目兜底模型')
  })

  it('emptying all fields and saving sends DELETE to clear the stored fallback', async () => {
    api.clearProjectDefaultModel.mockResolvedValue({ ok: true, matched_runners: [] })
    renderPanel({ stored: { cli: 'codex', model: 'gpt-x' } })
    const user = userEvent.setup()
    await user.clear(screen.getByDisplayValue('codex'))
    await user.clear(screen.getByDisplayValue('gpt-x'))
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))
    await waitFor(() => {
      expect(api.clearProjectDefaultModel).toHaveBeenCalledWith('demo')
    })
    expect(api.setProjectDefaultModel).not.toHaveBeenCalled()
  })

  it('shows the 422 capability diagnostics prominently, keeps the draft and retries the latest value', async () => {
    const capability = {
      error: '项目 demo 没有满足全部必需身份模型的在线 Runner（worker→codex/missing-model）',
      runners: [
        { runner: 'runner-a', state: 'unavailable', reason: '身份 worker：缺少模型 missing-model' },
      ],
    }
    api.setProjectDefaultModel
      .mockRejectedValueOnce(new ApiError(422, '请求失败（422）', undefined, capability))
      .mockResolvedValueOnce(savedResult)
    const onCommitted = vi.fn()
    renderPanel({ stored: { cli: 'codex', model: 'gpt-x' }, onCommitted })
    const user = userEvent.setup()

    const modelBox = screen.getByDisplayValue('gpt-x')
    await user.clear(modelBox)
    await user.type(modelBox, 'missing-model')
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))

    const alert = await screen.findByRole('alert')
    expect(alert).toBe(screen.getByTestId('capability-failure'))
    expect(alert.textContent).toContain('保存本项目兜底失败')
    expect(alert.textContent).toContain('worker→codex/missing-model')
    expect(alert.textContent).toContain('缺少模型 missing-model')
    expect(alert.textContent).toContain('runner-a')
    expect(alert.textContent).toContain('不可用')
    // The failed draft is preserved, not reverted or cleared.
    expect(screen.getByDisplayValue('missing-model')).toBeTruthy()
    expect(screen.getByDisplayValue('codex')).toBeTruthy()

    // Fix the model after the failure; retry submits the new current value.
    const fixed = screen.getByDisplayValue('missing-model')
    await user.clear(fixed)
    await user.type(fixed, 'gpt-fixed')
    await user.click(screen.getByRole('button', { name: '重试' }))

    await waitFor(() => {
      expect(api.setProjectDefaultModel).toHaveBeenCalledTimes(2)
    })
    expect(api.setProjectDefaultModel).toHaveBeenLastCalledWith('demo', { cli: 'codex', model: 'gpt-fixed' })
    expect(onCommitted).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'gpt-fixed' })
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull()
    })
  })

  it('keeps a clear failure and retries DELETE', async () => {
    api.clearProjectDefaultModel
      .mockRejectedValueOnce(new ApiError(500, '服务出现内部错误，请稍后重试'))
      .mockResolvedValueOnce({ ok: true, matched_runners: [] })
    renderPanel({ stored: { cli: 'codex', model: 'gpt-x' } })
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: '清除本项目兜底' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('清除本项目兜底失败')
    expect(alert.textContent).toContain('服务出现内部错误')
    // Stored value stays visible because the clear did not persist.
    expect(screen.getByDisplayValue('gpt-x')).toBeTruthy()
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => {
      expect(api.clearProjectDefaultModel).toHaveBeenCalledTimes(2)
    })
    expect(api.clearProjectDefaultModel).toHaveBeenLastCalledWith('demo')
  })

  // #1087 regression: with a stored default, clicking 清除 fails, then the
  // user edits the model in the editor. The old clear-failure retry must be
  // gone (it would re-run DELETE and wipe the new draft on success), and
  // the regular save sends the new value instead.
  it('drops a stale clear-failure retry when the draft is edited; the regular save sends the new value', async () => {
    api.clearProjectDefaultModel.mockRejectedValueOnce(new ApiError(500, '服务出现内部错误，请稍后重试'))
    api.setProjectDefaultModel.mockResolvedValue(savedResult)
    const onCommitted = vi.fn()
    renderPanel({ stored: { cli: 'codex', model: 'gpt-x' }, onCommitted })
    const user = userEvent.setup()

    await user.click(screen.getByRole('button', { name: '清除本项目兜底' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('清除本项目兜底失败')
    expect(api.clearProjectDefaultModel).toHaveBeenCalledTimes(1)

    // The user changes the model in the editor instead of retrying.
    const modelBox = screen.getByDisplayValue('gpt-x')
    await user.clear(modelBox)
    await user.type(modelBox, 'gpt-new')
    // Editing invalidates the old clear failure/retry: no notice, no 重试.
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull()
    })
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull()

    // The regular save sends the edited value as a PUT, never the old DELETE.
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))
    await waitFor(() => {
      expect(api.setProjectDefaultModel).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'gpt-new' })
    })
    expect(api.clearProjectDefaultModel).toHaveBeenCalledTimes(1)
    expect(onCommitted).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'gpt-new' })
  })

  it('preserves per-project drafts across switching and keeps failures scoped to their project', async () => {
    api.setProjectDefaultModel.mockRejectedValueOnce(
      new ApiError(422, '请求失败（422）', undefined, {
        error: '项目 demo 校验失败',
        runners: [{ runner: 'runner-a', state: 'unavailable', reason: '缺少模型 demo-missing' }],
      }),
    )
    const onCommitted = vi.fn()
    const { rerender, props } = renderPanel({ project: 'demo', stored: { cli: 'codex', model: 'demo-saved' } })
    const user = userEvent.setup()

    const demoInput = screen.getByDisplayValue('demo-saved')
    await user.clear(demoInput)
    await user.type(demoInput, 'demo-draft')
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))
    expect((await screen.findByRole('alert')).textContent).toContain('demo-missing')

    // Switch to beta: no demo draft, failure or value leaks into beta.
    rerender(<ProjectFallbackModel {...props} project="beta" stored={{ cli: 'claude', model: 'beta-saved' }} onCommitted={onCommitted} />)
    expect(screen.getByText('本项目兜底模型（beta）')).toBeTruthy()
    expect(screen.getByDisplayValue('beta-saved')).toBeTruthy()
    expect(screen.queryByDisplayValue('demo-draft')).toBeNull()
    expect(screen.queryByRole('alert')).toBeNull()

    // Edit beta, then return to demo: both unsaved drafts and demo's error survive.
    const betaInput = screen.getByDisplayValue('beta-saved')
    await user.clear(betaInput)
    await user.type(betaInput, 'beta-draft')
    rerender(<ProjectFallbackModel {...props} project="demo" stored={{ cli: 'codex', model: 'demo-saved' }} onCommitted={onCommitted} />)
    expect(screen.getByDisplayValue('demo-draft')).toBeTruthy()
    expect(screen.getByRole('alert').textContent).toContain('demo-missing')
    rerender(<ProjectFallbackModel {...props} project="beta" stored={{ cli: 'claude', model: 'beta-saved' }} onCommitted={onCommitted} />)
    expect(screen.getByDisplayValue('beta-draft')).toBeTruthy()
  })

  it('locks edits and notifies busy while saving, and a late response applies only to its project', async () => {
    const gate = deferred<ModelsConfigResult>()
    api.setProjectDefaultModel.mockReturnValue(gate.promise)
    const onCommitted = vi.fn()
    const onBusyChange = vi.fn()
    const { rerender, props } = renderPanel({
      project: 'demo',
      stored: { cli: 'codex', model: 'demo-saved' },
      onCommitted,
      onBusyChange,
    })
    const user = userEvent.setup()
    const input = screen.getByDisplayValue('demo-saved')
    await user.clear(input)
    await user.type(input, 'demo-new')
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))

    expect(onBusyChange).toHaveBeenLastCalledWith(true)
    expect(screen.getByDisplayValue('demo-new')).toHaveProperty('disabled', true)
    expect(screen.getByRole('button', { name: '保存中…' })).toHaveProperty('disabled', true)
    expect(screen.getByRole('button', { name: '清除本项目兜底' })).toHaveProperty('disabled', true)
    expect(api.setProjectDefaultModel).toHaveBeenCalledTimes(1)

    // Even if the parent switches project while the request is in flight,
    // the completion is bound to demo and beta keeps its own state.
    rerender(
      <ProjectFallbackModel
        {...props}
        project="beta"
        stored={{ cli: 'claude', model: 'beta-saved' }}
        onCommitted={onCommitted}
        onBusyChange={onBusyChange}
      />,
    )
    expect(screen.getByDisplayValue('beta-saved')).toBeTruthy()
    gate.resolve(savedResult)
    await waitFor(() => {
      expect(onCommitted).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'demo-new' })
    })
    expect(onCommitted).not.toHaveBeenCalledWith('beta', expect.anything())
    expect(onBusyChange).toHaveBeenLastCalledWith(false)
    expect(screen.getByDisplayValue('beta-saved')).toBeTruthy()
  })

  it('shows a loading state before the project view resolves and delegates read retry to the shared project read', () => {
    const { rerender, props } = renderPanel({ loaded: false, stored: null, loadError: null })
    expect(screen.getByText('正在读取项目 demo 的本项目兜底模型…')).toBeTruthy()
    rerender(<ProjectFallbackModel {...props} loaded={false} stored={null} loadError="demo load failed" />)
    expect(screen.getByText(/项目数据读取失败/)).toBeTruthy()
    // No duplicate alert/retry: the shared project data read owns it.
    expect(screen.queryByRole('alert')).toBeNull()
  })

  // React StrictMode (the default entry main.tsx) double-invokes effects on
  // the first mount in dev. A dropped success/failure/finally after that
  // replay used to strand `savingProject` (permanent busy) — these tests
  // pin the simplified lifecycle: settlement always applies.
  it('applies a successful save under StrictMode and clears the busy lock', async () => {
    api.setProjectDefaultModel.mockResolvedValue(savedResult)
    const onCommitted = vi.fn()
    const onBusyChange = vi.fn()
    render(<StrictMode><ProjectFallbackModel project="demo" loaded loadError={null} stored={{ cli: 'codex', model: 'gpt-x' }} onCommitted={onCommitted} onBusyChange={onBusyChange} /></StrictMode>)
    const user = userEvent.setup()
    const input = screen.getByDisplayValue('gpt-x')
    await user.clear(input)
    await user.type(input, 'gpt-y')
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))
    await waitFor(() => {
      expect(onCommitted).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'gpt-y' })
    })
    expect(onBusyChange).toHaveBeenLastCalledWith(false)
    expect(await screen.findByTestId('project-fallback-success')).toBeTruthy()
    // Not a permanent busy lock: a new edit enables saving again.
    await user.clear(screen.getByDisplayValue('gpt-x'))
    await user.type(screen.getByDisplayValue('codex'), 'gpt-z')
    expect((screen.getByRole('button', { name: '保存本项目兜底' }) as HTMLButtonElement).disabled).toBe(false)
  })

  it('applies a failed save under StrictMode without getting stuck busy', async () => {
    api.setProjectDefaultModel.mockRejectedValue(new ApiError(422, '请求失败（422）', undefined, {
      error: '项目 demo 校验失败',
      runners: [{ runner: 'runner-a', state: 'unavailable', reason: '缺少模型 missing-model' }],
    }))
    const onBusyChange = vi.fn()
    render(<StrictMode><ProjectFallbackModel project="demo" loaded loadError={null} stored={{ cli: 'codex', model: 'gpt-x' }} onCommitted={vi.fn()} onBusyChange={onBusyChange} /></StrictMode>)
    const user = userEvent.setup()
    const input = screen.getByDisplayValue('gpt-x')
    await user.clear(input)
    await user.type(input, 'missing-model')
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))
    expect((await screen.findByRole('alert')).textContent).toContain('missing-model')
    // The finally must run even after the StrictMode effect replay.
    expect(onBusyChange).toHaveBeenLastCalledWith(false)
    expect((screen.getByRole('button', { name: '保存本项目兜底' }) as HTMLButtonElement).disabled).toBe(false)
    // The failed draft survives for a retry.
    expect(screen.getByDisplayValue('missing-model')).toBeTruthy()
  })

  it('drops a stale save retry when nothing is stored and the draft is back to empty', async () => {
    api.clearProjectDefaultModel
      .mockRejectedValueOnce(new ApiError(500, '服务出现内部错误，请稍后重试'))
    // Parent refreshes the view without the tier after the failed clear-back
    // (a sibling write removed it); the stored value is now null.
    const { rerender, props } = renderPanel({ stored: { cli: 'codex', model: 'gpt-x' } })
    const user = userEvent.setup()
    await user.clear(screen.getByDisplayValue('codex'))
    await user.clear(screen.getByDisplayValue('gpt-x'))
    await user.click(screen.getByRole('button', { name: '保存本项目兜底' }))
    expect((await screen.findByRole('alert')).textContent).toContain('服务出现内部错误')
    rerender(<ProjectFallbackModel {...props} stored={null} />)
    // Retry would be a silent no-op now: the failure is dropped instead of
    // leaving an invalid button, and no extra request is sent.
    await user.click(screen.getByRole('button', { name: '重试' }))
    expect(api.setProjectDefaultModel).not.toHaveBeenCalled()
    expect(api.clearProjectDefaultModel).toHaveBeenCalledTimes(1)
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull()
    })
  })
})
