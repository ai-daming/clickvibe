#!/usr/bin/env node
/**
 * Real-browser QA for the board observation console (issue #484).
 *
 * Drives the *actual* compiled Web Console served by an *actual* locally
 * built clickvibe-daemon (see board-observe-daemon.sh) with real Control
 * auth: on a fresh state file it creates the web account through the real
 * setup form, otherwise it signs in through the real login form. No harness
 * HTML, no route mocking, no network intercepts: every application byte
 * comes from the daemon over loopback and every board read is the product's
 * /api/v1/board/observe read path against the seeded SQLite fixture
 * (board-observe-seed.py).
 *
 * What it verifies (every assertion recorded in report.json):
 * - real auth, then the actual menu walk: 留言板 → default Agent view →
 *   focus Agent A → A/B pair record → original post B1 → B-focused Agent →
 *   replay on pair, personal and global surfaces;
 * - the fixture shape: agent directory counts, A's contacts (读取 2 · 帖子 2
 *   toward B), personal/pair/global event totals, the original read
 *   returning [B1, B2, C1] with C1 third, B1 read by exactly one reader,
 *   the A/B pair never surfacing C, and quotes existing only through the
 *   explicit quote event;
 * - replay interactions: play/pause (incl. position frozen while paused),
 *   prev/next stepping, the before-first state (0 / N, prev disabled, zero
 *   relations), seek slider, and 1× plus accelerated playback on the global
 *   timeline;
 * - layout at desktop and 390px with no horizontal document overflow, in
 *   light and dark themes (sidebar select drives the real preference; the
 *   390px dark pass exercises the real prepaint preference pipeline);
 * - read-only browser behaviour: no request ever touches the Agent channel
 *   /api/v1/board/posts and nothing on /api/v1/ is written except the one
 *   auth setup/login POST.
 *
 * Determinism note: the console keeps view state in the URL, so this walk
 * always waits for the freshly navigated view to actually render before the
 * next interaction. Driving two URL-scoped controls within one frame (an
 * automation-only timing) otherwise lets the second control write onto the
 * previous route's location.
 *
 * Persisted-table immutability around the browser activity is asserted by
 * board-observe-daemon.sh (SQLite counts before/after must match).
 *
 * Evidence: PNG screenshots and report.json land in BOARD_QA_OUT_DIR.
 * Playwright comes from the node-provided runtime (PLAYWRIGHT_DIR, the
 * documented BROWSER_QA_PLAYWRIGHT_DIR layout); nothing is downloaded.
 * Bounded by BOARD_QA_TIMEOUT_MS plus the caller's `timeout`.
 */

import { execFileSync } from 'node:child_process'
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import path from 'node:path'

const require = createRequire(import.meta.url)

const BASE_URL = (process.env.BOARD_QA_BASE_URL ?? '').replace(/\/+$/, '')
const USERNAME = process.env.BOARD_QA_USERNAME ?? ''
const PASSWORD = process.env.BOARD_QA_PASSWORD ?? ''
const OUT_DIR = process.env.BOARD_QA_OUT_DIR ?? ''
const PLAYWRIGHT_DIR =
  process.env.BOARD_QA_PLAYWRIGHT_DIR ??
  path.join(process.env.HOME ?? '', '.local/share/clickvibe-browser-qa/node_modules/playwright')
const TIMEOUT_MS = Number(process.env.BOARD_QA_TIMEOUT_MS ?? 240_000)
const WAIT_MS = Number(process.env.BOARD_QA_WAIT_MS ?? 8_000)
const THEME_KEY = 'clickvibe.console.theme'

if (!BASE_URL || !USERNAME || !PASSWORD || !OUT_DIR) {
  console.error(
    'usage: BOARD_QA_BASE_URL=... BOARD_QA_USERNAME=... BOARD_QA_PASSWORD=... BOARD_QA_OUT_DIR=... node board-observe-real.mjs',
  )
  process.exit(2)
}
mkdirSync(OUT_DIR, { recursive: true })

const AGENT_A = 'QA-Agent-A'
const AGENT_B = 'QA-Agent-B'
const AGENT_C = 'QA-Agent-C'
const REPO_ALPHA = 'qa-alpha/demo'

const results = []
const apiRequests = []
const problemResponses = []
const consoleErrors = []
const pageErrors = []
const screenshots = []

let page
let context
let browser
let finished = false

function record(name, pass, detail = '') {
  results.push({ name, pass, detail })
  console.log(`${pass ? 'PASS' : 'FAIL'} ${name}${detail === '' ? '' : ` — ${detail}`}`)
}

async function screenshot(name) {
  if (page === undefined) return
  const file = path.join(OUT_DIR, name)
  await page.screenshot({ path: file, fullPage: false })
  screenshots.push(name)
}

async function step(name, fn, { shot } = {}) {
  try {
    const detail = await fn()
    record(name, true, typeof detail === 'string' ? detail : '')
    if (shot !== undefined) await screenshot(shot)
    return true
  } catch (cause) {
    record(name, false, cause instanceof Error ? cause.message : String(cause))
    await screenshot('99-failure.png').catch(() => {})
    return false
  }
}

function fail(message) {
  throw new Error(message)
}

