import { ACTOR_ID, LATEST_RUN_ID } from '/qa/task-detail-fixture.mjs'
import { FIXTURE_PASSWORD, FIXTURE_USERNAME, hasSession, REDACTION_PROBE } from './auth-helpers.mjs'
import { taskRepos } from './m2-fixture.mjs'

const repo = 'ai-daming/clickvibe'
const repoPath = '/api/v1/repos/' + repo + '/config'
/** Full path of the M2 detail visit's first log page for the selected run. */
const FIRST_LOG_PAGE_PATH = '/api/v1/tasks/input/runs/' + LATEST_RUN_ID + '/logs?offset=0&limit=200'
const testId = (id) => `[data-testid="${id}"]`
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
const queueStates = (ui) =>
  [...ui.q('attention-queue').querySelectorAll(testId('task-state-badge'))].map((el) => el.dataset.state).sort()

// --- #421 project-filter coverage helpers ---------------------------------
/** Second fixture project: the repo filter regression needs two repos. */
const SITE_REPO = 'ai-daming/clickvibe-site'
/** Sorted board-item ids (the attention queue section excluded). */
const boardItemIds = (ui) =>
  [...ui.doc.querySelectorAll('[data-testid^="task-item-"]')]
    .filter((item) => !ui.q('attention-queue').contains(item))
    .map((item) => item.dataset.testid)
const boardSignature = (ui) => boardItemIds(ui).sort().join(',')
const ALL_BOARD = 'task-item-build,task-item-done,task-item-input,task-item-merge,task-item-reconcile'

/** Exact project-filter contract: native select, label, default, dedup. */
function checkProjectFilter(ui) {
  const select = ui.q('tasks-repo-filter')
  check(select, 'The tasks-repo-filter control is missing from the tasks controls')
  check(select.localName === 'select', 'The project filter must be a native select')
  check(!select.disabled, 'The project filter must stay enabled')
  const label = select.getAttribute('aria-label') ?? [...select.labels].map((node) => node.textContent.trim())[0] ?? ''
  check(label === 'Filter by project', 'Project filter accessible label: ' + label)
  const options = [...select.options].map((option) => [option.value, option.textContent])
  check(
    options.length === taskRepos.length + 1,
    'The project options must deduplicate the snapshot repos: ' + JSON.stringify(options),
  )
  check(
    JSON.stringify(options[0]) === JSON.stringify(['', 'All projects']),
    'The project filter must default to the empty value labeled "All projects": ' + JSON.stringify(options[0]),
  )
  check(
    JSON.stringify([...options.slice(1)].sort()) ===
      JSON.stringify([...taskRepos.map((value) => [value, value])].sort()),
    'Project options must be exactly the snapshot repos as value and label: ' + JSON.stringify(options.slice(1)),
  )
  check(
    JSON.stringify(taskRepos) === JSON.stringify([repo, SITE_REPO]),
    'Fixture project repos: ' + JSON.stringify(taskRepos),
  )
  return select
}

/** Fixture facts shared by the stream-resync stages and the final audit. */
const f1 = {}

function check(condition, message) {
  if (!condition) throw new Error(message)
}

async function waitFor(description, predicate, timeout = 4000) {
  const until = performance.now() + timeout
  while (performance.now() < until) {
    const result = predicate()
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

  // The loopback fixture receives each original request and audits its headers.
  const fetchFromFrame = win.fetch.bind(win)
  win.fetch = async (input, init) => {
    const response = await fetchFromFrame(input, init)
    const url = new URL(String(input), win.location.origin)
    if (
      url.origin === win.location.origin &&
      url.pathname === '/api/v1/events/stream' &&
      response.status === 200 &&
      response.headers.get('X-QA-Retention-Resync') === '1'
    ) {
      // Let the finite loopback response finish before the app consumes the
      // frame and cancels its reader. Live streams still use the fetch body.
      return new win.Response(await response.arrayBuffer(), { status: response.status, headers: response.headers })
    }
    if (
      url.origin === win.location.origin &&
      url.pathname + url.search === FIRST_LOG_PAGE_PATH &&
      (init?.method ?? 'GET') === 'GET' &&
      response.status === 200
    ) {
      // The run-log API cancels its reader after the expected rows while
      // Chromium may still hold the wire response open; buffer this one
      // finite loopback response like the retention resync above so the
      // cancellation never surfaces as net::ERR_ABORTED. Non-200s and every
      // other request keep the original streaming response.
      return new win.Response(await response.arrayBuffer(), { status: response.status, headers: response.headers })
    }
    if (
      url.origin === win.location.origin &&
      url.pathname === '/api/v1/tasks' &&
      (init?.method ?? 'GET') === 'GET' &&
      response.status === 200 &&
      Number(response.headers.get('X-QA-Managed-Status')) === 503
    ) {
      // Opt-in failed list read: convert the fixture's managed 200 into the
      // real status so the tasks query fails without polluting the browser's
      // network diagnostics. Every other request keeps its response.
      return new win.Response(await response.text(), {
        status: 503,
        headers: { 'Content-Type': 'application/json' },
      })
    }
    const status = Number(response.headers.get('X-QA-Managed-Status'))
    if (
      url.origin === win.location.origin &&
      url.pathname === repoPath &&
      init?.method === 'PUT' &&
      response.status === 200 &&
      [400, 409, 500].includes(status)
    ) {
      return new win.Response(await response.text(), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })
    }
    return response
  }
  await waitFor('login form or signed-in console', () => visible(q('auth-password')) || visible(q('tasks-page')))
  if (q('auth-password')) {
    fill('auth-username', FIXTURE_USERNAME)
    fill('auth-password', FIXTURE_PASSWORD)
    await click('sign-in')
  }
  return { frame, doc, win, q, text, visible, click, fill, navigate }
}

