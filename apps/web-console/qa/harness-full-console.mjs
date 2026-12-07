// Browser QA harness for the full-console scenario (#271).
//
// Drives the BUILT authenticated console in real-viewpoint iframes (desktop
// 1280, mobile 390, plus one isolated throwing-storage boot frame) against
// the loopback fixture in ./server.mjs and the shared committed state in
// ./task-detail-fixture.mjs. The scenario JSON clicks #run once and then
// asserts every stage's independently reported "PASS <stage>" output.
//
// Sequence (one scenario, one run()):
//  1. real initial sign-in prompt (gate rendering, no stored credential)
//  2. invalid credentials: a REAL 401 Response emulated at the existing fetch
//     boundary (harness-failures pattern) so the browser diagnostics stay
//     truthful (no recorded HTTP 4xx) while the UI renders its genuine
//     401 pipeline message; nothing reaches the wire (ledger proves it)
//  3. System/Light/Dark on the gate with reload persistence (pre-session,
//     so no live stream is ever aborted by a reload)
//  4. valid fixture sign-in against the real loopback daemon contract
//  5. populated cockpit + Live stream + real attention.changed prompt
//  6. unmodified j/k inside the cockpit search (defaultPrevented false,
//     synthetic values still applied)
//  7. j/k task-row focus movement with modifier guard
//  8. global Ctrl/Cmd+K chord, palette search, Enter navigation
//  9. desktop task detail: actor forest, mailbox, real Trace/log evidence
// 10. Reply write: exactly one real fixture POST, exact body + cookie +
//     Idempotency-Key in the ledger, UI success (rev 12, Running, Steer)
// 11. Steer write: exactly one real fixture POST, exact body, UI recovery
// 12. Settings showing the node config (backends, capacity, repo override)
// 13. 390px mobile task detail fullscreen, no horizontal overflow
// 14. manifest + referenced icons
// 15. boot + toggle with localStorage throwing BEFORE app boot in an
//     isolated iframe served by /qa/full/boot-throwing
// 16. final request-ledger audit (session cookie everywhere, exactly two
//     POSTs, no unexpected paths, fresh stream connects)
import { authStatus, FIXTURE_PASSWORD, FIXTURE_USERNAME, hasSession } from './auth-helpers.mjs'
import {
  ACTOR_ID,
  ATTENTION_ID,
  LATEST_RUN_ID,
  OPEN_ATTENTION_PROMPT,
  REPLY_TEXT,
  TASK_ID,
} from './task-detail-fixture.mjs'

const THEME_KEY = 'clickvibe.console.theme'
const BAD_PASSWORD = 'qa-fixture-invalid-password'
let invalidLoginCalls = 0
const STEER_TEXT = 'Keep the lazy chunk out of the critical path.'
const REPO = 'ai-daming/clickvibe'
const REPO_PATH = '/api/v1/repos/' + REPO + '/config'
const RUN_LOG_PAGE = '/api/v1/tasks/' + TASK_ID + '/runs/' + LATEST_RUN_ID + '/logs?offset=0&limit=200'
const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i
const testId = (id) => `[data-testid="${id}"]`
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))

function check(condition, message) {
  if (!condition) throw new Error(message)
}

async function waitFor(description, predicate, timeoutMs = 8000) {
  const until = performance.now() + timeoutMs
  while (performance.now() < until) {
    const result = await predicate()
    if (result) return result
    await sleep(30)
  }
  throw new Error('Timed out: ' + description)
}

async function verify(label, run) {
  const output = document.createElement('output')
  output.id = label.replaceAll(' ', '-')
  output.textContent = 'Running ' + label
  document.querySelector('#results').append(output)
  try {
    const result = await run()
    output.textContent = 'PASS ' + label
    return result
  } catch (error) {
    output.textContent = 'FAIL ' + label + ': ' + error.message
    output.dataset.failed = ''
    throw error
  }
}

const control = async (path) => {
  const response = await fetch(path, { method: 'POST' })
  check(response.ok, 'fixture control failed: ' + path)
  return response.json()
}
async function requests() {
  const response = await fetch('/qa/requests')
  check(response.ok, 'Fixture request ledger returned HTTP ' + response.status)
  return (await response.json()).requests
}

// --- Console frame ---------------------------------------------------------

/**
 * Opens the built console at `width`px inside a real iframe and installs the
 * fetch-boundary shim on EVERY document load:
 * - invalid-credentials login POSTs are answered with a genuine 401 Response at
 *   the boundary (the app runs its real error pipeline; the wire never sees
 *   the bad credential so the QA report's HTTP diagnostics stay truthful);
 * - finite run-log NDJSON responses are buffered so the console's intended
 *   body-reader cancel cannot surface as net::ERR_ABORTED;
 * - everything else (sign-in, snapshots, SSE stream, the two writes) stays a
 *   REAL network request audited by the fixture ledger.
 */
