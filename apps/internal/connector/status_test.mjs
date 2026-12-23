#!/usr/bin/env node
/* 运行态前端行为测试（无第三方依赖）：在受控 DOM / fetch / 时钟沙箱中执行
   console.js 与 status.js 的真实源码，验证只读 GET /api/status 契约、
   顶部汇总统计、失败清理（不泄露响应原文）与可见性生命周期。
   运行：node apps/internal/connector/status_test.mjs */
import { readFileSync } from 'node:fs';
import { spawnSync } from 'node:child_process';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { strict as assert } from 'node:assert';

const dir = path.dirname(fileURLToPath(import.meta.url));

/* ---- 最小 DOM 桩：textContent 赋值按真实语义清空子节点 ---- */
function el(tag) {
  const listeners = {};
  const node = {
    tagName: tag, children: [], parent: null,
    className: '', disabled: false, style: {}, dataset: {}, listeners,
    inert: false,
    get parentElement() { return node.parent || node; },
    get isConnected() { return true; },
    get lastElementChild() { return node.children[node.children.length - 1] || node; },
    setAttribute() {},
    scrollIntoView() {},
    content: { querySelector: () => el('textarea'), cloneNode: () => el('div') },
  };
  let text = '';
  Object.defineProperty(node, 'textContent', {
    get: () => text,
    set(v) { text = String(v ?? ''); node.children.length = 0; },
  });
  node.appendChild = (c) => { node.children.push(c); c.parent = node; return c; };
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

/* ---- fetch 桩：测试逐个驱动响应；abort 按真实 fetch 语义拒绝 ---- */
const abortError = () => new DOMException('The operation was aborted.', 'AbortError');
function makeFetch() {
  const calls = [];
  function fetchMock(url, init) {
    init = init || {};
    const call = { url: String(url), init, settled: false, jsonRead: false };
    calls.push(call);
    return new Promise((resolve, reject) => {
      const once = (fn) => (...args) => { if (!call.settled) { call.settled = true; fn(...args); } };
      call.resolveJSON = once((status, data) => resolve({
        ok: status >= 200 && status < 300, status,
        json: async () => { call.jsonRead = true; return data; },
      }));
      call.resolveBadJSON = once((status) => resolve({
        ok: status >= 200 && status < 300, status,
        json: async () => { call.jsonRead = true; throw new SyntaxError('Unexpected end of JSON input'); },
      }));
      call.hangBodyJSON = once((status) => resolve({
        ok: status >= 200 && status < 300, status,
        json: () => {
          call.jsonRead = true;
          return new Promise((resolve2, reject2) => {
            const sig = init.signal;
            if (sig && sig.aborted) reject2(abortError());
            else if (sig) sig.addEventListener('abort', () => reject2(abortError()));
          });
        },
      }));
      call.reject = once(reject);
      const sig = init.signal;
      if (sig) {
        if (sig.aborted) call.reject(abortError());
        else sig.addEventListener('abort', () => call.reject(abortError()));
      }
    });
  }
  return { fetch: fetchMock, calls };
}

/* ---- 可控时钟：超时与自动刷新用 advance 确定性触发 ---- */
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

/* 在同一上下文里依次执行 console.js 与 status.js 的真实源码。 */
function makeSandbox() {
  const doc = makeDocument();
  const f = makeFetch();
  const clock = makeClock();
  const window = { CV: {}, document: doc };
  const sandbox = {
    window, document: doc, CV: window.CV,
    fetch: f.fetch,
    setTimeout: clock.setTimeout, clearTimeout: clock.clearTimeout,
    AbortController, DOMException,
  };
  vm.createContext(sandbox);
  vm.runInContext(readFileSync(path.join(dir, 'console.js'), 'utf8'), sandbox, { filename: 'console.js' });
  vm.runInContext(readFileSync(path.join(dir, 'snapshot.js'), 'utf8'), sandbox, { filename: 'snapshot.js' });
  vm.runInContext(readFileSync(path.join(dir, 'status.js'), 'utf8'), sandbox, { filename: 'status.js' });
  return { window, doc, sandbox, fetcher: f, clock };
}

const settle = async () => { for (let i = 0; i < 4; i++) await new Promise((r) => setImmediate(r)); };
const textOf = (n) => (n.children || []).reduce((s, c) => s + ' ' + textOf(c), n.textContent || '');
const walk = (n, out = []) => { out.push(n); (n.children || []).forEach((c) => walk(c, out)); return out; };
const fireVisibility = (s) => (s.doc.listeners.visibilitychange || []).forEach((fn) => fn());

/* 契约冻结的完整样例：Runner 容量/活跃/在线、Team、项目队列与渠道。 */
const SAMPLE = {
  runners: [
    { id: 'runner-a', name: 'mac', capacity: 2, active: 1, version: 'dev',
      started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z', online: true },
    { id: 'runner-b', capacity: 1, active: 1, version: 'v1.2.3',
      started_at: '2026-12-19T00:00:00Z', last_seen: '2026-12-20T00:04:00Z', online: false },
  ],
  teams: [{ project: 'foo', issue: '12', runner_id: 'runner-a', runner_name: 'mac', ttl_seconds: 60, waiting: true, started: true }],
  projects: [{
    name: 'foo', kind: 'local', base: 'main', manual: false, require_spec: false,
    queue: [
      { issue: '12', stage: 'wait', drifts: 1, note: '等待前序候选' },
      { issue: '13', stage: 'publish', drifts: 0 },
    ],
    queue_error: false,
  }],
  channels: {
    intake: { state: 'disabled' },
    feishu: { state: 'connected', at: '2026-12-20T00:00:00Z' },
  },
};

const statusCalls = (f) => f.calls.filter((c) => c.url === '/api/status');

/* 激活「运行态」标签（走 console.js 的真实 tab 接线）并返回沙箱。 */
async function openStatus(initial) {
  const s = makeSandbox();
  s.doc.registry['tab-status'].click();
  assert.strictEqual(statusCalls(s.fetcher).length, 1, 'opening the tab must issue exactly one request');
  statusCalls(s.fetcher)[0].resolveJSON(200, initial ?? SAMPLE);
  await settle();
  return s;
}

const tests = [];
const test = (name, fn) => tests.push([name, fn]);

test('读取契约：独立 fetch 只读 GET /api/status，no-store，共享 api 不加 cache', async () => {
  const s = await openStatus();
  const call = statusCalls(s.fetcher)[0];
  assert.strictEqual(call.init.method, 'GET');
  assert.strictEqual(call.init.body, undefined);
  assert.strictEqual(call.init.cache, 'no-store');
  assert.strictEqual(call.init.credentials, 'same-origin');
  const probe = s.window.CV.api('/api/probe');
  s.fetcher.calls.find((c) => c.url === '/api/probe').resolveJSON(200, {});
  await settle();
  assert.ok(!('cache' in s.fetcher.calls.find((c) => c.url === '/api/probe').init),
    'shared api must not gain a cache option');
});

test('渲染全部契约字段：容量、失联、Team、队列顺序与连续失败、中文开关、渠道', async () => {
  const s = await openStatus();
  const t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('在线 Runner 1 台 · 失联 1 台 · 运行中 1 / 2（可再领 1 单）'), 'summary line missing');
  assert.ok(t.includes('runner-a') && t.includes('在线') && t.includes('版本：dev'));
  assert.ok(t.includes('活跃 / 容量：1 / 2') && t.includes('剩余容量：1'));
  assert.ok(t.includes('启动时间：') && t.includes('最近上报：'));
  assert.ok(t.includes('runner-b') && t.includes('失联') && t.includes('超过失联阈值未上报'));
  const cards = walk(s.doc.registry['status-body'], [])
    .filter((e) => String(e.className || '').split(' ').includes('runner'));
  const offline = cards.find((c) => textOf(c).includes('runner-b'));
  assert.ok(offline, 'offline runner card missing');
  const mac = cards.find((c) => c.className === 'runner' && textOf(c).includes('runner-a'));
  assert.ok(textOf(mac).includes('mac') && textOf(mac).includes('foo · #12'));
  assert.ok(!textOf(offline).includes('foo · #12'), 'Team must appear only under its issuing Runner');
  assert.ok(String(offline.className).includes('offline'), 'offline card needs offline class');
  assert.ok(!textOf(offline).includes('剩余容量'), 'offline runner must not show remaining capacity');
  assert.ok(t.includes('foo · #12') && t.includes('已启动') && t.includes('等待答复'));
  assert.ok(t.includes('租约心跳') && t.includes('剩余 60 秒（续期即刷新）'), 'lease heartbeat line missing');
  assert.ok(!t.includes('剩余 TTL'), 'raw TTL must not be shown');
  assert.ok(t.includes('当前运行尚未上报运行状态'), 'empty snapshot placeholder missing');
  assert.ok(t.includes('类型：local') && t.includes('目标分支：main'));
  assert.ok(t.includes('人工审批：否') && t.includes('要求实施说明：否'));
  assert.ok(t.includes('第 1 位') && t.includes('#12') && t.includes('排队等待'));
  assert.ok(t.includes('连续失败 1 次') && t.includes('说明：等待前序候选'));
  assert.ok(t.includes('第 2 位') && t.includes('#13') && t.includes('发布中') && t.includes('连续失败 0 次'));
  assert.ok(t.includes('Intake 讨论服务') && t.includes('未启用'));
  assert.ok(t.includes('飞书') && t.includes('长连接已连接') && t.includes('最近状态时间：'));
  assert.ok(!t.includes('飞书 Webhook'), 'feishu row label must be exactly 飞书');
  assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
  assert.ok(s.doc.registry['status-meta'].textContent.includes('更新于'));
});

test('汇总行：多台在线按活跃合计与逐台剩余相加，超容量与混合场景正确，失联完全排除', async () => {
  const multi = {
    runners: [
      { id: 'r-a', capacity: 2, active: 1, version: 'dev',
        started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z', online: true },
      { id: 'r-b', capacity: 3, active: 3, version: 'v1',
        started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z', online: true },
      { id: 'r-c', capacity: 1, active: 4, version: 'v2',
        started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z', online: true },
      { id: 'r-d', capacity: 5, active: 1, version: 'v3',
        started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z', online: false },
    ], teams: [], projects: [],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
  };
  const s = await openStatus(multi);
  const t = textOf(s.doc.registry['status-body']);
  // 活跃合计 1+3+4=8 与下方卡片口径一致；可再领逐台 max(0,容-活)=1+0+0=1，
  // 超容量节点不虚增其它节点的可再领数；失联 r-d 完全排除。
  assert.ok(t.includes('在线 Runner 3 台 · 失联 1 台 · 运行中 8 / 6（可再领 1 单）'),
    'run=active total 8, spare=sum(max(0,cap-active))=1, got: ' + t);
  const over = walk(s.doc.registry['status-body'], [])
    .find((e) => String(e.className || '').split(' ').includes('runner') && textOf(e).includes('r-c'));
  assert.ok(over && textOf(over).includes('剩余容量：0'), 'over-capacity must count as 0 remaining');
  // 多 Runner 混合：超容量与有余量并存，可再领只累加有余量的节点。
  const mixed = JSON.parse(JSON.stringify(multi));
  mixed.runners = [
    { id: 'r-x', capacity: 1, active: 3, version: 'v1',
      started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z', online: true },
    { id: 'r-y', capacity: 4, active: 1, version: 'v1',
      started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z', online: true },
  ];
  const s2 = await openStatus(mixed);
  assert.ok(textOf(s2.doc.registry['status-body'])
    .includes('在线 Runner 2 台 · 失联 0 台 · 运行中 4 / 5（可再领 3 单）'),
    'mixed over/under capacity must sum per runner, got: ' + textOf(s2.doc.registry['status-body']));
});

test('渠道：Intake 标明最近调用，飞书标签固定且 connected/webhook 分别呈现', async () => {
  const s = makeSandbox();
  const up = JSON.parse(JSON.stringify(SAMPLE));
  up.channels.intake = { state: 'ok', at: '2026-12-20T01:00:00Z' };
  s.doc.registry['tab-status'].click();
  statusCalls(s.fetcher)[0].resolveJSON(200, up);
  await settle();
  const t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('Intake 讨论服务') && t.includes('正常') && t.includes('最近调用：'),
    'intake must show its latest call time');
  assert.ok(t.includes('长连接已连接') && !t.includes('飞书 Webhook'),
    'connected must read 长连接已连接 under the fixed 飞书 label');
  const label = walk(s.doc.registry['status-body'], [])
    .find((e) => String(e.className || '') === 'r-name' && textOf(e) === '飞书');
  assert.ok(label, 'feishu row label must be exactly 飞书');
  const again = JSON.parse(JSON.stringify(up));
  again.channels.feishu = { state: 'webhook' };
  s.doc.registry['status-refresh'].click();
  statusCalls(s.fetcher)[1].resolveJSON(200, again);
  await settle();
  const t2 = textOf(s.doc.registry['status-body']);
  assert.ok(t2.includes('Webhook') && !t2.includes('长连接'),
    'webhook state must be presented as Webhook');
});

test('Runner 失联不标成未启用，渠道禁用不标成失联', async () => {
  const s = await openStatus();
  const nodes = walk(s.doc.registry['status-body'], []);
  const runnerCard = nodes.find((e) => String(e.className || '').split(' ').includes('runner')
    && textOf(e).includes('runner-b'));
  assert.ok(runnerCard, 'offline runner card missing');
  assert.ok(!textOf(runnerCard).includes('未启用'), 'offline runner must not be labelled 未启用');
  const intakeRow = nodes.find((e) => textOf(e) === 'Intake 讨论服务').parent;
  assert.ok(textOf(intakeRow).includes('未启用'));
  assert.ok(!textOf(intakeRow).includes('失联'), 'disabled channel must not be labelled 失联');
});

test('合并队列等待：正常托管 CI 展示检查中、已查询次数、本地时间与脱敏原因', async () => {
  const next = '2026-12-22T09:50:03+08:00';
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.projects[0].queue = [{
    issue: '678', stage: 'checks', drifts: 0, note: '等待托管 CI 结果',
    wait: { kind: 'checks', fault: false, count: 2, next, reason: '必需检查 “apps” 尚未上报或仍在运行' },
  }];
  const s = await openStatus(d);
  const bodyNode = s.doc.registry['status-body'];
  const t = textOf(bodyNode);
  assert.ok(t.includes('#678'), 'issue missing');
  assert.ok(t.includes('检查中'), 'normal CI wait must render as 检查中');
  assert.ok(!t.includes('发布中'), 'normal CI wait must not be labelled 发布中');
  assert.ok(!t.includes('外部故障') && !t.includes('等待外部重试'),
    'normal CI wait must not read as an external fault: ' + t);
  assert.ok(t.includes('等待 CI 完成：已查询 2 次 · 下次查询：' + new Date(next).toLocaleString()),
    'normal CI wait query line missing: ' + t);
  assert.ok(!t.includes('复检'), 'normal CI wait must not read as a re-run: ' + t);
  assert.ok(t.includes('原因：必需检查 “apps” 尚未上报或仍在运行'), 'reason missing: ' + t);
  assert.ok(!t.includes(next), 'raw ISO timestamp must not be shown; local time expected');
  const row = walk(bodyNode, []).find((e) => String(e.className || '') === 'q-row');
  assert.ok(row, 'queue row missing');
  assert.ok(walk(row, []).some((e) => String(e.className || '').includes('stage-checks')
    && e.textContent === '检查中'), 'checks badge missing');
  const waitNode = walk(row, []).find((e) => String(e.className || '').includes('q-wait'));
  assert.ok(waitNode && String(waitNode.className).includes('q-wait-ci'), 'CI wait detail class missing');
  assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
});

test('合并队列等待：外部故障自动重试展示原阶段、步骤、次数、本地时间与原因', async () => {
  const next = '2026-12-22T10:20:20Z';
  const labelByStage = { publish: '发布中', checks: '检查中', verify: '验证中' };
  const cases = [
    { kind: 'merge', fault: true, stage: 'publish', label: '合入' },
    { kind: 'checks', fault: true, stage: 'checks', label: '托管 CI 检查' },
    { kind: 'model', fault: false, stage: 'verify', label: '模型服务' },
    { kind: 'close', fault: true, stage: 'publish', label: '关闭工单' },
  ];
  for (const c of cases) {
    const d = JSON.parse(JSON.stringify(SAMPLE));
    d.projects[0].queue = [{
      issue: '680', stage: c.stage, drifts: 0, note: '等待外部故障自动重试',
      wait: { kind: c.kind, fault: c.fault, count: 3, next, reason: 'gh: HTTP 429: rate limit exceeded' },
    }];
    const s = await openStatus(d);
    const bodyNode = s.doc.registry['status-body'];
    const t = textOf(bodyNode);
    assert.ok(t.includes('外部故障自动重试'), c.kind + ' must read as external fault retry: ' + t);
    assert.ok(t.includes('步骤：' + c.label), c.kind + ' step label missing: ' + t);
    assert.ok(t.includes('第 3 次重试'), c.kind + ' retry count missing: ' + t);
    assert.ok(t.includes('下次重试：' + new Date(next).toLocaleString()),
      c.kind + ' local next time missing: ' + t);
    assert.ok(t.includes('原因：gh: HTTP 429: rate limit exceeded'), c.kind + ' reason missing: ' + t);
    assert.ok(!t.includes('正常等待托管 CI'), c.kind + ' fault must not render as normal CI wait');
    assert.ok(!t.includes('等待外部重试'), c.kind + ' must not use the vague old wording');
    const row = walk(bodyNode, []).find((e) => String(e.className || '') === 'q-row');
    assert.ok(row && walk(row, []).some((e) => String(e.className || '').includes('stage-' + c.stage)
      && e.textContent === labelByStage[c.stage]), c.kind + ' must keep its original stage badge');
    const waitNode = walk(row, []).find((e) => String(e.className || '').includes('q-wait'));
    assert.ok(waitNode && String(waitNode.className).includes('q-wait-fault'),
      c.kind + ' fault wait detail class missing');
    assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
  }
});

test('合并队列无等待：旧版响应缺少 wait 字段时保持既有阶段徽章与说明', async () => {
  const s = await openStatus();
  const t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('排队等待') && t.includes('说明：等待前序候选'));
  assert.ok(t.includes('发布中') && t.includes('#13'));
  assert.ok(!t.includes('下次查询') && !t.includes('下次重试') && !t.includes('外部故障自动重试'),
    'legacy response without wait must not show wait details: ' + t);
  assert.ok(!t.includes('复检'), 'legacy response must not invent old wait copy: ' + t);
  assert.ok(!walk(s.doc.registry['status-body'], [])
    .some((e) => String(e.className || '').includes('q-wait')), 'no wait detail nodes expected');
  assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
});

test('可选 wait 合法边界：缺省/空 reason、RFC3339 小数秒与偏移均可正常渲染', async () => {
  for (const wait of [
    { kind: 'checks', fault: false, count: 1, next: '2026-12-22T09:50:03.123456789Z' },
    { kind: 'publish', fault: true, count: 6, next: '2026-12-22T09:50:03+08:00', reason: '' },
    { kind: 'close', fault: true, count: 2, next: '2026-12-22T09:50:03.500Z', reason: 'gh: 关闭回执待核对' },
  ]) {
    const d = JSON.parse(JSON.stringify(SAMPLE));
    d.projects[0].queue = [{ issue: '14', stage: 'publish', drifts: 0, wait }];
    const s = await openStatus(d);
    const t = textOf(s.doc.registry['status-body']);
    assert.ok(t.includes('#14'), 'queue entry missing: ' + t);
    if (!wait.reason) assert.ok(!t.includes('原因：'), 'empty reason must be omitted: ' + t);
    if (wait.reason) assert.ok(t.includes('原因：' + wait.reason), 'reason missing: ' + t);
    assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
  }
});

test('畸形 wait 字段：拒绝渲染并清空旧快照、显示错误横幅与重试按钮', async () => {
  const next = '2026-12-22T09:50:03Z';
  const bads = [
    ['wait 为 null', (q) => { q.wait = null; }],
    ['wait 为字符串', (q) => { q.wait = 'checks'; }],
    ['wait 为数组', (q) => { q.wait = []; }],
    ['wait 缺少 kind', (q) => { q.wait = { fault: false, count: 1, next }; }],
    ['未知 wait.kind', (q) => { q.wait = { kind: 'deploy', fault: false, count: 1, next }; }],
    ['toString wait.kind', (q) => { q.wait = { kind: 'toString', fault: false, count: 1, next }; }],
    ['fault 非布尔', (q) => { q.wait = { kind: 'checks', fault: 'false', count: 1, next }; }],
    ['缺少 fault', (q) => { q.wait = { kind: 'checks', count: 1, next }; }],
    ['count 为 0', (q) => { q.wait = { kind: 'checks', fault: false, count: 0, next }; }],
    ['count 为负数', (q) => { q.wait = { kind: 'checks', fault: false, count: -1, next }; }],
    ['count 为小数', (q) => { q.wait = { kind: 'checks', fault: false, count: 1.5, next }; }],
    ['count 为字符串', (q) => { q.wait = { kind: 'checks', fault: false, count: '2', next }; }],
    ['next 无效', (q) => { q.wait = { kind: 'checks', fault: false, count: 1, next: 'not-a-date' }; }],
    ['next 缺时区', (q) => { q.wait = { kind: 'checks', fault: false, count: 1, next: '2026-12-22T09:50:03' }; }],
    ['next 非法日历', (q) => { q.wait = { kind: 'checks', fault: false, count: 1, next: '2026-02-30T09:50:03Z' }; }],
    ['next 非法时区', (q) => { q.wait = { kind: 'checks', fault: false, count: 1, next: '2026-12-22T09:50:03+25:00' }; }],
    ['next 为数字', (q) => { q.wait = { kind: 'checks', fault: false, count: 1, next: 123 }; }],
    ['reason 非字符串', (q) => { q.wait = { kind: 'checks', fault: false, count: 1, next, reason: 42 }; }],
    ['reason 为 null', (q) => { q.wait = { kind: 'checks', fault: false, count: 1, next, reason: null }; }],
  ];
  for (const [name, mutate] of bads) {
    const s = await openStatus();
    const bad = JSON.parse(JSON.stringify(SAMPLE));
    mutate(bad.projects[0].queue[1]);
    s.doc.registry['status-refresh'].click();
    statusCalls(s.fetcher)[1].resolveJSON(200, bad);
    await settle();
    assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '', name + ' must clear the snapshot');
    const banner = s.doc.registry['status-banner'];
    assert.ok(String(banner.className).includes('error'), name + ' must raise the error banner');
    assert.ok(textOf(banner).includes('格式异常'), name + ' must report malformed data, got: ' + textOf(banner));
    assert.ok(walk(banner, []).some((e) => e.tagName === 'button' && e.textContent === '重试'),
      name + ' must provide the retry entry');
    assert.ok(!s.doc.registry['status-meta'].textContent.includes('更新于'),
      name + ' must clear the stale updated-at');
  }
});

test('HTTP 失败：清空旧快照、固定文案加数字码、重试，绝不泄露服务端原文', async () => {
  for (const [status, payload, secret] of [
    [503, { error: 'private-data-must-not-appear' }, 'private-data-must-not-appear'],
    [500, { unexpected: 'RAW-INTERNAL-DETAIL' }, 'RAW-INTERNAL-DETAIL'],
  ]) {
    const s = await openStatus();
    s.doc.registry['status-refresh'].click();
    statusCalls(s.fetcher)[1].resolveJSON(status, payload);
    await settle();
    assert.strictEqual(statusCalls(s.fetcher)[1].jsonRead, false,
      'non-2xx body must not be parsed');
    assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '', 'old snapshot must be cleared');
    const banner = s.doc.registry['status-banner'];
    assert.ok(String(banner.className).includes('error'), 'failure must raise the error banner');
    const t = textOf(banner);
    assert.ok(t.includes('HTTP ' + status), 'fixed message with numeric status, got: ' + t);
    assert.ok(!t.includes(secret), 'must never leak the raw payload');
    assert.ok(walk(banner, []).some((e) => e.tagName === 'button' && e.textContent === '重试'),
      'failure must provide a retry button');
    assert.ok(!s.doc.registry['status-meta'].textContent.includes('更新于'), 'stale updated-at must go');
  }
});

test('200 但 JSON 解析失败也清空旧快照并报格式异常', async () => {
  const s = await openStatus();
  s.doc.registry['status-refresh'].click();
  statusCalls(s.fetcher)[1].resolveBadJSON(200);
  await settle();
  assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '');
  assert.ok(String(s.doc.registry['status-banner'].className).includes('error'));
  assert.ok(textOf(s.doc.registry['status-banner']).includes('格式异常'));
});

test('非 2xx 不解析响应体：body 非法 JSON 仍只显示固定 HTTP 提示', async () => {
  const s = await openStatus();
  s.doc.registry['status-refresh'].click();
  statusCalls(s.fetcher)[1].resolveBadJSON(502);
  await settle();
  assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '');
  const banner = s.doc.registry['status-banner'];
  assert.ok(String(banner.className).includes('error'));
  assert.ok(textOf(banner).includes('HTTP 502'), 'fixed HTTP message, got: ' + textOf(banner));
  assert.ok(!textOf(banner).includes('格式异常'), 'non-2xx must not be reported as malformed data');
  assert.strictEqual(statusCalls(s.fetcher)[1].jsonRead, false, 'response body must stay unread');
});

test('超时发生在读 body：同样提示响应超时而非格式异常', async () => {
  const s = await openStatus();
  s.doc.registry['status-refresh'].click();
  statusCalls(s.fetcher)[1].hangBodyJSON(200);
  s.clock.advance(11000); // 响应头已到、body 悬挂，快进触发 abort
  await settle();
  assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '', 'timeout must clear the snapshot');
  const banner = s.doc.registry['status-banner'];
  assert.ok(String(banner.className).includes('error'));
  assert.ok(textOf(banner).includes('响应超时'), 'body-read timeout must say so, got: ' + textOf(banner));
  assert.ok(!textOf(banner).includes('格式异常'), 'must not be mislabelled as malformed data');
});

