// Browser QA harness for the task detail route (/tasks/:id).
//
// Loads the BUILT authenticated console in three real-viewpoint iframes
// (390 / 360 / 1280) against the loopback fixture in ./server.mjs and its
// committed fixture state in ./task-detail-fixture.mjs. Every button runs a
// self-contained assertion group and publishes a "… ok" status string that
// the scenario asserts verbatim (grouped statuses, like harness-shell).
import { MISSING_TASK_ID, REPLY_TEXT, SOAK_RUN_LINES, TASK_ID, TOKEN, TOKEN_KEY } from './task-detail-fixture.mjs'

// The console's run-log page size (run-log-api.ts PAGE_SIZE): every log page
// fetch is offset=N&limit=200, so the committed soak run spans exactly
// SOAK_RUN_LINES / LOG_PAGE_SIZE pages.
const LOG_PAGE_SIZE = 200
const LAST_SOAK_PAGE_OFFSET = SOAK_RUN_LINES - LOG_PAGE_SIZE
// Detail text of the progress line the fixture appends per /qa/emit progress.
const APPENDED_PROGRESS_TEXT = 'Streaming output appended after run progress.'

const $ = (id) => document.getElementById(id)
const FRAME_390 = $('frame-390')
const FRAME_360 = $('frame-360')
const FRAME_DESK = $('frame-desk')
const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

function mark(id, ok, text) {
  const el = $(id)
  el.textContent = text
  el.className = ok ? 'ok' : 'fail'
  $('detail').textContent = (ok ? '' : text + '\n') + $('detail').textContent
}

function waitFor(poll, predicate, timeoutMs = 8000) {
  return new Promise((resolvePromise, rejectPromise) => {
    const deadline = performance.now() + timeoutMs
    const tick = async () => {
      let observed
      try {
        observed = await poll()
      } catch {
        observed = null
      }
      if (predicate(observed)) {
        resolvePromise(observed)
        return
      }
      if (performance.now() > deadline) {
        rejectPromise(new Error('timeout waiting for ' + (poll.name || 'condition')))
        return
      }
      setTimeout(tick, 100)
    }
    void tick()
  })
}

const doc = (frame) => frame.contentDocument
const win = (frame) => frame.contentWindow
const q = (frame, selector) => doc(frame)?.querySelector(selector)
const qa = (frame, selector) => [...(doc(frame)?.querySelectorAll(selector) ?? [])]
const textOf = (frame, selector) => q(frame, selector)?.textContent ?? ''

/**
 * In-page router navigation: the frames open their SSE stream at boot, so a
 * hard navigation would abort the fetch mid-flight and pollute the QA report
 * with net::ERR_ABORTED console errors. pushState + popstate moves the
 * mounted router instead.
 */
function pushRoute(frame, path) {
  const W = win(frame)
  const current = W.history.state
  const idx = current && typeof current.idx === 'number' ? current.idx + 1 : 1
  W.history.pushState({ ...current, usr: null, key: 'qa-' + idx, idx }, '', path)
  W.dispatchEvent(new W.PopStateEvent('popstate', { state: W.history.state }))
}

async function waitForPage(frame) {
  await waitFor(() => q(frame, '[data-testid="task-detail-page"]'), Boolean)
}

/**
 * Selective in-page fetch wrapper: only the missing-task GETs are answered
 * from the page (a real 404 network response would be reported by the QA
 * driver as a console error). Everything else stays a real network call so
 * the wire assertions keep observing the server.
 */
function installMissingTaskWrapper(frame) {
  const W = win(frame)
  if (W.__qaMissingTaskWrapper) return
  const originalFetch = W.fetch.bind(W)
  const wrapped = (input, init) => {
    const url = new URL(String(input), W.location.origin)
    if (url.pathname.startsWith(`/api/v1/tasks/${MISSING_TASK_ID}`)) {
      return Promise.resolve(
        new W.Response(JSON.stringify({ error: { code: 'not_found', message: 'task not found' } }), {
          status: 404,
          headers: { 'Content-Type': 'application/json; charset=utf-8' },
        }),
      )
    }
    return originalFetch(input, init)
  }
  W.__qaMissingTaskWrapper = true
  W.fetch = wrapped
}

async function requests() {
  return (await fetch('/qa/requests').then((res) => res.json())).requests
}

function countMatching(entries, predicate) {
  return entries.filter(predicate).length
}

function typeInto(frame, selector, value) {
  const input = q(frame, selector)
  if (!input) throw new Error('missing input ' + selector)
  const W = win(frame)
  const proto = input.tagName === 'TEXTAREA' ? W.HTMLTextAreaElement : W.HTMLInputElement
  const setter = Object.getOwnPropertyDescriptor(proto.prototype, 'value').set
  setter.call(input, value)
  input.dispatchEvent(new W.Event('input', { bubbles: true }))
}

function selectOption(frame, selector, value) {
  const select = q(frame, selector)
  if (!select) throw new Error('missing select ' + selector)
  const W = win(frame)
  const setter = Object.getOwnPropertyDescriptor(W.HTMLSelectElement.prototype, 'value').set
  setter.call(select, value)
  select.dispatchEvent(new W.Event('change', { bubbles: true }))
}

