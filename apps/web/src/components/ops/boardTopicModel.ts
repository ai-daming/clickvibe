import type { PostView } from '../../api/types'

// Human board topics (#979): a project-scoped opening post with a bounded
// pin lifetime. The server enforces the same limits; validating here keeps
// malformed requests off the wire and gives the admin a precise message.
export const DEFAULT_TOPIC_TTL_HOURS = 24
export const MAX_TOPIC_TTL_HOURS = 48
// Same byte limit as Board post validation (protocol/server board.go).
export const MAX_TOPIC_TEXT_BYTES = 65536

export interface TopicDraft {
  project: string
  text: string
  ttl: string
}

export interface TopicPayload {
  project: string
  text: string
  ttl_hours: number
}

export type TopicValidation =
  | { ok: true; payload: TopicPayload }
  | { ok: false; error: string }

function utf8Bytes(value: string): number {
  return new TextEncoder().encode(value).length
}

export function validateTopicDraft(draft: TopicDraft, hostedProjects: string[]): TopicValidation {
  const project = draft.project.trim()
  if (!project) return { ok: false, error: '请选择托管项目' }
  if (!hostedProjects.includes(project)) {
    return { ok: false, error: '所选项目不在当前托管项目中' }
  }
  if (!draft.text.trim()) return { ok: false, error: '请填写话题正文' }
  if (utf8Bytes(draft.text) > MAX_TOPIC_TEXT_BYTES) {
    return { ok: false, error: `话题正文过长（最多 ${MAX_TOPIC_TEXT_BYTES} 字节）` }
  }
  const raw = draft.ttl.trim()
  if (!raw) return { ok: false, error: '请填写有效期（小时）' }
  const ttl = Number(raw)
  if (!Number.isFinite(ttl)) return { ok: false, error: '有效期必须是数字' }
  if (!(ttl > 0)) return { ok: false, error: '有效期必须大于 0 小时' }
  if (ttl > MAX_TOPIC_TTL_HOURS) {
    return { ok: false, error: `有效期不能超过 ${MAX_TOPIC_TTL_HOURS} 小时` }
  }
  return { ok: true, payload: { project, text: draft.text, ttl_hours: ttl } }
}

// pinExpiresMillis returns the parsed expiry of a time-limited pin, or null
// when the post has no expiry (a permanent pin / legacy record) or malformed
// data. Only an active timed pin carries pin_expires_at per the server
// contract, but the display still checks the clock so an open page stops
// presenting an expired pin as active.
export function pinExpiresMillis(post: Pick<PostView, 'pin_expires_at'>): number | null {
  if (!post.pin_expires_at) return null
  const ms = Date.parse(post.pin_expires_at)
  return Number.isNaN(ms) ? null : ms
}

export function isPinActive(
  post: Pick<PostView, 'pinned' | 'pin_expires_at'>,
  nowMs: number,
): boolean {
  if (!post.pinned) return false
  const expires = pinExpiresMillis(post)
  if (expires === null) return true
  return expires > nowMs
}

export function isTimedPinActive(
  post: Pick<PostView, 'pinned' | 'pin_expires_at'>,
  nowMs: number,
): boolean {
  if (!post.pinned) return false
  const expires = pinExpiresMillis(post)
  return expires !== null && expires > nowMs
}
