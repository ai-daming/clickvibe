// Issue #1089: 16×16 pixel character avatars for the RPG theme. Each avatar
// is a crisp inline SVG on a 16×16 grid (image-rendering: pixelated via
// CSS). The element is always in the DOM so business markup stays identical
// across themes; theme-rpg.css shows it only under [data-theme='rpg'] — the
// classic theme keeps today's look byte-for-byte.
//
// Kind resolution prefers real role facts (lead / worker / reviewer, and the
// integrator specialist) and falls back to name-text heuristics, ending on
// the worker avatar as the reasonable default.

export type PixelAvatarKind = 'lead' | 'worker' | 'reviewer' | 'integrator' | 'human'

const RECTS: Record<PixelAvatarKind, Array<[number, number, number, number, string]>> = {
  lead: [
    [0, 0, 16, 16, '#3b2618'],
    [4, 1, 8, 2, '#ffd97d'],
    [3, 3, 10, 2, '#c96f28'],
    [4, 5, 8, 5, '#f6c79c'],
    [5, 6, 2, 2, '#2b1a0e'],
    [9, 6, 2, 2, '#2b1a0e'],
    [3, 10, 10, 5, '#315edf'],
    [6, 10, 4, 5, '#ffd97d'],
  ],
  worker: [
    [0, 0, 16, 16, '#243b32'],
    [4, 2, 8, 3, '#4dabf7'],
    [4, 5, 8, 5, '#f6c79c'],
    [5, 6, 2, 2, '#1c2230'],
    [9, 6, 2, 2, '#1c2230'],
    [3, 10, 10, 5, '#2f7d44'],
    [12, 8, 2, 6, '#ced4da'],
  ],
  reviewer: [
    [0, 0, 16, 16, '#33223b'],
    [4, 2, 8, 3, '#b197fc'],
    [4, 5, 8, 5, '#f6c79c'],
    [4, 6, 3, 2, '#74c0fc'],
    [9, 6, 3, 2, '#74c0fc'],
    [7, 6, 2, 1, '#1c2230'],
    [3, 10, 10, 5, '#6741d9'],
  ],
  integrator: [
    [0, 0, 16, 16, '#3b2818'],
    [3, 2, 10, 3, '#adb5bd'],
    [4, 5, 8, 5, '#f6c79c'],
    [5, 6, 2, 2, '#2b1a0e'],
    [9, 6, 2, 2, '#2b1a0e'],
    [3, 10, 10, 5, '#d96b27'],
    [1, 9, 3, 5, '#ffd97d'],
  ],
  human: [
    [0, 0, 16, 16, '#4a2e1b'],
    [3, 1, 2, 2, '#ffd97d'],
    [7, 1, 2, 2, '#ffd97d'],
    [11, 1, 2, 2, '#ffd97d'],
    [3, 3, 10, 2, '#f0a259'],
    [4, 5, 8, 5, '#f6c79c'],
    [5, 6, 2, 2, '#2b1a0e'],
    [9, 6, 2, 2, '#2b1a0e'],
    [3, 10, 10, 5, '#b52b21'],
    [6, 10, 4, 5, '#f4e7cb'],
  ],
}

function roleToKind(role?: string): PixelAvatarKind | null {
  const r = (role ?? '').toLowerCase()
  if (r === 'lead' || r === 'human') return r === 'human' ? 'human' : 'lead'
  if (r === 'worker') return 'worker'
  if (r === 'reviewer') return 'reviewer'
  return null
}

// Real-info-first kind resolution: an explicit role wins; otherwise the
// display name is matched (integration specialists, humans, lead/reviewer
// wording); anything else — including empty text — lands on the worker
// avatar as the safe fallback.
export function pixelAvatarKind(name: string, role?: string): PixelAvatarKind {
  const byRole = roleToKind(role)
  if (byRole) return byRole
  const s = String(name ?? '').toLowerCase()
  if (s.includes('人类') || s.includes('管理员')) return 'human'
  if (s.includes('integra') || s.includes('集成')) return 'integrator'
  if (s.includes('lead') || s.includes('负责') || s.includes('协调')) return 'lead'
  if (s.includes('review') || s.includes('评审') || s.includes('qa')) return 'reviewer'
  return 'worker'
}

export default function PixelAvatar({ name, role, testId }: { name: string; role?: string; testId?: string }) {
  const kind = pixelAvatarKind(name, role)
  const rects = RECTS[kind].map(([x, y, w, h, fill], i) => (
    <rect key={i} x={x} y={y} width={w} height={h} fill={fill} />
  ))
  return (
    <span
      className="cv-pixel-avatar"
      data-kind={kind}
      aria-hidden="true"
      data-testid={testId}
    >
      <svg viewBox="0 0 16 16" shapeRendering="crispEdges" focusable="false">
        {rects}
      </svg>
    </span>
  )
}
