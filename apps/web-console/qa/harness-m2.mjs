const token = 'fixture-valid-token'
const repo = 'ai-daming/clickvibe'
const repoPath = '/api/v1/repos/' + repo + '/config'
const testId = (id) => `[data-testid="${id}"]`
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
const state = () => fetch('/qa/m2/state').then((response) => response.json())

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

  // Only the designated repo errors are modeled as synthetic HTTP failures.
  // The fixture still sees every original request and verifies its headers.
  const fetchFromFrame = win.fetch.bind(win)
  win.fetch = async (input, init) => {
    const response = await fetchFromFrame(input, init)
    const url = new URL(String(input), win.location.origin)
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
  await waitFor('login form or signed-in console', () => visible(q('token-input')) || visible(q('tasks-page')))
  if (q('token-input')) {
    fill('token-input', token)
    await click('sign-in')
  }
  return { frame, doc, win, q, text, visible, click, fill, navigate }
}

async function initial(ui, capacity) {
  const { q, text, visible } = ui
  await waitFor(
    'initial task board and live status',
    () => visible(q('tasks-board')) && q('stream-status')?.dataset.state === 'live',
  )
  const queue = q('attention-queue')
  const badges = [...queue.querySelectorAll(testId('task-state-badge'))].map((el) => el.dataset.state).sort()
  check(badges.join(',') === 'needs_input,ready_to_merge,reconcile', 'Initial attention states: ' + badges)
  check(text('task-item-build', q('tasks-board')).includes('Compile console'), 'Initial task title missing')
  check(text('header-slots') === `1/${capacity} slots`, 'Initial slots: ' + text('header-slots'))
  check(text('header-active-runners') === '1 active runners', 'Initial runner count')
  check(text('node-unattached-alert') === '2 unattached runners', 'Initial unattached runner warning')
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
  await click('task-item-input')
  await waitFor(
    'task link opened the detail route',
    () => win.location.pathname === '/tasks/input' && ui.text('task-detail-title') === 'Review build options',
  )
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
      result.includes(String(status)) && result.includes('***') && !result.includes(token),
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
    configWrite('bad-draft', 4),
    configWrite('uncertain-draft', 4),
    ...drainWrites,
    configWrite('mobile-edit', 4),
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
  check(
    requests.every(({ authorization }) => authorization === 'Bearer ' + token),
    'Non-exact Bearer header',
  )
  const reads = requests.filter(({ method }) => method === 'GET')
  const readPaths = [
    '/api/v1/node/info',
    '/api/v1/events/stream',
    '/api/v1/tasks',
    repoPath,
    '/api/v1/stats?range=7d',
    '/api/v1/stats?range=30d',
  ]
  check(
    reads.every(
      ({ path, idempotencyKey, ifMatch }) => readPaths.includes(path) && idempotencyKey === null && ifMatch === null,
    ) && readPaths.every((path) => reads.some((request) => request.path === path)),
    'Unexpected daemon read paths or headers',
  )
  check(
    reads.filter(({ path }) => path === '/api/v1/events/stream').length === 2 && snapshot.streams === 2,
    'Expected exactly one live stream per document',
  )
}

async function run() {
  const desktop = await openConsole(1280)
  await verify('desktop initial', () => initial(desktop, 3))
  await verify('desktop live', () => live(desktop))
  await verify('desktop drain', () => drain(desktop, 3))
  await verify('cockpit', () => cockpit(desktop))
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
  await verify('write errors', () => errors(desktop))
  await verify('stats', async () => {
    await desktop.navigate('/stats', 'stats-page')
    await waitFor('7-day tokens', () => desktop.text('stats-tokens-total') === '120')
    await desktop.click('stats-range-30d')
    await waitFor('30-day tokens', () => desktop.text('stats-tokens-total') === '240')
    await desktop.click('stats-range-7d')
    await waitFor('7-day tokens restored', () => desktop.text('stats-tokens-total') === '120')
  })

  const mobile = await openConsole(390)
  await verify('mobile initial', () => initial(mobile, 5))
  await verify('mobile layout', () => mobileLayout(mobile))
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