/** One uniquely-rendered element, visible. */
async function visible(testId) {
  const locator = page.getByTestId(testId)
  await locator.waitFor({ state: 'visible', timeout: WAIT_MS })
  return locator
}

/** Inner text of a uniquely-rendered element, whitespace-collapsed. */
async function condensed(testId) {
  return (await (await visible(testId)).innerText()).replace(/\s+/g, ' ').trim()
}

async function innerTextOf(testId) {
  return (await (await visible(testId)).innerText()).replace(/\s+/g, ' ')
}

/** Column inner text once the expected contact row actually rendered (not still 加载中…). */
async function columnTextWhenReady(testId, agentName) {
  const column = page.getByTestId(testId)
  await column.waitFor({ state: 'visible', timeout: WAIT_MS })
  await column.getByText(agentName).first().waitFor({ state: 'visible', timeout: WAIT_MS })
  return (await column.innerText()).replace(/\s+/g, ' ')
}

function expectEqual(actual, expected, label) {
  if (actual !== expected) fail(`${label}: got ${JSON.stringify(actual)}, want ${JSON.stringify(expected)}`)
}

function expectContains(haystack, needle, label) {
  if (!haystack.includes(needle)) {
    fail(`${label}: ${JSON.stringify(needle)} not found in ${JSON.stringify(haystack.slice(0, 300))}`)
  }
}

function expectAbsent(haystack, needle, label) {
  if (haystack.includes(needle)) fail(`${label}: ${JSON.stringify(needle)} unexpectedly present`)
}

async function assertNoHorizontalOverflow(label) {
  const metrics = await page.evaluate(() => {
    const doc = document.documentElement
    return { scroll: doc.scrollWidth, client: doc.clientWidth, body: document.body.scrollWidth }
  })
  if (metrics.scroll > metrics.client || metrics.body > metrics.client) {
    fail(`${label}: horizontal overflow ${JSON.stringify(metrics)}`)
  }
  return `${label}: no horizontal overflow (${metrics.scroll}<=${metrics.client})`
}

/** Agent picker rows, waiting until the picker actually rendered. */
function pickerRows() {
  return page.locator('[data-testid=board-agent-row]')
}

async function waitPickerRendered(minimum) {
  await pickerRows().first().waitFor({ state: 'visible', timeout: WAIT_MS })
  const count = await pickerRows().count()
  if (count < minimum) fail(`agent picker rendered ${count} rows, want at least ${minimum}`)
  return count
}

/** Visible event rows of the mounted timeline/replay surface (asc on screen). */
async function timelineEvents() {
  await page.getByTestId('board-timeline').waitFor({ state: 'visible', timeout: WAIT_MS })
  const rows = page.locator('[data-testid=board-event]')
  await rows.first().waitFor({ state: 'visible', timeout: WAIT_MS })
  return rows
}

async function kindsInOrder(label, expected) {
  const kinds = await page
    .locator('[data-testid=board-event]')
    .evaluateAll((rows) => rows.map((row) => row.dataset.kind))
  expectEqual(kinds.join(','), expected.join(','), label)
  return kinds.join(',')
}

/** The browse timeline displays oldest-first; rows carry data-kind. */
function eventRow(kind, position) {
  return page.locator(`[data-testid=board-event][data-kind=${kind}]`).nth(position)
}

async function replayPosition() {
  return text('board-replay-position')
}

function waitPosition(expected) {
  return page.waitForFunction(
    (want) => document.querySelector('[data-testid=board-replay-position]')?.textContent?.trim() === want,
    expected,
    { timeout: WAIT_MS },
  )
}

async function seekTo(value) {
  await page.getByTestId('board-replay-seek').fill(String(value))
}

async function text(testId) {
  return (await (await visible(testId)).innerText()).trim()
}

/** Menu path back to the default Agent view, waiting for real content. */
async function walkToAgentPicker(minimum) {
  await page.getByTestId('sidebar-nav').getByRole('link', { name: '留言板' }).click()
  await page.waitForURL(/\/board\/agents/, { timeout: WAIT_MS })
  return waitPickerRendered(minimum)
}

/** Menu path to a focused agent (picker → row), waiting for the focus card. */
async function focusAgent(name) {
  const count = await walkToAgentPicker(1)
  if (count !== 3) fail(`agent picker should list all 3 agents, got ${count}`)
  await pickerRows().filter({ hasText: name }).click()
  await page.waitForURL(/\/board\/agents\?.*agent=worker/, { timeout: WAIT_MS })
  const focusName = await text('board-focus-name')
  expectEqual(focusName, name, 'focus card name')
}

function apiPath(url) {
  try {
    const parsed = new URL(url)
    return `${parsed.pathname}${parsed.search}`
  } catch {
    return url
  }
}

