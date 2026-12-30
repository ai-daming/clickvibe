import { afterEach, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

import App from './App'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

// Issue #1089 acceptance, driven through the real App entry: the top-bar
// one-click theme switch persists to localStorage, a "refresh" re-lands on
// the persisted theme, restricted localStorage degrades silently to the
// default 简洁主题, and switching never disturbs the current route, the
// selected conversation or an unsaved composer draft.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
  document.documentElement.removeAttribute('data-theme')
})

function setup() {
  const conversations = [
    makeConv({
      id: 'conv-1',
      project: 'alpha',
      messages: [
        { at: '2026-01-01T00:00:00Z', role: 'user', text: '想要一个登录页记住我的功能', attachments: [] } as never,
      ],
    }),
  ]
  const items = [makeItem({ project: 'alpha', issue: { id: '42', title: '登录页记住我', body: '' } })]
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      if (base === '/api/projects') return jsonResponse({ projects: ['alpha'], model_enabled: true })
      if (base === '/api/status') return jsonResponse({ projects: [{ name: 'alpha', base: 'dev' }] })
      if (base === '/api/items') return jsonResponse({ items })
      if (base === '/api/conversations') return jsonResponse({ conversations })
      if (base === '/api/issues/discussion') return jsonResponse({ messages: [] })
      if (base === '/api/logs/collaboration') return jsonResponse({ members: [], review: { rounds: [], ready: false } })
      const c = conversations.find((v) => base === '/api/conversations/' + v.id)
      if (c) return jsonResponse(c)
      throw new Error('unexpected fetch: ' + path)
    }),
  )
}

async function openComposerDraft(user: ReturnType<typeof userEvent.setup>) {
  await screen.findByLabelText('选择项目')
  await user.selectOptions(screen.getByLabelText('选择项目'), 'alpha')
  const convButton = await screen.findByRole('button', { name: /想要一个登录页/ })
  await user.click(convButton)
  const composer = await screen.findByRole('textbox', { name: '需求讨论输入框' })
  await user.type(composer, '未保存的草稿内容')
  return composer
}

it('top-bar toggle switches the theme, persists it and keeps route & draft', async () => {
  setup()
  const user = userEvent.setup()
  render(<App />)

  expect(document.documentElement.dataset.theme).toBe('classic')
  const toggle = screen.getByTestId('theme-toggle')
  expect(toggle).toHaveAttribute('aria-pressed', 'false')
  expect(toggle).toHaveAttribute('aria-label', '切换像素 RPG 主题')

  const composer = await openComposerDraft(user)

  await user.click(toggle)
  expect(document.documentElement.dataset.theme).toBe('rpg')
  expect(toggle).toHaveAttribute('aria-pressed', 'true')
  expect(toggle).toHaveAttribute('aria-label', '切换简洁默认主题')
  expect(localStorage.getItem('cv-theme')).toBe('rpg')
  // RPG renames only the board entry's display label.
  expect(screen.getByRole('tab', { name: '酒馆留言板' })).toBeInTheDocument()

  // Route and draft survive the switch untouched.
  await user.click(screen.getByRole('tab', { name: '系统与管理' }))
  expect(screen.getByLabelText('运维与观察')).toBeInTheDocument()
  await user.click(screen.getByRole('tab', { name: '工作台' }))
  expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toHaveValue('未保存的草稿内容')

  await user.click(toggle)
  expect(document.documentElement.dataset.theme).toBe('classic')
  expect(screen.getByRole('tab', { name: '留言板' })).toBeInTheDocument()
  expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toHaveValue('未保存的草稿内容')
})

it('a fresh mount ("refresh") re-lands on the persisted theme', async () => {
  setup()
  const user = userEvent.setup()
  const view = render(<App />)
  await user.click(screen.getByTestId('theme-toggle'))
  expect(localStorage.getItem('cv-theme')).toBe('rpg')

  view.unmount()
  document.documentElement.removeAttribute('data-theme')
  render(<App />)
  expect(document.documentElement.dataset.theme).toBe('rpg')
  expect(screen.getByTestId('theme-toggle')).toHaveAttribute('aria-pressed', 'true')
})

it('restricted localStorage degrades silently to the default theme', async () => {
  setup()
  vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
    throw new Error('storage denied')
  })
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
    throw new Error('storage denied')
  })
  const user = userEvent.setup()
  render(<App />)

  // The page renders normally on the default theme…
  expect(await screen.findByLabelText('选择项目')).toBeInTheDocument()
  expect(document.documentElement.dataset.theme).toBe('classic')
  // …and the toggle still works for this page load without throwing.
  const toggle = screen.getByTestId('theme-toggle')
  await user.click(toggle)
  expect(document.documentElement.dataset.theme).toBe('rpg')
  expect(toggle).toHaveAttribute('aria-pressed', 'true')
})

it('the wishing turtle exists only in the RPG theme', async () => {
  setup()
  const user = userEvent.setup()
  render(<App />)
  await openComposerDraft(user)

  // Classic theme: no turtle at all — not rendered into the layout or the
  // accessibility tree, so no 投币 trigger is offered.
  expect(screen.queryByTestId('wishing-turtle')).toBeNull()

  // RPG theme: the Intake discussion area hosts the wishing turtle with its
  // own keyboard-reachable trigger.
  await user.click(screen.getByTestId('theme-toggle'))
  expect(screen.getByTestId('wishing-turtle')).toHaveAttribute('aria-label', '许愿龟')
  await user.click(screen.getByTestId('toss-coin'))
  expect(screen.getByTestId('turtle-wish')).toHaveTextContent('愿望已投进许愿池')
})