function clickIn(frame, selector) {
  const el = q(frame, selector)
  if (!el) throw new Error('missing element ' + selector)
  el.click()
}

function buttonByText(frame, text) {
  return qa(frame, 'button').find((button) => button.textContent === text)
}

async function emit(kind, runId) {
  const query = runId === undefined ? 'kind=' + kind : `kind=${kind}&task_id=${TASK_ID}&run_id=${runId}`
  return fetch('/qa/emit?' + query).then((res) => res.json())
}

// --- Boot: every frame reaches the login gate ------------------------------
const frames = [FRAME_390, FRAME_360, FRAME_DESK]
void waitFor(() => frames.every((frame) => q(frame, '[data-testid="login-gate"]')), Boolean)
  .then(() => {
    $('harness-ready').textContent = 'ready'
  })
  .catch((error) => {
    $('harness-ready').textContent = error.message
  })

// --- Login + session mirroring (same pattern as harness-shell) -------------
async function flowLogin() {
  try {
    await waitFor(() => q(FRAME_390, '[data-testid="token-input"]'), Boolean)
    typeInto(FRAME_390, '[data-testid="token-input"]', TOKEN)
    clickIn(FRAME_390, '[data-testid="sign-in"]')
    await waitFor(() => q(FRAME_390, '[data-testid="logout-mobile"]'), Boolean)
    if (win(FRAME_390).localStorage.getItem(TOKEN_KEY) !== TOKEN) throw new Error('session was not stored')
    for (const id of ['frame-360', 'frame-desk']) {
      const frame = $(id)
      if (!q(frame, '[data-testid="task-detail-page"]') && q(frame, '[data-testid="login-gate"]')) {
        // The frames boot straight onto /tasks/<TASK_ID>; pre-login they only
        // show the gate, so this reload happens before any stream exists.
        const reloaded = new Promise((resolvePromise) => frame.addEventListener('load', resolvePromise, { once: true }))
        win(frame).location.reload()
        await reloaded
      }
    }
    await waitFor(
      () => q(FRAME_360, '[data-testid="task-detail-page"]') && q(FRAME_DESK, '[data-testid="task-detail-page"]'),
      Boolean,
    )
    mark('auth-status', true, 'logged in')
  } catch (error) {
    mark('auth-status', false, 'login FAIL: ' + error.message)
  }
}

// --- Direct authenticated /tasks/:id renders the detail page ---------------
async function flowDetail() {
  try {
    pushRoute(FRAME_390, '/tasks/' + TASK_ID)
    await waitForPage(FRAME_390)
    const checks = [
      [
        textOf(FRAME_390, '[data-testid="task-detail-page"] h1').includes('Fixture: implement the task detail route'),
        'title',
      ],
      [q(FRAME_390, '[data-testid="task-state-badge"]')?.getAttribute('data-state') === 'needs_input', 'state badge'],
      [textOf(FRAME_390, '[data-testid="task-revision"]') === 'rev 11', 'revision 11'],
      [q(FRAME_390, '[data-testid="back-link"]')?.getAttribute('href') === '/tasks', 'back link'],
      [q(FRAME_390, '[data-testid="stream-status"]') !== null, 'stream pill (connection feedback)'],
      [q(FRAME_390, '[data-testid="bottom-tabs"]') === null, 'no bottom tabs'],
      [
        textOf(FRAME_390, '[data-testid="attention-card"]').includes('Where should the lazy detail chunk load from?'),
        'attention prompt',
      ],
      [q(FRAME_390, '[data-testid="run-select"]')?.value === '20', 'newest run preselected'],
    ]
    const problems = checks.filter(([ok]) => !ok).map(([, label]) => label)
    if (problems.length > 0) throw new Error('problems: ' + problems.join(', '))
    mark('m-detail', true, 'detail ok')
  } catch (error) {
    mark('m-detail', false, 'detail FAIL: ' + error.message)
  }
}

// --- Default task GET error in the initial view -----------------------------
async function flowError() {
  try {
    installMissingTaskWrapper(FRAME_390)
    pushRoute(FRAME_390, '/tasks/' + MISSING_TASK_ID)
    await waitFor(() => q(FRAME_390, '[data-testid="task-error"]'), Boolean)
    const text = textOf(FRAME_390, '[data-testid="task-error"]')
    const ok =
      q(FRAME_390, '[data-testid="task-retry"]') !== null &&
      text.includes('HTTP 404') &&
      text.includes('not_found') &&
      q(FRAME_390, '[data-testid="task-detail-page"]') !== null
    if (!ok) throw new Error('error view incomplete: ' + text)
    mark('m-error', true, 'task GET error ok')
    // Back to the fixture task for the following groups.
    pushRoute(FRAME_390, '/tasks/' + TASK_ID)
    await waitForPage(FRAME_390)
  } catch (error) {
    mark('m-error', false, 'task GET error FAIL: ' + error.message)
  }
}

