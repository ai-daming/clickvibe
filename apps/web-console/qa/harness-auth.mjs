import {
  fillAuthInput,
  FIXTURE_PASSWORD as PASSWORD,
  restoreAuthStatus,
  FIXTURE_USERNAME as USERNAME,
} from './auth-helpers.mjs'
import { OPEN_ATTENTION_PROMPT, TASK_ID } from './task-detail-fixture.mjs'

const WRONG_PASSWORD = 'qa-fixture-wrong-password'
const NEXT_PASSWORD = 'qa-fixture-updated-password'
const LOST_ACK_PASSWORD = 'qa-fixture-reconciled-password'
const STREAM = '/api/v1/events/stream'
const frame = document.createElement('iframe')
frame.title = 'Console under test'

const doc = () => frame.contentDocument
const q = (id) => doc().querySelector(`[data-testid="${id}"]`)
const text = (id) => q(id)?.textContent ?? ''
const fill = (id, value) => fillAuthInput(frame, id, value)
const live = () => q('stream-status')?.dataset.state === 'live'

function check(ok, message) {
  if (!ok) throw new Error(message)
}

async function waitFor(label, predicate) {
  const end = performance.now() + 4400
  while (performance.now() < end) {
    if (await predicate()) return
    await new Promise((resolve) => setTimeout(resolve, 40))
  }
  throw new Error('Timed out waiting for ' + label)
}

function click(id) {
  const element = q(id)
  check(element && !element.disabled, 'Missing or disabled control ' + id)
  element.click()
}

async function api(path, method = 'GET') {
  const response = await fetch(path, { method, cache: 'no-store' })
  check(response.ok, 'Fixture request failed for ' + path)
  return response.json()
}

const status = () => api('/api/v1/auth/status')
const authEntries = async (action) =>
  (await api('/qa/auth-requests')).requests.filter(({ path }) => path === '/api/v1/auth/' + action)
const protectedEntries = async () => (await api('/qa/requests')).requests

function installBoundary() {
  const window = frame.contentWindow
  const native = window.fetch.bind(window)
  window.fetch = async (input, init) => {
    const url = new URL(input instanceof window.Request ? input.url : input, window.location.origin)
    if (url.origin !== window.location.origin) return native(input, init)
    if (url.pathname !== STREAM) return restoreAuthStatus(window, await native(input, init))

    // Keep the wire stream owned by the harness until the fixture closes it.
    // The app still parses live wire bytes. Its reader cancellation on sign-out
    // is local, so the intentional teardown adds no Chromium network error.
    const request = new window.Request(url, init)
    request.signal.throwIfAborted()
    const response = await fetch(request.url, {
      method: request.method,
      headers: request.headers,
      credentials: request.credentials,
      cache: request.cache,
    })
    const restored = await restoreAuthStatus(window, response)
    if (!restored.ok || !restored.body) return restored
    const reader = restored.body.getReader()
    let active = true
    const body = new window.ReadableStream({
      start(controller) {
        void (async () => {
          try {
            for (;;) {
              const { done, value } = await reader.read()
              if (done) break
              if (active) controller.enqueue(value)
            }
            if (active) controller.close()
          } catch (error) {
            if (active) controller.error(error)
          }
        })()
      },
      cancel() {
        active = false
      },
    })
    return new window.Response(body, { status: restored.status, headers: restored.headers })
  }
}

function signIn(password) {
  fill('auth-username', USERNAME)
  fill('auth-password', password)
  click('sign-in')
}

async function account(action) {
  const suffix = frame.contentWindow.innerWidth < 640 ? '-mobile' : ''
  click('account-menu' + suffix)
  await waitFor('account action ' + action, () => q(action + suffix))
  click(action + suffix)
}

function assertCookieHidden() {
  check(
    !doc()
      .cookie.split(';')
      .some((cookie) => cookie.trim().startsWith('clickvibe_session=')),
    'Session cookie is visible to script',
  )
}

async function verifyPasswordInIsolatedContext() {
  const isolated = document.createElement('iframe')
  isolated.title = 'Isolated sign-in verification'
  isolated.credentialless = true
  isolated.style.display = 'none'
  let loaded = false
  isolated.addEventListener(
    'load',
    () => {
      loaded = true
    },
    { once: true },
  )
  isolated.src = '/qa/healthz'
  document.body.append(isolated)
  try {
    await waitFor('isolated sign-in context', () => loaded)
    const window = isolated.contentWindow
    const readStatus = async () => (await window.fetch('/api/v1/auth/status', { cache: 'no-store' })).json()
    check(!(await readStatus()).authenticated, 'Verification context shared the console cookie')
    const response = await window.fetch('/api/v1/auth/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username: USERNAME, password: LOST_ACK_PASSWORD }),
    })
    check(response.status === 200, 'Password from the unacknowledged write could not sign in')
    check((await response.json()).username === USERNAME, 'Verification signed into a different account')
    check((await readStatus()).authenticated, 'Verification context did not receive its own session cookie')
    const verification = (await authEntries('login')).at(-1)
    check(
      verification?.passwordMatches && !verification.sessionPresent && !verification.authorizationPresent,
      'Verification sign-in did not use an isolated cookie jar',
    )
  } finally {
    isolated.remove()
  }
}

