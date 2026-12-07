import { FIXTURE_PASSWORD, FIXTURE_USERNAME, hasSession, REDACTION_PROBE } from './auth-helpers.mjs'

// F4/F5 failure-path coverage against the managed M2 loopback fixture.
const repo = 'ai-daming/clickvibe'
const repoPath = '/api/v1/repos/' + repo + '/config'
const testId = (id) => `[data-testid="${id}"]`
const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
const state = () => fetch('/qa/m2/state').then((response) => response.json())
const post = async (path, body) => {
  const response = await fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body ?? {}),
  })
  check(response.ok, 'fixture control failed: ' + path)
  return response.json()
}

function check(condition, message) {
  if (!condition) throw new Error(message)
}

async function waitFor(description, predicate) {
  const until = performance.now() + 4000
  while (performance.now() < until) {
    const result = predicate()
    if (result) return result
    await sleep(30)
  }
  throw new Error('Timed out: ' + description)
}

async function waitForState(description, read) {
  const until = performance.now() + 4000
  while (performance.now() < until) {
    const result = read(await state())
    if (result) return result
    await sleep(50)
  }
  throw new Error('Timed out: ' + description)
}

const hasPrompt = (ui, id) => !!ui.q('task-attention-prompt-' + id)
const promptText = (ui, id) => ui.text('task-attention-prompt-' + id)
const queueStates = (ui) => {
  // The queue wrapper exists on Tasks; Attention renders the list directly.
  const surface = ui.q('attention-queue') ?? ui.q('attention-page')
  return [...surface.querySelectorAll(testId('task-state-badge'))].map((el) => el.dataset.state).sort()
}
const writes = (snapshot) => snapshot.requests.filter(({ method }) => method !== 'GET')
const listGets = (snapshot) => snapshot.requests.filter(({ path }) => path === '/api/v1/tasks').length
const countPath = (snapshot, path) => snapshot.requests.filter(({ path: p }) => p === path).length
const pendingEquals = (snapshot, expected) =>
  JSON.stringify([...snapshot.pendingReads].sort()) === JSON.stringify([...expected].sort())

/** Managed conversions done by the shim after the real fetch (path + status). */
const shim = { converted: [] }

/** Scenario facts shared across stages and the final audit. */
const f45 = { prompt: 'Server-side input request for capacity review' }

async function verify(label, run) {
  const output = document.createElement('output')
  output.id = label.replaceAll(' ', '-')
  output.textContent = 'Running ' + label
  document.querySelector('#results').append(output)
  try {
    await run()
    output.textContent = 'PASS ' + label
  } catch (error) {
    output.textContent = 'FAIL ' + label + ': ' + error.message
    output.dataset.failed = ''
    throw error
  }
}

async function openConsole(width) {
  const frame = document.createElement('iframe')
  frame.title = width + 'px console'
  frame.style.width = width + 'px'
  frame.src = '/tasks'
  const loaded = new Promise((resolve) => frame.addEventListener('load', resolve, { once: true }))
  document.querySelector('#previews').prepend(frame)
  await loaded
  const win = frame.contentWindow
  const doc = frame.contentDocument
  const q = (id, parent = doc) => parent?.querySelector(testId(id))
  const text = (id, parent) => q(id, parent)?.textContent.trim()
  const visible = (element) =>
    !!element?.getClientRects().length && win.getComputedStyle(element).visibility === 'visible'

  async function click(id) {
    const element = await waitFor('enabled ' + id, () => {
      const candidate = q(id)
      return visible(candidate) && !candidate.disabled && candidate
    })
    element.click()
  }

  function fill(id, value) {
    const element = q(id)
    check(visible(element) && !element.disabled && !element.readOnly, 'Cannot edit ' + id)
    const setter = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(element), 'value').set
    setter.call(element, value)
    element.dispatchEvent(new win.Event(element.tagName === 'SELECT' ? 'change' : 'input', { bubbles: true }))
  }

  async function navigate(path, page) {
    const links = [...doc.querySelectorAll(`nav a[href="${path}"]`)]
    const link = links.find(visible)
    check(link, 'Visible navigation link missing for ' + path)
    link.click()
    await waitFor(path, () => win.location.pathname === path && visible(q(page)))
  }

  // Convert managed responses after the real fetch: the network only ever
  // carries the fixture's 200s, the ledger records every original request,
  // and nothing else — including the SSE stream — is touched.
  const fetchFromFrame = win.fetch.bind(win)
  win.fetch = async (input, init) => {
    const url = new URL(String(input), win.location.origin)
    const method = init?.method ?? 'GET'
    const response = await fetchFromFrame(input, init)
    const managed = Number(response.headers.get('X-QA-Managed-Status'))
    const matches =
      url.origin === win.location.origin &&
      !url.search &&
      response.status === 200 &&
      ((url.pathname === '/api/v1/tasks/input' && method === 'GET' && managed === 503) ||
        (url.pathname === '/api/v1/node/config' && method === 'PUT' && managed === 500))
    if (!matches) return response
    const body = await response.text()
    shim.converted.push({ path: url.pathname, status: managed })
    return new win.Response(body, {
      status: managed,
      headers: { 'Content-Type': 'application/json' },
    })
  }
  await waitFor('login form or signed-in console', () => visible(q('auth-password')) || visible(q('tasks-page')))
  if (q('auth-password')) {
    fill('auth-username', FIXTURE_USERNAME)
    fill('auth-password', FIXTURE_PASSWORD)
    await click('sign-in')
  }
  return { frame, doc, win, q, text, visible, click, fill, navigate }
}

