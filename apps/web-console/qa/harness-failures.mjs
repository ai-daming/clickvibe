import { authStatus, FIXTURE_PASSWORD, FIXTURE_USERNAME, REDACTION_PROBE } from './auth-helpers.mjs'

const $ = (id) => document.getElementById(id)
const FRAME = $('frame')
const REDACTION_PASSWORD = 'qa-fixture-redaction-password'
const LOGIN_PATH = '/api/v1/auth/login'
let loginRule = 'passthrough'
let loginCalls = []
const BIG_CURSOR = '9223372036854775807' // > 2**53: must survive as a string

function mark(id, ok, text) {
  const el = $(id)
  el.textContent = text
  el.className = ok ? 'ok' : 'fail'
}
function detail(line) {
  $('detail').textContent = line + '\n' + $('detail').textContent
}

const doc = () => FRAME.contentDocument
const iframeWin = () => FRAME.contentWindow
const q = (selector) => doc()?.querySelector(selector)

function waitFor(poll, predicate, timeoutMs = 8000) {
  return new Promise((resolvePromise, rejectPromise) => {
    const deadline = performance.now() + timeoutMs
    const tick = () => {
      let observed
      try {
        observed = poll()
      } catch {
        observed = null
      }
      if (predicate(observed)) {
        resolvePromise(observed)
        return
      }
      if (performance.now() > deadline) {
        rejectPromise(new Error('timeout'))
        return
      }
      setTimeout(tick, 80)
    }
    tick()
  })
}

function typeInto(selector, value) {
  const input = q(selector)
  if (!input) throw new Error('missing input ' + selector)
  const W = iframeWin()
  const setter = Object.getOwnPropertyDescriptor(W.HTMLInputElement.prototype, 'value').set
  setter.call(input, value)
  input.dispatchEvent(new W.Event('input', { bubbles: true }))
}
function clickIn(selector) {
  const el = q(selector)
  if (!el) throw new Error('missing element ' + selector)
  el.click()
}

// --- Fetch wrapper installed into the app iframe (Response fixtures) ------
const snapshot = {
  node_id: 'qa-node',
  version: '1.2.3',
  healthy: true,
  draining: false,
  slots: { used: 1, capacity: 2 },
  active_runners: 0,
  repos: [],
  backends: {},
}
const rules = { info: 'passthrough', stream: 'passthrough' }
let recorded = [] // { path, method, authorizationPresent, sameOrigin, at }
let streamCallCount = 0
// Recovery fixture bookkeeping: one initial snapshot GET, exactly three synthetic 500s,
// then the final GET parks until the finish stage releases it.
let infoCallCount = 0
let recovery500Count = 0
let releaseRecovery = null

function sseFixture(chunks) {
  const W = iframeWin()
  const encoder = new W.TextEncoder()
  const body = new W.ReadableStream({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(encoder.encode(chunk))
      controller.close()
    },
  })
  return new W.Response(body, { status: 200, headers: { 'Content-Type': 'text/event-stream' } })
}

function fixtureResponse(status, body) {
  const W = iframeWin()
  return new W.Response(typeof body === 'string' ? body : JSON.stringify(body), {
    status,
    headers: { 'Content-Type': status === 200 && typeof body === 'string' ? 'text/html' : 'application/json' },
  })
}

const RESYNC_STREAM = [
  'retry: 3000\n',
  'id: 1\nevent: task.updated\ndata: {"task_id":"r1"}\n\n',
  'id: 2\nevent: task.updated\ndata: {"task_id":"r2"}\n\n',
  'event: resync\ndata: {"reason":"cursor_outside_window","stream_cursor":"' + BIG_CURSOR + '"}\n\n',
]
const DROP_STREAM = ['retry: 3000\n', 'id: 1\nevent: task.updated\ndata: {"task_id":"d1"}\n\n']

/** A healthy in-page stream: one initial chunk, then open and silent. */
function openEndedStream() {
  const W = iframeWin()
  const encoder = new W.TextEncoder()
  const body = new W.ReadableStream({
    start(controller) {
      controller.enqueue(encoder.encode('id: 1\nevent: task.updated\ndata: {"task_id":"live-1"}\n\n'))
      // Stays open with no further bytes: the resumed stream must not emit
      // any further SSE signal during the recovery.
    },
  })
  return new W.Response(body, { status: 200, headers: { 'Content-Type': 'text/event-stream' } })
}

