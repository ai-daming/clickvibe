// Browser QA harness for the task detail route (/tasks/:id).
//
// Loads the BUILT authenticated console in three real-viewpoint iframes
// (390 / 360 / 1280) against the loopback fixture in ./server.mjs and its
// committed fixture state in ./task-detail-fixture.mjs. Every button runs a
// self-contained assertion group and publishes a "… ok" status string that
// the scenario asserts verbatim (grouped statuses, like harness-shell).
//
// Two scenario files drive it:
// - task-detail.scenario.json — layout, logs, SSE, selection, legal write,
//   the 10k soak run and the desktop columns;
// - task-detail-actions.scenario.json — the Lead → Worker/Reviewer run
//   hierarchy with honest counts, plus the action-failure policy (409
//   conflict, 500 with explicit same-key replay, applied-but-discarded
//   response with snapshot GET readback, failing refresh) using per-frame
//   fetch interception so no real 4xx/5xx ever reaches the wire.
import {
  ACTOR_ID,
  MISSING_TASK_ID,
  REPLY_TEXT,
  SOAK_RUN_LINES,
  TASK_ID,
  TOKEN,
  TOKEN_KEY,
} from './task-detail-fixture.mjs'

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

/** Pristine fixture task state + empty request log for one flow. */
async function resetFixture() {
  await fetch('/qa/reset-fixture').then((res) => res.json())
  await fetch('/qa/reset')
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
    // The worker actor's own card and turns — the lead/reviewer actors also
    // render latest buttons, so generic selectors are scoped explicitly.
    const workerCard = (selector) => q(FRAME_390, `[data-testid="actor-item"][data-actor-id="${ACTOR_ID}"] ${selector}`)
    const turnButton = (runId) => workerCard(`[data-testid="actor-turn"][data-run-id="${runId}"]`)
    if (!turnButton(15) || !turnButton(9)) problems.push('individual turn buttons missing')
    const logsTab = () => q(FRAME_390, '[data-testid="tab-logs"]')

    // Latest associated run (highest shared run ID) from the ActorPanel.
    const beforeLatest = await requests()
    clickIn(FRAME_390, `[data-testid="actor-item"][data-actor-id="${ACTOR_ID}"] [data-testid="actor-latest"]`)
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
    if (workerCard('[data-testid="actor-latest"]')?.getAttribute('aria-pressed') !== 'false') {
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

// --- F1: Lead → Worker/Reviewer actor hierarchy with honest counts ----------
// The ActorPanel nests the reviewer actor li inside the lead actor li via
// flat parent_run_id evidence (run 20 → run 3), keeps the worker as a root,
// and the legacy selector + flat run list still reach every run.
async function flowHierarchy() {
  try {
    await waitForPage(FRAME_DESK)
    await waitFor(() => qa(FRAME_DESK, '[data-testid="actor-item"]').length > 0, Boolean)
    const problems = []
    const actorItem = (id) => q(FRAME_DESK, `[data-testid="actor-item"][data-actor-id="${id}"]`)
    // Real actor IDs for lead/worker/reviewer, each present exactly once.
    for (const id of ['actor-lead', ACTOR_ID, 'actor-reviewer']) {
      const matches = qa(FRAME_DESK, `[data-testid="actor-item"][data-actor-id="${id}"]`).length
      if (matches !== 1) problems.push('actor li ' + id + ' x' + matches)
    }
    const depthOf = (id) => actorItem(id)?.getAttribute('data-depth')
    if (depthOf('actor-lead') !== '0') problems.push('lead depth ' + depthOf('actor-lead'))
    // The reviewer li AND the worker li are NESTED inside the lead li (run
    // 20's and turn 15's parent_run_id 3 resolve to the lead actor).
    const leadChildren = actorItem('actor-lead')?.querySelectorAll(
      '[data-testid="actor-children"] > [data-testid="actor-item"]',
    )
    const nestedIds = [...(leadChildren ?? [])].map((li) => li.getAttribute('data-actor-id')).sort()
    if (JSON.stringify(nestedIds) !== JSON.stringify([ACTOR_ID, 'actor-reviewer'].sort())) {
      problems.push('lead nested children ' + JSON.stringify(nestedIds))
    }
    if (depthOf('actor-reviewer') !== '1') problems.push('reviewer depth ' + depthOf('actor-reviewer'))
    if (depthOf(ACTOR_ID) !== '1') problems.push('worker nested depth ' + depthOf(ACTOR_ID))
    // Exactly one nesting level under the lead; no deeper actors exist.
    const reviewerNested = actorItem('actor-reviewer')?.querySelector('[data-testid="actor-children"]')
    if (reviewerNested !== null && reviewerNested !== undefined) problems.push('unexpected deeper nesting')
    // Real actor IDs drive the run association: latest buttons per actor.
    const latestOf = (id) => actorItem(id)?.querySelector('[data-testid="actor-latest"]')?.getAttribute('data-run-id')
    if (latestOf('actor-lead') !== '3') problems.push('lead latest ' + latestOf('actor-lead'))
    if (latestOf(ACTOR_ID) !== '15') problems.push('worker latest ' + latestOf(ACTOR_ID))
    if (latestOf('actor-reviewer') !== '20') problems.push('reviewer latest ' + latestOf('actor-reviewer'))
    // Honest counts: finished durations, interrupted turn as an em dash.
    const totalsOf = (id) =>
      textOf(FRAME_DESK, `[data-testid="actor-item"][data-actor-id="${id}"] [data-testid="actor-totals"]`)
    const leadTotals = totalsOf('actor-lead')
    if (leadTotals !== '1 turn · 4m 12s · 1.2k in / 340 out · 1 file changed')
      problems.push('lead totals ' + leadTotals)
    const workerTotals = totalsOf(ACTOR_ID)
    if (workerTotals !== '2 turns · — · 650 in / 216 out · 1 file changed')
      problems.push('worker totals ' + workerTotals)
    const reviewerTotals = totalsOf('actor-reviewer')
    if (reviewerTotals !== '1 turn · 5m 05s · 860 in / 160 out · 2 files changed') {
      problems.push('reviewer totals ' + reviewerTotals)
    }
    const turn9 = textOf(FRAME_DESK, '[data-testid="actor-turn"][data-run-id="9"]')
    if (!turn9.includes('— · 40 in / 12 out')) problems.push('turn 9 counts ' + turn9)
    const turn15 = textOf(FRAME_DESK, '[data-testid="actor-turn"][data-run-id="15"]')
    if (!turn15.includes('1m 01s · 610 in / 204 out')) problems.push('turn 15 counts ' + turn15)
    // The direct legacy selector + flat run list still reach every run.
    const options = qa(FRAME_DESK, '[data-testid="run-select"] option').map((option) => option.value)
    if (JSON.stringify(options) !== JSON.stringify(['3', '9', '15', '18', '20'])) {
      problems.push('selector options ' + JSON.stringify(options))
    }
    if (qa(FRAME_DESK, '[data-testid="run-item"]').length !== 5) problems.push('flat run items changed')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-hierarchy', true, 'hierarchy ok')
  } catch (error) {
    mark('m-hierarchy', false, 'hierarchy FAIL: ' + error.message)
  }
}

// --- F2: action-failure policy (per-frame fetch interception) ---------------
//
// The wrapper answers ONLY the scripted failure cases in-page (a real 4xx/5xx
// would be reported by the QA driver); everything else passes through to the
// fixture server, whose request log proves what actually reached the daemon.
function installActionWrapper(frame) {
  const W = win(frame)
  if (W.__qaActionWrapper) return W.__qaAction
  const originalFetch = W.fetch.bind(W)
  const state = {
    post: 'passthrough',
    detailGet: 'passthrough',
    posts: [],
    appliedRevision: null,
    detailGets: 0,
  }
  const errorResponse = (status, code, message) =>
    new W.Response(JSON.stringify({ error: { code, message } }), {
      status,
      headers: { 'Content-Type': 'application/json; charset=utf-8' },
    })
  const wrapped = (input, init) => {
    const url = new URL(String(input), W.location.origin)
    const method = (init && init.method) || 'GET'
    if (method === 'GET' && url.pathname === `/api/v1/tasks/${TASK_ID}`) state.detailGets += 1
    if (method === 'POST' && url.pathname === `/api/v1/tasks/${TASK_ID}/reply`) {
      state.posts.push({
        key: new Headers((init && init.headers) || undefined).get('Idempotency-Key'),
        body: String((init && init.body) ?? ''),
      })
      if (state.post === '409') {
        return Promise.resolve(
          errorResponse(409, 'stale_state', 'attention already resolved; retry check password=fixture-secret'),
        )
      }
      if (state.post === '500') {
        return Promise.resolve(errorResponse(500, 'internal_error', 'verifier crashed for password=fixture-secret'))
      }
      if (state.post === 'lost-response') {
        // Forward the write to the real fixture server, confirm it applied,
        // then discard the response: the page must treat the outcome as
        // unknown and recover through the snapshot GET readback.
        return originalFetch(input, init).then(async (response) => {
          if (response.ok) {
            const payload = await response.json()
            state.appliedRevision = payload && payload.task ? payload.task.revision : null
          }
          throw new TypeError('Failed to fetch')
        })
      }
    }
    if (method === 'GET' && url.pathname === `/api/v1/tasks/${TASK_ID}` && state.detailGet === '500') {
      return Promise.resolve(errorResponse(500, 'internal_error', 'snapshot unavailable for password=fixture-secret'))
    }
    return originalFetch(input, init)
  }
  W.__qaActionWrapper = true
  W.fetch = wrapped
  W.__qaAction = state
  return state
}

/**
 * Reset the fixture and drive the app back onto the pristine needs_input
 * snapshot through a real task.updated SSE frame (no navigation, so the QA
 * report stays free of aborted in-flight requests). The interception rules
 * are armed only after the app has settled on the fresh snapshot.
 */
async function beginActionFlow(rules) {
  await resetFixture()
  const state = installActionWrapper(FRAME_390)
  Object.assign(state, {
    post: 'passthrough',
    detailGet: 'passthrough',
    posts: [],
    appliedRevision: null,
    detailGets: 0,
  })
  await emit('updated')
  await waitFor(() => {
    const refreshing = q(FRAME_390, '[data-testid="controls-stale"]') !== null
    return !refreshing && q(FRAME_390, '[data-testid="action-reply"]') !== null
  }, Boolean)
  // A previous flow's failure note must not leak into this flow's assertions.
  if (q(FRAME_390, '[data-testid="action-error-dismiss"]') !== null) {
    clickIn(FRAME_390, '[data-testid="action-error-dismiss"]')
    await waitFor(
      () => q(FRAME_390, '[data-testid="action-error"]'),
      (el) => el === null,
    )
  }
  Object.assign(state, rules)
  state.detailGets = 0
  clickIn(FRAME_390, '[data-testid="tab-controls"]')
  await waitFor(() => q(FRAME_390, '[data-testid="action-reply"]') !== null, Boolean)
  return state
}

function assertBoundedSingleLine(problems, diagnostic) {
  if (/[\r\n]/.test(diagnostic) || diagnostic.length > 300) problems.push('not a bounded single line')
  if (diagnostic.includes('did not reach the daemon')) problems.push('claimed the daemon missed the write')
}

/** Server-provided failure bodies carry the fixture secret; check redaction. */
function assertRedacted(problems, diagnostic) {
  if (!diagnostic.includes('password=***')) problems.push('secret not redacted')
  if (diagnostic.includes('fixture-secret')) problems.push('secret leaked')
}

const realReplyPosts = (entries) =>
  countMatching(entries, (entry) => entry.method === 'POST' && entry.path === `/api/v1/tasks/${TASK_ID}/reply`)

// --- F2 409: definitive conflict, redacted cause, no unconditional retry -----
async function flowConflict409() {
  try {
    const state = await beginActionFlow({ post: '409' })
    typeInto(FRAME_390, '[data-testid="action-text-reply"]', REPLY_TEXT)
    clickIn(FRAME_390, '[data-testid="action-reply"]')
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="action-error-message"]'),
      (text) => text.length > 0,
    )
    const diagnostic = textOf(FRAME_390, '[data-testid="action-error-message"]')
    const problems = []
    if (!diagnostic.includes('HTTP 409') || !diagnostic.includes('stale_state')) problems.push('missing 409 detail')
    if (!diagnostic.includes('refresh the task and review the new state')) problems.push('no recovery guidance')
    if (diagnostic.includes('then retry')) problems.push('unconditional retry guidance')
    assertBoundedSingleLine(problems, diagnostic)
    assertRedacted(problems, diagnostic)
    if (textOf(FRAME_390, '[data-testid="action-text-reply"]') !== REPLY_TEXT) problems.push('draft was not preserved')
    if (state.posts.length !== 1) problems.push('expected exactly one POST, saw ' + state.posts.length)
    if (q(FRAME_390, '[data-testid="action-retry-note"]') !== null) {
      problems.push('a definitive conflict must not offer a same-key replay')
    }
    // Definitive 4xx rejections get no recovery description of their own.
    if (q(FRAME_390, '[data-testid="action-recovery"]') !== null) problems.push('unexpected recovery for a 409')
    // Phase-valid recovery: after the automatic refresh the needs_input
    // controls return with the same open attention.
    await waitFor(() => q(FRAME_390, '[data-testid="action-reply"]')?.disabled === false, Boolean)
    if (textOf(FRAME_390, '[data-testid="controls-state"]') !== 'Needs input') {
      problems.push('controls state ' + textOf(FRAME_390, '[data-testid="controls-state"]'))
    }
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-conflict409', true, 'conflict 409 ok')
  } catch (error) {
    mark('m-conflict409', false, 'conflict 409 FAIL: ' + error.message)
  }
}