/** The bounded, redacted, single-line cause every surface must show. */
function checkCause(ui, where) {
  const messages = [...ui.doc.querySelectorAll(testId('attention-recovery-message'))]
  check(messages.length === 1, where + ': expected one failure message for input, got ' + messages.length)
  const cause = messages[0].textContent ?? ''
  check(cause.includes('Recovering the missing prompt for task input'), where + ': missing phase: ' + cause)
  check(cause.includes('HTTP 503'), where + ': missing HTTP status: ' + cause)
  check(cause.includes('fixture detail temporarily unavailable'), where + ': missing cause: ' + cause)
  check(cause.includes('***'), where + ': missing redaction marker: ' + cause)
  check(!cause.includes(REDACTION_PROBE), where + ': leaked the fixture credential: ' + cause)
  check(cause.length <= 280 && !/\r|\n/.test(cause), where + ': not a bounded single line: ' + cause)
}

// --- F4: seeded missing prompt, exactly three fixture-injected 503s -------
async function tasksFailure(ui) {
  const { q, text, visible } = ui
  await waitFor(
    'initial task board and live status',
    () => visible(q('tasks-board')) && q('stream-status')?.dataset.state === 'live',
  )
  await waitFor('three injected failures rendered the notice', () => visible(q('attention-recovery')))
  await waitForState('failed and settled reads audited', (snapshot) =>
    countPath(snapshot, '/api/v1/tasks/input') === 3 &&
    countPath(snapshot, '/api/v1/tasks/merge') >= 1 &&
    countPath(snapshot, '/api/v1/tasks/reconcile') >= 1
      ? snapshot
      : null,
  )
  checkCause(ui, 'tasks')
  const retry = q('attention-recovery-retry')
  check(retry && !retry.disabled, 'retry action must be offered while idle')
  check(retry.textContent.trim() === 'Retry missing prompts', 'unexpected retry label')
  check(
    queueStates(ui).join(',') === 'needs_input,ready_to_merge,reconcile',
    'attention rows lost during the failures: ' + queueStates(ui).join(','),
  )
  for (const id of ['input', 'merge', 'reconcile']) check(!hasPrompt(ui, id), 'prompt invented for ' + id)
  check(text('task-item-build', q('tasks-board'))?.includes('Compile console'), 'board rows lost during the failures')
  check(q('stream-status')?.dataset.state === 'live', 'stream left live during the failures')
  const settled = await state()
  check(listGets(settled) === 1, 'the failing recovery refreshed the task list')
  check(writes(settled).length === 0, 'the failing recovery issued a write')
}

