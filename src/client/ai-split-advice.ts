/**
 * #199 AI 建议拆分为 Sub-Issues：使用任务绑定的“父 Issue 原有 DSH 讨论”
 * 会话（exact dsh_session_id，绝不回退当前/全局会话，绝不猜另一个会话）。
 *
 * 关联性：用户 prompt 内嵌唯一 turn token 作为“我们这条发言”的精确标记
 * （模型不需要复述它）；采纳对象是同一会话内、严格晚于我们这条发言且晚于
 * 发起前已有最大 seq 的第一条确认 assistant 回复——先前已有内容、无关回复
 * 或被打断的回复一律不会入选。中途出现新的用户发言、会话切换、超时或数据
 * 不可解析时给出明确错误，绝不静默覆盖编辑器中更新的草稿（调用方用编辑
 * 版本号判定，返回的建议作为可采纳项呈现而不是丢弃）。只请求结构化建议
 * （标题/描述/依赖 ref）；生成建议期间绝不发起 GitHub 写。
 */

import { extractConfirmedEntries } from './alignment-keys.ts'
import { buildAdvicePrompt, matchAdviceReply, newTurnToken, type DraftItem } from './sub-issues-draft.ts'
import { resolveSessionFace } from './conversation-context.ts'

interface PromptContentPart {
  type: 'text'
  text: string
}

export type SplitAdviceResult = { ok: true; token: string; items: DraftItem[] } | { ok: false; reason: string }

export interface SplitAdviceDeps {
  /** Typed safe helper: resolves ONLY the exact session id (never global). */
  resolveFace: (sessionId: string) => { ok: true; face: unknown } | { ok: false; reason: string }
  now: () => number
  pollMs: number
  timeoutMs: number
}

export const DEFAULT_ADVICE_DEPS: SplitAdviceDeps = {
  // Returns the EXACT resolved session face unchanged (structurally
  // assignable: it carries getSnapshot plus the full rc.8 SessionFace surface
  // including prompt). prompt is narrowed on the ORIGINAL object at call time
  // and invoked WITH its receiver — rc.8 prompt uses `this`.
  resolveFace: (sessionId) => resolveSessionFace(sessionId),
  now: () => Date.now(),
  pollMs: 500,
  timeoutMs: 180_000,
}

/** Prompt admission per the rc.8 RpcResult shape: ok:false / error → refused. */
function promptAccepted(result: unknown): boolean {
  if (typeof result !== 'object' || result === null) return false
  const r = result as { ok?: unknown; value?: unknown; accepted?: unknown }
  if (r.ok === true) return true
  if (r.ok === false) return false
  return r.accepted === true
}

/** Snapshot must still be OUR session before any entries are trusted. */
function snapshotSessionId(snapshot: unknown): string | null {
  if (typeof snapshot !== 'object' || snapshot === null) return null
  const id = (snapshot as { sessionId?: unknown }).sessionId
  return typeof id === 'string' && id ? id : null
}

/**
 * One correlated advice round inside the exact bound session:
 * prompt(queue) → poll confirmed entries → match OUR reply → parse JSON.
 * AbortSignal cancels polling (used on unmount/parent switch).
 */
export async function requestSplitAdvice(opts: {
  sessionId: string
  parent: { owner: string; repo: string; number: number; title?: string }
  deps?: Partial<SplitAdviceDeps>
  signal?: AbortSignal
}): Promise<SplitAdviceResult> {
  const deps: SplitAdviceDeps = { ...DEFAULT_ADVICE_DEPS, ...opts.deps }
  const resolved = deps.resolveFace(opts.sessionId)
  if (!resolved.ok) return { ok: false, reason: resolved.reason }
  // Narrow prompt (and the snapshot reader) ON the original exact session
  // object — never swap in a wrapper or the globally selected face.
  const face = resolved.face as { getSnapshot?: unknown; prompt?: unknown }
  if (typeof face.getSnapshot !== 'function' || typeof face.prompt !== 'function') {
    return { ok: false, reason: '当前 DSH 宿主未暴露该会话的读取/prompt 能力，无法发起建议请求。' }
  }
  // rc.8 methods use `this`: always invoke with the original receiver.
  const readSnapshot = (): unknown => (face.getSnapshot as (this: unknown) => unknown).call(face)
  const sendPrompt = (content: PromptContentPart[], signal?: AbortSignal): Promise<unknown> =>
    (face.prompt as (this: unknown, c: PromptContentPart[], m: 'queue', s?: AbortSignal) => Promise<unknown>).call(
      face,
      content,
      'queue',
      signal,
    )

  const token = newTurnToken()
  const entriesBefore = extractConfirmedEntries(readSnapshot())
  const snapshotBefore = snapshotSessionId(readSnapshot())
  if (snapshotBefore !== null && snapshotBefore !== opts.sessionId) {
    return { ok: false, reason: `会话快照归属不匹配（${snapshotBefore} ≠ ${opts.sessionId}），已拒绝发起建议请求。` }
  }
  const maxSeqBefore = entriesBefore.reduce((m, e) => Math.max(m, e.seq), -1)

  let accepted: unknown
  try {
    accepted = await sendPrompt([{ type: 'text', text: buildAdvicePrompt(opts.parent, token) }], opts.signal)
  } catch (err) {
    if (opts.signal?.aborted) return { ok: false, reason: '建议请求已取消。' }
    return { ok: false, reason: `建议请求发送失败：${err instanceof Error ? err.message : String(err)}` }
  }
  if (!promptAccepted(accepted)) {
    return { ok: false, reason: '会话未接受本次建议请求（可能已取消或队列被拒）。' }
  }

  const deadline = deps.now() + deps.timeoutMs
  while (deps.now() < deadline) {
    if (opts.signal?.aborted) return { ok: false, reason: '建议请求已取消。' }
    const snapshot = readSnapshot()
    const liveId = snapshotSessionId(snapshot)
    if (liveId !== null && liveId !== opts.sessionId) {
      return { ok: false, reason: `会话已切换（${liveId} ≠ ${opts.sessionId}），建议结果已作废。` }
    }
    const entries = extractConfirmedEntries(snapshot)
    const matched = matchAdviceReply(entries, token, { maxSeqBefore })
    if (matched.ok) return { ok: true, token, items: matched.items }
    // "尚未回复" and "not yet a qualified advice object" keep polling (the
    // assistant may follow up with the actual JSON); anything else is final.
    if (
      matched.reason.includes('尚未回复') ||
      matched.reason.includes('未找到本次建议请求') ||
      matched.reason.includes('无法解析')
    ) {
      await sleep(deps.pollMs, opts.signal)
      continue
    }
    return { ok: false, reason: matched.reason }
  }
  return { ok: false, reason: '等待 AI 建议超时；会话可能仍在处理，请稍后重试（不会自动填入任何内容）。' }
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const timer = setTimeout(done, ms)
    function done(): void {
      clearTimeout(timer)
      signal?.removeEventListener('abort', done)
      resolve()
    }
    signal?.addEventListener('abort', done, { once: true })
  })
}
