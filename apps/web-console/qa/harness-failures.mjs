const $ = (id) => document.getElementById(id)
const FRAME = $('frame')
const TOKEN_KEY = 'clickvibe.console.token'
const GOOD_TOKEN = 'fixture-valid-token'
const SECRET_TOKEN = 'super-secret-token-abc123DEF'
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
let recorded = [] // { path, method, authorization, at }
let streamCallCount = 0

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

/** A healthy in-page stream that stays open (like the daemon's). */
function openEndedStream() {
  const W = iframeWin()
  const encoder = new W.TextEncoder()
  let counter = 0
  const body = new W.ReadableStream({
    start(controller) {
      controller.enqueue(encoder.encode('retry: 3000\n\n'))
      const keepAlive = W.setInterval(() => {
        counter += 1
        try {
          controller.enqueue(
            encoder.encode('id: ' + counter + '\nevent: task.updated\ndata: {"task_id":"live-' + counter + '"}\n\n'),
          )
        } catch {
          W.clearInterval(keepAlive)
        }
      }, 400)
      W.__qaStreamKeepAlive = keepAlive
    },
    cancel() {
      if (W.__qaStreamKeepAlive) W.clearInterval(W.__qaStreamKeepAlive)
    },
  })
  return new W.Response(body, { status: 200, headers: { 'Content-Type': 'text/event-stream' } })
}