// --- Mobile fullscreen layout (390 + 360): no bottom nav/padding, tabs ------
function mobileLayoutReport(frame) {
  const d = doc(frame)
  const de = d.documentElement
  const problems = []
  if (q(frame, '[data-testid="bottom-tabs"]') !== null) problems.push('bottom tabs still rendered')
  const main = d.querySelector('main')
  if (!main || win(frame).getComputedStyle(main).paddingBottom !== '0px') problems.push('main bottom padding not zero')
  if (de.scrollWidth !== de.clientWidth) problems.push(`horizontal overflow (${de.scrollWidth} > ${de.clientWidth})`)
  const tabs = qa(frame, '[data-testid="task-tabs"] [role="tab"]').map((tab) => tab.textContent)
  const expected = ['Logs & trace', 'Actors & mailbox', 'Controls & details']
  if (tabs.length !== 3 || expected.some((label, index) => tabs[index] !== label)) {
    problems.push('tabs ' + JSON.stringify(tabs))
  }
  if (q(frame, '[data-testid="back-link"]') === null) problems.push('missing back link')
  if (q(frame, '[data-testid="stream-status"]') === null) problems.push('missing stream pill')
  return problems
}

async function flowLayout() {
  try {
    const problems390 = mobileLayoutReport(FRAME_390)
    await waitForPage(FRAME_360)
    const problems360 = mobileLayoutReport(FRAME_360)
    const problems = [...problems390, ...problems360]
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-layout', true, 'mobile layout ok')
  } catch (error) {
    mark('m-layout', false, 'mobile layout FAIL: ' + error.message)
  }
}

// --- 360px keyboard tabs: roving tabindex, each tab opens its panel ---------
async function flowTabs() {
  try {
    const problems = []
    // Initial roving state: the details tab is selected and the only one in
    // the tab order; the others are reachable via the arrow-key roving order.
    for (const id of ['logs', 'actors', 'controls']) {
      const tab = q(FRAME_360, `[data-testid="tab-${id}"]`)
      if (!tab) {
        problems.push('missing tab-' + id)
        continue
      }
      const selected = tab.getAttribute('aria-selected') === 'true'
      if ((id === 'controls') !== selected)
        problems.push('initial tab-' + id + ' aria-selected ' + tab.getAttribute('aria-selected'))
      if ((id === 'controls' ? '0' : '-1') !== tab.getAttribute('tabindex')) {
        problems.push('initial tab-' + id + ' tabindex ' + tab.getAttribute('tabindex'))
      }
    }
    for (const id of ['logs', 'actors', 'controls']) {
      const tab = q(FRAME_360, `[data-testid="tab-${id}"]`)
      tab.focus()
      if (doc(FRAME_360).activeElement !== tab) problems.push('tab-' + id + ' not keyboard focusable')
      clickIn(FRAME_360, `[data-testid="tab-${id}"]`)
      await waitFor(() => q(FRAME_360, `[data-testid="tab-${id}"]`)?.getAttribute('aria-selected') === 'true', Boolean)
      if (q(FRAME_360, `[data-testid="tab-${id}"]`)?.getAttribute('tabindex') !== '0') {
        problems.push('tab-' + id + ' tabindex not roved')
      }
      const panel = q(FRAME_360, id === 'controls' ? '[data-testid="panel-details"]' : `[data-testid="panel-${id}"]`)
      if (!panel || panel.getAttribute('data-offscreen') === 'true' || panel.classList.contains('hidden')) {
        problems.push('tab-' + id + ' did not open its panel')
      }
    }
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-tabs', true, '360 tabs ok')
  } catch (error) {
    mark('m-tabs', false, '360 tabs FAIL: ' + error.message)
  }
}

// --- Trace / NDJSON / Prompt views on real fixture-backed logs --------------
async function flowLogs() {
  try {
    clickIn(FRAME_390, '[data-testid="tab-logs"]')
    await waitFor(() => q(FRAME_390, '[data-testid="panel-logs"]')?.getAttribute('data-offscreen') === 'false', Boolean)
    await waitFor(() => qa(FRAME_390, '[data-testid="run-log-row"]').length > 0, Boolean)
    const traceText = textOf(FRAME_390, '[data-testid="run-log-panel"]')
    const problems = []
    if (!traceText.includes('Reviewing the diff against the issue contract.')) problems.push('trace message missing')
    if (!traceText.includes('docs/design/browser-qa.md')) problems.push('trace file read missing')

    buttonByText(FRAME_390, 'NDJSON').click()
    await waitFor(() => textOf(FRAME_390, '[data-testid="run-log-scroll"]').includes('"type":"message"'), Boolean)
    if (!textOf(FRAME_390, '[data-testid="run-log-scroll"]').includes('"tokens_in":400'))
      problems.push('ndjson raw line missing')

    buttonByText(FRAME_390, 'Prompt').click()
    await waitFor(() => q(FRAME_390, '[data-testid="run-log-prompt"]'), Boolean)
    await waitFor(() => q(FRAME_390, '[data-testid="run-log-prompt"] h1') !== null, Boolean)
    const promptText = textOf(FRAME_390, '[data-testid="run-log-prompt"]')
    if (!promptText.includes('Prompt for run 20')) problems.push('prompt heading missing')
    const recorded = await requests()
    if (!recorded.some((entry) => entry.path.includes(`/runs/20/logs?prompt=true`)))
      problems.push('prompt fetch missing')

    buttonByText(FRAME_390, 'Trace').click()
    await waitFor(() => qa(FRAME_390, '[data-testid="run-log-row"]').length > 0, Boolean)
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-logs', true, 'log views ok')
  } catch (error) {
    mark('m-logs', false, 'log views FAIL: ' + error.message)
  }
}