test('畸形嵌套字段：负数、小数、数组、toString、未知枚举与无效日期都清除旧数据', async () => {
  const bads = [
    ['负数容量', (d) => { d.runners[0].capacity = -1; }],
    ['小数容量', (d) => { d.runners[0].capacity = 1.5; }],
    ['负数连续失败', (d) => { d.projects[0].queue[0].drifts = -2; }],
    ['无效日期', (d) => { d.runners[0].last_seen = 'not-a-date'; }],
    ['无效渠道时间', (d) => { d.channels.feishu.at = 'nope'; }],
    ['toString 阶段', (d) => { d.projects[0].queue[0].stage = 'toString'; }],
    ['toString 渠道状态', (d) => { d.channels.intake.state = 'toString'; }],
    ['数组阶段', (d) => { d.projects[0].queue[0].stage = ['wait']; }],
    ['数组渠道状态', (d) => { d.channels.intake.state = ['ok']; }],
    ['未知阶段', (d) => { d.projects[0].queue[0].stage = 'deploy'; }],
    ['未知渠道状态', (d) => { d.channels.intake.state = 'offline'; }],
    ['嵌套类型不符', (d) => { d.teams[0].ttl_seconds = '60'; }],
  ];
  for (const [name, mutate] of bads) {
    const s = await openStatus();
    const bad = JSON.parse(JSON.stringify(SAMPLE));
    mutate(bad);
    s.doc.registry['status-refresh'].click();
    statusCalls(s.fetcher)[1].resolveJSON(200, bad);
    await settle();
    assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '', name + ' must clear the snapshot');
    assert.ok(String(s.doc.registry['status-banner'].className).includes('error'), name + ' must error');
    assert.ok(textOf(s.doc.registry['status-banner']).includes('格式异常'));
  }
});