async function openConsole(width, height = 820) {
  const frame = document.createElement('iframe')
  frame.title = width + 'px console'
  frame.style.width = width + 'px'
  frame.style.height = height + 'px'
  frame.src = '/'
  const loaded = new Promise((resolve) => frame.addEventListener('load', resolve, { once: true }))
  document.querySelector('#previews').append(frame)
  await loaded

  const installBoundary = () => {
    const frameWin = frame.contentWindow
    if (!frameWin || frameWin.__qaFullBoundary) return
    frameWin.__qaFullBoundary = true
    const originalFetch = frameWin.fetch.bind(frameWin)
    frameWin.fetch = async (input, init) => {
      const request = input instanceof frameWin.Request ? input : null
      const url = new URL(request?.url ?? input, frameWin.location.origin)
      if (url.origin !== frameWin.location.origin) return originalFetch(input, init)
      const method = init?.method ?? request?.method ?? 'GET'
      if (url.pathname === '/api/v1/auth/login' && method === 'POST') {
        const body = JSON.parse(init?.body ?? '{}')
        if (body.password === BAD_PASSWORD) {
          const headers = new frameWin.Headers(init?.headers)
          check(
            body.username === FIXTURE_USERNAME &&
              Object.keys(body).length === 2 &&
              !headers.has('Authorization') &&
              init?.credentials === 'same-origin',
            'Unexpected invalid login request shape',
          )
          invalidLoginCalls += 1
          return new frameWin.Response(
            JSON.stringify({ error: { code: 'invalid_credentials', message: 'invalid credentials' } }),
            { status: 401, headers: { 'Content-Type': 'application/json; charset=utf-8' } },
          )
        }
      }
      const response = await originalFetch(input, init)
      if (
        method === 'GET' &&
        response.status === 200 &&
        /^\/api\/v1\/tasks\/[^/]+\/runs\/\d+\/logs$/.test(url.pathname)
      ) {
        // Same buffering rationale as harness-m2: the app cancels its body
        // reader after the expected rows while the wire response may still
        // be open; replaying the buffered real bytes keeps diagnostics empty.
        return new frameWin.Response(await response.arrayBuffer(), {
          status: response.status,
          headers: response.headers,
        })
      }
      return response
    }
  }
  frame.addEventListener('load', installBoundary)
  installBoundary()

  const doc = () => frame.contentDocument
  const win = () => frame.contentWindow
  const q = (id, parent = doc()) => parent?.querySelector(testId(id))
  const qa = (id, parent = doc()) => [...(parent?.querySelectorAll(testId(id)) ?? [])]
  const text = (id, parent) => q(id, parent)?.textContent.trim()
  const visible = (element) =>
    !!element?.getClientRects().length && frame.contentWindow.getComputedStyle(element).visibility === 'visible'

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
    const frameWin = win()
    element.dispatchEvent(new frameWin.Event(element.tagName === 'SELECT' ? 'change' : 'input', { bubbles: true }))
  }

  function select(id, value) {
    const element = q(id)
    check(element && element.tagName === 'SELECT', 'Not a select: ' + id)
    fill(id, value)
  }

  /** Dispatch a cancelable keydown; returns it for defaultPrevented checks. */
  function key(idOrElement, keyName, modifiers = {}) {
    const element = typeof idOrElement === 'string' ? q(idOrElement) : idOrElement
    check(element, 'Missing key target ' + String(idOrElement))
    const frameWin = win()
    const event = new frameWin.KeyboardEvent('keydown', {
      key: keyName,
      bubbles: true,
      cancelable: true,
      ...modifiers,
    })
    element.dispatchEvent(event)
    return event
  }

  async function navigate(path, pageId) {
    const links = [...doc().querySelectorAll(`nav a[href="${path}"]`)]
    const link = links.find(visible)
    check(link, 'Visible navigation link missing for ' + path)
    link.click()
    await waitFor(path, () => win().location.pathname === path && visible(q(pageId)))
  }

  return { frame, doc, win, q, qa, text, visible, click, fill, select, key, navigate }
}

/** Reloads the frame in place and resolves on the fresh document. */
async function reload(ui) {
  const fresh = new Promise((resolve) => ui.frame.addEventListener('load', resolve, { once: true }))
  ui.win().location.reload()
  await fresh
}

const noHorizontalOverflow = (ui, ...extraSelectors) => {
  const root = ui.doc().documentElement
  const surfaces = [root, ui.doc().querySelector('main'), ...extraSelectors.map((id) => ui.q(id))]
  for (const element of surfaces) {
    check(element, 'Missing overflow surface')
    check(
      element.scrollWidth <= element.clientWidth,
      `Horizontal overflow in ${element.getAttribute?.('data-testid') ?? element.tagName}: ${element.scrollWidth}/${element.clientWidth}`,
    )
  }
}