// --- Main SSE: cursor-based append, unrelated ignore, finish refresh, resume -
const isLogFetch = (entry) => entry.path.startsWith(`/api/v1/tasks/${TASK_ID}/runs/`) && entry.path.includes('/logs?')
const isDetailFetch = (entry) => entry.path === `/api/v1/tasks/${TASK_ID}` && entry.method === 'GET'
const isActorsFetch = (entry) => entry.path === `/api/v1/tasks/${TASK_ID}/actors` && entry.method === 'GET'
const isStreamFetch = (entry) => entry.path === '/api/v1/events/stream' && entry.method === 'GET'

async function flowStream() {
  try {
    const scroll = q(FRAME_390, '[data-testid="run-log-scroll"]')
    const rows = q(FRAME_390, '[data-testid="run-log-rows"]')
    const heightBefore = Number.parseFloat(rows?.style.height ?? '0')
    await fetch('/qa/reset')
    const baseline = await requests()
    const logsBefore = countMatching(baseline, isLogFetch)

    // progress: fixture appends line 6 → app fetches offset=5 (cursor-based).
    await emit('progress', 20)
    await waitFor(async () => {
      const entries = await requests()
      return entries.some((entry) => isLogFetch(entry) && entry.path.includes('/runs/20/logs?offset=5&limit=200'))
    }, Boolean)
    const afterProgress = await requests()
    if (
      !countMatching(
        afterProgress,
        (entry) => isLogFetch(entry) && entry.path.endsWith('/runs/20/logs?offset=5&limit=200'),
      )
    )
      throw new Error('no cursor append fetch offset=5')
    const heightAfter = await waitFor(
      () => {
        const current = Number.parseFloat(q(FRAME_390, '[data-testid="run-log-rows"]')?.style.height ?? '0')
        return current > heightBefore ? current : null
      },
      (value) => value !== null,
    )
    const pinned = scroll.scrollTop + scroll.clientHeight >= scroll.scrollHeight - 4
    if (!pinned) throw new Error('log not pinned to latest after append')

    // unrelated events must not refresh anything.
    const beforeUnrelated = await requests()
    const logsUnrelated = countMatching(beforeUnrelated, isLogFetch)
    const detailUnrelated = countMatching(beforeUnrelated, isDetailFetch)
    await emit('unrelated')
    await new Promise((resolvePromise) => setTimeout(resolvePromise, 1500))
    const afterUnrelated = await requests()
    if (countMatching(afterUnrelated, isLogFetch) !== logsUnrelated) throw new Error('unrelated event refreshed logs')
    if (countMatching(afterUnrelated, isDetailFetch) !== detailUnrelated)
      throw new Error('unrelated event refreshed detail')

    // finish: final cursor append + task/actor refreshes by payload.
    await emit('finish', 20)
    await waitFor(async () => {
      const entries = await requests()
      return entries.some((entry) => isLogFetch(entry) && entry.path.endsWith('/runs/20/logs?offset=6&limit=200'))
    }, Boolean)
    const afterFinish = await requests()
    const detailDelta = countMatching(afterFinish, isDetailFetch) - countMatching(beforeUnrelated, isDetailFetch)
    const actorsDelta = countMatching(afterFinish, isActorsFetch) - countMatching(beforeUnrelated, isActorsFetch)
    if (detailDelta < 1) throw new Error('run.finished did not refresh the task detail')
    if (actorsDelta < 1) throw new Error('run.finished did not refresh actors')

    // connection feedback + cursor resume after a forced transport drop.
    const streamsBefore = countMatching(await requests(), isStreamFetch)
    await emit('drop')
    await waitFor(async () => {
      const entries = await requests()
      const reconnects = entries.filter(isStreamFetch).slice(streamsBefore)
      return reconnects.length > 0 && reconnects.some((entry) => /^\d+$/.test(entry.lastEventId ?? ''))
    }, Boolean)
    await waitFor(
      () => q(FRAME_390, '[data-testid="stream-status"]')?.getAttribute('data-state') ?? null,
      (state) => state === 'live',
    )
    if (heightAfter <= heightBefore) throw new Error('virtualized rows did not grow')
    mark('m-stream', true, 'sse cursor ok')
  } catch (error) {
    mark('m-stream', false, 'sse FAIL: ' + error.message)
  }
}

