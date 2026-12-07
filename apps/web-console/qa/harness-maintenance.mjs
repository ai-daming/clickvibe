import { FIXTURE_PASSWORD, FIXTURE_USERNAME } from './auth-helpers.mjs'
import { DRAFT, ISSUE_URL, PENDING_SCOPE, PLAYBOOKS, REPO, SCAN_WARNING } from './maintenance-fixture.mjs'

const frame = document.querySelector('#console')
const result = document.querySelector('#result')
const doc = () => frame.contentDocument
const main = () => doc()?.querySelector('main')
const button = (label) => [...(main()?.querySelectorAll('button') ?? [])].find((el) => el.textContent.trim() === label)
const ledger = () => fetch('/qa/maintenance-requests').then((response) => response.json())

function assert(condition, message) {
  if (!condition) throw new Error(message)
}

async function waitFor(predicate, description) {
  const deadline = performance.now() + 5000
  while (performance.now() < deadline) {
    const value = predicate()
    if (value) return value
    await new Promise((resolve) => setTimeout(resolve, 30))
  }
  throw new Error(`Timed out waiting for ${description}`)
}

function mark(id, text) {
  const line = document.createElement('span')
  line.id = id
  line.textContent = text
  result.append(line, '\n')
}

function fill(element, value) {
  const setter = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(element), 'value').set
  setter.call(element, value)
  element.dispatchEvent(
    new frame.contentWindow.Event(element.tagName === 'SELECT' ? 'change' : 'input', { bubbles: true }),
  )
}

function assertFits() {
  const root = doc().documentElement
  assert(
    root.scrollWidth === root.clientWidth && main().scrollWidth === main().clientWidth,
    'Console overflows viewport',
  )
}

async function navigate() {
  const link = await waitFor(
    () => [...doc().querySelectorAll('a[href="/maintenance"]')].find((el) => el.getBoundingClientRect().width > 0),
    'visible Maintenance navigation',
  )
  link.focus()
  assert(doc().activeElement === link, 'Maintenance navigation is keyboard focusable')
  assert(link.getBoundingClientRect().height >= 40, 'Maintenance navigation target is at least 40px')
  link.click()
  await waitFor(() => main()?.querySelector('h1')?.textContent === 'Maintenance Playbooks', 'maintenance heading')
  assert(link.getAttribute('aria-current') === 'page', 'Maintenance navigation marks current page')
}

async function reloadConsole() {
  const previousDocument = doc()
  frame.contentWindow.location.reload()
  await waitFor(() => doc() && doc() !== previousDocument, 'a new document after reload')
}

function assertPendingView() {
  const diagnostic = main().querySelector('[role="alert"]').textContent
  const confirmation = main().querySelector('input[type="checkbox"]')
  const exit = button('Start a new preview')
  assert(
    diagnostic.startsWith('Create Maintenance Issue failed (HTTP 409). GitHub issue creation is in progress') &&
      diagnostic.length <= 280 &&
      !/[\r\n]|fixture-secret/.test(diagnostic),
    'Pending diagnostic names the phase and includes a bounded, redacted, single-line cause',
  )
  assert(
    main().textContent.includes('may still be running') &&
      main().querySelector(`a[href="https://github.com/${REPO}/issues"]`)?.textContent.includes('Check GitHub') &&
      confirmation?.labels[0]?.textContent.includes('confirmed the previous attempt stopped and checked its outcome') &&
      doc()
        .getElementById(confirmation.getAttribute('aria-describedby'))
        ?.textContent.includes('An absent issue does not'),
    'Pending exit explains that the attempt may still run and requires confirming it stopped and checking GitHub',
  )
  assert(
    !confirmation.checked && exit.disabled && exit.getBoundingClientRect().height >= 40,
    'Local exit is visible but disabled until confirmed',
  )
  assert(
    !button('Preview Contract') && !button('Create Maintenance Issue'),
    'Pending lock hides new preview and create',
  )
  assertFits()
  return { confirmation, exit }
}

