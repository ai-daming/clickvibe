---
name: clickvibe-dev-avatar
description: Generate a ClickVibe dev-group avatar by deterministically overlaying the ClickVibe circular badge onto any project icon (PNG/JPG/WEBP) with circular-crop safe margins. Use whenever the user shares a project icon and asks to overlay/stack the ClickVibe icon or make a ClickVibe dev-group avatar (开发群头像 / 叠上 ClickVibe 角标).
---

# ClickVibe Dev-Group Avatar Compositor

Use this skill to produce a consistent, pixel-faithful 1024×1024 Feishu/GitHub dev-group avatar by compositing any project icon with the ClickVibe circular badge in the lower-right safe zone.

## Default Recipe (Pixel-Faithful, Zero Distortion)
- **Canvas**: `1024×1024` RGB PNG, background auto-matched to the input icon's opaque corner (or `#FFFFFF` for transparent PNGs; override with `--bg #RRGGBB`).
- **Project Icon**: Scaled to `72%` (`--icon-scale 0.72`), optically placed at `(11%, 10%)` so the full project logo stays clearly readable inside circular crops without being covered.
- **ClickVibe Badge**: Circular crop of `assets/clickvibe-icon.jpg` at `41%` diameter (`--badge-scale 0.41`), wrapped in a `3.8%` crisp white separation ring + soft elevation shadow, positioned automatically inside the lower-right circular avatar safe zone (verified legible at 32–36px Feishu sidebar sizes).

## Command

Run the bundled script relative to this skill directory:

```bash
python3 scripts/compose_dev_avatar.py \
  <project_icon_path> \
  <output_png_path> \
  --badge assets/clickvibe-icon.jpg
```

Optional overrides:
- `--bg auto` (default) or `--bg #FFFFFF` / `--bg #0A0E1A`
- `--badge-scale 0.41` (adjust smaller/larger if the user asks, e.g. `0.33`–`0.44`)
- `--icon-scale 0.72`

After generating, inspect the output image with `read_file` to confirm clean balance and no clipping before presenting it to the user.