function handleFixture(path) {
  const rule =
    path === '/api/v1/node/info' ? rules.info : path === '/api/v1/events/stream' ? rules.stream : 'passthrough'
  if (rule === 'passthrough') return undefined
  if (rule === 'recovery-sequence') {
    // Call 1 loads the initial snapshot (old node); the recovery refetch consumes
    // exactly three synthetic 500s; the next automatic GET parks here until
    // the finish stage releases it (no new request is issued on release).
    infoCallCount += 1
    if (infoCallCount === 1) return fixtureResponse(200, { ...snapshot, node_id: 'old-node' })
    if (recovery500Count < 3) {
      recovery500Count += 1
      return fixtureResponse(500, {
        error: { code: 'internal_error', message: 'snapshot unavailable for secret=' + REDACTION_PROBE },
      })
    }
    return new Promise((resolve) => {
      releaseRecovery = () => resolve(fixtureResponse(200, { ...snapshot, node_id: 'new-node', version: '1.2.4' }))
    })
  }
  if (rule === 'resync-snapshot')
    return fixtureResponse(200, { ...snapshot, node_id: streamCallCount ? 'resynced-node' : 'qa-node' })
  if (rule === '401') {
    return expireFixture().then(() =>
      fixtureResponse(401, { error: { code: 'unauthorized', message: 'missing or invalid web session' } }),
    )
  }
  if (rule === 'resync-once') {
    // Every stream call stays in-page: a real network stream would be
    // aborted by the next flow's reload and recorded as a network error.
    streamCallCount += 1
    return streamCallCount === 1 ? sseFixture(RESYNC_STREAM) : openEndedStream()
  }
  if (rule === 'drop-once') {
    streamCallCount += 1
    return streamCallCount === 1 ? sseFixture(DROP_STREAM) : openEndedStream()
  }
  return undefined
}

function handleLoginFailure(rule) {
  if (rule === '401')
    return fixtureResponse(401, { error: { code: 'invalid_credentials', message: 'invalid credentials' } })
  if (rule === '500') return fixtureResponse(500, { error: { code: 'internal_error', message: 'internal error' } })
  if (rule === 'custom500')
    return fixtureResponse(500, {
      error: {
        code: 'verifier_crash',
        message: 'verifier rejected ' + REDACTION_PASSWORD + ' and secret=' + REDACTION_PROBE,
      },
    })
  if (rule === 'malformed') return fixtureResponse(200, '<html>gateway oops</html>')
  if (rule === 'network') return Promise.reject(new TypeError('Failed to fetch'))
  return undefined
}

async function expireFixture() {
  const response = await fetch('/qa/auth-expire', { method: 'POST' })
  if (!response.ok) throw new Error('Fixture session expiry failed')
}

function installWrapper() {
  const W = iframeWin()
  const originalFetch = W.fetch.bind(W)
  const wrapped = async (input, init) => {
    const url = new URL(String(input), W.location.origin)
    const path = url.pathname
    const headers = new Headers((init && init.headers) || undefined)
    const method = init?.method ?? 'GET'
    const authorizationPresent = headers.has('Authorization')
    const sameOrigin = init?.credentials === 'same-origin'
    if (path === '/api/v1/auth/status') return originalFetch(input, init)
    if (path === LOGIN_PATH) {
      const body = JSON.parse(init?.body ?? '{}')
      loginCalls.push({
        method,
        authorizationPresent,
        sameOrigin,
        bodyMatches:
          Object.keys(body).length === 2 &&
          body.username === FIXTURE_USERNAME &&
          body.password === (loginRule === 'custom500' ? REDACTION_PASSWORD : FIXTURE_PASSWORD),
      })
      return handleLoginFailure(loginRule) ?? originalFetch(input, init)
    }
    // Mirror resume cursors so flows can assert exact Last-Event-ID strings.
    const lastEventId = headers.get('Last-Event-ID')
    if (lastEventId !== null) {
      window.__qaLastEventIds = window.__qaLastEventIds ?? []
      window.__qaLastEventIds.push(lastEventId)
    }
    recorded.push({
      path: path + url.search,
      method,
      authorizationPresent,
      sameOrigin,
      at: performance.now(),
    })
    if (path === '/api/v1/tasks' && !url.search && (!init?.method || init.method === 'GET')) {
      // These flows deliberately replace the frame or expire the session.
      // Serve the snapshot here so those actions cannot abort a network GET.
      return fixtureResponse(200, { tasks: [], stream_cursor: '0' })
    }
    if (path === '/api/v1/events/stream' && rules.stream === 'resync-once' && streamCallCount === 0) {
      // Render the initial snapshot before the first resync invalidates it.
      await waitFor(() => q('[data-testid="node-id"]')?.textContent, Boolean)
    }
    const fixture = handleFixture(path)
    if (fixture !== undefined) return Promise.resolve(fixture)
    return originalFetch(input, init)
  }
  W.fetch = wrapped
}

