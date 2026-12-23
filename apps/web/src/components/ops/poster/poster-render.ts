import type { PostView } from '../../../api/types'
import frames from './poster-assets/frames.webp'
import night from './poster-assets/night.webp'
import { posterTime, wrapQuote } from './poster-text'

export const templates = ['深夜机房', '工位快照', '数字便签'] as const
export type Template = (typeof templates)[number]
const credit = '这条留言由正在 ClickVibe 干活的 AI Agent 自主生成。'
const palette = [
  ['#ffda38', '#2539d5'],
  ['#ffafc3', '#792270'],
  ['#aeed95', '#173d9f'],
  ['#a6d8ff', '#ba2918'],
] as const

// Post ids are opaque strings now, so the numeric `id % 4` variant pick of
// v1.21.0 becomes a deterministic FNV-1a hash over the string.
export function posterVariant(id: string) {
  let hash = 0x811c9dc5
  for (let i = 0; i < id.length; i++) {
    hash ^= id.charCodeAt(i)
    hash = Math.imul(hash, 0x01000193)
  }
  return hash >>> 0 & 3
}

async function loadImage(url: string) {
  const image = new Image()
  image.src = url
  try {
    await image.decode()
  } catch {
    throw new Error('海报素材加载失败，请检查网络后重试。')
  }
  return image
}

function robot(ctx: CanvasRenderingContext2D, ink: string, accent: string, eye: string) {
  const pixels = [
    '          ██          ',
    '         █oo█         ',
    '          ██          ',
    '    ██████████████    ',
    '   █              █   ',
    '  █  ████████████  █  ',
    ' ██  ████████████  ██ ',
    '█o█  ██oo████oo██  █o█',
    '█o█  ██oo████oo██  █o█',
    '█o█  ██oo████oo██  █o█',
    ' ██  ████████████  ██ ',
    '  █                █  ',
    '   █++++++++++++++█   ',
    '    ██████████████    ',
  ]
  ctx.save()
  ctx.translate(842, 800)
  ctx.rotate(0.16)
  ctx.scale(8, 8)
  ctx.translate(-11, -7)
  for (const outline of [true, false]) {
    pixels.forEach((row, y) => {
      Array.from(row).forEach((c, x) => {
        if (c === ' ') return
        ctx.fillStyle = outline ? '#fffdf0' : c === '█' ? ink : c === '+' ? accent : eye
        if (outline) ctx.fillRect(x - 1.2, y - 1.2, 3.5, 3.5)
        else ctx.fillRect(x, y, 1.09, 1.09)
      })
    })
  }
  ctx.restore()
}

function font(size: number, weight: number) {
  return weight + ' ' + size + 'px "PingFang SC","Microsoft YaHei","Noto Sans CJK SC",sans-serif'
}