async function runPendingRecovery(priorPosts) {
  frame.width = '1280'
  await waitFor(() => frame.contentWindow.innerWidth === 1280, '1280px viewport')
  button('Start a new preview').click()
  const pendingScope = await waitFor(() => main()?.querySelector('input[required]'), 'fresh creation form')
  const [repo, preset] = main().querySelectorAll('select')
  fill(repo, REPO)
  fill(preset, 'prune-code')
  fill(pendingScope, PENDING_SCOPE)
  button('Preview Contract').click()
  const create = await waitFor(() => button('Create Maintenance Issue'), 'creation after fresh preview')
  create.click()
  const retry = await waitFor(() => button('Retry same creation'), 'first pending response')
  assertPendingView()
  mark('pending-desktop', 'Persistent pending offers guarded recovery at 1280px')

  retry.click()
  await waitFor(() => button('Retry same creation') && button('Retry same creation') !== retry, 'repeated pending')
  frame.width = '390'
  await waitFor(() => frame.contentWindow.innerWidth === 390, '390px viewport')
  await reloadConsole()
  const reopenedRetry = await waitFor(() => button('Retry same creation'), 'persisted pending after reload')
  assertPendingView()
  const maintenancePosts = async () => (await ledger()).requests.filter(({ method }) => method === 'POST')
  assert((await maintenancePosts()).length === priorPosts + 3, 'Pending and reload sent only manual POSTs')
  mark('pending-mobile', 'Pending survives reload and offers guarded recovery at 390px')

  reopenedRetry.click()
  await waitFor(
    () => button('Retry same creation') && button('Retry same creation') !== reopenedRetry,
    'pending after explicit mobile retry',
  )
  const { confirmation, exit } = assertPendingView()
  const beforeExit = await maintenancePosts()
  const [preview, first, replay, reopenedReplay] = beforeExit.slice(priorPosts)
  assert(
    beforeExit.length === priorPosts + 4 &&
      preview.path === '/api/v1/maintenance/playbooks/preview' &&
      first.path === '/api/v1/maintenance/issues' &&
      first.body === preview.body &&
      JSON.parse(first.body).target_scope === PENDING_SCOPE &&
      first.key &&
      [replay, reopenedReplay].every(
        ({ path, body, key }) => path === first.path && body === first.body && key === first.key,
      ) &&
      [preview, first, replay, reopenedReplay].every(
        ({ sessionValid, authorizationPresent }) => sessionValid && !authorizationPresent,
      ),
    'Pending creation and both manual retries used the exact original authenticated request',
  )
  mark('pending-wire', 'Two manual pending retries used the exact original body and key')

  exit.click()
  assert(button('Retry same creation'), 'Unconfirmed exit keeps the pending lock')
  confirmation.click()
  await waitFor(() => !exit.disabled, 'confirmed local exit')
  exit.click()
  await waitFor(() => button('Preview Contract'), 'preview form after confirmed local exit')
  assert(!button('Create Maintenance Issue') && !main().querySelector('pre'), 'Local exit requires a fresh preview')
  await reloadConsole()
  await waitFor(() => button('Preview Contract'), 'preview form remains unlocked after reload')
  assert(
    !button('Retry same creation') && !button('Create Maintenance Issue'),
    'Cleared lock stays cleared after reload',
  )
  assertFits()
  assert(
    (await maintenancePosts()).length === beforeExit.length && (await ledger()).publications === 1,
    'Local exit and reload sent zero maintenance POSTs and made no additional synthetic publication',
  )
  mark('pending-exit', 'Confirmed local exit sent zero maintenance POSTs and requires a fresh preview')
}

