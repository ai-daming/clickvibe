#!/usr/bin/env node
/* 需求会话实时动作流行为测试（无第三方依赖）：在受控 DOM / fetch / 时钟沙箱中
   执行 console.js 的真实源码，验证 #603 Web Console 两个入口（讨论消息与
   「开始开发」）的实时动作流契约：
   - 进行中：一行当前动作 + 可展开逐步记录，~2s 轮询刷新；
   - 终态：折叠留存，迟到轮询不覆盖，最终回复与表单恢复；
   - 失败退出：round failed、轮询连续失败、POST 失败均退出进行中态，不卡加载。
   运行：node apps/internal/connector/collaboration_test.mjs（CI 现有入口，
   引入本文件并执行；也可单独 node apps/internal/connector/roundstream_test.mjs） */
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { strict as assert } from 'node:assert';

const dir = path.dirname(fileURLToPath(import.meta.url));

function el(tag) {
  const listeners = {};
  const node = {
    tagName: tag, children: [], parent: null,
    className: '', disabled: false, style: {}, dataset: {}, listeners,
  };
  let text = '';
  Object.defineProperty(node, 'textContent', {
    get: () => text,
    set(v) { text = String(v ?? ''); node.children.length = 0; },
  });
  node.appendChild = (c) => { node.children.push(c); c.parent = node; return c; };
  node.insertBefore = (c) => { node.children.unshift(c); c.parent = node; return c; };
  node.addEventListener = (t, fn) => { (listeners[t] ||= []).push(fn); };
  node.click = () => (listeners.click || []).forEach((fn) => fn({ preventDefault() {}, target: node }));
  node.classList = {
    _s: new Set(),
    add(c) { this._s.add(c); },
    remove(c) { this._s.delete(c); },
    toggle(c, on) {
      if (on === undefined) { this._s.has(c) ? this._s.delete(c) : this._s.add(c); }
      else if (on) this._s.add(c); else this._s.delete(c);
      return this._s.has(c);
    },
    contains(c) { return this._s.has(c); },
  };
  node.setAttribute = (k, v) => { node.attrs ||= {}; node.attrs[k] = String(v); };
  node.getAttribute = (k) => (node.attrs || {})[k];
  node.remove = () => { if (node.parent) node.parent.children = node.parent.children.filter((x) => x !== node); };
  node.querySelectorAll = () => [];
  return node;
}

function makeDocument() {
  const registry = {};
  const doc = {
    hidden: false,
    listeners: {},
    getElementById(id) { return registry[id] ||= el('div'); },
    createElement(tag) { return el(tag.toLowerCase()); },
    createTextNode(t) { return { textContent: String(t), children: [] }; },
    addEventListener(t, fn) { (doc.listeners[t] ||= []).push(fn); },
    registry,
  };
  return doc;
}

function makeFetch() {
  const calls = [];
  function fetchMock(url, init) {
    init = init || {};
    const call = { url: String(url), init, settled: false };
    calls.push(call);
    return new Promise((resolve, reject) => {
      const once = (fn) => (...args) => { if (!call.settled) { call.settled = true; fn(...args); } };
      call.resolveJSON = once((status, data) => resolve({
        ok: status >= 200 && status < 300, status,
        json: async () => data,
      }));
      call.reject = once(reject);
    });
  }
  return { fetch: fetchMock, calls };
}

function makeClock() {
  let seq = 0, now = 0;
  const timers = new Map();
  return {
    setTimeout(fn, ms) { const id = ++seq; timers.set(id, { fn, at: now + (ms || 0) }); return id; },
    clearTimeout(id) { timers.delete(id); },
    advance(ms) {
      now += ms;
      [...timers.entries()].filter(([, t]) => t.at <= now)
        .forEach(([id, t]) => { timers.delete(id); t.fn(); });
    },
  };
}

function makeSandbox() {
  const doc = makeDocument();
  const f = makeFetch();
  const clock = makeClock();
  const window = { CV: {}, document: doc };
  let uuid = 0;
  const sandbox = {
    window, document: doc, CV: window.CV,
    fetch: f.fetch, FormData,
    setTimeout: clock.setTimeout, clearTimeout: clock.clearTimeout,
    crypto: { randomUUID: () => 'ref-' + (++uuid) }, // 确定性 client_ref 便于断言
  };
  vm.createContext(sandbox);
  vm.runInContext(readFileSync(path.join(dir, 'console.js'), 'utf8'), sandbox, { filename: 'console.js' });
  return { window, doc, fetcher: f, clock };
}