async function initial(ui, capacity, { noPrompts = false, minReconcile = 0, expectParked = false } = {}) {
  const { q, text, visible } = ui
  await waitFor(
    'initial task board and live status',
    () => visible(q('tasks-board')) && q('stream-status')?.dataset.state === 'live',
  )
  await waitFor('initial node snapshot', () => q('header-slots'))
  const queue = q('attention-queue')
  const badges = [...queue.querySelectorAll(testId('task-state-badge'))].map((el) => el.dataset.state).sort()
  check(badges.join(',') === 'needs_input,ready_to_merge,reconcile', 'Initial attention states: ' + badges)
  check(text('task-item-build', q('tasks-board')).includes('Compile console'), 'Initial task title missing')
  check(text('header-slots') === `1/${capacity} slots`, 'Initial slots: ' + text('header-slots'))
  check(text('header-active-runners') === '1 active runners', 'Initial runner count')
  check(text('node-unattached-alert') === '2 unattached runners', 'Initial unattached runner warning')
  if (noPrompts) {
    // The fixture holds no open attention yet: the scoped recovery may
    // consult the authoritative detail endpoint, but no prompt can be known.
    for (const id of ['input', 'merge', 'reconcile']) {
      check(!hasPrompt(ui, id), 'unexpected prompt before any open attention: ' + id)
    }
    const wrapper = q('tasks-controls')
    check(
      wrapper.scrollWidth <= wrapper.clientWidth,
      'Desktop controls must not scroll: ' + wrapper.scrollWidth + '/' + wrapper.clientWidth,
    )
  }
  // The scoped post-commit recovery (input, merge, reconcile) must quiesce
  // before the live stage's request-window assertions. With detail reads
  // gated, exactly the first two scoped reads park under the concurrency
  // cap — reconcile can only fire once a slot is released.
  await waitForState('initial attention recovery settled', (snapshot) => {
    if (expectParked) {
      const reads = [...snapshot.pendingReads].sort()
      return JSON.stringify(reads) === JSON.stringify(['/api/v1/tasks/input', '/api/v1/tasks/merge']) ? reads : null
    }
    const reconcile = snapshot.requests.filter(({ path }) => path === '/api/v1/tasks/reconcile').length
    return reconcile >= minReconcile && snapshot.pendingReads.every((path) => path.startsWith('/api/v1/tasks/'))
      ? snapshot
      : null
  })
}

async function live(ui) {
  const { frame, doc, q, text } = ui
  const before = await state()
  // The real heartbeat must be newer than the just-loaded node snapshot.
  await sleep(50)
  const response = await fetch('/qa/m2/emit', { method: 'POST' })
  check(response.ok, 'Fixture refused to emit events')
  const { revision } = await response.json()
  await waitFor(
    'task.updated moved and renamed the task',
    () =>
      text('task-item-build', q('tasks-board'))?.includes('Live build ' + revision) &&
      q('task-item-build', q('tasks-board'))?.querySelector(testId('task-state-badge')).dataset.state === 'running',
  )
  await waitFor(
    'attention.changed displayed the live prompt',
    () => text('task-attention-prompt-input', q('attention-queue')) === 'Needs input: Live prompt ' + revision,
  )
  await waitFor(
    'partial node.heartbeat updated slots',
    () => text('header-slots') === `${revision}/${before.capacity} slots`,
  )
  check(text('header-active-runners') === '1 active runners', 'Heartbeat lost active runner count')
  check(text('node-unattached-alert') === '2 unattached runners', 'Heartbeat lost unattached runner count')
  check(frame.contentDocument === doc, 'SSE replaced the document')
  const during = await state()
  const requests = during.requests.slice(before.requests.length)
  // Both documents can refresh node info once, depending on the throttle.
  check(
    requests.length > 0 &&
      requests.length <= before.streams &&
      during.pendingNodeReads === requests.length &&
      requests.every(({ method, path }) => method === 'GET' && path === '/api/v1/node/info'),
    'Expected only parked authoritative node GETs during SSE: ' + JSON.stringify(requests),
  )
  const release = await fetch('/qa/m2/release', { method: 'POST' })
  check(release.ok, 'Fixture did not release the node GET')
  await waitFor('node snapshot after release', () => text('header-slots') === `1/${before.capacity} slots`)
}

function noOverflow(ui) {
  const root = ui.doc.documentElement
  check(root.clientWidth === 390, 'Expected a 390px viewport')
  for (const element of [root, ui.doc.querySelector('main'), ui.q('node-toolbar')]) {
    check(
      element.scrollWidth <= element.clientWidth,
      `Horizontal overflow in ${element.tagName}: ${element.scrollWidth}/${element.clientWidth}`,
    )
  }
}

function touchControls(ui, surface) {
  const buttons = [...surface.querySelectorAll('button')].filter(ui.visible)
  check(buttons.length > 0, 'Expected visible touch buttons')
  for (const button of buttons) {
    const { width, height } = button.getBoundingClientRect()
    check(width >= 40 && height >= 40, `${button.dataset.testid}: touch target ${width}×${height}`)
  }
}

function mobileLayout(ui) {
  noOverflow(ui)
  const board = ui.q('tasks-board')
  const cards = [...board.querySelectorAll('[data-testid^="task-item-"]')].map((item) => item.getBoundingClientRect())
  check(cards.length === 5, 'Expected all five board cards')
  check(
    cards.every(
      ({ left, width }, i) =>
        left === cards[0].left && width === cards[0].width && (i === 0 || cards[i - 1].bottom <= cards[i].top),
    ),
    'Task cards do not share a single column',
  )
  touchControls(ui, ui.q('tasks-page'))
  touchControls(ui, ui.q('node-toolbar'))
}

async function drain(ui, capacity) {
  for (const mode of ['stage', 'task']) {
    await ui.click('node-drain-' + mode)
    await waitFor(
      'drain ' + mode,
      () => ui.text('header-drain-state') === 'Draining (' + mode + ')' && /\/0 slots$/.test(ui.text('header-slots')),
    )
    if (ui.win.innerWidth < 640) touchControls(ui, ui.q('node-toolbar'))
    await ui.click('node-undrain')
    await waitFor(
      'undrain ' + mode,
      () =>
        ui.text('header-drain-state') === 'Accepting tasks' && ui.text('header-slots')?.endsWith(`/${capacity} slots`),
    )
  }
}