// --- Flow helpers ---------------------------------------------------------
async function resetFrame() {
  await expireFixture()
  loginRule = 'passthrough'
  loginCalls = []
  rules.info = 'passthrough'
  rules.stream = 'passthrough'
  streamCallCount = 0
  infoCallCount = 0
  recovery500Count = 0
  releaseRecovery = null
  window.__qaRecovery = null
  resizeFrame(390, 520)
  recorded = []
  window.__qaLastEventIds = []
  const reloaded = new Promise((resolvePromise) => FRAME.addEventListener('load', resolvePromise, { once: true }))
  FRAME.contentWindow.location.reload()
  await reloaded
  await waitFor(() => q('[data-testid="auth-password"]'), Boolean)
}

async function login(password) {
  typeInto('[data-testid="auth-username"]', FIXTURE_USERNAME)
  typeInto('[data-testid="auth-password"]', password)
  clickIn('[data-testid="sign-in"]')
}

function oneLogin() {
  return (
    loginCalls.length === 1 &&
    loginCalls[0].method === 'POST' &&
    loginCalls[0].sameOrigin &&
    !loginCalls[0].authorizationPresent &&
    loginCalls[0].bodyMatches
  )
}

function errorText() {
  return q('[data-testid="login-error"]')?.textContent ?? ''
}

// --- Failure flows --------------------------------------------------------
async function flowLoginFailure(kind, password, asserts, marker) {
  try {
    await resetFrame()
    loginRule = kind
    await login(password)
    await waitFor(errorText, (text) => text.length > 0)
    const text = errorText()
    const problems = asserts(text)
    if ((await authStatus()).authenticated) problems.push('failed login authenticated')
    if (!oneLogin()) problems.push('expected exactly one correctly shaped sign-in POST')
    if (text.length > 280 || /[\r\n]/.test(text)) problems.push('diagnostic is not a bounded single line')
    mark(
      marker,
      problems.length === 0,
      problems.length === 0
        ? marker.replace('m-', '') + ' ok'
        : marker.replace('m-', '') + ' FAIL: ' + problems.join('; '),
    )
    if (problems.length > 0) detail('[' + marker + '] ' + problems.join('; '))
  } catch (error) {
    mark(marker, false, marker.replace('m-', '') + ' FAIL: ' + error.message)
  }
}

async function flowExpiry() {
  const marker = 'm-expiry'
  try {
    await resetFrame()
    rules.stream = '401'
    await login(FIXTURE_PASSWORD)
    // The app signs in, connects the stream, gets the fixture 401, clears the
    // session and returns to the gate with an explicit sign-in-again notice.
    await waitFor(() => q('[data-testid="expired-notice"]')?.textContent ?? null, Boolean)
    const notice = q('[data-testid="expired-notice"]').textContent
    await new Promise((resolve) => setTimeout(resolve, 650))
    const terminal = recorded.filter((entry) => entry.path === '/api/v1/events/stream').length === 1
    const cleared = !(await authStatus()).authenticated
    const ok = oneLogin() && cleared && terminal && notice.includes('Sign in again') && notice.includes('401')
    mark(marker, ok, ok ? 'expiry ok' : 'expiry FAIL: cleared=' + cleared + ' notice=' + notice)
  } catch (error) {
    mark(marker, false, 'expiry FAIL: ' + error.message)
  }
}