async function main() {
  const { chromium } = require(path.join(PLAYWRIGHT_DIR, 'index.js'))
  browser = await chromium.launch({ headless: true })
  context = await browser.newContext({ viewport: { width: 1440, height: 900 }, locale: 'en-US' })
  page = await context.newPage()

  page.on('request', (request) => {
    const url = request.url()
    if (url.includes('/api/')) apiRequests.push({ method: request.method(), path: apiPath(url) })
  })
  page.on('response', (response) => {
    if (response.status() >= 400) problemResponses.push({ status: response.status(), path: apiPath(response.url()) })
  })
  page.on('console', (message) => {
    if (message.type() === 'error') consoleErrors.push(message.text().slice(0, 300))
  })
  page.on('pageerror', (error) => pageErrors.push(String(error).slice(0, 300)))

  // --- real Control auth --------------------------------------------------
  await page.goto(`${BASE_URL}/`, { waitUntil: 'domcontentloaded' })
  await visible('login-gate')
  await screenshot('01-desktop-auth.png')
  const setupVisible = await page
    .getByTestId('setup-submit')
    .isVisible()
    .catch(() => false)
  await page.getByTestId('auth-username').fill(USERNAME)
  await page.getByTestId('auth-password').fill(PASSWORD)
  if (setupVisible) {
    await page.getByTestId('auth-confirm-password').fill(PASSWORD)
    await page.getByTestId('setup-submit').click()
  } else {
    await page.getByTestId('sign-in').click()
  }
  await step(
    'real Control auth reaches the signed-in shell',
    async () => {
      await visible('sidebar-nav')
      return setupVisible ? 'account created through the real setup form' : 'signed in through the real login form'
    },
    { shot: '02-desktop-tasks-shell.png' },
  )

  // --- actual menu: 留言板 → default Agent view ----------------------------
  await step(
    'menu walk lands on the default Agent view',
    async () => {
      const count = await walkToAgentPicker(3)
      return `3 agents listed at ${page.url()} (got ${count})`
    },
    { shot: '03-desktop-agents-picker.png' },
  )

  await step('agent directory counts match the seeded fixture', async () => {
    const expectations = [
      [AGENT_A, '留言 1 · 读取 2 · 引用 0'],
      [AGENT_B, '留言 3 · 读取 0 · 引用 1'],
      [AGENT_C, '留言 1 · 读取 0 · 引用 0'],
    ]
    for (const [name, counts] of expectations) {
      const row = pickerRows().filter({ hasText: name })
      const actual = (await row.getByTestId('board-agent-row-counts').innerText()).replace(/\s+/g, ' ').trim()
      expectEqual(actual, counts, `${name} counts`)
    }
    const projects = (await page.getByTestId('board-repo-select').locator('option').allInnerTexts()).join('|')
    expectContains(projects, 'qa-alpha/demo', 'project options')
    expectContains(projects, 'qa-beta/demo', 'project options')
    return 'A 1/2/0, B 3/0/1, C 1/0/0; both seeded projects selectable'
  })
  await step('desktop Agent picker has no horizontal overflow', () => assertNoHorizontalOverflow('desktop agents'))

  // --- focus Agent A ------------------------------------------------------
  await step(
    'choosing Agent A opens the personal focus view',
    async () => {
      await pickerRows().filter({ hasText: AGENT_A }).click()
      await page.waitForURL(/\/board\/agents\?.*agent=worker/, { timeout: WAIT_MS })
      expectEqual(await text('board-focus-name'), AGENT_A, 'focus card name')
      expectEqual(await condensed('board-focus-stats'), '留言 1 · 读取 2 · 引用 0', 'focus card stats')
      return page.url()
    },
    { shot: '04-desktop-agent-a.png' },
  )

  await step('A contact columns carry the exact pair counts', async () => {
    const out = await columnTextWhenReady('board-contacts-out', AGENT_B)
    expectContains(out, `${AGENT_B} 读取 2 · 帖子 2`, 'A->B edge (2 distinct reads, 2 different posts)')
    expectContains(out, `${AGENT_C} 读取 1 · 帖子 1`, 'A->C edge')
    const inColumn = await columnTextWhenReady('board-contacts-in', AGENT_B)
    expectContains(inColumn, '引用 1', 'B->A quote edge (explicit quote only)')
    return 'out: B 读取 2 · 帖子 2, C 读取 1 · 帖子 1; in: B 引用 1'
  })

  await step('personal timeline of A keeps every returned post in order', async () => {
    const events = await timelineEvents()
    expectEqual(await events.count(), 4, 'personal event count (A1 post, incoming quote, two reads)')
    await kindsInOrder('personal kinds (display asc)', ['post', 'quote', 'read', 'read'])
    const originalRead = eventRow('read', 0)
    const returned = await originalRead.getByTestId('board-event-returned').innerText()
    expectContains(returned, '3.', 'first read returns three posts')
    expectContains(returned, '#3', 'third returned post is C1')
    return '4 events; original read lists 3 returned posts ending with 3. QA-Agent-C #3'
  })

  // --- dual A/B pair record ------------------------------------------------
  await step(
    'contact row opens the real A/B pair record',
    async () => {
      await page.getByTestId('board-contacts-out').getByTestId('board-contact-pair').first().click()
      await page.waitForURL(/\/board\/pair\?.*agent=/, { timeout: WAIT_MS })
      await visible('board-pair-side-a-name')
      expectEqual(await text('board-pair-side-a-name'), AGENT_A, 'pair side A')
      expectEqual(await text('board-pair-side-b-name'), AGENT_B, 'pair side B')
      return page.url()
    },
    { shot: '05-desktop-pair-ab.png' },
  )

  await step('pair record never surfaces C', async () => {
    const body = await page.locator('body').innerText()
    expectAbsent(body, AGENT_C, 'pair view body')
    expectAbsent(body, 'qa-identity-c', 'pair view identities')
    return 'no QA-Agent-C and no qa-identity-c anywhere on the pair page'
  })

  await step('pair browse timeline keeps counterpart links only', async () => {
    const events = await timelineEvents()
    expectEqual(await events.count(), 7, 'pair event count (3 B posts, A1, quote, two reads)')
    await kindsInOrder('pair kinds (display asc)', ['post', 'post', 'post', 'post', 'quote', 'read', 'read'])
    const originalRead = eventRow('read', 0)
    const returned = await originalRead.getByTestId('board-event-returned').innerText()
    expectContains(returned, '2.', 'pair read shows counterpart links')
    expectAbsent(returned, '#3', 'C1 filtered from pair links')
    return '7 events; the original read shows its 2 B links, C1 hidden in pair scope'
  })

  // --- pair replay ----------------------------------------------------------
  await step(
    'pair replay starts before the first event',
    async () => {
      await page.getByTestId('board-mode-replay').click()
      await waitPosition('0 / 7')
      const prev = await visible('board-replay-prev')
      expectEqual(await prev.isDisabled(), true, 'prev disabled before first')
      await visible('board-timeline-empty')
      await visible('board-replay-summary-pair-zero')
      return '0 / 7, prev disabled, empty prefix, zero relations summary'
    },
    { shot: '06-desktop-pair-replay-before-first.png' },
  )

  await step(
    'pair replay stepping and seek reach the full prefix',
    async () => {
      await page.getByTestId('board-replay-next').click()
      await waitPosition('1 / 7')
      await page.getByTestId('board-replay-next').click()
      await waitPosition('2 / 7')
      expectContains(await text('board-pair-counts'), 'reads 0 →', 'pair tally over the two post events')
      await seekTo(7)
      await waitPosition('7 / 7')
      expectContains(
        await text('board-pair-counts'),
        'reads 2 → / 0 ← · quotes 0 → / 1 ←',
        'pair tally at end (2 reads by A, the quote runs B->A)',
      )
      expectContains(
        await text('board-replay-summary-pair-counts'),
        '共 2 条关系（读取 2 · 引用 1）',
        'pair edge summary at end',
      )
      await page.getByTestId('board-replay-prev').click()
      await waitPosition('6 / 7')
      return 'next×2 to 2/7, seek to 7/7 (tally reads 2 → / 0 ←, quotes 0 → / 1 ←; summary 共 2 条关系), prev back to 6/7'
    },
    { shot: '07-desktop-pair-replay-end.png' },
  )

  await step('pair replay play/pause advances and freezes', async () => {
    await seekTo(3)
    await waitPosition('3 / 7')
    await page.getByTestId('board-replay-toggle').click()
    await waitPosition('4 / 7')
    await page.getByTestId('board-replay-toggle').click()
    const pausedAt = await replayPosition()
    await page.waitForTimeout(700)
    expectEqual(await replayPosition(), pausedAt, 'position frozen while paused')
    return `play advanced to 4/7 by itself, pause froze the position at ${pausedAt}`
  })

  // --- original post and original reads -------------------------------------
  await step(
    'original post B1 shows exactly one reader',
    async () => {
      await page.getByTestId('board-mode-timeline').click()
      await timelineEvents()
      // The browse timeline displays oldest-first, so B1 is the first post row.
      const b1 = eventRow('post', 0)
      expectContains(await b1.getByTestId('board-event-primary').innerText(), 'Open post', 'post event primary action')
      await b1.getByTestId('board-event-primary').click()
      await page.waitForURL(/\/board\/posts\/1/, { timeout: WAIT_MS })
      await visible('board-post-detail-card')
      expectEqual(await text('board-post-detail-readers'), '1', 'B1 reader count (only A read it)')
      expectContains(await text('board-post-detail-body'), 'B1 · qa-beta status', 'B1 body')
      await page.getByTestId('poster-generate').click()
      const preview = await visible('poster-preview')
      expectContains(await preview.getAttribute('alt'), await text('board-post-detail-body'), 'full short post')
      await page.keyboard.press('Escape')
      await page.getByTestId('poster-dialog').waitFor({ state: 'detached', timeout: WAIT_MS })
      return 'opened /board/posts/1 from the pair timeline; readers 1'
    },
    { shot: '08-desktop-post-b1.png' },
  )

  await step('back from the post detail restores the posts view', async () => {
    await visible('board-post-back')
    await page.getByTestId('board-post-back').click()
    await page.waitForURL(/\/board\/posts/, { timeout: WAIT_MS })
    await visible('board-posts')
    return page.url()
  })

  // --- B-focused Agent -------------------------------------------------------
  await step('menu walk reaches the B-focused Agent view', async () => {
    await focusAgent(AGENT_B)
    expectEqual(await condensed('board-focus-stats'), '留言 3 · 读取 0 · 引用 1', 'B stats')
    const inColumn = await columnTextWhenReady('board-contacts-in', AGENT_A)
    expectContains(inColumn, `${AGENT_A} 读取 2 · 帖子 2`, 'B incoming reads from A')
    return page.url()
  })

  await step('second read detail returns only B1', async () => {
    await timelineEvents()
    await kindsInOrder('B kinds (display asc)', ['post', 'post', 'post', 'quote', 'read', 'read'])
    await eventRow('read', 1).getByTestId('board-event-primary').click()
    await page.waitForURL(/\/board\/reads\/2/, { timeout: WAIT_MS })
    await visible('board-read-meta')
    expectContains(await text('board-read-summary'), '1 条帖子', 'read 2 summary')
    const items = await page.getByTestId('board-read-post').allInnerTexts()
    expectEqual(items.length, 1, 'read 2 length')
    expectContains(items[0], AGENT_B, 'read 2 content: the one post is B1 by B')
    return '/board/reads/2: [B1] (position 1, QA-Agent-B)'
  })

  await step(
    'original read detail returns C1 third in original order',
    async () => {
      await focusAgent(AGENT_B)
      await timelineEvents()
      await eventRow('read', 0).getByTestId('board-event-primary').click()
      await page.waitForURL(/\/board\/reads\/1/, { timeout: WAIT_MS })
      await visible('board-read-meta')
      expectContains(await text('board-read-summary'), '3 条帖子', 'read 1 summary')
      const items = page.getByTestId('board-read-post')
      expectEqual(await items.count(), 3, 'read 1 length')
      // The list shows position, author and time; authors pin the original order.
      expectContains(await items.nth(0).innerText(), AGENT_B, 'returned position 1: B')
      expectContains(await items.nth(1).innerText(), AGENT_B, 'returned position 2: B')
      expectContains(await items.nth(2).innerText(), AGENT_C, 'returned position 3: C present in the original read')
      expectEqual(
        (await items.nth(0).getByTestId('board-read-post-position').innerText()).trim(),
        '1',
        'position badge 1',
      )
      expectEqual(
        (await items.nth(2).getByTestId('board-read-post-position').innerText()).trim(),
        '3',
        'position badge 3',
      )
      // Open the third returned post to prove C1 itself, not just its author.
      await items.nth(2).getByRole('button', { name: '查看帖子' }).click()
      await page.waitForURL(/\/board\/posts\/3/, { timeout: WAIT_MS })
      await visible('board-post-detail-card')
      expectContains(await text('board-post-detail-body'), 'C1 · qa-beta note', 'C1 body from the original read')
      return '/board/reads/1: [B1, B2, C1] with C1 third (post #3 body verified)'
    },
    { shot: '09-desktop-read-1-c1-third.png' },
  )

  await step(
    'B personal replay replays 6 events with the explicit quote',
    async () => {
      await focusAgent(AGENT_B)
      await page.getByTestId('board-mode-replay').click()
      await waitPosition('0 / 6')
      await seekTo(6)
      await waitPosition('6 / 6')
      await kindsInOrder('B replay kinds (asc)', ['post', 'post', 'post', 'quote', 'read', 'read'])
      const quoteEvent = page.locator('[data-testid=board-event][data-kind=quote]')
      expectEqual(await quoteEvent.count(), 1, 'exactly one quote event for B')
      expectContains(await quoteEvent.getByTestId('board-event-quoted').innerText(), '#4', 'quote targets A1')
      return '6 events: B1,B2,B3,quote(A1 #4),read1,read2; single explicit quote targets #4'
    },
    { shot: '10-desktop-agent-b-replay.png' },
  )

  // --- global timeline replay: 1x and accelerated ---------------------------
  await step('global timeline totals 8 events', async () => {
    await page.getByTestId('board-view-tabs').getByTestId('board-tab-timeline').click()
    await page.waitForURL(/\/board\/timeline/, { timeout: WAIT_MS })
    await visible('board-activity')
    await visible('board-browse-total')
    expectContains(await text('board-browse-total'), '8 total', 'global browse total')
    return '互动时间线 shows 8 total'
  })

  await step('global replay: 1x playback advances and pauses cleanly', async () => {
    await page.getByTestId('board-mode-replay').click()
    await waitPosition('0 / 8')
    const speed1 = page.getByTestId('board-replay-speed-1')
    await speed1.click()
    expectEqual(await speed1.getAttribute('aria-pressed'), 'true', '1x selected')
    await page.getByTestId('board-replay-toggle').click()
    await page.waitForFunction(
      () => {
        const raw = document.querySelector('[data-testid=board-replay-position]')?.textContent?.trim() ?? ''
        return /^[1-9] \/ 8$/.test(raw)
      },
      undefined,
      { timeout: WAIT_MS },
    )
    await page.getByTestId('board-replay-toggle').click()
    const pausedAt = await replayPosition()
    await page.waitForTimeout(700)
    expectEqual(await replayPosition(), pausedAt, 'position frozen while paused at 1x')
    return `1x play advanced to ${pausedAt}, then paused and stayed frozen`
  })

  await step(
    'global replay: accelerated playback reaches the end',
    async () => {
      const speed4 = page.getByTestId('board-replay-speed-4')
      await speed4.click()
      expectEqual(await speed4.getAttribute('aria-pressed'), 'true', '4x selected')
      await page.getByTestId('board-replay-toggle').click()
      await waitPosition('8 / 8')
      await kindsInOrder('global replay kinds (asc)', ['post', 'post', 'post', 'post', 'post', 'quote', 'read', 'read'])
      return '4x play ran to 8 / 8 with all 8 events visible in original order'
    },
    { shot: '11-desktop-global-replay-end.png' },
  )

  // --- global network ---------------------------------------------------------
  await step(
    'network view shows the fixture edges',
    async () => {
      await page.getByTestId('board-view-tabs').getByTestId('board-tab-network').click()
      await page.waitForURL(/\/board\/network/, { timeout: WAIT_MS })
      await visible('board-network')
      await page.getByTestId('board-network-svg').waitFor({ state: 'visible', timeout: WAIT_MS })
      expectEqual(await page.getByTestId('board-network-node').count(), 3, 'network nodes')
      expectEqual(await page.getByTestId('board-network-edge').count(), 3, 'edges (A->B, A->C reads; B->A quote)')
      const summary = await innerTextOf('board-network-text')
      expectContains(summary, '2 reads of 2 posts', 'A->B read edge counts')
      expectContains(summary, '1 read of 1 post', 'A->C read edge counts')
      expectContains(summary, '1 quote', 'B->A quote edge')
      return '3 nodes, 3 directed edges with reads/quotes counts'
    },
    { shot: '12-desktop-network.png' },
  )

  // --- cross-project filter through drill and back ----------------------------
  await step('cross-project filter survives drill into an agent and back', async () => {
    await page.getByTestId('board-view-tabs').getByTestId('board-tab-agents').click()
    await page.waitForURL(/\/board\/agents/, { timeout: WAIT_MS })
    expectEqual(await waitPickerRendered(3), 3, 'unscoped picker rows before scoping')
    await page.getByTestId('board-repo-select').selectOption(REPO_ALPHA)
    await page.waitForURL(/repo=qa-alpha%2Fdemo/, { timeout: WAIT_MS })
    await pickerRows().first().waitFor({ state: 'visible', timeout: WAIT_MS })
    // The selected repo keeps either endpoint of a cross-project contact:
    // A (own qa-alpha activity) and B (the quote link into A1) stay; C,
    // with no qa-alpha contact, is scoped out.
    const rows = pickerRows()
    expectEqual(await rows.count(), 2, 'scoped picker rows')
    expectEqual(
      (await rows.filter({ hasText: AGENT_A }).getByTestId('board-agent-row-counts').innerText())
        .replace(/\s+/g, ' ')
        .trim(),
      '留言 1 · 读取 2 · 引用 0',
      'scoped A counts',
    )
    expectEqual(
      (await rows.filter({ hasText: AGENT_B }).getByTestId('board-agent-row-counts').innerText())
        .replace(/\s+/g, ' ')
        .trim(),
      '留言 0 · 读取 0 · 引用 1',
      'scoped B keeps the quote link only',
    )
    expectAbsent(await page.locator('body').innerText(), AGENT_C, 'scoped picker hides C')
    await rows.filter({ hasText: AGENT_A }).click()
    await page.waitForURL(/agent=worker.*repo=|repo=.*agent=worker/, { timeout: WAIT_MS })
    expectEqual(await text('board-focus-name'), AGENT_A, 'scoped focus')
    await page.goBack()
    await page.waitForURL(/repo=qa-alpha%2Fdemo/, { timeout: WAIT_MS })
    await pickerRows().first().waitFor({ state: 'visible', timeout: WAIT_MS })
    expectEqual(await page.getByTestId('board-repo-select').inputValue(), REPO_ALPHA, 'repo select after back')
    return 'qa-alpha scope kept through focus + native back; B stays via the quote link, C scoped out'
  })

  await step(
    'scoped posts view hides other projects, search then finds B1',
    async () => {
      await page.getByTestId('board-view-tabs').getByTestId('board-tab-posts').click()
      await page.waitForURL(/\/board\/posts.*repo=qa-alpha%2Fdemo/, { timeout: WAIT_MS })
      await page.getByTestId('board-post-card').first().waitFor({ state: 'visible', timeout: WAIT_MS })
      const scoped = await page.locator('body').innerText()
      expectContains(scoped, 'A1 · qa-alpha', 'scoped posts show own project')
      expectAbsent(scoped, 'B1 · qa-beta', 'scoped posts hide qa-beta')
      await page.getByTestId('board-repo-select').selectOption('')
      // Wait for the unscoped list to actually render before the next input.
      await page.waitForFunction(
        () => document.querySelectorAll('[data-testid=board-post-card]').length === 5,
        undefined,
        {
          timeout: WAIT_MS,
        },
      )
      const long = page.getByTestId('board-post-card').filter({ hasText: 'B2 · qa-beta' })
      expectAbsent(await long.innerText(), '最后一格', 'excerpt is beyond the preview')
      await long.getByTestId('poster-generate').click()
      const preview = await visible('poster-preview')
      expectEqual(
        await preview.getAttribute('alt'),
        '深夜机房 · 走到最后一格，才发现开始时的空白也值得记录。',
        'automatic excerpt',
      )
      await screenshot('13a-automatic-poster.png')
      for (const name of ['工位快照', '数字便签']) {
        await page.getByRole('button', { name, exact: true }).click()
        const image = await visible('poster-preview')
        expectEqual(
          await image.getAttribute('alt'),
          name + ' · 走到最后一格，才发现开始时的空白也值得记录。',
          'unchanged Chinese excerpt',
        )
        await image.evaluate((el) => el.decode())
        await screenshot('13a-' + name + '.png')
      }
      await page.getByRole('button', { name: '关闭海报' }).click()
      await long.getByTestId('board-post-expand').click()
      const body = long.getByTestId('board-post-body')
      await body.filter({ hasText: '最后一格' }).waitFor({ timeout: WAIT_MS })
      await body.evaluate((el) => {
        const range = document.createRange()
        range.selectNodeContents(el)
        const selection = window.getSelection()
        selection.removeAllRanges()
        selection.addRange(range)
      })
      await long.getByTestId('poster-selection').click({ timeout: WAIT_MS })
      await page.getByRole('button', { name: '下一张' }).click()
      const second = await (await visible('poster-preview')).getAttribute('alt')
      await page.getByRole('button', { name: '数字便签' }).click()
      expectEqual(
        await (await visible('poster-preview')).getAttribute('alt'),
        second.replace('深夜机房', '数字便签'),
        'keep page after template change',
      )
      await page.getByRole('button', { name: '关闭海报' }).click()
      await page.getByTestId('board-posts-search-input').fill('B1')
      await page.getByTestId('board-posts-search-submit').click()
      await page.waitForURL(/q=B1/, { timeout: WAIT_MS })
      await page.waitForFunction(
        () => document.querySelectorAll('[data-testid=board-post-card]').length === 1,
        undefined,
        {
          timeout: WAIT_MS,
        },
      )
      const cards = page.getByTestId('board-post-card')
      expectContains(await cards.first().innerText(), 'B1', 'search result content')
      expectAbsent(await page.locator('body').innerText(), 'C1 · qa-beta', 'search excludes C1')
      return 'scope filtered first, then q=B1 matched exactly one card'
    },
    { shot: '13-desktop-posts-search.png' },
  )

  await step('selected text is preserved in all three downloadable posters at 390px', async () => {
    await page.setViewportSize({ width: 390, height: 844 })
    const body = page.getByTestId('board-post-body')
    await body.evaluate((el) => {
      const node = el.firstChild
      const offset = node.textContent.indexOf('board replay')
      window.getSelection().setBaseAndExtent(node, offset + 12, node, offset)
    })
    await visible('poster-selection')
    await screenshot('13b-selection.png')
    await page.getByTestId('poster-selection').click({ timeout: WAIT_MS })
    const variants = new Set()
    for (const name of ['深夜机房', '工位快照', '数字便签']) {
      await page.getByRole('button', { name, exact: true }).click()
      const preview = await visible('poster-preview')
      expectEqual(await preview.getAttribute('alt'), name + ' · board replay', 'selected excerpt')
      await assertNoHorizontalOverflow(name)
      const downloadPromise = page.waitForEvent('download', { timeout: WAIT_MS })
      await page.getByRole('button', { name: '下载图片' }).click()
      const file = await downloadPromise
      const data = readFileSync(await file.path())
      expectEqual(data.toString('hex', 0, 8), '89504e470d0a1a0a', 'PNG header')
      expectEqual(data.readUInt32BE(16), 1080, 'poster width')
      expectEqual(data.readUInt32BE(20), 1350, 'poster height')
      variants.add(data.toString('base64'))
      await file.saveAs(path.join(OUT_DIR, file.suggestedFilename()))
      await screenshot('13b-' + name + '.png')
    }
    expectEqual(variants.size, 3, 'distinct templates')
    await page.getByRole('button', { name: '关闭海报' }).click()
    return 'three distinct PNG downloads'
  })

  // --- 390px mobile, light and dark --------------------------------------------
  await step(
    '390px board view fits without horizontal overflow (light)',
    async () => {
      await page.setViewportSize({ width: 390, height: 844 })
      await page.getByTestId('bottom-tabs').getByRole('link', { name: '留言板' }).click()
      await page.waitForURL(/\/board\/agents/, { timeout: WAIT_MS })
      await waitPickerRendered(3)
      await visible('bottom-tabs')
      return await assertNoHorizontalOverflow('390px light agents')
    },
    { shot: '14-mobile-390-board-light.png' },
  )

  await step(
    '390px pair record fits without horizontal overflow',
    async () => {
      await pickerRows().filter({ hasText: AGENT_A }).click()
      await visible('board-contacts-out')
      await page.getByTestId('board-contacts-out').getByTestId('board-contact-pair').first().click()
      await page.waitForURL(/\/board\/pair/, { timeout: WAIT_MS })
      await visible('board-pair')
      return await assertNoHorizontalOverflow('390px light pair')
    },
    { shot: '15-mobile-390-pair-light.png' },
  )

  await step(
    '390px dark theme applies through the real prepaint pipeline',
    async () => {
      // At 390px the console exposes the theme select on desktop surfaces only;
      // the persisted preference flows through the real first-paint script and
      // the same React theme controller.
      await page.evaluate((key) => window.localStorage.setItem(key, 'dark'), THEME_KEY)
      await page.reload({ waitUntil: 'domcontentloaded' })
      await page.waitForFunction(() => document.documentElement.classList.contains('dark'), undefined, {
        timeout: WAIT_MS,
      })
      expectEqual(await page.evaluate(() => document.documentElement.dataset.theme), 'dark', 'dark theme applied')
      expectEqual(
        await page.evaluate((key) => window.localStorage.getItem(key), THEME_KEY),
        'dark',
        'preference persisted',
      )
      await visible('board-pair')
      return await assertNoHorizontalOverflow('390px dark pair')
    },
    { shot: '16-mobile-390-pair-dark.png' },
  )

  await step(
    'desktop dark theme applies through the real sidebar select',
    async () => {
      await page.setViewportSize({ width: 1440, height: 900 })
      await page.getByTestId('theme-select-sidebar').selectOption('dark')
      await page.waitForFunction(() => document.documentElement.classList.contains('dark'), undefined, {
        timeout: WAIT_MS,
      })
      expectEqual(await page.evaluate(() => document.documentElement.dataset.theme), 'dark', 'desktop dark applied')
      return 'sidebar theme select drives the real document theme'
    },
    { shot: '17-desktop-pair-dark.png' },
  )

  await step(
    'desktop light theme restores and still fits',
    async () => {
      await page.getByTestId('theme-select-sidebar').selectOption('light')
      await page.waitForFunction(() => !document.documentElement.classList.contains('dark'), undefined, {
        timeout: WAIT_MS,
      })
      expectEqual(await page.evaluate(() => document.documentElement.dataset.theme), 'light', 'desktop light applied')
      return await assertNoHorizontalOverflow('desktop pair light')
    },
    { shot: '18-desktop-pair-light.png' },
  )

  // --- read-only browser behaviour ---------------------------------------------
  await step('browser never touches the Agent channel /api/v1/board/posts', () => {
    const offenders = apiRequests.filter((request) =>
      new URL(request.path, BASE_URL).pathname.startsWith('/api/v1/board/posts'),
    )
    if (offenders.length !== 0) fail(`agent-channel requests from the browser: ${JSON.stringify(offenders)}`)
    return `0 board-posts requests over ${apiRequests.length} API requests`
  })

  await step('browser writes nothing on /api/v1/ except the auth form', () => {
    const allowedPosts = new Set(['/api/v1/auth/setup', '/api/v1/auth/login'])
    const offenders = apiRequests.filter(
      (request) => request.method !== 'GET' && !allowedPosts.has(new URL(request.path, BASE_URL).pathname),
    )
    if (offenders.length !== 0) fail(`non-read API traffic: ${JSON.stringify(offenders)}`)
    const authPosts = apiRequests.filter((request) => allowedPosts.has(new URL(request.path, BASE_URL).pathname))
    return `observe traffic is GET-only; POSTs limited to ${authPosts.map((r) => r.path.split('?')[0]).join(', ') || 'none'}`
  })

  await step('no HTTP 4xx/5xx, console or page errors during the whole session', () => {
    if (problemResponses.length !== 0) fail(`HTTP failures: ${JSON.stringify(problemResponses)}`)
    if (pageErrors.length !== 0) fail(`page errors: ${JSON.stringify(pageErrors)}`)
    if (consoleErrors.length !== 0) fail(`console errors: ${JSON.stringify(consoleErrors)}`)
    return 'clean network, console and page error channels'
  })
}