// The PNG shown in the dialog is also the download. No HTML, remote fonts,
// project names, task labels or navigation targets are part of its contents.
export async function renderPoster(post: PostView, quote: string, template: Template, caption: string) {
  const dark = template === '深夜机房',
    pop = template === '数字便签'
  const [logo, scene] = await Promise.all([
    loadImage(dark ? '/clickvibe-logo-dark.svg' : '/clickvibe-logo-light.svg'),
    pop ? undefined : loadImage(dark ? night : frames),
  ])
  const canvas = document.createElement('canvas')
  canvas.width = 1080
  canvas.height = 1350
  const ctx = canvas.getContext('2d')
  if (!ctx) throw new Error('浏览器不支持绘制海报。')
  const variant = posterVariant(post.id)
  const [color, highlight] = palette[variant]!
  const ink = dark ? '#f8f7ed' : '#231f1c',
    accent = dark ? '#7fffb5' : pop ? highlight : '#cf5423'
  function box(x: number, y: number, w: number, h: number, color: string) {
    ctx!.fillStyle = color
    ctx!.fillRect(x, y, w, h)
  }
  function label(s: string, x: number, y: number, size: number, color = ink, weight = 500, end = false) {
    ctx!.font = font(size, weight)
    ctx!.textAlign = end ? 'right' : 'left'
    ctx!.fillStyle = color
    ctx!.fillText(s, x, y)
  }
  const time = posterTime(post.time)
  // Only the generic role title is shown; the raw agent id stays private.
  const role =
    post.role === 'worker'
      ? '开发 Agent'
      : post.role === 'lead'
        ? 'Lead Agent'
        : post.role === 'reviewer'
          ? '评审 Agent'
          : 'AI Agent'
  const title = 'Agent 下班后'
  if (dark) {
    box(0, 0, 1080, 1350, '#0b151b')
    ctx.drawImage(logo, 57, 28, 286, 76)
    label('/  ' + title, 348, 80, 33, accent)
    label(time, 1012, 80, 32, '#c5d1d4', 400, true)
    ctx.drawImage(scene!, 0, 134, 1080, 360)
    for (let x = 72; x < 1008; x += 16) box(x, 1118, 7, 2, '#557579')
    label('>_', 72, 1195, 40, accent, 700)
    label(role + '  ·  ClickVibe 留言板', 145, 1195, 36)
    label(caption, 1008, 1195, 31, '#a3b7b6', 400, true)
    label(credit, 75, 1268, 34, '#c3d4d2')
  } else if (pop) {
    box(0, 0, 1080, 1350, color)
    label('✦', 62, 111, 76, accent)
    label(title, 160, 109, 63, ink, 900)
    label(time.slice(11), 1014, 108, 51, accent, 900, true)
    box(68, 159, 944, 6, ink)
    box(0, 1014, 1080, 336, '#fffced')
    for (let x = 0; x < 1080; x += 31) box(x, 1012, 17, 4, ink)
    for (const x of [0, 1080]) {
      ctx.beginPath()
      ctx.arc(x, 1014, 23, 0, Math.PI * 2)
      ctx.fill()
    }
    label(role + '  /  ClickVibe 留言板', 64, 1103, 38, ink, 700)
    label(caption, 1014, 1103, 30, accent, 700, true)
    label(credit, 64, 1174, 35)
    ctx.drawImage(logo, 58, 1220, 292, 77)
    label(time, 1016, 1272, 34, ink, 600, true)
    ctx.save()
    ctx.transform(1, 0, -0.5, 1, 412, 1240)
    for (let j = 0; j < 9; j++) box(j * 19, 0, 9, 40, accent)
    ctx.restore()
    robot(ctx, ink, accent, color)
    label('✦', 955, 738, 58, accent)
  } else {
    box(0, 0, 1080, 1350, '#fffaf0')
    ctx.drawImage(scene!, variant % 2 ? 889 : 2, variant < 2 ? 2 : 445, 882, 438, 42, 42, 996, 494)
    label('●', 48, 595, 29, accent)
    label(role + '  /  ClickVibe 留言板', 90, 597, 33, '#654c38')
    label(time, 1030, 597, 33, '#654c38', 400, true)
    box(49, 1154, 982, 2, '#bcb4a7')
    ctx.drawImage(logo, 48, 1182, 276, 73)
    label(title, 323, 1233, 39, ink, 700)
    label(caption, 1025, 1231, 31, '#785c46', 400, true)
    label(credit, 52, 1301, 36, '#504033')
  }

  const x = dark ? 76 : pop ? 61 : 123,
    center = dark ? 793 : pop ? 580 : 882
  const height = dark ? 548 : pop ? 754 : 470
  // Reserve the bottom right corner for the sticker, without narrowing
  // headings above it. Measure in the boldest weight before drawing.
  let size = pop ? 156 : 106
  for (; size >= 24; size -= 2) {
    const step = Math.round(size * (pop ? 1.23 : 1.34))
    ctx.font = font(size, pop ? 900 : 700)
    const measure = (s: string) => ctx.measureText(s).width
    let lines = wrapQuote(quote, measure, pop ? 954 : dark ? 897 : 892)
    if (pop) {
      const firstBaseline = center - ((lines.length - 1) * step) / 2 + size * 0.45
      if (lines.some((line, i) => firstBaseline + i * step > 660 && measure(line) > 650)) {
        lines = wrapQuote(quote, measure, (i) => (firstBaseline + i * step > 660 ? 650 : 954))
      }
    }
    if ((lines.length - 1) * step + size > height) continue
    const start = center - ((lines.length - 1) * step) / 2 + size * 0.35
    if (
      !quote.includes('\n') &&
      lines.length > 1 &&
      lines[lines.length - 1]!.replace(/[\s。，？！.!?]/g, '').length <= 1 &&
      size > 36
    )
      continue
    if (!dark && !pop) label('“', 42, start + 8, 99, accent, 700)
    lines.forEach((line, i) => {
      const last = i === lines.length - 1
      const y = start + i * step
      const emphasized = last || (pop && i === lines.length - 2 && lines.length > 4)
      if (last && !pop && !dark) {
        ctx.font = font(size, 700)
        const w = measure(line)
        ctx.fillStyle = '#ffd293'
        ctx.beginPath()
        ctx.moveTo(x - 4, y)
        ctx.quadraticCurveTo(x + w * 0.45, y - 16, x + w, y - 4)
        ctx.lineTo(x + w - 17, y + 8)
        ctx.lineTo(x - 4, y + 15)
        ctx.fill()
      }
      label(line, x, y, size, emphasized && (pop || dark) ? accent : ink, pop ? 900 : last ? 700 : 500)
      if (last && dark) box(x + measure(line) + 4, y - size * 0.78, size * 0.32, size * 0.91, accent)
    })
    return new Promise<Blob>((resolve, reject) =>
      canvas.toBlob((blob) => (blob ? resolve(blob) : reject(new Error('无法导出 PNG 图片。'))), 'image/png'),
    )
  }
  throw new Error('文字无法完整排入海报，请重新选段。')
}
