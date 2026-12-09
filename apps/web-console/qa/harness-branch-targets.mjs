import { FIXTURE_PASSWORD, FIXTURE_USERNAME, fillAuthInput } from './auth-helpers.mjs'
import { MERGE_TASK_ID, PROTECTED_TASK_ID } from './task-detail-fixture.mjs'

const frame = document.getElementById('console')
const query = (selector) => frame.contentDocument?.querySelector(selector)
const get = (id) => query(`[data-testid="${id}"]`)
const row = (id) => get(`task-item-${id}`)
const approve = () => get('action-approve_merge')
const repoPath = '/api/v1/repos/ai-daming/clickvibe/config'

function hasBadgeStyle(element) {
  if (!element) return false
  const style = frame.contentWindow.getComputedStyle(element)
  return (
    element.getClientRects().length > 0 &&
    style.visibility === 'visible' &&
    Number.parseFloat(style.borderTopWidth) > 0 &&
    style.backgroundColor !== 'rgba(0, 0, 0, 0)'
  )
}

function assert(condition, message) {
  if (!condition) throw new Error(message)
}

async function waitFor(predicate, message) {
  const deadline = performance.now() + 4500
  while (!predicate()) {
    assert(performance.now() < deadline, message)
    await new Promise((resolve) => setTimeout(resolve, 25))
  }
}

async function requests() {
  const response = await fetch('/qa/requests')
  assert(response.ok, 'Could not load fixture requests')
  return (await response.json()).requests
}

async function verify(id, action, success) {
  const output = document.getElementById(id)
  try {
    await action()
    output.textContent = success
  } catch (error) {
    output.textContent = `FAIL ${error.message}`
  }
}

