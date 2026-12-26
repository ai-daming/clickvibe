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

// Scenarios can be selected individually: node live/browser.workbench.mjs
// <base> <dir> 01,05,11 runs only those (in their fixed order). The entry
// scenario 01 creates the shared precondition (the bound conversation);
// any later scenario without that precondition is recorded as 'skipped'
// with its reason instead of cascading into a sea of failures.
const selected = (process.argv[4] ?? '').split(',').map((x) => x.trim()).filter(Boolean)
const num = (name) => name.slice(0, 2)
const want = (n) => selected.length === 0 || selected.includes(n) || selected.includes(num(n))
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
// The fixture model opens a fresh draft session on every talk turn, so more
// than one conversation can share the title. The original conversation is
// tracked by its unique list id, captured once after scenario 01.
let convId = ''
const captureConvId = async () => {
  const btn = page.getByRole('button', { name: /分页导出/ }).first()
  const title = await btn.getAttribute('title')
  const m = /#([0-9a-f]+)/.exec(title ?? '')
  if (!m) throw Error('cannot read the bound conversation id from ' + title)
  convId = m[1]
}
const openConv = async () => {
  await page.getByRole('button', { name: new RegExp('#' + convId + ' 分页导出') }).first().click()
  await page.getByLabel('需求讨论输入框').waitFor()
}
const reopen = async () => {
  await page.reload()
  await openConv()
}

if (want('01-create-issue')) await record('01-create-issue', async (page) => {
  await page.goto('/')
  const projects = page.getByLabel('选择项目')
  await projects.selectOption({ label: 'example' })
  await page.getByLabel('需求描述').fill('请支持分页')
  await page.keyboard.press('Control+Enter')
  await page.getByRole('button', { name: '确认建单' }).click()
  await page.getByLabel('需求讨论输入框').waitFor()
  await page.getByTestId('issue-divider').waitFor()
  await captureConvId()
  return `draft confirmed, conversation ${convId} bound (已创建 Issue divider visible)`
})