function handleFixture(path) {
  const rule =
    path === '/api/v1/node/info' ? rules.info : path === '/api/v1/events/stream' ? rules.stream : 'passthrough'
  if (rule === 'passthrough') return undefined
  if (rule === 'resync-snapshot')
    return fixtureResponse(200, { ...snapshot, node_id: streamCallCount ? 'resynced-node' : 'qa-node' })
  if (rule === '401')
    return fixtureResponse(401, { error: { code: 'unauthorized', message: 'missing or invalid bearer token' } })
  if (rule === '500') return fixtureResponse(500, { error: { code: 'internal_error', message: 'internal error' } })
  if (rule === 'custom500')
    return fixtureResponse(500, {
      error: {
        code: 'verifier_crash',
        message: 'verifier crashed for token ' + SECRET_TOKEN + ' (Bearer ' + SECRET_TOKEN + ')',
      },
    })
  if (rule === 'malformed') return fixtureResponse(200, '<html>gateway oops</html>')
  if (rule === 'network') return Promise.reject(new TypeError('Failed to fetch'))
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

function installWrapper() {
  const W = iframeWin()
  const originalFetch = W.fetch.bind(W)
  const wrapped = (input, init) => {
    const url = new URL(String(input), W.location.origin)
    const path = url.pathname
    const headers = new Headers((init && init.headers) || undefined)
    // Mirror resume cursors so flows can assert exact Last-Event-ID strings.
    const lastEventId = headers.get('Last-Event-ID')
    if (lastEventId !== null) {
      window.__qaLastEventIds = window.__qaLastEventIds ?? []
      window.__qaLastEventIds.push(lastEventId)
    }
    recorded.push({
      path: path + url.search,
      method: (init && init.method) || 'GET',
      authorization: headers.get('Authorization'),
      at: performance.now(),
    })
    const fixture = handleFixture(path)
    if (fixture !== undefined) return Promise.resolve(fixture)
    return originalFetch(input, init)
  }
  W.fetch = wrapped
}

// --- Flow helpers ---------------------------------------------------------
async function resetFrame() {
  try {
    iframeWin().localStorage.removeItem(TOKEN_KEY)
  } catch {}
  rules.info = 'passthrough'
  rules.stream = 'passthrough'
  streamCallCount = 0
  recorded = []
  window.__qaLastEventIds = []
  const reloaded = new Promise((resolvePromise) => FRAME.addEventListener('load', resolvePromise, { once: true }))
  FRAME.contentWindow.location.reload()
  await reloaded
  await waitFor(() => q('[data-testid="token-input"]'), Boolean)
}

async function login(token) {
  typeInto('[data-testid="token-input"]', token)
  clickIn('[data-testid="sign-in"]')
}

function errorText() {
  return q('[data-testid="login-error"]')?.textContent ?? ''
}

// --- Failure flows --------------------------------------------------------
async function flowLoginFailure(kind, token, asserts, marker) {
  try {
    await resetFrame()
    rules.info = kind
    await login(token)
    await waitFor(errorText, (text) => text.length > 0)
    const text = errorText()
    const problems = asserts(text)
    if (iframeWin().localStorage.getItem(TOKEN_KEY) !== null) problems.push('failed credential was stored')
    if (text.length > 280 || /[\r\n]/.test(text)) problems.push('diagnostic is not a bounded single line')
    mark(
      marker,
      problems.length === 0,
      problems.length === 0
        ? marker.replace('m-', '') + ' ok'
        : marker.replace('m-', '') + ' FAIL: ' + problems.join('; '),
    )
    if (problems.length > 0) detail('[' + marker + '] message: ' + text)
  } catch (error) {
    mark(marker, false, marker.replace('m-', '') + ' FAIL: ' + error.message)
  }
}

async function flowExpiry() {
  const marker = 'm-expiry'
  try {
    await resetFrame()
    rules.stream = '401'
    await login(GOOD_TOKEN)
    // The app signs in, connects the stream, gets the fixture 401, clears the
    // session and returns to the gate with an explicit sign-in-again notice.
    await waitFor(() => q('[data-testid="expired-notice"]')?.textContent ?? null, Boolean)
    const notice = q('[data-testid="expired-notice"]').textContent
    await new Promise((resolve) => setTimeout(resolve, 650))
    const terminal = recorded.filter((entry) => entry.path === '/api/v1/events/stream').length === 1
    const cleared = iframeWin().localStorage.getItem(TOKEN_KEY) === null
    const ok = cleared && terminal && notice.includes('Sign in again') && notice.includes('401')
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
    await login(GOOD_TOKEN)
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
    const resumeAuth = streamCalls.length >= 2 ? streamCalls[1].authorization : null
    const lastEventIdMirror = window.__qaLastEventIds ?? []
    const problems = []
    if (streamCalls.length < 2)
      problems.push('expected a reconnect after resync, got ' + streamCalls.length + ' stream calls')
    if (infoCallsAfter < infoCallsBefore + 2) problems.push('node info snapshot was not refetched after resync')
    if (!lastEventIdMirror.includes(BIG_CURSOR))
      problems.push('Last-Event-ID cursor missing; saw ' + JSON.stringify(lastEventIdMirror))
    if (resumeAuth !== 'Bearer ' + GOOD_TOKEN) problems.push('reconnect lost bearer header')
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
    await login(GOOD_TOKEN)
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

// --- Buttons --------------------------------------------------------------
$('btn-401').addEventListener('click', () => {
  void flowLoginFailure(
    '401',
    GOOD_TOKEN,
    (text) => {
      const problems = []
      if (!text.includes('401')) problems.push('no 401 mention')
      if (!text.includes('missing or invalid bearer token')) problems.push('daemon error detail missing')
      if (!text.toLowerCase().includes('token')) problems.push('no token guidance')
      if (text.includes(GOOD_TOKEN)) problems.push('token echoed back')
      return problems
    },
    'm-401',
  )
})
$('btn-500').addEventListener('click', () => {
  void flowLoginFailure(
    '500',
    GOOD_TOKEN,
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
    GOOD_TOKEN,
    (text) => {
      const problems = []
      if (!text.includes('unexpected response')) problems.push('no malformed explanation')
      if (!text.includes('JSON node snapshot') || text.includes('gateway oops'))
        problems.push('unsafe or missing malformed-body guidance')
      return problems
    },
    'm-malformed',
  )
})
$('btn-network').addEventListener('click', () => {
  void flowLoginFailure(
    'network',
    GOOD_TOKEN,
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
    SECRET_TOKEN,
    (text) => {
      const problems = []
      if (text.includes(SECRET_TOKEN)) problems.push('token leaked verbatim')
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