async function cockpit(ui) {
  const { doc, q, click, fill, navigate, win } = ui
  const matching = () =>
    [...doc.querySelectorAll('[data-testid^="task-item-"]')]
      .filter((item) => !q('attention-queue').contains(item))
      .map((item) => item.dataset.testid)
  fill('tasks-search', 'Live build')
  await waitFor('search narrows the board to the live task', () => matching().join() === 'task-item-build')
  fill('tasks-state-filter', 'queued')
  await waitFor('state filter excludes the running result', () => q('tasks-filtered-empty'))
  fill('tasks-state-filter', 'running')
  await waitFor('state filter includes the running result', () => matching().join() === 'task-item-build')
  await click('tasks-view-list')
  await waitFor(
    'list keeps the filtered result',
    () =>
      !q('tasks-board') &&
      q('tasks-view-list').getAttribute('aria-pressed') === 'true' &&
      matching().join() === 'task-item-build',
  )
  await click('tasks-view-board')
  await waitFor(
    'board restored',
    () =>
      q('tasks-board') &&
      q('tasks-view-board').getAttribute('aria-pressed') === 'true' &&
      matching().join() === 'task-item-build',
  )
  await navigate('/attention', 'attention-page')
  // The visit's ledger: capture immediately before the click so the delta
  // pins exactly the page's three scoped reads — no list, node or stream
  // request, and no writes.
  const beforeVisit = await state()
  await click('task-item-input')
  // The attention card opens the REAL task detail route: the snapshot,
  // actor panel and the newest run's log page render from the shared
  // task-detail fixture data re-stamped onto this task.
  const inDetail = (selector) => doc.querySelector(`[data-testid="task-detail-page"] ${selector}`)
  const detailTitle = () => inDetail('h1')?.textContent.trim()
  await waitFor(
    'task link opened the detail route',
    () => win.location.pathname === '/tasks/input' && detailTitle() === 'Review build options',
  )
  check(q('back-link')?.getAttribute('href') === '/tasks', 'The detail back link must return to /tasks')
  check(q('task-state-badge')?.dataset.state === 'needs_input', 'The detail state badge must mirror the list')
  check(q('task-issue-key')?.textContent === repo + '#269', 'Unexpected detail issue key')
  check(q('task-revision')?.textContent === 'rev 1', 'The detail revision must come from the snapshot')
  // Representative actor + selected-run assertions; the dedicated task-detail
  // scenario already covers the full forest, turn aggregation and log paging.
  await waitFor('realistic actor panel rendered', () => doc.querySelectorAll(testId('actor-item')).length === 3)
  const actorItem = (id) => doc.querySelector(`[data-testid="actor-item"][data-actor-id="${id}"]`)
  check(actorItem('actor-lead').contains(actorItem(ACTOR_ID)), 'The worker actor must nest under the lead actor')
  await waitFor('shared run list rendered', () => doc.querySelectorAll(testId('run-item')).length === 6)
  check(q('selected-run')?.dataset.runId === String(LATEST_RUN_ID), 'The newest run must be selected by default')
  // The real fixture log page rendered at least one row of the selected run.
  await waitFor('newest run log rendered', () => doc.querySelectorAll(testId('run-log-row')).length > 0)
  // input carries attention:null at this stage: reply and cancel must stay
  // disabled, naming the missing open attention — without fixture mutation.
  const reason = 'Requires the open attention for this state'
  for (const id of ['action-reply', 'action-cancel']) {
    const button = q(id)
    check(button?.disabled === true, id + ' must stay disabled without an open attention')
    check(
      button.getAttribute('title') === reason,
      id + ' must name the missing attention, got: ' + button.getAttribute('title'),
    )
  }
  const delta = (await state()).requests.slice(beforeVisit.requests.length)
  const visitPaths = ['/api/v1/tasks/input', '/api/v1/tasks/input/actors', FIRST_LOG_PAGE_PATH]
  check(
    delta.length === 3 &&
      delta.every(({ method }) => method === 'GET') &&
      visitPaths.every((path) => delta.filter(({ path: seen }) => seen === path).length === 1),
    'The detail visit must add exactly one detail/actors/log-page GET: ' +
      JSON.stringify(delta.map(({ method, path }) => method + ' ' + path)),
  )
}

// --- #421: the project (repo) filter --------------------------------------
// The select must offer exactly the snapshot's distinct repos plus the empty
// "All projects" default; the options survive constrained results; narrowing
// works in both views while the attention queue stays independent; search,
// state and project combine through the existing filtered-empty notice.
async function repoFilter(ui) {
  const { doc, q, fill, click, navigate, visible } = ui
  await navigate('/tasks', 'tasks-page')
  await waitFor('board after returning from the detail route', () => visible(q('tasks-board')))
  const select = checkProjectFilter(ui)
  check(select.value === '', 'The project filter must default to All projects')
  check(boardSignature(ui) === ALL_BOARD, 'Default project must show every task: ' + boardSignature(ui))
  check(
    queueStates(ui).join(',') === 'needs_input,ready_to_merge,reconcile',
    'Unexpected queue before project filtering: ' + queueStates(ui).join(','),
  )

  fill('tasks-repo-filter', SITE_REPO)
  await waitFor('second-project board', () => boardSignature(ui) === 'task-item-build,task-item-done')
  check(select.value === SITE_REPO, 'The narrowed board lost the selected project')
  checkProjectFilter(ui)
  check(
    queueStates(ui).join(',') === 'needs_input,ready_to_merge,reconcile',
    'The attention queue must ignore the project filter: ' + queueStates(ui).join(','),
  )
  check((promptText(ui, 'input') ?? '').startsWith('Needs input: '), 'The open prompt must survive project filtering')

  fill('tasks-repo-filter', repo)
  await waitFor(
    'primary-project board',
    () => boardSignature(ui) === 'task-item-input,task-item-merge,task-item-reconcile',
  )
  fill('tasks-repo-filter', '')
  await waitFor('default project restored', () => boardSignature(ui) === ALL_BOARD)

  // Both views must honor the project filter.
  fill('tasks-repo-filter', SITE_REPO)
  await waitFor(
    'second-project board before the view toggle',
    () => boardSignature(ui) === 'task-item-build,task-item-done',
  )
  await click('tasks-view-list')
  await waitFor(
    'list honors the project filter',
    () =>
      !q('tasks-board') &&
      q('tasks-view-list').getAttribute('aria-pressed') === 'true' &&
      boardSignature(ui) === 'task-item-build,task-item-done',
  )
  await click('tasks-view-board')
  await waitFor(
    'board honors the project filter again',
    () =>
      visible(q('tasks-board')) &&
      q('tasks-view-board').getAttribute('aria-pressed') === 'true' &&
      boardSignature(ui) === 'task-item-build,task-item-done',
  )

  // Three-way filtering shares the existing notices and keeps the options.
  fill('tasks-search', 'Live build')
  await waitFor('search narrows first', () => boardSignature(ui) === 'task-item-build')
  checkProjectFilter(ui)
  fill('tasks-state-filter', 'running')
  await waitFor('search + project + state combined', () => boardSignature(ui) === 'task-item-build')
  check(!q('tasks-filtered-empty'), 'The combined result must render')
  // With search and state pinned, the project alone flips the result: the
  // live build belongs to the second project, so the primary repo renders
  // the shared empty notice, and switching back recovers the row without
  // dropping any other filter.
  fill('tasks-repo-filter', repo)
  await waitFor(
    'repo alone empties the combined result',
    () => visible(q('tasks-filtered-empty')) && boardSignature(ui) === '',
  )
  checkProjectFilter(ui)
  check(select.value === repo, 'The emptied combined result lost the flipped project')
  fill('tasks-repo-filter', SITE_REPO)
  await waitFor(
    'repo change recovers the combined row',
    () => !q('tasks-filtered-empty') && boardSignature(ui) === 'task-item-build',
  )
  checkProjectFilter(ui)
  check(select.value === SITE_REPO, 'The recovered combined result lost the second project')
  fill('tasks-state-filter', 'queued')
  await waitFor('combined filters render the shared empty notice', () => visible(q('tasks-filtered-empty')))
  check(boardSignature(ui) === '', 'The empty notice must replace every board card')
  checkProjectFilter(ui)
  check(select.value === SITE_REPO, 'The empty notice lost the selected project')

  // Full restoration, then keyboard access.
  fill('tasks-search', '')
  fill('tasks-state-filter', 'all')
  fill('tasks-repo-filter', '')
  await waitFor('filters fully restored', () => boardSignature(ui) === ALL_BOARD && !q('tasks-filtered-empty'))
  select.focus()
  check(doc.activeElement === select, 'The project filter must be keyboard-focusable')
}

