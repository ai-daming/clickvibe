import type { ReactNode } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, expect, it, vi } from 'vitest'
import { useSessionStore } from '@/session/store'
import { ChangePasswordDialog } from './change-password'

vi.mock('@base-ui/react/dialog', () => {
  const container = ({ children }: { children: ReactNode }) => <>{children}</>
  return {
    Dialog: {
      Root: container,
      Portal: container,
      Popup: container,
      Title: container,
      Description: container,
      Backdrop: () => null,
    },
  }
})

const initial = useSessionStore.getInitialState()
const original = { ...initial }
afterEach(() => {
  Object.assign(initial, original)
})

it('labels the account and all password inputs with password-manager autocomplete', () => {
  Object.assign(initial, { phase: 'ready', user: { id: 1, username: 'admin', role: 'admin' } })
  const html = renderToStaticMarkup(<ChangePasswordDialog open onOpenChange={() => {}} />)
  for (const [id, name, autocomplete] of [
    ['account-username', 'username', 'username'],
    ['current-password', 'current-password', 'current-password'],
    ['new-password', 'new-password', 'new-password'],
    ['confirm-new-password', 'confirm-password', 'new-password'],
  ]) {
    expect(html).toContain(`for="${id}"`)
    expect(html).toMatch(
      new RegExp(`<input(?=[^>]*id="${id}")(?=[^>]*name="${name}")(?=[^>]*autocomplete="${autocomplete}")[^>]*>`, 'i'),
    )
  }
  expect(html).toContain('value="admin"')
  expect(html).toContain('data-testid="change-password-submit"')
})
