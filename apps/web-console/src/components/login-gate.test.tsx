import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, describe, expect, it } from 'vitest'
import { useSessionStore } from '@/session/store'
import { ThemeProvider } from '@/theme/theme-control'
import { LoginGate } from './login-gate'

const initial = useSessionStore.getInitialState()
const original = { ...initial }
afterEach(() => {
  Object.assign(initial, original)
})

function render() {
  return renderToStaticMarkup(
    <ThemeProvider>
      <LoginGate />
    </ThemeProvider>,
  )
}

describe('authentication gate', () => {
  it.each([
    ['setup', 'setup', 'new-password', 'setup-submit'],
    ['anonymous', 'login', 'current-password', 'sign-in'],
  ] as const)('renders labeled password manager fields in %s', (phase, prefix, autocomplete, submit) => {
    Object.assign(initial, { phase })
    const html = render()
    expect(html).toContain(`for="${prefix}-username"`)
    expect(html).toContain(`for="${prefix}-password"`)
    expect(html).toMatch(/<input[^>]*autocomplete="username"[^>]*name="username"/i)
    expect(html).toMatch(new RegExp(`<input[^>]*autocomplete="${autocomplete}"[^>]*name="password"`, 'i'))
    expect(html).toContain(`data-testid="${submit}"`)
    expect(html.includes('data-testid="auth-confirm-password"')).toBe(phase === 'setup')
    expect(html).toContain('theme-select-login')
  })

  it('offers a status retry and displays the safe boot failure', () => {
    Object.assign(initial, { phase: 'boot', bootError: 'Checking session failed. Gateway unavailable.' })
    const html = render()
    expect(html).toContain('data-testid="boot-error"')
    expect(html).toContain('Gateway unavailable.')
    expect(html).toContain('data-testid="boot-retry"')
  })

  it('presents explicit setup conflict recovery actions', () => {
    Object.assign(initial, {
      phase: 'setup',
      notice: { kind: 'conflict', message: 'An admin account already exists.' },
    })
    const html = render()
    expect(html).toContain('An admin account already exists.')
    expect(html).toContain('data-testid="setup-switch-login"')
    expect(html).toContain('data-testid="setup-check-status"')
  })

  it('shows the expiry notice and disables sign-in while rate limited', () => {
    Object.assign(initial, {
      phase: 'anonymous',
      notice: { kind: 'expired', message: 'Your session has expired. Sign in again to continue.' },
      retryAt: Date.now() + 10_000,
    })
    const html = render()
    expect(html).toContain('data-testid="expired-notice"')
    expect(html).toContain('data-testid="login-retry-wait"')
    expect(html).toMatch(/<button(?=[^>]*data-testid="sign-in")(?=[^>]*disabled="")[^>]*>/)
  })
})