test('超时：从成功快照触发，清空旧快照并提示响应超时', async () => {
  const s = await openStatus();
  s.doc.registry['status-refresh'].click();
  s.clock.advance(11000); // 请求悬挂，快进触发 abort
  await settle();
  assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '', 'timeout must clear the snapshot');
  const banner = s.doc.registry['status-banner'];
  assert.ok(String(banner.className).includes('error'));
  assert.ok(textOf(banner).includes('响应超时'));
  assert.ok(walk(banner, []).some((e) => e.tagName === 'button' && e.textContent === '重试'));
});

test('重试恢复：失败后点击重试重新拉取并渲染，横幅清除', async () => {
  const s = await openStatus();
  s.doc.registry['status-refresh'].click();
  statusCalls(s.fetcher)[1].resolveJSON(503, {});
  await settle();
  assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '', 'precondition: failed state');
  const retry = walk(s.doc.registry['status-banner'], [])
    .find((e) => e.tagName === 'button' && e.textContent === '重试');
  assert.ok(retry, 'retry button missing');
  retry.click();
  assert.strictEqual(statusCalls(s.fetcher).length, 3, 'retry must issue a fresh request');
  statusCalls(s.fetcher)[2].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['status-body']).includes('runner-a'));
  assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
  assert.ok(s.doc.registry['status-meta'].textContent.includes('更新于'));
});

