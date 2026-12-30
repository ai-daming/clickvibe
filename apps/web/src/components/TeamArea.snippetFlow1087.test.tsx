import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import TeamArea from './TeamArea'
import type { IdentityPreviewResponse, PromptSnippet, TeamIdentity } from '../api/team'

// Issue #1087: real-component integration across the two sub-tabs. Unlike
// TeamArea.test.tsx (which mocks IdentitySettings and only proves snippet
// IDs are handed down), this file renders the real TeamArea + IdentitySettings
// + SnippetLibrary with the api/team boundary mocked, and walks the normal
// entry path: an identity preview shows a mounted snippet's body → the user
// edits that snippet in the library and saves → back on the identity tab the
// segment shows the new body (old body gone) and the unsaved identity draft
// survives without reloading identities.

vi.mock('../api/team', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/team')>()
  return {
    ...actual,
    listSnippets: vi.fn(),
    createSnippet: vi.fn(),
    updateSnippet: vi.fn(),
    deleteSnippet: vi.fn(),
    getSnippetReferences: vi.fn(),
    getProjects: vi.fn(),
    listGlobalIdentities: vi.fn(),
    createGlobalIdentity: vi.fn(),
    updateGlobalIdentity: vi.fn(),
    deleteGlobalIdentity: vi.fn(),
    previewIdentity: vi.fn(),
    listProjectIdentities: vi.fn(),
    createProjectIdentity: vi.fn(),
    updateProjectIdentity: vi.fn(),
    deleteProjectIdentity: vi.fn(),
    setProjectOverlay: vi.fn(),
    deleteProjectOverlay: vi.fn(),
  }
})

import * as api from '../api/team'

const mocked = vi.mocked(api)

function snippet(partial: Partial<PromptSnippet> = {}): PromptSnippet {
  return {
    id: 'go-test',
    name: 'Go 测试规范',
    body: '旧规范正文：所有测试必须用表驱动写法。',
    version: '1',
    updated_at: '2026-02-11T08:00:00Z',
    ...partial,
  }
}

const writerIdentity: TeamIdentity = {
  id: 'custom-writer',
  name: '写手',
  role: 'worker',
  prompt: '写手专业提示词',
  snippet_ids: ['go-test'],
  tools: null,
  enabled: true,
}

function previewResponse(): IdentityPreviewResponse {
  return {
    id: 'custom-writer',
    role: 'worker',
    model: null,
    tools: null,
    enabled: true,
    segments: [
      { kind: 'base', body: 'L1 系统底座（服务器存储版本）' },
      { kind: 'global', source: 'custom-writer', body: '写手专业提示词' },
      { kind: 'notice', body: '系统声明' },
    ],
  }
}

const subTabs = () => within(screen.getByRole('tablist', { name: '团队与规范子视图' }))