// --- F2 500: unknown outcome, one POST, explicit retry offer after refresh ---
// The exact-body/same-key replay itself is proven in unit tests; the browser
// case only verifies the OFFER that appears once the refresh settles.
async function flowReplay500() {
  try {
    const state = await beginActionFlow({ post: '500' })
    typeInto(FRAME_390, '[data-testid="action-text-reply"]', REPLY_TEXT)
    clickIn(FRAME_390, '[data-testid="action-reply"]')
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="action-recovery"]'),
      (text) => text.includes('unchanged (rev 11'),
    )
    const diagnostic = textOf(FRAME_390, '[data-testid="action-error-message"]')
    const recovery = textOf(FRAME_390, '[data-testid="action-recovery"]')
    const problems = []
    if (!diagnostic.includes('HTTP 500') || !diagnostic.includes('internal_error')) problems.push('missing 500 detail')
    if (!diagnostic.includes('outcome is unknown')) problems.push('no unknown-outcome framing')
    if (!diagnostic.includes('verifier crashed for password=***')) problems.push('original cause missing')
    assertBoundedSingleLine(problems, diagnostic)
    assertRedacted(problems, diagnostic)
    // Recovery is a SEPARATE element from the original cause, so truncation
    // cannot hide either.
    if (!recovery.includes('unchanged (rev 11, Needs input)')) problems.push('readback recovery missing')
    if (!recovery.includes('Idempotency-Key')) problems.push('no replay key guidance')
    if (textOf(FRAME_390, '[data-testid="action-text-reply"]') !== REPLY_TEXT) problems.push('draft was not preserved')
    if (state.posts.length !== 1) problems.push('expected exactly one POST, saw ' + state.posts.length)
    if (q(FRAME_390, '[data-testid="action-retry-note"]') === null) problems.push('held replay note missing')
    if (q(FRAME_390, '[data-testid="action-retry-blocked"]') !== null) {
      problems.push('unchanged snapshot must not block the held draft')
    }
    if (state.detailGets !== 1) {
      problems.push('expected exactly one refresh GET through the task query, saw ' + state.detailGets)
    }
    // No automatic second write: the POST count stays at one after settling.
    await new Promise((resolvePromise) => setTimeout(resolvePromise, 800))
    if (state.posts.length !== 1) problems.push('an automatic retry POST was sent')
    mark('m-replay500', true, 'replay 500 ok')
  } catch (error) {
    mark('m-replay500', false, 'replay 500 FAIL: ' + error.message)
  }
}

