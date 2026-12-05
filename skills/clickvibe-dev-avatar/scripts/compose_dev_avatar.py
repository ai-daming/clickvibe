#!/usr/bin/env python3
"""Compose a 1024x1024 ClickVibe dev-group avatar by overlaying the ClickVibe
circular badge onto any project icon inside the circular avatar safe zone.

Usage:
  python3 scripts/compose-dev-avatar.py <project_icon_path> <output_png_path>
  python3 scripts/compose-dev-avatar.py <project_icon_path> <output_png_path> --bg auto
"""

import argparse
from pathlib import Path
from PIL import Image, ImageDraw, ImageFilter

DEFAULT_BADGE = Path(__file__).resolve().parent.parent / "assets" / "brand" / "clickvibe-icon.jpg"
SIZE = 1024
SS = 4  # 4x supersampling for crisp anti-aliased circles


def parse_bg(bg_arg: str, src: Image.Image) -> tuple[int, int, int, int]:
    if bg_arg == "auto":
        # Sample top-left corner pixel if opaque; otherwise default to pure white.
        rgba = src.convert("RGBA")
        r, g, b, a = rgba.getpixel((0, 0))
        if a >= 250:
            return (r, g, b, 255)
        return (255, 255, 255, 255)
    h = bg_arg.lstrip("#")
    if len(h) != 6:
        raise ValueError(f"Unsupported --bg color {bg_arg!r}; use #RRGGBB or 'auto'")
    return (int(h[0:2], 16), int(h[2:4], 16), int(h[4:6], 16), 255)


def compose(project_icon: Path, badge_icon: Path, output: Path, bg: str = "auto",
            icon_scale: float = 0.74, badge_scale: float = 0.33) -> Path:
    src = Image.open(project_icon).convert("RGBA")
    bg_rgba = parse_bg(bg, src)
    canvas = Image.new("RGBA", (SIZE, SIZE), bg_rgba)

    # Fit project icon preserving aspect ratio inside icon_scale * SIZE box, shifted slightly upper-left.
    box = int(SIZE * icon_scale)
    src_copy = src.copy()
    src_copy.thumbnail((box, box), Image.Resampling.LANCZOS)
    x = int(SIZE * 0.11) + (box - src_copy.width) // 2
    y = int(SIZE * 0.11) + (box - src_copy.height) // 2
    canvas.alpha_composite(src_copy, (x, y))

    # ClickVibe circular badge at lower-right, strictly within circular avatar safe zone.
    badge_diam = int(SIZE * badge_scale)
    ring_width = int(SIZE * 0.032)
    outer_diam = badge_diam + 2 * ring_width
    outer_r = outer_diam // 2
    # Position scales automatically so the badge hugs the lower-right circular safe zone cleanly.
    offset = int(SIZE * 0.5 - outer_r - SIZE * 0.018)
    cx = SIZE // 2 + int(offset * 0.707)
    cy = SIZE // 2 + int(offset * 0.707)

    # Soft elevation shadow under the ring.
    shadow = Image.new("RGBA", (SIZE, SIZE), (0, 0, 0, 0))
    sd = ImageDraw.Draw(shadow)
    sd.ellipse([cx - outer_r, cy - outer_r + 8, cx + outer_r, cy + outer_r + 8], fill=(15, 23, 42, 42))
    shadow = shadow.filter(ImageFilter.GaussianBlur(radius=18))
    canvas = Image.alpha_composite(canvas, shadow)

    # Crisp white outer separation ring (4x supersampled).
    ring_big = Image.new("RGBA", (outer_diam * SS, outer_diam * SS), (0, 0, 0, 0))
    ImageDraw.Draw(ring_big).ellipse([0, 0, outer_diam * SS - 1, outer_diam * SS - 1], fill=(255, 255, 255, 255))
    ring = ring_big.resize((outer_diam, outer_diam), Image.Resampling.LANCZOS)
    canvas.alpha_composite(ring, (cx - outer_r, cy - outer_r))

    # Circular masked ClickVibe badge (4% inward crop so the chevron+dot feels bold).
    cv = Image.open(badge_icon).convert("RGBA")
    margin = int(cv.width * 0.04)
    cv = cv.crop((margin, margin, cv.width - margin, cv.height - margin))
    cv = cv.resize((badge_diam, badge_diam), Image.Resampling.LANCZOS)

    mask_big = Image.new("L", (badge_diam * SS, badge_diam * SS), 0)
    ImageDraw.Draw(mask_big).ellipse([0, 0, badge_diam * SS - 1, badge_diam * SS - 1], fill=255)
    mask = mask_big.resize((badge_diam, badge_diam), Image.Resampling.LANCZOS)

    cv_circle = Image.new("RGBA", (badge_diam, badge_diam), (0, 0, 0, 0))
    cv_circle.paste(cv, (0, 0), mask)
    badge_r = badge_diam // 2
    canvas.alpha_composite(cv_circle, (cx - badge_r, cy - badge_r))

    output.parent.mkdir(parents=True, exist_ok=True)
    canvas.convert("RGB").save(output, "PNG", optimize=True)
    return output


def main() -> None:
    parser = argparse.ArgumentParser(description="Overlay the ClickVibe circular badge onto a project icon.")
    parser.add_argument("project_icon", type=Path, help="Path to the project icon image (PNG/JPG/WEBP)")
    parser.add_argument("output", type=Path, help="Output PNG path")
    parser.add_argument("--badge", type=Path, default=DEFAULT_BADGE, help="ClickVibe badge icon path")
    parser.add_argument("--bg", default="auto", help="Canvas background: 'auto' or #RRGGBB (default: auto)")
    parser.add_argument("--icon-scale", type=float, default=0.74, help="Project icon scale (default: 0.74)")
    parser.add_argument("--badge-scale", type=float, default=0.33, help="ClickVibe badge diameter ratio (default: 0.33)")
    args = parser.parse_args()
    out = compose(args.project_icon, args.badge, args.output, args.bg, args.icon_scale, args.badge_scale)
    print(out)


if __name__ == "__main__":
    main()
