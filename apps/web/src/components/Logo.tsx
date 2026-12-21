interface LogoProps {
  className?: string
}

// The official ClickVibe logo mark: a click spark inside a rounded vibe
// ring. Rendered inline so it inherits currentColor and needs no network.
export default function Logo({ className }: LogoProps) {
  return (
    <svg
      className={className}
      viewBox="0 0 32 32"
      role="img"
      aria-label="ClickVibe 标志"
      xmlns="http://www.w3.org/2000/svg"
    >
      <circle cx="16" cy="16" r="14" fill="var(--cv-accent)" />
      <path
        d="M10 21 L15 9 L17.5 15 L22 12 L19.5 21 Z"
        fill="#ffffff"
        stroke="var(--cv-accent-soft)"
        strokeWidth="0.5"
        strokeLinejoin="round"
      />
      <circle cx="21.5" cy="21.5" r="1.8" fill="var(--cv-accent-soft)" />
    </svg>
  )
}