async function stage(id, fn) {
  const result = document.createElement('div')
  result.id = id
  document.querySelector('#results').append(result)
  try {
    await fn()
    result.textContent = 'PASS ' + id
  } catch (error) {
    result.dataset.failed = ''
    result.textContent = 'FAIL ' + id + ' — ' + error.message
    throw error
  }
}

async function run() {
  await stage('first-run', async () => {
    await api('/qa/full/tasks', 'POST')
    frame.addEventListener('load', installBoundary)
    frame.src = '/tasks'
    document.body.append(frame)
    await waitFor('first admin form', () => q('setup-submit'))
    check(!q('sign-in') && !q('tasks-page'), 'First visit did not show only setup')
    check(
      q('auth-username').value === '' && q('auth-password').value === '' && q('auth-confirm-password').value === '',
      'Setup inputs were prefilled',
    )
    const initial = await status()
    check(
      initial.initialized === false && initial.authenticated === false && !('user' in initial),
      'Status did not describe a blank daemon',
    )
    check((await protectedEntries()).length === 0, 'Protected API called before setup')
  })

  await stage('setup-cockpit', async () => {
    const before = doc()
    fill('auth-username', USERNAME)
    fill('auth-password', PASSWORD)
    fill('auth-confirm-password', PASSWORD)
    click('setup-submit')
    await waitFor('cockpit and live stream', () => live() && q('tasks-page') && text('node-id') === 'qa-node')
    check(doc() === before && !q('login-gate'), 'Setup did not open the cockpit directly')
    const setup = await authEntries('setup')
    check(
      setup.length === 1 && setup[0].method === 'POST' && setup[0].status === 201,
      'Expected one successful setup POST',
    )
    check(setup[0].bodyValid && setup[0].usernameMatches && setup[0].passwordMatches, 'Unexpected setup body')
    check(!setup[0].sessionPresent && !setup[0].authorizationPresent, 'Setup carried prior credentials')
    check((await authEntries('login')).length === 0, 'Setup triggered a separate login')
    const ready = await status()
    check(
      ready.initialized && ready.authenticated && ready.user?.username === USERNAME && ready.user.role === 'admin',
      'Cookie status did not authenticate the initial admin',
    )
    assertCookieHidden()
  })

  await stage('cookie-live-resume', async () => {
    const entries = await protectedEntries()
    for (const path of ['/api/v1/node/info', '/api/v1/tasks', STREAM]) {
      check(
        entries.some((entry) => entry.path === path && entry.method === 'GET'),
        'Missing protected GET ' + path,
      )
    }
    check(
      entries.every((entry) => entry.sessionPresent && entry.sessionValid && !entry.authorizationPresent),
      'Protected GET did not carry only the session cookie',
    )
    const prompt = 'task-attention-prompt-' + TASK_ID
    const livePrompt = OPEN_ATTENTION_PROMPT + ' (live update)'
    check(!text(prompt).includes(livePrompt), 'Live prompt appeared before the frame')
    const emitted = await api('/qa/full/attention', 'POST')
    check(emitted.clients === 1, 'Expected one real stream client')
    await waitFor('visible streamed prompt', () => text(prompt).includes(livePrompt))
    await api('/qa/emit?kind=drop')
    await waitFor('authenticated resume with cursor 2', async () => {
      const streams = (await protectedEntries()).filter(({ path }) => path === STREAM)
      return (
        streams.length === 2 &&
        streams[1].lastEventId === '2' &&
        streams[1].sessionValid &&
        !streams[1].authorizationPresent &&
        live()
      )
    })
  })

  await stage('sign-out-reload', async () => {
    await account('logout')
    await waitFor('login gate after sign-out', () => q('sign-in'))
    const logout = await authEntries('logout')
    check(
      logout.length === 1 &&
        logout[0].method === 'POST' &&
        logout[0].status === 204 &&
        logout[0].bodyValid &&
        logout[0].sessionValid &&
        !logout[0].authorizationPresent,
      'Unexpected logout request',
    )
    const signedOut = await status()
    const lastStatus = (await authEntries('status')).at(-1)
    check(
      signedOut.initialized && !signedOut.authenticated && lastStatus?.sessionPresent === false,
      'Logout left the session cookie in the browser',
    )
    await api('/qa/emit?kind=drop')
    const before = doc()
    frame.contentWindow.location.reload()
    await waitFor('fresh login gate', () => doc() !== before && q('sign-in'))
    check(!q('setup-submit') && !q('tasks-page'), 'Reload did not preserve initialized sign-out')
  })

  await stage('invalid-credentials', async () => {
    signIn(WRONG_PASSWORD)
    await waitFor('invalid credentials notice', () => text('login-error').includes('401'))
    const attempts = await authEntries('login')
    check(
      attempts.length === 1 && attempts[0].method === 'POST' && attempts[0].status === 401,
      'Expected one rejected sign-in POST',
    )
    check(
      attempts[0].bodyValid &&
        attempts[0].usernameMatches &&
        !attempts[0].passwordMatches &&
        !attempts[0].sessionPresent &&
        !attempts[0].authorizationPresent,
      'Unexpected invalid sign-in body or credentials',
    )
    check(
      !text('login-error').includes(WRONG_PASSWORD) && !q('tasks-page'),
      'Invalid password leaked or opened the cockpit',
    )
  })

  await stage('cooldown-manual-login', async () => {
    signIn(PASSWORD)
    await waitFor('rate-limit countdown', () => q('login-retry-wait'))
    check(text('login-error').includes('429') && q('sign-in').disabled, 'Rate limit did not disable sign-in')
    const attempts = await authEntries('login')
    check(
      attempts.length === 2 &&
        attempts[1].method === 'POST' &&
        attempts[1].status === 429 &&
        attempts[1].bodyValid &&
        attempts[1].usernameMatches &&
        attempts[1].passwordMatches,
      'Unexpected rate-limited sign-in',
    )
    await waitFor('manual retry enabled', () => !q('login-retry-wait') && q('sign-in') && !q('sign-in').disabled)
    check((await authEntries('login')).length === 2 && !q('tasks-page'), 'Cooldown triggered a silent retry')
    signIn(PASSWORD)
    await waitFor('valid sign-in cockpit', () => live() && text('node-id') === 'qa-node')
    const retried = await authEntries('login')
    check(
      retried.length === 3 &&
        retried[2].method === 'POST' &&
        retried[2].status === 200 &&
        retried[2].bodyValid &&
        retried[2].usernameMatches &&
        retried[2].passwordMatches,
      'Expected exactly one successful manual retry',
    )
    assertCookieHidden()
  })

  await stage('change-password', async () => {
    await account('change-password')
    await waitFor('password dialog', () => q('current-password'))
    check(q('account-username')?.value === USERNAME, 'Dialog showed an unexpected account')
    fill('current-password', WRONG_PASSWORD)
    fill('new-password', NEXT_PASSWORD)
    fill('confirm-new-password', NEXT_PASSWORD)
    click('change-password-submit')
    await waitFor('wrong current password notice', () => text('account-notice').includes('401'))
    check(
      live() && !q('expired-notice') && !text('account-notice').includes(WRONG_PASSWORD),
      'Wrong password leaked or ended the session',
    )
    fill('current-password', PASSWORD)
    fill('new-password', NEXT_PASSWORD)
    fill('confirm-new-password', NEXT_PASSWORD)
    click('change-password-submit')
    await waitFor(
      'updated password notice',
      () => text('account-notice').includes('Password updated') && !q('current-password'),
    )
    const writes = await authEntries('password')
    check(
      writes.length === 2 && writes[0].status === 401 && writes[1].status === 204,
      'Expected one rejected and one accepted password write',
    )
    check(
      writes.every(
        (write) => write.method === 'POST' && write.bodyValid && write.sessionValid && !write.authorizationPresent,
      ),
      'Unexpected password write body or credentials',
    )
    check(
      !writes[0].currentPasswordMatches && writes[1].currentPasswordMatches,
      'Wrong current password was not distinguished',
    )
    check((await status()).authenticated, 'Password change ended the current session')
  })

  await stage('applied-password-lost-ack', async () => {
    await api('/qa/auth-lose-next-password-ack', 'POST')
    await account('change-password')
    await waitFor('fresh password form', () => q('current-password'))
    fill('current-password', NEXT_PASSWORD)
    fill('new-password', LOST_ACK_PASSWORD)
    fill('confirm-new-password', LOST_ACK_PASSWORD)
    const before = (await api('/qa/auth-requests')).requests.length
    click('change-password-submit')
    await waitFor('pending password outcome', () => q('password-change-pending'))
    const pending = text('password-change-pending')
    check(
      pending.includes('lost the password change acknowledgement') && !/retry/i.test(pending),
      'Pending feedback lost the original cause or advised a retry',
    )
    check(live() && !q('current-password') && !q('change-password-submit'), 'Pending outcome allowed another write')
    click('password-change-close')
    await waitFor('closed pending dialog', () => !q('change-password-dialog'))
    await account('change-password')
    await waitFor('pending outcome after reopening', () => q('password-change-pending'))
    check(!q('current-password') && !q('change-password-submit'), 'Reopening exposed a password form')

    await api('/qa/emit?kind=drop')
    const stale = doc()
    frame.contentWindow.location.reload()
    await waitFor('fresh live cockpit after reload', () => doc() !== stale && live())
    await account('change-password')
    await waitFor('recovered pending outcome', () => q('password-change-pending'))
    const recovered = text('password-change-pending')
    check(
      recovered.includes('Password change outcome pending confirmation.') &&
        !recovered.includes('lost the password change acknowledgement') &&
        !/retry/i.test(recovered),
      'Recovered pending feedback was not generic or kept the original cause',
    )
    const dialog = q('change-password-dialog')?.textContent ?? ''
    check(
      dialog.includes('Keep this session open') && dialog.includes('private window'),
      'Recovered pending dialog lost the private-window instructions',
    )
    check(
      q('password-change-confirm-new') && q('password-change-confirm-previous'),
      'Recovered pending dialog lost a confirmation control',
    )
    check(
      !q('current-password') && !q('new-password') && !q('confirm-new-password') && !q('change-password-submit'),
      'Recovered pending dialog exposed fields or a submit control',
    )

    const attempts = (await api('/qa/auth-requests')).requests.slice(before)
    check(
      attempts.length === 2 &&
        attempts[0].path === '/api/v1/auth/password' &&
        attempts[0].method === 'POST' &&
        attempts[0].status === 503 &&
        attempts[0].applied &&
        attempts[0].sessionValid &&
        !attempts[0].authorizationPresent,
      'Expected exactly one applied password write and no retry across the reload',
    )
    const boot = attempts[1]
    check(
      boot.path === '/api/v1/auth/status' &&
        boot.method === 'GET' &&
        boot.sessionPresent &&
        boot.sessionValid &&
        !boot.authorizationPresent,
      'Reload did not re-authenticate the same session from its stable cookie',
    )
    await verifyPasswordInIsolatedContext()
    check((await status()).authenticated, 'Isolated verification displaced the current session')
    const verified = (await api('/qa/auth-requests')).requests.length
    click('password-change-confirm-new')
    await waitFor(
      'confirmed password outcome',
      () => !q('change-password-dialog') && live() && text('account-notice').includes('new password confirmed'),
    )
    check(
      (await api('/qa/auth-requests')).requests.length === verified,
      'Operator confirmation sent an auth request from the active session',
    )
  })

  await stage('protected-expiry', async () => {
    const before = (await protectedEntries()).filter(({ path }) => path === STREAM).length
    await api('/qa/auth-expire', 'POST')
    await api('/qa/emit?kind=drop')
    await waitFor('expired session notice', () => text('expired-notice').includes('401') && q('sign-in'))
    const attempts = (await protectedEntries()).filter(({ path }) => path === STREAM)
    check(
      attempts.length === before + 1 &&
        attempts.at(-1).method === 'GET' &&
        attempts.at(-1).sessionPresent &&
        !attempts.at(-1).sessionValid &&
        !attempts.at(-1).authorizationPresent,
      'Expected one terminal protected attempt with a revoked cookie',
    )
    check(!(await status()).authenticated, 'Revoked cookie still authenticated')
  })

  await stage('updated-login-logout', async () => {
    signIn(LOST_ACK_PASSWORD)
    await waitFor('new password sign-in', () => live() && text('node-id') === 'qa-node')
    const attempts = await authEntries('login')
    check(
      attempts.length === 5 &&
        attempts[4].method === 'POST' &&
        attempts[4].status === 200 &&
        attempts[4].passwordMatches,
      'Updated password did not open a session',
    )
    await account('logout')
    await waitFor('final sign-out', () => q('sign-in'))
    const writes = await authEntries('logout')
    check(
      writes.length === 2 &&
        writes.every(
          (entry) =>
            entry.method === 'POST' && entry.status === 204 && entry.sessionValid && !entry.authorizationPresent,
        ),
      'Logout count or request shape was wrong',
    )
    const signedOut = await status()
    const lastStatus = (await authEntries('status')).at(-1)
    check(
      !signedOut.authenticated && lastStatus?.sessionPresent === false,
      'Final logout left the session cookie in the browser',
    )
    await api('/qa/emit?kind=drop')
  })
}

document.querySelector('#run').addEventListener('click', (event) => {
  event.currentTarget.disabled = true
  void run().catch(() => {
    // The failing stage displays a diagnostic without echoing credentials.
  })
})
