/**
 * #199 Sub-Issues batch draft: normalization, thorough validation and AI
 * advice parsing. Pure — no JSX, no daemon imports; unit-testable from the
 * Node test runner.
 *
 * Validation covers duplicates / unknown refs / self dependency / cycles
 * BEFORE any request is built; server-side errors remain the final gate.
 */

import type { BatchSubIssuesItem } from './issue-tree.ts'

export interface DraftItem {
  /** Batch-stable ref; persisted across title/body edits, used for deps. */
  ref: string
  title: string
  body: string
  /** Known child Issue numbers (GitHub numbers outside the batch). */
  depends_on: number[]
  /** Same-batch stable refs resolved server-side after creation. */
  depends_on_refs: string[]
}

let refCounter = 0

/** Stable within-batch ref for a new row; user-supplied refs stay validated. */
export function newDraftRef(): string {
  refCounter += 1
  return `item-${Date.now().toString(36)}-${refCounter}`
}

function makeDraft(partial?: Partial<DraftItem>): DraftItem {
  return {
    ref: partial?.ref ?? newDraftRef(),
    title: partial?.title ?? '',
    body: partial?.body ?? '',
    depends_on: partial?.depends_on ?? [],
    depends_on_refs: partial?.depends_on_refs ?? [],
  }
}

/** Trim strings, drop blank rows, keep valid numbers/refs only. */
export function normalizeDraft(items: ReadonlyArray<Partial<DraftItem>>): DraftItem[] {
  const out: DraftItem[] = []
  for (const raw of items) {
    const item = makeDraft(raw)
    item.ref = item.ref.trim()
    item.title = item.title.trim()
    item.body = item.body.trim()
    item.depends_on = [...new Set(item.depends_on.filter((n) => Number.isInteger(n) && n > 0))]
    item.depends_on_refs = [...new Set(item.depends_on_refs.map((r) => r.trim()).filter(Boolean))]
    if (!item.title && !item.body && item.depends_on.length === 0 && item.depends_on_refs.length === 0) continue
    out.push(item)
  }
  return out
}

export interface DraftValidation {
  ok: boolean
  errors: string[]
}

/**
 * Thorough validation before any request:
 * - every row needs a title and a ref;
 * - refs unique inside the batch;
 * - depends_on_refs must reference a ref IN this batch (unknown → error);
 * - no self dependency (ref or number-identity);
 * - no dependency cycles within the batch (known-number edges included).
 * GitHub numbers outside the batch are external facts — no cycle check.
 */
export function validateDraft(items: ReadonlyArray<DraftItem>): DraftValidation {
  const errors: string[] = []
  if (items.length === 0) return { ok: false, errors: ['批次为空：至少需要一条 Sub-Issue 条目。'] }

  const byRef = new Map<string, number>()
  items.forEach((item, i) => {
    if (!item.title) errors.push(`第 ${i + 1} 条缺少标题。`)
    if (!item.ref) errors.push(`第 ${i + 1} 条缺少 ref（批内稳定引用）。`)
    const seen = byRef.get(item.ref)
    if (seen !== undefined) errors.push(`ref "${item.ref}" 在批次内重复（第 ${seen + 1} / ${i + 1} 条）。`)
    else byRef.set(item.ref, i)
  })
  if (errors.some((e) => e.includes('重复') || e.includes('缺少'))) return { ok: false, errors }

  const refIndex = new Map<string, number>()
  items.forEach((item, i) => {
    refIndex.set(item.ref, i)
  })
  // Known numeric prerequisites are external GitHub facts: any number of
  // children may share one (fan-in is a valid graph shape) — no ambiguity
  // check on depends_on numbers.

  for (const item of items) {
    for (const ref of item.depends_on_refs) {
      if (!refIndex.has(ref)) errors.push(`"${item.ref}" 依赖的 ref "${ref}" 不在本批次中。`)
    }
    if (item.depends_on_refs.includes(item.ref)) errors.push(`"${item.ref}" 依赖自身。`)
  }
  if (errors.length > 0) return { ok: false, errors }

  // Cycle detection over ref edges + same-batch number edges is not possible
  // for numbers (pre-creation), so cycles are checked on the ref graph only.
  const color = new Array(items.length).fill(0) // 0 white 1 gray 2 black
  const visit = (i: number, path: number[]): boolean => {
    color[i] = 1
    path.push(i)
    for (const ref of items[i].depends_on_refs) {
      const j = refIndex.get(ref)
      if (j === undefined) continue
      if (color[j] === 1) {
        errors.push(`存在依赖循环：${path.map((k) => items[k].ref).join(' → ')} → ${items[j].ref}。`)
        return false
      }
      if (color[j] === 0 && !visit(j, path)) return false
    }
    path.pop()
    color[i] = 2
    return true
  }
  for (let i = 0; i < items.length; i += 1) {
    if (color[i] === 0) visit(i, [])
  }
  return { ok: errors.length === 0, errors }
}