const settle = async () => { for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r)); };
const textOf = (n) => (n.children || []).reduce((s, c) => s + ' ' + textOf(c), n.textContent || '');
const walk = (n, out = []) => { out.push(n); (n.children || []).forEach((c) => walk(c, out)); return out; };
const callURL = (s, u) => s.fetcher.calls.filter((c) => c.url === u);

/* 打开需求会话标签页并选中会话 c1（真实 tab / 列表接线）。 */
async function openConv(initialRound) {
  const s = makeSandbox();
  s.doc.registry['tab-talk'].click();
  callURL(s, '/api/conversations')[0].resolveJSON(200, {
    conversations: [{ id: 'c1', project: 'proj', updated_at: '2026-12-21T00:00:00Z' }],
  });
  await settle();
  s.doc.registry['conv-list'].children[0].click();
  callURL(s, '/api/conversations/c1')[0].resolveJSON(200, {
    id: 'c1', project: 'proj',
    messages: [
      { role: 'user', text: '帮我看看登录问题' },
      { role: 'assistant', text: '这是最终回复' },
    ],
    round: initialRound,
  });
  await settle();
  return s;
}

const RUNNING = (extra) => ({
  state: 'running', seq: 3,
  events: [
    { seq: 1, phase: 'read', summary: '查看代码 apps/foo/main.go', at: '2026-12-21T00:00:01Z' },
    { seq: 2, phase: 'search', summary: '搜索 "login"', at: '2026-12-21T00:00:02Z' },
  ], ...(extra || {}),
});

const tests = [];
const test = (name, fn) => tests.push([name, fn]);

test('进行中：一行当前动作，展开可见全部逐步记录，摘要原样透传', async () => {
  const s = await openConv(RUNNING());
  const box = s.doc.registry['conv-round'];
  const t = textOf(box);
  assert.ok(t.includes('进行中'), 'running badge missing');
  assert.ok(t.includes('搜索 "login"'), 'latest action one-liner missing');
  assert.ok(t.includes('查看代码 apps/foo/main.go'), 'full record must keep earlier events');
  assert.ok(t.includes('展开进行中的动作'), 'expand toggle missing');
  const panel = walk(box).find((e) => String(e.className || '').includes('round'));
  assert.ok(String(panel.className).includes('round-running'), 'running panel class missing');
});

test('终态 done：折叠留存，不含错误', async () => {
  const s = await openConv({ state: 'done', seq: 3, events: RUNNING().events });
  const t = textOf(s.doc.registry['conv-round']);
  assert.ok(t.includes('已完成'), 'done badge missing');
  assert.ok(t.includes('已折叠留存'), 'folded retention line missing');
  assert.ok(!t.includes('失败'), 'done panel must not look failed');
  assert.ok(t.includes('展开本轮动作记录'), 'expand toggle for finished round missing');
});

test('终态 failed：失败徽标 + 单行诊断，退出进行中', async () => {
  const s = await openConv({ state: 'failed', seq: 3, error: 'Intake 执行失败（超时）', events: RUNNING().events });
  const box = s.doc.registry['conv-round'];
  const t = textOf(box);
  assert.ok(t.includes('失败'), 'failed badge missing');
  assert.ok(t.includes('Intake 执行失败（超时）'), 'error diagnosis missing');
  const err = walk(box).find((e) => String(e.className || '').includes('round-error'));
  assert.strictEqual(err.attrs.role, 'alert', 'error must be announced');
});

