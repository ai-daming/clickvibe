import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import IdentitySettings from './IdentitySettings'
import { ApiError } from '../../api/client'
import { jsonResponse } from '../../test/helpers'
import type {
  IdentityPreviewResponse,
  ProjectIdentitiesView,
  PromptSnippet,
  TeamIdentity,
} from '../../api/team'

// Issue #1087 acceptance for the 「团队与规范 → 成员身份与提示词」 editor.
// The network layer (../../api/team) is mocked at module level: these tests
// verify UI behaviour against the real wire contract (wire shapes mirror
// apps/internal/protocol/identity.go), never against invented endpoints.

const api = vi.hoisted(() => ({
  getProjects: vi.fn(),
  listGlobalIdentities: vi.fn(),
  listProjectIdentities: vi.fn(),
  previewIdentity: vi.fn(),
  createGlobalIdentity: vi.fn(),
  updateGlobalIdentity: vi.fn(),
  deleteGlobalIdentity: vi.fn(),
  createProjectIdentity: vi.fn(),
  updateProjectIdentity: vi.fn(),
  deleteProjectIdentity: vi.fn(),
  setProjectOverlay: vi.fn(),
  deleteProjectOverlay: vi.fn(),
}))

vi.mock('../../api/team', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../api/team')>()
  return { ...actual, ...api }
})

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

const snippet: PromptSnippet = {
  id: 'sn-git',
  name: 'Git 提交规范',
  body: '提交信息使用约定式提交。',
  version: '1',
  updated_at: '2026-01-01T00:00:00Z',
}

function globalIdentity(partial: Partial<TeamIdentity> = {}): TeamIdentity {
  return {
    id: 'worker',
    name: 'Worker',
    role: 'worker',
    prompt: '',
    snippet_ids: [],
    tools: null,
    ...partial,
  }
}

const globalList: TeamIdentity[] = [
  globalIdentity({ id: 'lead', name: 'Lead', role: 'lead' }),
  globalIdentity({ id: 'worker', name: 'Worker', role: 'worker' }),
  globalIdentity({ id: 'reviewer', name: 'Reviewer', role: 'reviewer' }),
  globalIdentity({ id: 'custom-writer', name: '写手', role: 'worker', prompt: '写手提示词' }),
]

function previewResponse(id: string, role: TeamIdentity['role']): IdentityPreviewResponse {
  return {
    id,
    role,
    model: null,
    tools: null,
    enabled: true,
    segments: [
      { kind: 'base', body: 'L1 系统底座（服务器存储版本）' },
      { kind: 'global', source: id, body: 'L2 全局（服务器存储版本）' },
      { kind: 'notice', body: '系统声明' },
    ],
  }
}

const projectView: ProjectIdentitiesView = {
  identities: globalList,
  local: [globalIdentity({ id: 'proj-only', name: '项目专属身份', role: 'worker', prompt: '项目专属提示词' })],
  overlays: {},
}

async function renderReady() {
  api.getProjects.mockResolvedValue({ projects: ['demo'] })
  api.listGlobalIdentities.mockResolvedValue({ identities: globalList })
  api.previewIdentity.mockImplementation(async (req: { id: string }) =>
    previewResponse(req.id, 'worker'),
  )
  const user = userEvent.setup()
  render(<IdentitySettings snippets={[snippet]} snippetsReady />)
  await waitFor(() => {
    expect(screen.getByRole('tab', { name: 'demo' })).toBeTruthy()
  })
  return user
}

