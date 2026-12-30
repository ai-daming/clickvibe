interface LogoProps {
  className?: string
}

// The official ClickVibe brand mark, matching the README brand assets
// (docs/assets/clickvibe-logo-*.svg): the gradient badge, the vibe dot and
// the click spark. Rendered inline so it needs no network request; the
// gradient badge carries its own colors and stays readable under both the
// classic and the pixel RPG theme.
export default function Logo({ className }: LogoProps) {
  return (
    <svg
      className={className}
      viewBox="0 0 512 512"
      role="img"
      aria-label="ClickVibe 标志"
      xmlns="http://www.w3.org/2000/svg"
    >
      <defs>
        <linearGradient id="cv-mark-bg" x1="0%" y1="0%" x2="100%" y2="100%">
          <stop offset="0%" stopColor="#5346F5" />
          <stop offset="48%" stopColor="#1459EC" />
          <stop offset="100%" stopColor="#00A88F" />
        </linearGradient>
      </defs>
      <rect width="512" height="512" rx="112" ry="112" fill="url(#cv-mark-bg)" />
      <circle cx="158" cy="256" r="40" fill="#34E096" />
      <path
        d="M 218 106 Q 232 92 246 106 L 378 238 Q 396 256 378 274 L 246 406 Q 232 420 218 406 L 180 368 Q 166 354 180 340 L 224 296 Q 252 256 224 216 L 180 172 Q 166 158 180 144 Z"
        fill="#FFFFFF"
      />
    </svg>
  )
}
