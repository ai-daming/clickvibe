import { FIXTURE_PASSWORD, FIXTURE_USERNAME, fillAuthInput, hasSession, REDACTION_PROBE } from './auth-helpers.mjs'
import {
  PROTECTED_FINAL_REVISION,
  PROTECTED_FIRST_REVISION,
  PROTECTED_FULL_PATHS,
  PROTECTED_LITERAL_PATH,
  PROTECTED_NEXT_REVISION,
  PROTECTED_REPLACEMENT_PATH,
  PROTECTED_TASK_ID,
} from './task-detail-fixture.mjs'

const frame = document.getElementById('console')
const taskPath = `/api/v1/tasks/${PROTECTED_TASK_ID}`
const evidencePath = (revision) => `${taskPath}/approval-paths/${revision}`
const query = (selector) => frame.contentDocument?.querySelector(selector)
const card = () => query('[data-testid="attention-card"]')
const section = () => card()?.querySelector('[data-testid="protected-paths"]')
const button = () => section()?.querySelector('button')
const paths = () => [...(section()?.querySelectorAll('li') ?? [])]
const approveEnabled = () => query('[data-testid="action-approve_merge"]')?.disabled === false
const assert = (condition, message) => {
  if (!condition) throw new Error(message)
}

async function waitFor(predicate, message) {
  const deadline = performance.now() + 6000
  while (!predicate()) {
    assert(performance.now() < deadline, message)
    await new Promise((resolve) => setTimeout(resolve, 25))
  }
}

async function readLog() {
  const response = await fetch('/qa/requests')
  return (await response.json()).requests.filter((request) => request.path.startsWith(`${taskPath}/approval-paths/`))
}

async function advance(revision) {
  const response = await fetch('/qa/protected-approval/advance', { method: 'POST' })
  assert(response.ok && (await response.json()).clients > 0, 'revision update had no SSE subscriber')
  await waitFor(
    () => card()?.textContent.includes(`rev ${revision}`) && approveEnabled(),
    `approval revision ${revision} did not refresh`,
  )
}

function flow(buttonId, resultId, action, passed) {
  const trigger = document.getElementById(buttonId)
  const result = document.getElementById(resultId)
  trigger.addEventListener('click', async () => {
    trigger.disabled = true
    try {
      await action()
      result.textContent = passed
    } catch (error) {
      result.textContent = `Failed: ${error.message}`
    }
  })
}

frame.src = `/tasks/${PROTECTED_TASK_ID}`