// --- #421: failed list reads keep their distinct state ---------------------
// The stats stage arms three managed 503s and stages a second retention
// resync while the tasks query is inactive on /stats: the resync
// invalidation marks the cached snapshot stale without any staleTime
// wall-clock wait, so navigating back remounts into a deterministic
// refetch. The three failures (initial attempt + the two bounded retries)
// must surface the shared error card — never the filter row, board or
// empty notices — and the explicit retry recovers with the project filter
// intact.
async function repoQueryFailure(ui) {
  const { q, text, click, navigate, visible } = ui
  await navigate('/tasks', 'tasks-page')
  await waitFor('failed tasks query renders its error card', () => visible(q('tasks-error')), 10000)
  check(!q('tasks-filtered-empty') && !q('tasks-empty'), 'A failed query must not render filter/empty notices')
  check(!q('tasks-board'), 'A failed query must not render the board')
  const message = text('tasks-error-message')
  check(
    message.includes('503') && message.includes('***') && !message.includes(REDACTION_PROBE),
    'Unsafe failed-list cause: ' + message,
  )
  // The shared cause contract: bounded and single-line, so the fixture's
  // embedded newline and secret must both be gone from the rendered copy.
  check(!/[\r\n\u0085\u2028\u2029]/.test(message), 'Multi-line failed-list cause: ' + JSON.stringify(message))
  check(message.length <= 280, 'Unbounded failed-list cause: ' + message.length + ' chars')
  await click('tasks-error-retry')
  await waitFor(
    'recovered board after the explicit retry',
    () => visible(q('tasks-board')) && visible(q('tasks-repo-filter')),
  )
  check(!q('tasks-error'), 'The error card must clear after recovery')
  const select = checkProjectFilter(ui)
  check(select.value === '', 'The recovered project filter must start from the default')
  check(boardSignature(ui) === ALL_BOARD, 'Recovered board must show every task: ' + boardSignature(ui))
}

async function mobileRepoFilter(ui) {
  const { doc, q, fill, visible } = ui
  await waitFor(
    'mobile board with the default project',
    () => visible(q('tasks-board')) && boardSignature(ui) === ALL_BOARD,
  )
  const select = checkProjectFilter(ui)
  check(select.value === '', 'Mobile project filter must default to All projects')
  fill('tasks-repo-filter', SITE_REPO)
  await waitFor('mobile second-project board', () => boardSignature(ui) === 'task-item-build,task-item-done')
  checkProjectFilter(ui)
  check(
    queueStates(ui).join(',') === 'needs_input,ready_to_merge,reconcile',
    'Mobile attention queue must ignore the project filter: ' + queueStates(ui).join(','),
  )
  check(
    (promptText(ui, 'input') ?? '').length > 0 && (promptText(ui, 'reconcile') ?? '').length > 0,
    'Mobile prompts must survive project filtering',
  )
  noOverflow(ui)
  fill('tasks-repo-filter', '')
  await waitFor('mobile default project restored', () => boardSignature(ui) === ALL_BOARD)
  select.focus()
  check(doc.activeElement === select, 'Mobile project filter must be keyboard-focusable')
}

// --- F1: retention resync, same-cursor hydration, audited detail recovery -
// The fixture drops the stream window (real close), models one lost open
// attention only the authoritative detail endpoint still knows, and the
// gates pin the ordering: the list snapshot stays parked while same-cursor
// open frames arrive, and detail reads park until the commit scopes them.
async function streamResync(ui) {
  const { q, visible, navigate, win } = ui
  // Gate first so a possible stale-remount refetch drains inside the
  // preflight instead of racing the resync stage.
  await post('/qa/m2/gate', { tasks: true, detail: true })
  await navigate('/tasks', 'tasks-page')
  let stale = false
  const preflightDeadline = performance.now() + 600
  while (performance.now() < preflightDeadline) {
    if ((await state()).pendingReads.includes('/api/v1/tasks')) {
      stale = true
      break
    }
    await sleep(50)
  }
  if (stale) {
    await post('/qa/m2/release', { target: 'tasks' })
    await waitForState('preflight recovery parked', (snapshot) => (snapshot.pendingReads.length > 0 ? snapshot : null))
    await post('/qa/m2/release', { target: 'detail' })
    await sleep(120)
  }
  await post('/qa/m2/gate', { tasks: true, detail: true })
  await waitFor('tasks controls ready', () => visible(q('tasks-controls')))

  const resync = await post('/qa/m2/resync')
  f1.preCursor = resync.previousCursor
  f1.resyncCursor = resync.resyncCursor
  f1.lostPrompt = resync.lostPrompt
  f1.lostAttentionId = resync.lostAttentionId
  // Closing stream: the console reconnects, consumes the retention resync
  // (explicit latest cursor) and reconnects again resuming exactly from it.
  const resumes = await waitForState('reconnects after the resync', (snapshot) =>
    snapshot.streamLastEventIds.length >= 3 && snapshot.streams === 1 ? snapshot.streamLastEventIds : null,
  )
  check(
    JSON.stringify(resumes) === JSON.stringify([null, f1.preCursor, f1.resyncCursor]),
    'Unexpected stream resume sequence: ' + JSON.stringify(resumes),
  )
  await waitFor('resync badge while the snapshot refetch is parked', () => visible(q('tasks-resync')))
  // The resume carries no historical replay: the retention gap is closed for
  // good and only the authoritative detail endpoint can restore lost prompts.
  // Open attention at the SAME cursor as the parked list snapshot: buffered
  // before the commit, replayed by it — never dropped as covered history.
  const sameCursorPrompt = 'Reconcile plan ' + (resync.lostFrame + 1)
  f1.sameCursorPrompt = sameCursorPrompt
  const openFrame = await post('/qa/m2/attention', {
    task: 'reconcile',
    status: 'open',
    prompt: sameCursorPrompt,
    close: true,
  })
  check(openFrame.frame === resync.lostFrame + 1, 'unexpected same-cursor frame id')
  f1.beforeCommitCursor = String(openFrame.frame)
  // The reconnect echoes the open event's ID only after the client reads it.
  await waitForState(
    'stream acknowledged the open event before the list commit',
    (snapshot) => snapshot.streamLastEventIds.at(-1) === f1.beforeCommitCursor && snapshot.streams === 1,
  )
  check(!hasPrompt(ui, 'reconcile'), 'frame applied before the list commit')
  const parked = await state()
  check(parked.cursor === String(openFrame.frame), 'list cursor ' + parked.cursor + ' is not the same-cursor frame')
  check(parked.pendingReads.includes('/api/v1/tasks'), 'list refetch is not parked')
  f1.parkedCount = parked.requests.length
  await post('/qa/m2/release', { target: 'tasks' })
  await waitFor(
    'same-cursor replay hydrated at commit',
    () => promptText(ui, 'reconcile') === 'Reconcile: ' + sameCursorPrompt,
  )
  const list = (await state()).requests.findLast(({ path }) => path === '/api/v1/tasks')
  check(list?.streamCursor === f1.beforeCommitCursor, 'The committed list cursor must match the open event ID')
  check(!visible(q('tasks-resync')), 'resync badge stuck after commit')
  check(!hasPrompt(ui, 'input') && !hasPrompt(ui, 'merge'), 'commit invented prompts before authoritative answers')
  // The commit scopes recovery to exactly the two prompts unknown to the
  // overlay; the reconciled task must not be re-requested.
  const pending = await waitForState('scoped detail recovery parked', (snapshot) =>
    snapshot.pendingReads.length === 2 ? snapshot.pendingReads : null,
  )
  check(
    JSON.stringify([...pending].sort()) === JSON.stringify(['/api/v1/tasks/input', '/api/v1/tasks/merge']),
    'Recovery requested unexpected details: ' + JSON.stringify(pending),
  )
}

