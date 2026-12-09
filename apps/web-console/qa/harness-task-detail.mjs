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
//   the bounded run-log window groups for the 10,000-line soak run and the
//   multi-megabyte byte-budget run (Older/Newer ranges, explicit Go-to-live
//   scans, parked SSE isolation, exact raw NDJSON + download), the active
//   run default-follow group (one bounded initial GET, then real matching
//   main-SSE cursors with no click), the Streamdown-rendered legacy review
//   report, and the desktop columns;
// - task-detail-actions.scenario.json — the Lead → Worker/Reviewer run
//   hierarchy with honest counts, plus the action-failure policy (409
//   conflict, 500 with explicit same-key replay, applied-but-discarded
//   response with snapshot GET readback, failing refresh) using per-frame
//   fetch interception, and the ready_to_merge verdict rendering check.
import { FIXTURE_PASSWORD, FIXTURE_USERNAME, hasSession } from './auth-helpers.mjs'
import {
  ACTIVE_RUN_ID,
  ACTIVE_RUN_LINES,
  ACTOR_ID,
  HEAVY_RUN_ID,
  HEAVY_RUN_LINE_COUNT,
  heavyRunLineRaw,
  MERGE_APPENDIX_HEADING,
  MERGE_DECISION_HEADING,
  MERGE_TASK_ID,
  MISSING_TASK_ID,
  REPLY_TEXT,
  runLineRaw,
  SOAK_RUN_LINES,
  TASK_ID,
} from './task-detail-fixture.mjs'

// The console's run-log page size (run-log-api.ts PAGE_SIZE): every log page
// fetch is offset=N&limit=200, so the committed soak run spans exactly
// SOAK_RUN_LINES / LOG_PAGE_SIZE pages and the console's byte-bounded window
// (run-log-window.ts RUN_LOG_WINDOW_BYTES) always retains at most one page.
const LOG_PAGE_SIZE = 200
// Console run-log window budget (run-log-window.ts RUN_LOG_WINDOW_BYTES) and
// the buffered transport's replay chunk size, for byte-cut bounds.
const RUN_LOG_WINDOW_BYTES = 2 * 1024 * 1024
const REPLAY_CHUNK_BYTES = 64 * 1024
// Detail text of the progress line the fixture appends per /qa/emit progress.
const APPENDED_PROGRESS_TEXT = 'Streaming output appended after run progress.'
// Absolute window ranges after a pinned append and after the explicit live
// rescan from the parked window: appending to a full 200-line window evicts
// its head, so the start index advances past the evicted rows.
const PINNED_RANGE = `Lines ${SOAK_RUN_LINES - LOG_PAGE_SIZE + 2}–${SOAK_RUN_LINES + 1}`
const RESCAN_FINISHED_RANGE = `Lines ${SOAK_RUN_LINES - LOG_PAGE_SIZE + 4}–${SOAK_RUN_LINES + 3}`
// Absolute soak offsets the explicit Go-to-live scan walks after the single
// bounded initial read: 200 → 400 → … → 9800 (the final page ends at 10000).
const SOAK_SCAN_OFFSETS = Array.from(
  { length: SOAK_RUN_LINES / LOG_PAGE_SIZE - 1 },
  (_, page) => (page + 1) * LOG_PAGE_SIZE,
)

const $ = (id) => document.getElementById(id)
const FRAME_390 = $('frame-390')
const FRAME_360 = $('frame-360')
const FRAME_DESK = $('frame-desk')
const FRAME_MERGE = $('frame-merge')
const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i
const encoder = new TextEncoder()
const HEAVY_ROW_BYTES = Array.from(
  { length: HEAVY_RUN_LINE_COUNT },
  (_, index) => encoder.encode(heavyRunLineRaw(index)).length,
)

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

const delay = (ms) => new Promise((resolvePromise) => setTimeout(resolvePromise, ms))

/** Pristine fixture task state + empty request log for one flow. */
async function resetFixture() {
  await fetch('/qa/reset-fixture').then((res) => res.json())
  await fetch('/qa/reset')
}

// --- Windowed run-log helpers ----------------------------------------------
const SOAK_READ_PREFIX = `/api/v1/tasks/${TASK_ID}/runs/18/logs?`
const ACTIVE_READ_PREFIX = `/api/v1/tasks/${TASK_ID}/runs/${ACTIVE_RUN_ID}/logs?`
const HEAVY_READ_PREFIX = `/api/v1/tasks/${TASK_ID}/runs/${HEAVY_RUN_ID}/logs?`
const isSoakRead = (entry) => entry.method === 'GET' && entry.path.startsWith(SOAK_READ_PREFIX)
const isActiveRead = (entry) => entry.method === 'GET' && entry.path.startsWith(ACTIVE_READ_PREFIX)
const isHeavyRead = (entry) => entry.method === 'GET' && entry.path.startsWith(HEAVY_READ_PREFIX)
const queryOf = (path) => path.slice(path.indexOf('?') + 1)
const soakReads = async () => (await requests()).filter(isSoakRead)
const activeReads = async () => (await requests()).filter(isActiveRead)
const heavyReads = async () => (await requests()).filter(isHeavyRead)
const soakOffsets = async () =>
  (await soakReads()).map((entry) => Number(queryOf(entry.path).match(/offset=(\d+)/)?.[1] ?? -1))
const activeQueries = async () => (await activeReads()).map((entry) => queryOf(entry.path))
const rangeText = (frame) => textOf(frame, '[data-testid="run-log-range"]')
const scrollEl = (frame) => q(frame, '[data-testid="run-log-scroll"]')
const domRowCount = (frame) => qa(frame, '[data-testid="run-log-row"]').length
const isPinned = (frame) => {
  const el = scrollEl(frame)
  return el.scrollTop + el.clientHeight >= el.scrollHeight - 4
}
const rowByOffset = (frame, offset) =>
  qa(frame, '[data-testid="run-log-row"]').find((row) => row.getAttribute('data-line-offset') === String(offset))

/**
 * Selective buffered transport for run-log NDJSON reads (any run). The app
 * intentionally cancels its response-body reader whenever a log resource is
 * stopped, parked mid-follow, or cut at the window byte budget — and every
 * such cancel surfaces as a browser-reported net::ERR_ABORTED network error
 * that fails the whole QA run. This wrapper still performs the REAL request
 * with the app's real method and headers (the fixture request log proves
 * every wire read), buffers the full real wire body, and hands the API a
 * replay stream of the same bytes in small chunks. Cancelling then tears
 * down only the in-memory stream, and per-read byte accounting (wire vs.
 * consumed vs. cancelled-early) keeps window cuts observable. Real
 * transport failures still propagate untouched (no suppression).
 */
function installLogTransport(frame) {
  const W = win(frame)
  if (W.__qaLogTransport) return
  const originalFetch = W.fetch.bind(W)
  const reads = []
  const CHUNK_BYTES = REPLAY_CHUNK_BYTES
  const wrapped = (input, init) => {
    const url = new URL(String(input), W.location.origin)
    const isRunLogRead =
      url.pathname.startsWith('/api/v1/tasks/') &&
      url.pathname.endsWith('/logs') &&
      (url.search.startsWith('?offset=') || url.search.startsWith('?prompt=true'))
    if (!isRunLogRead) {
      return originalFetch(input, init)
    }
    // Only offset pages are recorded; prompt replays stay unrecorded so the
    // harness's per-run read counts keep matching the fixture request log.
    const record = url.search.startsWith('?offset=')
      ? { path: url.pathname + url.search, wireBytes: 0, servedBytes: 0, canceledEarly: false }
      : null
    if (record) reads.push(record)
    // The app's abort signal is deliberately not forwarded: an intentional
    // stream-reader cancel must hit only the buffered replay stream.
    return originalFetch(input, { ...(init ?? {}), signal: undefined }).then(async (response) => {
      if (!response.ok) return response
      const bytes = new Uint8Array(await response.arrayBuffer())
      // Prompt reads have a null record and are delivered as one plain
      // buffered response; only offset pages use the replay stream.
      if (!record) {
        return new W.Response(bytes, {
          status: response.status,
          statusText: response.statusText,
          headers: response.headers,
        })
      }
      record.wireBytes = bytes.length
      let served = 0
      const stream = new W.ReadableStream({
        pull(controller) {
          const end = Math.min(served + CHUNK_BYTES, bytes.length)
          controller.enqueue(bytes.subarray(served, end))
          served = end
          record.servedBytes = served
          if (served >= bytes.length) controller.close()
        },
        cancel() {
          record.canceledEarly = served < bytes.length
        },
      })
      const headers = new W.Headers()
      for (const name of ['content-type', 'x-next-offset', 'x-has-more']) {
        const value = response.headers.get(name)
        if (value !== null) headers.set(name, value)
      }
      return new W.Response(stream, { status: response.status, statusText: response.statusText, headers })
    })
  }
  W.__qaLogTransport = true
  W.__qaLogReads = reads
  W.fetch = wrapped
}