async function attentionFailure(ui) {
  const { q, visible, navigate } = ui
  const before = await state()
  await navigate('/attention', 'attention-page')
  await waitFor('notice rendered on the attention page', () => visible(q('attention-recovery')))
  checkCause(ui, 'attention')
  check(
    queueStates(ui).join(',') === 'needs_input,ready_to_merge,reconcile',
    'attention page rows lost: ' + queueStates(ui).join(','),
  )
  check(visible(q('attention-recovery-retry')), 'attention page lost the retry action')
  check(q('stream-status')?.dataset.state === 'live', 'stream left live on the attention page')
  const after = await state()
  check(
    after.requests.slice(before.requests.length).every(({ method }) => method === 'GET'),
    'the attention navigation issued a write',
  )
  check(listGets(after) === 1, 'the attention navigation refreshed the task list')
}

// --- F4: in-place retry parked on the fixture gate, released in place -----
async function inPlaceRetry(ui) {
  const { q, click, navigate } = ui
  const docBefore = ui.frame.contentDocument
  await post('/qa/m2/gate', { detail: true })
  const before = await state()
  await click('attention-recovery-retry')
  await waitForState('the retry GET parked on the fixture', (snapshot) =>
    pendingEquals(snapshot, ['/api/v1/tasks/input']) ? snapshot : null,
  )
  const parked = await state()
  const delta = parked.requests.slice(before.requests.length)
  check(
    delta.length === 1 && delta[0].method === 'GET' && delta[0].path === '/api/v1/tasks/input',
    'the retry reached the fixture unexpectedly: ' + JSON.stringify(delta),
  )
  const held = q('attention-recovery-retry')
  check(held.disabled, 'retry must be disabled while the attempt is parked')
  check(held.getAttribute('aria-busy') === 'true', 'parked retry did not announce busy')
  check(held.textContent.trim() === 'Retrying missing prompts…', 'parked retry label changed')
  // A disabled button must swallow the probe click: no second pass, no request.
  held.click()
  await sleep(150)
  const probed = await state()
  check(probed.requests.length === parked.requests.length, 'the probe click issued a duplicate retry')
  check(pendingEquals(probed, ['/api/v1/tasks/input']), 'the probe click changed the parked reads')
  await post('/qa/m2/release', { target: 'detail' })
  await waitFor(
    'recovered prompt on the attention page',
    () => promptText(ui, 'input') === 'Needs input: ' + f45.prompt,
  )
  check(!q('attention-recovery'), 'notice stuck after recovery')
  check(!q('attention-recovery-retry'), 'retry action stuck after recovery')
  const settled = await state()
  check(settled.requests.length === parked.requests.length, 'the release issued extra requests')
  check(
    countPath(settled, '/api/v1/tasks/input') === 4,
    'expected the exact 3 failed + 1 released input ledger: ' + countPath(settled, '/api/v1/tasks/input'),
  )
  check(listGets(settled) === 1, 'the retry refreshed the task list')
  check(ui.frame.contentDocument === docBefore, 'the recovery replaced the iframe document')
  check(ui.win.location.pathname === '/attention', 'the recovery changed the route')
  await navigate('/tasks', 'tasks-page')
  check(promptText(ui, 'input') === 'Needs input: ' + f45.prompt, 'tasks page lost the recovered prompt')
  check(!q('attention-recovery'), 'tasks page kept the stale notice')
  check(q('stream-status')?.dataset.state === 'live', 'stream left live after recovery')
}

