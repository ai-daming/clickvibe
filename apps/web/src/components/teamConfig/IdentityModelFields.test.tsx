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
    expect(note.textContent).toContain('codex 2 在线可用 / 0 不可用 / 0 未知')
    // claude is known unavailable; pi only came from an offline Runner and
    // stays unknown, never available.
    expect(note.textContent).toContain('claude 0 在线可用 / 1 不可用 / 1 未知')
    expect(note.textContent).toContain('pi 0 在线可用 / 0 不可用 / 2 未知')
    expect(note.textContent).toContain('codex 2 个模型')
    expect(note.textContent).toContain('不构成保存前能力校验')

    // CLI select first: observed options with their state, known
    // unavailable disabled.
    const cliSelect = screen.getByTestId('model-cli-select') as HTMLSelectElement
    const codexOption = screen.getByRole('option', { name: 'codex（2 在线可用）' }) as HTMLOptionElement
    expect(codexOption.disabled).toBe(false)
    expect((screen.getByRole('option', { name: 'claude（已知不可用）' }) as HTMLOptionElement).disabled).toBe(true)
    expect((screen.getByRole('option', { name: 'pi（未知）' }) as HTMLOptionElement).disabled).toBe(false)

    // Picking a CLI links the model select to that CLI's observed catalog.
    const user = userEvent.setup()
    await user.selectOptions(cliSelect, 'codex')
    expect(onChange).toHaveBeenLastCalledWith({ cli: 'codex' })
    const modelSelect = screen.getByTestId('model-model-select') as HTMLSelectElement
    expect(modelSelect.value).toBe('')
    const modelOptions = [...modelSelect.options].map((o) => o.value)
    expect(modelOptions).toContain('gpt-5.4')
    expect(modelOptions).toContain('gpt-5.3')
    await user.selectOptions(modelSelect, 'gpt-5.4')
    expect(onChange).toHaveBeenLastCalledWith({ cli: 'codex', model: 'gpt-5.4' })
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
      (screen.getByRole('option', { name: 'pi（未知）' }) as HTMLOptionElement).disabled,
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

    // Retry issues a fresh /api/status.
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([{ id: 'r1', online: true }])),
      ),
    )
    await user.click(screen.getByText('重试'))
    await waitFor(() => {
      expect(screen.getByTestId('model-availability').textContent).toContain('未知')
    })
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