test('晚到响应作废：连点刷新后旧响应不得覆盖新快照，也无幽灵错误', async () => {
  const s = makeSandbox();
  s.doc.registry['tab-status'].click(); // 请求 1（悬挂，随后被中止）
  s.doc.registry['status-refresh'].click(); // 请求 2（新计票）
  const calls = statusCalls(s.fetcher);
  assert.strictEqual(calls.length, 2);
  calls[1].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['status-body']).includes('runner-a'));
  calls[0].resolveJSON(200, SAMPLE); // 迟到（已被中止，应为无操作）
  await settle();
  assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty', 'no phantom error');
  assert.ok(textOf(s.doc.registry['status-body']).includes('runner-a'));
});

test('切走标签页：停止定时与在途请求、不再唤醒、切回立即刷新', async () => {
  const s = await openStatus();
  s.doc.registry['tab-items'].click(); // setStatusActive(false) → 停止
  await settle();
  s.clock.advance(30000);
  assert.strictEqual(statusCalls(s.fetcher).length, 1,
    'background must not wake up the status view');
  s.doc.registry['tab-status'].click(); // 切回 → 立即刷新
  assert.strictEqual(statusCalls(s.fetcher).length, 2, 'returning must refresh immediately');
  statusCalls(s.fetcher)[1].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['status-body']).includes('runner-a'));
});

