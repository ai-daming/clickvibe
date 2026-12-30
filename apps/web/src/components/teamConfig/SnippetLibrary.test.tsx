import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import SnippetLibrary from './SnippetLibrary'
import { ApiError } from '../../api/client'
import type { PromptSnippet, SnippetReferences } from '../../api/team'
import { createSnippet, deleteSnippet, getSnippetReferences, updateSnippet } from '../../api/team'

// Issue #1087 (Wave 2, snippet slice): snippet CRUD against the real
// client contracts — create/edit/delete report the immediate canonical
// list through onSnippetsChange, server conflicts and read failures keep
// the user's input / list intact with a visible error and retry, and every
// card shows its reference scopes.

vi.mock('../../api/team', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../api/team')>()),
  createSnippet: vi.fn(),
  updateSnippet: vi.fn(),
  deleteSnippet: vi.fn(),
  getSnippetReferences: vi.fn(),
}))

const mocked = {
  createSnippet: vi.mocked(createSnippet),
  updateSnippet: vi.mocked(updateSnippet),
  deleteSnippet: vi.mocked(deleteSnippet),
  getSnippetReferences: vi.mocked(getSnippetReferences),
}

function snippet(partial: Partial<PromptSnippet> = {}): PromptSnippet {
  return {
    id: 'go-test',
    name: 'Go 测试规范',
    description: '仓库 Go 包的测试要求',
    tags: ['Go', '测试'],
    body: '1. 每个改动包必须有针对性测试',
    version: '3',
    updated_at: '2026-02-11T08:00:00Z',
    ...partial,
  }
}

const base = [snippet(), snippet({ id: 'web-qa', name: '前端验收规范', tags: ['前端'], version: '1', body: '前端改动先跑定向 Vitest 与构建' })]

function refs(id: string, list: string[]): SnippetReferences {
  return { snippet_id: id, refs: list }
}

function renderLibrary(snippets: PromptSnippet[] = base, props: Partial<Parameters<typeof SnippetLibrary>[0]> = {}) {
  const onSnippetsChange = vi.fn()
  render(
    <SnippetLibrary
      snippets={snippets}
      snippetsReady={props.snippetsReady ?? true}
      loadError={props.loadError ?? null}
      onSnippetsChange={props.onSnippetsChange ?? onSnippetsChange}
    />,
  )
  return { onSnippetsChange }
}

beforeEach(() => {
  vi.clearAllMocks()
  mocked.getSnippetReferences.mockImplementation(async (id: string) => refs(id, []))
})