async function streamRecovery(ui) {
  await post('/qa/m2/release', { target: 'detail' })
  await waitFor(
    'detail recovered the lost prompt',
    () => promptText(ui, 'merge') === 'Ready to merge: ' + f1.lostPrompt,
  )
  check(!hasPrompt(ui, 'input'), 'null detail did not keep the prompt closed')
  const after = await state()
  const window = after.requests.slice(f1.parkedCount)
  check(
    window.length === 2 &&
      window.every(
        ({ method, path }) => method === 'GET' && ['input', 'merge'].includes(path.slice('/api/v1/tasks/'.length)),
      ),
    'Recovery issued unexpected requests: ' + JSON.stringify(window),
  )
}

async function streamResolution(ui) {
  const before = await state()
  const prompt = 'Fresh input question ' + before.cursor
  await post('/qa/m2/attention', { task: 'input', status: 'open', prompt })
  await waitFor('open stream hydration after the commit', () => promptText(ui, 'input') === 'Needs input: ' + prompt)
  const hydrated = await state()
  check(
    hydrated.requests.length === before.requests.length,
    'hydration after the commit issued requests: ' + JSON.stringify(hydrated.requests.slice(before.requests.length)),
  )
  await post('/qa/m2/attention', { task: 'merge', status: 'resolved' })
  await waitFor('resolution closed the prompt', () => !hasPrompt(ui, 'merge'))
  await waitFor('queue dropped the resolved task', () => queueStates(ui).join(',') === 'needs_input,reconcile')
  // A stale open replay (same attention id, fresh stream id) must not
  // resurrect the resolved prompt.
  await post('/qa/m2/replay', {
    task: 'merge',
    attentionId: f1.lostAttentionId,
    prompt: f1.lostPrompt,
  })
  await sleep(150)
  check(!hasPrompt(ui, 'merge'), 'stale replay restored the resolved prompt')
  check(queueStates(ui).join(',') === 'needs_input,reconcile', 'stale replay requeued the resolved task')
  check(promptText(ui, 'input') === 'Needs input: ' + prompt, 'resolution disturbed the unrelated prompt')
  const end = await state()
  check(
    end.requests.length === before.requests.length,
    'resolution stage issued requests: ' + JSON.stringify(end.requests.slice(before.requests.length)),
  )
}

// --- F1 (fresh mobile document): same-cursor hydration AFTER the commit ---
// Before the mobile document opens, the fixture gates detail reads and
// reserves one open input frame (cursor advanced, frame undelivered). The
// fresh document commits its list snapshot at exactly the reserved cursor,
// the scoped recovery details park, and only the later reserved frame —
// delivered on the existing stream at that same cursor — hydrates the prompt.
async function mobileSameCursor(ui) {
  // The fresh document's recovery parked exactly its two first scoped reads
  // under the concurrency cap; reconcile waits for a freed slot.
  await waitForState('scoped mobile reads parked', (snapshot) => {
    const reads = [...snapshot.pendingReads].sort()
    return JSON.stringify(reads) === JSON.stringify(['/api/v1/tasks/input', '/api/v1/tasks/merge']) ? reads : null
  })
  for (const id of ['input', 'merge', 'reconcile']) {
    check(!hasPrompt(ui, id), 'prompt before any delivered answer: ' + id)
  }
  // The fresh document committed at exactly the reserved cursor.
  const ledger = (await state()).requests
  const listEntry = [...ledger].reverse().find(({ path }) => path === '/api/v1/tasks')
  check(
    listEntry && listEntry.streamCursor === String(f1.reservedFrame),
    'List cursor ' + (listEntry && listEntry.streamCursor) + ' is not the reserved frame ' + f1.reservedFrame,
  )
  // Deliver the reserved open frame at that same cursor on the live stream.
  await post('/qa/m2/replay', {
    task: 'input',
    attentionId: f1.reservedAttentionId,
    prompt: f1.reservedPrompt,
    frameId: f1.reservedFrame,
  })
  await waitFor(
    'same-cursor hydration after the commit',
    () => promptText(ui, 'input') === 'Needs input: ' + f1.reservedPrompt,
  )
  const mid = await state()
  check(
    mid.pendingReads.includes('/api/v1/tasks/input'),
    'The input detail read must stay parked until the stream prompt appears',
  )
  await post('/qa/m2/release', { target: 'detail' })
  // The freed slot must still scope the remaining read to reconcile.
  await waitForState('scoped mobile details settled', (snapshot) => {
    const reconcile = snapshot.requests.filter(({ path }) => path === '/api/v1/tasks/reconcile').length
    return reconcile >= 2 && snapshot.pendingReads.length === 0 ? snapshot : null
  })
  // The merge null verdict keeps its prompt closed; the reconcile detail
  // authoritatively restores the still-open cross-document prompt.
  check(!hasPrompt(ui, 'merge'), 'merge prompt must stay closed after its null detail')
  await waitFor(
    'mobile reconcile detail prompt',
    () => promptText(ui, 'reconcile') === 'Reconcile: ' + f1.sameCursorPrompt,
  )
}

