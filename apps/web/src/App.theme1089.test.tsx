import { afterEach, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

import { readFileSync } from 'node:fs'

import App from './App'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

// vitest stubs CSS modules and the vite ?raw transform answers '' for css
// under this runner, and vite rewrites import.meta.url away from a file
// scheme, so resolve the real stylesheet from the runner root (apps/web,
// where npm test and the direct vitest invocation both run).
const themeRpgCss = readFileSync('src/theme-rpg.css', 'utf8')

// The wishing turtle is mounted by ChatPane and shown purely through the
// real theme-rpg.css rules (display:none in classic, flex under RPG), so
// this entry test loads the actual stylesheet and asserts on the 投币
// control's accessibility visibility (toBeHidden/toBeVisible), not on DOM
// presence. The keyboard path (Tab/Enter) of that control is covered in
// components/themeAvatars1089.test.tsx.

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
  document.getElementById('app-theme-rpg-css')?.remove()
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

  await openComposerDraft(user)

  await user.click(toggle)
  expect(document.documentElement.dataset.theme).toBe('rpg')
  expect(toggle).toHaveAttribute('aria-pressed', 'true')
  expect(toggle).toHaveAttribute('aria-label', '切换简洁默认主题')
  expect(localStorage.getItem('cv-theme')).toBe('rpg')
  // RPG renames only the board entry's display label.
  expect(screen.getByRole('tab', { name: '酒馆留言板' })).toBeInTheDocument()

  // Route and draft survive the switch untouched — in the address bar as
  // well as on screen (#1135): the top-bar workbench return re-lands on the
  // last visited conversation address without pushing a new entry.
  const beforeLeave = window.location.pathname + window.location.search
  await user.click(screen.getByRole('tab', { name: '系统与管理' }))
  expect(screen.getByLabelText('运维与观察')).toBeInTheDocument()
  const historyDepth = window.history.length
  await user.click(screen.getByRole('tab', { name: '工作台' }))
  expect(screen.getByRole('textbox', { name: '需求讨论输入框' })).toHaveValue('未保存的草稿内容')
  // #1135: the top-bar workbench return re-lands on the last visited
  // conversation address (one push for the real move), and returning while
  // the address is already current pushes nothing.
  expect(window.location.pathname + window.location.search).toBe(beforeLeave)
  expect(window.history.length).toBe(historyDepth + 1)
  await user.click(screen.getByRole('tab', { name: '工作台' }))
  expect(window.history.length).toBe(historyDepth + 1)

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
  vi.spyOn(window.localStorage, 'getItem').mockImplementation(() => {
    throw new Error('storage denied')
  })
  vi.spyOn(window.localStorage, 'setItem').mockImplementation(() => {
    throw new Error('storage denied')
  })
  const user = userEvent.setup()
  render(<App />)

  // The page renders normally on the default theme…
  expect(await screen.findByLabelText('选择项目')).toBeInTheDocument()
  expect(document.documentElement.dataset.theme).toBe('classic')
  // …and the toggle still works without throwing, but both the read and
  // the write are denied, so the effective theme stays the default classic
  // (aria-pressed unchanged, document root unchanged).
  const toggle = screen.getByTestId('theme-toggle')
  await user.click(toggle)
  expect(document.documentElement.dataset.theme).toBe('classic')
  expect(toggle).toHaveAttribute('aria-pressed', 'false')
})

it('a read-restricted environment with working writes still switches the live theme', async () => {
  setup()
  vi.spyOn(window.localStorage, 'getItem').mockImplementation(() => {
    throw new Error('storage denied')
  })
  // Reads are denied, so the persisted write is asserted via a passthrough
  // setItem spy instead of a denied read.
  const setSpy = vi.spyOn(window.localStorage, 'setItem')
  const user = userEvent.setup()
  render(<App />)

  // Reads are denied: the page starts on the default classic theme.
  expect(await screen.findByLabelText('选择项目')).toBeInTheDocument()
  expect(document.documentElement.dataset.theme).toBe('classic')
  // The write succeeds, so the live switch takes effect on this page load.
  await user.click(screen.getByTestId('theme-toggle'))
  expect(document.documentElement.dataset.theme).toBe('rpg')
  expect(screen.getByTestId('theme-toggle')).toHaveAttribute('aria-pressed', 'true')
  expect(setSpy).toHaveBeenCalledWith('cv-theme', 'rpg')
})

it('the wishing turtle is offered only under the RPG theme', async () => {
  setup()
  // Load the real stylesheet the shipped page uses.
  const style = document.createElement('style')
  style.id = 'app-theme-rpg-css'
  style.textContent = themeRpgCss
  document.head.appendChild(style)
  const user = userEvent.setup()
  render(<App />)
  await openComposerDraft(user)

  // Classic theme: the 投币 trigger exists in the DOM but is display:none,
  // so it is removed from the layout and the accessibility tree — no 投币
  // trigger is offered.
  expect(screen.getByTestId('toss-coin')).not.toBeVisible()

  // RPG theme: the Intake discussion area visibly offers the wishing
  // turtle trigger.
  await user.click(screen.getByTestId('theme-toggle'))
  expect(screen.getByTestId('wishing-turtle')).toBeVisible()
  expect(screen.getByTestId('toss-coin')).toBeVisible()
  await user.click(screen.getByTestId('toss-coin'))
  expect(screen.getByTestId('turtle-wish')).toHaveTextContent('愿望已投进许愿池')
})