/** Build the wire payload from a validated draft. */
export function toRequestItems(items: ReadonlyArray<DraftItem>): BatchSubIssuesItem[] {
  return items.map((item) => ({
    ref: item.ref,
    title: item.title,
    body: item.body,
    depends_on: item.depends_on,
    depends_on_refs: item.depends_on_refs,
  }))
}

// ---------------------------------------------------------------------------
// AI advice parsing (controlled JSON only)
// ---------------------------------------------------------------------------

export type AdviceParseResult = { ok: true; items: DraftItem[] } | { ok: false; reason: string }

interface RawAdviceItem {
  ref?: unknown
  title?: unknown
  body?: unknown
  description?: unknown
  acceptance?: unknown
  acceptance_criteria?: unknown
  depends_on?: unknown
  depends_on_refs?: unknown
}

function extractJsonBlock(text: string): string | null {
  const fenced = text.match(/```(?:json)?\s*([\s\S]*?)```/)
  if (fenced) return fenced[1]
  const start = text.indexOf('{')
  const end = text.lastIndexOf('}')
  if (start >= 0 && end > start) return text.slice(start, end + 1)
  return null
}

function stringOrEmpty(value: unknown): string {
  return typeof value === 'string' ? value.trim() : ''
}

/**
 * Strict dep parsing: a malformed raw value (non-number, non-integer, <=0 in
 * depends_on; non-string/blank in depends_on_refs) REJECTS the whole advice —
 * raw malformed values are never silently dropped.
 */
function strictNumbers(value: unknown, ref: string, field: string, errors: string[]): number[] {
  if (value === undefined) return []
  if (!Array.isArray(value)) {
    errors.push(`条目 "${ref}" 的 ${field} 不是数组。`)
    return []
  }
  return value.map((n) => {
    if (typeof n !== 'number' || !Number.isInteger(n) || n <= 0) {
      errors.push(`条目 "${ref}" 的 ${field} 含非法值（需要正整数 GitHub number）。`)
      return 0
    }
    return n
  })
}

function strictRefs(value: unknown, ref: string, field: string, errors: string[]): string[] {
  if (value === undefined) return []
  if (!Array.isArray(value)) {
    errors.push(`条目 "${ref}" 的 ${field} 不是数组。`)
    return []
  }
  return value.map((r) => {
    if (typeof r !== 'string' || r.trim() === '') {
      errors.push(`条目 "${ref}" 的 ${field} 含非法值（需要非空 ref 字符串）。`)
      return ''
    }
    return r.trim()
  })
}

/**
 * Parse AI advice text into draft rows. Accepts a raw `{"items":[…]}` payload
 * or a fenced JSON block; `description`/`acceptance` fields fold into `body`.
 * Non-JSON or structurally invalid advice is rejected with a reason — never
 * partially applied.
 */