// --- F2: parked ambiguous write survives navigation -----------------------
async function parkedWrite(ui) {
  const { q, text, fill, click, navigate } = ui
  await navigate('/settings', 'settings-page')
  await waitFor('repository configuration loaded', () => editorValue(ui))
  const before = await state()
  await post('/qa/m2/gate', { repoWrite: true })
  const draft = override('parked-500')
  fill('repo-config-editor', draft)
  await click('repo-config-save')
  const parked = await waitForState('repository write parked', (snapshot) =>
    snapshot.pendingRepoWrites === 1 ? snapshot : null,
  )
  const [put] = parked.requests.slice(before.requests.length)
  check(
    put && put.method === 'PUT' && put.path === repoPath && put.body.required_label === 'parked-500',
    'Unexpected parked write: ' + JSON.stringify(put),
  )
  check(put.ifMatch === before.etag, 'Parked PUT sent If-Match ' + put.ifMatch + ' instead of ' + before.etag)
  // The in-flight write must not block navigation, and the draft survives it.
  await navigate('/stats', 'stats-page')
  await waitFor('stats render while the write is parked', () => text('stats-tokens-total') === '120')
  const onStats = await state()
  check(
    onStats.requests.slice(parked.requests.length).every(({ path }) => path !== repoPath),
    'Repository was re-read while the write was parked',
  )
  check(onStats.pendingRepoWrites === 1, 'The parked write changed while navigating')
  // Releasing answers the committed write with the intentional 500; the
  // managed conversion keeps the browser diagnostics empty.
  await post('/qa/m2/release', { target: 'repoWrite' })
  await waitForState('parked write released', (snapshot) => (snapshot.pendingRepoWrites === 0 ? snapshot : null))
  const committed = await waitForState('fixture committed the ambiguous write', (snapshot) =>
    snapshot.config.required_label === 'parked-500' ? snapshot : null,
  )
  check(committed.etag !== before.etag, 'Committed write did not advance the etag')
  await navigate('/settings', 'settings-page')
  await waitFor('uncertain write notice rendered', () => text('repo-config-result')?.includes('fixture storage error'))
  const notice = text('repo-config-result')
  check(
    notice.includes('500') && notice.includes('***') && !notice.includes(REDACTION_PROBE),
    'Unsafe error cause: ' + notice,
  )
  check(notice.includes('Refresh latest configuration'), 'Missing reconciliation guidance: ' + notice)
  check(editorValue(ui) === draft, 'Original draft lost across navigation')
  check(!q('repo-config-conflict'), 'Unexpected conflict banner for an uncertain write')
  const returned = await state()
  check(
    returned.requests.slice(onStats.requests.length).every(({ path }) => path !== repoPath),
    'Ambiguous write was read back without an explicit Refresh',
  )
  check(writes(returned).length === writes(before).length + 1, 'A second PUT was issued')
  // The committed state may only be read back via the explicit Refresh.
  await click('repo-config-refresh')
  await waitFor('explicit refresh confirmation', () => text('repo-config-result') === 'Latest configuration loaded.')
  check(JSON.parse(editorValue(ui)).required_label === 'parked-500', 'Refresh did not read back the committed write')
  const refreshed = await state()
  const refreshReads = refreshed.requests.slice(returned.requests.length)
  check(
    refreshReads.length === 1 && refreshReads[0].method === 'GET' && refreshReads[0].path === repoPath,
    'Refresh issued unexpected requests: ' + JSON.stringify(refreshReads),
  )
}

// --- F3: 390px filter controls scroll without page overflow ---------------
async function mobileControls(ui) {
  const { doc, q } = ui
  const root = doc.documentElement
  check(root.clientWidth === 390, 'Expected a 390px viewport')
  const wrapper = q('tasks-controls')
  check(wrapper, 'tasks-controls wrapper missing')
  const bounds = wrapper.getBoundingClientRect()
  check(
    bounds.width <= root.clientWidth && bounds.width > root.clientWidth - 40,
    'Wrapper width ' + bounds.width + ' does not track the viewport',
  )
  check(
    wrapper.scrollWidth > wrapper.clientWidth,
    'Controls do not overflow at 390px: ' + wrapper.scrollWidth + '/' + wrapper.clientWidth,
  )
  check(wrapper.scrollLeft <= 8, 'Controls should start near the left edge: ' + wrapper.scrollLeft)
  const controls = [
    'tasks-search',
    'tasks-state-filter',
    'tasks-repo-filter',
    'tasks-view-board',
    'tasks-view-list',
  ].map((id) => q(id))
  // Keyboard accessibility: focusing the trailing control scrolls it into
  // view inside the wrapper.
  const list = q('tasks-view-list')
  list.focus()
  check(doc.activeElement === list, 'List control did not receive focus')
  await waitFor('focusing the trailing control scrolled it into view', () => wrapper.scrollLeft > 0)
  const maxScroll = wrapper.scrollWidth - wrapper.clientWidth
  check(
    wrapper.scrollLeft >= maxScroll - 8,
    'Trailing control not fully in view: ' + wrapper.scrollLeft + '/' + maxScroll,
  )
  for (const control of controls) {
    check(ui.visible(control), 'Control is not rendered')
    const box = control.getBoundingClientRect()
    check(box.width >= 40 && box.height >= 40, `${control.dataset.testid}: touch target ${box.width}×${box.height}`)
  }
  const listBox = list.getBoundingClientRect()
  check(
    listBox.left >= bounds.left - 1 && listBox.right <= bounds.right + 1,
    'Focused trailing control is not visible inside the wrapper',
  )
  // Focusing the leading control scrolls back: every control stays reachable.
  const search = q('tasks-search')
  search.focus()
  check(doc.activeElement === search, 'Search control did not receive focus')
  await waitFor('focusing the leading control scrolled back', () => wrapper.scrollLeft <= 8)
  // The wrapper absorbs the overflow: the page itself never scrolls.
  for (const element of [root, doc.querySelector('main'), q('tasks-page')]) {
    check(
      element.scrollWidth <= element.clientWidth,
      `Horizontal overflow in ${element.getAttribute('data-testid') ?? element.tagName}: ${element.scrollWidth}/${element.clientWidth}`,
    )
  }
}

const override = (label) => JSON.stringify({ required_label: label })
const editorValue = (ui) => ui.q('repo-config-editor')?.value
const writes = (snapshot) => snapshot.requests.filter(({ method }) => method !== 'GET')

