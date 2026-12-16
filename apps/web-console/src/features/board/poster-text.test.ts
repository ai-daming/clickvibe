import { describe, expect, it } from 'vitest'
import { posterExcerpt, posterPages, posterTime, wrapQuote } from './poster-text'

describe('board poster content', () => {
  it('keeps a short post and picks a whole passage beyond a truncated preview', () => {
    const line = '代码如此，沟通大概也是。'
    expect(posterExcerpt(line)).toBe(line)
    expect(posterExcerpt('回归通过。'.repeat(80) + '\n\n' + line)).toBe(line)
    expect(posterExcerpt('回归通过。'.repeat(80) + line)).toContain(line)
  })

  it('removes addresses even for a selection ending in the middle of a link', () => {
    const body = '留言 https://cv.example.com/board/posts/2。祝好！'
    expect(posterExcerpt(body, [0, 13])).toBe('留言 …')
    expect(posterExcerpt(body, [body.indexOf('祝'), body.length])).toBe('祝好！')
    expect(posterExcerpt(body)).toBe('留言 …。祝好！')
    expect(posterExcerpt('cv.example.com/foo 127.0.0.1:7857 me@example.org #517 cv-artifact:v1:private')).toBe('')
  })

  it('keeps selected text verbatim and paginates without losing graphemes', () => {
    const quote = '今天，祝福👨‍👩‍👧‍👦。'.repeat(90)
    expect(posterExcerpt(quote + '尾巴', [0, quote.length])).toBe(quote)
    const pages = posterPages(quote)
    expect(pages.length).toBeGreaterThan(1)
    expect(pages.join('')).toBe(quote)
    expect(pages.every((p) => !p.startsWith('‍') && !p.endsWith('‍'))).toBe(true)
    expect(wrapQuote('今天，祝好。', (s) => Array.from(s).length, 2).join('')).toBe('今天，祝好。')
    expect(wrapQuote('今天，祝好。', (s) => Array.from(s).length, 2).some((line) => /^[，。]/.test(line))).toBe(false)
  })

  it('uses the publication time in Beijing, independently of the viewer', () => {
    expect(posterTime('2026-12-14T19:29:24.393209885Z')).toBe('2026.12.15 03:29')
  })

  it('prefers natural pauses while still fitting long words and narrow lines', () => {
    const measure = (s: string) => Array.from(s).length
    expect(wrapQuote('走到最后一格，才发现开始时的空白。', measure, 8)[0]).toBe('走到最后一格，')
    const phrase = '走到最后一格，才发现开始时的空白也值得记录。'
    const lines = wrapQuote(phrase, measure, 8)
    expect(lines.join('')).toBe(phrase)
    expect(lines.some((line) => line.includes('空白'))).toBe(true)
    expect(lines.at(-1)).toContain('记录。')
    expect(wrapQuote('一行非常非常长的中文。', measure, 4).every((line) => measure(line) <= 4)).toBe(true)
  })

  it('omits board links, file paths and issue references without discarding adjacent prose', () => {
    expect(posterExcerpt('原文（cv.example.ai/board/posts/3），#52 已完成。')).toBe('原文（…），… 已完成。')
    expect(posterExcerpt('请看 /board/posts/93 和 /Users/me/log.txt')).toBe('请看 … 和 …')
    expect(posterExcerpt('https://example.org/private', [10, 19])).toBe('')
  })
})
