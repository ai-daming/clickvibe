import { FIXTURE_PASSWORD, FIXTURE_USERNAME } from './auth-helpers.mjs'
import { DRAFT, ISSUE_URL, PLAYBOOKS, REPO, SCAN_WARNING } from './maintenance-fixture.mjs'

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

  const previousDocument = doc()
  frame.contentWindow.location.reload()
  await waitFor(() => doc() && doc() !== previousDocument, 'a new document after reload')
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
}

document.querySelector('#run').addEventListener('click', (event) => {
  event.currentTarget.disabled = true
  result.textContent = ''
  run().catch((error) => {
    mark('failure-detail', error.message)
    console.error(error.message)
  })
})
