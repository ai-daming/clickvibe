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
  setProjectDefaultModel: vi.fn(),
  clearProjectDefaultModel: vi.fn(),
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

  it('retry after a failed save submits the CURRENT draft, not the failed snapshot', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    const promptBox = await screen.findByDisplayValue('写手提示词')
    await user.type(promptBox, '旧值')
    api.updateGlobalIdentity.mockRejectedValue(new ApiError(400, 'invalid tool name "nope"'))
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(await screen.findByRole('alert')).toBeTruthy()

    // The user fixes the input after the failure, then hits 重试.
    const editedBox = screen.getByDisplayValue('写手提示词旧值')
    await user.type(editedBox, '，修正后的新值')
    api.updateGlobalIdentity.mockClear()
    api.updateGlobalIdentity.mockResolvedValue(globalIdentity({ id: 'custom-writer', prompt: 'x' }))
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => {
      expect(api.updateGlobalIdentity).toHaveBeenCalledTimes(1)
    })
    const body = api.updateGlobalIdentity.mock.calls[0][1] as TeamIdentity
    expect(body.prompt).toBe('写手提示词旧值，修正后的新值')
    // Success settles: the failed-save alert is gone (the editor reseeds
    // from the stored record after a successful write).
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('retry is scoped to the selection that failed: switching identity cannot retry into another one', async () => {
    api.listProjectIdentities.mockResolvedValue(projectView)
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await screen.findByDisplayValue('写手提示词')
    api.updateGlobalIdentity.mockRejectedValue(new ApiError(400, 'boom'))
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(await screen.findByRole('alert')).toBeTruthy()

    // Switching identity clears the failed-save retry for the old selection.
    await user.click(screen.getByRole('button', { name: /Lead/ }))
    expect(await screen.findByLabelText('身份编辑')).toBeTruthy()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    expect(await screen.findByDisplayValue('写手提示词')).toBeTruthy()
    // The draft survived, but the stale alert/retry entry is gone.
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull()

    // A fresh failure on the same selection retries with the current draft.
    const promptBox = screen.getByDisplayValue('写手提示词')
    await user.type(promptBox, '续')
    api.updateGlobalIdentity.mockClear()
    api.updateGlobalIdentity.mockRejectedValueOnce(new ApiError(400, 'boom'))
    api.updateGlobalIdentity.mockResolvedValue(globalIdentity({ id: 'custom-writer' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(await screen.findByRole('alert')).toBeTruthy()
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => {
      expect(api.updateGlobalIdentity).toHaveBeenCalledTimes(2)
    })
    const body = api.updateGlobalIdentity.mock.calls[1][1] as TeamIdentity
    expect(body.prompt).toBe('写手提示词续')
  })

  it('names the delete operation on failure, keeps the draft and retries the delete', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await screen.findByDisplayValue('写手提示词')
    api.deleteGlobalIdentity.mockRejectedValueOnce(
      new ApiError(409, 'identity is still referenced by a project overlay'),
    )
    await user.click(screen.getByRole('button', { name: '删除身份' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('删除身份失败')
    expect(alert.textContent).toContain('identity is still referenced by a project overlay')
    expect(alert.textContent).not.toContain('保存失败')
    // The failed delete keeps the selection and its draft intact.
    expect(screen.getByDisplayValue('写手提示词')).toBeTruthy()

    api.deleteGlobalIdentity.mockResolvedValue({ ok: true, id: 'custom-writer' })
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => {
      expect(api.deleteGlobalIdentity).toHaveBeenCalledTimes(2)
    })
    expect(api.deleteGlobalIdentity).toHaveBeenLastCalledWith('custom-writer')
  })

  it('names the restore-inheritance operation on failure, keeps the draft and retries the overlay delete', async () => {
    api.listProjectIdentities.mockResolvedValue(projectView)
    const user = await renderReady()
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    await waitFor(() => {
      expect(api.listProjectIdentities).toHaveBeenCalledWith('demo')
    })
    await user.click(within(screen.getByLabelText('身份列表')).getByRole('button', { name: /Worker/ }))
    expect(await screen.findByText('项目定制方式')).toBeTruthy()
    await user.type(screen.getByLabelText(/项目追加提示词/), '未保存补充')
    api.deleteProjectOverlay.mockRejectedValueOnce(new ApiError(500, 'overlay delete failed'))
    await user.click(screen.getByRole('button', { name: '恢复完全继承（删除项目覆盖）' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('恢复完全继承失败')
    expect(alert.textContent).toContain('overlay delete failed')
    expect(alert.textContent).not.toContain('保存失败')
    expect(screen.getByDisplayValue('未保存补充')).toBeTruthy()

    api.deleteProjectOverlay.mockResolvedValue({ ok: true, id: 'worker' })
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => {
      expect(api.deleteProjectOverlay).toHaveBeenCalledTimes(2)
    })
    expect(api.deleteProjectOverlay).toHaveBeenLastCalledWith('demo', 'worker')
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

  it('ignores a slow stale preview response after the selection changes', async () => {
    let resolveWriter!: (r: IdentityPreviewResponse) => void
    const user = await renderReady()
    api.previewIdentity.mockImplementation(async (req: { id: string }) => {
      if (req.id === 'custom-writer') {
        return new Promise<IdentityPreviewResponse>((res) => {
          resolveWriter = res
        })
      }
      return previewResponse(req.id, 'worker')
    })
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await waitFor(() => {
      expect(api.previewIdentity).toHaveBeenCalledWith({ id: 'custom-writer' })
    })
    // Switch away while the writer preview is still in flight.
    await user.click(screen.getByRole('button', { name: /Lead/ }))
    expect(await screen.findByText('L1 系统底座（服务器存储版本）')).toBeTruthy()
    // The stale writer response arrives now and must not replace the
    // Lead preview nor clear the settled state.
    resolveWriter(previewResponse('custom-writer', 'worker'))
    await waitFor(() => {
      expect(api.previewIdentity.mock.calls.filter((c) => c[0].id === 'custom-writer')).toHaveLength(1)
    })
    expect(api.previewIdentity).toHaveBeenLastCalledWith({ id: 'lead' })
    expect(screen.getByText('L1 系统底座（服务器存储版本）')).toBeTruthy()
  })

  it('scopes project load errors per project: an error on one project does not block another', async () => {
    api.listProjectIdentities.mockImplementation(async (project: string) => {
      if (project === 'demo') throw new ApiError(500, 'demo load failed')
      return projectView
    })
    api.getProjects.mockResolvedValue({ projects: ['demo', 'beta'] })
    api.listGlobalIdentities.mockResolvedValue({ identities: globalList })
    const user = userEvent.setup()
    render(<IdentitySettings snippets={[snippet]} snippetsReady />)
    await waitFor(() => {
      expect(screen.getByRole('tab', { name: 'beta' })).toBeTruthy()
    })
    // demo fails, showing its own retryable error.
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    expect(await screen.findByRole('alert')).toBeTruthy()
    // Switching to beta must still trigger its own initial load.
    await user.click(screen.getByRole('tab', { name: 'beta' }))
    await waitFor(() => {
      expect(api.listProjectIdentities).toHaveBeenCalledWith('beta')
    })
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('asks before discarding an unsaved new identity when switching selection', async () => {
    const confirm = vi.fn(() => true)
    vi.stubGlobal('confirm', confirm)
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    await user.type(screen.getByRole('dialog', { name: '新增身份' }).querySelector('input')!, '新助手')
    await user.click(screen.getByRole('button', { name: '创建草稿' }))
    const promptBox = await screen.findByLabelText(/层 2：专业提示词/)
    await user.type(promptBox, '草稿内容')

    // Declining keeps the pending draft in place.
    confirm.mockReturnValue(false)
    await user.click(screen.getByRole('button', { name: /Worker/ }))
    expect(confirm).toHaveBeenCalledOnce()
    expect(within(screen.getByLabelText('身份列表')).getByText('未保存')).toBeTruthy()
    expect(screen.getByDisplayValue('新助手')).toBeTruthy()
    expect(screen.getByDisplayValue('草稿内容')).toBeTruthy()

    // Confirming discards the pending draft and selects the identity.
    confirm.mockReturnValue(true)
    await user.click(screen.getByRole('button', { name: /Worker/ }))
    await waitFor(() => {
      expect(within(screen.getByLabelText('身份列表')).queryByText('未保存')).toBeNull()
    })
    vi.unstubAllGlobals()
  })

  it('refetches the stored preview after a successful save', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await screen.findByText('L1 系统底座（服务器存储版本）')
    const callsAfterSelect = api.previewIdentity.mock.calls.length
    api.updateGlobalIdentity.mockResolvedValue(globalIdentity({ id: 'custom-writer' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(api.updateGlobalIdentity).toHaveBeenCalledOnce()
      expect(api.previewIdentity.mock.calls.length).toBeGreaterThan(callsAfterSelect)
    })
    expect(api.previewIdentity).toHaveBeenLastCalledWith({ id: 'custom-writer' })
  })

  // #1087 regression: a write in flight must lock every control that could
  // rewrite or switch the identity draft. A deferred promise keeps the
  // request pending so the locked state is observable mid-flight.
  function deferred<T>(): { promise: Promise<T>; resolve: (v: T) => void; reject: (e: Error) => void } {
    let resolve!: (v: T) => void
    let reject!: (e: Error) => void
    const promise = new Promise<T>((res, rej) => {
      resolve = res
      reject = rej
    })
    return { promise, resolve, reject }
  }

  it('locks draft editing, switching and creating while a save is in flight', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    const promptBox = await screen.findByDisplayValue('写手提示词')
    await user.type(promptBox, '（飞行中）')

    const gate = deferred<TeamIdentity>()
    api.updateGlobalIdentity.mockReturnValue(gate.promise)
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(screen.getByRole('button', { name: '保存中…' })).toBeTruthy()

    // Draft-rewriting controls are disabled mid-flight.
    expect(screen.getByLabelText('启用')).toHaveProperty('disabled', true)
    expect(screen.getByDisplayValue('写手提示词（飞行中）')).toHaveProperty('disabled', true)
    expect(screen.getByLabelText('名称')).toHaveProperty('disabled', true)
    const snippetFieldset = screen.getByText('挂载全局规范片段').closest('fieldset')!
    expect(within(snippetFieldset).getAllByRole('checkbox')[0]).toHaveProperty('disabled', true)
    // Scope and identity switching plus 新建 are disabled mid-flight.
    expect(screen.getByRole('tab', { name: 'demo' })).toHaveProperty('disabled', true)
    expect(screen.getByRole('button', { name: '+ 新增身份' })).toHaveProperty('disabled', true)
    expect(screen.getByRole('button', { name: /Lead/ })).toHaveProperty('disabled', true)
    // Exactly one request was sent and it was not re-sent.
    expect(api.updateGlobalIdentity).toHaveBeenCalledTimes(1)

    // Completing the request unlocks everything and reseeds the editor.
    gate.resolve(globalIdentity({ id: 'custom-writer', prompt: '已保存' }))
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '保存' })).toBeTruthy()
    })
    expect(screen.getByLabelText('名称')).toHaveProperty('disabled', false)
    expect(screen.getByRole('tab', { name: 'demo' })).toHaveProperty('disabled', false)
    expect(screen.getByRole('button', { name: '+ 新增身份' })).toHaveProperty('disabled', false)
    expect(api.updateGlobalIdentity).toHaveBeenCalledTimes(1)
  })

  it('unlocks and keeps the draft when the in-flight save fails', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    const promptBox = await screen.findByDisplayValue('写手提示词')
    await user.type(promptBox, '（飞行中失败）')

    const gate = deferred<TeamIdentity>()
    api.updateGlobalIdentity.mockReturnValue(gate.promise)
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(screen.getByRole('button', { name: '保存中…' })).toBeTruthy()

    gate.reject(new ApiError(400, 'invalid tool name "nope"'))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('保存失败')
    // Controls unlock again and the unsaved draft survives the failure.
    expect(screen.getByLabelText('名称')).toHaveProperty('disabled', false)
    expect(screen.getByDisplayValue('写手提示词（飞行中失败）')).toBeTruthy()
    expect(screen.getByRole('button', { name: '重试' })).toBeTruthy()
  })

  it('a confirmed discard does not revive the old pending draft when recreating the same name', async () => {
    const confirm = vi.fn(() => true)
    vi.stubGlobal('confirm', confirm)
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    await user.type(screen.getByRole('dialog', { name: '新增身份' }).querySelector('input')!, '新助手')
    await user.click(screen.getByRole('button', { name: '创建草稿' }))
    const promptBox = await screen.findByLabelText(/层 2：专业提示词/)
    await user.type(promptBox, '被放弃的旧输入')

    // Confirm the discard when switching selection, then recreate the same name.
    await user.click(screen.getByRole('button', { name: /Worker/ }))
    await waitFor(() => {
      expect(within(screen.getByLabelText('身份列表')).queryByText('未保存')).toBeNull()
    })
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    await user.type(screen.getByRole('dialog', { name: '新增身份' }).querySelector('input')!, '新助手')
    await user.click(screen.getByRole('button', { name: '创建草稿' }))
    const freshBox = await screen.findByLabelText(/层 2：专业提示词/)
    expect((freshBox as HTMLTextAreaElement).value).toBe('')
    vi.unstubAllGlobals()
  })

  it('keeps the old pending draft when the replace confirmation is declined from the create modal', async () => {
    const confirm = vi.fn(() => true)
    vi.stubGlobal('confirm', confirm)
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    await user.type(screen.getByRole('dialog', { name: '新增身份' }).querySelector('input')!, '新助手')
    await user.click(screen.getByRole('button', { name: '创建草稿' }))
    const promptBox = await screen.findByLabelText(/层 2：专业提示词/)
    await user.type(promptBox, '旧草稿正文')

    // Reopen the create modal while the first draft is still unsaved.
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    const dialog = screen.getByRole('dialog', { name: '新增身份' })
    await user.type(dialog.querySelector('input')!, '另一个助手')

    // Declining the replacement keeps the old draft and the modal open.
    confirm.mockReturnValue(false)
    await user.click(screen.getByRole('button', { name: '创建草稿' }))
    expect(confirm).toHaveBeenCalledOnce()
    expect(screen.getByRole('dialog', { name: '新增身份' })).toBeTruthy()
    expect(within(screen.getByLabelText('身份列表')).getByText('未保存')).toBeTruthy()

    // Cancel the modal; the old draft must still be intact.
    await user.click(screen.getByRole('button', { name: '取消' }))
    expect(screen.queryByRole('dialog', { name: '新增身份' })).toBeNull()
    expect(screen.getByDisplayValue('新助手')).toBeTruthy()
    expect(screen.getByDisplayValue('旧草稿正文')).toBeTruthy()
    vi.unstubAllGlobals()
  })

  it('a confirmed same-name replacement from the create modal drops the old draft body', async () => {
    const confirm = vi.fn(() => true)
    vi.stubGlobal('confirm', confirm)
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    await user.type(screen.getByRole('dialog', { name: '新增身份' }).querySelector('input')!, '同名助手')
    await user.click(screen.getByRole('button', { name: '创建草稿' }))
    const promptBox = await screen.findByLabelText(/层 2：专业提示词/)
    await user.type(promptBox, '被替换的旧正文')

    // Reopen the modal and create the same name again; confirming replaces it.
    await user.click(screen.getByRole('button', { name: '+ 新增身份' }))
    const dialog = screen.getByRole('dialog', { name: '新增身份' })
    await user.type(dialog.querySelector('input')!, '同名助手')
    await user.click(screen.getByRole('button', { name: '创建草稿' }))
    expect(confirm).toHaveBeenCalledOnce()
    expect(screen.queryByRole('dialog', { name: '新增身份' })).toBeNull()
    const freshBox = await screen.findByLabelText(/层 2：专业提示词/)
    expect((freshBox as HTMLTextAreaElement).value).toBe('')
    expect(screen.queryByDisplayValue('被替换的旧正文')).toBeNull()
    vi.unstubAllGlobals()
  })

  it('shows the project fallback tier on project switch and locks scope tabs during its save', async () => {
    let resolveSave!: (v: { ok: boolean; matched_runners: string[] }) => void
    const pending = new Promise<{ ok: boolean; matched_runners: string[] }>((res) => {
      resolveSave = res
    })
    api.listProjectIdentities.mockResolvedValue({
      ...projectView,
      default: { cli: 'codex', model: 'gpt-x' },
    })
    api.setProjectDefaultModel.mockReturnValue(pending)
    const user = await renderReady()
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    const fallback = await screen.findByTestId('project-fallback-model')
    expect(within(fallback).getByText('本项目兜底模型（demo）')).toBeTruthy()
    const modelBox = await within(fallback).findByDisplayValue('gpt-x')
    await user.clear(modelBox)
    await user.type(modelBox, 'gpt-y')
    await user.click(within(fallback).getByRole('button', { name: '保存本项目兜底' }))
    expect(api.setProjectDefaultModel).toHaveBeenCalledWith('demo', { cli: 'codex', model: 'gpt-y' })
    // In-flight project fallback save locks the scope switch too.
    expect(screen.getByRole('tab', { name: '全局默认' })).toHaveProperty('disabled', true)
    expect(screen.getByRole('tab', { name: 'demo' })).toHaveProperty('disabled', true)
    resolveSave({ ok: true, matched_runners: ['runner-a'] })
    await waitFor(() => {
      expect(screen.getByRole('tab', { name: '全局默认' })).toHaveProperty('disabled', false)
    })
  })

  it('shows 422 capability diagnostics for an identity save, keeps the draft and retries the latest model', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await screen.findByDisplayValue('写手提示词')
    const cliBox = screen.getByPlaceholderText('如 codex / claude / pi')
    const modelBox = screen.getByPlaceholderText('如 glm-5.3 或 provider/model')
    await user.type(cliBox, 'codex')
    await user.type(modelBox, 'missing-model')
    api.updateGlobalIdentity.mockRejectedValueOnce(
      new ApiError(422, '请求失败（422）', undefined, {
        error: '项目 demo 没有满足全部必需身份模型的在线 Runner（custom-writer→codex/missing-model）',
        runners: [
          {
            runner: 'runner-a',
            state: 'unavailable',
            reason: '身份 custom-writer：缺少模型 missing-model',
          },
        ],
      }),
    )
    await user.click(screen.getByRole('button', { name: '保存' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('保存失败')
    expect(alert.textContent).toContain('custom-writer→codex/missing-model')
    expect(alert.textContent).toContain('缺少模型 missing-model')
    expect(alert.textContent).toContain('runner-a')
    // The unsaved identity draft keeps both model fields after the 422.
    expect(screen.getByDisplayValue('missing-model')).toBeTruthy()
    expect(screen.getByDisplayValue('codex')).toBeTruthy()

    // Fix the model, then retry: the Server receives the current draft.
    const fixed = screen.getByDisplayValue('missing-model')
    await user.clear(fixed)
    await user.type(fixed, 'gpt-fixed')
    api.updateGlobalIdentity.mockResolvedValueOnce(globalIdentity({ id: 'custom-writer' }))
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => {
      expect(api.updateGlobalIdentity).toHaveBeenCalledTimes(2)
    })
    const body = api.updateGlobalIdentity.mock.calls[1][1] as TeamIdentity
    expect(body.model).toMatchObject({ cli: 'codex', model: 'gpt-fixed' })
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull()
    })
  })

  // #1087 regression: a failed delete/restart-style retry must never
  // re-run its DELETE after the user edited the draft — the new edits
  // would be wiped on success. Editing drops the stale plan/notice and
  // the regular save takes over.
  it('drops a stale delete retry after the draft is edited; the regular save takes over', async () => {
    const user = await renderReady()
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await screen.findByDisplayValue('写手提示词')
    api.deleteGlobalIdentity.mockRejectedValue(new ApiError(409, 'still referenced'))
    await user.click(screen.getByRole('button', { name: '删除身份' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('删除身份失败')
    expect(screen.getByRole('button', { name: '重试' })).toBeTruthy()

    // Editing the failed selection invalidates the old destructive retry.
    await user.type(screen.getByDisplayValue('写手提示词'), '（编辑后的新内容）')
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull()
    })
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull()
    expect(api.deleteGlobalIdentity).toHaveBeenCalledTimes(1)

    // The edited draft goes through the regular save instead.
    api.updateGlobalIdentity.mockResolvedValue(globalIdentity({ id: 'custom-writer', prompt: 'x' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(api.updateGlobalIdentity).toHaveBeenCalledTimes(1)
    })
    const body = api.updateGlobalIdentity.mock.calls[0][1] as TeamIdentity
    expect(body.prompt).toBe('写手提示词（编辑后的新内容）')
    expect(api.deleteGlobalIdentity).toHaveBeenCalledTimes(1)
  })

  // #1087 regression: a project-view read that was started before a
  // fallback-model write commits must not land afterwards and restore the
  // old default over the freshly committed one.
  it('a project read overlapping a committed fallback write cannot restore the old default', async () => {
    let resolveIdentitySave!: (v: TeamIdentity) => void
    const identitySave = new Promise<TeamIdentity>((res) => { resolveIdentitySave = res })
    let resolveStaleRead!: (v: ProjectIdentitiesView) => void
    const staleRead = new Promise<ProjectIdentitiesView>((res) => { resolveStaleRead = res })
    void staleRead
    const viewOld: ProjectIdentitiesView = {
      ...projectView,
      default: { cli: 'codex', model: 'old-model' },
    }
    api.listProjectIdentities
      .mockResolvedValueOnce(viewOld) // initial project view on scope switch
      .mockReturnValueOnce(staleRead) // refresh after the identity save
    api.updateProjectIdentity.mockReturnValue(identitySave)
    api.setProjectDefaultModel.mockResolvedValue({ ok: true, matched_runners: ['runner-a'] })
    const user = await renderReady()
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    await screen.findByTestId('project-fallback-model')

    // Save an identity edit; its afterSave refresh (the stale read) hangs.
    await user.click(within(screen.getByLabelText('身份列表')).getByRole('button', { name: /项目专属身份/ }))
    const promptBox = await screen.findByDisplayValue('项目专属提示词')
    await user.type(promptBox, '新')
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(api.updateProjectIdentity).toHaveBeenCalled()
    })
    resolveIdentitySave(globalIdentity({ id: 'proj-only', prompt: '项目专属提示词新' }))
    await waitFor(() => {
      // The afterSave refresh is now the pending stale read.
      expect(api.listProjectIdentities).toHaveBeenCalledTimes(2)
    })

    // Commit a fallback save while that read is still in flight.
    const fallback = screen.getByTestId('project-fallback-model')
    const modelBox = await within(fallback).findByDisplayValue('old-model')
    await user.clear(modelBox)
    await user.type(modelBox, 'new-model')
    await user.click(within(fallback).getByRole('button', { name: '保存本项目兜底' }))
    await waitFor(() => {
      expect(within(fallback).getByTestId('project-fallback-success')).toBeTruthy()
    })
    expect(within(fallback).getByTestId('project-fallback-success').textContent).toContain('已保存')

    // The pre-write read now lands with the OLD default: it must be dropped.
    resolveStaleRead(viewOld)
    await waitFor(() => {
      expect(within(fallback).getByDisplayValue('new-model')).toBeTruthy()
    })
    expect(within(fallback).queryByDisplayValue('old-model')).toBeNull()
    expect(within(fallback).getByTestId('project-fallback-success')).toBeTruthy()
  })

  // #1087 regression: after a successful identity save, its refresh must
  // land even around fallback-model writes — a failed fallback write must
  // not discard the refreshed identity list, and a successful one keeps the
  // locally committed default while still accepting the fresh identities.
  it('keeps an identity save refresh around failed and then successful fallback writes', async () => {
    let resolveRefresh!: (v: ProjectIdentitiesView) => void
    const refresh = new Promise<ProjectIdentitiesView>((res) => { resolveRefresh = res })
    const viewOld: ProjectIdentitiesView = {
      ...projectView,
      default: { cli: 'codex', model: 'old-model' },
    }
    api.listProjectIdentities
      .mockResolvedValueOnce(viewOld) // initial project view on scope switch
      .mockReturnValueOnce(refresh) // refresh after the identity save
    api.updateProjectIdentity.mockResolvedValue(globalIdentity({ id: 'proj-only', prompt: '新提示词' }))
    const user = await renderReady()
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    const fallback = await screen.findByTestId('project-fallback-model')
    await within(fallback).findByDisplayValue('old-model')

    // Save the local identity; its afterSave refresh hangs in flight.
    await user.click(within(screen.getByLabelText('身份列表')).getByRole('button', { name: /项目专属身份/ }))
    const promptBox = await screen.findByDisplayValue('项目专属提示词')
    await user.type(promptBox, '新')
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(api.listProjectIdentities).toHaveBeenCalledTimes(2)
    })

    // First a fallback write FAILS: it must not invalidate the pending read.
    api.setProjectDefaultModel.mockRejectedValueOnce(new ApiError(500, 'fallback save failed'))
    const modelBox = await within(fallback).findByDisplayValue('old-model')
    await user.clear(modelBox)
    await user.type(modelBox, 'new-model')
    await user.click(within(fallback).getByRole('button', { name: '保存本项目兜底' }))
    expect((await within(fallback).findByRole('alert')).textContent).toContain('fallback save failed')

    // The refresh lands: new prompt (identity list refreshed), old default.
    resolveRefresh({ ...viewOld, local: [globalIdentity({ id: 'proj-only', name: '项目专属身份', role: 'worker', prompt: '新提示词' })] })
    await waitFor(() => {
      expect(screen.getByDisplayValue('新提示词')).toBeTruthy()
    })
    expect(within(fallback).getByDisplayValue('new-model')).toBeTruthy() // the failed draft survives

    // Now the fallback save SUCCEEDS: default patches to the committed value
    // while the refreshed identity list stays.
    api.setProjectDefaultModel.mockResolvedValueOnce({ ok: true, matched_runners: [] })
    await user.click(within(fallback).getByRole('button', { name: '保存本项目兜底' }))
    await waitFor(() => {
      expect(within(fallback).getByTestId('project-fallback-success')).toBeTruthy()
    })
    expect(within(fallback).getByDisplayValue('new-model')).toBeTruthy()
    expect(screen.getByDisplayValue('新提示词')).toBeTruthy()
  })

  // #1087 regression: a write issued from project B (or the global scope)
  // must not invalidate project A's read that is still in flight — the old
  // global write sequence dropped A's ordinary read when B saved.
  it('a fallback write in B does not drop project A still-loading read', async () => {
    let resolveDemoRead!: (v: ProjectIdentitiesView) => void
    const demoRead = new Promise<ProjectIdentitiesView>((res) => { resolveDemoRead = res })
    api.getProjects.mockResolvedValue({ projects: ['demo', 'beta'] })
    api.listProjectIdentities
      .mockReturnValueOnce(demoRead) // demo's initial read stays pending
      .mockResolvedValueOnce({ ...projectView, default: { cli: 'codex', model: 'beta-model' } }) // beta's initial read
    api.setProjectDefaultModel.mockResolvedValue({ ok: true, matched_runners: [] })
    api.clearProjectDefaultModel.mockResolvedValue({ ok: true, matched_runners: [] })
    const user = userEvent.setup()
    render(<IdentitySettings snippets={[snippet]} snippetsReady />)
    await waitFor(() => {
      expect(screen.getByRole('tab', { name: 'demo' })).toBeTruthy()
    })

    // Open demo (read pending), then switch to beta and save a fallback there.
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    await user.click(screen.getByRole('tab', { name: 'beta' }))
    const betaFallback = await screen.findByTestId('project-fallback-model')
    expect(within(betaFallback).getByText('本项目兜底模型（beta）')).toBeTruthy()
    await user.click(within(betaFallback).getByRole('button', { name: '清除本项目兜底' }))
    await waitFor(() => {
      expect(within(betaFallback).getByTestId('project-fallback-success')).toBeTruthy()
    })

    // Demo's read lands after beta's write: it must be applied, not dropped.
    resolveDemoRead(projectView)
    await waitFor(() => {
      expect(api.listProjectIdentities).toHaveBeenCalledTimes(2)
    })
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    expect(
      await within(screen.getByLabelText('身份列表')).findByRole('button', { name: /项目专属身份/ }),
    ).toBeTruthy()
  })

  // #1087: identity writes and fallback-model writes are one serialized
  // lock — while a fallback save is in flight no identity write entry can
  // start, and vice versa (locked editing/scope switching).
  it('locks identity write entries while a fallback save is in flight', async () => {
    let resolveFallback!: (v: { ok: boolean; matched_runners: string[] }) => void
    const pendingFallback = new Promise<{ ok: boolean; matched_runners: string[] }>((res) => {
      resolveFallback = res
    })
    api.listProjectIdentities.mockResolvedValue({
      ...projectView,
      default: { cli: 'codex', model: 'gpt-x' },
    })
    api.setProjectDefaultModel.mockReturnValue(pendingFallback)
    const user = await renderReady()
    await user.click(screen.getByRole('tab', { name: 'demo' }))
    const fallback = await screen.findByTestId('project-fallback-model')
    const modelBox = await within(fallback).findByDisplayValue('gpt-x')
    await user.clear(modelBox)
    await user.type(modelBox, 'gpt-y')
    await user.click(within(fallback).getByRole('button', { name: '保存本项目兜底' }))
    expect(api.setProjectDefaultModel).toHaveBeenCalledTimes(1)

    // Identity-side write entries are disabled during the fallback save.
    expect(screen.getByRole('button', { name: '+ 新增身份' })).toHaveProperty('disabled', true)
    expect(screen.getByRole('tab', { name: '全局默认' })).toHaveProperty('disabled', true)
    resolveFallback({ ok: true, matched_runners: [] })
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '+ 新增身份' })).toHaveProperty('disabled', false)
    })
    expect(api.updateProjectIdentity).not.toHaveBeenCalled()
    expect(api.deleteProjectIdentity).not.toHaveBeenCalled()
  })
})