// --- F5: held capacity PUT, 500 lands on Stats, explicit checks -----------
async function capacityHeld(ui) {
  const { q, text, fill, click, navigate } = ui
  await navigate('/settings', 'settings-page')
  await waitFor('capacity editor loaded', () => q('node-capacity-input')?.value === '3')
  await post('/qa/m2/gate', { nodeWrite: true })
  const before = await state()
  fill('node-capacity-input', '7')
  await click('node-capacity-save')
  const parked = await waitForState('capacity PUT parked', (snapshot) =>
    snapshot.pendingNodeWrites === 1 ? snapshot : null,
  )
  const puts = parked.requests.slice(before.requests.length).filter(({ method }) => method === 'PUT')
  check(puts.length === 1, 'expected exactly one parked PUT: ' + JSON.stringify(puts))
  const [put] = puts
  check(
    put.path === '/api/v1/node/config' && put.body?.max_concurrent_tasks === 7,
    'unexpected parked write: ' + JSON.stringify(put),
  )
  check(hasSession(put), 'parked PUT lacked the session cookie')
  check(put.ifMatch === null, 'capacity PUT must not carry If-Match')
  check(UUID_V4.test(put.idempotencyKey), 'unexpected Idempotency-Key shape: ' + put.idempotencyKey)
  f45.putKey = put.idempotencyKey
  check(q('node-capacity-save').disabled, 'save stayed enabled while the PUT was in flight')
  check(q('node-capacity-save').textContent.includes('Saving'), 'save label did not announce saving')
  check(q('node-capacity-input').disabled, 'capacity input stayed editable while the PUT was in flight')
  await navigate('/stats', 'stats-page')
  await waitFor('stats render while the PUT is parked', () => text('stats-tokens-total') === '120')
  await post('/qa/m2/release', { target: 'nodeWrite' })
  await waitForState('fixture committed the held write', (snapshot) =>
    snapshot.capacity === 7 && snapshot.pendingNodeWrites === 0 ? snapshot : null,
  )
  await waitFor('managed 500 converted in-page', () =>
    shim.converted.some(({ path, status }) => path === '/api/v1/node/config' && status === 500),
  )
  check(ui.win.location.pathname === '/stats', 'the 500 did not arrive while still on Stats')
  check(writes(await state()).length === 1, 'navigation while parked issued a write')
}

async function capacityFailure(ui) {
  const { q, text, navigate } = ui
  await navigate('/settings', 'settings-page')
  await waitFor('failure notice rendered after return', () =>
    text('node-capacity-result')?.includes('fixture capacity storage failure'),
  )
  const notice = text('node-capacity-result')
  check(notice.includes('HTTP 500'), 'notice lost the HTTP status: ' + notice)
  check(notice.includes('***'), 'notice lost the redaction marker: ' + notice)
  check(!notice.includes(REDACTION_PROBE), 'notice leaked the fixture credential: ' + notice)
  check(notice.includes('The save outcome is uncertain.'), 'notice lost the uncertain guidance: ' + notice)
  check(notice.length <= 280 && !/\r|\n/.test(notice), 'notice is not a bounded single line: ' + notice)
  check(q('node-capacity-input').value === '7', 'draft lost across navigation')
  check(q('node-capacity-save').disabled, 'save must stay disabled while the outcome is unresolved')
  const checkButton = q('node-capacity-check')
  check(checkButton && !checkButton.disabled, 'explicit check action missing or disabled')
  check(!q('node-capacity-readback'), 'readback rendered before any check')
  check(writes(await state()).length === 1, 'a second capacity PUT appeared')
}

async function checkOnce(ui, expectDraining) {
  const { q, text, click } = ui
  const before = await state()
  await click('node-capacity-check')
  await waitFor(expectDraining ? 'draining readback' : 'matching readback', () =>
    text('node-capacity-readback')?.includes(expectDraining ? 'draining' : 'matches the submitted value'),
  )
  const readback = text('node-capacity-readback')
  if (expectDraining) {
    check(readback.includes('effective capacity is 0'), 'draining readback lost the zero-capacity cause: ' + readback)
    check(q('node-capacity-save').disabled, 'draining check must keep the save locked')
  } else {
    check(readback.includes('7'), 'matching readback lost the observed capacity: ' + readback)
    check(!q('node-capacity-save').disabled, 'save must unlock after the observed match')
    check(q('node-capacity-input').value === '7' && !q('node-capacity-input').disabled, 'draft lost after the match')
  }
  check(q('node-capacity-input').value === '7', 'the check lost the draft')
  check(text('node-capacity-result')?.includes('HTTP 500'), 'write diagnostic lost during the check')
  const after = await state()
  const delta = after.requests.slice(before.requests.length)
  check(
    delta.length === 1 && delta[0].method === 'GET' && delta[0].path === '/api/v1/node/info',
    'the check issued unexpected requests: ' + JSON.stringify(delta),
  )
  check(hasSession(delta[0]), 'the check GET lacked the session cookie')
  check(writes(after).length === 1, 'the check issued a second PUT')
}

async function drainingCheck(ui) {
  await post('/qa/m2/drain', { on: true })
  await checkOnce(ui, true)
}