// --- Actor click selects the actor's LATEST associated turn -----------------
async function flowActor() {
  try {
    const problems = []
    clickIn(FRAME_390, '[data-testid="tab-actors"]')
    await waitFor(
      () => q(FRAME_390, '[data-testid="panel-actors"]')?.getAttribute('data-offscreen') !== 'true',
      Boolean,
    )
    if (!textOf(FRAME_390, '[data-testid="actor-list"]').includes('2 turns')) problems.push('turn count missing')
    const turnButton = (runId) => q(FRAME_390, `[data-testid="actor-turn"][data-run-id="${runId}"]`)
    if (!turnButton(15) || !turnButton(9)) problems.push('individual turn buttons missing')
    const logsTab = () => q(FRAME_390, '[data-testid="tab-logs"]')

    // Latest associated run (highest shared run ID) from the ActorPanel.
    const beforeLatest = await requests()
    clickIn(FRAME_390, '[data-testid="actor-latest"]')
    await waitFor(() => q(FRAME_390, '[data-testid="run-select"]')?.value === '15', Boolean)
    if (doc(FRAME_390).activeElement !== logsTab()) problems.push('logs tab not focused after latest selection')
    if (logsTab()?.getAttribute('aria-selected') !== 'true') problems.push('logs tab not selected')
    await waitFor(
      async () => (await requests()).some((entry) => entry.path.includes('/runs/15/logs?offset=0')),
      Boolean,
    )
    if (
      countMatching(await requests(), (entry) => entry.path.includes('/runs/15/logs?')) ===
      countMatching(beforeLatest, (entry) => entry.path.includes('/runs/15/logs?'))
    ) {
      problems.push('latest selection did not fetch run 15 logs')
    }

    // Actual log content of the latest turn.
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="run-log-panel"]').includes('Wired the route to the lazy detail feature.'),
      Boolean,
    )
    // Its Markdown prompt.
    buttonByText(FRAME_390, 'Prompt').click()
    await waitFor(() => q(FRAME_390, '[data-testid="run-log-prompt"] h1') !== null, Boolean)
    if (!textOf(FRAME_390, '[data-testid="run-log-prompt"]').includes('Prompt for run 15')) {
      problems.push('run 15 prompt missing')
    }

    // An individual OLDER turn, also from within the ActorPanel.
    clickIn(FRAME_390, '[data-testid="tab-actors"]')
    await waitFor(
      () => q(FRAME_390, '[data-testid="panel-actors"]')?.getAttribute('data-offscreen') !== 'true',
      Boolean,
    )
    clickIn(FRAME_390, '[data-testid="actor-turn"][data-run-id="9"]')
    await waitFor(() => q(FRAME_390, '[data-testid="run-select"]')?.value === '9', Boolean)
    if (doc(FRAME_390).activeElement !== logsTab()) problems.push('logs tab not focused after turn selection')
    await waitFor(async () => (await requests()).some((entry) => entry.path.includes('/runs/9/logs?offset=0')), Boolean)
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="run-log-panel"]').includes('Implemented the page skeleton.'),
      Boolean,
    )
    buttonByText(FRAME_390, 'Prompt').click()
    await waitFor(() => q(FRAME_390, '[data-testid="run-log-prompt"] h1') !== null, Boolean)
    if (!textOf(FRAME_390, '[data-testid="run-log-prompt"]').includes('Prompt for run 9')) {
      problems.push('run 9 prompt missing')
    }
    // Pressed states: the individual turn is pressed, the latest button is not.
    if (turnButton(9)?.getAttribute('aria-pressed') !== 'true') problems.push('turn 9 not pressed')
    if (q(FRAME_390, '[data-testid="actor-latest"]')?.getAttribute('aria-pressed') !== 'false') {
      problems.push('latest button pressed while an older turn is selected')
    }
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-actor', true, 'actor selection ok')
  } catch (error) {
    mark('m-actor', false, 'actor FAIL: ' + error.message)
  }
}

// --- Legacy run selector reaches every individual turn ----------------------
async function flowSelect() {
  try {
    const options = qa(FRAME_390, '[data-testid="run-select"] option').map((option) => option.value)
    if (JSON.stringify(options) !== JSON.stringify(['3', '9', '15', '18', '20'])) {
      throw new Error('selector options ' + JSON.stringify(options))
    }
    // Selecting from inside the Logs panel must never steal focus from the
    // run selector itself.
    const select = q(FRAME_390, '[data-testid="run-select"]')
    select.focus()
    selectOption(FRAME_390, '[data-testid="run-select"]', '3')
    await waitFor(async () => {
      const entries = await requests()
      return entries.some((entry) => entry.path.includes('/runs/3/logs?offset=0'))
    }, Boolean)
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="run-log-panel"]').includes('Planned the task detail route'),
      Boolean,
    )
    if (doc(FRAME_390).activeElement !== select) throw new Error('run selector lost focus')
    mark('m-select', true, 'legacy selector ok')
  } catch (error) {
    mark('m-select', false, 'legacy selector FAIL: ' + error.message)
  }
}