describe('SnippetLibrary (#1087)', () => {
  it('shows loading placeholder until the list is ready', () => {
    renderLibrary(base, { snippetsReady: false })
    expect(screen.getByText('正在加载全局规范片段库…')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '新增规范片段' })).toBeNull()
  })

  it('renders each snippet card with tags, body and reference scopes', async () => {
    mocked.getSnippetReferences.mockImplementation(async (id: string) =>
      refs(id, id === 'go-test' ? ['lead（全局）', 'clickvibe/worker'] : []),
    )
    renderLibrary()
    expect(screen.getByText('Go 测试规范')).toBeInTheDocument()
    expect(screen.getByText('#Go')).toBeInTheDocument()
    expect(screen.getByText('1. 每个改动包必须有针对性测试')).toBeInTheDocument()
    expect(await screen.findByText('引用范围：lead（全局）、clickvibe/worker')).toBeInTheDocument()
    expect(await screen.findByText('引用范围：暂无身份引用')).toBeInTheDocument()
    expect(mocked.getSnippetReferences).toHaveBeenCalledWith('go-test')
    expect(mocked.getSnippetReferences).toHaveBeenCalledWith('web-qa')
  })

  it('retries a failed reference read in place without touching the list', async () => {
    const user = userEvent.setup()
    mocked.getSnippetReferences
      .mockRejectedValueOnce(new ApiError(500, '服务出现内部错误，请稍后重试'))
      .mockResolvedValueOnce(refs('go-test', ['lead（全局）']))
    renderLibrary([snippet()])
    expect(await screen.findByText(/引用范围加载失败/)).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '重试' }))
    expect(await screen.findByText('引用范围：lead（全局）')).toBeInTheDocument()
    expect(mocked.getSnippetReferences).toHaveBeenCalledTimes(2)
  })

  it('creates a snippet and reports the appended canonical list', async () => {
    const user = userEvent.setup()
    const created = snippet({ id: 'new-sn', name: '新规范', tags: ['通用'], version: '1' })
    mocked.createSnippet.mockResolvedValueOnce(created)
    const { onSnippetsChange } = renderLibrary()
    await user.click(screen.getByRole('button', { name: '新增规范片段' }))
    const dialog = screen.getByRole('dialog', { name: '新增规范片段' })
    await user.type(dialog.querySelector('input[placeholder="如 go-test"]')!, 'new-sn')
    await user.type(screen.getByLabelText('名称'), '新规范')
    await user.type(screen.getByLabelText(/标签/), '通用, 测试')
    await user.type(screen.getByLabelText('规范正文'), '1. 正文')
    await user.click(screen.getByRole('button', { name: '保存片段' }))
    await waitFor(() => expect(onSnippetsChange).toHaveBeenCalledTimes(1))
    expect(mocked.createSnippet).toHaveBeenCalledWith({
      id: 'new-sn',
      name: '新规范',
      description: undefined,
      tags: ['通用', '测试'],
      body: '1. 正文',
    })
    expect(onSnippetsChange).toHaveBeenCalledWith([...base, created])
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('keeps the create draft and shows the error on a server conflict (409)', async () => {
    const user = userEvent.setup()
    mocked.createSnippet.mockRejectedValueOnce(new ApiError(409, '片段标识已存在'))
    const { onSnippetsChange } = renderLibrary()
    await user.click(screen.getByRole('button', { name: '新增规范片段' }))
    await user.type(screen.getByPlaceholderText('如 go-test'), 'dup')
    await user.type(screen.getByLabelText('名称'), '重复片段')
    await user.type(screen.getByLabelText('规范正文'), '正文')
    await user.click(screen.getByRole('button', { name: '保存片段' }))
    expect(await screen.findByText(/保存失败：片段标识已存在/)).toBeInTheDocument()
    // Draft retained: the dialog is still open with the typed values.
    expect(screen.getByRole('dialog')).toBeInTheDocument()
    expect(screen.getByLabelText('名称')).toHaveValue('重复片段')
    expect(screen.getByLabelText('规范正文')).toHaveValue('正文')
    expect(onSnippetsChange).not.toHaveBeenCalled()
    // Retry succeeds and reports the canonical list.
    mocked.createSnippet.mockResolvedValueOnce(snippet({ id: 'dup', name: '重复片段', body: '正文' }))
    await user.click(screen.getByRole('button', { name: '保存片段' }))
    await waitFor(() => expect(onSnippetsChange).toHaveBeenCalledTimes(1))
    expect(mocked.createSnippet).toHaveBeenCalledTimes(2)
  })

  it('edits a snippet in place, omitting the body id on update', async () => {
    const user = userEvent.setup()
    const saved = snippet({ name: 'Go 测试规范（改）', version: '4' })
    mocked.updateSnippet.mockResolvedValueOnce(saved)
    const { onSnippetsChange } = renderLibrary()
    await user.click(screen.getAllByRole('button', { name: '编辑' })[0])
    const dialog = screen.getByRole('dialog', { name: /编辑规范片段/ })
    expect(dialog.querySelector('input[placeholder="如 go-test"]')).toHaveValue('go-test')
    expect((dialog.querySelector('input[placeholder="如 go-test"]') as HTMLInputElement).disabled).toBe(true)
    await user.clear(screen.getByLabelText('名称'))
    await user.type(screen.getByLabelText('名称'), 'Go 测试规范（改）')
    await user.click(screen.getByRole('button', { name: '保存片段' }))
    await waitFor(() => expect(onSnippetsChange).toHaveBeenCalledTimes(1))
    expect(mocked.updateSnippet).toHaveBeenCalledWith('go-test', {
      name: 'Go 测试规范（改）',
      description: '仓库 Go 包的测试要求',
      tags: ['Go', '测试'],
      body: '1. 每个改动包必须有针对性测试',
    })
    expect(onSnippetsChange).toHaveBeenCalledWith([saved, base[1]])
  })

  it('keeps the edit draft when the update fails, then succeeds on retry', async () => {
    const user = userEvent.setup()
    mocked.updateSnippet
      .mockRejectedValueOnce(new ApiError(500, '服务出现内部错误，请稍后重试'))
      .mockResolvedValueOnce(snippet({ version: '4' }))
    const { onSnippetsChange } = renderLibrary()
    await user.click(screen.getAllByRole('button', { name: '编辑' })[0])
    await user.type(screen.getByLabelText('规范正文'), '（补充）')
    await user.click(screen.getByRole('button', { name: '保存片段' }))
    expect(await screen.findByText(/保存失败/)).toBeInTheDocument()
    expect(screen.getByLabelText('规范正文')).toHaveValue('1. 每个改动包必须有针对性测试（补充）')
    expect(onSnippetsChange).not.toHaveBeenCalled()
    await user.click(screen.getByRole('button', { name: '保存片段' }))
    await waitFor(() => expect(onSnippetsChange).toHaveBeenCalledTimes(1))
    expect(mocked.updateSnippet).toHaveBeenCalledTimes(2)
  })

  it('deletes after confirmation and reports the filtered canonical list', async () => {
    const user = userEvent.setup()
    mocked.deleteSnippet.mockResolvedValueOnce({ ok: true, id: 'web-qa' })
    const { onSnippetsChange } = renderLibrary()
    const row = screen.getByText('前端验收规范').closest('li')!
    await user.click(within(row).getByRole('button', { name: '删除' }))
    await user.click(within(row).getByRole('button', { name: '确认删除' }))
    await waitFor(() => expect(onSnippetsChange).toHaveBeenCalledTimes(1))
    expect(mocked.deleteSnippet).toHaveBeenCalledWith('web-qa')
    expect(onSnippetsChange).toHaveBeenCalledWith([base[0]])
  })

  it('keeps the snippet and shows the error when deletion is refused (referenced, 409)', async () => {
    const user = userEvent.setup()
    mocked.deleteSnippet.mockRejectedValueOnce(new ApiError(409, '该片段仍被身份引用'))
    const { onSnippetsChange } = renderLibrary()
    const row = screen.getByText('前端验收规范').closest('li')!
    await user.click(within(row).getByRole('button', { name: '删除' }))
    await user.click(within(row).getByRole('button', { name: '确认删除' }))
    expect(await screen.findByText(/删除失败/)).toBeInTheDocument()
    expect(screen.getByText('前端验收规范')).toBeInTheDocument()
    expect(onSnippetsChange).not.toHaveBeenCalled()
    // The confirm row stays available for a retry.
    expect(within(row).getByRole('button', { name: '确认删除' })).toBeInTheDocument()
  })

  it('shows the empty state when the ready list has no snippets', () => {
    mocked.getSnippetReferences.mockClear()
    renderLibrary([])
    expect(screen.getByText(/片段库为空/)).toBeInTheDocument()
    expect(mocked.getSnippetReferences).not.toHaveBeenCalled()
  })
})