test('讨论入口：提交后立即轮询，running 更新一行，终态停轮询，POST 返回后恢复表单并渲染最终回复', async () => {
  const s = await openConv(null); // 初始无 round（向后兼容旧服务端）
  assert.strictEqual(textOf(s.doc.registry['conv-round']), '', 'no round object must render nothing');
  const form = s.doc.registry['talk-form'];
  s.doc.registry['talk-text'].value = '再看下缓存逻辑';
  s.doc.registry['talk-project'].value = 'proj';
  form.listeners.submit.forEach((fn) => fn({ preventDefault() {} }));
  await settle();
  const talkCall = callURL(s, '/api/conversations/talk')[0];
  assert.ok(talkCall, 'talk POST missing');
  assert.ok(s.doc.registry['talk-form'].inert, 'form must lock while round runs');

  // 提交后 ~300ms 第一次进度轮询（复用会话快照端点）
  s.clock.advance(400);
  await settle();
  let polls = callURL(s, '/api/conversations/c1');
  assert.ok(polls.length >= 2, 'progress poll must start right after submit');
  polls[polls.length - 1].resolveJSON(200, {
    id: 'c1', project: 'proj', messages: [], round: RUNNING(),
  });
  await settle();
  assert.ok(textOf(s.doc.registry['conv-round']).includes('搜索 "login"'),
    'running one-liner must update from poll');

  // 2s 后再次轮询：终态 done + 最终回复；此后不再轮询（迟到事件无从覆盖终态）
  s.clock.advance(2100);
  await settle();
  polls = callURL(s, '/api/conversations/c1');
  polls[polls.length - 1].resolveJSON(200, {
    id: 'c1', project: 'proj',
    messages: [
      { role: 'user', text: '再看下缓存逻辑' },
      { role: 'assistant', text: '最终人话回复：缓存问题在 LRU 配置' },
    ],
    round: { state: 'done', seq: 4, events: RUNNING().events },
  });
  await settle();
  const after = callURL(s, '/api/conversations/c1').length;
  s.clock.advance(6000);
  await settle();
  assert.strictEqual(callURL(s, '/api/conversations/c1').length, after,
    'terminal round must stop polling');

  // POST 返回（晚于终态轮询）→ 完整刷新、表单解锁、最终回复渲染
  talkCall.resolveJSON(200, { conversation_id: 'c1' });
  await settle();
  callURL(s, '/api/conversations/c1').slice(-1)[0].resolveJSON(200, {
    id: 'c1', project: 'proj',
    messages: [
      { role: 'user', text: '再看下缓存逻辑' },
      { role: 'assistant', text: '最终人话回复：缓存问题在 LRU 配置' },
    ],
    round: { state: 'done', seq: 4, events: RUNNING().events },
  });
  await settle();
  assert.ok(!s.doc.registry['talk-form'].inert, 'form must unlock after round completes');
  assert.ok(!s.doc.registry['talk-submit'].disabled, 'submit must be enabled again');
  const msgs = textOf(s.doc.registry['conv-messages']);
  assert.ok(msgs.includes('最终人话回复：缓存问题在 LRU 配置'), 'final reply missing');
  assert.ok(textOf(s.doc.registry['conv-round']).includes('已折叠留存'),
    'finished action stream must stay folded and retained');
});

test('讨论入口失败退出：POST 失败 → 错误横幅、表单解锁、轮询停止', async () => {
  const s = await openConv(null);
  const form = s.doc.registry['talk-form'];
  s.doc.registry['talk-text'].value = '再看看';
  s.doc.registry['talk-project'].value = 'proj';
  form.listeners.submit.forEach((fn) => fn({ preventDefault() {} }));
  await settle();
  const talkCall = callURL(s, '/api/conversations/talk')[0];
  s.clock.advance(400);
  await settle();
  assert.ok(callURL(s, '/api/conversations/c1').length >= 2, 'poll expected');
  talkCall.resolveJSON(500, { error: 'Intake 讨论服务不可用' });
  await settle();
  s.clock.advance(6000);
  await settle();
  const pollsBefore = callURL(s, '/api/conversations/c1').length;
  s.clock.advance(6000);
  await settle();
  assert.strictEqual(callURL(s, '/api/conversations/c1').length, pollsBefore,
    'watch must stop after POST failure');
  assert.ok(!s.doc.registry['talk-form'].inert, 'form must unlock on failure');
  assert.ok(textOf(s.doc.registry['talk-banner']).includes('Intake 讨论服务不可用'),
    'failure diagnosis missing');
});