flow(
  'verify-overflow',
  'overflow-result',
  async () => {
    await waitFor(() => query('[data-testid="auth-password"]'), 'sign-in prompt did not render')
    assert(query('[data-testid="sign-in"]'), 'sign-in button missing')
    fillAuthInput(frame, 'auth-username', FIXTURE_USERNAME)
    fillAuthInput(frame, 'auth-password', FIXTURE_PASSWORD)
    query('[data-testid="sign-in"]').click()
    await waitFor(() => card(), 'cookie sign-in did not reach the approval card')
    await waitFor(() => button() && approveEnabled(), 'empty-preview approval and retrieval did not load')
    assert(card().textContent.includes(`rev ${PROTECTED_FIRST_REVISION}`), 'wrong first approval revision')
    assert(paths().length === 0 && section().textContent.includes('2'), 'missing empty preview or total')
    assert((await readLog()).length === 0, 'full evidence was fetched automatically')

    const browser = frame.contentWindow
    const fetchOriginal = browser.fetch.bind(browser)
    let failed = false
    browser.fetch = (input, init) => {
      if (String(input) === evidencePath(PROTECTED_FIRST_REVISION) && !failed) {
        failed = true
        return Promise.resolve(
          browser.Response.json(
            {
              error: {
                code: 'unavailable',
                message: `Saved evidence store unavailable with cookie=${REDACTION_PROBE}`,
              },
            },
            { status: 503 },
          ),
        )
      }
      return fetchOriginal(input, init)
    }
    button().click()
    await waitFor(
      () => section()?.textContent.includes('Saved evidence store unavailable'),
      'safe read failure did not render',
    )
    assert(
      section().textContent.includes('503') && !section().textContent.includes(REDACTION_PROBE),
      'unsafe read failure',
    )
    assert(approveEnabled(), 'optional read disabled merge approval')
    assert(button()?.textContent === 'Retry loading paths' && !button().disabled, 'valid read retry missing')
    assert((await readLog()).length === 0, 'failed evidence read retried automatically')
    button().click()
    await waitFor(() => paths().length === PROTECTED_FULL_PATHS.length, 'full saved paths did not render')

    assert(
      paths().every((item, i) => item.textContent === PROTECTED_FULL_PATHS[i]),
      'saved paths changed',
    )
    assert(paths()[0].innerText === PROTECTED_LITERAL_PATH, 'literal path spacing changed')
    assert(!paths()[0].querySelector('a, rules'), 'path was interpreted as markup')
    const longPath = paths()[1].querySelector('code') ?? paths()[1]
    const style = browser.getComputedStyle(longPath)
    assert(['break-spaces', 'pre-wrap'].includes(style.whiteSpace), 'consecutive spaces collapse')
    assert(style.overflowWrap === 'anywhere', 'long paths cannot wrap')
    assert(paths()[1].scrollWidth <= paths()[1].clientWidth + 1, 'long path overflows the mobile card')
    const reads = await readLog()
    assert(
      reads.length === 1 &&
        reads[0].method === 'GET' &&
        reads[0].path === evidencePath(PROTECTED_FIRST_REVISION) &&
        hasSession(reads[0]),
      'retry did not use the cookie-session, unpaged approval revision URL',
    )
    browser.fetch = fetchOriginal
    document.getElementById('verify-revision').disabled = false
  },
  'Cookie sign-in, safe failure, authenticated retry and literal wrapped paths passed',
)

flow(
  'verify-revision',
  'revision-result',
  async () => {
    await advance(PROTECTED_NEXT_REVISION)
    assert(
      paths().length === 1 && paths()[0].textContent === PROTECTED_REPLACEMENT_PATH,
      'next preview retained old paths',
    )
    const browser = frame.contentWindow
    const fetchOriginal = browser.fetch.bind(browser)
    let release
    let readSignal
    browser.fetch = async (input, init) => {
      if (String(input) !== evidencePath(PROTECTED_NEXT_REVISION)) return fetchOriginal(input, init)
      // Finish the real wire read, then emulate a transport that still
      // delivers its response after the app has cancelled the request.
      readSignal = init.signal
      const response = await fetchOriginal(input, { ...init, signal: undefined })
      const body = await response.text()
      await new Promise((resolve) => {
        release = resolve
      })
      return new browser.Response(body, { status: response.status, headers: response.headers })
    }
    assert(button() && !button().disabled, 'new overflow revision has no read control')
    button().click()
    await waitFor(() => release !== undefined, 'second revision did not request its full evidence')
    await advance(PROTECTED_FINAL_REVISION)
    await waitFor(() => readSignal?.aborted, 'old evidence request did not receive cancellation')
    release()
    browser.fetch = fetchOriginal
    // Give the released promise and any queued React updates time to settle.
    await new Promise((resolve) => setTimeout(resolve, 150))
    assert(
      paths().length === 1 && paths()[0].textContent === PROTECTED_REPLACEMENT_PATH,
      'late evidence replaced current paths',
    )
    assert(!button() && approveEnabled(), 'complete one-path preview has a read button or lost approval')
    const reads = await readLog()
    assert(
      reads.length === 2 &&
        reads[1].method === 'GET' &&
        reads[1].path === evidencePath(PROTECTED_NEXT_REVISION) &&
        hasSession(reads[1]),
      'new read used the wrong task, approval revision or cookie session',
    )
  },
  'Revision-scoped requests, stale evidence and complete single match passed',
)