async function saveRepo(ui, label) {
  await waitFor('repository configuration loaded', () => editorValue(ui))
  check(ui.q('settings-repo').value === repo, 'Wrong repository selected')
  ui.fill('repo-config-editor', override(label))
  await ui.click('repo-config-save')
  await waitFor('save confirmation', () => ui.text('repo-config-result') === 'Repository configuration saved.')
  check(JSON.parse(editorValue(ui)).required_label === label, 'Saved value not rendered in editor')
  check((await state()).config.required_label === label, 'Repository override not persisted by fixture')
}

async function conflict(ui) {
  const draft = override('conflicting-draft')
  ui.fill('repo-config-editor', draft)
  await ui.click('repo-config-save')
  await waitFor('409 conflict message', () =>
    ui.text('repo-config-conflict')?.includes('state or configuration changed'),
  )
  check(editorValue(ui) === draft && ui.q('repo-config-editor').readOnly, 'Conflict lost the draft or left it editable')
  check(ui.q('repo-config-save').disabled, 'Save must be disabled until Refresh')
  const before = await state()
  await ui.click('repo-config-refresh')
  await waitFor('refreshed editor', () => ui.text('repo-config-result') === 'Latest configuration loaded.')
  check(JSON.parse(editorValue(ui)).required_label === 'external-change', 'Refresh did not show the external value')
  check(!ui.q('repo-config-conflict') && !ui.q('repo-config-editor').readOnly, 'Conflict did not clear')
  const previous = ui.q('repo-config-previous-draft')
  previous.querySelector('summary').click()
  check(
    ui.visible(previous.querySelector('pre')) && previous.querySelector('pre').textContent === draft,
    'Previous draft is not visible after Refresh',
  )
  const refreshRequests = (await state()).requests.slice(before.requests.length)
  check(
    refreshRequests.length === 1 && refreshRequests[0].method === 'GET' && refreshRequests[0].path === repoPath,
    'Refresh did not issue exactly one repository GET',
  )
  await saveRepo(ui, 'after-refresh')
}

async function errors(ui) {
  for (const [label, status, cause] of [
    ['bad-draft', 400, 'fixture rejected label'],
    ['uncertain-draft', 500, 'fixture storage error'],
  ]) {
    const before = await state()
    const draft = override(label)
    ui.fill('repo-config-editor', draft)
    await ui.click('repo-config-save')
    await waitFor('rendered ' + status + ' cause', () => ui.text('repo-config-result')?.includes(cause))
    const result = ui.text('repo-config-result')
    check(
      result.includes(String(status)) && result.includes('***') && !result.includes(REDACTION_PROBE),
      'Unsafe error cause: ' + result,
    )
    if (status === 500) check(result.includes('Refresh latest configuration'), '500 missing reconciliation guidance')
    check(editorValue(ui) === draft, status + ' lost the draft')
    const after = await state()
    check(
      writes(after).length === writes(before).length + 1 && after.etag === before.etag,
      status + ' repeated or changed the write',
    )
  }
}

async function hardStop(ui) {
  await ui.click('node-scan')
  await waitFor('Scan accepted', () => ui.text('node-control-result') === 'Scan queued.')
  const before = await state()
  await ui.click('node-more-actions')
  await ui.click('node-hard-stop')
  await waitFor('hard stop confirmation', () => ui.visible(ui.q('node-hard-stop-dialog')))
  await waitFor('Hard Stop focused Cancel', () => ui.doc.activeElement === ui.q('node-hard-stop-cancel'))
  touchControls(ui, ui.q('node-hard-stop-dialog'))
  await ui.click('node-hard-stop-cancel')
  await waitFor('cancel closed the dialog', () => !ui.visible(ui.q('node-hard-stop-dialog')))
  const cancelled = await state()
  check(!cancelled.stopped && writes(cancelled).length === writes(before).length, 'Cancel submitted a write')
  await ui.click('node-more-actions')
  await ui.click('node-hard-stop')
  await ui.click('node-hard-stop-confirm')
  await waitFor('Hard Stop accepted', () => ui.text('node-control-result') === 'Hard Stop accepted.')
  check((await state()).stopped, 'Fixture did not record the simulated stop')
}

async function auditRequests() {
  const snapshot = await state()
  const { requests } = snapshot
  const drainWrites = [
    ['POST', '/api/v1/node/drain', { mode: 'stage' }, null],
    ['POST', '/api/v1/node/undrain', null, null],
    ['POST', '/api/v1/node/drain', { mode: 'task' }, null],
    ['POST', '/api/v1/node/undrain', null, null],
  ]
  const configWrite = (label, revision) => ['PUT', repoPath, { required_label: label }, `"qa-repo-${revision}"`]
  const expected = [
    ...drainWrites,
    configWrite('desktop-edit', 1),
    ['PUT', '/api/v1/node/config', { max_concurrent_tasks: 5 }, null],
    configWrite('conflicting-draft', 2),
    configWrite('after-refresh', 3),
    configWrite('parked-500', 4),
    configWrite('bad-draft', 5),
    configWrite('uncertain-draft', 5),
    ...drainWrites,
    configWrite('mobile-edit', 5),
    ['POST', '/api/v1/discovery/scan', null, null],
    ['POST', '/api/v1/node/shutdown?kill_runners=true', null, null],
  ]
  const actual = writes(snapshot)
  check(
    JSON.stringify(actual.map(({ method, path, body, ifMatch }) => [method, path, body, ifMatch])) ===
      JSON.stringify(expected),
    'Unexpected write ledger: ' +
      JSON.stringify(actual.map(({ method, path, body, ifMatch }) => [method, path, body, ifMatch])),
  )
  check(
    actual.every(({ idempotencyKey }) => typeof idempotencyKey === 'string' && idempotencyKey.length > 0),
    'Missing Idempotency-Key',
  )
  check(new Set(actual.map(({ idempotencyKey }) => idempotencyKey)).size === actual.length, 'Duplicate Idempotency-Key')
  check(requests.every(hasSession), 'Unexpected request authentication')
  const reads = requests.filter(({ method }) => method === 'GET')
  const detailPath = (id) => '/api/v1/tasks/' + id
  const readPaths = [
    '/api/v1/node/info',
    '/api/v1/events/stream',
    '/api/v1/tasks',
    repoPath,
    '/api/v1/stats?range=7d',
    '/api/v1/stats?range=30d',
    detailPath('input'),
    detailPath('merge'),
    detailPath('reconcile'),
    // The cockpit stage's detail visit: actor panel snapshot plus the
    // default (newest) run's first log page.
    detailPath('input') + '/actors',
    FIRST_LOG_PAGE_PATH,
  ]
  check(
    reads.every(
      ({ path, idempotencyKey, ifMatch }) => readPaths.includes(path) && idempotencyKey === null && ifMatch === null,
    ) && readPaths.every((path) => reads.some((request) => request.path === path)),
    'Unexpected daemon read paths or headers',
  )
  // Scoped audited attention recovery: detail GETs only ever target the
  // attention-state tasks (cookie transport proven above) with bounded counts —
  // the deterministic core is four commits' worth of scoped reads (initial,
  // first resync, failed-list recovery, mobile) plus the cockpit stage's
  // single detail visit.
  const detailCounts = ['input', 'merge', 'reconcile'].map(
    (id) => reads.filter(({ path }) => path === detailPath(id)).length,
  )
  check(
    detailCounts[0] >= 5 &&
      detailCounts[1] >= 4 &&
      detailCounts[2] >= 3 &&
      detailCounts.reduce((a, b) => a + b, 0) <= 12,
    'Unexpected task detail GET counts (input/merge/reconcile): ' + detailCounts.join('/'),
  )
  // The detail visit reads the actor panel exactly once and the selected
  // run's first log page exactly once.
  const actorsReads = reads.filter(({ path }) => path === detailPath('input') + '/actors').length
  const logReads = reads.filter(({ path }) => path === FIRST_LOG_PAGE_PATH).length
  check(
    actorsReads === 1 && logReads === 1,
    'Unexpected detail-visit read counts (actors/run-log): ' + actorsReads + '/' + logReads,
  )
  // Audit the retention reconnects, the acknowledgement while the list is
  // parked, the staged second resync's reclaim pair, and the fresh mobile
  // stream.
  const streamCalls = reads.filter(({ path }) => path === '/api/v1/events/stream')
  check(
    streamCalls.length === 7 && snapshot.streams === 2,
    'Expected 7 stream calls with 2 live connections, got ' + streamCalls.length + ' and ' + snapshot.streams,
  )
  const resumes = streamCalls.map(({ lastEventId }) => lastEventId)
  check(
    JSON.stringify(resumes) ===
      JSON.stringify([
        null,
        f1.preCursor,
        f1.resyncCursor,
        f1.beforeCommitCursor,
        f1.failureCursor,
        f1.failureResyncCursor,
        null,
      ]),
    'Unexpected Last-Event-ID resume sequence: ' + JSON.stringify(resumes),
  )
  // Only the stream may carry a resume cursor; every other request must
  // never send Last-Event-ID.
  check(
    requests.filter(({ path }) => path !== '/api/v1/events/stream').every(({ lastEventId }) => lastEventId === null),
    'A non-stream request carried Last-Event-ID',
  )
}

