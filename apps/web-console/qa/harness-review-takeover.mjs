import { FIXTURE_PASSWORD, FIXTURE_USERNAME, fillAuthInput, hasSession } from './auth-helpers.mjs'
import { freeTextDescription, measuredCommand, measurementURL } from './review-takeover-fixture.mjs'

const freeText = new URLSearchParams(location.search).has('free-text')
const frame = document.querySelector('iframe')
const result = document.querySelector('#result')
const query = (selector) => frame.contentDocument.querySelector(selector)
const test = (id) => query(`[data-testid="${id}"]`)
const action = () => test('action-review_takeover')
const evidence = () => test('review-takeover-evidence')
const audit = () => test('human-review-evidence')

function assert(value, message) {
  if (!value) throw new Error(message)
}

async function waitFor(check, message) {
  const deadline = performance.now() + 3850
  while (performance.now() < deadline) {
    const value = check()
    if (value) return value
    await new Promise((resolve) => setTimeout(resolve, 30))
  }
  throw new Error(message)
}

function click(button) {
  button.scrollIntoView({ block: 'nearest' })
  button.click()
}

async function checkInitial() {
  await waitFor(evidence, 'Takeover heading missing')
  const panel = evidence()
  for (const value of [
    '独立审查中断，等待接手',
    'HEAD',
    'a'.repeat(40),
    'dev · ' + 'b'.repeat(40),
    'Reviewer process stopped',
    '已完成 · console-ci',
    '待完成 · Browser QA',
    'Missing manual evidence',
  ])
    assert(panel.textContent.includes(value), 'Missing evidence: ' + value)
  assert(panel.querySelector('a').href === 'https://github.com/ai-daming/clickvibe/pull/299', 'Unexpected PR link')
  assert(test('action-reply') && !test('action-approve_merge'), 'Wrong controls for takeover')
  if (freeText) {
    assert(panel.textContent.includes(freeTextDescription), 'Missing Verification prose')
    const editable = test('review-evidence-command-2')
    const declared = test('review-evidence-command-1')
    assert(editable && !editable.readOnly && editable.value === '', 'Actual command is not editable and empty')
    assert(declared?.readOnly && declared.value === 'pnpm test', 'Declared command is not read-only and exact')
  }
  click(panel.querySelector('button'))
  await waitFor(
    () => test('run-log-rows')?.textContent.includes('Reviewing the diff against the issue contract.'),
    'Review log missing',
  )
}

async function submit() {
  const button = await waitFor(() => action() && !action().disabled && action(), 'Takeover submit unavailable')
  click(button)
  click(button)
}

function selectVerdict(value) {
  const verdict = test('review-verdict')
  verdict.value = value
  verdict.dispatchEvent(new frame.contentWindow.Event('change', { bubbles: true }))
}