async function flowResync() {
  const marker = 'm-resync'
  try {
    await resetFrame()
    rules.info = 'resync-snapshot'
    rules.stream = 'resync-once'
    const infoCallsBefore = recorded.filter((entry) => entry.path === '/api/v1/node/info').length
    await login(FIXTURE_PASSWORD)
    await waitFor(
      () => q('[data-testid="stream-status"]')?.getAttribute('data-state') ?? null,
      (state) => state === 'live',
      10000,
    )
    await waitFor(
      () => q('[data-testid="node-id"]')?.textContent,
      (id) => id === 'resynced-node',
    )
    const streamCalls = recorded.filter((entry) => entry.path === '/api/v1/events/stream')
    const infoCallsAfter = recorded.filter((entry) => entry.path === '/api/v1/node/info').length
    const resume = streamCalls[1]
    const lastEventIdMirror = window.__qaLastEventIds ?? []
    const problems = []
    if (streamCalls.length < 2)
      problems.push('expected a reconnect after resync, got ' + streamCalls.length + ' stream calls')
    if (infoCallsAfter < infoCallsBefore + 2) problems.push('node info snapshot was not refetched after resync')
    if (!lastEventIdMirror.includes(BIG_CURSOR))
      problems.push('Last-Event-ID cursor missing; saw ' + JSON.stringify(lastEventIdMirror))
    if (!resume?.sameOrigin || resume.authorizationPresent) problems.push('reconnect used unexpected authentication')
    mark(marker, problems.length === 0, problems.length === 0 ? 'resync ok' : 'resync FAIL: ' + problems.join('; '))
    if (problems.length > 0)
      detail(
        '[' +
          marker +
          '] streamCalls=' +
          streamCalls.length +
          ' infoBefore=' +
          infoCallsBefore +
          ' infoAfter=' +
          infoCallsAfter,
      )
  } catch (error) {
    mark(marker, false, 'resync FAIL: ' + error.message)
  }
}

async function flowReconnect() {
  const marker = 'm-reconnect'
  try {
    await resetFrame()
    rules.stream = 'drop-once'
    await login(FIXTURE_PASSWORD)
    await waitFor(
      () => q('[data-testid="stream-status"]')?.getAttribute('data-state') ?? null,
      (state) => state === 'live',
      10000,
    )
    await waitFor(
      () => recorded.filter((entry) => entry.path === '/api/v1/events/stream').length,
      (count) => count >= 2,
    )
    const streamCalls = recorded.filter((entry) => entry.path === '/api/v1/events/stream')
    const problems = []
    if (streamCalls.length < 2) problems.push('expected a reconnect after the drop, got ' + streamCalls.length)
    else {
      const gap = streamCalls[1].at - streamCalls[0].at
      if (gap < 400) problems.push('reconnect came too fast (' + Math.round(gap) + 'ms); backoff not applied')
    }
    const lastEventIdMirror = window.__qaLastEventIds ?? []
    if (!lastEventIdMirror.includes('1'))
      problems.push('expected Last-Event-ID "1" on the resume attempt; saw ' + JSON.stringify(lastEventIdMirror))
    mark(
      marker,
      problems.length === 0,
      problems.length === 0 ? 'reconnect ok' : 'reconnect FAIL: ' + problems.join('; '),
    )
  } catch (error) {
    mark(marker, false, 'reconnect FAIL: ' + error.message)
  }
}

// --- Session resync recovery (staged) -------------------------------------
// The recovery flow is split into two stages so every CLI scenario step
// stays under the 5s per-step budget. Stage 1 ends once the third synthetic
// 500's redacted cause has rendered (~3s: the shared 1s/2s baseline covers
// the first two retries); stage 2 waits for the parked automatic GET (~4s
// after the third) and releases the fixture gate in place — no app action.
const SURFACES = [
  ['sidebar', '[data-testid="sidebar-node"]'],
  ['header', '[data-testid="header-node-status"]'],
]