const resolvedSystemTheme = (ui) => (ui.win().matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')

/**
 * J/k must stay untouched inside editable controls: after EACH key nothing
 * may be consumed (defaultPrevented false) and focus must still sit exactly
 * on the editor. Synthetic input must still apply characters in order
 * ('j', then 'jk') with focus retained, then the real value is filled so
 * guard stages hand a ready-to-send draft to their write stage.
 */
function assertEditableGuard(ui, id, finalValue) {
  const element = ui.q(id)
  check(element, 'Missing control ' + id)
  element.focus()
  check(ui.doc().activeElement === element, id + ' did not take focus')
  let typed = ''
  for (const keyName of ['j', 'k']) {
    const event = ui.key(element, keyName)
    check(!event.defaultPrevented, `j/k inside ${id} was consumed (${keyName})`)
    check(ui.doc().activeElement === element, `focus left ${id} after ${keyName}`)
    typed += keyName
    ui.fill(id, typed)
    check(element.value === typed, `${id} did not apply ${keyName}`)
    check(ui.doc().activeElement === element, `${id} lost focus while applying ${keyName}`)
  }
  ui.fill(id, finalValue)
  check(element.value === finalValue, id + ' did not apply the final value')
  check(ui.doc().activeElement === element, id + ' lost focus after editing')
  return element
}

// --- Stages ----------------------------------------------------------------

/** Stage 1: the real initial sign-in prompt. */
async function stageGate(ui) {
  await waitFor('initial sign-in prompt', () => ui.visible(ui.q('auth-password')))
  check(ui.q('login-gate'), 'Login gate container missing')
  check(ui.q('auth-password')?.getAttribute('type') === 'password', 'Password input is not a password field')
  check(ui.visible(ui.q('sign-in')), 'Sign-in button missing')
  check(ui.visible(ui.q('theme-select-login')), 'Gate theme control missing')
  check(!ui.q('boot-error'), 'Unexpected boot error on first visit')
  check(!(await authStatus()).authenticated, 'A credential was stored before any sign-in')
  check(ui.doc().documentElement.dataset.theme === resolvedSystemTheme(ui), 'Boot theme is not the system theme')
}

/** Stage 2: invalid credentials renders the real UI 401 diagnostic (boundary-emulated). */
async function stageInvalidCredentials(ui) {
  const ledgerBefore = (await requests()).length
  ui.fill('auth-username', FIXTURE_USERNAME)
  ui.fill('auth-password', BAD_PASSWORD)
  await ui.click('sign-in')
  await waitFor('rendered 401 diagnostic', () => (ui.text('login-error') ?? '').length > 0)
  const message = ui.text('login-error') ?? ''
  const problems = []
  if (!message.includes('401')) problems.push('no 401 mention')
  if (!message.includes('invalid credentials')) problems.push('daemon error detail missing')
  if (!message.includes('Check the username and password')) problems.push('no recovery guidance')
  if (message.includes(BAD_PASSWORD)) problems.push('credential echoed back')
  if (message.length > 280 || /[\r\n]/.test(message)) problems.push('diagnostic is not a bounded single line')
  if ((await authStatus()).authenticated) problems.push('failed sign-in authenticated')
  if (!ui.visible(ui.q('auth-password'))) problems.push('gate did not stay for a retry')
  // The emulated 401 never left the page: the wire gained no request.
  const wire = await requests()
  if (invalidLoginCalls !== 1) problems.push('expected one invalid login POST')
  if (wire.length !== ledgerBefore) problems.push('the emulated 401 reached the wire')
  check(problems.length === 0, '401 message problems: ' + problems.join('; '))
  // Start the next stage from a clean field.
  ui.fill('auth-password', '')
}

/** Stage 3: System/Light/Dark + reload persistence, pre-session (no stream). */
async function stageThemeGate(ui) {
  const root = () => ui.doc().documentElement
  const meta = () => ui.doc().querySelector('meta[name="theme-color"]')?.getAttribute('content')
  const systemTheme = resolvedSystemTheme(ui)
  check(root().dataset.theme === systemTheme, 'Boot theme is not the resolved system theme')
  check(ui.win().localStorage.getItem(THEME_KEY) === null, 'System preference was persisted')

  ui.select('theme-select-login', 'light')
  await waitFor('light applied', () => root().dataset.theme === 'light')
  check(!root().classList.contains('dark'), 'Light kept the dark class')
  check(meta() === '#f8fafe', 'Light theme-color meta ' + meta())
  check(ui.win().localStorage.getItem(THEME_KEY) === 'light', 'Light preference not persisted')

  ui.select('theme-select-login', 'dark')
  await waitFor('dark applied', () => root().dataset.theme === 'dark')
  check(root().classList.contains('dark'), 'Dark missed the root class')
  check(root().style.colorScheme === 'dark', 'Dark missed color-scheme')
  check(meta() === '#0b0f18', 'Dark theme-color meta ' + meta())
  check(ui.win().localStorage.getItem(THEME_KEY) === 'dark', 'Dark preference not persisted')

  await reload(ui)
  await waitFor('gate after reload', () => ui.visible(ui.q('auth-password')))
  check(root().dataset.theme === 'dark', 'Dark preference lost on reload')
  check(ui.q('theme-select-login')?.value === 'dark', 'Theme select lost the stored value')

  ui.select('theme-select-login', 'system')
  await waitFor('system reapplied', () => root().dataset.theme === systemTheme)
  check(ui.win().localStorage.getItem(THEME_KEY) === 'system', 'System preference not persisted')
}

/** Stage 4: valid fixture sign-in over the real loopback contract. */
async function stageSignIn(ui) {
  ui.fill('auth-username', FIXTURE_USERNAME)
  ui.fill('auth-password', FIXTURE_PASSWORD)
  await ui.click('sign-in')
  await waitFor('signed-in shell', () => ui.visible(ui.q('account-menu')))
  check((await authStatus()).authenticated, 'Fixture session did not authenticate')
  await waitFor('signed-in node snapshot', () => ui.text('header-node-status')?.includes('qa-node'))
  const nodeStatus = ui.text('header-node-status') ?? ''
  check(nodeStatus.includes('qa-node'), 'Desktop node status missing qa-node: ' + nodeStatus)
  check(nodeStatus.includes('v9.9.9-qa'), 'Desktop node status missing version: ' + nodeStatus)
  await waitFor('event stream live', () => ui.q('stream-status')?.getAttribute('data-state') === 'live', 10000)
}

/** Stage 5: populated cockpit, attention prompt from a real SSE frame, Live. */
async function stageCockpit(ui) {
  const emitted = await control('/qa/full/attention')
  check(emitted.clients >= 1, 'No live stream client received the attention frame')
  await waitFor(
    'attention prompt hydrated from the stream',
    () => ui.text('task-attention-prompt-' + TASK_ID) === 'Needs input: ' + OPEN_ATTENTION_PROMPT,
  )
  const queueBadges = ui.qa('task-state-badge', ui.q('attention-queue')).map((el) => el.dataset.state)
  check(queueBadges.join(',') === 'needs_input', 'Attention queue states ' + JSON.stringify(queueBadges))
  const board = ui.q('tasks-board')
  check(board, 'Board missing')
  const grouped = Object.groupBy(ui.qa('task-state-badge', board), (badge) => badge.dataset.state)
  check((grouped.needs_input?.length ?? 0) === 1, 'Board needs_input count')
  check((grouped.queued?.length ?? 0) === 1, 'Board queued count')
  check((grouped.running?.length ?? 0) === 1, 'Board running count')
  check((grouped.merged?.length ?? 0) === 1, 'Board merged count')
  check(ui.q('task-item-qa-build')?.textContent.includes('Compile console'), 'Board task title missing')
  check(ui.visible(ui.q('task-list-shortcut-hint')), 'j/k hint missing')
  check(ui.visible(ui.q('node-card')), 'Node status card missing')
  check(ui.text('node-id') === 'qa-node', 'Node card id ' + ui.text('node-id'))
  check((ui.text('node-slots-usage') ?? '').startsWith('1/3'), 'Node card slots ' + ui.text('node-slots-usage'))
  noHorizontalOverflow(ui, 'tasks-page')
}

/** Stage 6: j/k untouched inside the cockpit search; synthetic value applies. */
async function stageSearchGuard(ui) {
  const search = assertEditableGuard(ui, 'tasks-search', 'publish')
  await waitFor('search narrows the board', () => {
    const ids = ui.qa('task-state-badge', ui.q('tasks-board')).map((el) => el.dataset.state)
    return ids.join(',') === 'running'
  })
  check(ui.visible(ui.q('task-item-qa-live')), 'Filtered board lost the running task')
  ui.fill('tasks-search', '')
  await waitFor('search cleared restores the board', () => ui.q('tasks-board')?.querySelectorAll('a').length === 4)
  check(ui.doc().activeElement === search, 'Search lost focus during filtering')
}

/** Stage 7: j/k moves focus across focused task rows; modifiers stay untouched. */
async function stageRowKeys(ui) {
  const build = ui.q('task-item-qa-build')
  const live = ui.q('task-item-qa-live')
  const list = build?.closest('ul')
  check(list?.dataset.testid === 'task-list', 'Board rows are not in the keyboard task list')
  build.focus()
  check(ui.doc().activeElement === build, 'Row did not take focus')
  const down = ui.key(build, 'j')
  check(down.defaultPrevented, 'j on a task row was not consumed')
  check(ui.doc().activeElement === live, 'j did not move focus to the next row')
  const up = ui.key(live, 'k')
  check(up.defaultPrevented, 'k on a task row was not consumed')
  check(ui.doc().activeElement === build, 'k did not move focus back')
  const chorded = ui.key(build, 'j', { ctrlKey: true })
  check(!chorded.defaultPrevented, 'Modified j was consumed')
  check(ui.doc().activeElement === build, 'Modified j moved focus')
}

/** Stage 8: global Ctrl/Cmd+K chord, palette search, Enter navigation. */
async function stagePalette(ui) {
  // The explicit trigger renders on desktop surfaces next to the node status.
  check(ui.visible(ui.q('command-palette-trigger')), 'Palette trigger missing on the desktop shell')
  // Both chords must open from a focused APP element, not a synthetic body.
  const search = ui.q('tasks-search')
  search.focus()
  check(ui.doc().activeElement === search, 'Search did not take focus for the Ctrl+K chord')
  const ctrl = ui.key(search, 'k', { ctrlKey: true })
  check(ctrl.defaultPrevented, 'The Ctrl+K chord was not consumed')
  await waitFor('palette open via Ctrl+K', () => ui.visible(ui.q('command-palette')))
  const input = ui.q('command-palette-input')
  await waitFor('palette input focused', () => ui.doc().activeElement === input)
  ui.key(input, 'Escape')
  await waitFor('palette closed via Escape', () => !ui.visible(ui.q('command-palette')))

  search.focus()
  check(ui.doc().activeElement === search, 'Search did not retake focus for the Cmd+K chord')
  const meta = ui.key(search, 'k', { metaKey: true })
  check(meta.defaultPrevented, 'The Cmd+K chord was not consumed')
  await waitFor('palette open via Cmd+K', () => ui.visible(ui.q('command-palette')))
  const reopened = ui.q('command-palette-input')
  await waitFor('palette input refocused', () => ui.doc().activeElement === reopened)

  ui.fill('command-palette-input', 'implement')
  await waitFor('palette narrowed to the fixture task', () => ui.visible(ui.q('command-result-' + TASK_ID)))
  const results = ui.q('command-palette-results')
  check(results?.children.length === 1, 'Palette results ' + results?.children.length)
  // Capture the visit ledger position BEFORE Enter so the detail stage can
  // audit the exact detail/actors/log-page reads the route change issues.
  const visitBefore = (await requests()).length
  const enter = ui.key(reopened, 'Enter')
  check(enter.defaultPrevented, 'Enter was not consumed by the palette')
  await waitFor('Enter opened the task detail route', () => ui.win().location.pathname === '/tasks/' + TASK_ID)
  await waitFor('palette closed after navigation', () => !ui.visible(ui.q('command-palette')))
  return visitBefore
}

/** Stage 9: desktop task detail — actor tree, mailbox, real Trace/log reads. */
async function stageDetailDesktop(ui, before) {
  await waitFor('desktop detail page', () => ui.visible(ui.q('task-detail-page')) && ui.visible(ui.q('panel-actors')))
  await waitFor(
    'detail title and badge',
    () =>
      ui.doc().querySelector('[data-testid="task-detail-page"] h1')?.textContent.trim() ===
        'Fixture: implement the task detail route' && ui.q('task-state-badge')?.dataset.state === 'needs_input',
  )
  check(ui.text('task-revision') === 'rev 11', 'Detail revision ' + ui.text('task-revision'))
  check(ui.text('task-issue-key') === REPO + '#270', 'Issue key ' + ui.text('task-issue-key'))
  check(ui.q('back-link')?.getAttribute('href') === '/tasks', 'Back link target')
  check((ui.text('attention-card') ?? '').includes(OPEN_ATTENTION_PROMPT), 'Open attention card missing its prompt')

  // Actor forest: worker AND reviewer nest inside the lead li (parent_run_id 3).
  await waitFor('actor tree rendered', () => ui.qa('actor-item').length === 3)
  const actorItem = (id) => ui.doc().querySelector(`[data-testid="actor-item"][data-actor-id="${id}"]`)
  const lead = actorItem('actor-lead')
  check(lead?.contains(actorItem(ACTOR_ID)), 'Worker actor does not nest under the lead')
  check(lead?.contains(actorItem('actor-reviewer')), 'Reviewer actor does not nest under the lead')
  const mailboxItems = ui.qa('mailbox-item')
  check(mailboxItems.length === 1, 'Mailbox items ' + mailboxItems.length)
  const mailboxText = mailboxItems[0]?.textContent ?? ''
  check(mailboxText.includes('base_branch_stale'), 'Mailbox kind missing: ' + mailboxText)
  check(mailboxText.toLowerCase().includes('delivered'), 'Mailbox status missing: ' + mailboxText)

  // Shared runs namespace: 7 runs, newest (20) selected by default.
  await waitFor('run list rendered', () => ui.qa('run-item').length === 7)
  check(ui.q('selected-run')?.dataset.runId === String(LATEST_RUN_ID), 'Newest run not selected by default')
  check(ui.q('run-select')?.value === String(LATEST_RUN_ID), 'Run selector value')

  // Real Trace evidence rendered from the fixture log page of run 20.
  await waitFor('trace rows rendered', () => ui.qa('run-log-row').length === 5)
  check(ui.text('run-log-range') === 'Lines 1–5', 'Log range ' + ui.text('run-log-range'))
  const kinds = ui
    .qa('run-log-row')
    .flatMap((row) => [...row.querySelectorAll('[data-trace-kind]')])
    .map((el) => el.dataset.traceKind)
  for (const expected of ['turn', 'message', 'file_read', 'bash']) {
    check(kinds.includes(expected), 'Trace missing kind ' + expected + ': ' + JSON.stringify(kinds))
  }
  check(
    ui.text('run-log-panel').includes('Reviewing the diff against the issue contract.'),
    'Real log line text missing from the Trace view',
  )
  noHorizontalOverflow(ui, 'task-detail-page', 'panel-logs')
  check(ui.visible(ui.q('sidebar-nav')), 'Desktop sidebar missing on detail')
  check(!ui.q('bottom-tabs'), 'Bottom tabs rendered on desktop')

  // The visit's ledger, read only after the page shows its real idle
  // markers (no loading placeholders, content rendered): every request the
  // visit justifies is recorded by the time it settles.
  await waitFor('detail visit idle', () => !ui.q('task-loading') && !ui.q('actors-loading'))
  const delta = (await requests()).slice(before)
  const expectedPaths = ['/api/v1/tasks/' + TASK_ID, '/api/v1/tasks/' + TASK_ID + '/actors', RUN_LOG_PAGE]
  check(
    delta.length === 3 &&
      delta.every((entry) => entry.method === 'GET') &&
      expectedPaths.every((path) => delta.filter((entry) => entry.path === path).length === 1),
    'Detail visit ledger ' + JSON.stringify(delta.map((entry) => entry.method + ' ' + entry.path)),
  )
}

/** Stage 10a: Reply textarea guard — j/k untouched, draft preserved to send. */
async function stageReplyGuard(ui) {
  await waitFor('reply control rendered', () => ui.visible(ui.q('action-reply')))
  assertEditableGuard(ui, 'action-text-reply', REPLY_TEXT)
  await waitFor('reply control enabled by the draft', () => {
    const button = ui.q('action-reply')
    return ui.visible(button) && !button.disabled
  })
  check(ui.q('action-text-reply')?.value === REPLY_TEXT, 'Reply draft did not survive the guard')
}

/** Stage 10b: Reply — exactly one real POST, exact body, session cookie, UI success. */
async function stageReplyWrite(ui) {
  await waitFor('reply draft ready to send', () => {
    const button = ui.q('action-reply')
    return ui.visible(button) && !button.disabled && ui.q('action-text-reply')?.value === REPLY_TEXT
  })
  await ui.click('action-reply')
  await waitFor('reply POST in the ledger', async () =>
    (await requests()).some((entry) => entry.method === 'POST' && entry.path === `/api/v1/tasks/${TASK_ID}/reply`),
  )
  const posts = (await requests()).filter((entry) => entry.method === 'POST')
  check(posts.length === 1, 'More than one write after Reply: ' + JSON.stringify(posts.map((p) => p.path)))
  const post = posts[0]
  const problems = []
  if (post.path !== `/api/v1/tasks/${TASK_ID}/reply`) problems.push('path ' + post.path)
  if (!hasSession(post)) problems.push('authorization')
  if (!post.contentType.startsWith('application/json')) problems.push('content-type ' + post.contentType)
  if (!UUID_PATTERN.test(post.idempotencyKey ?? '')) problems.push('idempotency key ' + post.idempotencyKey)
  const body = JSON.parse(post.body)
  if (
    post.body === undefined ||
    body.attention_id !== ATTENTION_ID ||
    body.revision !== 11 ||
    body.text !== REPLY_TEXT ||
    Object.keys(body).length !== 3
  ) {
    problems.push('body ' + post.body)
  }
  check(problems.length === 0, 'Reply POST problems: ' + problems.join('; '))
  // UI success: the reply resolved the attention and resumed the task. The
  // ledger is captured only after the write settles: the refreshed plan has
  // replaced the reply control and no error surfaced.
  await waitFor('revision bumped to 12', () => ui.text('task-revision') === 'rev 12')
  await waitFor('controls now Running', () => ui.text('controls-state') === 'Running')
  await waitFor('steer control available', () => ui.visible(ui.q('action-steer')))
  await waitFor('attention card resolved away', () => !ui.q('attention-card'))
  await waitFor('reply settled clean', () => !ui.q('action-error') && ui.q('action-reply') === null)
  check((await requests()).filter((entry) => entry.method === 'POST').length === 1, 'Reply issued extra writes')
}

/** Stage 11a: Steer textarea guard — j/k untouched, draft preserved to send. */
async function stageSteerGuard(ui) {
  await waitFor('steer control rendered', () => ui.visible(ui.q('action-steer')))
  assertEditableGuard(ui, 'action-text-steer', STEER_TEXT)
  await waitFor('steer control enabled by the draft', () => {
    const button = ui.q('action-steer')
    return ui.visible(button) && !button.disabled
  })
  check(ui.q('action-text-steer')?.value === STEER_TEXT, 'Steer draft did not survive the guard')
}

/** Stage 11b: Steer — exactly one real POST with the running-state body. */
async function stageSteerWrite(ui) {
  await waitFor('steer draft ready to send', () => {
    const button = ui.q('action-steer')
    return ui.visible(button) && !button.disabled && ui.q('action-text-steer')?.value === STEER_TEXT
  })
  await ui.click('action-steer')
  await waitFor('steer POST in the ledger', async () =>
    (await requests()).some((entry) => entry.method === 'POST' && entry.path === `/api/v1/tasks/${TASK_ID}/steer`),
  )
  await waitFor('steer settled clean and controls recovered', () => {
    const steer = ui.q('action-steer')
    return steer?.textContent.trim() === 'Send steering' && !steer.disabled && !ui.q('action-error')
  })
  const posts = (await requests()).filter((entry) => entry.method === 'POST')
  check(posts.length === 2, 'Total writes after Steer: ' + JSON.stringify(posts.map((p) => p.path)))
  const steer = posts.find((entry) => entry.path === `/api/v1/tasks/${TASK_ID}/steer`)
  check(steer, 'Steer POST path ' + steer?.path)
  const problems = []
  if (!hasSession(steer)) problems.push('authorization')
  if (!steer.contentType.startsWith('application/json')) problems.push('content-type')
  if (!UUID_PATTERN.test(steer.idempotencyKey ?? '')) problems.push('idempotency key')
  const body = JSON.parse(steer.body)
  if (body.text !== STEER_TEXT || body.revision !== 12 || Object.keys(body).length !== 2) {
    problems.push('body ' + steer.body)
  }
  const keys = posts.map((entry) => entry.idempotencyKey)
  if (new Set(keys).size !== keys.length) problems.push('duplicated Idempotency-Key')
  check(problems.length === 0, 'Steer POST problems: ' + problems.join('; '))
  // Steer must leave the running snapshot untouched, settled without error.
  await waitFor(
    'steer kept the running snapshot',
    () => ui.text('task-revision') === 'rev 12' && ui.text('controls-state') === 'Running',
  )
  check(!ui.q('action-error'), 'Steer rendered an error: ' + (ui.text('action-error-message') ?? ''))
}

/** Stage 12: Settings shows the node config. */
async function stageSettings(ui) {
  await ui.navigate('/settings', 'settings-page')
  await waitFor('repository configuration loaded', () => (ui.q('repo-config-editor')?.value ?? '').length > 0)
  const problems = []
  const backend = (name) => ui.text('backend-' + name)
  if (backend('pi') !== 'Unavailable') problems.push('pi ' + backend('pi'))
  if (backend('codex') !== 'Available') problems.push('codex ' + backend('codex'))
  if (backend('claude') !== 'Unavailable') problems.push('claude ' + backend('claude'))
  if (backend('acp') !== 'Unavailable') problems.push('acp ' + backend('acp'))
  if (ui.q('node-capacity-input')?.value !== '3') problems.push('capacity ' + ui.q('node-capacity-input')?.value)
  if (ui.q('settings-repo')?.value !== REPO) problems.push('repo ' + ui.q('settings-repo')?.value)
  let config
  try {
    config = JSON.parse(ui.q('repo-config-editor')?.value ?? '')
  } catch {
    problems.push('config editor is not JSON')
  }
  if (config && config.required_label !== 'qa') problems.push('config label ' + config.required_label)
  const identity = ui.text('sidebar-node') ?? ''
  if (!identity.includes('qa-node') || !identity.includes('v9.9.9-qa')) problems.push('sidebar identity ' + identity)
  check(problems.length === 0, 'Settings problems: ' + problems.join('; '))
}

/** Stage 12b: explicit Dark via the sidebar control on the Settings page. */
async function stageSettingsTheme(ui) {
  ui.select('theme-select-sidebar', 'dark')
  await waitFor('settings dark applied', () => ui.doc().documentElement.dataset.theme === 'dark')
  const problems = []
  if (!ui.doc().documentElement.classList.contains('dark')) problems.push('root dark class')
  if (ui.doc().querySelector('meta[name="theme-color"]')?.getAttribute('content') !== '#0b0f18') {
    problems.push('theme-color meta ' + ui.doc().querySelector('meta[name="theme-color"]')?.getAttribute('content'))
  }
  if (ui.win().localStorage.getItem(THEME_KEY) !== 'dark') problems.push('persisted preference')
  if (ui.q('theme-select-sidebar')?.value !== 'dark') problems.push('select value')
  check(problems.length === 0, 'Sidebar Dark problems: ' + problems.join('; '))
}

/** Stage 13a: 390px mobile cockpit signed in from the persisted session. */
async function stageMobileCockpit() {
  const mobile = await openConsole(390, 760)
  await waitFor('mobile cockpit signed in', () => mobile.visible(mobile.q('tasks-page')))
  check(!mobile.q('auth-password'), 'Mobile frame asked for the credential again')
  // The Settings sidebar Dark pick persisted into this newly opened document.
  check(mobile.win().localStorage.getItem(THEME_KEY) === 'dark', 'Dark preference lost before mobile boot')
  await waitFor('mobile cockpit booted dark', () => mobile.doc().documentElement.dataset.theme === 'dark')
  check(
    mobile.doc().querySelector('meta[name="theme-color"]')?.getAttribute('content') === '#0b0f18',
    'Mobile dark theme-color meta ' + mobile.doc().querySelector('meta[name="theme-color"]')?.getAttribute('content'),
  )
  await waitFor('mobile board cards', () => {
    const badges = mobile.qa('task-state-badge', mobile.q('tasks-board'))
    return badges.length === 4 ? badges : null
  })
  await waitFor('mobile stream live', () => mobile.q('stream-status')?.getAttribute('data-state') === 'live', 10000)
  noHorizontalOverflow(mobile, 'tasks-page')
  return mobile
}

/** Stage 13b: System toggle via the mobile toolbar control, independently. */
async function stageMobileThemeSystem(mobile) {
  const systemTheme = resolvedSystemTheme(mobile)
  mobile.select('theme-select-mobile', 'system')
  await waitFor('mobile system theme applied', () => mobile.doc().documentElement.dataset.theme === systemTheme)
  const problems = []
  if (mobile.win().localStorage.getItem(THEME_KEY) !== 'system') {
    problems.push('persisted preference ' + mobile.win().localStorage.getItem(THEME_KEY))
  }
  if (mobile.q('theme-select-mobile')?.value !== 'system') problems.push('select value')
  const expectedMeta = systemTheme === 'dark' ? '#0b0f18' : '#f8fafe'
  if (mobile.doc().querySelector('meta[name="theme-color"]')?.getAttribute('content') !== expectedMeta) {
    problems.push('theme-color meta ' + mobile.doc().querySelector('meta[name="theme-color"]')?.getAttribute('content'))
  }
  if (mobile.doc().documentElement.classList.contains('dark') !== (systemTheme === 'dark')) problems.push('root class')
  check(problems.length === 0, 'Mobile System toggle problems: ' + problems.join('; '))
}

/** Stage 13c: mobile task detail is fullscreen with no horizontal overflow. */
async function stageMobileDetail(mobile) {
  await mobile.click('task-item-' + TASK_ID)
  await waitFor('mobile detail route', () => mobile.win().location.pathname === '/tasks/' + TASK_ID)
  await waitFor('mobile detail rendered', () => mobile.visible(mobile.q('task-detail-page')))
  // Fullscreen: the bottom tab bar is removed entirely on a detail route.
  check(!mobile.q('bottom-tabs'), 'Mobile detail kept the bottom tab bar')
  const main = mobile.doc().querySelector('main')
  check(mobile.win().innerWidth === 390, 'Mobile viewport is not 390px wide')
  check(mobile.win().getComputedStyle(main).paddingBottom === '0px', 'Mobile detail kept the tab bar padding')
  check(mobile.visible(mobile.q('back-link')), 'Mobile back link missing')
  check(mobile.visible(mobile.q('task-tabs')), 'Mobile task tab list missing')
  for (const id of ['tab-logs', 'tab-actors', 'tab-controls']) {
    check(mobile.visible(mobile.q(id)), 'Task tab missing: ' + id)
  }
  await waitFor('mobile badge running', () => mobile.q('task-state-badge')?.dataset.state === 'running')
  await waitFor('mobile revision rev 12', () => mobile.text('task-revision') === 'rev 12')
  await waitFor('mobile steer control', () => mobile.visible(mobile.q('action-text-steer')))
  check(mobile.visible(mobile.q('stream-status')), 'Mobile stream pill missing')
  const page = mobile.q('task-detail-page')
  const rect = page.getBoundingClientRect()
  check(rect.bottom >= mobile.win().innerHeight - 2, 'Detail page does not fill the viewport: ' + rect.bottom)
  noHorizontalOverflow(mobile, 'task-detail-page', 'panel-controls')
}

/** Stage 14: the linked manifest, its identity fields and every icon. */
async function stageManifest(desk) {
  // The real linked app DOM: resolve exactly the URLs the app ships.
  const linked = (rel) => desk.doc().querySelector(`link[rel="${rel}"]`)?.getAttribute('href')
  const manifestHref = linked('manifest')
  check(manifestHref, 'No manifest link in the app DOM')
  check(
    new URL(manifestHref, desk.win().location.origin).pathname === '/manifest.webmanifest',
    'Manifest link href ' + manifestHref,
  )
  const manifestResponse = await fetch('/manifest.webmanifest')
  check(manifestResponse.ok, 'Manifest fetch failed: ' + manifestResponse.status)
  check(
    (manifestResponse.headers.get('Content-Type') ?? '').startsWith('application/manifest+json'),
    'Manifest content type ' + manifestResponse.headers.get('Content-Type'),
  )
  const manifest = await manifestResponse.json()
  const problems = []
  if (manifest.name !== 'ClickVibe Web Console') problems.push('name ' + manifest.name)
  if (manifest.display !== 'standalone') problems.push('display ' + manifest.display)
  if (manifest.scope !== '/') problems.push('scope ' + manifest.scope)
  if (manifest.start_url !== '/') problems.push('start_url ' + manifest.start_url)
  check(problems.length === 0, 'Manifest identity problems: ' + problems.join('; '))
  const targets = [...manifest.icons.map((icon) => icon.src), linked('icon'), linked('apple-touch-icon')].filter(
    (target) => typeof target === 'string' && target !== '',
  )
  for (const target of targets) {
    const path = new URL(target, desk.win().location.origin).pathname
    const response = await fetch(path)
    const type = response.headers.get('Content-Type') ?? ''
    check(response.ok, 'Icon fetch failed: ' + path + ' → ' + response.status)
    check(type.startsWith('image/'), 'Icon content type for ' + path + ': ' + type)
  }
}

/** Stage 15: boot + toggle with localStorage throwing BEFORE app boot. */
async function stageThrowingStorage() {
  const frame = document.createElement('iframe')
  frame.title = 'throwing-storage boot'
  frame.style.width = '1280px'
  frame.style.height = '760px'
  frame.src = '/qa/full/boot-throwing'
  const loaded = new Promise((resolve) => frame.addEventListener('load', resolve, { once: true }))
  document.querySelector('#previews').append(frame)
  try {
    await loaded
    const win = () => frame.contentWindow
    const doc = () => frame.contentDocument
    const q = (id) => doc()?.querySelector(testId(id))
    const visible = (element) => !!element?.getClientRects().length
    const storageThrows = () => {
      try {
        void win().localStorage
        return false
      } catch {
        return true
      }
    }
    check(storageThrows(), 'localStorage getter did not throw in the isolated frame')

    // The app booted to the real sign-in prompt despite denied storage.
    await waitFor('gate under denied storage', () => visible(q('auth-password')), 10000)
    check(!q('boot-error'), 'Denied storage surfaced a boot error')
    const systemTheme = () => (win().matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')
    check(
      doc().documentElement.dataset.theme === systemTheme(),
      'Denied-storage boot theme ' + doc().documentElement.dataset.theme,
    )

    // Toggle works in memory; the write fails silently. The target is the
    // OPPOSITE of the resolved System theme so the change is provable.
    const current = systemTheme()
    const other = current === 'dark' ? 'light' : 'dark'
    check(other !== current, 'Denied-storage toggle target equals the resolved System theme')
    const select = q('theme-select-login')
    const frameWin = win()
    const setter = Object.getOwnPropertyDescriptor(frameWin.HTMLSelectElement.prototype, 'value').set
    setter.call(select, other)
    select.dispatchEvent(new frameWin.Event('change', { bubbles: true }))
    await waitFor('memory-only theme applied', () => doc().documentElement.dataset.theme === other)
    check(
      doc().documentElement.dataset.theme !== systemTheme(),
      'Denied-storage toggle did not actually change the theme',
    )
    check(storageThrows(), 'Storage became readable mid-session')

    // Reload: the memory-only preference is gone, the app boots again.
    const fresh = new Promise((resolve) => frame.addEventListener('load', resolve, { once: true }))
    win().location.reload()
    await fresh
    await waitFor('gate after denied-storage reload', () => visible(q('auth-password')), 10000)
    check(!q('boot-error'), 'Denied storage boot error after reload')
    const reloadedTheme = doc().documentElement.dataset.theme
    check(reloadedTheme === systemTheme(), 'Reloaded theme ' + reloadedTheme + ' is not the system theme')
    check(q('theme-select-login')?.value === 'system', 'Reloaded select value')
  } finally {
    frame.remove()
  }
}

/** Stage 16: final request-ledger audit. */
async function stageLedger() {
  const entries = await requests()
  const problems = []
  // Every protected wire request carried a valid browser session cookie.
  for (const entry of entries) {
    if (!hasSession(entry)) problems.push('bad authorization on ' + entry.path)
    // Only the stream may carry a resume cursor (undefined/null elsewhere).
    if (entry.path !== '/api/v1/events/stream' && entry.lastEventId != null) {
      problems.push('non-stream Last-Event-ID on ' + entry.path)
    }
  }
  // Exactly the two fixture writes, each exactly once.
  const posts = entries.filter((entry) => entry.method === 'POST')
  if (posts.length !== 2) problems.push('expected 2 writes, saw ' + JSON.stringify(posts.map((p) => p.path)))
  const reply = posts.find((entry) => entry.path === `/api/v1/tasks/${TASK_ID}/reply`)
  const steer = posts.find((entry) => entry.path === `/api/v1/tasks/${TASK_ID}/steer`)
  if (!reply) problems.push('missing reply POST')
  if (!steer) problems.push('missing steer POST')
  const keys = posts.map((entry) => entry.idempotencyKey)
  if (new Set(keys).size !== posts.length) problems.push('duplicated Idempotency-Keys')
  // Reads stay inside the exact set the sequence justifies; the stats and
  // drain surfaces were never visited.
  const allowedReads = new Set([
    '/api/v1/node/info',
    '/api/v1/events/stream',
    '/api/v1/tasks',
    '/api/v1/tasks/' + TASK_ID,
    '/api/v1/tasks/' + TASK_ID + '/actors',
    RUN_LOG_PAGE,
    REPO_PATH,
  ])
  for (const entry of entries) {
    if (entry.method === 'GET' && !allowedReads.has(entry.path)) problems.push('unexpected GET ' + entry.path)
    if (entry.method !== 'GET' && entry.method !== 'POST') problems.push('unexpected method ' + entry.method)
  }
  for (const path of allowedReads) {
    if (!entries.some((entry) => entry.path === path)) problems.push('missing authenticated GET ' + path)
  }
  const streams = entries.filter((entry) => entry.path === '/api/v1/events/stream')
  if (streams.length < 2) problems.push('expected a live stream per frame, saw ' + streams.length)
  if (!streams.every((entry) => entry.lastEventId == null)) problems.push('unexpected stream resume cursor')
  check(problems.length === 0, 'Ledger problems: ' + problems.join('; '))
}

// --- Runner ----------------------------------------------------------------

async function run() {
  await control('/qa/full/tasks')
  const desk = await openConsole(1280)
  await verify('sign-in gate', () => stageGate(desk))
  await verify('invalid credentials 401', () => stageInvalidCredentials(desk))
  await verify('theme gate', () => stageThemeGate(desk))
  await verify('throwing storage boot', () => stageThrowingStorage())
  await verify('valid sign-in', () => stageSignIn(desk))
  await verify('cockpit and live', () => stageCockpit(desk))
  await verify('search j-k guard', () => stageSearchGuard(desk))
  await verify('task rows j-k', () => stageRowKeys(desk))
  const visitBefore = await verify('palette enter', () => stagePalette(desk))
  await verify('task detail desktop', () => stageDetailDesktop(desk, visitBefore))
  await verify('reply textarea guard', () => stageReplyGuard(desk))
  await verify('reply write', () => stageReplyWrite(desk))
  await verify('steer textarea guard', () => stageSteerGuard(desk))
  await verify('steer write', () => stageSteerWrite(desk))
  await verify('settings node config', () => stageSettings(desk))
  await verify('settings theme dark', () => stageSettingsTheme(desk))
  const mobile = await verify('mobile cockpit', () => stageMobileCockpit())
  await verify('mobile theme system', () => stageMobileThemeSystem(mobile))
  await verify('mobile detail fullscreen', () => stageMobileDetail(mobile))
  await verify('manifest icons', () => stageManifest(desk))
  await verify('request ledger', () => stageLedger())
  const output = document.createElement('output')
  output.id = 'full-console-complete'
  const failed = document.querySelectorAll('#results output[data-failed]').length
  output.textContent = failed === 0 ? 'PASS full console sequence' : 'FAIL full console sequence'
  document.querySelector('#results').append(output)
}

document.querySelector('#run').addEventListener('click', (event) => {
  event.currentTarget.disabled = true
  void run().catch(() => {
    // Stage failures are already reported on their own outputs.
  })
})
