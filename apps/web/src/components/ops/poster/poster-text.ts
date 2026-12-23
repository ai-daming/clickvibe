/// <reference lib="es2022.intl" />

export type Passage = readonly [number, number]

// Match against the entire post BEFORE slicing: a user can select part of a URL.
// Issue references may carry a repo prefix (repo#123). Paths are matched as complete
// runs of segments, including absolute (/etc/hosts, /123/secret/file.txt,
// /.config/secret), relative (src/index.ts, ../data/secret.txt, 目录/机密),
// Windows (D:\数据\档案\名单.txt) and digit-bearing paths, then ordinary dates,
// short numeric pairs (12/30) and one-character either/or pairs (开/关, 是/否)
// are left readable; a pure-Han prefix over a single forward slash keeps only
// when the second segment is an independent address with an explicit marker
// (参考/abc@example.com, 项目/repo#123, 地址/localhost:9090); paths with a
// second segment carrying an extension or extra separators are protected whole
// (机密项目/secret.txt, 机密项目\secret.txt, 机密项目/secret.txt\private).
// Bare IPv6
// addresses are covered without swallowing ordinary times (12:30, 12:30:45).
const h = String.raw`[0-9a-f]{1,4}`
const ipv4 = String.raw`(?:\d{1,3}\.){3}\d{1,3}`
const ipv6 = [
  String.raw`(?:${h}:){7}${h}`,
  String.raw`(?:${h}:){6}${ipv4}`,
  String.raw`(?:(?:${h}:){1,6}:|::)(?:${h}:){0,5}${ipv4}`,
  String.raw`(?:(?:${h}:){1,7}:|::)(?:${h}(?::${h}){0,6})?`,
].join('|')
const tail = String.raw`[^\s，。；！？、（）【】《》“”"'<>]`
const segment = String.raw`(?:\.{1,2}|[\p{L}\p{N}_.-]*[\p{L}\p{N}_-])`
const sep = String.raw`[\\/]`
const path = String.raw`(?:[A-Za-z]:)?${sep}*${segment}(?:${sep}${segment})+`
const address = new RegExp(
  [
    String.raw`(?:[a-z][\w+.-]*://|mailto:|cv-artifact:|www\.)${tail}+`,
    String.raw`(?:[\w.+-]+@)?(?:[\w-]+\.)+[a-z]{2,63}\b(?::\d+)?(?:[/?#]${tail}*)?`,
    String.raw`\[(?:${ipv6})(?:%[0-9a-z_.-]+)?\](?::\d+)?(?:/${tail}*)?`,
    String.raw`(?:[\w.+-]+@)?(?:localhost|${ipv4})(?::\d+)?(?:/${tail}*)?`,
    String.raw`(?<![\w])(?:${ipv6})(?:%[0-9a-z_.-]+)?(?![\w:])(?:/${tail}*)?`,
    String.raw`(?:[\w.-]+(?:/[\w.-]+)*)?#\d+`,
  ].join('|'),
  'giu',
)
const pathAddress = new RegExp(String.raw`(${path})`, 'giu')
const pathSeparator = new RegExp(sep)

function isOrdinaryProse(text: string) {
  if (!/^(?:[A-Za-z]:)?[\\/]/.test(text)) {
    const parts = text.split(pathSeparator)
    if (parts.length === 3 && parts.every((part) => /^\d+$/.test(part))) {
      const [year, month, day] = parts
      const date =
        (year.length === 4 && month.length <= 2 && day.length <= 2) ||
        (year.length <= 2 && month.length <= 2 && day.length === 4) ||
        (year.length === 2 && month.length === 2 && day.length === 2)
      if (date) return true
    }
    if (parts.length === 2) {
      if (parts.every((part) => /^\d{1,4}$/.test(part))) return true
      if (parts.every((part) => /^\p{Script=Han}$/u.test(part))) return true
    }
  }
  return false
}

// Identify path spans and other addresses independently, drop only the ordinary
// prose exceptions of paths (dates, numeric and either/or pairs, and a prefix
// ending right where an independent address starts), then merge the remaining
// overlapping spans: a prose exception must not shield an address it overlaps.
function sensitiveSpans(body: string, start: number, end: number) {
  const addressEnds = new Map<number, number>()
  const spans: Array<[number, number]> = []
  for (const match of body.matchAll(address)) {
    addressEnds.set(match.index, match.index + match[0].length)
    spans.push([match.index, match.index + match[0].length])
  }
  const hanPrefix = /^\p{Script=Han}+$/u
  for (const match of body.matchAll(pathAddress)) {
    const from = match.index
    if (isOrdinaryProse(match[1])) continue
    // Default: merge the whole path. Keep a pure-Han prefix over a single
    // forward slash only when the second segment starts an independent address
    // with an explicit marker (参考/abc@example.com, 项目/repo#123,
    // 地址/localhost:9090); the address itself is redacted from that point.
    // Every other path is merged whole (机密项目/secret.txt,
    // 机密项目\secret.txt, 机密项目/secret.txt\private).
    const at = match[1].search(pathSeparator)
    const to = from + match[1].length
    const addrEnd = addressEnds.get(from + at + 1)
    if (
      match[1][at] === '/' &&
      hanPrefix.test(match[1].slice(0, at)) &&
      !pathSeparator.test(match[1].slice(at + 1)) &&
      addrEnd !== undefined &&
      /@|#\d|:\d/.test(body.slice(to, addrEnd))
    ) continue
    spans.push([from, to])
  }
  spans.sort((a, b) => a[0] - b[0] || b[1] - a[1])
  const merged: Array<[number, number]> = []
  for (const span of spans) {
    const [from, to] = span
    if (to <= start) continue
    if (from >= end) break
    const last = merged[merged.length - 1]
    if (last && from <= last[1]) last[1] = Math.max(last[1], to)
    else merged.push([Math.max(from, start), Math.min(to, end)])
  }
  return merged
}

function graphemes(s: string) {
  if (typeof Intl.Segmenter !== 'function') return Array.from(s)
  return Array.from(new Intl.Segmenter(undefined, { granularity: 'grapheme' }).segment(s), (part) => part.segment)
}

export function posterExcerpt(body: string, selection?: Passage): string {
  const [start, end] = selection ?? [0, body.length]
  let text = '',
    cursor = start
  for (const [from, to] of sensitiveSpans(body, start, end)) {
    text += body.slice(cursor, from) + '…'
    cursor = to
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