async function undrainedCheck(ui) {
  await post('/qa/m2/drain', { on: false })
  await checkOnce(ui, false)
}

// --- Final audit: the entire scenario ledger ------------------------------
async function requestAudit() {
  check(
    JSON.stringify(shim.converted) ===
      JSON.stringify([
        ...Array.from({ length: 3 }, () => ({ path: '/api/v1/tasks/input', status: 503 })),
        { path: '/api/v1/node/config', status: 500 },
      ]),
    'Unexpected managed responses: ' + JSON.stringify(shim.converted),
  )
  const snapshot = await state()
  const { requests } = snapshot
  const actual = writes(snapshot)
  const rendered = actual.map(({ method, path, body, ifMatch }) => [method, path, body, ifMatch])
  check(
    JSON.stringify(rendered) === JSON.stringify([['PUT', '/api/v1/node/config', { max_concurrent_tasks: 7 }, null]]),
    'Unexpected write ledger: ' + JSON.stringify(rendered),
  )
  check(actual[0].idempotencyKey === f45.putKey, 'the capacity PUT was retried or its key changed')
  check(requests.every(hasSession), 'Unexpected request authentication')
  const reads = requests.filter(({ method }) => method === 'GET')
  const allowed = [
    '/api/v1/node/info',
    '/api/v1/events/stream',
    '/api/v1/tasks',
    '/api/v1/tasks/input',
    '/api/v1/tasks/merge',
    '/api/v1/tasks/reconcile',
    '/api/v1/stats?range=7d',
    repoPath,
  ]
  check(
    reads.every(
      ({ path, idempotencyKey, ifMatch }) => allowed.includes(path) && idempotencyKey === null && ifMatch === null,
    ),
    'Unexpected daemon read path or headers',
  )
  const counts = Object.fromEntries(allowed.map((path) => [path, countPath(snapshot, path)]))
  // Login verify + the one refresh after the uncertain 500 + the two checks.
  const expected = {
    '/api/v1/node/info': 4,
    '/api/v1/events/stream': 1,
    '/api/v1/tasks': 1,
    '/api/v1/tasks/input': 4, // the three 503s + the released retry
    '/api/v1/tasks/merge': 1,
    '/api/v1/tasks/reconcile': 1,
    '/api/v1/stats?range=7d': 1,
    [repoPath]: 1, // the editor cache skips the second Settings mount
  }
  const actualCounts = JSON.stringify(counts)
  check(
    actualCounts === JSON.stringify(expected),
    'Unexpected read ledger counts: ' + actualCounts + ' expected ' + JSON.stringify(expected),
  )
  const streams = reads.filter(({ path }) => path === '/api/v1/events/stream')
  check(streams[0].lastEventId === null, 'the stream resume carried a cursor: ' + streams[0].lastEventId)
  check(
    requests.filter(({ path }) => path !== '/api/v1/events/stream').every(({ lastEventId }) => lastEventId === null),
    'A non-stream request carried Last-Event-ID',
  )
  check(snapshot.streams === 1, 'stream connections: ' + snapshot.streams)
  check(snapshot.draining === false && snapshot.capacity === 7, 'fixture end state drifted')
}

async function run() {
  const reserved = await post('/qa/m2/attention', { task: 'input', status: 'open', prompt: f45.prompt, emit: false })
  check(reserved.attention.status === 'open', 'seed attention not open')
  await post('/qa/m2/detail503', { task: 'input', count: 3 })

  const ui = await openConsole(390)
  await verify('tasks failure', () => tasksFailure(ui))
  await verify('attention failure', () => attentionFailure(ui))
  await verify('in-place retry', () => inPlaceRetry(ui))
  await verify('capacity save held', () => capacityHeld(ui))
  await verify('capacity failure notice', () => capacityFailure(ui))
  await verify('draining check', () => drainingCheck(ui))
  await verify('recovery check', () => undrainedCheck(ui))
  await verify('request audit', () => requestAudit())
}

document.querySelector('#run').addEventListener('click', (event) => {
  event.currentTarget.disabled = true
  void run().catch((error) => {
    const output = document.createElement('output')
    output.dataset.failed = ''
    output.textContent = error.message
    document.querySelector('#results').append(output)
  })
})
