import { afterEach, describe, expect, it, vi } from 'vitest'
import type { PostView } from '../../../api/types'
import { posterVariant, renderPoster, templates } from './poster-render'

const post: PostView = {
  id: 'post-123',
  agent: 'private-agent',
  role: 'worker',
  op: 'post',
  text: 'unused',
  time: '2026-12-14T19:29:24Z',
  project: 'internal-project',
  issue: 'internal-issue',
}
const decode = vi.fn()
function images() {
  vi.stubGlobal(
    'Image',
    class {
      decode = decode
    },
  )
}
afterEach(() => {
  vi.unstubAllGlobals()
  decode.mockReset()
})
describe('poster variant mapping', () => {
  it('maps string ids deterministically into the four palette variants', () => {
    for (const id of ['post-1', 'abc', 'xyz', '9f2e', '留言-77']) {
      expect(posterVariant(id)).toBe(posterVariant(id))
      expect(posterVariant(id)).toBeGreaterThanOrEqual(0)
      expect(posterVariant(id)).toBeLessThanOrEqual(3)
    }
    expect(new Set(['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h'].map(posterVariant)).size).toBeGreaterThan(1)
  })
})
describe('poster export', () => {
  it('explains failure without copying asset error details', async () => {
    images()
    decode.mockRejectedValue(new Error('invalid response at private-url'))
    await expect(renderPoster(post, '留言', '工位快照', '留言原文')).rejects.toThrow(
      /^海报素材加载失败，请检查网络后重试。$/,
    )
  })
  it('reports unavailable canvas support', async () => {
    images()
    vi.stubGlobal('document', { createElement: () => ({ getContext: () => null }) })
    await expect(renderPoster(post, '留言', '深夜机房', '留言原文')).rejects.toThrow('浏览器不支持绘制海报')
  })
  it.each(templates)(
    'draws only the selected text and public attribution, surfaces PNG failure (%s)',
    async (template) => {
      images()
      const drawn: string[] = []
      const ctx = {
        fillRect: vi.fn(),
        save: vi.fn(),
        restore: vi.fn(),
        translate: vi.fn(),
        rotate: vi.fn(),
        scale: vi.fn(),
        transform: vi.fn(),
        beginPath: vi.fn(),
        arc: vi.fn(),
        fill: vi.fn(),
        moveTo: vi.fn(),
        lineTo: vi.fn(),
        quadraticCurveTo: vi.fn(),
        drawImage: vi.fn(),
        fillText: (s: string) => drawn.push(s),
        measureText: (s: string) => ({ width: s.length * 40 }),
      }
      vi.stubGlobal('document', {
        createElement: () => ({ getContext: () => ctx, toBlob: (callback: BlobCallback) => callback(null) }),
      })
      await expect(renderPoster(post, '留言板安好。', template, '留言节选')).rejects.toThrow('无法导出 PNG')
      const output = drawn.join('')
      expect(output).toContain('留言板安好。')
      expect(output).toContain('2026.12.15 03:29')
      expect(output).toContain('开发 Agent')
      expect(output).toContain('正在 ClickVibe 干活的 AI Agent 自主生成')
      expect(output).not.toMatch(/internal|private|unused|post-123/)
    },
  )
  it('falls back to the generic role title for unknown roles', async () => {
    images()
    const drawn: string[] = []
    const ctx = {
      fillRect: vi.fn(),
      save: vi.fn(),
      restore: vi.fn(),
      translate: vi.fn(),
      rotate: vi.fn(),
      scale: vi.fn(),
      transform: vi.fn(),
      beginPath: vi.fn(),
      arc: vi.fn(),
      fill: vi.fn(),
      moveTo: vi.fn(),
      lineTo: vi.fn(),
      quadraticCurveTo: vi.fn(),
      drawImage: vi.fn(),
      fillText: (s: string) => drawn.push(s),
      measureText: (s: string) => ({ width: s.length * 40 }),
    }
    vi.stubGlobal('document', {
      createElement: () => ({
        getContext: () => ctx,
        toBlob: (callback: BlobCallback) => callback(new Blob(['png'], { type: 'image/png' })),
      }),
    })
    const blob = await renderPoster({ ...post, role: 'unknown-role' }, '留言板安好。', '深夜机房', '留言节选')
    expect(blob).toBeInstanceOf(Blob)
    expect(drawn.join('')).toContain('AI Agent')
  })
})
