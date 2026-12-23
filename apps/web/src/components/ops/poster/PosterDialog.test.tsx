import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { PostView } from '../../../api/types'
import PosterDialog from './PosterDialog'
import { renderPoster } from './poster-render'

vi.mock('./poster-render', () => ({
  templates: ['深夜机房', '工位快照', '数字便签'] as const,
  renderPoster: vi.fn(),
}))

const renderPosterMock = vi.mocked(renderPoster)

const post: PostView = {
  id: 'post-123',
  agent: 'private-agent-id',
  role: 'worker',
  op: 'posted',
  text: '源文本',
  time: '2026-12-14T19:29:24Z',
  project: 'private-project',
  issue: '653',
  author_display: '私有名字',
}

function blob() {
  return new Blob(['png-bytes'], { type: 'image/png' })
}

let created: string[]
let revoked: string[]

function setShare(
  canShare: ((data?: ShareData) => boolean) | undefined,
  share?: (data?: ShareData) => Promise<void>,
) {
  if (canShare === undefined) Reflect.deleteProperty(navigator, 'canShare')
  else Object.defineProperty(navigator, 'canShare', { configurable: true, value: canShare })
  if (share === undefined) Reflect.deleteProperty(navigator, 'share')
  else Object.defineProperty(navigator, 'share', { configurable: true, value: share })
}

beforeEach(() => {
  renderPosterMock.mockReset()
  created = []
  revoked = []
  vi.spyOn(URL, 'createObjectURL').mockImplementation(() => {
    const url = `blob:poster-${created.length + 1}`
    created.push(url)
    return url
  })
  vi.spyOn(URL, 'revokeObjectURL').mockImplementation((url) => {
    revoked.push(String(url))
  })
})

afterEach(() => {
  vi.restoreAllMocks()
  setShare(undefined)
})

