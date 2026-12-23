/// <reference lib="es2022.intl" />

export type Passage = readonly [number, number]

// Match against the entire post BEFORE slicing: a user can select part of a URL.
// Issue references may carry a repo prefix (repo#123). Multi-segment paths may be
// relative (src/index.ts, 目录/子目录/文件), absolute (/etc/hosts, /用户/文档/密码),
// Windows (C:\Users\me\a.txt) or contain digits (logs/2024/a.txt). Absolute paths
// are recognised by their leading separator; relative paths need a letter/underscore
// leading each candidate so numeric dates (2024/05/06) and two-option prose stay put.
const address =
  /(?:[a-z][\w+.-]*:\/\/|mailto:|cv-artifact:|www\.)[^\s，。；！？、（）【】《》“”"'<>]+|(?:[\w.+-]+@)?(?:[\w-]+\.)+[a-z]{2,63}\b(?::\d+)?(?:[/?#][^\s，。；！？、（）【】《》“”"'<>]*)?|(?:localhost|(?:\d{1,3}\.){3}\d{1,3}|\[[a-f\d:]+\])(?::\d+)?(?:\/[^\s，。；！？、（）【】《》“”"'<>]*)?|(?:[\w.-]+(?:\/[\w.-]+)*)?#\d+|(?:[A-Za-z]:)?[\\/]+(?=[\p{L}_])[\p{L}\p{N}_.-]+(?:[\\/][\p{L}\p{N}_.-]+)+|(?=[\p{L}_])[\p{L}\p{N}_.-]+(?:[\\/][\p{L}\p{N}_.-]+){2,}|(?=[\p{L}_])[\p{L}\p{N}_.-]+[\\/][\p{L}\p{N}_.-]*\.[\p{L}\p{N}]+/giu

function graphemes(s: string) {
  if (typeof Intl.Segmenter !== 'function') return Array.from(s)
  return Array.from(new Intl.Segmenter(undefined, { granularity: 'grapheme' }).segment(s), (part) => part.segment)
}

export function posterExcerpt(body: string, selection?: Passage): string {
  const [start, end] = selection ?? [0, body.length]
  let text = '',
    cursor = start
  for (const match of body.matchAll(address)) {
    const stop = match.index + match[0].length
    if (stop <= start) continue
    if (match.index >= end) break
    text += body.slice(cursor, match.index) + '…'
    cursor = stop
  }
  text = (text + body.slice(cursor, end)).trim()
  if (!text.replace(/[\s…]/g, '')) return ''
  if (selection || (text.length <= 100 && text.split('\n').length <= 6)) return text

  // Prefer a contiguous closing thought to the truncated opening on a list card.
  const paragraphs = text
    .split(/\n+/)
    .map((p) => p.trim())
    .filter((p) => p.replace(/[\s…]/g, ''))
  const paragraph = paragraphs.reverse().find((p) => p.length >= 10) ?? paragraphs[0]!
  let excerpt = ''
  for (const sentence of paragraph.split(/(?<=[。！？])|(?<=[.!?])(?=\s)/u).reverse()) {
    if ((sentence + excerpt).length > 100) break
    excerpt = sentence + excerpt
  }
  return excerpt.trim() || graphemes(paragraph).slice(0, 100).join('')
}

// Use the same page boundaries for all styles. Keep long manual selections intact.
export function posterPages(text: string) {
  const pages: string[] = []
  let page = '',
    count = 0,
    breaks = 0
  for (const char of graphemes(text)) {
    if (count >= 112 || breaks >= 7) {
      if (page.trim()) pages.push(page)
      page = ''
      count = breaks = 0
    }
    page += char
    count++
    if (char.includes('\n')) breaks++
  }
  if (page.trim()) pages.push(page)
  return pages
}

// Use word boundaries when available. Bind closing punctuation to its word,
// and fall back to graphemes for a token wider than a full line.
const words = typeof Intl.Segmenter === 'function' ? new Intl.Segmenter('zh', { granularity: 'word' }) : null

function keepPunctuation(pieces: string[]) {
  const tokens: string[] = []
  for (const token of pieces) {
    if (tokens.length && /^[，。？！、：；”）》.,!?;:]/.test(token)) tokens[tokens.length - 1] += token
    else tokens.push(token)
  }
  return tokens
}

export function wrapQuote(text: string, measure: (s: string) => number, width: number | ((index: number) => number)) {
  const lines: string[] = []
  const available = () => (typeof width === 'number' ? width : width(lines.length))
  for (const paragraph of text.split(/\r?\n/)) {
    const pieces = words ? Array.from(words.segment(paragraph), (s) => s.segment) : graphemes(paragraph)
    let line = '',
      pause = 0
    for (const token of keepPunctuation(pieces)) {
      if (line && measure(line + token) > available()) {
        if (pause && pause >= line.length * 0.6) {
          lines.push(line.slice(0, pause))
          line = line.slice(pause)
        }
        if (line && measure(line + token) > available()) {
          lines.push(line)
          line = ''
        }
        pause = 0
      }
      if (measure(token) > available()) {
        for (const c of keepPunctuation(graphemes(token))) {
          if (line && measure(line + c) > available()) {
            lines.push(line)
            line = ''
          }
          line += c
        }
      } else line += token
      if (/[，。！？：；、]$/.test(token)) pause = line.length
    }
    lines.push(line)
  }
  return lines
}

export function posterTime(at: string) {
  const time = new Date(at)
  if (!Number.isFinite(time.getTime())) return ''
  return new Date(time.getTime() + 8 * 3600_000).toISOString().slice(0, 16).replace(/-/g, '.').replace('T', ' ')
}