test('流中断：连续轮询失败退出实时态并给出单行诊断；POST 成功仍可靠收尾', async () => {
  const s = await openConv(null);
  const form = s.doc.registry['talk-form'];
  s.doc.registry['talk-text'].value = 'hi';
  s.doc.registry['talk-project'].value = 'proj';
  form.listeners.submit.forEach((fn) => fn({ preventDefault() {} }));
  await settle();
  const talkCall = callURL(s, '/api/conversations/talk')[0];
  // 连续 3 次轮询失败
  for (let i = 0; i < 3; i++) {
    s.clock.advance(2500);
    await settle();
    callURL(s, '/api/conversations/c1').slice(-1)[0].reject(new Error('network down'));
    await settle();
  }
  assert.ok(textOf(s.doc.registry['talk-banner']).includes('进度暂不可用'),
    'stream-loss diagnosis missing');
  const pollsAfter = callURL(s, '/api/conversations/c1').length;
  s.clock.advance(6000);
  await settle();
  assert.strictEqual(callURL(s, '/api/conversations/c1').length, pollsAfter,
    'watch must stop after repeated failures');
  talkCall.resolveJSON(200, { conversation_id: 'c1' });
  await settle();
  callURL(s, '/api/conversations/c1').slice(-1)[0].resolveJSON(200, {
    id: 'c1', project: 'proj', messages: [{ role: 'assistant', text: '结果' }],
    round: { state: 'done', seq: 4, events: [] },
  });
  await settle();
  assert.ok(!s.doc.registry['talk-form'].inert, 'final result still delivered');
});

test('开始开发入口：点击后立即轮询，建单 POST 失败时退出进行中并恢复', async () => {
  const s = makeSandbox();
  s.doc.registry['tab-talk'].click();
  callURL(s, '/api/conversations')[0].resolveJSON(200, {
    conversations: [{ id: 'c1', project: 'proj', updated_at: '2026-12-21T00:00:00Z' }],
  });
  await settle();
  s.doc.registry['conv-list'].children[0].click();
  callURL(s, '/api/conversations/c1')[0].resolveJSON(200, {
    id: 'c1', project: 'proj', messages: [{ role: 'assistant', text: 'ok' }],
    dev_round: 'r9', round: null,
  });
  await settle();
  const btn = walk(s.doc.registry['conv-draftbox']).find((e) => e.textContent === '开始开发');
  assert.ok(btn, 'start button missing');
  btn.click();
  await settle();
  const startCall = callURL(s, '/api/conversations/start')[0];
  assert.ok(startCall, 'start POST missing');
  assert.strictEqual(JSON.parse(startCall.init.body).round, 'r9', 'start must carry dev_round');
  s.clock.advance(400);
  await settle();
  const poll = callURL(s, '/api/conversations/c1').slice(-1)[0];
  poll.resolveJSON(200, { id: 'c1', project: 'proj', messages: [], round: RUNNING({ events: [{ seq: 1, phase: 'create', summary: '整理契约并创建工单', at: '2026-12-21T00:01:00Z' }] }) });
  await settle();
  assert.ok(textOf(s.doc.registry['conv-round']).includes('整理契约并创建工单'),
    'start entry must show live action');
  startCall.resolveJSON(500, { error: '建单失败：重复工单冲突' });
  await settle();
  assert.ok(textOf(s.doc.registry['talk-banner']).includes('建单失败'), 'start failure diagnosis missing');
  const pollsAfter = callURL(s, '/api/conversations/c1').length;
  s.clock.advance(6000);
  await settle();
  assert.strictEqual(callURL(s, '/api/conversations/c1').length, pollsAfter,
    'watch must stop after start failure');
  // doStart 失败路径触发的恢复性 openConv：提供快照后表单恢复可用
  callURL(s, '/api/conversations/c1').slice(-1)[0].resolveJSON(200, {
    id: 'c1', project: 'proj', messages: [{ role: 'assistant', text: 'ok' }],
    dev_round: 'r9', round: null,
  });
  await settle();
  assert.ok(!s.doc.registry['talk-form'].inert, 'form must recover after start failure');
});

test('旧服务端兼容：快照无 round 字段时无动作流 UI、无额外轮询', async () => {
  const s = await openConv(undefined);
  assert.strictEqual(textOf(s.doc.registry['conv-round']), '');
  const talkCall = null;
  const pollsBefore = callURL(s, '/api/conversations/c1').length;
  s.clock.advance(6000);
  await settle();
  assert.strictEqual(callURL(s, '/api/conversations/c1').length, pollsBefore,
    'no watch polling without a round');
});

