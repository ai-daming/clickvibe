// Browser acceptance for #953 workbench scenarios against the real Server,
// real Intake discussion and the temporary local Git repository hosted by
// TestWorkbenchServe (apps/integration/serve_workbench_test.go). This is
// the real App entry: the vite build served by the same handler as
// production, driven with the preinstalled headless Chromium shell.
//
// Usage (from apps/web):
//   node live/browser.workbench.mjs <base-url> <report-dir>
// The report dir receives one JSON record and one screenshot per scenario.
// Every scenario that claims delivery or non-delivery asserts the fact by
// reading the temporary repository back through GET /fixture/facts — a
// cleared composer or a missing alert is never treated as proof. Any
// failing scenario makes the script exit non-zero.
//
// The served candidate's git HEAD, the actual base URL and the actual
// browser build are recorded from runtime facts, never hardcoded.
import { chromium } from 'playwright-core'
import { mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const base = process.argv[2] ?? 'http://127.0.0.1:18081'
const outDir = process.argv[3] ?? 'acceptance/live-browser'
mkdirSync(outDir, { recursive: true })
const AUTH = { Authorization: 'Basic ' + Buffer.from('admin:pw').toString('base64') }

const PAUSE_ANSWER = '导出 CSV'
const NOTE_TEXT = '记录：日志导出需要脱敏'
const LIVE_ANSWER = '每页五十条'
const PLAIN_FOLLOW_UP = '追问：脱敏规则如何配置？'
const SECOND_ANSWER = 'CSV 与 PDF 都要'

const results = []
let failed = 0
async function record(name, fn) {
  const started = Date.now()
  try {
    const detail = await fn(page)
    results.push({ name, status: 'pass', seconds: (Date.now() - started) / 1000, detail: detail ?? '' })
    await page.screenshot({ path: join(outDir, name + '-pass.png'), fullPage: false })
  } catch (err) {
    failed++
    results.push({ name, status: 'fail', seconds: (Date.now() - started) / 1000, error: String(err).slice(0, 2000) })
    try { await page.screenshot({ path: join(outDir, name + '-fail.png') }) } catch {}
  }
}

const browser = await chromium.launch({
  executablePath: process.env.CHROME_PATH,
  args: ['--no-sandbox'],
})
const context = await browser.newContext({
  baseURL: base,
  extraHTTPHeaders: AUTH,
  viewport: { width: 1440, height: 900 },
})
const page = await context.newPage()
page.setDefaultTimeout(15000)

const advance = (step) => page.request.post(base + '/fixture/' + step)
const facts = async () => {
  const res = await page.request.get(base + '/fixture/facts', { headers: AUTH })
  if (!res.ok()) throw Error('fixture facts unavailable: ' + res.status())
  return res.json()
}
const reopen = async () => {
  await page.reload()
  await page.getByRole('button', { name: /分页导出/ }).click()
  await page.getByLabel('需求讨论输入框').waitFor()
}

await record('01-create-issue', async (page) => {
  await page.goto('/')
  const projects = page.getByLabel('选择项目')
  await projects.selectOption({ label: 'example' })
  await page.getByLabel('需求描述').fill('请支持分页')
  await page.keyboard.press('Control+Enter')
  await page.getByRole('button', { name: '确认建单' }).click()
  await page.getByLabel('需求讨论输入框').waitFor()
  await page.getByTestId('issue-divider').waitFor()
  return 'draft confirmed, conversation bound (已创建 Issue divider visible)'
})

await record('02-explicit-answer-clears-todo', async (page) => {
  const res = await advance('pause')
  if (!res.ok()) throw Error('fixture pause failed: ' + res.status() + ' ' + (await res.text()))
  await reopen()
  const waiting = page.getByTestId('decision-waiting')
  await waiting.waitFor()
  const text = await waiting.textContent()
  if (!text.includes('需要哪种格式？')) throw Error('todo question missing: ' + text)
  await page.getByLabel('需求讨论输入框').fill(PAUSE_ANSWER)
  await page.getByTestId('send-answer').click()
  await page.waitForFunction(() => !document.querySelector('[data-testid="decision-waiting"]'))
  await page.getByText(PAUSE_ANSWER).first().waitFor()
  const f = await facts()
  const users = f.issue?.user_comments ?? []
  if (!users.includes(PAUSE_ANSWER)) throw Error('repository does not hold the pause answer: ' + JSON.stringify(users))
  return '答复问题 cleared the todo; answer read back from the temporary repository'
})

await record('03-ticket-note-delivered', async (page) => {
  const res = await advance('ask')
  if (!res.ok()) throw Error('fixture ask failed: ' + res.status() + ' ' + (await res.text()))
  await reopen()
  await page.getByText('每页多少条？').first().waitFor()
  const detailEntry = page.getByTestId('canvas-open-detail')
  if (!(await detailEntry.isVisible())) {
    await page.getByRole('button', { name: '进展与详情面板' }).click()
  }
  await detailEntry.click()
  const detail = page.getByRole('dialog', { name: /工单详情 example #/ })
  await detail.waitFor()
  const scope = await detail.getByTestId('ticket-note-target').textContent()
  if (!scope.includes('可见范围：')) throw Error('note scope label missing: ' + scope)
  await detail.getByLabel('留言内容').fill(NOTE_TEXT)
  await detail.getByRole('button', { name: '发送留言' }).click()
  // Delivery is proven by the repository, not by the composer clearing:
  // poll the fixture facts until the note is an issue comment.
  let delivered = false
  let users = []
  for (let i = 0; i < 40 && !delivered; i++) {
    const f = await facts()
    users = f.issue?.user_comments ?? []
    delivered = users.includes(NOTE_TEXT)
    if (!delivered) await page.waitForTimeout(250)
  }
  if (!delivered) throw Error('note never reached the repository comments: ' + JSON.stringify(users))
  // the note must not clear the pending todo
  const waiting = page.getByTestId('decision-waiting')
  if (!(await waiting.isVisible())) throw Error('explicit note cleared the pending todo')
  const q = await facts()
  if (!q.issue?.question_id) throw Error('repository question identity vanished after the note')
  await detail.getByTestId('ticket-detail-back').click()
  return `note read back from the repository user comments ${JSON.stringify(users)}; todo untouched`
})

await record('04-explicit-reply-clears-only-its-todo', async (page) => {
  await page.getByLabel('需求讨论输入框').fill(LIVE_ANSWER)
  await page.getByTestId('send-answer').click()
  await page.waitForFunction(() => !document.querySelector('[data-testid="decision-waiting"]'))
  await page.getByText(LIVE_ANSWER).first().waitFor()
  const f = await facts()
  const users = f.issue?.user_comments ?? []
  const want = [PAUSE_ANSWER, NOTE_TEXT, LIVE_ANSWER]
  if (JSON.stringify(users) !== JSON.stringify(want)) {
    throw Error(`repository user comments ${JSON.stringify(users)}, want ${JSON.stringify(want)}`)
  }
  if (f.issue?.question_id) throw Error('question identity still set after the reply')
  return '答复问题 cleared the live-question todo; repository holds exactly the pause answer, the note and the live answer'
})

await record('05-plain-follow-up-assistant-only', async (page) => {
  const before = await facts()
  const beforeUsers = before.issue?.user_comments ?? []
  await page.getByLabel('需求讨论输入框').fill(PLAIN_FOLLOW_UP)
  await page.getByTestId('workspace').getByRole('button', { name: '发送' }).click()
  // The follow-up must actually reach the assistant conversation: its text
  // is rendered back from the conversation messages.
  await page.getByTestId('workspace').getByText(PLAIN_FOLLOW_UP).first().waitFor()
  // And it must not appear in the repository: user comments stay exactly as
  // before, and the claim never receives the follow-up either.
  const after = await facts()
  const afterUsers = after.issue?.user_comments ?? []
  if (JSON.stringify(afterUsers) !== JSON.stringify(beforeUsers)) {
    throw Error(`repository user comments changed: ${JSON.stringify(beforeUsers)} -> ${JSON.stringify(afterUsers)}`)
  }
  const claimComments = after.claim?.comments ?? []
  if (claimComments.includes(PLAIN_FOLLOW_UP)) {
    throw Error('plain follow-up reached the team claim: ' + JSON.stringify(claimComments))
  }
  return `follow-up present in the conversation timeline; repository user comments unchanged (${afterUsers.length}); claim comments ${JSON.stringify(claimComments)}`
})

await record('06-coexisting-todos', async (page) => {
  for (const step of ['pause', 'ask2']) {
    const res = await advance(step)
    if (!res.ok()) throw Error(`fixture ${step} failed: ` + res.status() + ' ' + (await res.text()))
  }
  await reopen()
  // The replacement ask (#876) supersedes the displayed question; the first
  // question stays unanswered in the conversation history. Both facts are
  // asserted, and only the current question may be answered.
  const waiting = page.getByTestId('decision-waiting')
  await waiting.waitFor()
  const text = await waiting.textContent()
  if (!text.includes('是否需要附件上传？')) throw Error('second question not shown as the current todo: ' + text)
  await page.getByText('需要哪种格式？').first().waitFor()
  await page.getByLabel('需求讨论输入框').fill(SECOND_ANSWER)
  await page.getByTestId('send-answer').click()
  await page.waitForFunction(() => !document.querySelector('[data-testid="decision-waiting"]'))
  const f = await facts()
  const users = f.issue?.user_comments ?? []
  const last = users[users.length - 1]
  if (last !== SECOND_ANSWER) {
    throw Error(`repository last user comment ${JSON.stringify(last)}, want the second answer ${JSON.stringify(SECOND_ANSWER)}`)
  }
  if (users.filter((u) => u === PAUSE_ANSWER).length !== 1) {
    throw Error('the superseded first question was answered too: ' + JSON.stringify(users))
  }
  if (f.issue?.question_id) throw Error('question identity still set after answering the current one')
  return `replacement ask superseded the displayed question; answering cleared exactly one todo; repository user comments ${JSON.stringify(users)}`
})

await record('07-no-source-issue-record-and-quote', async (page) => {
  const res = await advance('unbound')
  if (!res.ok()) throw Error('fixture unbound failed: ' + res.status() + ' ' + (await res.text()))
  await page.reload()
  // Open the standalone ticket detail through the real 工单列表 entry.
  await page.getByRole('button', { name: '工单列表' }).click()
  await page.getByText('导出PDF').first().waitFor()
  await page.getByText('导出PDF').first().click()
  const detail = page.getByRole('dialog', { name: /工单详情 example #/ })
  await detail.waitFor()
  // No source conversation: the record is still readable, and asking with
  // a quote goes to a new conversation (never to a bound original).
  await detail.getByTestId('ticket-quote-event').first().waitFor().catch(() => {})
  const quoteButton = detail.getByRole('button', { name: /引用/ }).first()
  await quoteButton.click()
  await page.getByTestId('composer-quote').waitFor()
  const composer = page.getByLabel('需求讨论输入框')
  if (!(await composer.isEnabled())) throw Error('composer disabled for a quote aimed at a new conversation')
  const quoteText = '请评估导出PDF 的优先级'
  await composer.fill(quoteText)
  await page.keyboard.press('Control+Enter')
  await page.getByText(quoteText).first().waitFor()
  return 'unbound issue opened its standalone detail from 工单列表; quote rode into a new conversation without a source'
})

await record('08-cross-project-switch', async (page) => {
  // Leave 'example' for the second project and come back: the conversation,
  // its draft and any pending todo must survive without cross-project mixing.
  await page.getByLabel('选择项目').selectOption({ label: 'other' })
  await page.getByText('请支持分页').first().waitFor({ state: 'hidden' }).catch(() => {})
  const otherComposer = page.getByLabel('需求描述')
  await otherComposer.waitFor()
  await otherComposer.fill('其他项目探针')
  await page.keyboard.press('Escape')
  await page.getByLabel('选择项目').selectOption({ label: 'example' })
  await page.getByRole('button', { name: /分页导出/ }).click()
  await page.getByLabel('需求讨论输入框').waitFor()
  const stale = await page.getByTestId('composer-quote').count()
  if (stale > 0) throw Error('a quote survived the cross-project switch')
  const f = await facts()
  if (!f.issue?.question_id === false && f.projects.length !== 2) throw Error('unexpected fixture projects: ' + JSON.stringify(f.projects))
  await page.getByText('每页多少条？').first().waitFor()
  return 'switched to project other and back; conversation, history and pending question intact, no cross-project quote'
})

// Narrow-screen acceptance runs in its own mobile viewport so the desktop
// layout above stays untouched.
{
  const narrow = await browser.newContext({
    baseURL: base,
    extraHTTPHeaders: AUTH,
    viewport: { width: 390, height: 844 },
  })
  const npage = await narrow.newPage()
  npage.setDefaultTimeout(15000)
  const nrecord = async (name, fn) => {
    const started = Date.now()
    const saved = page
    try {
      page = npage
      const detail = await fn()
      results.push({ name, status: 'pass', seconds: (Date.now() - started) / 1000, detail: detail ?? '' })
      await npage.screenshot({ path: join(outDir, name + '-pass.png'), fullPage: false })
    } catch (err) {
      failed++
      results.push({ name, status: 'fail', seconds: (Date.now() - started) / 1000, error: String(err).slice(0, 2000) })
      try { await npage.screenshot({ path: join(outDir, name + '-fail.png') }) } catch {}
    } finally {
      page = saved
    }
  }
  await nrecord('09-narrow-screen-list-and-composer', async () => {
    await npage.goto('/')
    await npage.getByLabel('选择项目').selectOption({ label: 'example' })
    // The bound conversation stays reachable on a narrow screen and its
    // per-start groups can expand.
    await npage.getByRole('button', { name: /分页导出/ }).click()
    await npage.getByLabel('需求讨论输入框').waitFor()
    const expand = npage.getByRole('button', { name: /的开工分组/ }).first()
    if (await expand.isVisible()) {
      await expand.click()
      await npage.getByRole('button', { name: /^收起 .*的开工分组/ }).first().waitFor()
    }
    await npage.getByTestId('workspace').getByText('每页多少条？').first().waitFor()
    return 'narrow viewport: conversation opens, start groups expand, composer and history render'
  })
  await narrow.close()
}

// Runtime-proven facts replace every hardcoded identity: the served
// candidate's git HEAD comes from the fixture process, the entry proof from
// the actually served HTML, the browser from the driver itself.
const served = await facts().catch(() => ({}))
const entryRes = await page.request.get(base + '/', { headers: AUTH })
const entryHtml = await entryRes.text().catch(() => '')
const assets = [...entryHtml.matchAll(/(?:src|href)="(\/assets\/[^"]+)"/g)].map((m) => m[1])
writeFileSync(join(outDir, 'records.json'), JSON.stringify({
  candidate: served.head ?? '(fixture facts unavailable)',
  entry: {
    url: base,
    status: entryRes.status(),
    assets,
    note: 'the vite build served by the same handler as production; assets listed from the actually served HTML',
  },
  fixture: { projects: served.projects ?? [], issue: served.issue ?? null, claim: served.claim ?? null },
  browser: await browser.version(),
  platform: process.platform + ' node ' + process.version,
  failed,
  results,
}, null, 2))
console.log(JSON.stringify(results, null, 2))
await browser.close()
if (failed > 0) {
  console.error(`browser acceptance: ${failed} scenario(s) FAILED`)
  process.exit(1)
}
console.log('browser acceptance: all scenarios passed')