describe('PosterDialog', () => {
  it('opens a dialog, renders the poster preview and downloads ClickVibe-<template>.png', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const onClose = vi.fn()
    const { unmount } = render(
      <PosterDialog post={post} body="留言正文" onClose={onClose} />,
    )

    const dialog = screen.getByTestId('poster-dialog')
    expect(dialog).toHaveAttribute('aria-label', '留言海报')
    expect(dialog).toHaveAttribute('open')
    expect(screen.getByRole('heading', { name: '留言海报' })).toBeInTheDocument()
    expect(screen.getByRole('status')).toHaveTextContent('正在生成海报…')

    const preview = await screen.findByTestId('poster-preview')
    expect(preview).toHaveAttribute('src', 'blob:poster-1')
    expect(preview).toHaveAttribute('alt', '深夜机房 · 留言正文')
    expect(renderPosterMock).toHaveBeenCalledTimes(1)
    expect(renderPosterMock).toHaveBeenCalledWith(post, '留言正文', '深夜机房', '留言原文')
    expect(screen.queryByText(/已摘录或省略地址等信息/)).toBeNull()
    expect(screen.getByText(/请检查内容后再分享/)).toBeInTheDocument()

    const clicked: HTMLAnchorElement[] = []
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      clicked.push(this)
    })
    const download = screen.getByRole('button', { name: '下载图片' })
    expect(download).toBeEnabled()
    expect(screen.queryByRole('button', { name: '分享图片' })).toBeNull()
    await userEvent.setup().click(download)
    expect(clicked).toHaveLength(1)
    expect(clicked[0].download).toBe('ClickVibe-深夜机房.png')
    expect(clicked[0].getAttribute('href')).toBe('blob:poster-1')

    await userEvent.setup().click(screen.getByRole('button', { name: '关闭海报' }))
    expect(onClose).toHaveBeenCalledTimes(1)

    unmount()
    expect(revoked).toEqual(['blob:poster-1'])
  })

  it('closes when the native dialog cancel event fires', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const onClose = vi.fn()
    render(<PosterDialog post={post} body="留言正文" onClose={onClose} />)
    await screen.findByTestId('poster-preview')
    const cancel = new Event('cancel', { bubbles: true, cancelable: true })
    fireEvent(screen.getByTestId('poster-dialog'), cancel)
    expect(cancel.defaultPrevented).toBe(true)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('renders a selected passage with the selection title and excerpt caption', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const body = '开头无关。中间选中的一段。结尾无关。'
    const start = body.indexOf('中间')
    const end = start + '中间选中的一段'.length
    render(
      <PosterDialog
        post={post}
        body={body}
        selection={[start, end]}
        onClose={() => {}}
      />,
    )

    expect(screen.getByRole('heading', { name: '选段海报' })).toBeInTheDocument()
    const preview = await screen.findByTestId('poster-preview')
    expect(preview).toHaveAttribute('alt', '深夜机房 · 中间选中的一段')
    expect(renderPosterMock).toHaveBeenCalledWith(
      post,
      '中间选中的一段',
      '深夜机房',
      '留言节选',
    )
    expect(screen.queryByText(/已摘录或省略地址等信息/)).toBeNull()
  })

  it('redacts addresses before passing a selected passage to the renderer', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const body = '开头 https://cv.example.com/board/posts/2 还有 #12 结尾'
    render(
      <PosterDialog
        post={post}
        body={body}
        selection={[0, body.length]}
        onClose={() => {}}
      />,
    )

    const preview = await screen.findByTestId('poster-preview')
    const quote = '开头 … 还有 … 结尾'
    expect(preview).toHaveAttribute('alt', `深夜机房 · ${quote}`)
    expect(renderPosterMock).toHaveBeenCalledWith(post, quote, '深夜机房', '留言节选')
    expect(screen.getByText(/已摘录或省略地址等信息/)).toBeInTheDocument()
  })

  it('auto-excerpts a long unselected post and marks it as an excerpt', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const body = '回归通过。'.repeat(80) + '\n\n最后的结论已经确认。'
    render(<PosterDialog post={post} body={body} onClose={() => {}} />)

    const preview = await screen.findByTestId('poster-preview')
    expect(preview).toHaveAttribute('alt', '深夜机房 · 最后的结论已经确认。')
    expect(renderPosterMock).toHaveBeenCalledWith(
      post,
      '最后的结论已经确认。',
      '深夜机房',
      '留言节选',
    )
    expect(screen.getByText(/已摘录或省略地址等信息/)).toBeInTheDocument()
  })

  it.each([
    ['selection', 'https://example.com/private #12', [0, 31] as const],
    ['body', '　 \n ', undefined],
  ])('shows an empty-content hint without rendering (%s)', async (_name, body, selection) => {
    renderPosterMock.mockResolvedValue(blob())
    render(
      <PosterDialog
        post={post}
        body={body}
        selection={selection === undefined ? undefined : [selection[0], selection[1]]}
        onClose={() => {}}
      />,
    )

    expect(screen.getByRole('status')).toHaveTextContent(
      '省略地址和编号后没有可展示的文字，请重新选段。',
    )
    expect(renderPosterMock).not.toHaveBeenCalled()
    expect(screen.queryByRole('button', { name: '下载图片' })).toBeNull()
    expect(screen.queryByTestId('poster-preview')).toBeNull()
  })

  it('switches templates and pages while keeping the current page and caption', async () => {
    renderPosterMock.mockImplementation(async () => blob())
    const body = '甲'.repeat(120) + '尾'
    const user = userEvent.setup()
    render(
      <PosterDialog
        post={post}
        body={body}
        selection={[0, 120]}
        onClose={() => {}}
      />,
    )

    await screen.findByTestId('poster-preview')
    expect(screen.getByRole('heading', { name: '选段海报' })).toBeInTheDocument()
    expect(screen.getByText('第 1 / 2 张')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '上一张' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '下一张' })).toBeEnabled()
    expect(renderPosterMock).toHaveBeenLastCalledWith(
      post,
      '甲'.repeat(112),
      '深夜机房',
      '留言节选  1/2',
    )
    expect(screen.getByRole('button', { name: '深夜机房' })).toHaveAttribute(
      'aria-pressed',
      'true',
    )

    await user.click(screen.getByRole('button', { name: '下一张' }))
    await waitFor(() => expect(renderPosterMock).toHaveBeenCalledTimes(2))
    expect(renderPosterMock).toHaveBeenLastCalledWith(
      post,
      '甲'.repeat(8),
      '深夜机房',
      '留言节选  2/2',
    )
    expect(screen.getByText('第 2 / 2 张')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '上一张' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '下一张' })).toBeDisabled()
    await screen.findByTestId('poster-preview')

    await user.click(screen.getByRole('button', { name: '工位快照' }))
    await waitFor(() => expect(renderPosterMock).toHaveBeenCalledTimes(3))
    expect(renderPosterMock).toHaveBeenLastCalledWith(
      post,
      '甲'.repeat(8),
      '工位快照',
      '留言节选  2/2',
    )
    expect(screen.getByRole('button', { name: '工位快照' })).toHaveAttribute(
      'aria-pressed',
      'true',
    )
    expect(screen.getByRole('button', { name: '深夜机房' })).toHaveAttribute(
      'aria-pressed',
      'false',
    )
    expect(screen.getByText('第 2 / 2 张')).toBeInTheDocument()
    expect((await screen.findByTestId('poster-preview')).getAttribute('alt')).toContain(
      '工位快照',
    )

    await user.click(screen.getByRole('button', { name: '数字便签' }))
    await waitFor(() => expect(renderPosterMock).toHaveBeenCalledTimes(4))
    expect(renderPosterMock).toHaveBeenLastCalledWith(
      post,
      '甲'.repeat(8),
      '数字便签',
      '留言节选  2/2',
    )
    await screen.findByTestId('poster-preview')

    await user.click(screen.getByRole('button', { name: '上一张' }))
    await waitFor(() => expect(renderPosterMock).toHaveBeenCalledTimes(5))
    expect(renderPosterMock).toHaveBeenLastCalledWith(
      post,
      '甲'.repeat(112),
      '数字便签',
      '留言节选  1/2',
    )
    expect(screen.getByText('第 1 / 2 张')).toBeInTheDocument()
  })

  it('revokes the previous preview URL on template switch and the last URL on unmount', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const user = userEvent.setup()
    const { unmount } = render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)
    const first = await screen.findByTestId('poster-preview')
    expect(first).toHaveAttribute('src', 'blob:poster-1')

    await user.click(screen.getByRole('button', { name: '工位快照' }))
    await waitFor(() =>
      expect(screen.getByTestId('poster-preview')).toHaveAttribute('src', 'blob:poster-2'),
    )
    expect(revoked).toEqual(['blob:poster-1'])

    unmount()
    expect(revoked).toEqual(['blob:poster-1', 'blob:poster-2'])
  })

  it('ignores stale render results and failures from earlier templates', async () => {
    const pending: Array<{
      resolve: (blob: Blob) => void
      reject: (cause: unknown) => void
    }> = []
    renderPosterMock.mockImplementation(
      () =>
        new Promise<Blob>((resolve, reject) => {
          pending.push({ resolve, reject })
        }),
    )
    const user = userEvent.setup()
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)
    await waitFor(() => expect(pending).toHaveLength(1))

    await user.click(screen.getByRole('button', { name: '工位快照' }))
    await waitFor(() => expect(pending).toHaveLength(2))

    await act(async () => {
      pending[1].resolve(blob())
    })
    const preview = await screen.findByTestId('poster-preview')
    expect(preview).toHaveAttribute('alt', '工位快照 · 留言正文')
    expect(preview).toHaveAttribute('src', 'blob:poster-1')

    await act(async () => {
      pending[0].resolve(blob())
    })
    expect(screen.getByTestId('poster-preview')).toHaveAttribute('alt', '工位快照 · 留言正文')
    expect(created).toEqual(['blob:poster-1'])

    await user.click(screen.getByRole('button', { name: '数字便签' }))
    await waitFor(() => expect(pending).toHaveLength(3))
    await user.click(screen.getByRole('button', { name: '深夜机房' }))
    await waitFor(() => expect(pending).toHaveLength(4))

    await act(async () => {
      pending[3].resolve(blob())
    })
    await waitFor(() =>
      expect(screen.getByTestId('poster-preview')).toHaveAttribute('src', 'blob:poster-2'),
    )

    await act(async () => {
      pending[2].reject(new Error('旧的渲染失败'))
    })
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.getByTestId('poster-preview')).toHaveAttribute('alt', '深夜机房 · 留言正文')
    expect(created).toEqual(['blob:poster-1', 'blob:poster-2'])
  })

  it('does not create a preview URL when the render resolves after unmount', async () => {
    let resolveRender!: (blob: Blob) => void
    renderPosterMock.mockImplementation(
      () =>
        new Promise<Blob>((resolve) => {
          resolveRender = resolve
        }),
    )
    const { unmount } = render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)
    expect(screen.getByRole('status')).toHaveTextContent('正在生成海报…')
    unmount()
    await act(async () => {
      resolveRender(blob())
      await Promise.resolve()
    })
    expect(created).toEqual([])
    expect(revoked).toEqual([])
  })

  it.each([
    ['海报素材加载失败，请检查网络后重试。', new Error('海报素材加载失败，请检查网络后重试。')],
    ['无法导出 PNG 图片。', new Error('无法导出 PNG 图片。')],
    ['生成失败，请重试。', 'unexpected non-error'],
    ['生成失败，请重试。', new Error('   ')],
  ])('shows a Chinese failure message and retries (%s)', async (message, cause) => {
    renderPosterMock.mockRejectedValueOnce(cause).mockResolvedValueOnce(blob())
    const user = userEvent.setup()
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)

    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent(`生成海报失败，${message}`)
    expect(screen.queryByTestId('poster-preview')).toBeNull()
    expect(screen.getByRole('button', { name: '下载图片' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument()
    expect(renderPosterMock).toHaveBeenCalledTimes(1)

    await user.click(screen.getByRole('button', { name: '重试' }))
    expect(await screen.findByTestId('poster-preview')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).toBeNull()
    expect(renderPosterMock).toHaveBeenCalledTimes(2)
  })

  it('keeps the failure alert and allows retrying again when the retry fails', async () => {
    renderPosterMock.mockRejectedValue(new Error('无法导出 PNG 图片。'))
    const user = userEvent.setup()
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)

    expect(await screen.findByRole('alert')).toHaveTextContent(
      '生成海报失败，无法导出 PNG 图片。',
    )
    await user.click(screen.getByRole('button', { name: '重试' }))
    await waitFor(() => expect(renderPosterMock).toHaveBeenCalledTimes(2))
    expect(await screen.findByRole('alert')).toHaveTextContent(
      '生成海报失败，无法导出 PNG 图片。',
    )
    expect(screen.getByRole('button', { name: '重试' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '下载图片' })).toBeDisabled()
  })

  it('shows the share button only when canShare accepts the PNG file, and shares it', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const canShare = vi.fn((_data?: ShareData) => true)
    const share = vi.fn(async (_data?: ShareData) => {})
    setShare(canShare, share)
    const user = userEvent.setup()
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)

    await screen.findByTestId('poster-preview')
    expect(canShare).toHaveBeenCalled()
    const candidate = (canShare.mock.calls[0][0] as ShareData).files?.[0] as File
    expect(candidate).toBeInstanceOf(File)
    expect(candidate.name).toBe('ClickVibe-深夜机房.png')
    expect(candidate.type).toBe('image/png')

    await user.click(await screen.findByRole('button', { name: '分享图片' }))
    await waitFor(() => expect(share).toHaveBeenCalledTimes(1))
    const shared = (share.mock.calls[0][0] as ShareData).files?.[0] as File
    expect(shared.name).toBe('ClickVibe-深夜机房.png')
    expect(screen.queryByText('分享图片失败，请先下载图片。')).toBeNull()
  })

  it.each([
    ['declines the file', vi.fn((_data?: ShareData) => false)],
    [
      'throws while checking capability',
      vi.fn((_data?: ShareData) => {
        throw new Error('not supported')
      }),
    ],
  ])('hides the share button when canShare %s', async (_name, canShare) => {
    renderPosterMock.mockResolvedValue(blob())
    setShare(canShare, vi.fn(async (_data?: ShareData) => {}))
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)
    await screen.findByTestId('poster-preview')
    expect(screen.queryByRole('button', { name: '分享图片' })).toBeNull()
  })

  it('ignores a cancelled share without a notice', async () => {
    renderPosterMock.mockResolvedValue(blob())
    setShare(
      vi.fn((_data?: ShareData) => true),
      vi.fn(async (_data?: ShareData) => {
        throw Object.assign(new Error('cancelled'), { name: 'AbortError' })
      }),
    )
    const user = userEvent.setup()
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)
    await screen.findByTestId('poster-preview')
    await user.click(screen.getByRole('button', { name: '分享图片' }))
    await waitFor(() =>
      expect(screen.queryByText('分享图片失败，请先下载图片。')).not.toBeInTheDocument(),
    )
    expect(screen.queryByRole('status')).toBeNull()
  })

  it('reports a non-cancel share failure and keeps download available', async () => {
    renderPosterMock.mockResolvedValue(blob())
    const share = vi.fn(async (_data?: ShareData) => {
      throw Object.assign(new Error('denied'), { name: 'NotAllowedError' })
    })
    setShare(vi.fn((_data?: ShareData) => true), share)
    const user = userEvent.setup()
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)
    await screen.findByTestId('poster-preview')
    await user.click(screen.getByRole('button', { name: '分享图片' }))
    expect(await screen.findByRole('status')).toHaveTextContent('分享图片失败，请先下载图片。')
    expect(screen.getByRole('button', { name: '下载图片' })).toBeEnabled()
    expect(share).toHaveBeenCalledTimes(1)
  })

  it('falls back to download guidance when navigator.share is unavailable', async () => {
    renderPosterMock.mockResolvedValue(blob())
    setShare(vi.fn((_data?: ShareData) => true), undefined)
    const user = userEvent.setup()
    render(<PosterDialog post={post} body="留言正文" onClose={() => {}} />)
    await screen.findByTestId('poster-preview')
    await user.click(screen.getByRole('button', { name: '分享图片' }))
    expect(await screen.findByRole('status')).toHaveTextContent('分享图片失败，请先下载图片。')
    expect(screen.getByRole('button', { name: '下载图片' })).toBeEnabled()
  })
})