// --- F2 lost response: write applied, response discarded, query refreshes ---
async function flowLostResponse() {
  try {
    const state = await beginActionFlow({ post: 'lost-response' })
    typeInto(FRAME_390, '[data-testid="action-text-reply"]', REPLY_TEXT)
    clickIn(FRAME_390, '[data-testid="action-reply"]')
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="action-error-message"]'),
      (text) => text.length > 0,
    )
    const diagnostic = textOf(FRAME_390, '[data-testid="action-error-message"]')
    const problems = []
    if (!diagnostic.includes('could not be confirmed')) problems.push('no unconfirmed framing')
    if (!diagnostic.includes('outcome is unknown')) problems.push('no unknown-outcome framing')
    if (!diagnostic.includes('Failed to fetch')) problems.push('real cause missing')
    if (diagnostic.includes('Idempotency-Key')) problems.push('original failure offered replay on an advanced task')
    assertBoundedSingleLine(problems, diagnostic)
    if (diagnostic.includes('fixture-valid-token')) problems.push('token echoed back')
    // The write DID reach the fixture before the response was discarded.
    if (state.appliedRevision !== 12) problems.push('fixture did not record the applied write')
    if (state.posts.length !== 1) problems.push('expected exactly one POST, saw ' + state.posts.length)
    // The invalidated task query refreshes status and phase in order.
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="task-revision"]'),
      (text) => text === 'rev 12',
    )
    // Recovery is described from the CURRENT fresh snapshot: the reply action
    // is gone in the Running phase, so no retry offer is rendered.
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="action-recovery"]'),
      (text) => text.includes('no longer available while the task is running'),
    )
    if (textOf(FRAME_390, '[data-testid="controls-state"]') !== 'Running') {
      problems.push('controls did not reach Running')
    }
    if (q(FRAME_390, '[data-testid="action-steer"]') === null) problems.push('steer control missing')
    if (q(FRAME_390, '[data-testid="action-text-reply"]') !== null) {
      problems.push('answered reply control still offered')
    }
    if (q(FRAME_390, '[data-testid="action-retry-note"]') !== null) {
      problems.push('stale replay note on an advanced task')
    }
    // The preserved draft stays visible read-only inside the alert.
    if (q(FRAME_390, '[data-testid="action-error-draft"]') === null) problems.push('preserved draft missing')
    if (!textOf(FRAME_390, '[data-testid="action-error-draft"]').includes(REPLY_TEXT)) {
      problems.push('preserved draft lost its text')
    }
    const recorded = await requests()
    if (realReplyPosts(recorded) !== 1) problems.push('expected one real POST, saw ' + realReplyPosts(recorded))
    if (state.detailGets < 1) problems.push('refresh GET through the task query missing')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-lost-response', true, 'lost response ok')
  } catch (error) {
    mark('m-lost-response', false, 'lost response FAIL: ' + error.message)
  }
}