function visible(el) {
  if (!el) return false
  const rect = el.getBoundingClientRect()
  return rect.width > 0 && rect.height > 0
}

function resizeFrame(width, height) {
  FRAME.style.width = width + 'px'
  FRAME.style.height = height + 'px'
}

/** Every recorded call must be an exact-path GET with the same-origin credentials.
 *  The live Tasks page adds the authenticated tasks snapshot GET. */
function exactHeaders(problems, entries, label) {
  for (const entry of entries) {
    if (entry.path !== '/api/v1/node/info' && entry.path !== '/api/v1/events/stream' && entry.path !== '/api/v1/tasks')
      problems.push(label + ' unexpected path ' + entry.path)
    if (entry.method !== 'GET') problems.push(label + ' method ' + entry.method)
    if (!entry.sameOrigin || entry.authorizationPresent) problems.push(label + ' unexpected authentication')
  }
}

/** Exact int64 cursor replayed exactly once on the resume attempt. */
function exactCursorResume(problems) {
  const lastEventIdMirror = window.__qaLastEventIds ?? []
  const resumes = lastEventIdMirror.filter((id) => id === BIG_CURSOR).length
  if (resumes !== 1)
    problems.push(
      'expected exactly one Last-Event-ID equal to the int64 cursor, saw ' + JSON.stringify(lastEventIdMirror),
    )
}

async function flowRecoveryStale() {
  const marker = 'm-recovery'
  try {
    await resetFrame()
    rules.info = 'recovery-sequence'
    rules.stream = 'resync-once'
    await login(FIXTURE_PASSWORD)
    // The initial authenticated snapshot is the old node.
    await waitFor(
      () => q('[data-testid="node-id"]')?.textContent,
      (id) => id === 'old-node',
    )
    // The recovery keeps the shared 1s/2s baseline for the first two
    // retries: the third synthetic 500 and its redacted cause land at ~3s.
    await waitFor(
      () => recovery500Count,
      (n) => n === 3,
    )
    await waitFor(
      () =>
        Array.from(doc().querySelectorAll('[data-testid="recovery-cause"]')).some((el) =>
          (el.textContent ?? '').includes('HTTP 500'),
        ),
      Boolean,
    )
    const problems = []
    // Exactly three synthetic 500s were consumed; every GET so far is exact.
    if (recovery500Count !== 3) problems.push('expected exactly 3 synthetic 500s, got ' + recovery500Count)
    const infoCalls = recorded.filter((entry) => entry.path === '/api/v1/node/info')
    if (infoCalls.length !== 4) problems.push('expected 4 info GETs so far (initial + 3x500), got ' + infoCalls.length)
    if (!oneLogin()) problems.push('expected one correctly shaped sign-in POST')
    exactHeaders(problems, recorded, 'recovery')
    const streamCalls = recorded.filter((entry) => entry.path === '/api/v1/events/stream')
    if (streamCalls.length !== 2)
      problems.push('expected 2 stream calls (connect + resync reconnect), got ' + streamCalls.length)
    exactCursorResume(problems)
    // Visible desktop top bar and sidebar at desktop width: the old node
    // stays visible with the recovering marker while the stream is Live.
    resizeFrame(1000, 600)
    await waitFor(
      () => visible(q('[data-testid="header-node-status"]')) && visible(q('[data-testid="sidebar-node"]')),
      Boolean,
    )
    for (const [name, selector] of SURFACES) {
      const el = q(selector)
      if (!visible(el)) problems.push(name + ' not visible at desktop width')
      const text = el?.textContent ?? ''
      if (!text.includes('old-node')) problems.push(name + ' lost the old node: ' + JSON.stringify(text))
      if (!text.includes('Recovering')) problems.push(name + ' missing the recovering marker')
    }
    // Back to the 390px mobile viewport: the Tasks card is the node surface.
    resizeFrame(390, 520)
    const card = q('[data-testid="node-card"]')
    if (!visible(card)) problems.push('tasks card not visible at 390px')
    const cardId = q('[data-testid="node-card"] [data-testid="node-id"]')?.textContent ?? ''
    if (!cardId.includes('old-node')) problems.push('tasks card lost the old node: ' + JSON.stringify(cardId))
    const cardBadge = q('[data-testid="node-card"] [data-testid="recovery-badge"]')
    if (!visible(cardBadge) || cardBadge.getAttribute('data-state') !== 'recovering')
      problems.push('tasks card badge state ' + cardBadge?.getAttribute('data-state'))
    const streamPill = q('[data-testid="stream-status"]')
    if (!visible(streamPill) || streamPill.getAttribute('data-state') !== 'live')
      problems.push('stream pill state ' + streamPill?.getAttribute('data-state') + ' while recovering')
    // Explicit safe failure cause, bounded single line, no credential echo.
    const causes = Array.from(doc().querySelectorAll('[data-testid="recovery-cause"]')).map(
      (el) => el.textContent ?? '',
    )
    if (causes.length < 2) problems.push('expected causes in the sidebar and tasks card, got ' + causes.length)
    for (const cause of causes) {
      if (!cause.includes('HTTP 500') || !cause.includes('snapshot unavailable for secret=***'))
        problems.push('missing redacted failure cause: ' + JSON.stringify(cause))
      if (cause.length > 280 || /\r|\n/.test(cause)) problems.push('cause is not a bounded single line')
      if (cause.includes(REDACTION_PROBE)) problems.push('cause leaked a credential')
    }
    if (iframeWin().location.pathname !== '/tasks') problems.push('expected the original Tasks route')
    window.__qaRecovery = {
      document: doc(),
      route: iframeWin().location.pathname,
      infoCalls: infoCalls.length,
      streamCalls: streamCalls.length,
    }
    mark(
      marker,
      problems.length === 0,
      problems.length === 0 ? 'recovery stale ok' : 'recovery FAIL: ' + problems.join('; '),
    )
    if (problems.length > 0) detail('[' + marker + '] ' + problems.join('; '))
  } catch (error) {
    mark(marker, false, 'recovery FAIL: ' + error.message)
  }
}