async function run() {
  const desktop = await openConsole(1280)
  await verify('desktop initial', () => initial(desktop, 3, { noPrompts: true, minReconcile: 1 }))
  await verify('desktop live', () => live(desktop))
  await verify('desktop drain', () => drain(desktop, 3))
  await verify('cockpit', () => cockpit(desktop))
  await verify('repo filter', () => repoFilter(desktop))
  await verify('desktop repo', async () => {
    await desktop.navigate('/settings', 'settings-page')
    await saveRepo(desktop, 'desktop-edit')
  })
  await verify('capacity', async () => {
    check(
      desktop.text('backend-codex') === 'Available' && desktop.text('backend-claude') === 'Unavailable',
      'Backend availability did not render from the node snapshot',
    )
    check(desktop.q('node-capacity-input').value === '3', 'Initial capacity not shown')
    desktop.fill('node-capacity-input', '5')
    await desktop.click('node-capacity-save')
    await waitFor('configured capacity in toolbar', () => desktop.text('header-slots') === '1/5 slots')
    check((await state()).capacity === 5, 'Capacity PUT did not apply')
  })
  await verify('conflict', () => conflict(desktop))
  await verify('parked write', () => parkedWrite(desktop))
  await verify('write errors', () => errors(desktop))
  await verify('stream resync', () => streamResync(desktop))
  await verify('stream recovery', () => streamRecovery(desktop))
  await verify('stream resolution', () => streamResolution(desktop))
  await verify('stats', async () => {
    await desktop.navigate('/stats', 'stats-page')
    await waitFor('7-day tokens', () => desktop.text('stats-tokens-total') === '120')
    await desktop.click('stats-range-30d')
    await waitFor('30-day tokens', () => desktop.text('stats-tokens-total') === '240')
    await desktop.click('stats-range-7d')
    await waitFor('7-day tokens restored', () => desktop.text('stats-tokens-total') === '120')
    // Stage the failed-list scenario while the tasks query is inactive: the
    // armed transient failures only fire on the failure stage's remount.
    // The second retention resync invalidates the cached snapshot (stale on
    // remount) with no staleTime wall-clock wait; its reconnect must
    // consume the fixture's retention handoff here so the later mobile
    // document still connects with a fresh stream.
    await post('/qa/m2/tasks503', { count: 3 })
    const staged = await post('/qa/m2/resync')
    f1.failureCursor = staged.previousCursor
    f1.failureResyncCursor = staged.resyncCursor
    // The reclaim lands in two ledger entries: the backoff reconnect at the
    // staged previous cursor receives the resync frame and reconnects
    // immediately at the new cursor.
    await waitForState('desktop stream reclaimed after the staged resync', (snapshot) =>
      snapshot.streams === 1 &&
      snapshot.streamLastEventIds.at(-2) === f1.failureCursor &&
      snapshot.streamLastEventIds.at(-1) === f1.failureResyncCursor
        ? snapshot
        : null,
    )
  })
  await verify('repo filter failure', () => repoQueryFailure(desktop))

  // Close the staged second-resync attention so the mobile document's merge
  // detail read still proves the null verdict keeps its prompt closed.
  await post('/qa/m2/attention', { task: 'merge', status: 'resolved' })
  await post('/qa/m2/gate', { detail: true })
  const reserved = await post('/qa/m2/attention', {
    task: 'input',
    status: 'open',
    prompt: 'Reserved same-cursor question',
    emit: false,
  })
  f1.reservedFrame = reserved.frame
  f1.reservedAttentionId = reserved.attention.id
  f1.reservedPrompt = reserved.attention.prompt_text
  const mobile = await openConsole(390)
  await verify('mobile initial', () => initial(mobile, 5, { expectParked: true }))
  await verify('mobile same cursor', () => mobileSameCursor(mobile))
  await verify('mobile layout', () => mobileLayout(mobile))
  await verify('mobile controls', () => mobileControls(mobile))
  await verify('mobile repo filter', () => mobileRepoFilter(mobile))
  await verify('mobile live', () => live(mobile))
  await verify('mobile drain', () => drain(mobile, 5))
  await verify('mobile repo', async () => {
    await mobile.navigate('/settings', 'settings-page')
    await saveRepo(mobile, 'mobile-edit')
    noOverflow(mobile)
    touchControls(mobile, mobile.q('settings-page'))
  })
  await verify('hard stop', () => hardStop(mobile))
  await verify('requests', auditRequests)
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