describe('IdentitySettings', () => {
  beforeEach(() => {
    // IdentityModelFields reads /api/status itself (provider availability).
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ runners: [], teams: [], projects: [] })),
    )
  })

  afterEach(() => vi.unstubAllGlobals())

  it('gates editing behind the shell snippet list (snippetsReady=false)', async () => {
    api.getProjects.mockResolvedValue({ projects: [] })
    api.listGlobalIdentities.mockResolvedValue({ identities: [] })
    render(<IdentitySettings snippets={[]} snippetsReady={false} />)
    expect(screen.getByText('全局规范片段库加载中，身份编辑将在片段库就绪后开放。')).toBeTruthy()
    // The editor itself (scope switcher, list, modal) never renders while gated.
    expect(screen.queryByRole('button', { name: '+ 新增身份' })).toBeNull()
  })

  it('lists global identities, forbids deleting base identities, allows deleting custom ones', async () => {
    const user = await renderReady()
    expect(screen.getAllByRole('tab', { name: /全局默认|demo/ })).toHaveLength(2)
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await waitFor(() => {
      expect(api.previewIdentity).toHaveBeenCalledWith({ id: 'custom-writer' })
    })
    expect(screen.getByRole('button', { name: '删除身份' })).toBeTruthy()

    await user.click(screen.getByRole('button', { name: /Worker/ }))
    expect(await screen.findByText('基础身份不可删除')).toBeTruthy()
    expect(screen.queryByRole('button', { name: '删除身份' })).toBeNull()
  })

  it('shows the single-select role modal and creates an unsaved draft', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    const dialog = screen.getByRole('dialog', { name: '新增身份' })
    expect(dialog).toBeTruthy()
    // Exactly three single-role radio options: 协调权 / 成果产出权 / 正式评审权.
    const radios = within(dialog).getAllByRole('radio', { name: /协调权|成果产出权|正式评审权/ })
    expect(radios).toHaveLength(3)
    radios.forEach((r) => expect(r.getAttribute('type')).toBe('radio'))

    // Empty name is refused locally with a clear message.
    await user.click(within(dialog).getByRole('button', { name: '创建草稿' }))
    expect(within(dialog).getByText('请填写身份名称')).toBeTruthy()

    await user.type(within(dialog).getByLabelText('名称'), '审校助手')
    await user.click(within(dialog).getAllByRole('radio', { name: /正式评审权/ })[0])
    await user.click(within(dialog).getByRole('button', { name: '创建草稿' }))
    const list = screen.getByLabelText('身份列表')
    expect(within(list).getByText('审校助手')).toBeTruthy()
    expect(within(list).getByText('未保存')).toBeTruthy()
    // Nothing is written until 保存.
    expect(api.createGlobalIdentity).not.toHaveBeenCalled()
  })

  it('keeps the unsaved draft and offers retry when the save fails', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    const promptBox = await screen.findByDisplayValue('写手提示词')
    await user.type(promptBox, '（未保存补充）')
    api.updateGlobalIdentity.mockRejectedValue(
      new ApiError(400, 'invalid team identity: invalid tool name "nope"'),
    )
    await user.click(screen.getByRole('button', { name: '保存' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('保存失败')
    expect(alert.textContent).toContain('invalid tool name "nope"')
    expect(screen.getByRole('button', { name: '重试' })).toBeTruthy()
    // The draft survives the failed save — nothing was cleared or reloaded over it.
    expect(screen.getByDisplayValue('写手提示词（未保存补充）')).toBeTruthy()
    // Retry reuses the same save call with the same draft body.
    api.updateGlobalIdentity.mockResolvedValue(globalIdentity({ id: 'custom-writer' }))
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => {
      expect(api.updateGlobalIdentity).toHaveBeenCalledTimes(2)
    })
    const body = api.updateGlobalIdentity.mock.calls[1][1] as TeamIdentity
    expect(body.prompt).toBe('写手提示词（未保存补充）')
  })

  it('switches to a project scope: overlay editing, no-inheritance note for project-local identities', async () => {
    api.listProjectIdentities.mockResolvedValue(projectView)
    const user = await renderReady()
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    await waitFor(() => {
      expect(api.listProjectIdentities).toHaveBeenCalledWith('demo')
    })
    // The global identity in project scope offers append/override + overlay reset.
    await user.click(within(screen.getByLabelText('身份列表')).getByRole('button', { name: /Worker/ }))
    expect(await screen.findByText('项目定制方式')).toBeTruthy()
    expect(screen.getByRole('button', { name: '默认追加' })).toBeTruthy()
    expect(screen.getByRole('button', { name: '克隆独立（覆盖）' })).toBeTruthy()
    expect(screen.getByRole('button', { name: '恢复完全继承（删除项目覆盖）' })).toBeTruthy()

    // A project-exclusive identity explicitly has no global inheritance.
    await user.click(within(screen.getByLabelText('身份列表')).getByRole('button', { name: /项目专属身份/ }))
    expect(await screen.findByText('项目专属新建身份，无全局上层继承。')).toBeTruthy()
    expect(screen.queryByRole('button', { name: '克隆独立（覆盖）' })).toBeNull()
  })

  it('renders the segmented live preview: server-stored layer 1 plus draft-labelled layer 2', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    // Stored segments from POST /api/identities/preview.
    expect(await screen.findByText('L1 系统底座（服务器存储版本）')).toBeTruthy()
    // The draft layer-2 section is locally composed and visibly labelled as
    // a browser draft — never passed off as a server preview.
    const draftLabels = screen.getAllByText(/草稿（浏览器即时合成，未保存，非服务器预览）/)
    expect(draftLabels.length).toBeGreaterThan(0)
    // Editing the prompt updates the draft segment live.
    const promptBox = screen.getByDisplayValue('写手提示词')
    await user.type(promptBox, '!')
    expect(screen.getByDisplayValue('写手提示词!')).toBeTruthy()
  })
})
