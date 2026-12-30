import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import TeamArea from './TeamArea'
import { listSnippets, createSnippet, type PromptSnippet } from '../api/team'

// Issue #1087 (Wave 2, shell slice): the 团队与规范 shell owns the shared
// snippets read, keeps both tab children mounted after their first visit
// (hidden tabs, drafts survive switches), and propagates an immediate
// canonical snippet update to the identity child without remounting it.

vi.mock('./teamConfig/IdentitySettings', async () => {
  const { useEffect, useRef } = await import('react')
  return {
    default: function IdentitySettingsMock({ snippets, snippetsReady }: { snippets: PromptSnippet[]; snippetsReady: boolean }) {
      // Count real mounts, not re-renders: the shell must keep this child
      // mounted across tab switches and snippet-list updates.
      const first = useRef(true)
      useEffect(() => {
        if (first.current) {
          first.current = false
          mounts += 1
        }
      })
      return (
        <div data-testid="identity-child" data-ready={String(snippetsReady)}>
          snippets:{snippets.map((s) => s.id).join(',')}|count:{snippets.length}
        </div>
      )
    },
  }
})

vi.mock('../api/team', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../api/team')>()),
  listSnippets: vi.fn(),
  createSnippet: vi.fn(),
}))

let mounts = 0

function snippet(partial: Partial<PromptSnippet> = {}): PromptSnippet {
  return {
    id: 'go-test',
    name: 'Go 测试规范',
    body: '正文',
    version: '1',
    updated_at: '2026-02-11T08:00:00Z',
    ...partial,
  }
}

const mockedList = vi.mocked(listSnippets)
const mockedCreate = vi.mocked(createSnippet)

const subTabs = () => within(screen.getByRole('tablist', { name: '团队与规范子视图' }))

beforeEach(() => {
  mounts = 0
  vi.clearAllMocks()
  mockedList.mockResolvedValue({ snippets: [] })
})

describe('TeamArea shell (#1087)', () => {
  it('lands on the identity tab and passes the loaded snippet list down', async () => {
    mockedList.mockResolvedValue({ snippets: [snippet(), snippet({ id: 'web-qa' })] })
    render(<TeamArea />)
    expect(subTabs().getByRole('tab', { name: '成员身份与提示词', selected: true })).toBeInTheDocument()
    expect(subTabs().getByRole('tab', { name: '全局规范片段库', selected: false })).toBeInTheDocument()
    const child = screen.getByTestId('identity-child')
    expect(child).toHaveAttribute('data-ready', 'false')
    expect(child).toHaveTextContent('count:0')
    await waitFor(() => expect(child).toHaveAttribute('data-ready', 'true'))
    expect(child).toHaveTextContent('snippets:go-test,web-qa')
  })

  it('keeps both children mounted across tab switches', async () => {
    const user = userEvent.setup()
    render(<TeamArea />)
    await waitFor(() => expect(screen.getByTestId('identity-child')).toHaveAttribute('data-ready', 'true'))
    expect(mounts).toBe(1)
    await user.click(subTabs().getByRole('tab', { name: '全局规范片段库' }))
    // The snippet tab renders its real UI; the identity child stays mounted but hidden.
    expect(screen.getByText('全局规范片段库（全局唯一 · 按需勾选）')).toBeInTheDocument()
    const identityPanel = screen.getByTestId('identity-child').parentElement!
    expect(identityPanel).toHaveAttribute('hidden')
    await user.click(subTabs().getByRole('tab', { name: '成员身份与提示词' }))
    expect(screen.getByTestId('identity-child').parentElement).not.toHaveAttribute('hidden')
    expect(mounts).toBe(1)
  })

  it('propagates a confirmed snippet create to the identity child without remounting it', async () => {
    const user = userEvent.setup()
    mockedCreate.mockResolvedValueOnce(snippet({ id: 'new-sn', name: '新规范', version: '1' }))
    render(<TeamArea />)
    await waitFor(() => expect(screen.getByTestId('identity-child')).toHaveTextContent('count:0'))
    await user.click(subTabs().getByRole('tab', { name: '全局规范片段库' }))
    await user.click(screen.getByRole('button', { name: '新增规范片段' }))
    await user.type(screen.getByPlaceholderText('如 go-test'), 'new-sn')
    await user.type(screen.getByLabelText('名称'), '新规范')
    await user.type(screen.getByLabelText('规范正文'), '正文')
    await user.click(screen.getByRole('button', { name: '保存片段' }))
    // The identity child sees the canonical list grow immediately, with no
    // remount (drafts in the identity tab are never discarded).
    await waitFor(() => expect(screen.getByTestId('identity-child')).toHaveTextContent('snippets:new-sn'))
    expect(screen.getByTestId('identity-child')).toHaveAttribute('data-ready', 'true')
    expect(mounts).toBe(1)
  })

  it('shows a readable failure with retry when the snippets read fails, and recovers', async () => {
    const user = userEvent.setup()
    mockedList.mockRejectedValueOnce(new Error('网络异常，请检查网络连接后重试'))
    render(<TeamArea />)
    expect(await screen.findByRole('alert')).toHaveTextContent(/全局规范片段库加载失败/)
    expect(screen.getByTestId('identity-child')).toHaveAttribute('data-ready', 'false')
    mockedList.mockResolvedValueOnce({ snippets: [snippet()] })
    await user.click(screen.getAllByRole('button', { name: '重试' })[0])
    await waitFor(() => expect(screen.getByTestId('identity-child')).toHaveAttribute('data-ready', 'true'))
    expect(screen.queryByRole('alert')).toBeNull()
    expect(mounts).toBe(1)
  })
})