test('新会话首条消息：占位进行中态，提交随机 client_ref，按 round.ref 精确认领后切换按 id 轮询并渲染动作流', async () => {
  const s = makeSandbox();
  s.doc.registry['tab-talk'].click();
  callURL(s, '/api/conversations')[0].resolveJSON(200, { conversations: [] });
  await settle();
  const form = s.doc.registry['talk-form'];
  s.doc.getElementById('talk-text').value = '第一句话';
  s.doc.getElementById('talk-project').value = 'proj';
  form.listeners.submit.forEach((fn) => fn({ preventDefault() {} }));
  await settle();
  assert.ok(textOf(s.doc.registry['conv-round']).includes('进行中') &&
    textOf(s.doc.registry['conv-round']).includes('正在整理本轮动作…'),
    'pending placeholder missing');
  const talkCall = callURL(s, '/api/conversations/talk')[0];
  const talkBody = JSON.parse(talkCall.init.body);
  assert.strictEqual(talkBody.conversation_id, '',
    'first message must create the conversation server-side');
  assert.match(talkBody.client_ref, /^ref-\d+$/, 'first message must carry a random client_ref');
  // 列表轮询：先无匹配，再发现带同 ref 的新会话 c9 → 切换到按 id 轮询
  s.clock.advance(400);
  await settle();
  callURL(s, '/api/conversations').slice(-1)[0].resolveJSON(200, {
    conversations: [{ id: 'c1', project: 'proj', updated_at: '2026-12-21T00:00:00Z' }],
  });
  await settle();
  s.clock.advance(2100);
  await settle();
  const listCall2 = callURL(s, '/api/conversations').slice(-1)[0];
  listCall2.resolveJSON(200, {
    conversations: [{ id: 'c9', project: 'proj', updated_at: '2026-12-21T00:00:05Z', round: { state: 'running', seq: 1, ref: talkBody.client_ref, events: [] } }],
  });
  await settle();
  s.clock.advance(400);
  await settle();
  const convPoll = callURL(s, '/api/conversations/c9').slice(-1)[0];
  assert.ok(convPoll, 'must switch to per-id polling after discovery');
  convPoll.resolveJSON(200, {
    id: 'c9', project: 'proj',
    messages: [{ role: 'user', text: '第一句话' }],
    round: { state: 'running', seq: 1, ref: talkBody.client_ref, events: [{ seq: 1, phase: '查看代码', summary: '查看代码 main.go', at: '2026-12-21T00:00:06Z' }] },
  });
  await settle();
  assert.ok(textOf(s.doc.registry['conv-round']).includes('查看代码 main.go'),
    'live action must render after discovery');
  talkCall.resolveJSON(200, { conversation_id: 'c9' });
  await settle();
  callURL(s, '/api/conversations/c9').slice(-1)[0].resolveJSON(200, {
    id: 'c9', project: 'proj', messages: [{ role: 'user', text: '第一句话' }],
    round: { state: 'done', seq: 1, events: [] },
  });
  await settle();
  assert.ok(!s.doc.registry['talk-form'].inert, 'form must unlock');
});