beforeEach(() => {
  vi.clearAllMocks()
  mocked.listSnippets.mockResolvedValue({ snippets: [snippet()] })
  mocked.getSnippetReferences.mockResolvedValue({ snippet_id: 'go-test', refs: ['写手'] })
  mocked.getProjects.mockResolvedValue({ projects: [], model_enabled: false })
  mocked.listGlobalIdentities.mockResolvedValue({ identities: [writerIdentity] })
  mocked.previewIdentity.mockResolvedValue(previewResponse())
  // IdentityModelFields reads /api/status directly for availability data.
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => new Response(JSON.stringify({ runners: [], teams: [], projects: [] }), { status: 200 })),
  )
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('TeamArea snippet edit ↔ identity preview integration (#1087)', () => {
  it('refreshes the mounted snippet body in the identity preview after a library edit, keeping the unsaved draft', async () => {
    const user = userEvent.setup()
    render(<TeamArea />)

    // Identity tab ready: select the 写手 identity and confirm the preview
    // composes the mounted snippet's original body from the snippet library
    // (the stored preview fixture itself carries no snippet segment).
    await waitFor(() => expect(screen.getByRole('button', { name: /写手/ })).toBeEnabled())
    await user.click(screen.getByRole('button', { name: /写手/ }))
    const snippetSeg = await waitFor(() => screen.getByTestId('preview-segment-snippet'))
    expect(snippetSeg).toHaveTextContent('旧规范正文：所有测试必须用表驱动写法。')

    // Unsaved identity draft: extend the layer-2 prompt in place.
    const promptBox = screen.getByLabelText('层 2：专业提示词')
    await user.type(promptBox, '（草稿补充说明）')
    expect(promptBox).toHaveValue('写手专业提示词（草稿补充说明）')

    // Normal entry: switch to the snippet library tab and edit the snippet.
    await user.click(subTabs().getByRole('tab', { name: '全局规范片段库' }))
    await user.click(screen.getAllByRole('button', { name: '编辑' })[0])
    const dialog = screen.getByRole('dialog', { name: /^编辑规范片段/ })
    const bodyBox = within(dialog).getByLabelText('规范正文')
    await user.clear(bodyBox)
    await user.type(bodyBox, '新规范正文：测试必须并行执行。')
    mocked.updateSnippet.mockResolvedValueOnce(
      snippet({ body: '新规范正文：测试必须并行执行。', version: '2', updated_at: '2026-02-12T08:00:00Z' }),
    )
    await user.click(within(dialog).getByRole('button', { name: '保存片段' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: /^编辑规范片段/ })).toBeNull())
    expect(mocked.updateSnippet).toHaveBeenCalledWith(
      'go-test',
      expect.objectContaining({ body: '新规范正文：测试必须并行执行。' }),
    )

    // Back on the identity tab: the same live preview now composes the new
    // body (old body gone), the draft prompt survived the round trip, and
    // identities were never reloaded (no remount/refetch).
    await user.click(subTabs().getByRole('tab', { name: '成员身份与提示词' }))
    await waitFor(() =>
      expect(screen.getByTestId('preview-segment-snippet')).toHaveTextContent('新规范正文：测试必须并行执行。'),
    )
    expect(screen.getByTestId('preview-segment-snippet')).not.toHaveTextContent('旧规范正文')
    expect(screen.getByLabelText('层 2：专业提示词')).toHaveValue('写手专业提示词（草稿补充说明）')
    expect(mocked.listGlobalIdentities).toHaveBeenCalledTimes(1)
    expect(mocked.listSnippets).toHaveBeenCalledTimes(1)
  })

  it('keeps the identity draft when the snippet edit fails, and still shows the old body', async () => {
    const user = userEvent.setup()
    render(<TeamArea />)
    await waitFor(() => expect(screen.getByRole('button', { name: /写手/ })).toBeEnabled())
    await user.click(screen.getByRole('button', { name: /写手/ }))
    await user.type(screen.getByLabelText('层 2：专业提示词'), '（草稿补充说明）')

    await user.click(subTabs().getByRole('tab', { name: '全局规范片段库' }))
    await user.click(screen.getAllByRole('button', { name: '编辑' })[0])
    const dialog = screen.getByRole('dialog', { name: /^编辑规范片段/ })
    const bodyBox = within(dialog).getByLabelText('规范正文')
    await user.clear(bodyBox)
    await user.type(bodyBox, '新规范正文：测试必须并行执行。')
    mocked.updateSnippet.mockRejectedValueOnce(new Error('片段被并发修改，请刷新后重试'))
    await user.click(within(dialog).getByRole('button', { name: '保存片段' }))

    // Failure keeps the snippet editor open with the user's input and a
    // readable error; the identity preview still shows the old body
    // composed from the snippet library.
    expect(within(dialog).getByRole('alert')).toHaveTextContent('保存失败：片段被并发修改，请刷新后重试')
    expect(bodyBox).toHaveValue('新规范正文：测试必须并行执行。')
    await user.click(subTabs().getByRole('tab', { name: '成员身份与提示词' }))
    expect(screen.getByTestId('preview-segment-snippet')).toHaveTextContent('旧规范正文')
    expect(screen.getByLabelText('层 2：专业提示词')).toHaveValue('写手专业提示词（草稿补充说明）')
  })
})
