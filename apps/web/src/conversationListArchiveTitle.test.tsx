import { expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import ConversationList from './components/ConversationList'
import { makeConv } from './test/helpers'
import type { Item } from './api/types'

// 真实归档 sweep 清空 messages/drafts 后，列表按归档题名展示并可按标题找回；
// 旧归档保持「已归档会话」兜底；正文不渲染、不参与搜索。

const noItem = (): Item | undefined => undefined
const noop = () => {}

it('shows the pre-archive title for a sealed archive and finds it by search', async () => {
  const { container } = render(
    <ConversationList
      conversations={[makeConv({
        id: 'c-arch',
        archived_at: '2024-12-01T12:00:00Z',
        archive_title: '帮我看看登录页记住我的问题。',
        messages: [],
      })]}
      itemOf={noItem}
      selectedId={null}
      onSelect={noop}
      modelEnabled={false}
    />,
  )
  const row = screen.getByRole('button', { name: /帮我看看登录页记住我的问题/ })
  expect(row).toHaveTextContent('已归档')
  expect(screen.queryByText('已归档会话')).not.toBeInTheDocument()
  // 正文不渲染。
  expect(container).not.toHaveTextContent('材料清单')

  // 全列表搜索按归档题名找回。
  render(
    <ConversationList
      conversations={[makeConv({
        id: 'c-arch2',
        archived_at: '2024-12-01T12:00:00Z',
        archive_title: '便捷导出的讨论。',
        messages: [],
      })]}
      itemOf={noItem}
      selectedId={null}
      onSelect={noop}
      modelEnabled={false}
      query="便捷导出"
    />,
  )
  expect(screen.getByRole('button', { name: /便捷导出的讨论/ })).toBeInTheDocument()
})

it('falls back to 已归档会话 for legacy archives without title metadata', () => {
  render(
    <ConversationList
      conversations={[makeConv({
        id: 'c-legacy',
        archived_at: '2024-12-01T12:00:00Z',
        messages: [],
      })]}
      itemOf={noItem}
      selectedId={null}
      onSelect={noop}
      modelEnabled={false}
    />,
  )
  expect(screen.getByText('已归档会话')).toBeInTheDocument()
})

it('keeps the existing title rule when an archive was restored and carries readable messages', () => {
  render(
    <ConversationList
      conversations={[makeConv({
        id: 'c-restored',
        archived_at: '2024-12-01T12:00:00Z',
        messages: [{ at: '', role: 'user', text: '恢复后的原讨论。' }],
      })]}
      itemOf={noItem}
      selectedId={null}
      onSelect={noop}
      modelEnabled={false}
    />,
  )
  expect(screen.getByRole('button', { name: /恢复后的原讨论/ })).toBeInTheDocument()
})