test('浏览器隐藏：中止在途请求、停止轮询；恢复可见立即刷新且旧响应不渲染', async () => {
  const s = await openStatus();
  s.doc.registry['status-refresh'].click(); // 在途请求
  s.doc.hidden = true;
  fireVisibility(s);
  await settle();
  assert.ok(statusCalls(s.fetcher)[1].settled, 'in-flight request must be aborted on hide');
  assert.ok(!String(s.doc.registry['status-banner'].className).includes('error'), 'no phantom error');
  s.clock.advance(30000);
  assert.strictEqual(statusCalls(s.fetcher).length, 2, 'hidden must not poll');
  s.doc.hidden = false;
  fireVisibility(s);
  await settle();
  assert.strictEqual(statusCalls(s.fetcher).length, 3, 'becoming visible must refresh immediately');
  statusCalls(s.fetcher)[2].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['status-body']).includes('runner-a'));
  assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
});

test('自动刷新：成功后按周期再次拉取', async () => {
  const s = await openStatus();
  s.clock.advance(10000);
  await settle();
  assert.strictEqual(statusCalls(s.fetcher).length, 2, 'auto refresh must poll again');
  statusCalls(s.fetcher)[1].resolveJSON(200, SAMPLE);
  await settle();
  s.clock.advance(10000);
  await settle();
  assert.strictEqual(statusCalls(s.fetcher).length, 3, 'polling must continue');
});

test('空快照：数组为空给出空态文案与 0 汇总且不报错', async () => {
  const empty = {
    runners: [], teams: [], projects: [],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
  };
  const s = await openStatus(empty);
  const t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('暂无 Runner 上报') && t.includes('当前没有活跃 Team。') && t.includes('暂无项目。'));
  assert.ok(t.includes('在线 Runner 0 台 · 失联 0 台 · 运行中 0 / 0（可再领 0 单）'));
  assert.strictEqual(s.doc.registry['status-banner'].className, 'banner empty');
});

test('queue_error：队列不可用给明确提示且不渲染队列行', async () => {
  const bad = JSON.parse(JSON.stringify(SAMPLE));
  bad.projects[0].name = 'bar';
  bad.projects[0].queue = [{ issue: '99', stage: 'wait', drifts: 2 }];
  bad.projects[0].queue_error = true;
  bad.teams = [];
  const s = await openStatus(bad);
  const t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('bar') && t.includes('合并队列暂不可用'));
  assert.ok(!t.includes('#99'), 'unavailable queue must not render rows');
});

test('XSS 安全：不可信字段只按文本渲染，不产生元素、不执行', async () => {
  const evil = JSON.parse(JSON.stringify(SAMPLE));
  evil.runners[0].id = '<img src=x onerror=window.__pwned=1>';
  evil.projects[0].name = '<script>window.__pwned=1</script>';
  evil.projects[0].queue[0].note = '"><svg onload=window.__pwned=1>';
  evil.teams = [];
  const s = await openStatus(evil);
  const tags = walk(s.doc.registry['status-body'], []).map((e) => e.tagName);
  for (const dangerous of ['img', 'script', 'svg']) {
    assert.ok(!tags.includes(dangerous), 'must never create <' + dangerous + '> from data');
  }
  assert.ok(textOf(s.doc.registry['status-body']).includes('<img src=x onerror=window.__pwned=1>'),
    'data must stay visible as plain text');
  assert.strictEqual(s.window.__pwned, undefined);
});