const flows = {
  open() {
    frame.src = '/tasks/qa-task-270'
  },
  async login() {
    await waitFor(() => test('auth-password'), 'Login gate missing')
    fillAuthInput(frame, 'auth-username', FIXTURE_USERNAME)
    fillAuthInput(frame, 'auth-password', FIXTURE_PASSWORD)
    click(test('sign-in'))
  },
  initial: checkInitial,
  async stale() {
    await submit()
    await waitFor(
      () => test('action-error-message')?.textContent.includes('409 review_stale'),
      'Stale rejection missing',
    )
    await waitFor(
      () => test('attention-card')?.textContent.includes('rev 12') && action() && !action().disabled,
      'Refreshed review binding missing',
    )
    assert(evidence()?.textContent.includes('Missing manual evidence'), 'Stale rejection lost evidence')
  },
  async forbidden() {
    await submit()
    await waitFor(
      () => test('action-error-message')?.textContent.includes('403 review_forbidden') && !action(),
      'Forbidden review control was not removed',
    )
    assert(
      evidence()?.textContent.includes('Missing manual evidence') && test('action-reply'),
      'Forbidden rejection lost evidence or Lead reply',
    )
  },
  async held() {
    selectVerdict('pass')
    if (freeText) {
      fillAuthInput(frame, 'review-evidence-url-1', 'https://example.com/browser-report')
      fillAuthInput(frame, 'review-evidence-command-2', measuredCommand)
      fillAuthInput(frame, 'review-evidence-url-2', 'http://example.com/invalid')
      await waitFor(() => action()?.disabled, 'Insecure artifact URL did not disable submission')
      fillAuthInput(frame, 'review-evidence-url-2', '')
    }
    await submit()
    await waitFor(() => test('attention-card')?.textContent.includes('rev 12') && audit(), 'New held attention missing')
    assert(
      audit().textContent.includes('证据不足') && audit().textContent.includes('提交结论 · pass') && action(),
      'Held verdict or controls missing',
    )
    if (freeText) {
      assert(evidence().textContent.includes(freeTextDescription), 'Fresh attention lost Verification prose')
      assert(test('review-evidence-command-2')?.value === measuredCommand, 'Fresh attention lost the entered command')
      assert(
        test('review-evidence-url-1')?.value === 'https://example.com/browser-report',
        'Fresh attention lost the declared proof URL',
      )
      assert(
        evidence().textContent.includes('已完成 · Browser QA'),
        'Fresh attention lost completed requirement status',
      )
      assert(test('action-reply') && !test('action-approve_merge'), 'Wrong controls for held pass')
    }
  },
  async pass() {
    selectVerdict('pass')
    if (freeText) fillAuthInput(frame, 'review-evidence-url-2', measurementURL)
    else fillAuthInput(frame, 'review-evidence-url-1', 'https://example.com/browser-report')
    await submit()
    await waitFor(
      () => audit()?.textContent.includes('已通过') && !action(),
      'Accepted review and retired controls missing',
    )
    assert(test('controls-state').textContent === 'Queued', 'Pass did not queue the task')
    assert(audit().querySelector('a[href="https://example.com/browser-report"]'), 'Missing manual evidence link')
    const { requests } = await fetch('/qa/requests').then((res) => res.json())
    const writes = requests.filter((req) => req.path.endsWith('/actions/review_takeover'))
    assert(writes.length === 2 && writes.every(hasSession), 'Expected two distinct cookie-authenticated writes')
    assert(new Set(writes.map((write) => write.idempotencyKey)).size === 2, 'Expected unique write keys')
    assert(writes.map(({ body }) => JSON.parse(body).revision).join() === '11,12', 'Wrong write revisions')
    if (freeText) {
      const [held, completed] = writes.map(({ body }) => JSON.parse(body))
      assert(
        held.manual_evidence.length === 1 && held.manual_evidence[0].name === 'Browser QA' && held.verdict === 'pass',
        'Held pass should submit only the complete declared proof',
      )
      assert(completed.manual_evidence.length === 2, 'Expected free-text and declared command evidence')
    }
  },
  async changes() {
    selectVerdict('changes_requested')
    await submit()
    await waitFor(
      () => audit()?.textContent.includes('要求修改') && !action(),
      'Changes request or retired controls missing',
    )
    assert(test('controls-state').textContent === 'Queued', 'Changes request did not queue the task')
  },
  async reload() {
    const loaded = new Promise((resolve) => frame.addEventListener('load', resolve, { once: true }))
    frame.contentWindow.location.reload()
    await loaded
    await waitFor(() => audit()?.textContent.includes('已通过') && !action(), 'Accepted review missing after reload')
    assert(
      audit().textContent.includes('审查人 #1') && audit().textContent.includes('已完成 · Browser QA'),
      'Audit provenance or requirement missing',
    )
    if (freeText) {
      assert(audit().textContent.includes(freeTextDescription), 'Audit lost Verification prose')
      assert(audit().textContent.includes(measuredCommand), 'Audit lost the actual command')
      assert(audit().querySelector(`a[href="${measurementURL}"]`), 'Audit lost the measurement artifact')
    }
  },
}

export async function run(name) {
  try {
    await flows[name]()
    result.textContent = name + ' passed'
  } catch (error) {
    result.textContent = error.message
    console.error(error)
  }
}
