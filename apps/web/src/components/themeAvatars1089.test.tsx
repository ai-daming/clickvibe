import { afterEach, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

import App from '../App'
import PixelAvatar, { pixelAvatarKind } from './PixelAvatar'
import WishingTurtle from './WishingTurtle'
import { jsonResponse, projectsResponse } from '../test/helpers'

// Issue #1089: pixel avatars and the wishing turtle mascot. The avatar
// markup is always present so the classic theme's DOM is identical apart
// from the (CSS-hidden) decorative element; the RPG theme reveals it via
// theme-rpg.css. The turtle is a real button (keyboard reachable) whose
// animations only run in the RPG theme and never under reduced motion.

afterEach(() => {
  vi.restoreAllMocks()
  localStorage.clear()
  document.documentElement.removeAttribute('data-theme')
})

describe('pixelAvatarKind', () => {
  it('prefers the real role fact', () => {
    expect(pixelAvatarKind('任意名字', 'lead')).toBe('lead')
    expect(pixelAvatarKind('任意名字', 'worker')).toBe('worker')
    expect(pixelAvatarKind('任意名字', 'reviewer')).toBe('reviewer')
    expect(pixelAvatarKind('任意名字', 'human')).toBe('human')
  })

  it('falls back to name heuristics and the worker default', () => {
    expect(pixelAvatarKind('integrator-x')).toBe('integrator')
    expect(pixelAvatarKind('集成验收官')).toBe('integrator')
    expect(pixelAvatarKind('团队负责人')).toBe('lead')
    expect(pixelAvatarKind('ui-qa-reviewer')).toBe('reviewer')
    expect(pixelAvatarKind('人类话题')).toBe('human')
    expect(pixelAvatarKind('worker-api')).toBe('worker')
    expect(pixelAvatarKind('')).toBe('worker')
  })
})

describe('PixelAvatar component', () => {
  it('renders a decorative 16×16 pixel SVG with the resolved kind', () => {
    const { container } = render(<PixelAvatar name="评审员" role="reviewer" testId="avatar-a" />)
    const el = screen.getByTestId('avatar-a')
    expect(el).toHaveAttribute('data-kind', 'reviewer')
    expect(el).toHaveAttribute('aria-hidden', 'true')
    expect(container.querySelector('svg')).toHaveAttribute('viewBox', '0 0 16 16')
  })
})

describe('WishingTurtle', () => {
  it('tosses a coin via mouse and keyboard and reports the wish', async () => {
    const user = userEvent.setup()
    render(<WishingTurtle />)
    const turtle = screen.getByTestId('wishing-turtle')
    expect(turtle).toHaveAttribute('aria-label', '许愿龟')
    expect(screen.getByTestId('turtle-wish')).toHaveTextContent('许愿龟在此守护需求讨论')
    // Keyboard path: the trigger is a real button, so Tab reaches it and
    // Enter tosses the coin.
    await user.tab()
    expect(screen.getByTestId('toss-coin')).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(screen.getByTestId('turtle-wish')).toHaveTextContent('愿望已投进许愿池')
    // The animated coin mounts only when motion is allowed (jsdom has no
    // matchMedia, so prefersReducedMotion() resolves to "allowed").
    expect(document.querySelector('.cv-turtle-coin')).not.toBeNull()
  })

  it('skips the coin animation when the user prefers reduced motion', async () => {
    const user = userEvent.setup()
    vi.spyOn(window, 'matchMedia').mockReturnValue({
      matches: true,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      onchange: null,
      dispatchEvent: () => false,
      media: '',
    } as unknown as MediaQueryList)
    render(<WishingTurtle />)
    await user.click(screen.getByTestId('toss-coin'))
    expect(screen.getByTestId('turtle-wish')).toHaveTextContent('愿望已投进许愿池')
    expect(document.querySelector('.cv-turtle-coin')).toBeNull()
  })
})

describe('avatar anchors render in real entry components', () => {
  it('the board post card carries a pixel avatar for its poster', async () => {
    const { default: BoardPostCard } = await import('./ops/BoardPostCard')
    const post = {
      id: 'p1',
      agent: 'worker-api',
      role: 'worker',
      text: '定向测试跑完了',
      time: '2026-01-01T00:00:00Z',
      quote_count: 0,
    }
    render(
      <BoardPostCard
        post={post as never}
        related={new Map()}
        reads={[]}
        readsStatus="ready"
        access={{ projects: [], pending: '', verify: () => {} }}
      />,
    )
    const avatar = document.querySelector('.cv-pixel-avatar')
    expect(avatar).not.toBeNull()
    expect(avatar).toHaveAttribute('data-kind', 'worker')
  })

  it('the runner runtime member card carries a pixel avatar', async () => {
    const { default: RuntimeSnapshot } = await import('./ops/RuntimeSnapshot')
    const snapshot = {
      used_seconds: 10,
      limit_seconds: 100,
      watchdog_seconds: 60,
      rotate_bytes: 1000,
      paused: false,
      members: [
        {
          id: 'worker-api',
          role: 'worker',
          state: 'running',
          activity: 'go test',
          elapsed_seconds: 5,
          idle_seconds: 0,
          tool_active: true,
          context_bytes: 100,
          rotations: 0,
        },
      ],
    }
    render(<RuntimeSnapshot snapshot={snapshot} />)
    expect(document.querySelector('.cv-pixel-avatar')).toHaveAttribute('data-kind', 'worker')
  })
})
