import { act, render, screen, cleanup } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { PostView } from '../../../api/types'
import { posterExcerpt } from './poster-text'
import PostPoster from './PostPoster'

// The shared PosterDialog is owned by the dialog worker; the entry tests
// only assert the props handed to it (full visible body + Passage on that
// same body), so the real component is mocked out.
const captured: { props: Array<Record<string, unknown>> } = vi.hoisted(() => ({ props: [] }))
vi.mock('./PosterDialog', () => ({
  default: (props: Record<string, unknown>) => {
    captured.props.push(props)
    return <div data-testid="poster-dialog-stub">{props.body as string}</div>
  },
}))

const TEXT = [
  '先看 **加粗结论** 和 `npm run build`。',
  '',
  '- 第一条 [文档](https://example.com/docs) 链接',
  '- 第二条',
  '',
  '结尾一句话。',
].join('\n')

function post(overrides: Partial<PostView> = {}): PostView {
  return {
    id: 'p1',
    agent: 'agent-a',
    role: 'worker',
    op: 'post',
    text: TEXT,
    time: '2026-12-23T10:00:00Z',
    project: 'demo',
    issue: '653',
    ...overrides,
  }
}

// First text node whose value contains `needle`, searched within `root`.
function textNode(root: Element, needle: string): Text {
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT)
  for (let n = walker.nextNode(); n; n = walker.nextNode()) {
    if ((n.nodeValue ?? '').includes(needle)) return n as Text
  }
  throw new Error('no text node containing ' + JSON.stringify(needle))
}

// Anchor a DOM range from the first occurrence of `from` to the first
// occurrence of `to` (end-exclusive), then publish it like a real
// selection would.
async function selectIn(root: Element, from: string, to: string) {
  const start = textNode(root, from)
  const end = textNode(root, to)
  const range = document.createRange()
  range.setStart(start, start.nodeValue!.indexOf(from))
  range.setEnd(end, end.nodeValue!.indexOf(to) + to.length)
  const sel = window.getSelection()!
  // The synchronous dispatch and jsdom's async selectionchange handling
  // both need to be inside act, or React logs an update-not-wrapped-in-act
  // warning.
  await act(async () => {
    sel.removeAllRanges()
    sel.addRange(range)
    document.dispatchEvent(new Event('selectionchange'))
    await new Promise((r) => setTimeout(r, 0))
  })
}

beforeEach(() => {
  captured.props.length = 0
})
afterEach(() => {
  window.getSelection()?.removeAllRanges()
  cleanup()
})