frame.src = '/tasks'
document.getElementById('verify').addEventListener('click', async (event) => {
  event.currentTarget.disabled = true
  await verify(
    'cockpit',
    async () => {
      await waitFor(() => get('auth-password'), 'sign-in form missing')
      fillAuthInput(frame, 'auth-username', FIXTURE_USERNAME)
      fillAuthInput(frame, 'auth-password', FIXTURE_PASSWORD)
      get('sign-in').click()
      await waitFor(() => row(MERGE_TASK_ID) && row(PROTECTED_TASK_ID) && row('qa-build'), 'Cockpit tasks missing')
      const explicit = Array.from(row(MERGE_TASK_ID).querySelectorAll('span')).find(
        (element) => element.textContent === 'Explicit target release/v2',
      )
      assert(hasBadgeStyle(explicit), 'explicit target badge missing for repository default')
      for (const id of ['qa-build', PROTECTED_TASK_ID]) {
        const target = Array.from(row(id).querySelectorAll('span, p')).find(
          (element) => element.textContent === 'integration',
        )
        assert(target?.getClientRects().length > 0, `bound target missing for ${id}`)
        assert(!hasBadgeStyle(target), `bound target styled as a badge for ${id}`)
        assert(!/Explicit target/i.test(row(id).textContent), `false target badge for ${id}`)
      }
      // qa-build's bound target wins over its different projected default.
      assert(!row('qa-build').textContent.includes('release/v2'), 'projected default beat the bound target')
      // A queued task with only the projected default shows it as plain text.
      const projected = Array.from(row('qa-default').querySelectorAll('span, p')).find(
        (element) => element.textContent === 'release/v2',
      )
      assert(projected?.getClientRects().length > 0, 'projected default target missing for qa-default')
      assert(!hasBadgeStyle(projected), 'projected default styled as a badge for qa-default')
      assert(!/Explicit target/i.test(row('qa-default').textContent), 'false target badge for qa-default')
    },
    'PASS explicit default badge and plain ordinary, projected and malformed bound targets',
  )

  await verify(
    'approval',
    async () => {
      row(MERGE_TASK_ID)?.click()
      await waitFor(() => approve()?.disabled === false, 'fresh merge approval unavailable')
      const branches = query('[data-testid="task-issue-key"] + span')
      assert(branches?.textContent === 'clickvibe/issue-270 → release/v2', 'head and target out of order')
      assert(
        branches.lastElementChild?.textContent === 'release/v2' && hasBadgeStyle(branches.lastElementChild),
        'explicit header target has no visible badge style',
      )
      const card = get('attention-card').textContent
      assert(/protected branch/i.test(card) && /explicit target/i.test(card), 'branch warnings missing')
      assert(card.includes('Saved approval prompt for the release branch.'), 'saved prompt missing')
      assert(card.includes('infra/deploy.yml'), 'protected paths missing')
      assert(approve().textContent === 'Approve merge into release/v2', 'target-specific approval label missing')
    },
    'PASS styled explicit default in header, saved approval evidence and target-specific action',
  )

  await verify(
    'malformed',
    async () => {
      get('back-link')?.click()
      await waitFor(() => row(PROTECTED_TASK_ID), 'Cockpit did not reopen')
      row(PROTECTED_TASK_ID).click()
      await waitFor(() => approve()?.disabled === false, 'malformed approval unavailable')
      const branches = query('[data-testid="task-issue-key"] + span')
      assert(branches?.textContent === 'clickvibe/issue-270 → integration', 'valid bound target missing')
      assert(!hasBadgeStyle(branches.lastElementChild ?? branches), 'malformed header target styled as a badge')
      assert(!/protected branch|explicit target/i.test(get('attention-card').textContent), 'false warning')
      assert(approve().textContent === 'Approve merge into integration', 'reviewed approval label missing')
      const card = get('attention-card').textContent
      assert(!card.includes('release/*'), 'glob evidence leaked as a branch marker')
      assert(!(await requests()).some(({ path }) => path === repoPath), 'task views read repository configuration')
    },
    'PASS malformed metadata stays plain and preserves the reviewed approval without warnings',
  )

  await verify(
    'stream',
    async () => {
      // The malformed step left the detail page open; fold checks need the list.
      get('back-link')?.click()
      await waitFor(() => row('qa-default'), 'Cockpit did not reopen before the stream check')
      const emit = (params) =>
        fetch('/qa/emit?' + new URLSearchParams(params)).then((response) => {
          assert(response.ok, 'emit failed')
          return response.json()
        })
      // A live frame projects the current repo default onto the row.
      await emit({ kind: 'projection', task_id: 'qa-default', revision: '2', default: 'release/v9' })
      await waitFor(
        () => row('qa-default')?.textContent.includes('release/v9'),
        'SSE default projection missing for qa-default',
      )
      assert(!/Explicit target/i.test(row('qa-default').textContent), 'projected default styled as a badge')
      // The projection rides the revision guard: a same-revision replay with
      // a different default never regresses the folded row.
      await emit({ kind: 'projection', task_id: 'qa-default', revision: '1', default: 'release/v2' })
      await new Promise((resolve) => setTimeout(resolve, 150))
      assert(row('qa-default').textContent.includes('release/v9'), 'stale projection regressed the cache')
      // An authoritative empty projection clears the displayed default.
      await emit({ kind: 'projection', task_id: 'qa-default', revision: '3', default: '' })
      await waitFor(
        () => !/release\/v\d/.test(row('qa-default')?.textContent ?? 'pending'),
        'authoritative empty projection kept the stale default',
      )
      assert(!(await requests()).some(({ path }) => path === repoPath), 'the stream fold read repository configuration')
    },
    'PASS stream default projections with revision-bound cache behavior',
  )

  await verify(
    'settings',
    async () => {
      query('a[href="/settings"]')?.click()
      await waitFor(() => get('repo-config-editor'), 'repository editor missing')
      const settings = get('settings-page').textContent
      assert(/Default branch.*release\/v2/i.test(settings), 'repository default missing')
      assert(/Protected branch rules.*release\/\*\*.*main/i.test(settings), 'protected branch rules missing')
      const editor = get('repo-config-editor')
      editor.scrollIntoView({ block: 'center' })
      const hotOverrides = JSON.parse(editor.value)
      assert(
        !('base_branch' in hotOverrides) && !('protected_branches' in hotOverrides),
        'read-only fields are editable',
      )
      query('a[href="/tasks"]')?.click()
      await waitFor(() => row(MERGE_TASK_ID), 'Cockpit did not reopen from Settings')
      row(MERGE_TASK_ID).click()
      await waitFor(() => approve()?.disabled === false, 'explicit target detail did not reopen')
      const entries = await requests()
      assert(entries.filter(({ path }) => path === repoPath).length === 1, 'expected a single Settings config read')
      assert(
        entries.every(({ method, path }) => method === 'GET' && !path.includes('/approval-paths/')),
        'unexpected read or write',
      )
    },
    'PASS default and read-only rules with no extra reads or writes',
  )
})