test('Team 标题与空/缺失/合法/非法快照：标题可选、空态提示、非法快照仅限本卡', async () => {
  const snap = {
    used_seconds: 12, limit_seconds: 600, paused: false, watchdog_seconds: 90, rotate_bytes: 0,
    members: [{ id: 'lead', role: 'lead', state: 'running', elapsed_seconds: 12,
      idle_seconds: 0, context_bytes: 100, rotations: 0, tool_active: false }],
  };
  const mkTeam = (mutate) => {
    const d = JSON.parse(JSON.stringify(SAMPLE));
    d.teams = [
      { project: 'foo', issue: '12', ttl_seconds: 60, waiting: false, started: true },
      { project: 'bar', issue: '13', ttl_seconds: 30, waiting: false, started: true },
    ];
    if (mutate) mutate(d.teams[0]);
    return d;
  };
  const teamCard = (s, project) => walk(s.doc.registry['status-body'], [])
    .find((e) => e.className === 'team' && textOf(e).includes(project));
  // 标题可选：存在即展示；非字符串按缺失处理；旧响应缺字段照常渲染。
  const withTitle = mkTeam((tm) => { tm.title = 'feat: demo'; });
  let s = await openStatus(withTitle);
  let t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('feat: demo'), 'team title missing');
  assert.ok(t.includes('当前运行尚未上报运行状态（刚启动或旧版进程运行中）。'), 'empty placeholder missing');
  s = await openStatus(mkTeam((tm) => { tm.title = 42; }));
  assert.ok(!textOf(s.doc.registry['status-body']).includes('42'),
    'non-string title must be treated as missing');
  assert.strictEqual(String(s.doc.registry['status-banner'].className), 'banner empty',
    'non-string title must not fail the page');
  s = await openStatus();
  assert.ok(textOf(s.doc.registry['status-body']).includes('foo · #12'),
    'missing title field (legacy server) must not break rendering');
  // 合法快照照常渲染，不再留白。
  const withSnap = mkTeam((tm) => { tm.snapshot = snap; tm.title = 'feat: snap'; });
  s = await openStatus(withSnap);
  t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('已运行 / 时长上限：12 秒 / 10 分钟') && t.includes('无进展自动中止上限：1 分钟'), 'valid snapshot must render');
  assert.ok(t.includes('lead') && t.includes('本轮耗时：12 秒'));
  assert.ok(!textOf(teamCard(s, 'foo')).includes('当前运行尚未上报运行状态'),
    'no placeholder on the card when snapshot exists');
  // null 与缺失同样视为尚未上报。
  const withNull = mkTeam((tm) => { tm.snapshot = null; });
  s = await openStatus(withNull);
  assert.ok(teamCard(s, 'foo') && textOf(teamCard(s, 'foo')).includes('当前运行尚未上报运行状态'),
    'null snapshot must show the not-reported placeholder');
  // 非法快照（含类型错误）：严格拒绝该快照内容，但只在本卡占位，
  // 其它卡片照常渲染，整页不报错。
  for (const [name, mutate] of [
    ['非法快照字段', (tm) => { tm.snapshot = snap; tm.snapshot.used_seconds = -1; }],
    ['快照类型错误', (tm) => { tm.snapshot = 'snap'; }],
    ['快照成员畸形', (tm) => { tm.snapshot = { used_seconds: 1, limit_seconds: 2, paused: false,
      watchdog_seconds: 0, rotate_bytes: 0, members: [{ id: 'x' }] }; }],
  ]) {
    const bad = mkTeam(mutate);
    s = await openStatus(bad);
    assert.strictEqual(String(s.doc.registry['status-banner'].className), 'banner empty',
      name + ' must not raise a page error');
    const card = teamCard(s, 'foo');
    assert.ok(card && textOf(card).includes('运行状态内容异常，已拒绝展示。'),
      name + ' must show the illegal-snapshot placeholder, got: ' + (card && textOf(card)));
    const other = teamCard(s, 'bar');
    assert.ok(other && textOf(other).includes('当前运行尚未上报运行状态'),
      name + ' must not affect other team cards');
    assert.ok(textOf(s.doc.registry['status-body']).includes('runner-a'),
      name + ' must not break runner cards');
    t = textOf(card);
    assert.ok(!t.includes('本轮耗时') && !t.includes('-1'),
      name + ' must not render any snapshot content');
  }
});

test('阻塞态原因行：CI 查询/旧存储复检与外部故障重试的真实 detail 都原样呈现，不用占位语', () => {
  const s = makeSandbox();
  // Server 新版 waitLine 不再内嵌时钟时间；时间走结构化 wait_next。
  const ci = '正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行';
  const legacyCI = '正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 2 次复检）：必需检查 “apps” 尚未上报或仍在运行';
  const fault = '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 3 次）：gh: HTTP 429: rate limit exceeded';
  for (const [detail, marker] of [[ci, '已查询 2 次'], [legacyCI, '第 2 次复检'], [fault, '第 3 次']]) {
    const line = s.window.CV.stallLine({ status: 'blocked', detail });
    assert.ok(line && line.includes(marker), 'blocked card must show the persisted wait line: ' + line);
    assert.ok(!/\d{4}-\d{2}-\d{2}/.test(line), 'detail must pass through verbatim, never rewritten: ' + line);
  }
  assert.strictEqual(s.window.CV.stallLine({ status: 'blocked', detail: ci.slice(0, 100) + ' '.repeat(80) + ci.slice(100) }),
    s.window.CV.stallLine({ status: 'blocked', detail: ci.replace(/\s+/g, ' ') }),
    'whitespace in the wait line collapses for one console line');
});

test('wait_next 显式展示：列表/依赖图与详情一致区分重试与查询，缺字段平稳回退', () => {
  const s = makeSandbox();
  const CV = s.window.CV;
  const local = new Date('2026-12-22T06:05:09Z').toLocaleString('zh-CN', { hour12: false });
  const fault = { status: 'blocked', wait_kind: 'remote', wait_next: '2026-12-22T06:05:09Z',
    detail: '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：HTTP 503' };
  const ciWait = { status: 'blocked', wait_kind: 'checks', wait_next: '2026-12-22T06:05:09Z',
    detail: '正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 1 次）：必需检查尚未上报' };
  // 列表/依赖图共用的 stallLine：有 wait_next 时显式追加本地时间口径。
  const faultLine = CV.stallLine(fault);
  assert.ok(faultLine.includes('下次重试：' + local), 'list/depgraph line must carry the explicit next retry in local time: ' + faultLine);
  assert.ok(!/\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/.test(faultLine), 'no bare server time alongside the local one: ' + faultLine);
  assert.ok(CV.stallLine(ciWait).includes('下次查询：' + local), 'checks waits must say 下次查询, not 重试: ' + CV.stallLine(ciWait));
  assert.ok(!CV.stallLine(ciWait).includes('复检'), 'checks waits must not read as a re-run: ' + CV.stallLine(ciWait));
  // 旧数据缺 wait_next：只透出 detail 原文，绝不报错、绝不本地猜时间。
  const legacy = { status: 'blocked', wait_kind: 'remote',
    detail: '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：HTTP 503' };
  assert.strictEqual(CV.stallLine(legacy), legacy.detail);
  assert.strictEqual(CV.waitNextText({ status: 'blocked', wait_kind: 'remote' }), '');
  assert.strictEqual(CV.waitNextText({ status: 'blocked', wait_kind: 'remote', wait_next: 'not-a-time' }), '');
});

test('实际列表与详情路径：卡片与详情面板同时呈现本地下次重试，detail 原样透出', async () => {
  const s = makeSandbox();
  const CV = s.window.CV;
  const it = { project: 'p', status: 'blocked', wait_kind: 'remote', wait_next: '2026-12-22T06:05:09Z',
    detail: '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：HTTP 503',
    pr: {}, issue: { id: '672', title: 't', url: 'https://example.test/672' } };
  s.doc.registry['items-project'].value = '';
  const p = s.sandbox.loadItems();
  s.fetcher.calls.filter((c) => c.url.startsWith('/api/items?'))
    .forEach((c) => c.resolveJSON(200, { items: [it] }));
  await p;
  await settle();
  const listEl = s.doc.registry['items-list'];
  const card = (listEl.children || [])[0];
  assert.ok(card, 'the list card must render');
  const t = textOf(card);
  const local = new Date('2026-12-22T06:05:09Z').toLocaleString('zh-CN', { hour12: false });
  assert.ok(t.includes('下次重试：' + local), 'list card must show the next retry in local time: ' + t);
  assert.ok(!/\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/.test(t), 'list card must not carry a bare server time: ' + t);
  // 详情路径：点开卡片，详情面板里 detail 原样、时间单独成行。
  card.click();
  await settle();
  const d = textOf(s.doc.registry['item-detail']);
  assert.ok(d.includes('状态说明：' + it.detail), 'detail panel shows the stored detail verbatim: ' + d);
  assert.ok(d.includes('下次重试：' + local), 'detail panel must show the local next retry: ' + d);
});