describe('PostPoster entry (issue #653)', () => {
  it('offers a whole-post 生成海报 button that hands the full visible Markdown body to PosterDialog', async () => {
    const user = userEvent.setup()
    render(<PostPoster post={post()} />)
    const button = screen.getByTestId('poster-generate')
    expect(button).toHaveTextContent('生成海报')
    await user.click(button)
    expect(captured.props).toHaveLength(1)
    const { post: passed, body, selection } = captured.props[0] as {
      post: PostView
      body: string
      selection?: readonly [number, number]
    }
    expect(passed.id).toBe('p1')
    expect(selection).toBeUndefined()
    // Bold, code and link syntax are gone; only visible text remains.
    expect(body).toContain('先看 加粗结论 和 npm run build。')
    expect(body).not.toMatch(/\*\*|`/)
    // Link targets never leak into the visible body.
    expect(body).toContain('第一条 文档 链接')
    expect(body).not.toContain('example.com')
    // Tight blocks stay separate lines.
    expect(body).toContain('第一条 文档 链接\n第二条')
    expect(body).toContain('结尾一句话。')
  })

  it('shows the 选段生成海报 overlay and syncs the entry button label for a cross-format selection', async () => {
    const user = userEvent.setup()
    const { container } = render(<PostPoster post={post()} />)
    const body = container.querySelector('[data-testid="poster-body-p1"]')!
    await selectIn(body, '先看 ', '加粗')
    expect(screen.getByTestId('poster-selection')).toHaveTextContent('选段生成海报')
    expect(screen.getByTestId('poster-generate')).toHaveTextContent('用选段生成')
    await user.click(screen.getByTestId('poster-selection'))
    expect(captured.props).toHaveLength(1)
    const passed = captured.props[0] as { body: string; selection: readonly [number, number] }
    const [start, end] = passed.selection
    expect(passed.body.slice(start, end)).toBe('先看 加粗')
    // The Passage sits on the same body string handed to the dialog.
    expect(passed.body).toBe((captured.props[0] as { body: string }).body)
  })

  it('maps selection boundaries exactly inside formatted nodes (no Markdown symbols in the passage)', async () => {
    const user = userEvent.setup()
    const { container } = render(<PostPoster post={post()} />)
    const body = container.querySelector('[data-testid="poster-body-p1"]')!
    // Only part of the bold text, starting mid-node.
    const start = textNode(body, '加粗结论')
    const range = document.createRange()
    range.setStart(start, 2)
    range.setEnd(start, 4)
    window.getSelection()!.addRange(range)
    await act(async () => {
      document.dispatchEvent(new Event('selectionchange'))
      await new Promise((r) => setTimeout(r, 0))
    })
    await user.click(screen.getByTestId('poster-selection'))
    const passed = captured.props[0] as { body: string; selection: readonly [number, number] }
    expect(passed.body.slice(...passed.selection)).toBe('结论')
  })

  it('keeps block newlines in selections that cross list items', async () => {
    const user = userEvent.setup()
    const { container } = render(<PostPoster post={post()} />)
    const body = container.querySelector('[data-testid="poster-body-p1"]')!
    await selectIn(body, '第一条', '第二条')
    await user.click(screen.getByTestId('poster-selection'))
    const passed = captured.props[0] as { body: string; selection: readonly [number, number] }
    expect(passed.body.slice(...passed.selection)).toBe('第一条 文档 链接\n第二条')
  })

  it('never leaks a link target when only part of the link text is selected', async () => {
    const user = userEvent.setup()
    const { container } = render(<PostPoster post={post()} />)
    const body = container.querySelector('[data-testid="poster-body-p1"]')!
    await selectIn(body, '文档', '链接')
    await user.click(screen.getByTestId('poster-selection'))
    const passed = captured.props[0] as { body: string; selection: readonly [number, number] }
    // The visible selection itself carries no URL, and the downstream
    // excerpt on that same body cannot leak the link target either.
    expect(passed.body.slice(...passed.selection)).toBe('文档 链接')
    const excerpt = posterExcerpt(passed.body, passed.selection)
    expect(excerpt).toBe('文档 链接')
    expect(passed.body).not.toContain('example.com')
    expect(excerpt).not.toContain('example.com')
  })

  it('uses an active selection from the whole-post button too', async () => {
    const user = userEvent.setup()
    const { container } = render(<PostPoster post={post()} />)
    const body = container.querySelector('[data-testid="poster-body-p1"]')!
    await selectIn(body, '先看 ', '加粗')
    await user.click(screen.getByTestId('poster-generate'))
    const passed = captured.props[0] as { body: string; selection: readonly [number, number] }
    expect(passed.body.slice(...passed.selection)).toBe('先看 加粗')
  })

  it('ignores whitespace-only selections and selections outside the body', async () => {
    const { container } = render(
      <>
        <PostPoster post={post()} />
        <aside>侧栏内容，不属于留言正文</aside>
      </>,
    )
    const body = container.querySelector('[data-testid="poster-body-p1"]')!
    // Whitespace-only range inside a paragraph text node.
    const start = textNode(body, ' 和 ')
    const range = document.createRange()
    range.setStart(start, 0)
    range.setEnd(start, 1)
    window.getSelection()!.addRange(range)
    await act(async () => {
      document.dispatchEvent(new Event('selectionchange'))
      await new Promise((r) => setTimeout(r, 0))
    })
    expect(screen.queryByTestId('poster-selection')).toBeNull()
    expect(screen.getByTestId('poster-generate')).toHaveTextContent('生成海报')

    // A selection anchored outside the body (quotes, metadata, other UI)
    // never triggers the overlay; the quotes list lives outside this
    // wrapper in OpsPosts.
    const aside = screen.getByText('侧栏内容，不属于留言正文')
    await selectIn(aside, '侧栏内容', '留言正文')
    expect(screen.queryByTestId('poster-selection')).toBeNull()
  })

  it('renders nothing for a post without text', () => {
    const { container } = render(<PostPoster post={post({ text: undefined })} />)
    expect(container.querySelector('[data-testid="poster-generate"]')).toBeNull()
  })

  it('clears the live selection when the dialog opens (no stale overlay on close)', async () => {
    const user = userEvent.setup()
    const { container } = render(<PostPoster post={post()} />)
    const body = container.querySelector('[data-testid="poster-body-p1"]')!
    await selectIn(body, '先看 ', '加粗')
    await user.click(screen.getByTestId('poster-selection'))
    expect(window.getSelection()!.rangeCount === 0 || window.getSelection()!.isCollapsed).toBe(true)
    expect(screen.queryByTestId('poster-selection')).toBeNull()
  })
})