if (want('02-explicit-answer-clears-todo') && !convId) {
  results.push({ name: '02-explicit-answer-clears-todo', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('02-explicit-answer-clears-todo')) await record('02-explicit-answer-clears-todo', async (page) => {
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

if (want('03-ticket-note-delivered') && !convId) {
  results.push({ name: '03-ticket-note-delivered', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('03-ticket-note-delivered')) await record('03-ticket-note-delivered', async (page) => {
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

if (want('04-explicit-reply-clears-only-its-todo') && !convId) {
  results.push({ name: '04-explicit-reply-clears-only-its-todo', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('04-explicit-reply-clears-only-its-todo')) await record('04-explicit-reply-clears-only-its-todo', async (page) => {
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

if (want('05-plain-follow-up-assistant-only') && !convId) {
  results.push({ name: '05-plain-follow-up-assistant-only', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('05-plain-follow-up-assistant-only')) await record('05-plain-follow-up-assistant-only', async (page) => {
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

if (want('06-coexisting-todos') && !convId) {
  results.push({ name: '06-coexisting-todos', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('06-coexisting-todos')) await record('06-coexisting-todos', async (page) => {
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

if (want('07-todo-authorize-handoff') && !convId) {
  results.push({ name: '07-todo-authorize-handoff', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('07-todo-authorize-handoff')) await record('07-todo-authorize-handoff', async (page) => {
  const res = await advance('ask')
  if (!res.ok()) throw Error('fixture ask failed: ' + res.status() + ' ' + (await res.text()))
  await reopen()
  const todos = page.getByTestId('conversation-todos')
  await todos.waitFor()
  const issueId = (await facts()).issue.id
  const authorize = page.getByTestId(`conv-todo-authorize-${issueId}`)
  if (!(await authorize.isVisible())) throw Error('authorize control not shown while the question is pending')
  const composer = page.getByLabel('需求讨论输入框')
  const before = await composer.inputValue()
  await authorize.click()
  const noteBox = page.getByTestId(`conv-todo-${issueId}`).getByLabel('留言内容')
  await noteBox.waitFor()
  const HANDOFF_NOTE = '转交：设计稿已同步到仓库 docs/'
  await noteBox.fill(HANDOFF_NOTE)
  await page.getByTestId(`conv-todo-${issueId}`).getByRole('button', { name: '发送留言' }).click()
  // The hand-off is proven by the repository, not by the composer clearing.
  let delivered = false
  let users = []
  for (let i = 0; i < 40 && !delivered; i++) {
    const f = await facts()
    users = f.issue?.user_comments ?? []
    delivered = users.includes(HANDOFF_NOTE)
    if (!delivered) await page.waitForTimeout(250)
  }
  if (!delivered) throw Error('hand-off note never reached the repository comments: ' + JSON.stringify(users))
  // The private assistant composer keeps its draft and identity.
  if ((await composer.inputValue()) !== before) throw Error('hand-off changed the assistant composer draft')
  // Revoking drops the channel entirely.
  await page.getByTestId(`conv-todo-revoke-${issueId}`).click()
  if (await page.getByLabel('留言内容').count()) throw Error('note channel survived revocation')
  return `authorized hand-off read back from repository comments ${JSON.stringify(users)}; assistant composer untouched; revoke relocked the channel`
})

if (want('08-coexisting-todos-two-claims') && !convId) {
  results.push({ name: '08-coexisting-todos-two-claims', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('08-coexisting-todos-two-claims')) await record('08-coexisting-todos-two-claims', async (page) => {
  let res = await advance('unbound')
  if (!res.ok()) throw Error('fixture unbound failed: ' + res.status() + ' ' + (await res.text()))
  res = await advance('claim2')
  if (!res.ok()) throw Error('fixture claim2 failed: ' + res.status() + ' ' + (await res.text()))
  const f0 = await facts()
  if (!f0.issue?.question_id || !f0.issue2?.question_id) {
    throw Error(`expected two coexisting questions: issue=${f0.issue?.question_id} issue2=${f0.issue2?.question_id}`)
  }
  await page.reload()
  // Both tickets owe an answer at the same time. The second ticket is not
  // associated with this conversation, so its todo lives in 待我处理.
  await page.getByTestId('conversation-todos').waitFor()
  await page.getByRole('button', { name: '待我处理' }).click()
  const secondRow = page.getByTestId(`todo-row-example-${f0.issue2.id}`)
  await secondRow.waitFor()
  const rowText = await secondRow.textContent()
  if (!rowText.includes('导出PDF')) throw Error('second ticket row lost its title: ' + rowText)
  await page.getByRole('button', { name: '全部会话' }).click()
  await openConv()
  const issueId = f0.issue.id
  await page.getByLabel('需求讨论输入框').fill('样式由值班评审确认')
  await page.getByTestId('send-answer').click()
  await page.waitForFunction(() => !document.querySelector('[data-testid="decision-waiting"]'))
  const f1 = await facts()
  if (f1.issue?.question_id) throw Error('first question not cleared after the answer')
  if (!f1.issue2?.question_id) throw Error('the other ticket\'s coexisting todo was cleared by the first answer')
  if ((f1.issue2.user_comments ?? []).length !== 0) {
    throw Error('the answer leaked into the second ticket: ' + JSON.stringify(f1.issue2.user_comments))
  }
  return 'two claims owed answers at once; answering the first cleared only its own todo; the second stays pending with no leaked comment'
})

if (want('09-no-source-issue-record-and-quote') && !convId) {
  results.push({ name: '09-no-source-issue-record-and-quote', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('09-no-source-issue-record-and-quote')) await record('09-no-source-issue-record-and-quote', async (page) => {
  const unbound = (await facts()).issue2.id
  await page.reload()
  // Open the standalone ticket detail through the real 工单列表 entry. The
  // unbound issue holds the second claim's live question, so a concrete
  // record quote exists.
  await page.getByRole('button', { name: '工单列表' }).click()
  await page.getByText('导出PDF').first().waitFor()
  await page.getByText('导出PDF').first().click()
  const detail = page.getByRole('dialog', { name: /工单详情 example #/ })
  await detail.waitFor()
  // No source conversation: the record is still readable, and asking with
  // a quote goes to a new conversation (never to a bound original).
  const quoteLabel = await detail.getByTestId('ticket-quote-question').textContent()
  const quoteButton = detail.getByTestId('ticket-quote-question')
  await quoteButton.click()
  // The quote is confirmed by an explicit target choice in the detail.
  const askNew = detail.getByTestId('ticket-quote-ask-new')
  await askNew.waitFor()
  await askNew.click()
  // Source-less: askWithQuote('new') navigates to 新建需求 itself, and the
  // quote rides in the FIRST message of the new conversation.
  const chip = page.getByTestId('start-quote')
  await chip.waitFor()
  const chipText = await chip.textContent()
  if (!chipText.includes(unbound) || !chipText.includes('团队问题')) {
    throw Error('start quote lost the record identity: ' + chipText)
  }
  await page.getByLabel('需求描述').fill('请基于引用评估导出PDF')
  await page.keyboard.press('Control+Enter')
  await page.getByRole('button', { name: '确认建单' }).click()
  await page.getByLabel('需求讨论输入框').waitFor()
  const before = await facts()
  const quoteText = '请评估导出PDF 的优先级'
  await page.getByLabel('需求讨论输入框').fill(quoteText)
  await page.getByTestId('workspace').getByRole('button', { name: '发送' }).click()
  await page.getByTestId('workspace').getByText(quoteText).first().waitFor()
  const after = await facts()
  if (JSON.stringify(after.issue.user_comments) !== JSON.stringify(before.issue.user_comments)) {
    throw Error(`quoted ask leaked into the repository: ${JSON.stringify(after.issue.user_comments)}`)
  }
  return `unbound issue detail opened from 工单列表; start-quote chip (${quoteLabel?.trim()}) rode into the new conversation's first message; repo comments unchanged (${after.issue.user_comments.length})`
})

if (want('10-cross-project-switch') && !convId) {
  results.push({ name: '10-cross-project-switch', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
} else if (want('10-cross-project-switch')) await record('10-cross-project-switch', async (page) => {
  // Leave 'example' for the second project and come back: the conversation,
  // its draft and any pending todo must survive without cross-project mixing.
  await page.getByLabel('选择项目').selectOption({ label: 'other' })
  await page.getByText('请支持分页').first().waitFor({ state: 'hidden' }).catch(() => {})
  const otherComposer = page.getByLabel('需求描述')
  await otherComposer.waitFor()
  await otherComposer.fill('其他项目探针')
  await page.keyboard.press('Escape')
  await page.getByLabel('选择项目').selectOption({ label: 'example' })
  await openConv()
  const stale = await page.getByTestId('composer-quote').count()
  if (stale > 0) throw Error('a quote survived the cross-project switch')
  const f = await facts()
  if (!f.issue?.question_id === false && f.projects.length !== 2) throw Error('unexpected fixture projects: ' + JSON.stringify(f.projects))
  await page.getByText('每页多少条？').first().waitFor()
  return 'switched to project other and back; conversation, history and pending question intact, no cross-project quote'
})

if (want('12-archived-history-recovery-by-title')) await record('12-archived-history-recovery-by-title', async (page) => {
  // Standalone: this scenario never creates an issue. The fixture pre-seeds
  // a 91-day-old unbound conversation that the product's own startup sweep
  // archives; recovery goes through the stable list gestures only (open the
  // full list, search by the pre-archive title rule — the first user
  // message for an unbound conversation —, open the archived row). Finding
  // the row by its original title depends on the #953 navigation-side
  // title retention; before that lands this scenario fails by design.
  const before = await facts()
  await page.goto('/')
  const picker = page.getByLabel('选择项目')
  if (await picker.isVisible().catch(() => false)) {
    await picker.selectOption({ label: 'example' })
  }
  await page.getByRole('button', { name: '全部会话' }).click()
  await page.getByRole('searchbox').fill('登录页记住我')
  const result = page.locator('.cv-conversation-results').getByRole('button', { name: /登录页记住我/ }).first()
  await result.waitFor()
  const rowTitle = (await result.getAttribute('title')) ?? ''
  if (!rowTitle.includes('已归档')) throw Error('search result is not marked archived: ' + rowTitle)
  await result.click()
  // Reopening the archived conversation restores it; the pre-archive
  // history is visible again and the dialogue continues.
  const composer = page.getByLabel('需求讨论输入框')
  await composer.waitFor()
  await page.getByText('旧需求：登录页记住我（归档找回验收）').first().waitFor()
  const FOLLOW_UP = '追问归档：登录页记住我还有必要吗？'
  await composer.fill(FOLLOW_UP)
  await page.getByTestId('workspace').getByRole('button', { name: '发送' }).click()
  // The follow-up reaches the assistant conversation timeline (optimistic
  // render alone is never proof): the real POST success is confirmed by
  // reading the conversation back from the server — the appended user
  // message must be the last entry in the restored conversation's history.
  await page.getByTestId('workspace').getByText(FOLLOW_UP).first().waitFor()
  const convRes = await page.request.get(base + '/api/conversations/arch-legacy', { headers: AUTH })
  if (!convRes.ok()) throw Error('archived conversation read-back failed: ' + convRes.status())
  const conv = await convRes.json()
  const msgs = conv.messages ?? []
  const last = msgs[msgs.length - 1]
  if (!last || last.role !== 'user' || last.text !== FOLLOW_UP) {
    throw Error('server read-back lost the follow-up: last=' + JSON.stringify(last))
  }
  // ...and never lands in local Git: the user comments read back from the
  // repository facts are exactly as before (standalone: none at all).
  const after = await facts()
  const beforeUsers = before.issue?.user_comments ?? []
  const afterUsers = after.issue?.user_comments ?? []
  if (JSON.stringify(afterUsers) !== JSON.stringify(beforeUsers)) {
    throw Error(`archived follow-up changed repository comments: ${JSON.stringify(beforeUsers)} -> ${JSON.stringify(afterUsers)}`)
  }
  return `archived conversation found by title (${rowTitle.trim()}), reopened and continued; server read-back confirms the follow-up message; repository user comments unchanged (${afterUsers.length})`
})

// Narrow-screen acceptance runs in its own mobile viewport so the desktop
// layout above stays untouched.
{
  const narrow = await browser.newContext({
    baseURL: base,
    extraHTTPHeaders: AUTH,
    viewport: { width: 390, height: 844 },
    storageState: await context.storageState(),
  })
  const npage = await narrow.newPage()
  npage.setDefaultTimeout(15000)
  const nrecord = async (name, fn) => {
    const started = Date.now()
    try {
      const detail = await fn(npage)
      results.push({ name, status: 'pass', seconds: (Date.now() - started) / 1000, detail: detail ?? '' })
      await npage.screenshot({ path: join(outDir, name + '-pass.png'), fullPage: false })
    } catch (err) {
      failed++
      results.push({ name, status: 'fail', seconds: (Date.now() - started) / 1000, error: String(err).slice(0, 2000) })
      try { await npage.screenshot({ path: join(outDir, name + '-fail.png') }) } catch {}
    }
  }
  if (want('11-narrow-screen-list-and-composer') && !convId) {
    results.push({ name: '11-narrow-screen-list-and-composer', status: 'skipped', detail: 'entry conversation unavailable: scenario 01 failed or was not selected' })
  }
  if (want('11-narrow-screen-list-and-composer') && convId) await nrecord('11-narrow-screen-list-and-composer', async (npage) => {
    await npage.goto('/')
    // The picker can be collapsed behind the shell on a narrow viewport;
    // the conversation list itself must stay reachable.
    const picker = npage.getByLabel('选择项目')
    if (await picker.isVisible().catch(() => false)) {
      await picker.selectOption({ label: 'example' })
    }
    // The bound conversation stays reachable on a narrow screen and its
    // per-start groups can expand.
    const composer = npage.getByLabel('需求讨论输入框')
    if (!(await composer.isVisible().catch(() => false))) {
      // On a narrow viewport the list lives behind the navigation drawer.
      const burger = npage.getByRole('button', { name: '打开导航' })
      if (await burger.isVisible().catch(() => false)) {
        await burger.click()
        await npage.getByRole('button', { name: new RegExp('#' + convId + ' 分页导出') }).first().click()
        await npage.getByRole('button', { name: '关闭导航' }).click().catch(() => {})
      } else {
        await npage.getByRole('button', { name: new RegExp('#' + convId + ' 分页导出') }).first().click()
      }
    }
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