async function run() {
  const login = await fetch('/api/v1/auth/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username: FIXTURE_USERNAME, password: FIXTURE_PASSWORD }),
  })
  assert(login.ok, 'Fixture authentication failed')
  frame.src = '/tasks'
  await navigate()
  await waitFor(
    () => PLAYBOOKS.every(({ description }) => main().textContent.includes(description)),
    'catalog descriptions',
  )
  const [repo, preset] = main().querySelectorAll('select')
  const scope = main().querySelector('input[required]')
  assert(repo.required && preset.required && scope, 'Form requires repo, playbook and target scope')
  assert(repo.labels.length && preset.labels.length && scope.labels.length, 'Required controls have associated labels')
  assert(
    [...preset.options]
      .filter(({ value }) => value)
      .map(({ value }) => value)
      .join() === PLAYBOOKS.map(({ id }) => id).join(),
    'Preset options match the daemon catalog in order',
  )
  assert(!repo.validity.valid, 'Empty repo is invalid')
  fill(repo, REPO)
  fill(preset, 'prune-code')
  assert(!scope.validity.valid, 'Empty scope is invalid')
  button('Preview Contract').click()
  assert(
    (await ledger()).requests.every(({ method }) => method === 'GET'),
    'Invalid form issued a POST',
  )
  assertFits()
  mark('desktop', 'Desktop navigation, catalog and required inputs verified')

  fill(scope, 'src/fixture')
  const [nonGoals, constraints] = main().querySelectorAll('textarea')
  fill(nonGoals, 'Keep API\nKeep tests')
  fill(constraints, 'Use existing helpers')
  button('Preview Contract').click()
  await waitFor(
    () => main()?.querySelector('pre')?.textContent === DRAFT.body,
    'entire Markdown including final section',
  )
  assert(main().textContent.includes(DRAFT.title), 'Full title shown before creation')
  assertFits()
  frame.width = '390'
  await waitFor(() => frame.contentWindow.innerWidth === 390, '390px viewport')
  assertFits()
  for (const control of [repo, preset, scope, button('Preview Contract')]) {
    assert(control.getBoundingClientRect().height >= 40, 'Required mobile controls are at least 40px high')
  }
  fill(scope, 'src/edited')
  await waitFor(
    () => !main()?.querySelector('pre') && !button('Create Maintenance Issue'),
    'cleared preview after edit',
  )
  fill(scope, 'src/fixture')
  assert(!button('Create Maintenance Issue'), 'Restoring input does not restore an invalidated preview')
  button('Preview Contract').click()
  await waitFor(() => main()?.querySelector('pre')?.textContent === DRAFT.body, 'retrieved replacement preview')
  button('Create Maintenance Issue').click()
  const failure = await waitFor(
    () =>
      [...main().querySelectorAll('[role="alert"]')].find((el) => el.textContent.includes('Upstream response lost')),
    'ambiguous create failure',
  )
  assert(
    /Create Maintenance Issue failed \(HTTP 502\)/.test(failure.textContent) &&
      !/[\r\n]|fixture-secret/.test(failure.textContent),
    'Failure names create phase and masks secret on one line',
  )
  await new Promise((resolve) => setTimeout(resolve, 250))
  assert(
    (await ledger()).requests.filter(({ path }) => path.endsWith('/issues')).length === 1,
    'Creation POST was not retried automatically',
  )

  await reloadConsole()
  const retry = await waitFor(() => button('Retry same creation'), 'recovery after reload')
  assert(
    !button('Create Maintenance Issue') || button('Create Maintenance Issue').disabled,
    'Recovery blocks a fresh create after reload',
  )
  mark('failure', 'Full preview, redacted failure and reload recovery verified')
  retry.click()
  const issue = await waitFor(() => main()?.querySelector(`a[href="${ISSUE_URL}"]`), 'confirmed receipt')
  assert(issue.textContent.includes('3170'), 'Receipt shows issue number and exact GitHub URL')
  assert(main().textContent.includes(SCAN_WARNING), 'Receipt shows scan warning')
  const tasks = main().querySelector('a[href="/tasks"]')
  assert(tasks?.textContent.includes('Tasks'), 'Receipt links to Tasks')
  assertFits()

  const { requests, publications } = await ledger()
  const writes = requests.filter(({ method }) => method === 'POST')
  const [discardedPreview, preview, first, replay] = writes
  assert(
    writes.length === 4 && publications === 1,
    'Expected two previews and two create POSTs for one fixture publication',
  )
  assert(
    discardedPreview.path === preview.path &&
      preview.path.endsWith('/playbooks/preview') &&
      first.path.endsWith('/issues') &&
      replay.path === first.path,
    'Expected preview and create endpoints',
  )
  assert(
    requests.every(({ sessionValid, authorizationPresent }) => sessionValid && !authorizationPresent),
    'Uses valid cookie with no Authorization header',
  )
  assert(
    writes.every(({ contentType }) => contentType === 'application/json'),
    'Uses JSON writes',
  )
  assert(first.key && first.key === replay.key && preview.key !== first.key, 'Reuses creation key only for exact retry')
  assert(
    preview.body === first.body && first.body === replay.body,
    'Preview, create and replay bodies match byte for byte',
  )
  assert(
    JSON.stringify(JSON.parse(first.body)) ===
      JSON.stringify({
        repo: REPO,
        playbook_id: 'prune-code',
        target_scope: 'src/fixture',
        non_goals: ['Keep API', 'Keep tests'],
        extra_constraints: ['Use existing helpers'],
      }),
    'Exact expected payload fields and arrays',
  )
  mark('wire', 'Exact authenticated replay verified: 2 preview POSTs, 2 create POSTs, 1 synthetic publication')

  tasks.click()
  await waitFor(() => frame.contentWindow.location.pathname === '/tasks', 'Tasks navigation')
  await navigate()
  assertFits()
  mark('mobile', 'Mobile navigation, layout, receipt, warning and Tasks link verified')
  await runPendingRecovery(writes.length)
}

document.querySelector('#run').addEventListener('click', (event) => {
  event.currentTarget.disabled = true
  result.textContent = ''
  run().catch((error) => {
    mark('failure-detail', error.message)
    console.error(error.message)
  })
})