test('自动等待与真正受阻的区分：wait_kind 徽标不渲染为受阻', () => {
  const s = makeSandbox();
  const CV = s.window.CV;
  const auto = { status: 'blocked', wait_kind: 'remote', wait_next: '2026-12-22T06:05:09Z',
    detail: '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：HTTP 503' };
  // 徽标口径：自动退避不再是"受阻"，真正受阻（无 wait_kind）与暂停保持人工口径。
  assert.ok(CV.autoWait(auto), 'blocked with wait_kind must be recognized as an automatic wait');
  assert.ok(!CV.autoWait({ status: 'blocked', detail: '当前受阻。' }), 'blocked without wait_kind is a true block');
  assert.ok(!CV.autoWait({ status: 'paused', wait_kind: 'remote' }), 'paused is a human hold, never an automatic wait');
  assert.ok(!CV.autoWait(null) && !CV.autoWait({ status: 'blocked' }), 'missing fields degrade to false');
  // 时间：无法解析或缺失时返回空串，绝不报错、绝不本地猜测。
  assert.strictEqual(CV.waitNextText(auto), new Date('2026-12-22T06:05:09Z').toLocaleString('zh-CN', { hour12: false }));
  assert.strictEqual(CV.waitNextLabel(auto), '下次重试');
  assert.strictEqual(CV.waitNextLabel({ wait_kind: 'checks' }), '下次查询');
});

test('下次重试时间按客户端本地时区渲染：UTC 服务器时间在东八区客户端呈现为本地时间', () => {
  // 子进程固定 TZ=Asia/Shanghai 复跑同一沙箱（CV_TZ_PROBE=1 只跑探针），
  // 验证换算而非同时区回显：东八区客户端看到 14:05:09，不再出现 UTC 的 06:05。
  const r = spawnSync(process.execPath, [fileURLToPath(import.meta.url)], {
    env: { ...process.env, TZ: 'Asia/Shanghai', CV_TZ_PROBE: '1' }, encoding: 'utf8',
  });
  assert.strictEqual(r.status, 0, 'TZ probe failed: ' + r.stderr);
  assert.ok(r.stdout.includes('probe-ok'));
});

if (process.env.CV_TZ_PROBE) {
  const s = makeSandbox();
  const CV = s.window.CV;
  const it = { status: 'blocked', wait_kind: 'remote', wait_next: '2026-12-22T06:05:09Z',
    detail: '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：HTTP 503' };
  const t = CV.waitNextText(it);
  assert.ok(t.includes('2026/12/22 14:05:09'), 'local tz rendering, got: ' + t);
  assert.ok(!t.includes('06:05:09'), 'UTC clock must not leak: ' + t);
  const line = CV.stallLine(it);
  assert.ok(line.includes('下次重试：2026/12/22 14:05:09'), 'stall line renders the next retry in the client tz: ' + line);
  // 长诊断：供应商专用的超长英文报错截短 detail，但完整保留本地时间后缀。
  const longDiag = '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：github list comments: gh: No server is currently available to service your request. Sorry about that. Please try resubmitting your request and contact us if the problem persists. (HTTP 503)';
  const longIt = { ...it, detail: longDiag };
  const longLine = CV.stallLine(longIt);
  assert.ok(longLine.length <= 161, 'long diagnostic stays within the display bound: ' + longLine.length);
  assert.ok(longLine.endsWith('下次重试：2026/12/22 14:05:09'), 'long diagnostic must not truncate the next-retry suffix: ' + longLine);
  assert.ok(!longLine.includes('06:05:09'), 'UTC clock must not leak even with a long diagnostic: ' + longLine);
  console.log('probe-ok');
  process.exit(0);
}

test('needs_input 顶部原因行：具体卡点原因直接呈现，缺失 detail 时平稳回退到固定提示', () => {
  const s = makeSandbox();
  const ask = 'needs_input: 需要确认发布范围：仅内网环境或含公网环境？';
  const line = s.window.CV.stallLine({ status: 'needs_input', detail: ask });
  assert.ok(line && line.includes('发布范围'), 'needs_input card must show the concrete reason: ' + line);
  const long = 'x'.repeat(200);
  const clipped = s.window.CV.stallLine({ status: 'needs_input', detail: long });
  assert.ok(clipped.length <= 161 && clipped.endsWith('…'), 'long reason stays bounded with a safe truncation');
  for (const it of [{ status: 'needs_input' }, { status: 'needs_input', detail: '   ' }]) {
    const fallback = s.window.CV.stallLine(it);
    assert.strictEqual(fallback, '等待你答复，请点开工单处理',
      'a Detail-less needs_input card falls back to the fixed prompt, never a blank');
  }
});

test('审计留证：完整状态、待补缺口与无法保全简明展示，未路由不虚构范围', async () => {
  // 旧版服务端缺少字段：保持既有渲染，不出现审计区。
  let s = await openStatus();
  let t = textOf(s.doc.registry['status-body']);
  assert.ok(!t.includes('审计留证'), 'legacy response without audit_preservation must not render audit section');

  // 完整状态。
  let d = JSON.parse(JSON.stringify(SAMPLE));
  d.audit_preservation = { pending: 0, complete: true };
  s = await openStatus(d);
  t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('审计留证') && t.includes('审计留证完整'), 'complete audit status missing: ' + t);
  assert.ok(!t.includes('审计待补') && !t.includes('审计无法保全'), 'complete status must not show gaps: ' + t);
  assert.strictEqual(String(s.doc.registry['status-banner'].className), 'banner empty');

  // 待补缺口：计数、最多列出 20 条的服务端窗口与截断提示。
  d = JSON.parse(JSON.stringify(SAMPLE));
  d.audit_preservation = {
    pending: 3, complete: false, truncated: true,
    gaps: [
      { scope: 'demo#12', event_id: 'evt-1', preserved_at: '2026-12-20T00:00:00Z', reason: '归档目录暂不可写' },
      { scope: '*', event_id: 'evt-2', at: '2026-12-20T00:01:00Z', reason: '未路由事实待补' },
    ],
  };
  s = await openStatus(d);
  t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('审计待补 3 条') && t.includes('不重做外部动作'), 'pending count/copy missing: ' + t);
  assert.ok(t.includes('demo#12') && t.includes('evt-1') && t.includes('归档目录暂不可写'));
  assert.ok(t.includes('保全时间：' + new Date('2026-12-20T00:00:00Z').toLocaleString()),
    'preserved time must render in local time: ' + t);
  assert.ok(t.includes('未路由（*）') && t.includes('evt-2') && t.includes('未路由事实待补'));
  assert.ok(t.includes('仅列出前 2 条'), 'truncated notice missing: ' + t);
  assert.ok(!t.includes('审计留证完整') && !t.includes('审计无法保全'), 'pending only must not claim complete/unpreserved');
  assert.ok(!t.includes('demo#evt-2') && !t.includes('demo · #evt-2'),
    'unrouted gap must never invent a project or issue: ' + t);

  // 无法保全与状态读取异常：明确提示重启无法重建。
  d = JSON.parse(JSON.stringify(SAMPLE));
  d.audit_preservation = {
    pending: 0, complete: false, unpreserved: 2,
    last_unpreserved: { scope: '*', event_id: 'evt-u', at: '2026-12-20T00:02:00Z', reason: '归档与保全均失败' },
    diagnostic: '保全目录不可读',
  };
  s = await openStatus(d);
  t = textOf(s.doc.registry['status-body']);
  assert.ok(t.includes('审计无法保全 2 条') && t.includes('进程重启后无法重建'), 'unpreserved status missing: ' + t);
  assert.ok(t.includes('evt-u') && t.includes('未路由（*）') && t.includes('原因：归档与保全均失败'));
  assert.ok(t.includes('审计保全状态异常：保全目录不可读'), 'diagnostic missing: ' + t);
  assert.ok(!t.includes('审计留证完整') && !t.includes('审计待补'), 'unpreserved only must not claim complete/pending');
  assert.strictEqual(String(s.doc.registry['status-banner'].className), 'banner empty');
});

