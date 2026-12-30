import { readFileSync } from 'node:fs'
import { describe, expect, it } from 'vitest'

// Regression evidence for the Issue #1089 review blocker: the RPG accent
// color must keep >= 4.5:1 (WCAG AA, normal text — the standard the change
// itself adopted for .cv-primary) both as text on the real light parchment
// backgrounds of theme-rpg.css and under white labels on bg-accent buttons,
// including the hover:opacity-90 composite (CSS opacity composites the whole
// button — background AND white label — over the page background, so both
// layers are composited here). Reads the real stylesheet values, asserts
// only contrast outcomes; the accent may be any color that passes.
// No generic color-test framework.

const css = readFileSync('src/theme-rpg.css', 'utf8')

function cssVar(name: string): string {
  const m = css.match(new RegExp(`${name}:\\s*(#[0-9a-fA-F]{6})`))
  if (!m) throw new Error(`${name} not found in theme-rpg.css`)
  return m[1]
}

function luminance(hex: string): number {
  const c = [0, 2, 4].map((i) => parseInt(hex.slice(1 + i, 3 + i), 16) / 255)
    .map((v) => (v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)))
  return 0.2126 * c[0]! + 0.7152 * c[1]! + 0.0722 * c[2]!
}

function contrast(a: string, b: string): number {
  const [l1, l2] = [luminance(a), luminance(b)].sort((x, y) => y - x)
  return (l1! + 0.05) / (l2! + 0.05)
}

function composite(fg: string, bg: string, alpha: number): string {
  return '#' + [0, 2, 4].map((i) =>
    Math.round(
      parseInt(fg.slice(1 + i, 3 + i), 16) * alpha + parseInt(bg.slice(1 + i, 3 + i), 16) * (1 - alpha),
    ).toString(16).padStart(2, '0'),
  ).join('')
}

const accent = cssVar('--cv-accent')
// Real light backgrounds accent-colored text or bg-accent buttons can sit on
// in theme-rpg.css. Dark parchment tints are the worst case for dark text,
// so the darker representatives are included explicitly.
const lightBackgrounds: Record<string, string> = {
  '--cv-surface-raised': cssVar('--cv-surface-raised'),
  '--cv-surface': cssVar('--cv-surface'),
  '--cv-accent-soft': cssVar('--cv-accent-soft'),
  'parchment body #ecd9b4': '#ecd9b4',
  'parchment body dot #dcc394': '#dcc394',
  'panel #efe0c0': '#efe0c0',
  'panel #e9d7b3': '#e9d7b3',
  'panel #ebd9b7': '#ebd9b7',
  'panel #f2e4c7': '#f2e4c7',
  'panel #fbf4e4': '#fbf4e4',
  'gold press #e8c374': '#e8c374',
  'warm gold #ffd97d': '#ffd97d',
}

describe('RPG accent contrast (#1089 blocker regression)', () => {
  it('keeps accent text >= 4.5:1 on every real light parchment background', () => {
    for (const [name, bg] of Object.entries(lightBackgrounds)) {
      expect(contrast(accent, bg), `${accent} on ${name}`).toBeGreaterThanOrEqual(4.5)
    }
  })

  it('keeps white labels on bg-accent >= 4.5:1, incl. hover:opacity-90 composites', () => {
    expect(contrast(accent, '#ffffff')).toBeGreaterThanOrEqual(4.5)
    for (const [name, bg] of Object.entries(lightBackgrounds)) {
      // opacity:0.9 composites the button's accent background over the page,
      // then the white label over that composited button background.
      const btn = composite(accent, bg, 0.9)
      const label = composite('#ffffff', btn, 0.9)
      expect(
        contrast(label, btn),
        `white on ${btn} (accent 90% over ${name})`,
      ).toBeGreaterThanOrEqual(4.5)
    }
  })
})