/** Buffered-transport records of one run's offset page reads in a frame. */
const logRecords = (frame, runId) =>
  (win(frame).__qaLogReads ?? []).filter(
    (record) =>
      record.path.startsWith(`/api/v1/tasks/${TASK_ID}/runs/${runId}/logs?`) && record.path.includes('?offset='),
  )

/**
 * Capture run-log row downloads (rows above the inline byte limit render a
 * download button instead of their full text). The recorder keeps the Blob
 * itself so the harness can verify the exact multi-megabyte raw bytes.
 */
function installDownloadRecorder(frame) {
  const W = win(frame)
  if (W.__qaDownloadRecorder) return
  const originalCreate = W.URL.createObjectURL.bind(W.URL)
  const downloads = []
  W.URL.createObjectURL = (blob) => {
    const url = originalCreate(blob)
    downloads.push({ url, blob })
    return url
  }
  W.__qaDownloadRecorder = true
  W.__qaDownloads = downloads
}

// --- Boot: every frame reaches the login gate ------------------------------
const frames = [FRAME_390, FRAME_360, FRAME_DESK]
// Install the buffered run-log transport into every frame whenever its
// document (re)loads — frames reload at login, and the console only reads
// run logs after the browser has a session, so the transport is always in place first.
for (const frame of frames) {
  installLogTransport(frame)
  frame.addEventListener('load', () => installLogTransport(frame), true)
}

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
    await waitFor(() => q(FRAME_390, '[data-testid="auth-password"]'), Boolean)
    typeInto(FRAME_390, '[data-testid="auth-username"]', FIXTURE_USERNAME)
    typeInto(FRAME_390, '[data-testid="auth-password"]', FIXTURE_PASSWORD)
    clickIn(FRAME_390, '[data-testid="sign-in"]')
    await waitFor(() => q(FRAME_390, '[data-testid="account-menu-mobile"]'), Boolean)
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
    // waitForPage only proves the shell: wait for the asynchronously loaded
    // snapshot (its revision element) before asserting any content.
    await waitFor(() => q(FRAME_390, '[data-testid="task-revision"]') !== null, Boolean)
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
    await waitFor(() => textOf(FRAME_390, '[data-testid="run-log-scroll"]').includes('"type": "message"'), Boolean)
    if (!textOf(FRAME_390, '[data-testid="run-log-scroll"]').includes('"tokens_in": 400'))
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

// --- Main SSE: cursor-based append, unrelated ignore, finish refresh -------
const isLogFetch = (entry) => entry.path.startsWith(`/api/v1/tasks/${TASK_ID}/runs/`) && entry.path.includes('/logs?')
const isDetailFetch = (entry) => entry.path === `/api/v1/tasks/${TASK_ID}` && entry.method === 'GET'
const isActorsFetch = (entry) => entry.path === `/api/v1/tasks/${TASK_ID}/actors` && entry.method === 'GET'
const isStreamFetch = (entry) => entry.path === '/api/v1/events/stream' && entry.method === 'GET'

// Cursor semantics on the default run: a matched progress appends one line
// and the app follows with exactly offset=5, the virtualized container grows
// and stays pinned, unrelated events refresh nothing, and run.finished
// triggers the final cursor read plus detail/actor refreshes.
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
    if (heightAfter <= heightBefore) throw new Error('virtualized rows did not grow')
    const pinned = scroll.scrollTop + scroll.clientHeight >= scroll.scrollHeight - 4
    if (!pinned) throw new Error('log not pinned to latest after append')

    // unrelated events must not refresh anything.
    const beforeUnrelated = await requests()
    const logsUnrelated = countMatching(beforeUnrelated, isLogFetch)
    const detailUnrelated = countMatching(beforeUnrelated, isDetailFetch)
    await emit('unrelated')
    await delay(1200)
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
    mark('m-stream', true, 'sse cursor ok')
  } catch (error) {
    mark('m-stream', false, 'sse FAIL: ' + error.message)
  }
}

