import { useEffect, useRef, useState } from 'react'

// Issue #1089: the 🐢 许愿龟 mascot for the Intake requirement discussion
// area. It is a small interactive widget: a pixel turtle drawn as inline SVG
// with a blink and bubble idle animation, and a 投币 (toss coin) button that
// plays a short coin-drop animation and confirms the wish in a polite
// status line.
//
// Accessibility and theme contract:
// - The trigger is a real <button>, so keyboard focus and Enter/Space work.
// - Animations run only under the pixel RPG theme ([data-theme='rpg']); the
//   classic theme shows a static turtle. prefers-reduced-motion disables the
//   idle and coin animations at the CSS level in both cases (and the coin
//   element is not mounted at all when reduced motion is requested).
// - The component is purely decorative state: it never touches conversations,
//   drafts or any business operation.

function prefersReducedMotion(): boolean {
  try {
    return window.matchMedia('(prefers-reduced-motion: reduce)').matches
  } catch {
    return false
  }
}

export default function WishingTurtle() {
  const [wishing, setWishing] = useState(false)
  const [coin, setCoin] = useState(false)
  const timer = useRef<number | undefined>(undefined)
  useEffect(() => () => window.clearTimeout(timer.current), [])

  const toss = () => {
    setWishing(true)
    if (!prefersReducedMotion()) {
      setCoin(true)
      window.clearTimeout(timer.current)
      timer.current = window.setTimeout(() => setCoin(false), 900)
    }
  }

  return (
    <div className="cv-wishing-turtle" data-testid="wishing-turtle" aria-label="许愿龟">
      <svg
        className="cv-turtle-art"
        viewBox="0 0 32 20"
        shapeRendering="crispEdges"
        aria-hidden="true"
        focusable="false"
      >
        {/* pond water */}
        <rect x={0} y={0} width={32} height={20} fill="rgba(113,170,220,0.35)" />
        <rect x={2} y={2} width={5} height={1} fill="#a5d8ff" className="cv-turtle-shimmer" />
        <rect x={24} y={16} width={6} height={1} fill="#a5d8ff" className="cv-turtle-shimmer cv-turtle-shimmer-late" />
        {/* coins resting on the pond floor */}
        <rect x={4} y={17} width={2} height={2} fill="#fcc419" />
        <rect x={27} y={4} width={2} height={2} fill="#fcc419" />
        {/* legs */}
        <rect x={7} y={14} width={3} height={3} fill="#51cf66" />
        <rect x={16} y={14} width={3} height={3} fill="#51cf66" />
        <rect x={8} y={4} width={3} height={3} fill="#51cf66" />
        <rect x={16} y={4} width={3} height={3} fill="#51cf66" />
        {/* shell */}
        <rect x={9} y={5} width={8} height={8} fill="#2b8a3e" />
        <rect x={11} y={7} width={2} height={2} fill="#40c057" />
        <rect x={14} y={7} width={2} height={2} fill="#40c057" />
        <rect x={12} y={10} width={4} height={2} fill="#40c057" />
        {/* head */}
        <rect x={18} y={7} width={5} height={5} fill="#69db7c" />
        <rect x={19} y={4} width={3} height={2} fill="#ffd97d" />
        {/* eye: blinks only in the RPG theme (CSS driven) */}
        <rect x={20} y={8} width={1} height={2} fill="#121629" className="cv-turtle-eye" />
        {/* bubble: rises only in the RPG theme */}
        <rect x={25} y={10} width={2} height={2} fill="none" stroke="#ffffff" className="cv-turtle-bubble" />
        {/* tossed coin, mounted only while animating (skipped under reduced motion) */}
        {coin && <rect x={21} y={2} width={3} height={3} fill="#ffd97d" className="cv-turtle-coin" />}
      </svg>
      <div className="cv-turtle-actions">
        <button
          type="button"
          data-testid="toss-coin"
          onClick={toss}
          aria-label="给许愿龟投币"
        >
          🪙 投币
        </button>
        {/* aria-live instead of role="status": the decorative wish line must
            not add a second status landmark that collides with the
            conversation's own status line in the accessibility tree. */}
        <p aria-live="polite" data-testid="turtle-wish">
          {wishing ? '咕噜…愿望已投进许愿池！' : '许愿龟在此守护需求讨论'}
        </p>
      </div>
    </div>
  )
}