// --- Legal write on the wire: headers, body, refresh after success ----------
async function flowWrite() {
  try {
    await fetch('/qa/reset')
    clickIn(FRAME_390, '[data-testid="tab-controls"]')
    await waitFor(() => q(FRAME_390, '[data-testid="action-reply"]'), Boolean)
    typeInto(FRAME_390, '[data-testid="action-text-reply"]', REPLY_TEXT)
    clickIn(FRAME_390, '[data-testid="action-reply"]')
    await waitFor(async () => {
      const entries = await requests()
      return entries.some((entry) => entry.method === 'POST' && entry.path === `/api/v1/tasks/${TASK_ID}/reply`)
    }, Boolean)
    const entries = await requests()
    const post = entries.find((entry) => entry.method === 'POST' && entry.path === `/api/v1/tasks/${TASK_ID}/reply`)
    const problems = []
    if (post.authorization !== 'Bearer ' + TOKEN) problems.push('bearer header')
    if (!post.contentType.startsWith('application/json')) problems.push('content-type')
    if (!UUID_PATTERN.test(post.idempotencyKey ?? '')) problems.push('idempotency key')
    const body = JSON.parse(post.body)
    const expected = { attention_id: 42, revision: 11, text: REPLY_TEXT }
    if (JSON.stringify(body) !== JSON.stringify(expected)) problems.push('body ' + post.body)
    await waitFor(() => textOf(FRAME_390, '[data-testid="task-revision"]') === 'rev 12', Boolean)
    await waitFor(() => textOf(FRAME_390, '[data-testid="controls-state"]') === 'Running', Boolean)
    if (q(FRAME_390, '[data-testid="action-steer"]') === null) problems.push('running controls missing')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-write', true, 'legal write ok')
  } catch (error) {
    mark('m-write', false, 'write FAIL: ' + error.message)
  }
}