// --- F2 failing refresh: original failure kept; banner carries the cause ----
async function flowRefreshFailure() {
  try {
    const state = await beginActionFlow({ post: '500', detailGet: '500' })
    typeInto(FRAME_390, '[data-testid="action-text-reply"]', REPLY_TEXT)
    clickIn(FRAME_390, '[data-testid="action-reply"]')
    await waitFor(
      () => textOf(FRAME_390, '[data-testid="action-error-message"]'),
      (text) => text.includes('verifier crashed'),
    )
    const diagnostic = textOf(FRAME_390, '[data-testid="action-error-message"]')
    const problems = []
    // The ORIGINAL redacted diagnostic stays; a pending or failed refresh
    // never adds a recovery description (and never retries the write).
    if (!diagnostic.includes('verifier crashed for password=***')) problems.push('initial cause missing')
    if (diagnostic.includes('refresh also failed') || diagnostic.includes('task refresh also failed')) {
      problems.push('recovery text was merged into the original failure')
    }
    if (q(FRAME_390, '[data-testid="action-recovery"]') !== null) problems.push('recovery offered on a failed refresh')
    assertBoundedSingleLine(problems, diagnostic)
    assertRedacted(problems, diagnostic)
    if (textOf(FRAME_390, '[data-testid="action-text-reply"]') !== REPLY_TEXT) problems.push('draft was not preserved')
    if (state.posts.length !== 1) problems.push('expected exactly one POST, saw ' + state.posts.length)
    // No retry offer while the snapshot is stale/failed.
    if (q(FRAME_390, '[data-testid="action-retry-note"]') !== null)
      problems.push('retry offered without a fresh snapshot')
    // The generic background cached-refresh banner carries the same redacted
    // GET failure once the bounded retries give up (~3s: 1s + 2s backoff) —
    // with no attribution to the previous action.
    await waitFor(() => q(FRAME_390, '[data-testid="task-refresh-error"]'), Boolean)
    const banner = textOf(FRAME_390, '[data-testid="task-refresh-error"]')
    const bannerCause = textOf(FRAME_390, '[data-testid="task-refresh-error-cause"]')
    if (banner.includes('after the last action')) problems.push('banner attributes the failure to the action')
    if (bannerCause === '' || !bannerCause.includes('HTTP 500') || !bannerCause.includes('password=***')) {
      problems.push('banner cause ' + bannerCause)
    }
    if (bannerCause.includes('fixture-secret')) problems.push('banner leaked the secret')
    if (state.posts.length !== 1) problems.push('a retry POST was sent automatically')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-refresh-failure', true, 'refresh failure ok')
  } catch (error) {
    mark('m-refresh-failure', false, 'refresh failure FAIL: ' + error.message)
  } finally {
    const state = win(FRAME_390).__qaAction
    if (state) Object.assign(state, { post: 'passthrough', detailGet: 'passthrough' })
  }
}

// --- Legal write on the wire: headers, body, refresh after success ----------
async function flowWrite() {
  try {
    await resetFixture()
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
$('btn-hierarchy').addEventListener('click', () => void flowHierarchy())
$('btn-conflict409').addEventListener('click', () => void flowConflict409())
$('btn-replay500').addEventListener('click', () => void flowReplay500())
$('btn-lost-response').addEventListener('click', () => void flowLostResponse())
$('btn-refresh-failure').addEventListener('click', () => void flowRefreshFailure())
$('btn-write').addEventListener('click', () => void flowWrite())
$('btn-virtual').addEventListener('click', () => void flowVirtual())
$('btn-review').addEventListener('click', () => void flowReview())
$('btn-desktop').addEventListener('click', () => void flowDesktop())