// Connection feedback + cursor resume after a forced transport drop: the
// stream reconnects presenting a numeric Last-Event-ID and returns to live.
// (Split from the cursor flow: the fixture's SSE reconnect hint alone spans
// most of a 5s browser step.)
async function flowStreamResume() {
  try {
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
    mark('m-stream-resume', true, 'sse resume ok')
  } catch (error) {
    mark('m-stream-resume', false, 'sse resume FAIL: ' + error.message)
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
    if (JSON.stringify(options) !== JSON.stringify(['3', '9', '15', '16', '17', '18', '20'])) {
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
    if (JSON.stringify(options) !== JSON.stringify(['3', '9', '15', '16', '17', '18', '20'])) {
      problems.push('selector options ' + JSON.stringify(options))
    }
    if (qa(FRAME_DESK, '[data-testid="run-item"]').length !== 7) problems.push('flat run items changed')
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
        // Discard only the first receipt, after the fixture applies the write.
        // Later POSTs reach the fixture and return their real receipts.
        state.post = 'passthrough'
        return originalFetch(input, init).then(async (response) => {
          if (response.ok) {
            const payload = await response.json()
            state.appliedRevision = payload && payload.task ? payload.task.revision : null
          }
          // Synthetic cause: the secret near the head, a newline, and a tail
          // far past the console's 280-char diagnostic bound, to exercise
          // redaction and single-line normalization of the surfaced failure.
          throw new TypeError(
            'Failed to fetch\npassword=fixture-secret\nsynthetic lost-response padding: ' +
              '0123456789abcdef'.repeat(24),
          )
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
    return (
      !refreshing &&
      textOf(FRAME_390, '[data-testid="task-revision"]') === 'rev 11' &&
      q(FRAME_390, '[data-testid="action-reply"]') !== null
    )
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
    // Propagate every collected problem to the scenario BEFORE reporting
    // success; a green mark without this check would mask regressions in the
    // single-POST/draft/redaction/recovery evidence above.
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-replay500', true, 'replay 500 ok')
  } catch (error) {
    mark('m-replay500', false, 'replay 500 FAIL: ' + error.message)
  }
}

// --- F4 lost response: the applied reply stays blocked after readback -------
async function flowLostResponse() {
  try {
    const state = await beginActionFlow({ post: 'lost-response' })
    const input = '[data-testid="action-text-reply"]'
    const button = '[data-testid="action-reply"]'
    const blocked = '[data-testid="action-retry-blocked"][data-action="reply"]'
    const visibleText = (selector) => {
      const element = q(FRAME_390, selector)
      return element?.checkVisibility() ? element.innerText.trim().replace(/\s+/g, ' ') : ''
    }
    const freshRunning = (revision) =>
      textOf(FRAME_390, '[data-testid="task-revision"]') === 'rev ' + revision &&
      visibleText('[data-testid="controls-state"]') === 'Running' &&
      visibleText('[data-testid="task-state-badge"]') === 'Running' &&
      q(FRAME_390, '[data-testid="controls-stale"]') === null

    const oldBody = JSON.stringify({ attention_id: 42, revision: 11, text: REPLY_TEXT })
    const newText = 'Please include the route in the smoke test.'
    const newBody = JSON.stringify({ text: newText })
    const expectReplyPosts = async (bodies) => {
      const recorded = (await requests()).filter(
        (entry) => entry.method === 'POST' && entry.path === `/api/v1/tasks/${TASK_ID}/reply`,
      )
      if (state.posts.length !== bodies.length || recorded.length !== bodies.length) {
        throw new Error(
          `expected ${bodies.length} reply POSTs, saw ${state.posts.length} in browser and ${recorded.length} on wire`,
        )
      }
      for (const [index, body] of bodies.entries()) {
        const sent = state.posts[index]
        const received = recorded[index]
        if (
          sent.body !== body ||
          received.body !== body ||
          !UUID_PATTERN.test(sent.key ?? '') ||
          received.idempotencyKey !== sent.key ||
          !hasSession(received) ||
          !received.contentType.startsWith('application/json')
        ) {
          throw new Error(`reply POST ${index + 1} had unexpected body, key, or authentication`)
        }
      }
    }

    typeInto(FRAME_390, input, REPLY_TEXT)
    clickIn(FRAME_390, button)
    await waitFor(() => freshRunning(12) && visibleText(blocked) !== '', Boolean)
    const diagnosticSelector = '[data-testid="action-error-message"]'
    const diagnostic = textOf(FRAME_390, diagnosticSelector)
    const problems = []
    if (!visibleText(diagnosticSelector)) problems.push('failure reason was not visible')
    if (!diagnostic.includes('could not be confirmed')) problems.push('no unconfirmed framing')
    if (!diagnostic.includes('outcome is unknown')) problems.push('no unknown-outcome framing')
    if (!diagnostic.includes('Failed to fetch')) problems.push('transport cause missing')
    if (diagnostic.includes('Idempotency-Key')) problems.push('original failure offered replay on an advanced task')
    assertBoundedSingleLine(problems, diagnostic)
    assertRedacted(problems, diagnostic)
    if (diagnostic.length > 280 || !diagnostic.endsWith('…')) problems.push('long transport cause was not clipped')
    if (diagnostic.includes(FIXTURE_PASSWORD)) problems.push('password echoed back')

    const guidance =
      "Send reply is paused because the previous attempt's outcome is unknown and the task changed " +
      '(revision 11 → 12). Review the refreshed task before sending a new instruction.'
    if (visibleText(blocked) !== guidance || visibleText('[data-testid="action-recovery"]') !== guidance) {
      problems.push('missing fresh-snapshot recovery guidance')
    }
    const draft = q(FRAME_390, input)
    if (!draft?.checkVisibility() || draft.value !== REPLY_TEXT || draft.disabled) {
      problems.push('original draft was not preserved in the editable textarea')
    }
    if (q(FRAME_390, '[data-testid="action-error-draft"]') !== null) problems.push('unexpected read-only draft')
    if (q(FRAME_390, '[data-testid="attention-card"]') !== null) problems.push('resolved attention still displayed')
    if (!q(FRAME_390, button)?.disabled || visibleText(button) !== 'Send reply') {
      problems.push('original draft did not disable the visible reply button')
    }
    if (q(FRAME_390, '[data-testid="action-retry-note"]') !== null)
      problems.push('stale replay note on an advanced task')
    if (state.appliedRevision !== 12) problems.push('fixture did not apply the original POST')
    if (state.detailGets !== 1) problems.push(`expected one readback GET, saw ${state.detailGets}`)
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    clickIn(FRAME_390, button)
    await expectReplyPosts([oldBody])

    // Changes to outer whitespace still express the same intent.
    const paddedOld = `  ${REPLY_TEXT}\n`
    typeInto(FRAME_390, input, paddedOld)
    await waitFor(() => q(FRAME_390, input)?.value === paddedOld && visibleText(blocked) === guidance, Boolean)
    if (!q(FRAME_390, button)?.disabled) throw new Error('whitespace-only edit enabled a replay')
    clickIn(FRAME_390, button)
    await expectReplyPosts([oldBody])

    typeInto(FRAME_390, input, `  ${newText}\n`)
    await waitFor(() => q(FRAME_390, button)?.disabled === false, Boolean)
    if (visibleText(blocked) !== '') throw new Error('new draft still showed the old reply block')
    clickIn(FRAME_390, button)
    await waitFor(
      () =>
        freshRunning(13) && q(FRAME_390, input)?.value === '' && q(FRAME_390, '[data-testid="action-error"]') === null,
      Boolean,
    )
    // Keep observing briefly after the second readback for automatic retries.
    await new Promise((resolvePromise) => setTimeout(resolvePromise, 800))
    await expectReplyPosts([oldBody, newBody])
    if (state.posts[0].key === state.posts[1].key) throw new Error('new draft reused the old idempotency key')
    if (state.detailGets !== 2) throw new Error(`expected two refresh GETs in total, saw ${state.detailGets}`)
    mark('m-lost-response', true, 'lost response reconciled, old reply blocked, new reply sent once')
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
    if (!hasSession(post)) problems.push('session cookie')
    if (!post.contentType.startsWith('application/json')) problems.push('content-type')
    if (!UUID_PATTERN.test(post.idempotencyKey ?? '')) problems.push('idempotency key')
    const body = JSON.parse(post.body)
    const expected = { attention_id: 42, revision: 11, text: REPLY_TEXT }
    if (JSON.stringify(body) !== JSON.stringify(expected)) problems.push('body ' + post.body)
    await waitFor(() => textOf(FRAME_390, '[data-testid="task-revision"]') === 'rev 12', Boolean)
    await waitFor(() => textOf(FRAME_390, '[data-testid="controls-state"]') === 'Running', Boolean)
    if (q(FRAME_390, '[data-testid="action-reply"]') === null) problems.push('running controls missing')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-write', true, 'legal write ok')
  } catch (error) {
    mark('m-write', false, 'write FAIL: ' + error.message)
  }
}

// --- Windowed run log: one bounded initial read, on-demand Older/Newer, -----
// --- explicit Go-to-live scans, parked SSE isolation, byte-budget cuts -----
//
// The console opens EVERY run with a single offset=0 page (mode "history"
// when more pages exist; only an ACTIVE run publishes its single page as
// live instead — asserted by flowActiveFollow above). History navigation is
// on-demand (Older/Newer one window at a time over absolute offsets), the
// tail is reached only through the explicit "Go to live" scan, and a
// scroll-away parks the live follow so later matching SSE events only raise
// the behind banner. The flows below drive the committed 10,000-line soak
// run (run 18) and the byte-budget run (run 16, multi-megabyte UTF-8 rows)
// on the desktop frame.

// Initial window: after the readiness/SSE barrier the soak run must arrive
// through exactly ONE authorized bounded read, render a bounded virtualized
// DOM at absolute range Lines 1–200, and ignore unrelated SSE plus matched
// SSE that carries no append (behind banner only, never a history scan).
async function flowWindowInit() {
  try {
    await waitForPage(FRAME_DESK)
    // Barrier: the frame's SSE stream is live BEFORE the soak run is
    // selected, so every later matched append is delivered by cursor.
    await waitFor(
      () => q(FRAME_DESK, '[data-testid="stream-status"]')?.getAttribute('data-state') ?? null,
      (state) => state === 'live',
    )
    await waitFor(() => domRowCount(FRAME_DESK) > 0, Boolean)
    await resetFixture()
    selectOption(FRAME_DESK, '[data-testid="run-select"]', '18')
    await waitFor(async () => (await soakReads()).length > 0, Boolean)
    await waitFor(() => rangeText(FRAME_DESK) === `Lines 1–${LOG_PAGE_SIZE}`, Boolean)
    await waitFor(
      () => textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes(`Soak output line 1 of ${SOAK_RUN_LINES}.`),
      Boolean,
    )
    // Settle so any unexpected extra read would surface before the audit.
    await delay(400)
    const problems = []
    const reads = await soakReads()
    if (reads.length !== 1) problems.push('expected exactly one soak read, saw ' + reads.length)
    if (reads[0]?.path !== `${SOAK_READ_PREFIX}offset=0&limit=${LOG_PAGE_SIZE}`) {
      problems.push('initial query ' + (reads[0]?.path ?? 'none'))
    }
    if (reads[0]?.method !== 'GET') problems.push('initial read not a GET')
    if (!hasSession(reads[0])) problems.push('initial read authorization')
    if (rangeText(FRAME_DESK) !== `Lines 1–${LOG_PAGE_SIZE}`) problems.push('range ' + rangeText(FRAME_DESK))
    const panelText = textOf(FRAME_DESK, '[data-testid="run-log-panel"]')
    if (panelText.includes(`Soak output line ${SOAK_RUN_LINES} of ${SOAK_RUN_LINES}.`)) {
      problems.push('initial window already reaches the tail')
    }
    const rows = domRowCount(FRAME_DESK)
    if (rows < 1 || rows > 60) problems.push('unbounded row DOM count: ' + rows)
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') === null) problems.push('Go to live missing in history mode')
    if (q(FRAME_DESK, '[data-testid="run-log-older"]')?.disabled !== true) problems.push('Older enabled at offset 0')
    if (q(FRAME_DESK, '[data-testid="run-log-newer"]')?.disabled !== false)
      problems.push('Newer disabled with pages left')
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') !== null)
      problems.push('Following live shown in history mode')
    if (q(FRAME_DESK, '[data-testid="run-log-behind"]') !== null) problems.push('behind banner without a matched event')

    // Unrelated SSE must not read the log nor refresh the detail snapshot.
    const baseline = await requests()
    await emit('unrelated')
    await delay(1200)
    const after = await requests()
    if (countMatching(after, isSoakRead) !== countMatching(baseline, isSoakRead)) {
      problems.push('unrelated event read the soak log')
    }
    if (countMatching(after, isDetailFetch) !== countMatching(baseline, isDetailFetch)) {
      problems.push('unrelated event refreshed the detail')
    }

    // A matched event without an append must only raise the behind banner.
    await emit('signal', 18)
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-behind"]') !== null, Boolean)
    if ((await soakReads()).length !== reads.length) problems.push('matched event scanned history')
    if (rangeText(FRAME_DESK) !== `Lines 1–${LOG_PAGE_SIZE}`) problems.push('matched event moved the window')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-window-init', true, 'window init ok')
  } catch (error) {
    mark('m-window-init', false, 'window init FAIL: ' + error.message)
  }
}

// Older/Newer are strictly on-demand: one absolute window per press, always
// contiguous with the current range, and they never move on their own.
async function flowWindowHistory() {
  try {
    await fetch('/qa/reset')
    const problems = []
    clickIn(FRAME_DESK, '[data-testid="run-log-newer"]')
    await waitFor(
      async () =>
        (await soakReads()).some((entry) => queryOf(entry.path) === `offset=${LOG_PAGE_SIZE}&limit=${LOG_PAGE_SIZE}`),
      Boolean,
    )
    await waitFor(() => rangeText(FRAME_DESK) === `Lines ${LOG_PAGE_SIZE + 1}–${2 * LOG_PAGE_SIZE}`, Boolean)
    const newerPanel = textOf(FRAME_DESK, '[data-testid="run-log-panel"]')
    if (!newerPanel.includes(`Soak output line ${LOG_PAGE_SIZE + 1} of ${SOAK_RUN_LINES}.`)) {
      problems.push('newer window lost line 201')
    }
    if (newerPanel.includes(`Soak output line 1 of ${SOAK_RUN_LINES}.`)) problems.push('newer kept the old window head')
    if (q(FRAME_DESK, '[data-testid="run-log-newer"]')?.disabled !== false)
      problems.push('Newer disabled with pages left')
    if (q(FRAME_DESK, '[data-testid="run-log-older"]')?.disabled !== false)
      problems.push('Older disabled at offset 200')
    if (q(FRAME_DESK, '[data-testid="run-log-behind"]') === null) problems.push('behind banner lost across navigation')

    clickIn(FRAME_DESK, '[data-testid="run-log-older"]')
    await waitFor(
      async () => (await soakReads()).some((entry) => queryOf(entry.path) === `offset=0&limit=${LOG_PAGE_SIZE}`),
      Boolean,
    )
    await waitFor(() => rangeText(FRAME_DESK) === `Lines 1–${LOG_PAGE_SIZE}`, Boolean)
    await waitFor(
      () => textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes(`Soak output line 1 of ${SOAK_RUN_LINES}.`),
      Boolean,
    )
    const reads = await soakReads()
    if (
      JSON.stringify(reads.map((entry) => queryOf(entry.path))) !==
      JSON.stringify([`offset=${LOG_PAGE_SIZE}&limit=${LOG_PAGE_SIZE}`, `offset=0&limit=${LOG_PAGE_SIZE}`])
    ) {
      problems.push('on-demand queries ' + JSON.stringify(reads.map((entry) => queryOf(entry.path))))
    }
    if (q(FRAME_DESK, '[data-testid="run-log-older"]')?.disabled !== true)
      problems.push('Older not disabled back at offset 0')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-window-history', true, 'window history ok')
  } catch (error) {
    mark('m-window-history', false, 'window history FAIL: ' + error.message)
  }
}

// Explicit "Go to live" must scan contiguous absolute pages from the known
// cursor to the final page (200 → … → 9800), then follow pinned appends with
// exactly one cursor read at the exact tail offset (10000).
async function flowWindowLive() {
  try {
    await fetch('/qa/reset')
    const problems = []
    clickIn(FRAME_DESK, '[data-testid="run-log-live"]')
    // The soak scan is fast, so only completion is required here; the
    // bounded scan-progress line itself is asserted on the slow multi-
    // megabyte scan in flowHeavyLive.
    await waitFor(
      () =>
        q(FRAME_DESK, '[data-testid="run-log-scan-progress"]') !== null ||
        q(FRAME_DESK, '[data-testid="run-log-following"]') !== null,
      Boolean,
      3000,
    )
    await waitFor(
      () => rangeText(FRAME_DESK) === `Lines ${SOAK_RUN_LINES - LOG_PAGE_SIZE + 1}–${SOAK_RUN_LINES}`,
      Boolean,
    )
    await waitFor(
      () =>
        textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes(
          `Soak output line ${SOAK_RUN_LINES} of ${SOAK_RUN_LINES}.`,
        ),
      Boolean,
    )
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') === null) problems.push('Following live missing at the tail')
    if (q(FRAME_DESK, '[data-testid="run-log-scan-progress"]') !== null) problems.push('scan progress stuck')
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') !== null)
      problems.push('Go to live still offered while following')
    const scanQueries = (await soakReads()).map((entry) => queryOf(entry.path))
    const expectedQueries = SOAK_SCAN_OFFSETS.map((offset) => `offset=${offset}&limit=${LOG_PAGE_SIZE}`)
    if (JSON.stringify(scanQueries) !== JSON.stringify(expectedQueries)) {
      problems.push('scan queries ' + JSON.stringify(scanQueries))
    }
    if (domRowCount(FRAME_DESK) > 60) problems.push('unbounded rows during scan: ' + domRowCount(FRAME_DESK))
    await waitFor(() => isPinned(FRAME_DESK), Boolean, 3000)

    // A matching append while pinned: exactly one cursor read at the tail.
    await emit('progress', 18)
    await waitFor(
      async () =>
        (await soakReads()).some((entry) => queryOf(entry.path) === `offset=${SOAK_RUN_LINES}&limit=${LOG_PAGE_SIZE}`),
      Boolean,
    )
    await waitFor(() => rangeText(FRAME_DESK) === PINNED_RANGE, Boolean)
    await waitFor(() => isPinned(FRAME_DESK), Boolean, 3000)
    await waitFor(() => textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes(APPENDED_PROGRESS_TEXT), Boolean)
    const pinnedQueries = (await soakReads()).map((entry) => queryOf(entry.path))
    if (pinnedQueries.at(-1) !== `offset=${SOAK_RUN_LINES}&limit=${LOG_PAGE_SIZE}`) {
      problems.push('pin query ' + pinnedQueries.at(-1))
    }
    if (pinnedQueries.length !== SOAK_SCAN_OFFSETS.length + 1)
      problems.push('unexpected pin reads: ' + pinnedQueries.length)
    if (domRowCount(FRAME_DESK) > 60) problems.push('unbounded rows after append: ' + domRowCount(FRAME_DESK))
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-window-live', true, 'window live ok')
  } catch (error) {
    mark('m-window-live', false, 'window live FAIL: ' + error.message)
  }
}

// Scrolling away from the tail parks the live follow: the parked window keeps
// its absolute range, its rendered viewport stays put, and a matching SSE
// append only raises the behind banner — no movement, no log read. Genuine
// scroll behavior is driven via scrollTop (each assignment fires a real
// scroll event through the panel's onScroll park handler); the parked tail
// row itself sits outside the virtualized DOM, so stability is asserted over
// the actually rendered first visible row instead of appended text.
async function flowWindowPark() {
  try {
    const problems = []
    const readsBefore = (await soakReads()).length
    const scroller = scrollEl(FRAME_DESK)
    scroller.dispatchEvent(new (win(FRAME_DESK).Event)('scroll'))
    scroller.scrollTop = 0
    await waitFor(
      () => {
        const el = scrollEl(FRAME_DESK)
        if (q(FRAME_DESK, '[data-testid="run-log-live"]') === null && el.scrollTop > 0) el.scrollTop = 0
        return q(FRAME_DESK, '[data-testid="run-log-live"]') !== null
      },
      Boolean,
      3000,
    )
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') !== null) problems.push('still following after parking')
    // The virtualizer can snap the viewport back once during the first
    // scroll, so seek the top again once parked mode is observed.
    scroller.scrollTop = 0
    await waitFor(
      () => scroller.scrollTop <= 8 && rowByOffset(FRAME_DESK, SOAK_RUN_LINES - LOG_PAGE_SIZE + 1) !== undefined,
      Boolean,
      2000,
    )
    if (rangeText(FRAME_DESK) !== PINNED_RANGE) problems.push('park moved the range to ' + rangeText(FRAME_DESK))
    if (q(FRAME_DESK, '[data-testid="run-log-behind"]') !== null) problems.push('behind banner before any parked event')

    // Let the virtualizer settle its measurements after the genuine scroll:
    // two consecutive identical samples of scrollTop and the first rendered
    // absolute row anchor the reading position.
    const sample = () => {
      const el = scrollEl(FRAME_DESK)
      const viewport = el.getBoundingClientRect()
      let first = null
      for (const row of qa(FRAME_DESK, '[data-testid="run-log-row"]')) {
        const top = Math.round(row.getBoundingClientRect().top)
        if (top < Math.floor(viewport.top) - 1 || top > viewport.bottom) continue
        const offset = Number(row.getAttribute('data-line-offset'))
        if (first === null || offset < first.offset) first = { offset, text: row.textContent }
      }
      return { scrollTop: Math.round(el.scrollTop), first }
    }
    let previous = null
    const anchor = await waitFor(
      () => {
        const current = sample()
        if (
          current.first !== null &&
          previous !== null &&
          previous.first !== null &&
          current.scrollTop === previous.scrollTop &&
          current.first.offset === previous.first.offset &&
          current.first.text === previous.first.text
        ) {
          return current
        }
        previous = current
        return null
      },
      Boolean,
      3000,
    )

    // Matching SSE while parked: banner only — no read, no movement.
    await emit('progress', 18)
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-behind"]') !== null, Boolean)
    await delay(700)
    if ((await soakReads()).length !== readsBefore) problems.push('parked event issued a log read')
    if (rangeText(FRAME_DESK) !== PINNED_RANGE) problems.push('parked event moved the range')
    const settled = sample()
    if (settled.scrollTop !== anchor.scrollTop) problems.push('parked event moved the scroll position')
    if (settled.first === null || settled.first.offset !== anchor.first.offset) {
      problems.push('parked event moved the rendered window head')
    } else if (settled.first.text !== anchor.first.text) {
      problems.push('parked event changed the rendered rows')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') === null) problems.push('Go to live missing while parked')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-window-park', true, 'window park ok')
  } catch (error) {
    mark('m-window-park', false, 'window park FAIL: ' + error.message)
  }
}

// The finished marker appends while parked (still no read); the explicit
// Go-to-live then scans exactly one contiguous page from the parked window
// end to the finished tail.
async function flowWindowFinish() {
  try {
    const problems = []
    const readsBefore = (await soakReads()).length
    await emit('finish', 18)
    await delay(300)
    if ((await soakReads()).length !== readsBefore) problems.push('parked finish event issued a log read')
    await fetch('/qa/reset')
    clickIn(FRAME_DESK, '[data-testid="run-log-live"]')
    await waitFor(
      async () =>
        (await soakReads()).some(
          (entry) => queryOf(entry.path) === `offset=${SOAK_RUN_LINES + 1}&limit=${LOG_PAGE_SIZE}`,
        ),
      Boolean,
    )
    await waitFor(() => rangeText(FRAME_DESK) === RESCAN_FINISHED_RANGE, Boolean)
    await waitFor(() => textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes('Run finished cleanly.'), Boolean)
    const finishQueries = (await soakReads()).map((entry) => queryOf(entry.path))
    if (JSON.stringify(finishQueries) !== JSON.stringify([`offset=${SOAK_RUN_LINES + 1}&limit=${LOG_PAGE_SIZE}`])) {
      problems.push('finish scan queries ' + JSON.stringify(finishQueries))
    }
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') === null)
      problems.push('Following live missing at the finished tail')
    await waitFor(() => isPinned(FRAME_DESK), Boolean, 3000)
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-window-finish', true, 'window finish ok')
  } catch (error) {
    mark('m-window-finish', false, 'window finish FAIL: ' + error.message)
  }
}

// --- F4 default-follow: an ACTIVE selected run keeps following ---------------
// The actually running multi-page fixture (run 17, status running, three
// pages) opens through exactly ONE bounded initial GET whose single page is
// published as live ("Following live", auto-pinned to line 200, no scan).
// The next real matching main-SSE run.progress then walks the recorded GET
// cursors 200 → 400 (the tail page includes the raced append) WITHOUT any
// click on Go to live, and stays inside the range/DOM bounds. The
// run.finished append follows by cursor too, and the resulting status-only
// running→done refresh (the fixture flips the run) resets nothing: no second
// offset=0 read, retained follow intent, bounded DOM. Scrolling away then
// parks: a real matching signal frame afterwards only raises the behind
// banner — same range, same scroll position, no additional GET.
const ACTIVE_CATCH_UP_RANGE = `Lines ${ACTIVE_RUN_LINES - LOG_PAGE_SIZE + 2}–${ACTIVE_RUN_LINES + 1}`
const ACTIVE_FINISHED_RANGE = `Lines ${ACTIVE_RUN_LINES - LOG_PAGE_SIZE + 3}–${ACTIVE_RUN_LINES + 2}`
const ACTIVE_STATUS_BADGE = `[data-testid="run-item"][data-run-id="${ACTIVE_RUN_ID}"] [data-status]`
async function flowActiveFollow() {
  try {
    await waitForPage(FRAME_DESK)
    // Barrier: the frame's main SSE stream is live BEFORE the active run is
    // selected, so every later matched frame is delivered for real.
    await waitFor(
      () => q(FRAME_DESK, '[data-testid="stream-status"]')?.getAttribute('data-state') ?? null,
      (state) => state === 'live',
    )
    await resetFixture()
    selectOption(FRAME_DESK, '[data-testid="run-select"]', String(ACTIVE_RUN_ID))
    await waitFor(async () => (await activeReads()).length > 0, Boolean)
    await waitFor(() => rangeText(FRAME_DESK) === `Lines 1–${LOG_PAGE_SIZE}`, Boolean)
    // The live first page auto-pins to its tail: wait for the pinned position
    // and the actually rendered virtual tail row (line 200), not line 1.
    await waitFor(() => isPinned(FRAME_DESK), Boolean, 3000)
    await waitFor(
      () =>
        textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes(
          `Active soak output line ${LOG_PAGE_SIZE} of ${ACTIVE_RUN_LINES}.`,
        ),
      Boolean,
    )
    // The app's own snapshot must show the run as running before any event.
    await waitFor(() => textOf(FRAME_DESK, ACTIVE_STATUS_BADGE) === 'running', Boolean)
    // Settle so an unexpected open-time scan would surface before the audit.
    await delay(400)
    const problems = []
    const initial = await activeReads()
    if (initial.length !== 1) problems.push('expected exactly one bounded initial read, saw ' + initial.length)
    if (initial[0]?.path !== `${ACTIVE_READ_PREFIX}offset=0&limit=${LOG_PAGE_SIZE}`) {
      problems.push('initial query ' + (initial[0]?.path ?? 'none'))
    }
    if (initial[0]?.method !== 'GET') problems.push('initial read not a GET')
    if (!hasSession(initial[0])) problems.push('initial read authorization')
    if (rangeText(FRAME_DESK) !== `Lines 1–${LOG_PAGE_SIZE}`) problems.push('open range ' + rangeText(FRAME_DESK))
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') === null) {
      problems.push('Following live missing on the first active page')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') !== null) {
      problems.push('Go to live offered while the first page is already live')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-behind"]') !== null) {
      problems.push('behind banner without a matched event')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-scan-progress"]') !== null) {
      problems.push('scan progress at open (initial must stay bounded)')
    }

    // One real matching main-SSE progress frame (with its fixture append):
    // the console must catch up over the server cursors on its own.
    await emit('progress', ACTIVE_RUN_ID)
    await waitFor(
      async () => (await activeQueries()).includes(`offset=${2 * LOG_PAGE_SIZE}&limit=${LOG_PAGE_SIZE}`),
      Boolean,
    )
    await waitFor(() => rangeText(FRAME_DESK) === ACTIVE_CATCH_UP_RANGE, Boolean)
    // Settle the virtual rows before inspecting rendered progress text.
    await waitFor(() => isPinned(FRAME_DESK), Boolean, 3000)
    const catchUpQueries = await activeQueries()
    const expectedCatchUp = [0, 1, 2].map((page) => `offset=${page * LOG_PAGE_SIZE}&limit=${LOG_PAGE_SIZE}`)
    if (JSON.stringify(catchUpQueries) !== JSON.stringify(expectedCatchUp)) {
      problems.push('catch-up queries ' + JSON.stringify(catchUpQueries))
    }
    if (!textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes(APPENDED_PROGRESS_TEXT)) {
      problems.push('raced append missing from the followed tail window')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-scan-progress"]') !== null) {
      problems.push('scan progress stuck after the catch-up')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') !== null) {
      problems.push('Go to live still offered while default-following')
    }
    if (domRowCount(FRAME_DESK) > 60) problems.push('unbounded rows after catch-up: ' + domRowCount(FRAME_DESK))

    // run.finished appends the final entry and flips the fixture run to done:
    // one cursor read, retained intent, and the status-only snapshot refresh
    // (running → done) must not reset window, intent or resources.
    await emit('finish', ACTIVE_RUN_ID)
    await waitFor(() => textOf(FRAME_DESK, ACTIVE_STATUS_BADGE) === 'done', Boolean)
    await waitFor(
      async () => (await activeQueries()).at(-1) === `offset=${ACTIVE_RUN_LINES + 1}&limit=${LOG_PAGE_SIZE}`,
      Boolean,
    )
    await waitFor(() => rangeText(FRAME_DESK) === ACTIVE_FINISHED_RANGE, Boolean)
    await waitFor(() => textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes('Run finished cleanly.'), Boolean)
    const finishQueries = await activeQueries()
    if (
      JSON.stringify(finishQueries) !==
      JSON.stringify([...expectedCatchUp, `offset=${ACTIVE_RUN_LINES + 1}&limit=${LOG_PAGE_SIZE}`])
    ) {
      problems.push('finish queries ' + JSON.stringify(finishQueries))
    }
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') === null) problems.push('Following live lost after finish')
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') !== null) problems.push('Go to live reappeared after finish')
    await waitFor(() => isPinned(FRAME_DESK), Boolean, 3000)
    if (domRowCount(FRAME_DESK) > 60) problems.push('unbounded rows after finish: ' + domRowCount(FRAME_DESK))

    // Scrolling away parks the finished run. A real matching signal frame
    // (no append) must only raise the behind banner: same range, same scroll
    // position, no additional GET, and still no Go-to-live click.
    const scroller = scrollEl(FRAME_DESK)
    scroller.scrollTop = 0
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-live"]') !== null, Boolean, 3000)
    // The virtualizer can snap the viewport back to its tail once during the
    // first scroll, so seek the top again once parked mode is observed.
    scroller.scrollTop = 0
    await waitFor(() => scroller.scrollTop <= 8, Boolean, 3000)
    const parkedRange = rangeText(FRAME_DESK)
    const parkedScrollTop = Math.round(scrollEl(FRAME_DESK).scrollTop)
    const readsBefore = (await activeReads()).length
    await emit('signal', ACTIVE_RUN_ID)
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-behind"]') !== null, Boolean)
    await delay(700)
    if ((await activeReads()).length !== readsBefore) problems.push('parked signal event issued a log read')
    if (rangeText(FRAME_DESK) !== parkedRange) {
      problems.push('parked signal moved the range to ' + rangeText(FRAME_DESK))
    }
    if (Math.abs(Math.round(scrollEl(FRAME_DESK).scrollTop) - parkedScrollTop) > 2) {
      problems.push('parked signal moved the scroll position')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') !== null) {
      problems.push('parked signal resumed following')
    }
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') === null) problems.push('Go to live missing while parked')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-active-follow', true, 'active follow ok')
  } catch (error) {
    mark('m-active-follow', false, 'active follow FAIL: ' + error.message)
  }
}

// Byte-budget run, initial window: the single bounded read crosses the 2 MiB
// window budget mid-page, so the API must cancel the buffered stream early,
// retain exactly the first multi-megabyte row, and offer history recovery.
async function flowHeavyInit() {
  try {
    installLogTransport(FRAME_DESK)
    await fetch('/qa/reset')
    selectOption(FRAME_DESK, '[data-testid="run-select"]', String(HEAVY_RUN_ID))
    await waitFor(() => rangeText(FRAME_DESK) === 'Lines 1–1', Boolean)
    await waitFor(() => buttonByText(FRAME_DESK, 'Download full NDJSON line 1') !== null, Boolean)
    await delay(300)
    const problems = []
    const reads = logRecords(FRAME_DESK, HEAVY_RUN_ID)
    if (reads.length !== 1) problems.push('expected one buffered heavy read, saw ' + reads.length)
    const read = reads[0]
    if (read?.path !== `${HEAVY_READ_PREFIX}offset=0&limit=${LOG_PAGE_SIZE}`)
      problems.push('heavy initial query ' + read?.path)
    if (read?.canceledEarly !== true) problems.push('window byte cut did not cancel the stream early')
    if (read?.servedBytes < HEAVY_ROW_BYTES[0]) problems.push('consumed ' + read?.servedBytes + ' below one full row')
    if (read?.servedBytes > RUN_LOG_WINDOW_BYTES + 2 * REPLAY_CHUNK_BYTES) {
      problems.push('consumed ' + read?.servedBytes + ' beyond the window budget')
    }
    if (read?.servedBytes >= read?.wireBytes) problems.push('API consumed the whole wire without a cut')
    if (read?.wireBytes < HEAVY_RUN_LINE_COUNT * HEAVY_ROW_BYTES[0])
      problems.push('wire too small for five rows: ' + read?.wireBytes)
    // The identical real request must have reached the fixture.
    const wire = await heavyReads()
    if (wire.length !== 1 || queryOf(wire[0]?.path ?? '') !== `offset=0&limit=${LOG_PAGE_SIZE}`) {
      problems.push('fixture saw heavy queries ' + JSON.stringify(wire.map((entry) => queryOf(entry.path))))
    }
    if (!hasSession(wire[0])) problems.push('heavy read authorization')
    if (rangeText(FRAME_DESK) !== 'Lines 1–1') problems.push('range ' + rangeText(FRAME_DESK))
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') === null) problems.push('Go to live missing after the cut')
    if (q(FRAME_DESK, '[data-testid="run-log-following"]') !== null) problems.push('Following live after a cut page')
    if (q(FRAME_DESK, '[data-testid="run-log-older"]')?.disabled !== true) problems.push('Older enabled at offset 0')
    if (q(FRAME_DESK, '[data-testid="run-log-newer"]')?.disabled !== false)
      problems.push('Newer disabled after a cut page')
    if (domRowCount(FRAME_DESK) > 60) problems.push('unbounded rows: ' + domRowCount(FRAME_DESK))
    const raw0 = heavyRunLineRaw(0)
    const pre = q(FRAME_DESK, '[data-testid="run-log-row"] pre')
    if (pre?.textContent !== raw0.slice(0, 1024) + '…') problems.push('truncated raw prefix mismatch')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-heavy-init', true, 'heavy init ok')
  } catch (error) {
    mark('m-heavy-init', false, 'heavy init FAIL: ' + error.message)
  }
}

// Byte-budget run, explicit live scan: every multi-megabyte page is cut at
// its first row boundary, the bounded scan progress line renders between
// pages, and the scan walks contiguous offsets 1→2→3→4 to the final row.
async function flowHeavyLive() {
  try {
    await fetch('/qa/reset')
    const readsBefore = logRecords(FRAME_DESK, HEAVY_RUN_ID).length
    clickIn(FRAME_DESK, '[data-testid="run-log-live"]')
    // Multi-megabyte pages make the scan observably slow: the bounded
    // progress line with its current absolute cursor must appear.
    // A quick 20ms poll cannot miss the bounded progress line even when a
    // multi-megabyte page resolves fast.
    let progressText = null
    const progressDeadline = performance.now() + 4000
    while (progressText === null && performance.now() < progressDeadline) {
      const text = textOf(FRAME_DESK, '[data-testid="run-log-scan-progress"]')
      if (/Finding live tail… Read through line \d+\./.test(text)) progressText = text
      else await delay(20)
    }
    if (progressText === null) throw new Error('bounded scan progress line never rendered')
    await waitFor(() => rangeText(FRAME_DESK) === `Lines ${HEAVY_RUN_LINE_COUNT}–${HEAVY_RUN_LINE_COUNT}`, Boolean)
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-following"]') !== null, Boolean)
    const problems = []
    if (!/Read through line \d+\./.test(progressText)) problems.push('scan progress ' + progressText)
    if (q(FRAME_DESK, '[data-testid="run-log-scan-progress"]') !== null) problems.push('scan progress stuck')
    const reads = logRecords(FRAME_DESK, HEAVY_RUN_ID).slice(readsBefore)
    const queries = reads.map((entry) => queryOf(entry.path))
    const expected = [1, 2, 3, 4].map((offset) => `offset=${offset}&limit=${LOG_PAGE_SIZE}`)
    if (JSON.stringify(queries) !== JSON.stringify(expected)) problems.push('scan queries ' + JSON.stringify(queries))
    for (let index = 0; index < 3; index += 1) {
      const page = reads[index]
      if (page?.canceledEarly !== true) problems.push('scan page ' + (index + 1) + ' was not cut early')
      if (page?.servedBytes < HEAVY_ROW_BYTES[index])
        problems.push('scan page ' + (index + 1) + ' consumed below one row')
      if (page?.servedBytes > RUN_LOG_WINDOW_BYTES + 2 * REPLAY_CHUNK_BYTES) {
        problems.push('scan page ' + (index + 1) + ' consumed ' + page?.servedBytes + ' beyond the window budget')
      }
      if (page?.servedBytes >= page?.wireBytes) problems.push('scan page ' + (index + 1) + ' consumed the whole wire')
    }
    if (reads[3]?.canceledEarly !== false) problems.push('final scan page reported a cut')
    const wire = await heavyReads()
    if (JSON.stringify(wire.map((entry) => queryOf(entry.path))) !== JSON.stringify(expected)) {
      problems.push('fixture scan queries ' + JSON.stringify(wire.map((entry) => queryOf(entry.path))))
    }
    if (domRowCount(FRAME_DESK) > 60) problems.push('unbounded rows: ' + domRowCount(FRAME_DESK))
    if (!rowByOffset(FRAME_DESK, HEAVY_RUN_LINE_COUNT - 1))
      problems.push('final row not rendered at its absolute offset')
    if (buttonByText(FRAME_DESK, `Download full NDJSON line ${HEAVY_RUN_LINE_COUNT}`) === null) {
      problems.push('line ' + HEAVY_RUN_LINE_COUNT + ' download missing')
    }
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-heavy-live', true, 'heavy live ok')
  } catch (error) {
    mark('m-heavy-live', false, 'heavy live FAIL: ' + error.message)
  }
}

// Byte-budget run, history recovery: Older walks the skipped rows with
// narrowing byte-bounded pages (offset=0&limit=4 → 1&3 → 2&2 → 3&1), Newer
// resumes at the exact window end, and the heavy Markdown prompt loads once.
async function flowHeavyHistory() {
  try {
    await fetch('/qa/reset')
    const readsBefore = logRecords(FRAME_DESK, HEAVY_RUN_ID).length
    clickIn(FRAME_DESK, '[data-testid="run-log-older"]')
    await waitFor(
      () => rangeText(FRAME_DESK) === `Lines ${HEAVY_RUN_LINE_COUNT - 1}–${HEAVY_RUN_LINE_COUNT - 1}`,
      Boolean,
    )
    const problems = []
    const olderQueries = ['offset=0&limit=4', 'offset=1&limit=3', 'offset=2&limit=2', 'offset=3&limit=1']
    const olderReads = logRecords(FRAME_DESK, HEAVY_RUN_ID).slice(readsBefore)
    if (JSON.stringify(olderReads.map((entry) => queryOf(entry.path))) !== JSON.stringify(olderQueries)) {
      problems.push('older queries ' + JSON.stringify(olderReads.map((entry) => queryOf(entry.path))))
    }
    for (let index = 0; index < 3; index += 1) {
      const page = olderReads[index]
      if (page?.canceledEarly !== true) problems.push('older page ' + index + ' was not cut early')
      if (page?.servedBytes > RUN_LOG_WINDOW_BYTES + 2 * REPLAY_CHUNK_BYTES) {
        problems.push('older page ' + index + ' consumed ' + page?.servedBytes + ' beyond the window budget')
      }
      if (page?.servedBytes >= page?.wireBytes) problems.push('older page ' + index + ' consumed the whole wire')
    }
    if (olderReads[3]?.canceledEarly !== false) problems.push('older final page reported a cut')
    if (buttonByText(FRAME_DESK, `Download full NDJSON line ${HEAVY_RUN_LINE_COUNT - 1}`) === null) {
      problems.push('recovered row ' + (HEAVY_RUN_LINE_COUNT - 1) + ' not rendered')
    }
    clickIn(FRAME_DESK, '[data-testid="run-log-newer"]')
    await waitFor(() => rangeText(FRAME_DESK) === `Lines ${HEAVY_RUN_LINE_COUNT}–${HEAVY_RUN_LINE_COUNT}`, Boolean)
    const allReads = logRecords(FRAME_DESK, HEAVY_RUN_ID).slice(readsBefore)
    if (allReads.at(-1)?.path !== `${HEAVY_READ_PREFIX}offset=${HEAVY_RUN_LINE_COUNT - 1}&limit=${LOG_PAGE_SIZE}`) {
      problems.push('newer query ' + allReads.at(-1)?.path)
    }
    if (allReads.at(-1)?.canceledEarly !== false) problems.push('newer page reported a cut')
    if (q(FRAME_DESK, '[data-testid="run-log-newer"]')?.disabled !== true) problems.push('Newer enabled at the tail')
    if (q(FRAME_DESK, '[data-testid="run-log-live"]') === null)
      problems.push('Go to live missing in history at the tail')
    if (buttonByText(FRAME_DESK, `Download full NDJSON line ${HEAVY_RUN_LINE_COUNT}`) === null) {
      problems.push('newer did not recover the final row')
    }
    buttonByText(FRAME_DESK, 'Prompt').click()
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-prompt"] h1') !== null, Boolean)
    if (!textOf(FRAME_DESK, '[data-testid="run-log-prompt"]').includes(`Prompt for run ${HEAVY_RUN_ID}`)) {
      problems.push('heavy prompt missing')
    }
    const promptReads = (await requests()).filter((entry) =>
      entry.path.endsWith(`/runs/${HEAVY_RUN_ID}/logs?prompt=true`),
    )
    if (promptReads.length !== 1) problems.push('heavy prompt reads ' + promptReads.length)
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-heavy-history', true, 'heavy history ok')
  } catch (error) {
    mark('m-heavy-history', false, 'heavy history FAIL: ' + error.message)
  }
}

// Exact raw compatibility for an oversized row: the downloaded NDJSON line
// must carry the byte-exact multi-megabyte UTF-8 wire row, and both view
// renderings must show its exact truncated prefix.
async function flowHeavyDownload() {
  try {
    installDownloadRecorder(FRAME_DESK)
    buttonByText(FRAME_DESK, 'Trace').click()
    await waitFor(() => buttonByText(FRAME_DESK, `Download full NDJSON line ${HEAVY_RUN_LINE_COUNT}`) !== null, Boolean)
    const problems = []
    const raw = heavyRunLineRaw(HEAVY_RUN_LINE_COUNT - 1)
    const expected = encoder.encode(raw + '\n')
    buttonByText(FRAME_DESK, `Download full NDJSON line ${HEAVY_RUN_LINE_COUNT}`).click()
    const download = await waitFor(
      () => win(FRAME_DESK).__qaDownloads?.find((entry) => entry.blob?.size === expected.length) ?? null,
      Boolean,
    )
    const bytes = new Uint8Array(await download.blob.arrayBuffer())
    let identical = bytes.length === expected.length
    for (let index = 0; identical && index < expected.length; index += 1) {
      if (bytes[index] !== expected[index]) identical = false
    }
    if (!identical) problems.push('downloaded row bytes differ from the fixture wire line')
    buttonByText(FRAME_DESK, 'NDJSON').click()
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-row"] pre') !== null, Boolean)
    const pre = q(FRAME_DESK, '[data-testid="run-log-row"] pre')
    if (pre?.textContent !== raw.slice(0, 1024) + '…') problems.push('ndjson truncated prefix mismatch')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-heavy-download', true, 'heavy download ok')
  } catch (error) {
    mark('m-heavy-download', false, 'heavy download FAIL: ' + error.message)
  }
}

// Run switches must drop the inactive resource and refetch it on return:
// switching to run 20 exercises the exact raw NDJSON row and Markdown prompt
// again, and switching back to the byte-budget run must re-run the bounded
// cut from offset 0.
async function flowHeavySwitch() {
  try {
    await fetch('/qa/reset')
    const problems = []
    const heavyBefore = (await heavyReads()).length
    const run20Reads = async () =>
      (await requests()).filter((entry) => entry.path.startsWith(`/api/v1/tasks/${TASK_ID}/runs/20/logs?`))
    const run20Before = (await run20Reads()).length
    selectOption(FRAME_DESK, '[data-testid="run-select"]', '20')
    await waitFor(() => rangeText(FRAME_DESK) === 'Lines 1–5', Boolean)
    await waitFor(
      () => textOf(FRAME_DESK, '[data-testid="run-log-panel"]').includes('Findings recorded in the review report.'),
      Boolean,
    )
    let reads20 = await run20Reads()
    if (reads20.length !== run20Before + 1) problems.push('run 20 refetch reads ' + (reads20.length - run20Before))
    if (!reads20.some((entry) => queryOf(entry.path) === `offset=0&limit=${LOG_PAGE_SIZE}`))
      problems.push('run 20 refetch query')
    buttonByText(FRAME_DESK, 'NDJSON').click()
    await waitFor(() => domRowCount(FRAME_DESK) === 5, Boolean)
    const row = rowByOffset(FRAME_DESK, 4)
    if (row?.querySelector('pre')?.textContent !== runLineRaw(20, 4)) problems.push('run 20 raw NDJSON row mismatch')
    buttonByText(FRAME_DESK, 'Prompt').click()
    await waitFor(() => q(FRAME_DESK, '[data-testid="run-log-prompt"] h1') !== null, Boolean)
    if (!textOf(FRAME_DESK, '[data-testid="run-log-prompt"]').includes('Prompt for run 20'))
      problems.push('run 20 prompt missing')
    reads20 = await run20Reads()
    if (reads20.filter((entry) => queryOf(entry.path) === 'prompt=true').length !== 1)
      problems.push('run 20 prompt reads')

    const instrumentedBefore = logRecords(FRAME_DESK, HEAVY_RUN_ID).length
    selectOption(FRAME_DESK, '[data-testid="run-select"]', String(HEAVY_RUN_ID))
    await waitFor(() => rangeText(FRAME_DESK) === 'Lines 1–1', Boolean)
    const wire = await heavyReads()
    if (wire.length !== heavyBefore + 1) problems.push('heavy refetch reads ' + (wire.length - heavyBefore))
    if (queryOf(wire.at(-1)?.path ?? '') !== `offset=0&limit=${LOG_PAGE_SIZE}`) problems.push('heavy refetch query')
    const instrumented = logRecords(FRAME_DESK, HEAVY_RUN_ID)
    if (instrumented.length !== instrumentedBefore + 1 || instrumented.at(-1)?.canceledEarly !== true) {
      problems.push('heavy refetch did not cut at the window budget again')
    }
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-heavy-switch', true, 'heavy switch ok')
  } catch (error) {
    mark('m-heavy-switch', false, 'heavy switch FAIL: ' + error.message)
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

// --- Verdict review report on the isolated ready_to_merge fixture ----------
// Mounts the merge viewpoint on demand: qa-task-merge is a static read-only
// fixture (ready_to_merge, reviewed_sha, open matching attention, no runs)
// whose review_report is the daemon-persisted ORIGINAL verdict text — the
// exact ```json LF fence with outer whitespace. The page must render
// decisionBrief then summary as real Markdown through the hardened
// Streamdown, keep Approve Merge enabled, and fail if either block is
// missing or any raw JSON leaks through. The legacy qa-task-270 review flow
// above stays untouched.
async function flowVerdictReview() {
  try {
    FRAME_MERGE.src = '/tasks/' + MERGE_TASK_ID
    await waitFor(() => q(FRAME_MERGE, '[data-testid="task-detail-page"]'), Boolean)
    const problems = []
    // Enabled Approve Merge + the matching ready_to_merge attention card
    // prove the live gating without any extra fixture API fetch.
    const approve = await waitFor(() => q(FRAME_MERGE, '[data-testid="action-approve_merge"]'), Boolean)
    if (approve.disabled) problems.push('Approve Merge control is disabled')
    const attentionCard = q(FRAME_MERGE, '[data-testid="attention-card"]')
    if (!attentionCard || attentionCard.getAttribute('data-kind') !== 'ready_to_merge')
      problems.push('no open ready_to_merge attention card')
    const report = q(FRAME_MERGE, '[data-testid="review-report"]')
    if (!report) problems.push('missing review report section')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    // Streamdown renders asynchronously (lazy chunk); wait for both blocks.
    const briefBox = await waitFor(() => q(FRAME_MERGE, '[data-testid="review-report-brief"]'), Boolean)
    const summaryBox = await waitFor(() => q(FRAME_MERGE, '[data-testid="review-report-summary"]'), Boolean)
    const hasHeading = (box, text) => [...box.querySelectorAll('h1,h2,h3,h4')].some((el) => el.textContent === text)
    await waitFor(
      () => hasHeading(briefBox, MERGE_DECISION_HEADING) && hasHeading(summaryBox, MERGE_APPENDIX_HEADING),
      Boolean,
    )
    // Actual Markdown heading DOM, decisionBrief BEFORE summary.
    if (!hasHeading(briefBox, MERGE_DECISION_HEADING))
      problems.push('no rendered ' + MERGE_DECISION_HEADING + ' heading')
    if (!hasHeading(summaryBox, MERGE_APPENDIX_HEADING))
      problems.push('no rendered ' + MERGE_APPENDIX_HEADING + ' heading')
    if (!(briefBox.compareDocumentPosition(summaryBox) & Node.DOCUMENT_POSITION_FOLLOWING))
      problems.push('decision brief does not precede the technical appendix')
    // Formatted decision brief body: bold verdict + the ordered rationale.
    if (
      ![...briefBox.querySelectorAll('[data-streamdown="strong"], strong')].some((el) => el.textContent === 'Approve')
    )
      problems.push('no rendered strong Approve in the decision brief')
    const briefItems = [...briefBox.querySelectorAll('ol li')].map((el) => el.textContent)
    if (briefItems.length !== 2 || !briefItems[0].startsWith('Required checks finished green'))
      problems.push('decision brief ordered rationale missing')
    // Formatted technical appendix body: list items, inline code and the
    // absolute link the console's URL transform keeps.
    if (summaryBox.querySelectorAll('ul li').length !== 3) problems.push('appendix list items missing')
    const inlineCode = [...summaryBox.querySelectorAll('code')].map((el) => el.textContent)
    if (!inlineCode.includes('COMPLETE') || !inlineCode.includes('NORMAL'))
      problems.push('appendix inline code missing')
    if (![...summaryBox.querySelectorAll('[data-streamdown="link"]')].some((el) => el.textContent === 'issue contract'))
      problems.push('appendix link missing')
    // Raw persisted JSON must never leak through a recognized verdict.
    const reportText = report.textContent
    if (/```|breakerState|scopeAudit|structuredFindings|decisionBrief|"decision"|"baseline"/.test(reportText))
      problems.push('raw verdict JSON leaked into the rendered report')
    if (problems.length > 0) throw new Error('problems: ' + problems.join('; '))
    mark('m-verdict-review', true, 'verdict review ok')
  } catch (error) {
    mark('m-verdict-review', false, 'verdict review FAIL: ' + error.message)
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
    // consumes the whole column height via flex. The toolbar height varies
    // with wrapped navigation controls, so assert by geometry: the scroll
    // region keeps a usable minimum height and its bottom sits within the
    // panel's 1px border allowance (2 CSS px) of the panel bottom.
    const fillsColumn = (panel, scroll) =>
      scroll !== undefined && panel !== undefined && Math.abs(scroll.bottom - panel.bottom) <= 2
    if (!fillsColumn(logs, logScroll)) problems.push('log does not fill its column')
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
    if (!restoredLogs || !restoredScroll || restoredScroll.height < 300 || !fillsColumn(restoredLogs, restoredScroll)) {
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
$('btn-stream-resume').addEventListener('click', () => void flowStreamResume())
$('btn-actor').addEventListener('click', () => void flowActor())
$('btn-select').addEventListener('click', () => void flowSelect())
$('btn-hierarchy').addEventListener('click', () => void flowHierarchy())
$('btn-conflict409').addEventListener('click', () => void flowConflict409())
$('btn-replay500').addEventListener('click', () => void flowReplay500())
$('btn-lost-response').addEventListener('click', () => void flowLostResponse())
$('btn-refresh-failure').addEventListener('click', () => void flowRefreshFailure())
$('btn-write').addEventListener('click', () => void flowWrite())
$('btn-window-init').addEventListener('click', () => void flowWindowInit())
$('btn-window-history').addEventListener('click', () => void flowWindowHistory())
$('btn-window-live').addEventListener('click', () => void flowWindowLive())
$('btn-window-park').addEventListener('click', () => void flowWindowPark())
$('btn-window-finish').addEventListener('click', () => void flowWindowFinish())
$('btn-active-follow').addEventListener('click', () => void flowActiveFollow())
$('btn-heavy-init').addEventListener('click', () => void flowHeavyInit())
$('btn-heavy-live').addEventListener('click', () => void flowHeavyLive())
$('btn-heavy-history').addEventListener('click', () => void flowHeavyHistory())
$('btn-heavy-download').addEventListener('click', () => void flowHeavyDownload())
$('btn-heavy-switch').addEventListener('click', () => void flowHeavySwitch())
$('btn-review').addEventListener('click', () => void flowReview())
$('btn-verdict-review').addEventListener('click', () => void flowVerdictReview())
$('btn-desktop').addEventListener('click', () => void flowDesktop())