test('同项目并发轮次：其他进行中会话不误认领，只匹配本轮 ref，不回退到按项目猜测', async () => {
  const s = makeSandbox();
  s.doc.registry['tab-talk'].click();
  callURL(s, '/api/conversations')[0].resolveJSON(200, { conversations: [] });
  await settle();
  const form = s.doc.registry['talk-form'];
  s.doc.getElementById('talk-text').value = '并发第一句';
  s.doc.getElementById('talk-project').value = 'proj';
  form.listeners.submit.forEach((fn) => fn({ preventDefault() {} }));
  await settle();
  const talkCall = callURL(s, '/api/conversations/talk')[0];
  const ref = JSON.parse(talkCall.init.body).client_ref;
  s.clock.advance(400);
  await settle();
  // 同项目另一会话正在 running（ref 不同），不得认领
  callURL(s, '/api/conversations').slice(-1)[0].resolveJSON(200, {
    conversations: [
      { id: 'other', project: 'proj', updated_at: '2026-12-21T00:00:09Z', round: { state: 'running', seq: 2, ref: 'ref-someone-else', events: [{ seq: 1, phase: '查看代码', summary: '别人的动作', at: '2026-12-21T00:00:09Z' }] } },
    ],
  });
  await settle();
  assert.ok(!textOf(s.doc.registry['conv-round']).includes('别人的动作'),
    'must not render another round\'s action');
  assert.strictEqual(callURL(s, '/api/conversations/other').length, 0,
    'must not poll the other conversation');
  s.clock.advance(2100);
  await settle();
  callURL(s, '/api/conversations').slice(-1)[0].resolveJSON(200, {
    conversations: [
      { id: 'other', project: 'proj', updated_at: '2026-12-21T00:00:11Z', round: { state: 'running', seq: 2, ref: 'ref-someone-else', events: [] } },
      { id: 'mine', project: 'proj', updated_at: '2026-12-21T00:00:12Z', round: { state: 'running', seq: 1, ref, events: [] } },
    ],
  });
  await settle();
  s.clock.advance(400);
  await settle();
  assert.ok(callURL(s, '/api/conversations/mine').length > 0, 'must claim own round by ref');
  assert.strictEqual(callURL(s, '/api/conversations/other').length, 0,
    'concurrent round must never be polled');
  callURL(s, '/api/conversations/mine').slice(-1)[0].resolveJSON(200, {
    id: 'mine', project: 'proj', messages: [],
    round: { state: 'running', seq: 1, ref, events: [{ seq: 1, phase: '整理需求', summary: '整理本轮需求', at: '2026-12-21T00:00:13Z' }] },
  });
  await settle();
  assert.ok(textOf(s.doc.registry['conv-round']).includes('整理本轮需求'),
    'own live action must render');
  talkCall.resolveJSON(200, { conversation_id: 'mine' });
  await settle();
  callURL(s, '/api/conversations/mine').slice(-1)[0].resolveJSON(200, {
    id: 'mine', project: 'proj', messages: [{ role: 'assistant', text: '结果' }],
    round: { state: 'done', seq: 1, events: [] },
  });
  await settle();
  assert.ok(!s.doc.registry['talk-form'].inert, 'form must unlock');
});

test('短轮次：首个列表轮询即发现已终的本轮（ref 匹配）→ 直接渲染终态并停轮询，等 POST 收尾', async () => {
  const s = makeSandbox();
  s.doc.registry['tab-talk'].click();
  callURL(s, '/api/conversations')[0].resolveJSON(200, { conversations: [] });
  await settle();
  const form = s.doc.registry['talk-form'];
  s.doc.getElementById('talk-text').value = '很快完成';
  s.doc.getElementById('talk-project').value = 'proj';
  form.listeners.submit.forEach((fn) => fn({ preventDefault() {} }));
  await settle();
  const talkCall = callURL(s, '/api/conversations/talk')[0];
  const ref = JSON.parse(talkCall.init.body).client_ref;
  s.clock.advance(400);
  await settle();
  callURL(s, '/api/conversations').slice(-1)[0].resolveJSON(200, {
    conversations: [
      { id: 'c9', project: 'proj', updated_at: '2026-12-21T00:00:05Z', round: { state: 'done', seq: 1, ref, events: [{ seq: 1, phase: '整理需求', summary: '整理本轮需求', at: '2026-12-21T00:00:04Z' }] } },
    ],
  });
  await settle();
  assert.ok(textOf(s.doc.registry['conv-round']).includes('已完成') &&
    textOf(s.doc.registry['conv-round']).includes('整理本轮需求'),
    'finished round must render directly');
  const pollsAfter = callURL(s, '/api/conversations').length;
  s.clock.advance(6000);
  await settle();
  assert.strictEqual(callURL(s, '/api/conversations').length, pollsAfter,
    'finished round must stop list polling');
  talkCall.resolveJSON(200, { conversation_id: 'c9' });
  await settle();
  callURL(s, '/api/conversations/c9').slice(-1)[0].resolveJSON(200, {
    id: 'c9', project: 'proj', messages: [{ role: 'assistant', text: '结果' }],
    round: { state: 'done', seq: 1, ref, events: [] },
  });
  await settle();
  assert.ok(!s.doc.registry['talk-form'].inert, 'form must unlock');
});

/* 已由 collaboration_test.mjs（CI 现有入口）引入执行；直接运行本文件亦可。 */
export async function run() {
  for (const [name, fn] of tests) {
    await fn();
    console.log('ok -', name);
  }
  console.log(`${tests.length} tests passed`);
}
if (process.argv[1] && fileURLToPath(import.meta.url) === path.resolve(process.argv[1])) {
  await run();
}