// --- Virtualized log: bounded DOM rows, pinned appends, stable history ------
async function flowVirtual() {
  try {
    await waitForPage(FRAME_DESK)
    await waitFor(() => qa(FRAME_DESK, '[data-testid="run-log-row"]').length > 0, Boolean)
    const scrollEl = () => q(FRAME_DESK, '[data-testid="run-log-scroll"]')
    const rowsHeight = () => Number.parseFloat(q(FRAME_DESK, '[data-testid="run-log-rows"]')?.style.height ?? '0')
    const isPinned = () => {
      const el = scrollEl()
      return el.scrollTop + el.clientHeight >= el.scrollHeight - 4
    }
    const rowVisible = (index, text) =>
      qa(FRAME_DESK, '[data-testid="run-log-row"]').some(
        (row) => row.getAttribute('data-index') === String(index) && row.textContent.includes(text),
      )

    // The committed 10,000-entry soak run arrives via the legacy selector and
    // spans fifty 200-line NDJSON pages (offsets 0 → 200 → … → 9800).
    selectOption(FRAME_DESK, '[data-testid="run-select"]', '18')
    await waitFor(
      async () =>
        (await requests()).some((entry) => entry.path.includes(`/runs/18/logs?offset=${LAST_SOAK_PAGE_OFFSET}`)),
      Boolean,
    )
    await waitFor(
      () =>
        textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes(
          `Soak output line ${SOAK_RUN_LINES} of ${SOAK_RUN_LINES}.`,
        ),
      Boolean,
    )
    // Final historical cursor: the initial load fetched exactly the fifty
    // full pages, in order (offsets 0 → 200 → … → 9800) and never paged past
    // the committed tail.
    const historicalSoakOffsets = [
      ...new Set(
        (await requests())
          .filter((entry) => entry.path.includes('/runs/18/logs?') && entry.path.includes('offset='))
          .map((entry) => Number(/offset=(\d+)/.exec(entry.path)?.[1] ?? -1)),
      ),
    ]
    const expectedPages = Array.from({ length: SOAK_RUN_LINES / LOG_PAGE_SIZE }, (_, page) => page * LOG_PAGE_SIZE)
    if (JSON.stringify(historicalSoakOffsets) !== JSON.stringify(expectedPages)) {
      throw new Error('historical offsets ' + JSON.stringify(historicalSoakOffsets))
    }
    // Virtualization keeps the DOM bounded even with 10,000 logical rows.
    const domRows = qa(FRAME_DESK, '[data-testid="run-log-row"]').length
    if (domRows < 1 || domRows > 60) throw new Error('unbounded row DOM count: ' + domRows)
    await waitFor(isPinned, Boolean)

    // Pinned append: a progress event grows the log and the view stays at
    // end. The append fetch must start exactly at the final historical
    // cursor (offset = 10,000): history ended precisely at the committed tail.
    const heightBefore = rowsHeight()
    await emit('progress', 18)
    await waitFor(
      async () =>
        (await requests()).some((entry) =>
          entry.path.endsWith(`/runs/18/logs?offset=${SOAK_RUN_LINES}&limit=${LOG_PAGE_SIZE}`),
        ),
      Boolean,
    )
    await waitFor(() => rowsHeight() > heightBefore, Boolean)
    await waitFor(isPinned, Boolean)
    // Back at the pinned tail the appended row itself is rendered: virtual
    // row index SOAK_RUN_LINES carries the appended progress line.
    await waitFor(() => rowVisible(SOAK_RUN_LINES, APPENDED_PROGRESS_TEXT), Boolean)

    // Reading history mid-log: an append must not move the reading position.
    // The virtualizer end-anchors rows, so it compensates scrollTop by the
    // appended row's own size — the assertion is that the CONTENT a user is
    // reading stays at the same viewport position (and the view does not
    // jump to the end or the top).
    const W = win(FRAME_DESK)
    const el = scrollEl()
    el.scrollTop = Math.floor((el.scrollHeight - el.clientHeight) / 2)
    el.dispatchEvent(new W.Event('scroll', { bubbles: false }))
    const panelTop = q(FRAME_DESK, '[data-testid="panel-logs"]').getBoundingClientRect().top
    // Viewport rows are still being measured right after the scroll, so the
    // baseline must come from a row whose index and position hold steady.
    let previousSample = null
    const anchor = await waitFor(() => {
      const viewport = scrollEl().getBoundingClientRect()
      const first = qa(FRAME_DESK, '[data-testid="run-log-row"]')
        .map((row) => ({ index: row.getAttribute('data-index'), top: Math.round(row.getBoundingClientRect().top) }))
        .find((row) => row.top > Math.max(viewport.top, panelTop + 40) && row.top < viewport.bottom)
      if (!first) {
        previousSample = null
        return null
      }
      const settled =
        previousSample !== null && previousSample.index === first.index && Math.abs(previousSample.top - first.top) <= 1
      previousSample = first
      return settled ? first : null
    }, Boolean)
    const heightBeforeSecondAppend = rowsHeight()
    await emit('progress', 18)
    await waitFor(
      async () =>
        (await requests()).some((entry) =>
          entry.path.endsWith(`/runs/18/logs?offset=${SOAK_RUN_LINES + 1}&limit=${LOG_PAGE_SIZE}`),
        ),
      Boolean,
    )
    // The append is applied (the rows container grew) before the no-jump
    // check, so the stable-anchor assertion observes a real rendered append,
    // not merely its fetch.
    await waitFor(() => rowsHeight() > heightBeforeSecondAppend, Boolean)
    // The virtualizer settles its end-anchor compensation over a few frames
    // (estimate → measured size); wait until the row position is stable.
    let lastTop = null
    const anchorTop = await waitFor(
      () => {
        const row = qa(FRAME_DESK, '[data-testid="run-log-row"]').find(
          (candidate) => candidate.getAttribute('data-index') === anchor.index,
        )
        if (!row) return null
        const top = Math.round(row.getBoundingClientRect().top)
        const stable = lastTop !== null && Math.abs(top - lastTop) <= 1
        lastTop = top
        return stable ? top : null
      },
      (top) => top !== null,
      4000,
    )
    // The end-anchor compensation is approximate for mid-log reads; accept a
    // sub-row drift (< one third of a 72px row). A jump to the end or top
    // would move the anchor by thousands of pixels and fail the midLog guard.
    if (Math.abs(anchorTop - anchor.top) > 24) {
      throw new Error(`reading position moved on append: row ${anchor.index} top ${anchor.top} → ${anchorTop}`)
    }
    const elAfter = scrollEl()
    const midLog = elAfter.scrollTop > 0 && elAfter.scrollTop < elAfter.scrollHeight - elAfter.clientHeight - 100
    if (!midLog) throw new Error('view jumped away from the reading position after append')

    // Then return to the latest output via the visible jump control.
    const jump = buttonByText(FRAME_DESK, 'Jump to latest')
    if (!jump) throw new Error('Jump to latest missing after history scroll')
    jump.click()
    await waitFor(isPinned, Boolean)
    // At the tail again, the newest appended row (index SOAK_RUN_LINES + 1)
    // is rendered with its progress text.
    await waitFor(() => rowVisible(SOAK_RUN_LINES + 1, APPENDED_PROGRESS_TEXT), Boolean)
    mark('m-virtual', true, 'virtual log ok')
  } catch (error) {
    mark('m-virtual', false, 'virtual FAIL: ' + error.message)
  }
}

