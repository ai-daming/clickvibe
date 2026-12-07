export function fillAuthInput(frame, id, value) {
  const window = frame.contentWindow
  const input = frame.contentDocument.querySelector(`[data-testid="${id}"]`)
  if (!input) throw new Error('Missing auth input ' + id)
  const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value').set
  setter.call(input, value)
  input.dispatchEvent(new window.Event('input', { bubbles: true }))
}

export async function restoreAuthStatus(window, response) {
  const status = response.headers.get('X-QA-Auth-Status')
  if (status === null) return response
  return new window.Response(await response.text(), { status: Number(status), headers: response.headers })
}

export const FIXTURE_USERNAME = 'qa-admin'
export const FIXTURE_PASSWORD = 'qa-fixture-initial-password'
// Used only in injected error messages to exercise redaction.
export const REDACTION_PROBE = 'qa-redaction-probe-value'

export function hasSession({ authorizationPresent, sessionPresent, sessionValid } = {}) {
  return authorizationPresent === false && sessionPresent === true && sessionValid === true
}

export async function authStatus() {
  const response = await fetch('/api/v1/auth/status', { cache: 'no-store' })
  if (!response.ok) throw new Error('Fixture auth status failed')
  return response.json()
}