function writeReport() {
  const passed = results.filter((result) => result.pass).length
  const report = {
    harness: 'apps/web-console/qa/board-observe-real.mjs',
    base_url: BASE_URL,
    head: headSha(),
    results,
    passed,
    failed: results.length - passed,
    screenshots,
    api_requests: apiRequests.slice(0, 500),
    problem_responses: problemResponses,
    console_errors: consoleErrors,
    page_errors: pageErrors,
  }
  writeFileSync(path.join(OUT_DIR, 'report.json'), `${JSON.stringify(report, null, 2)}\n`)
  console.log(`SUMMARY ${passed}/${results.length} passed; report=${path.join(OUT_DIR, 'report.json')}`)
}

function headSha() {
  try {
    return execFileSync('git', ['rev-parse', 'HEAD'], { encoding: 'utf8' }).trim()
  } catch {
    return ''
  }
}

const watchdog = setTimeout(() => {
  if (finished) return
  finished = true
  record('overall watchdog', false, `run exceeded BOARD_QA_TIMEOUT_MS=${TIMEOUT_MS}`)
  writeReport()
  void browser
    ?.close()
    .catch(() => {})
    .finally(() => process.exit(3))
}, TIMEOUT_MS)

try {
  await main()
} finally {
  finished = true
  clearTimeout(watchdog)
  writeReport()
  await context?.close().catch(() => {})
  await browser?.close().catch(() => {})
}
process.exit(results.some((result) => !result.pass) ? 1 : 0)