// --- Streamdown-rendered review report --------------------------------------
async function flowReview() {
  try {
    await waitFor(() => q(FRAME_DESK, '[data-testid="review-report"]'), Boolean)
    const report = q(FRAME_DESK, '[data-testid="review-report"]')
    const problems = []
    // Streamdown renders asynchronously (lazy chunk); wait for the content.
    // Bold text renders as [data-streamdown=strong] (a styled span), and the
    // console's URL transform only keeps absolute http(s) links.
    await waitFor(
      () =>
        [...report.querySelectorAll('[data-streamdown="strong"], strong')].some((el) => el.textContent === 'Approved'),
      Boolean,
    )
    const strong = [...report.querySelectorAll('[data-streamdown="strong"], strong')].find(
      (el) => el.textContent === 'Approved',
    )
    if (!strong) problems.push('no rendered strong Approved')
    const heading = [...report.querySelectorAll('h2,h3')].find((el) => el.textContent === 'Verdict')
    if (!heading) problems.push('no rendered heading Verdict')
    // Streamdown's harden plugin renders links as accessible buttons.
    const link = [...report.querySelectorAll('[data-streamdown="link"]')].find(
      (el) => el.textContent === 'issue contract',
    )
    if (!link) problems.push('no rendered link')
    if (report.textContent.includes('**')) problems.push('raw markdown leaked')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-review', true, 'review ok')
  } catch (error) {
    mark('m-review', false, 'review FAIL: ' + error.message)
  }
}

// --- Desktop breakpoint: three columns at exactly >=1024, tabs at 1023 -----
async function flowDesktop() {
  try {
    const W = win(FRAME_DESK)
    const problems = []
    const panelsStyle = () => W.getComputedStyle(q(FRAME_DESK, '[data-testid="task-panels"]')).display
    const isGrid = () => panelsStyle() === 'grid'
    const rect = (selector) => q(FRAME_DESK, selector)?.getBoundingClientRect()

    // Exactly at the breakpoint: the three columns Actor → Execution Trace →
    // controls.
    const style = W.getComputedStyle(q(FRAME_DESK, '[data-testid="task-panels"]'))
    if (style.gridTemplateColumns.split(' ').length !== 3) problems.push('not three tracks at 1024')
    const actors = rect('[data-testid="panel-actors"]')
    const logs = rect('[data-testid="panel-logs"]')
    const details = rect('[data-testid="panel-details"]')
    if (!actors || !logs || !details) problems.push('a panel is missing')
    else {
      if (!(actors.left < logs.left && logs.left < details.left)) problems.push('column order wrong')
      if (!(actors.width > 200 && logs.width > 200 && details.width > 200)) problems.push('column too narrow')
    }
    const logScroll = rect('[data-testid="run-log-scroll"]')
    if (!logScroll || logScroll.height < 300) problems.push('log scroll too short')
    // True fill: the scroll region is the panel minus its toolbar, i.e. it
    // consumes the whole column height via flex. The toolbar can wrap to two
    // rows at 1024 (view buttons + Jump to latest), so allow for that.
    if (!logs || !logScroll || logScroll.height < logs.height * 0.75) problems.push('log does not fill its column')
    const de = doc(FRAME_DESK).documentElement
    if (de.scrollWidth !== de.clientWidth) problems.push('horizontal overflow')
    if (!q(FRAME_DESK, '[data-testid="sidebar-nav"]')) problems.push('sidebar missing')
    if (q(FRAME_DESK, '[data-testid="bottom-tabs"]') !== null) problems.push('bottom tabs on desktop')

    // One pixel below the breakpoint the tab layout takes over — verified
    // live by resizing the frame, never by reloading it.
    FRAME_DESK.style.width = '1023px'
    await waitFor(() => !isGrid(), Boolean)
    await waitFor(() => q(FRAME_DESK, '[data-testid="task-tabs"]')?.offsetParent !== null, Boolean)
    await waitFor(() => q(FRAME_DESK, '[data-testid="panel-actors"]')?.classList.contains('hidden') ?? false, Boolean)
    // Restore the exact breakpoint and confirm the columns return.
    FRAME_DESK.style.width = '1024px'
    await waitFor(isGrid, Boolean)
    await waitFor(() => q(FRAME_DESK, '[data-testid="task-tabs"]')?.offsetParent === null, Boolean)
    if (panelsStyle() !== 'grid') problems.push('grid not restored at 1024')
    const restoredLogs = rect('[data-testid="panel-logs"]')
    const restoredScroll = rect('[data-testid="run-log-scroll"]')
    if (!restoredLogs || !restoredScroll || restoredScroll.height < restoredLogs.height * 0.75) {
      problems.push('log column not restored at 1024')
    }
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-desktop', true, 'desktop columns ok')
  } catch (error) {
    mark('m-desktop', false, 'desktop FAIL: ' + error.message)
  }
}

$('btn-login').addEventListener('click', () => void flowLogin())
$('btn-detail').addEventListener('click', () => void flowDetail())
$('btn-error').addEventListener('click', () => void flowError())
$('btn-layout').addEventListener('click', () => void flowLayout())
$('btn-tabs').addEventListener('click', () => void flowTabs())
$('btn-logs').addEventListener('click', () => void flowLogs())
$('btn-stream').addEventListener('click', () => void flowStream())
$('btn-actor').addEventListener('click', () => void flowActor())
$('btn-select').addEventListener('click', () => void flowSelect())
$('btn-write').addEventListener('click', () => void flowWrite())
$('btn-virtual').addEventListener('click', () => void flowVirtual())
$('btn-review').addEventListener('click', () => void flowReview())
$('btn-desktop').addEventListener('click', () => void flowDesktop())