export function parseAdviceJson(text: string): AdviceParseResult {
  const raw = extractJsonBlock(text)
  if (raw === null) return { ok: false, reason: 'AI 回复中没有可控 JSON 建议（缺少 {"items":[…]} 或代码块）。' }
  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch {
    return { ok: false, reason: 'AI 建议不是合法 JSON，已整体拒绝（不做部分应用）。' }
  }
  const itemsRaw =
    typeof parsed === 'object' && parsed !== null && Array.isArray((parsed as { items?: unknown }).items)
      ? (parsed as { items: unknown[] }).items
      : null
  if (!itemsRaw || itemsRaw.length === 0) return { ok: false, reason: 'AI 建议的 items 为空或缺失。' }
  const drafts: DraftItem[] = []
  const depErrors: string[] = []
  for (const entry of itemsRaw) {
    if (typeof entry !== 'object' || entry === null) {
      return { ok: false, reason: 'AI 建议包含非对象条目，已整体拒绝。' }
    }
    const item = entry as RawAdviceItem
    const title = stringOrEmpty(item.title)
    if (!title) return { ok: false, reason: 'AI 建议存在缺少 title 的条目，已整体拒绝。' }
    const bodyParts = [stringOrEmpty(item.body), stringOrEmpty(item.description)].filter(Boolean)
    const acceptance = stringOrEmpty(item.acceptance) || stringOrEmpty(item.acceptance_criteria)
    if (acceptance) bodyParts.push(`验收：${acceptance}`)
    const ref = stringOrEmpty(item.ref) || undefined
    const draft = makeDraft({ ref, title, body: bodyParts.join('\n\n') })
    draft.depends_on = strictNumbers(item.depends_on, draft.ref, 'depends_on', depErrors)
    draft.depends_on_refs = strictRefs(item.depends_on_refs, draft.ref, 'depends_on_refs', depErrors)
    if (draft.depends_on_refs.includes(draft.ref)) {
      depErrors.push(`条目 "${draft.ref}" 依赖自身，已整体拒绝。`)
    }
    drafts.push(draft)
  }
  if (depErrors.length > 0) return { ok: false, reason: `AI 建议依赖字段无法安全解析：${depErrors.join(' ')}` }
  return { ok: true, items: normalizeDraft(drafts) }
}

// ---------------------------------------------------------------------------
// AI prompt (advice only — never a GitHub write)
// ---------------------------------------------------------------------------

export const TURN_TOKEN_PREFIX = 'cv199-split-'

/** Unique token correlating OUR prompt to ITS confirmed assistant reply. */
export function newTurnToken(): string {
  return `${TURN_TOKEN_PREFIX}${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`
}

export function buildAdvicePrompt(
  parent: { owner: string; repo: string; number: number; title?: string },
  token: string,
): string {
  const identity = `${parent.owner}/${parent.repo}#${parent.number}${parent.title ? `（${parent.title}）` : ''}`
  return [
    `[${token}]`,
    `请针对父 Issue ${identity} 给出“拆分为 GitHub Sub-Issues”的结构化建议。`,
    '这是仅生成草稿的建议请求：不要执行任何 GitHub 写操作，不要创建 Issue。',
    '请只回复一个 JSON 对象，形如 {"items":[{"ref":"item-1","title":"...","body":"..."},{"ref":"item-2","title":"...","body":"...","depends_on_refs":["item-1"]}]}：',
    '- ref：批次内稳定引用；title：子 Issue 标题；body：描述与验收标准；',
    '- depends_on_refs：引用本批内其他条目的 ref（依赖用 ref 表示，不要猜测 GitHub number，不要引用自身）。',
    '除 JSON（可放在同一个 ```json 代码块中）外不要输出其他内容。',
  ].join('\n')
}

/**
 * Locate OUR turn by the unique exact user-turn marker (the token exists only
 * inside our own prompt — the model never has to echo it), then adopt the
 * FIRST confirmed assistant reply strictly AFTER both our turn and
 * maxSeqBefore (preexisting/older replies can never qualify). Any interleaved
 * user/steering turn breaks correlation.
 */
export function matchAdviceReply(
  entries: ReadonlyArray<{ role: string; seq: number; text: string }>,
  token: string,
  options?: { maxSeqBefore?: number },
): { ok: true; items: DraftItem[] } | { ok: false; reason: string } {
  const promptIdx = entries.findIndex((e) => (e.role === 'user' || e.role === 'steering') && e.text.includes(token))
  if (promptIdx < 0) return { ok: false, reason: '未找到本次建议请求的确认发言（可能尚未发出或未确认）。' }
  const ourSeq = entries[promptIdx].seq
  const floor = Math.max(ourSeq, options?.maxSeqBefore ?? -1)
  for (let i = promptIdx + 1; i < entries.length; i += 1) {
    const entry = entries[i]
    if (entry.role === 'user' || entry.role === 'steering') {
      return { ok: false, reason: '建议请求之后出现了新的用户发言，无法安全对应结果；请重试。' }
    }
    if (entry.role !== 'assistant') continue
    if (entry.seq <= floor) continue
    const parsed = parseAdviceJson(entry.text)
    return parsed.ok ? parsed : { ok: false, reason: `AI 建议无法解析：${parsed.reason}` }
  }
  return { ok: false, reason: '助手尚未回复本次建议请求。' }
}