test('审计留证 XSS：不可信缺口字段只按文本渲染，不产生元素', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.audit_preservation = {
    pending: 1, complete: false,
    gaps: [{ scope: '<script>window.__pwned=1</script>', event_id: '<img src=x onerror=window.__pwned=1>',
      preserved_at: '2026-12-20T00:00:00Z', reason: '"><svg onload=window.__pwned=1>' }],
  };
  const s = await openStatus(d);
  const tags = walk(s.doc.registry['status-body'], []).map((e) => e.tagName);
  for (const dangerous of ['img', 'script', 'svg']) {
    assert.ok(!tags.includes(dangerous), 'audit gap must never create <' + dangerous + '>');
  }
  assert.ok(textOf(s.doc.registry['status-body']).includes('<script>window.__pwned=1</script>'),
    'audit gap text must stay visible as plain text');
  assert.strictEqual(s.window.__pwned, undefined);
});

test('畸形 audit_preservation：拒绝整份响应并清除旧快照，显示固定错误文案', async () => {
  const goodGap = { scope: 'demo#1', event_id: 'evt-1', preserved_at: '2026-12-20T00:00:00Z', reason: '待补' };
  const bads = [
    ['null', (d) => { d.audit_preservation = null; }],
    ['数组', (d) => { d.audit_preservation = []; }],
    ['字符串', (d) => { d.audit_preservation = 'ok'; }],
    ['缺少 pending', (d) => { d.audit_preservation = { complete: true }; }],
    ['负数 pending', (d) => { d.audit_preservation = { pending: -1, complete: false }; }],
    ['小数 pending', (d) => { d.audit_preservation = { pending: 1.5, complete: false }; }],
    ['pending 非数字', (d) => { d.audit_preservation = { pending: '0', complete: true }; }],
    ['缺少 complete', (d) => { d.audit_preservation = { pending: 0 }; }],
    ['complete 非布尔', (d) => { d.audit_preservation = { pending: 0, complete: 'true' }; }],
    ['gaps 非数组', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: {} }; }],
    ['gap 为 null', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [null] }; }],
    ['gap 缺少 scope', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ reason: 'x' }] }; }],
    ['gap 缺少 reason', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ scope: '*' }] }; }],
    ['gap event_id 非字符串', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ ...goodGap, event_id: 42 }] }; }],
    ['gap preserved_at 无效', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ ...goodGap, preserved_at: 'nope' }] }; }],
    ['gap at 无效', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ scope: '*', at: 42, reason: 'x' }] }; }],
    ['truncated 非布尔', (d) => { d.audit_preservation = { pending: 1, complete: false, truncated: 'true' }; }],
    ['unpreserved 负数', (d) => { d.audit_preservation = { pending: 0, complete: false, unpreserved: -1 }; }],
    ['unpreserved 非数字', (d) => { d.audit_preservation = { pending: 0, complete: false, unpreserved: '1' }; }],
    ['last_unpreserved 为 null', (d) => { d.audit_preservation = { pending: 0, complete: false, last_unpreserved: null }; }],
    ['last_unpreserved 缺少 reason', (d) => { d.audit_preservation = { pending: 0, complete: false, last_unpreserved: { scope: '*', at: '2026-12-20T00:00:00Z' } }; }],
    ['diagnostic 非字符串', (d) => { d.audit_preservation = { pending: 0, complete: false, diagnostic: 42 }; }],
  ];
  for (const [name, mutate] of bads) {
    const s = await openStatus();
    const bad = JSON.parse(JSON.stringify(SAMPLE));
    mutate(bad);
    s.doc.registry['status-refresh'].click();
    statusCalls(s.fetcher)[1].resolveJSON(200, bad);
    await settle();
    assert.strictEqual(textOf(s.doc.registry['status-body']).trim(), '', name + ' must clear the snapshot');
    const banner = s.doc.registry['status-banner'];
    assert.ok(String(banner.className).includes('error'), name + ' must raise the error banner');
    assert.ok(textOf(banner).includes('格式异常'), name + ' must report malformed data: ' + textOf(banner));
    assert.ok(!textOf(banner).includes('demo#1') && !textOf(banner).includes('待补'),
      name + ' must not echo malformed audit payload into the fixed error');
  }
});

(async () => {
  let failed = 0;
  for (const [name, fn] of tests) {
    try { await fn(); console.log('ok   -', name); } catch (e) {
      failed++;
      console.error('FAIL -', name);
      console.error('       ', e && e.message);
    }
  }
  if (failed) { console.error('\n' + failed + ' test(s) failed'); process.exit(1); }
  console.log('\nall ' + tests.length + ' tests passed');
})();

test('按 Runner ID 分组同名节点，心跳缺失时仍保留 Team 归属', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.runners[1].name = 'mac';
  d.teams.push(
    { project: 'foo', issue: '13', stage: '独立审查中', runner_id: 'runner-b', runner_name: 'mac', ttl_seconds: 20, started: true, waiting: false },
    { project: 'bar', issue: '14', runner_id: 'runner-c', runner_name: 'ubuntu', ttl_seconds: 10, started: false, waiting: false },
    { project: 'bar', issue: '15', ttl_seconds: 9, started: true, waiting: false }
  );
  const s = await openStatus(d);
  const cards = walk(s.doc.registry['status-body']).filter((e) => String(e.className || '').split(' ').includes('runner')).map(textOf);
  assert.equal(cards.length, 4);
  assert.ok(cards[0].includes('#12') && !cards[0].includes('#13'));
  assert.ok(cards[1].includes('#13') && cards[1].includes('失联') && cards[1].includes('独立审查中'));
  assert.ok(cards[2].includes('ubuntu') && cards[2].includes('暂无心跳') && cards[2].includes('#14'));
  assert.ok(cards[3].includes('未记录 Runner') && cards[3].includes('#15'));
});
