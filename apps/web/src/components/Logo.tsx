interface LogoProps {
  className?: string
}

// The official ClickVibe brand mark, matching the README brand assets
// (docs/assets/clickvibe-logo-*.svg): the gradient badge, the vibe dot and
// the click spark. The single graphic source is apps/web/public/logo.svg,
// which also serves as the favicon; this component renders it as an image
// so the mark stays identical everywhere without duplicating SVG markup.
export default function Logo({ className }: LogoProps) {
  return (
    <img
      className={className}
      src="/logo.svg"
      alt="ClickVibe 标志"
      width={32}
      height={32}
    />
  )
}
