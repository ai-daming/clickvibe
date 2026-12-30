import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import IdentityModelFields from './IdentityModelFields'
import type { IdentityModel } from '../../api/team'
import { jsonResponse } from '../../test/helpers'

// Issue #1087 model-override fields. The component edits cli/model/effort
// with shape hints only, reports onChange(null) when everything is cleared
// (inherit), surfaces the real #1079 CLI / model-catalog observations from
// online Runners as a linked CLI→model picker (CLI first, then models, with
// the online Runner count; absent reports read as unknown, known
// unavailable is labelled separately, unreported stored values stay
// editable) with an explicit "this is not pre-save validation" notice, and
// keeps the draft editable when /api/status fails.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function statusWith(runners: Record<string, unknown>[]): Record<string, unknown> {
  return {
    runners,
    teams: [],
    projects: [],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
  }
}

describe('IdentityModelFields', () => {
  it('renders existing values and emits trimmed overrides on edit', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([]))),
    )
    render(
      <IdentityModelFields
        value={{ cli: 'pi', model: 'zai-coding-cn/glm-5.3', effort: 'high' }}
        onChange={onChange}
      />,
    )
    expect(screen.getByDisplayValue('pi')).toBeTruthy()
    expect(screen.getByDisplayValue('zai-coding-cn/glm-5.3')).toBeTruthy()
    expect(screen.getByDisplayValue('high')).toBeTruthy()

    const user = userEvent.setup()
    await user.clear(screen.getByDisplayValue('zai-coding-cn/glm-5.3'))
    await user.type(screen.getByPlaceholderText('如 glm-5.3 或 provider/model'), 'glm-5.3')
    await waitFor(() => {
      expect(onChange).toHaveBeenLastCalledWith({
        cli: 'pi',
        model: 'glm-5.3',
        effort: 'high',
      })
    })
  })

  it('reports onChange(null) when every field is cleared (inherit)', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([]))),
    )
    render(<IdentityModelFields value={{ cli: 'codex', model: 'gpt-5.4' }} onChange={onChange} />)
    const user = userEvent.setup()
    await user.clear(screen.getByDisplayValue('codex'))
    await user.clear(screen.getByDisplayValue('gpt-5.4'))
    await waitFor(() => {
      expect(onChange).toHaveBeenLastCalledWith(null)
    })
  })

  it('emits null for an initially empty value without any edit', () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([]))),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    expect(screen.getByTestId('identity-model-fields')).toBeTruthy()
    expect(onChange).not.toHaveBeenCalled()
  })

  it('shows shape-only refusals mirroring the Server save-time checks', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([]))),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    const user = userEvent.setup()
    await user.type(screen.getByPlaceholderText('如 codex / claude / pi'), 'Codex!')
    await user.type(screen.getByPlaceholderText('如 glm-5.3 或 provider/model'), 'a/b/c')
    const issues = screen.getByTestId('model-shape-issues')
    expect(issues.textContent).toContain('格式不通过')
    expect(issues.textContent).toContain('CLI')
    expect(issues.textContent).toContain('模型')
    // Draft still reaches the parent: saving keeps the Server as the
    // authority; the UI only warns.
    expect(onChange).toHaveBeenCalled()
  })

  it('surfaces online CLI and model observations as a linked picker', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        expect(path).toBe('/api/status')
        return jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: {
                cli_tools: [
                  { name: 'codex', state: 'available', version: '0.2.1' },
                  { name: 'claude', state: 'unavailable', reason: 'not-found' },
                ],
                model_catalog: [{ cli: 'codex', models: ['gpt-5.4', 'gpt-5.3'] }],
              },
            },
            {
              id: 'r2',
              online: true,
              capabilities: {
                cli_tools: [{ name: 'codex', state: 'available' }],
                model_catalog: [{ cli: 'codex', models: ['gpt-5.4'] }],
              },
            },
            {
              id: 'r3',
              online: false,
              capabilities: {
                cli_tools: [{ name: 'pi', state: 'available' }],
              },
            },
          ]),
        )
      }),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    const note = await screen.findByTestId('model-availability')
    expect(note.textContent).toContain('在线 Runner 2 台')
    expect(note.textContent).toContain('codex 2 在线可用 / 0 不可用 / 0 未知 / 0 缺报')
    // claude is unavailable on r1 and absent from r2's reported list:
    // one bucket unavailable, one unknown — never folded into
    // "known unavailable".
    expect(note.textContent).toContain('claude 0 在线可用 / 1 不可用 / 1 未知 / 0 缺报')
    expect(note.textContent).toContain('pi 0 在线可用 / 0 不可用 / 2 未知 / 0 缺报')
    expect(note.textContent).toContain('codex 2 个模型')
    expect(note.textContent).toContain('不构成保存前能力校验')

    // CLI select first: observed options carry per-CLI counts; a mixed
    // report (unavailable + unknown) is NOT known unavailable and stays
    // selectable; only a CLI every online Runner explicitly reported
    // unavailable is disabled.
    const cliSelect = screen.getByTestId('model-cli-select') as HTMLSelectElement
    const codexOption = screen.getByRole('option', { name: 'codex（2 在线可用）' }) as HTMLOptionElement
    expect(codexOption.disabled).toBe(false)
    expect(
      (screen.getByRole('option', { name: 'claude（1 不可用、1 未知）' }) as HTMLOptionElement)
        .disabled,
    ).toBe(false)
    expect((screen.getByRole('option', { name: 'pi（2 未知）' }) as HTMLOptionElement).disabled).toBe(
      false,
    )

    // Picking a CLI links the model select to that CLI's observed catalog.
    const user = userEvent.setup()
    await user.selectOptions(cliSelect, 'codex')
    expect(onChange).toHaveBeenLastCalledWith({ cli: 'codex' })
    const modelSelect = screen.getByTestId('model-model-select') as HTMLSelectElement
    expect(modelSelect.value).toBe('')
    const modelOptions = [...modelSelect.options].map((o) => o.value)
    expect(modelOptions).toContain('gpt-5.4')
    expect(modelOptions).toContain('gpt-5.3')
    // Each model option carries its same-runner count: both Runners
    // report codex available AND list both models.
    const gpt54 = screen.getByRole('option', { name: 'gpt-5.4（2 台在线观测可用）' }) as HTMLOptionElement
    expect(gpt54.disabled).toBe(false)
    const gpt53 = screen.getByRole('option', { name: 'gpt-5.3（1 台在线观测可用）' }) as HTMLOptionElement
    expect(gpt53.disabled).toBe(false)
    await user.selectOptions(modelSelect, 'gpt-5.4')
    expect(onChange).toHaveBeenLastCalledWith({ cli: 'codex', model: 'gpt-5.4' })
  })

  it('never cross-counts CLI availability with the catalog: model counts follow the same Runner', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: {
                cli_tools: [{ name: 'codex', state: 'available' }],
                model_catalog: [{ cli: 'codex', models: ['gpt-5.3'] }],
              },
            },
            {
              id: 'r2',
              online: true,
              capabilities: {
                cli_tools: [{ name: 'codex', state: 'unknown', reason: 'probe-failed' }],
                model_catalog: [{ cli: 'codex', models: ['gpt-5.4'] }],
              },
            },
          ]),
        ),
      ),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    const user = userEvent.setup()
    await screen.findByTestId('model-cli-select')
    await user.selectOptions(screen.getByTestId('model-cli-select'), 'codex')
    const modelSelect = screen.getByTestId('model-model-select') as HTMLSelectElement
    // gpt-5.4 is listed only by r2 whose codex is not confirmed available;
    // r1's available CLI without this model must not leak into the count.
    const gpt54 = screen.getByRole('option', {
      name: 'gpt-5.4（1 台已上报、CLI 可用性未证实）',
    }) as HTMLOptionElement
    expect(gpt54.textContent).not.toContain('在线观测可用')
    expect(gpt54.disabled).toBe(false)
    // gpt-5.3 comes from the one Runner that also reports codex available.
    expect(
      screen.getByRole('option', { name: 'gpt-5.3（1 台在线观测可用）' }),
    ).toBeTruthy()
    expect(modelSelect.value).toBe('')
  })

  it('keeps a mixed 缺报 report selectable and only disables a fully-unavailable CLI', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: { cli_tools: [{ name: 'claude', state: 'unavailable', reason: 'not-found' }] },
            },
            {
              id: 'r2',
              online: true,
              capabilities: { cli_tools: [{ name: 'codex', state: 'available' }] },
            },
            // online but reports nothing at all: 缺报 for every CLI.
            { id: 'r3', online: true },
          ]),
        ),
      ),
    )
    const view = render(<IdentityModelFields value={null} onChange={onChange} />)
    await screen.findByTestId('model-cli-select')
    // claude: 1 unavailable + 1 unknown (absent from r2's reported list)
    // + 1 缺报 (r3) — three separate buckets, NOT disabled.
    expect(
      (
        screen.getByRole('option', { name: 'claude（1 不可用、1 未知、1 缺报）' }) as HTMLOptionElement
      ).disabled,
    ).toBe(false)
    // codex: 1 available + 1 unknown + 1 缺报 stays selectable.
    expect(
      (
        screen.getByRole('option', { name: 'codex（1 在线可用、1 未知、1 缺报）' }) as HTMLOptionElement
      ).disabled,
    ).toBe(false)
    // pi: no Runner reported a state for it — 2 unknown (absent from
    // r1's and r2's reported lists) + 1 缺报 (r3), never "available".
    expect(
      (
        screen.getByRole('option', { name: 'pi（2 未知、1 缺报）' }) as HTMLOptionElement
      ).disabled,
    ).toBe(false)
    expect(screen.getByTestId('model-availability').textContent).toContain(
      'claude 0 在线可用 / 1 不可用 / 1 未知 / 1 缺报',
    )

    // Without any unknown or 缺报 left, a CLI every online Runner
    // explicitly reported unavailable is known unavailable and disabled.
    view.unmount()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: {
                cli_tools: [
                  { name: 'pi', state: 'unavailable', reason: 'timeout' },
                  { name: 'codex', state: 'available' },
                ],
              },
            },
            {
              id: 'r2',
              online: true,
              capabilities: { cli_tools: [{ name: 'pi', state: 'unavailable', reason: 'not-found' }] },
            },
          ]),
        ),
      ),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    await screen.findByTestId('model-cli-select')
    expect(
      (screen.getByRole('option', { name: 'pi（已知不可用）' }) as HTMLOptionElement).disabled,
    ).toBe(true)
    expect(
      (screen.getByRole('option', { name: 'codex（1 在线可用、1 未知）' }) as HTMLOptionElement)
        .disabled,
    ).toBe(false)
  })

  it('does not offer observed model names the write API rejects, but keeps stored values visible', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: {
                cli_tools: [{ name: 'codex', state: 'available' }],
                // 'a/b/c' has two slashes: #1079 accepts it in the catalog
                // but the identity write API (max one '/') rejects it.
                model_catalog: [{ cli: 'codex', models: ['gpt-5.4', 'a/b/c'] }],
              },
            },
          ]),
        ),
      ),
    )
    // Without a stored value: the unsavable name is not offered.
    const onChange2 = vi.fn()
    const view = render(<IdentityModelFields value={null} onChange={onChange} />)
    const user = userEvent.setup()
    await screen.findByTestId('model-cli-select')
    await user.selectOptions(screen.getByTestId('model-cli-select'), 'codex')
    const options = [...(screen.getByTestId('model-model-select') as HTMLSelectElement).options]
    expect(options.map((o) => o.value)).toEqual(['', 'gpt-5.4'])
    view.unmount()

    // With the unsavable name already stored: it stays visible (存量可见),
    // still editable, never dropped.
    render(<IdentityModelFields value={{ cli: 'codex', model: 'a/b/c' }} onChange={onChange2} />)
    await screen.findByTestId('model-model-select')
    const stored = [...(screen.getByTestId('model-model-select') as HTMLSelectElement).options]
    expect(stored.map((o) => o.value)).toEqual(['', 'a/b/c', 'gpt-5.4'])
    expect(
      (screen.getByRole('option', { name: 'a/b/c（在观测目录中，但保存将被拒绝）' }) as HTMLOptionElement)
        .disabled,
    ).toBe(false)
  })

  it('clears the old CLI model when the user switches CLI and keeps effort and the rest of the draft', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: {
                cli_tools: [
                  { name: 'codex', state: 'available' },
                  { name: 'claude', state: 'available' },
                ],
                model_catalog: [
                  { cli: 'codex', models: ['gpt-5.4'] },
                  { cli: 'claude', models: ['claude-opus'] },
                ],
              },
            },
          ]),
        ),
      ),
    )
    render(
      <IdentityModelFields
        value={{ cli: 'codex', model: 'gpt-5.4', effort: 'high' }}
        onChange={onChange}
      />,
    )
    await screen.findByTestId('model-model-select')
    // A stored config loads as-is: model stays.
    expect((screen.getByTestId('model-model-select') as HTMLSelectElement).value).toBe('gpt-5.4')
    expect((screen.getByDisplayValue('high') as HTMLInputElement).value).toBe('high')

    const user = userEvent.setup()
    await user.selectOptions(screen.getByTestId('model-cli-select'), 'claude')
    // The codex model must not silently ride along to claude.
    expect(onChange).toHaveBeenLastCalledWith({ cli: 'claude', effort: 'high' })
    expect((screen.getByTestId('model-model-select') as HTMLSelectElement).value).toBe('')
    // effort survives the switch.
    expect((screen.getByDisplayValue('high') as HTMLInputElement).value).toBe('high')
  })

  it('keeps an unreported stored config selectable and keeps hand-filled models', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: {
                cli_tools: [{ name: 'codex', state: 'available' }],
                model_catalog: [{ cli: 'codex', models: ['gpt-5.4'] }],
              },
            },
          ]),
        ),
      ),
    )
    // Stored CLI 'pi' is reported by no online Runner: the option exists
    // (trusted CLI list) and stays enabled, labelled 未知 — never dropped,
    // never presented as available.
    render(<IdentityModelFields value={{ cli: 'pi', model: 'hand-written' }} onChange={onChange} />)
    await screen.findByTestId('model-cli-select')
    const cliSelect = screen.getByTestId('model-cli-select') as HTMLSelectElement
    expect(cliSelect.value).toBe('pi')
    expect(
      (screen.getByRole('option', { name: 'pi（1 未知）' }) as HTMLOptionElement).disabled,
    ).toBe(false)
    // No catalog entry for 'pi': the model stays a hand-filled input with a
    // missing-catalog notice.
    const modelInput = screen.getByDisplayValue('hand-written') as HTMLInputElement
    expect(modelInput.tagName).toBe('INPUT')
    expect(screen.getByTestId('model-catalog-missing').textContent).toContain('pi')
    const user = userEvent.setup()
    await user.type(modelInput, '-x')
    expect(onChange).toHaveBeenLastCalledWith({ cli: 'pi', model: 'hand-written-x' })
  })

  it('labels a non-trusted stored CLI as unreported in the CLI select', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          statusWith([
            {
              id: 'r1',
              online: true,
              capabilities: { cli_tools: [{ name: 'codex', state: 'available' }] },
            },
          ]),
        ),
      ),
    )
    render(<IdentityModelFields value={{ cli: 'mycli' }} onChange={onChange} />)
    await screen.findByTestId('model-cli-select')
    const cliSelect = screen.getByTestId('model-cli-select') as HTMLSelectElement
    expect(cliSelect.value).toBe('mycli')
    expect(
      (screen.getByRole('option', { name: 'mycli（未在观测中上报）' }) as HTMLOptionElement)
        .disabled,
    ).toBe(false)
  })

  it('says CLI and model observations are unknown when nothing was reported', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([{ id: 'legacy', online: true }]))),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    await waitFor(() => {
      expect(screen.getByTestId('model-availability').textContent).toContain(
        '未上报 CLI 与模型观测',
      )
    })
    expect(screen.getByTestId('model-availability').textContent).toContain('可用性未知')
  })

  it('keeps the draft editable on status failure and retries on demand', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ error: 'boom' }, 500)),
    )
    render(<IdentityModelFields value={{ model: 'sonnet' }} onChange={onChange} />)
    await waitFor(() => {
      expect(screen.getByTestId('model-availability').textContent).toContain(
        '无法读取 Runner 能力状态',
      )
    })
    // Editing still works and keeps the unsaved value.
    const user = userEvent.setup()
    await user.type(screen.getByDisplayValue('sonnet'), '-4-5')
    expect(onChange).toHaveBeenLastCalledWith({ model: 'sonnet-4-5' })

    // Retry issues a fresh /api/status and keeps the draft values.
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([{ id: 'r1', online: true }])),
      ),
    )
    await user.click(screen.getByText('重试'))
    await waitFor(() => {
      expect(screen.getByTestId('model-availability').textContent).toContain('未知')
    })
    expect((screen.getByDisplayValue('sonnet-4-5') as HTMLInputElement).value).toBe('sonnet-4-5')
  })

  it('disables inputs when disabled is set', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ error: 'boom' }, 500)),
    )
    render(<IdentityModelFields value={{ cli: 'pi' } as IdentityModel} onChange={onChange} disabled />)
    expect((screen.getByDisplayValue('pi') as HTMLInputElement).disabled).toBe(true)
    await waitFor(() => {
      expect((screen.getByText('重试') as HTMLButtonElement).disabled).toBe(true)
    })
  })
})