async function flowRecoveryRecovered() {
  const marker = 'm-recovery-finish'
  try {
    const stage1 = window.__qaRecovery
    if (!stage1) throw new Error('the stale stage has not run')
    // No app action: wait for the parked automatic GET (~4s after the third
    // 500), then release the fixture gate so it returns the new node.
    await waitFor(() => typeof releaseRecovery === 'function', Boolean)
    releaseRecovery()
    releaseRecovery = null
    await waitFor(
      () => q('[data-testid="node-id"]')?.textContent,
      (id) => id === 'new-node',
    )
    await waitFor(
      () => doc().querySelectorAll('[data-testid="recovery-badge"]').length,
      (n) => n === 0,
    )
    const problems = []
    // The new node is visible on the mobile Tasks card; warnings cleared.
    const card = q('[data-testid="node-card"]')
    if (!visible(card)) problems.push('tasks card not visible after recovery')
    const cardId = q('[data-testid="node-card"] [data-testid="node-id"]')?.textContent ?? ''
    if (!cardId.includes('new-node')) problems.push('tasks card does not show the new node: ' + JSON.stringify(cardId))
    if (doc().querySelectorAll('[data-testid="recovery-cause"]').length !== 0)
      problems.push('recovery cause still visible after recovery')
    resizeFrame(1000, 600)
    await waitFor(() => SURFACES.every(([, selector]) => visible(q(selector))), Boolean)
    for (const [name, selector] of SURFACES) {
      if (!(q(selector)?.textContent ?? '').includes('new-node')) problems.push(name + ' did not show the new node')
    }
    const streamState = q('[data-testid="stream-status"]')?.getAttribute('data-state')
    if (streamState !== 'live') problems.push('stream state ' + streamState + ' after recovery')
    // The parked GET settled in place: exactly one more GET, exact headers,
    // and the same two stream calls — no more SSE resync, no user retry.
    const infoCalls = recorded.filter((entry) => entry.path === '/api/v1/node/info')
    if (infoCalls.length !== stage1.infoCalls + 1)
      problems.push('parked GET was replaced instead of resolved: ' + stage1.infoCalls + ' -> ' + infoCalls.length)
    if (!oneLogin()) problems.push('expected one correctly shaped sign-in POST')
    exactHeaders(problems, recorded, 'recovery')
    const streamCalls = recorded.filter((entry) => entry.path === '/api/v1/events/stream')
    if (streamCalls.length !== stage1.streamCalls)
      problems.push('unexpected extra stream call after recovery: ' + streamCalls.length)
    exactCursorResume(problems)
    // Same SPA route, same document: no navigation or reload happened.
    if (iframeWin().location.pathname !== stage1.route)
      problems.push('route changed: ' + stage1.route + ' -> ' + iframeWin().location.pathname)
    if (doc() !== stage1.document) problems.push('document was replaced (navigation/reload)')
    mark(
      marker,
      problems.length === 0,
      problems.length === 0 ? 'recovery recovered ok' : 'recovery finish FAIL: ' + problems.join('; '),
    )
    if (problems.length > 0) detail('[' + marker + '] ' + problems.join('; '))
  } catch (error) {
    mark(marker, false, 'recovery finish FAIL: ' + error.message)
  }
}
// --- Buttons --------------------------------------------------------------
$('btn-401').addEventListener('click', () => {
  void flowLoginFailure(
    '401',
    FIXTURE_PASSWORD,
    (text) => {
      const problems = []
      if (!text.includes('401')) problems.push('no 401 mention')
      if (!text.includes('invalid credentials')) problems.push('daemon error detail missing')
      if (!text.includes('Check the username and password')) problems.push('no sign-in guidance')
      if (text.includes(FIXTURE_PASSWORD)) problems.push('password echoed back')
      return problems
    },
    'm-401',
  )
})
$('btn-500').addEventListener('click', () => {
  void flowLoginFailure(
    '500',
    FIXTURE_PASSWORD,
    (text) => {
      const problems = []
      if (!text.includes('500')) problems.push('no 500 mention')
      if (!text.includes('internal_error') || !text.includes('internal error'))
        problems.push('daemon code or message missing')
      return problems
    },
    'm-500',
  )
})
$('btn-malformed').addEventListener('click', () => {
  void flowLoginFailure(
    'malformed',
    FIXTURE_PASSWORD,
    (text) => {
      const problems = []
      if (!text.includes('unexpected response')) problems.push('no malformed explanation')
      if (!text.includes('Check the daemon or proxy') || text.includes('gateway oops'))
        problems.push('unsafe or missing malformed-body guidance')
      return problems
    },
    'm-malformed',
  )
})
$('btn-network').addEventListener('click', () => {
  void flowLoginFailure(
    'network',
    FIXTURE_PASSWORD,
    (text) => {
      const problems = []
      if (!text.includes('Cannot reach the daemon')) problems.push('no network guidance')
      return problems
    },
    'm-network',
  )
})
$('btn-redact').addEventListener('click', () => {
  void flowLoginFailure(
    'custom500',
    REDACTION_PASSWORD,
    (text) => {
      const problems = []
      if (text.includes(REDACTION_PASSWORD) || text.includes(REDACTION_PROBE)) problems.push('secret leaked verbatim')
      if (!text.includes('***')) problems.push('no redaction marker')
      if (!text.includes('verifier_crash')) problems.push('daemon code missing')
      return problems
    },
    'm-redact',
  )
})
$('btn-expiry').addEventListener('click', () => {
  void flowExpiry()
})
$('btn-resync').addEventListener('click', () => {
  void flowResync()
})
$('btn-reconnect').addEventListener('click', () => {
  void flowReconnect()
})
$('btn-recovery').addEventListener('click', () => {
  void flowRecoveryStale()
})
$('btn-recovery-finish').addEventListener('click', () => {
  void flowRecoveryRecovered()
})

FRAME.addEventListener('load', installWrapper)

function boot() {
  if (!(doc() && q('#root'))) {
    setTimeout(boot, 100)
    return
  }
  setTimeout(() => {
    $('harness-ready').textContent = 'ready'
  }, 400)
}
boot()
