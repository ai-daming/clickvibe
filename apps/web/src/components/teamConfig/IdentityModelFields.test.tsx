import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import IdentityModelFields from './IdentityModelFields'
import type { IdentityModel } from '../../api/team'
import { jsonResponse } from '../../test/helpers'

// Issue #1087 model-override fields. The component edits cli/model/effort
// with shape hints only, reports onChange(null) when everything is cleared
// (inherit), surfaces provider-level login observations read-only with an
// explicit "no pre-save capability validation exists" notice, and keeps the
// draft editable when /api/status fails.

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

  it('surfaces provider login observations read-only with the no-validation notice', async () => {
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
                model_logins: [{ id: 'openai', state: 'ready' }],
              },
            },
            {
              id: 'r2',
              online: false,
              capabilities: {
                model_logins: [{ id: 'openai', state: 'ready' }],
              },
            },
          ]),
        )
      }),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    await waitFor(() => {
      expect(screen.getByTestId('model-availability').textContent).toContain('openai 1 在线')
    })
    const note = screen.getByTestId('model-availability').textContent!
    expect(note).toContain('provider 级')
    expect(note).toContain('没有保存前的 CLI/模型能力校验接口')
    // Offline runners are never counted.
    expect(note).not.toContain('2 在线')
  })

  it('says login observations are unknown when no online runner reported any', async () => {
    const onChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(statusWith([{ id: 'legacy', online: true }]))),
    )
    render(<IdentityModelFields value={null} onChange={onChange} />)
    await waitFor(() => {
      expect(screen.getByTestId('model-availability').textContent).toContain('未上报模型登录观测')
    })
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
