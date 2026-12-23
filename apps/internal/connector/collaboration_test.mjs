#!/usr/bin/env node
/* 协作视图前端行为测试（无第三方依赖）：在受控 DOM / fetch / 时钟 / SSE 沙箱
   中执行 console.js、snapshot.js、collaboration.js 与 status.js 的真实源码。
   覆盖：mount 闭包生命周期（current.dispose 单一卸载入口）、项目切换与刷新
   的真实同步卸载（经 console.js 真实 tab / loadItems 接线）、隐藏时挂载不发
   请求、停止后旧超时不误杀新请求、连接状态独立成行（建连中 / 已连接 / 降级
   回退，跨 GET 失败与重试保留）、SSE 更新联动与突发合并、无效包不喂静默
   看门狗、旧 SSE 保存 handler 强制回放、切标签与隐藏时的连接与定时器清理、
   同单刷新保留展开状态、可选运行快照（protocol/snapshot.go 冻结契约）与
   最新事件的渲染、看门狗余量只由 running 且非 tool_active 样本验证、未知
   角色/状态不读对象原型、全局运行态与单工单协作复用同一快照渲染、
   日志页组合查询与提交条件快照（列表与 NDJSON 导出同条件，无效条件
   由服务端裁决，查询开始即清空旧列表并隐藏旧导出）、顶层 recap 复盘
   指标（完整 / 缺失 / 负数与非安全整数 / 损坏 / 旧报告一律明确未知，
   零显示 0，毫秒耗时适合人读）。
   运行：node apps/internal/connector/collaboration_test.mjs */
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { strict as assert } from 'node:assert';
import { run as runRoundStream } from './roundstream_test.mjs';
import { run as runBoardReads } from './board_test.mjs';

const dir = path.dirname(fileURLToPath(import.meta.url));

/* ---- DOM 桩：支持父子链、isConnected、dataset、details/toggle、事件 ---- */
function cloneNode(node) {
  if (!node.tagName) return { textContent: String(node.textContent), children: [], parent: null };
  const c = el(node.tagName);
  c.className = node.className;
  (node.children || []).forEach((ch) => c.appendChild(cloneNode(ch)));
  return c;
}

function el(tag) {
  const listeners = {};
  const node = {
    tagName: tag, children: [], parent: null, listeners,
    className: '', disabled: false, style: {}, dataset: {}, open: false, title: '', value: '', href: '',
  };
  let text = '';
  Object.defineProperty(node, 'textContent', {
    get: () => text,
    set(v) { text = String(v ?? ''); node.children.length = 0; },
  });
  Object.defineProperty(node, 'firstChild', { get: () => node.children[0] || null });
  Object.defineProperty(node, 'lastChild', { get: () => node.children[node.children.length - 1] || null });
  Object.defineProperty(node, 'firstElementChild', { get: () => node.children[0] || null });
  Object.defineProperty(node, 'lastElementChild', { get: () => node.children[node.children.length - 1] || null });
  Object.defineProperty(node, 'parentElement', { get: () => node.parent });
  Object.defineProperty(node, 'isConnected', {
    get() { let p = node; while (p.parent) p = p.parent; return !!p.isRoot; },
  });
  node.appendChild = (c) => { node.children.push(c); c.parent = node; return c; };
  node.removeChild = (c) => {
    const i = node.children.indexOf(c);
    if (i >= 0) node.children.splice(i, 1);
    c.parent = null;
    return c;
  };
  node.remove = () => { if (node.parent) node.parent.removeChild(node); };
  node.replaceWith = (n) => {
    if (!node.parent) return;
    const i = node.parent.children.indexOf(node);
    node.parent.children[i] = n;
    n.parent = node.parent;
    node.parent = null;
  };
  node.addEventListener = (t, fn) => { (listeners[t] ||= []).push(fn); };
  const attributes = new Map();
  node.setAttribute = (name, value) => attributes.set(name, String(value));
  node.getAttribute = (name) => attributes.get(name) ?? null;
  node.removeEventListener = (t, fn) => {
    const arr = listeners[t] || [];
    const i = arr.indexOf(fn);
    if (i >= 0) arr.splice(i, 1);
  };
  node.fire = (t, ev) => (listeners[t] || []).forEach((fn) => fn(ev || { preventDefault() {}, target: node }));
  node.click = () => node.fire('click');
  node.scrollIntoView = () => {};
  node.cloneNode = (deep) => (deep ? cloneNode(node) : el(node.tagName));
  node.querySelector = (sel) => {
    const t = sel.toLowerCase();
    const out = [];
    (function walkNode(n) { (n.children || []).forEach((c) => { if (c.tagName === t) out.push(c); walkNode(c); }); })(node);
    return out[0] || null;
  };
  node.querySelectorAll = (sel) => {
    const out = [];
    const t = sel.toLowerCase();
    (function walkNode(n) { (n.children || []).forEach((c) => { if (c.tagName === t) out.push(c); walkNode(c); }); })(node);
    return out;
  };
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
    body: el('body'),
    // 注册表元素挂到 body：与真实页面一致，isConnected / parentElement 可用。
    getElementById(id) {
      if (!registry[id]) {
        registry[id] = el('div');
        doc.body.appendChild(registry[id]);
        if (id === 'discussion-template') { // 与 console.html 的模板结构对齐
          registry[id].tagName = 'template';
          const ta = el('textarea');
          ta.placeholder = '询问进展、补充要求，或告诉团队接下来怎么做';
          const content = el('#content');
          content.appendChild(ta);
          registry[id].content = content;
        }
      }
      return registry[id];
    },
    createElement(tag) { return el(tag.toLowerCase()); },
    createTextNode(t) { return { textContent: String(t), children: [], parent: null }; },
    addEventListener(t, fn) { (doc.listeners[t] ||= []).push(fn); },
    removeEventListener(t, fn) {
      const arr = doc.listeners[t] || [];
      const i = arr.indexOf(fn);
      if (i >= 0) arr.splice(i, 1);
    },
    registry,
  };
  doc.body.isRoot = true;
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

/* ---- 可控时钟 ---- */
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

/* ---- EventSource 桩：emit/open/fail 由测试驱动；close 后不再有事件 ---- */
function makeEventSource(state) {
  const instances = [];
  class EventSource {
    constructor(url) {
      if (state.throwOnConstruct) throw new Error('construction refused');
      this.url = url; this.closed = false;
      this.onmessage = null; this.onerror = null; this.onopen = null;
      instances.push(this);
    }
    close() { this.closed = true; }
    open() { if (!this.closed && this.onopen) this.onopen({ type: 'open' }); }
    emit(data) { if (!this.closed && this.onmessage) this.onmessage({ data }); }
    fail() { if (!this.closed && this.onerror) this.onerror({ type: 'error' }); }
  }
  return { EventSource, instances };
}

/* 按真实页面顺序执行四个脚本的源码；withES=false 时沙箱没有 EventSource。 */
function makeSandbox(withES = true) {
  const doc = makeDocument();
  const f = makeFetch();
  const clock = makeClock();
  const esState = { throwOnConstruct: false };
  const window = { CV: {}, document: doc };
  const sandbox = {
    window, document: doc, CV: window.CV,
    fetch: f.fetch,
    setTimeout: clock.setTimeout, clearTimeout: clock.clearTimeout,
    AbortController, DOMException, URL, URLSearchParams, FormData,
  };
  if (withES) {
    const made = makeEventSource(esState);
    sandbox.EventSource = made.EventSource;
    sandbox.esInstances = made.instances;
    sandbox.esState = esState;
  }
  vm.createContext(sandbox);
  for (const name of ['console.js', 'snapshot.js', 'collaboration.js', 'status.js']) {
    vm.runInContext(readFileSync(path.join(dir, name), 'utf8'), sandbox, { filename: name });
  }
  doc.getElementById('sec-items').classList.add('active');
  return { window, doc, fetcher: f, clock, es: sandbox.esInstances, esState, registry: doc.registry };
}

const settle = async () => { for (let i = 0; i < 4; i++) await new Promise((r) => setImmediate(r)); };
const textOf = (n) => (n.children || []).reduce((s, c) => s + ' ' + textOf(c), n.textContent || '');
const walk = (n, out = []) => { out.push(n); (n.children || []).forEach((c) => walk(c, out)); return out; };
const fireVisibility = (s) => (s.doc.listeners.visibilitychange || []).forEach((fn) => fn());
const collabCalls = (s) => s.fetcher.calls.filter((c) => c.url.startsWith('/api/logs/collaboration'));
const itemsCalls = (s) => s.fetcher.calls.filter((c) => c.url.startsWith('/api/items'));
const memberCards = (root) => walk(root, []).filter((e) => String(e.className).split(' ').includes('member'));
const modeLineOf = (root) => walk(root, []).find((e) => String(e.className).includes('collab-mode'));
const barOf = (root) => walk(root, []).find((e) => String(e.className).includes('collab-bar'));

/* 契约冻结的最小合法协作报告（成员、审查为必有的投影字段）。 */
function report(over) {
  return Object.assign({
    project: 'foo', issue: '12',
    members: [{ id: 'w-1', session: 'run-1', name: '小明', role: 'worker', active: true,
      rounds: [{ round: 1, assigned: true, done: false, task: '实现功能' }] }],
    review: { rounds: [], ready: false },
    active_session: 'run-1',
  }, over);
}

/* protocol/snapshot.go 冻结字段的完整样例（真实安全值）。 */
const SNAP = {
  used_seconds: 600, limit_seconds: 3600, paused: false, watchdog_seconds: 300,
  rotate_bytes: 200000,
  members: [
    { id: 'wk-1', role: 'worker', state: 'running', activity: 'go test',
      elapsed_seconds: 125, idle_seconds: 3, tool_active: true, context_bytes: 120000, rotations: 2 },
    { id: 'wk-2', role: 'worker', state: 'running', activity: 'cv_board_read',
      elapsed_seconds: 90, idle_seconds: 120, tool_active: false, context_bytes: 40000, rotations: 1 },
    { id: 'rv-1', role: 'reviewer', state: 'idle',
      elapsed_seconds: 80, idle_seconds: 30, tool_active: false, context_bytes: 50000, rotations: 1 },
  ],
};

/* 挂载一张协作卡：等待首次 GET 完成。 */
async function mountCard(s, it, rep) {
  const card = s.doc.createElement('div');
  s.doc.body.appendChild(card);
  s.window.CV.collab.mount(card, it);
  await settle();
  if (rep !== undefined) collabCalls(s)[collabCalls(s).length - 1].resolveJSON(200, rep);
  await settle();
  return card;
}
const itFor = (project, id) => ({ project, issue: { id, title: 'T' + id, url: '', body: '' } });
/* loadItems → showItem 所需的最小工单条目（与 /api/items 契约一致）。 */
const itemEntry = (project, id) => ({ project, status: 'running', question_id: '',
  issue: { id, title: 'T' + id, url: '', body: '' },
  pr: { id: '', branch: '', head: '', base: '', merged: false, closed: false } });

const tests = [];
const test = (name, fn) => tests.push([name, fn]);
test('无租约时讨论刷新工单摘要，审批入口和同单展开保持可用', async () => {
  const s = makeSandbox(), it = itemEntry('foo', '12');
  it.status = 'queue';
  it.progress = {stage:'等待合入',pulse:'最近进展时间未知',needs_action:false};
  async function open(item) {
    s.window.CV.openDiscussion(item.project,item.issue.id);
    itemsCalls(s).at(-1).resolveJSON(200,{items:[item]});
    await settle();
    collabCalls(s).at(-1).resolveJSON(200, report({active_session:'',issue:item.issue.id}));
    await settle();
    return s.registry['item-detail'];
  }
  const engine = box => walk(box).find(n => n.tagName === 'details' && n.firstChild.textContent === '展开工程细节');
  let box = await open(it);
  assert.match(textOf(box.firstElementChild), /等待合入.*最近进展时间未知/);
  engine(box).open = true;
  engine(box).fire('toggle');
  const approval = {...it,status:'approval',pr:{id:'25',head:'abcd0123456789'},progress:{stage:'等待批准',pulse:'最近进展时间未知',needs_action:true}};
  s.fetcher.calls.filter(c=>c.url.startsWith('/api/issues/discussion')).at(-1).resolveJSON(200,{item:approval,messages:[]});
  await settle();
  assert.match(textOf(box.firstElementChild), /等待批准.*需要你拍板/);
  assert.match(textOf(box), /审批依据.*审批原因：审批依据暂不可用/);
  assert.match(textOf(box.lastElementChild), /批准候选/);
  assert.ok(engine(box).open);
  async function poll(item, status = 200) {
    s.clock.advance(10000);
    await settle();
    s.fetcher.calls.filter(c => c.url.startsWith('/api/issues/discussion')).at(-1)
      .resolveJSON(status, {item, messages:[]});
    await settle();
  }
  const draft = walk(box.lastElementChild).find(n => n.tagName === 'textarea');
  draft.value = '答复草稿';
  await poll(approval);
  assert.ok(walk(box.lastElementChild).includes(draft));
  assert.equal(draft.value, '答复草稿');
  await poll({...approval, approval: {reason: '项目要求人工审批'}});
  assert.match(textOf(box), /审批原因：项目要求人工审批/);
  assert.equal(draft.value, '答复草稿');
  assert.ok(walk(box.lastElementChild).includes(draft));
  await poll(approval);
  assert.doesNotMatch(textOf(box), /项目要求人工审批/);
  await poll({...approval, proposal:{id:'prop1',title:'新标题',body:'新内容'}});
  assert.match(textOf(box.lastElementChild), /采纳修改/);
  await poll(approval);
  assert.doesNotMatch(textOf(box.lastElementChild), /采纳修改/);
  await poll(null, 500);
  assert.match(textOf(box.firstElementChild), /进展暂不可用/);
  box = await open(approval);
  assert.ok(engine(box).open);
  box = await open(itemEntry('foo','13'));
  assert.ok(!engine(box).open);
  assert.match(textOf(box.firstElementChild),/进展暂不可用/);
});

test('#668 审批详情完整展示候选依据，长路径和审查文案仅按文本渲染', async () => {
  const s = makeSandbox(), it = itemEntry('foo', '668');
  const markup = '<b>路径与审查文字</b>';
  const paths = Array.from({length: 120}, (_, i) => '.github/workflows/check-' + i + '.yml');
  paths.push('docs/' + 'long-'.repeat(80) + markup);
  it.status = 'approval';
  it.pr = {id: '656', head: 'a31b2752242bbb3028f5d3867e10b88f1778c353', url: 'https://github.com/ai-daming/clickvibe/pull/656'};
  it.approval = {
    reason: '候选命中受保护路径', protected_paths: paths,
    source: '合并队列重验', reapproval_reason: '受保护路径的改动与原批准范围不同',
    stats: {files: 121, additions: 432, deletions: 123},
    delivery_summary: '更新交付规则\n' + markup,
    review_summary: '独立审查通过\n' + '逐项核对结果。'.repeat(100) + markup,
    ci_status: 'passed',
  };
  s.window.CV.openDiscussion(it.project, it.issue.id);
  itemsCalls(s).at(-1).resolveJSON(200, {items: [it]});
  await settle();
  const box = s.registry['item-detail'];
  const panel = walk(box).find(n => n.className === 'approval-evidence');
  assert.ok(panel);
  assert.deepEqual(panel.children.filter(n => n.className === 'kv').map(n => n.textContent), [
    '审批原因：' + it.approval.reason,
    '候选来源：' + it.approval.source,
    '再次审批原因：' + it.approval.reapproval_reason,
    '改动统计：121 个文件，+432 / −123',
    '交付摘要：' + it.approval.delivery_summary,
    'Reviewer 审查结论：' + it.approval.review_summary,
    '托管 CI：通过',
  ]);
  assert.deepEqual(walk(panel).filter(n => n.tagName === 'li').map(n => n.textContent), paths);
  assert.equal(walk(panel).find(n => n.tagName === 'ul').getAttribute('aria-label'), '受保护路径（121 个）');
  assert.ok(!walk(panel).some(n => n.tagName === 'b'));
  const link = walk(panel).find(n => n.tagName === 'a');
  assert.equal(link.href, it.pr.url);
  assert.equal(link.target, '_blank');
  assert.equal(link.rel, 'noopener noreferrer');
});

test('#668 旧工单和不可用统计仍可审批，数字零保留，不安全 PR 链接降级', async () => {
  const head = 'abcd0123456789';
  for (const [approval, url, stats] of [
    [undefined, 'https://example.com/pull/656', '暂不可用'],
    [{reason: '项目要求人工审批'}, 'javascript:void(0)', '暂不可用'],
    [{reason: '项目要求人工审批', stats: {files: 0, additions: 0, deletions: 0}}, 'https://user:pass@example.com/pull/656', '0 个文件，+0 / −0'],
  ]) {
    const s = makeSandbox(), it = itemEntry('foo', '668');
    it.status = 'approval';
    it.pr = {id: '656', head, url};
    if (approval) it.approval = approval;
    s.window.CV.openDiscussion(it.project, it.issue.id);
    itemsCalls(s).at(-1).resolveJSON(200, {items: [it]});
    await settle();
    const box = s.registry['item-detail'];
    const panel = walk(box).find(n => n.className === 'approval-evidence');
    assert.ok(panel);
    assert.ok(textOf(panel).includes('改动统计：' + stats));
    assert.ok(textOf(panel).includes(approval ? approval.reason : '审批依据暂不可用'));
    assert.match(textOf(panel), /托管 CI：暂不可用/);
    assert.doesNotMatch(textOf(panel), /再次审批原因：/);
    const links = walk(panel).filter(n => n.tagName === 'a');
    assert.deepEqual(links.map(n => n.href), approval ? [] : [url]);
    if (approval) assert.match(textOf(panel), /PR 链接：暂不可用/);
    assert.ok(!walk(box).some(n => n.tagName === 'a' && approval && n.href === url));

    const button = walk(box).find(n => n.tagName === 'button' && n.textContent.startsWith('批准候选'));
    assert.ok(button);
    button.click();
    const request = s.fetcher.calls.find(c => c.url === '/api/actions');
    assert.equal(request.init.method, 'POST');
    const {request_id, ...payload} = JSON.parse(request.init.body);
    assert.ok(request_id);
    assert.deepEqual(payload, {project: 'foo', issue: '668', expected_status: 'approval', head, action: 'approve'});
    request.resolveJSON(200, {ok: true});
    await settle();
    itemsCalls(s).at(-1).resolveJSON(200, {items: [{...it, status: 'queue'}]});
    await settle();
    assert.ok(!walk(box).some(n => n.className === 'approval-evidence' && !n.hidden));
    assert.doesNotMatch(textOf(box), /批准候选/);
  }
});

test('工单摘要随 SSE 更新，工程明细折叠并记住选择', async () => {
  const s = makeSandbox(), it = itemEntry('foo', '12');
  it.progress = {stage:'方案与开发验证', pulse:'已投入 5 分钟', needs_action:false};
  it.pr = {id:'23', branch:'hidden-branch', head:'20261220ab', base:'bbb'};
  it.detail = '内部状态说明';
  s.window.CV.openDiscussion('foo','12');
  itemsCalls(s).at(-1).resolveJSON(200, {items:[it]});
  await settle();
  collabCalls(s).at(-1).resolveJSON(200, report({progress:it.progress, snapshot:SNAP}));
  await settle();
  const box = s.registry['item-detail'];
  const summary = box.firstElementChild;
  assert.match(textOf(summary), /方案与开发验证.*当前无需你操作/);
  const engine = walk(box).find(n => n.tagName==='details' && n.firstChild.textContent==='展开工程细节');
  assert.ok(engine && !engine.open);
  for (const detail of ['go test','无进展超时','hidden-branch','内部状态说明','审查与交付']) {
    assert.ok(textOf(engine).includes(detail));
    assert.ok(!textOf(summary).includes(detail));
  }
  engine.open=true; engine.fire('toggle');
  async function update(status, rep) {
    s.es[0].emit('{"type":"update"}');
    s.clock.advance(1000); await settle();
    collabCalls(s).at(-1).resolveJSON(status,rep); await settle();
  }
  await update(200, report({progress:{stage:'等待答复',pulse:'最近进展时间未知',needs_action:true}}));
  assert.match(textOf(summary), /需要你拍板/);
  assert.ok(engine.open);
  engine.open=false; engine.fire('toggle');
  await update(500,{error:'boom'});
  assert.match(textOf(summary), /进展暂不可用/);
  assert.doesNotMatch(textOf(summary), /需要你拍板|已投入/);
  assert.ok(!engine.open);
  await update(200,report({active_session:''}));
  assert.doesNotMatch(textOf(summary), /已投入/);
});

test('挂载生命周期：真实 mount 读取并渲染团队与审查，横幅含更新时间', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  const t = textOf(card);
  assert.ok(t.includes('协作与审查') && t.includes('团队与分工'));
  assert.ok(t.includes('小明') && t.includes('实现功能'), 'archived members must render');
  assert.ok(t.includes('运行标识：') && t.includes('run-1'));
  assert.ok(!t.includes('已运行 / 时长上限'), 'report without snapshot must not show one');
  assert.ok(!walk(card, []).some((e) => String(e.className).split(' ').includes('snapshot')),
    'no snapshot section for legacy reports');
  assert.ok(!t.includes('最新事件'), 'report without latest_event must not show one');
  const bar = barOf(card);
  assert.ok(bar && textOf(bar).includes('更新于'), 'ok bar must show updated time');
  assert.ok(!String(bar.className).includes('err'), 'healthy load must not show the error bar');
  assert.ok(modeLineOf(card) && textOf(modeLineOf(card)).includes('连接中'),
    'a fresh stream must say connecting until the first valid message');
});

test('可选快照与最新事件：冻结契约字段全部渲染，tool_active 豁免与余量正确', async () => {
  const s = makeSandbox();
  const rep = report({ snapshot: SNAP,
    latest_event: { time: '2026-12-20T08:00:00Z', agent: 'Worker wk-1', kind: 'command' } });
  const card = await mountCard(s, itFor('foo', '12'), rep);
  const t = textOf(card);
  assert.ok(t.includes('运行状态'), 'snapshot section missing');
  assert.ok(t.includes('已运行 / 时长上限：10 分钟 / 1 小时'), 'budget used/limit missing');
  assert.ok(t.includes('无进展自动中止上限：5 分钟'));
  assert.ok(t.includes('执行中') && t.includes('空闲'), 'member state badges missing');
  assert.ok(t.includes('go test'), 'redacted activity summary missing');
  assert.ok(t.includes('本轮耗时：2 分钟'), 'elapsed missing');
  assert.ok(t.includes('工具执行中（不计无进展超时）'), 'tool_active exemption missing');
  assert.ok(t.includes('剩余 3 分钟'), 'watchdog remaining 300-120 missing');
  assert.ok(t.includes('120000 / 200000 字节（60%）'), 'context rotation progress missing');
  assert.ok(t.includes('已轮换 2 次'), 'rotation count missing');
  assert.ok(t.includes('最新事件：') && t.includes('Worker wk-1') && t.includes('command'),
    'latest event line missing');
  assert.ok(!t.includes('已暂停'), 'unpaused budget must not show paused');
  const tags = walk(card, []).map((e) => e.tagName);
  for (const dangerous of ['img', 'script', 'svg']) {
    assert.ok(!tags.includes(dangerous), 'must never create <' + dangerous + '> from data');
  }
});

test('看门狗余量只由 running 且非 tool_active 样本验证；非 running 不给虚假耗时', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report({ snapshot: SNAP }));
  const byId = (id) => memberCards(card).find((c) => textOf(c).includes(id));
  const w1 = byId('wk-1');
  assert.ok(w1, 'running tool_active member card missing');
  assert.ok(textOf(w1).includes('本轮耗时：2 分钟'));
  assert.ok(textOf(w1).includes('当前活动（脱敏摘要）'), 'only tool_active may say current');
  assert.ok(textOf(w1).includes('工具执行中（不计无进展超时）'));
  assert.ok(!textOf(w1).includes('余量') && !textOf(w1).includes('剩余'),
    'tool_active must not claim a watchdog remainder');
  const w2 = byId('wk-2');
  assert.ok(w2, 'running non-tool_active member card missing');
  assert.ok(textOf(w2).includes('无进展超时：已无进展 2 分钟 · 剩余 3 分钟'),
    'watchdog remaining is only validated by a running non-tool_active sample');
  assert.ok(textOf(w2).includes('最近活动（脱敏摘要）') && !textOf(w2).includes('当前活动'),
    'without tool_active the activity is only known to be recent');
  const rev = byId('rv-1');
  assert.ok(rev, 'idle member card missing');
  assert.ok(!textOf(rev).includes('本轮耗时'), 'idle members must not show round elapsed');
  assert.ok(!textOf(rev).includes('余量') && !textOf(rev).includes('无进展超时'),
    'idle members must not show a watchdog remainder');
  assert.ok(textOf(rev).includes('最近活动（脱敏摘要）：无'));
  assert.ok(!textOf(rev).includes('最近活动距今'), 'an idle member has no active watchdog clock');
});

test('未知角色与状态按原文显示，不读取对象原型', async () => {
  const s = makeSandbox();
  const snap = JSON.parse(JSON.stringify(SNAP));
  snap.members.push({ id: 'x-1', role: 'toString', state: 'constructor',
    elapsed_seconds: 10, idle_seconds: 5, tool_active: false, context_bytes: 1, rotations: 0 });
  const card = await mountCard(s, itFor('foo', '12'), report({ snapshot: snap }));
  const t = textOf(card);
  assert.ok(!t.includes('native code') && !t.includes('function'),
    'prototype values must never render');
  const x1 = memberCards(card).find((c) => textOf(c).includes('x-1'));
  assert.ok(x1 && textOf(x1).includes('toString') && textOf(x1).includes('constructor'),
    'unknown role/state must show verbatim');
  const rep = report();
  rep.members[0].role = 'constructor';
  const s2 = makeSandbox();
  const card2 = await mountCard(s2, itFor('foo', '12'), rep);
  const t2 = textOf(card2);
  assert.ok(t2.includes('角色未记录'), 'unknown collab role falls back to an explicit label');
  assert.ok(!t2.includes('native code') && !t2.includes('function'),
    'collab role lookup must not read the prototype');
});

test('预算暂停态：paused 为 true 时明确显示，成员与豁免照常', async () => {
  const s = makeSandbox();
  const paused = JSON.parse(JSON.stringify(SNAP));
  paused.paused = true;
  const card = await mountCard(s, itFor('foo', '12'), report({ snapshot: paused }));
  const t = textOf(card);
  assert.ok(t.includes('已暂停'), 'paused budget state missing');
  assert.ok(t.includes('已运行 / 时长上限：10 分钟 / 1 小时'));
});

test('时长格式化：秒/分/小时按量级换算，不再展示大段纯秒数', async () => {
  const s = makeSandbox();
  const snap = { used_seconds: 959, limit_seconds: 14400, paused: false, watchdog_seconds: 1800,
    rotate_bytes: 0,
    members: [
      { id: 'wk-1', role: 'worker', state: 'running', activity: 'go test',
        elapsed_seconds: 3725, idle_seconds: 30, tool_active: true, context_bytes: 10, rotations: 0 },
      { id: 'wk-2', role: 'worker', state: 'running', activity: 'x',
        elapsed_seconds: 3600, idle_seconds: 59, tool_active: false, context_bytes: 10, rotations: 0 },
    ] };
  const card = await mountCard(s, itFor('foo', '12'), report({ snapshot: snap }));
  const t = textOf(card);
  assert.ok(t.includes('已运行 / 时长上限：15 分钟 / 4 小时'), '959s/14400s must read as minutes/hours');
  assert.ok(t.includes('无进展自动中止上限：30 分钟'), '1800s must read as minutes');
  assert.ok(t.includes('本轮耗时：1 小时 2 分钟'), '3725s must read as hours+minutes');
  assert.ok(t.includes('已空闲 30 秒'), 'tool_active idle stays in seconds');
  assert.ok(t.includes('本轮耗时：1 小时'), 'exactly 3600s reads as one hour');
  assert.ok(t.includes('已无进展 59 秒 · 剩余 29 分钟'), 'watchdog margin 1800-59 in minutes');
  assert.ok(!t.includes('959 秒') && !t.includes('14400 秒') && !t.includes('3725 秒'),
    'large raw second counts must not appear');
});

test('无总时长上限：limit_seconds 为 0 时已用时间照常展示，上限显示无上限', async () => {
  const s = makeSandbox();
  const unlimited = JSON.parse(JSON.stringify(SNAP));
  unlimited.limit_seconds = 0;
  const card = await mountCard(s, itFor('foo', '12'), report({ snapshot: unlimited }));
  const t = textOf(card);
  assert.ok(t.includes('10 分钟 / 无上限'),
    'unlimited budget must keep used_seconds and show 无上限');
  assert.ok(!t.includes('/ 0 '), 'limit 0 must never render as a 0-second cap');
  assert.ok(t.includes('本轮耗时：2 分钟') && t.includes('go test'),
    'member rendering must be unaffected by an unlimited budget');
});

test('快照畸形：响应整体判失败，旧数据清空并给出错误横幅', async () => {
  const s = makeSandbox();
  await mountCard(s, itFor('foo', '12'), report());
  s.clock.advance(15000); // 对账轮询
  await settle();
  const bad = report({ snapshot: Object.assign({}, SNAP, { used_seconds: -1 }) });
  collabCalls(s)[1].resolveJSON(200, bad);
  await settle();
  const t = textOf(s.doc.body);
  assert.ok(!t.includes('运行快照'), 'malformed snapshot must clear old data');
  assert.ok(!t.includes('小明'), 'stale render must be cleared');
  const bar = barOf(s.doc.body);
  assert.ok(bar && String(bar.className).includes('err'), 'failure must raise the error bar');
  assert.ok(walk(s.doc.body, []).some((e) => e.tagName === 'button' && e.textContent === '立即重试'));
});

test('latest_event 畸形：缺字段或无效时间同样判失败', async () => {
  for (const le of [
    { time: 'not-a-date', agent: 'a', kind: 'k' },
    { time: '2026-12-20T08:00:00Z', kind: 'k' },
    'toString',
  ]) {
    const s = makeSandbox();
    await mountCard(s, itFor('foo', '12'), report());
    s.clock.advance(15000);
    await settle();
    collabCalls(s)[1].resolveJSON(200, report({ latest_event: le }));
    await settle();
    assert.ok(!textOf(s.doc.body).includes('小明'), 'malformed latest_event must clear data');
  }
});

test('在途工单接入 SSE：URL 正确，onopen 后说已连接，update 触发一次 GET，连接保持', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  assert.strictEqual(s.es.length, 1, 'active_session must open the stream');
  assert.strictEqual(s.es[0].url, '/api/events/stream?project=foo&issue=12');
  assert.ok(textOf(modeLineOf(card)).includes('连接中'), 'must say connecting before onopen');
  s.es[0].open();
  assert.ok(textOf(modeLineOf(card)).includes('已连接'), 'onopen must mark the stream live');
  // 服务端建连后立即推送一次 update
  s.es[0].emit(JSON.stringify({ type: 'update' }));
  await settle();
  s.clock.advance(1000); // 合并窗口
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'update must trigger exactly one re-GET');
  const rep2 = report({ members: [{ id: 'w-2', session: 'run-1', name: '新成员', role: 'worker', active: true, rounds: [] }] });
  collabCalls(s)[1].resolveJSON(200, rep2);
  await settle();
  assert.ok(textOf(card).includes('新成员'), 'refreshed data must render');
  assert.strictEqual(s.es.length, 1, 'must keep the connection, never reconnect per update');
  assert.strictEqual(s.es[0].closed, false);
  assert.ok(textOf(modeLineOf(card)).includes('已连接'), 'render must not overwrite the live state');
});

test('突发合并：窗口内多条 update 只发一次 GET；在途期间的 update 收尾后补一次', async () => {
  const s = makeSandbox();
  await mountCard(s, itFor('foo', '12'), report());
  s.es[0].emit(JSON.stringify({ type: 'update' }));
  s.es[0].emit(JSON.stringify({ type: 'update' }));
  s.es[0].emit(JSON.stringify({ type: 'update' }));
  s.clock.advance(1000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'burst must merge into one GET');
  collabCalls(s)[1].resolveJSON(200, report());
  await settle();
  // GET 在途时又来 update：只记账，收尾后补发一次
  s.es[0].emit(JSON.stringify({ type: 'update' }));
  s.clock.advance(1000);
  await settle();
  const inFlight = collabCalls(s).length;
  s.es[0].emit(JSON.stringify({ type: 'update' })); // 在途
  collabCalls(s)[inFlight - 1].resolveJSON(200, report());
  await settle();
  assert.strictEqual(collabCalls(s).length, inFlight + 1, 'pending update must re-GET once after settle');
  collabCalls(s)[collabCalls(s).length - 1].resolveJSON(200, report());
  await settle();
  assert.strictEqual(s.es.length, 1, 'still the same connection');
  assert.strictEqual(s.es[0].closed, false);
});

test('ping 只证明存活：标记已连接、不触发刷新，且把静默看门狗重新计时', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  s.es[0].emit(JSON.stringify({ type: 'ping' }));
  assert.ok(textOf(modeLineOf(card)).includes('已连接'), 'a valid ping marks the stream live');
  s.clock.advance(14000); // 不足 15 秒对账周期
  await settle();
  assert.strictEqual(collabCalls(s).length, 1, 'ping must not trigger a refresh');
  // 每 15 秒一次 ping（对账 GET 即时应答），60 秒后流仍存活：ping 重置了静默看门狗
  for (let i = 0; i < 4; i++) {
    s.es[0].emit(JSON.stringify({ type: 'ping' }));
    s.clock.advance(15000);
    await settle();
    const cs = collabCalls(s);
    if (cs.length > 1 && !cs[cs.length - 1].settled) cs[cs.length - 1].resolveJSON(200, report());
    await settle();
  }
  assert.strictEqual(s.es.length, 1, 'pings must keep the stream alive');
  assert.strictEqual(s.es[0].closed, false, 'no silence timeout while pings arrive');
});

test('无效包不喂狗：坏 JSON 不算已连接也不重置静默计时', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  s.es[0].emit('not-json');
  assert.ok(textOf(modeLineOf(card)).includes('连接中'), 'an invalid packet must not mark the stream live');
  s.clock.advance(44000);
  s.es[0].emit('still-bad'); // 若无效包重置了计时，此刻不会超时
  s.clock.advance(1000); // 距流建立满 45 秒
  await settle();
  assert.strictEqual(s.es[0].closed, true, 'silence must fire despite invalid packets');
  assert.ok(textOf(modeLineOf(card)).includes('静默超时'), 'the silence timeout must be stated');
});

test('断流回退：onerror 关闭连接、连接状态行明示回退，轮询继续且不再重连', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  s.es[0].fail();
  assert.strictEqual(s.es[0].closed, true, 'broken stream must be closed');
  const mode = modeLineOf(card);
  assert.ok(mode && textOf(mode).includes('实时推送不可用') && textOf(mode).includes('连接中断'),
    'degraded state must be stated on its own line, got: ' + (mode && textOf(mode)));
  assert.ok(textOf(mode).includes('已回退到每 15 秒自动刷新'));
  // 回退后对账轮询继续，且不再重建连接
  s.clock.advance(15000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'polling must continue after degradation');
  collabCalls(s)[1].resolveJSON(200, report());
  await settle();
  assert.strictEqual(s.es.length, 1, 'degraded mount must not reconnect');
  assert.ok(textOf(modeLineOf(card)).includes('已回退到每 15 秒自动刷新'),
    'a successful refresh must not overwrite the degraded notice');
});

test('降级提示独立成行：跨 GET 失败与重试保留，重试按钮可用', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  s.es[0].fail(); // 降级
  const mode = modeLineOf(card);
  assert.ok(textOf(mode).includes('实时推送不可用（连接中断）'));
  s.clock.advance(15000); // 对账 GET
  await settle();
  collabCalls(s)[1].resolveJSON(500, { error: 'boom' });
  await settle();
  const bar = barOf(card);
  assert.ok(String(bar.className).includes('err'), 'GET failure still raises the error bar');
  assert.ok(textOf(mode).includes('实时推送不可用'), 'degraded notice must survive a GET failure');
  const retry = walk(bar, []).find((e) => e.tagName === 'button' && e.textContent === '立即重试');
  assert.ok(retry, 'retry button must remain available');
  retry.click();
  await settle();
  collabCalls(s)[2].resolveJSON(200, report());
  await settle();
  assert.ok(textOf(barOf(card)).includes('更新于'), 'successful retry must restore the ok bar');
  assert.ok(textOf(modeLineOf(card)).includes('已回退到每 15 秒自动刷新'),
    'degraded notice must survive re-render');
  assert.ok(textOf(card).includes('小明'), 'data re-rendered after retry');
  assert.strictEqual(s.es.length, 1, 'degraded mount must not reconnect');
});

test('完全静默超时：自动关闭降级，轮询继续', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  s.clock.advance(46000); // 超过 45 秒无任何事件（含 ping）
  await settle();
  assert.strictEqual(s.es[0].closed, true, 'silent stream must be closed');
  const mode = modeLineOf(card);
  assert.ok(mode && textOf(mode).includes('静默超时'), 'silence timeout must be stated');
  collabCalls(s)[collabCalls(s).length - 1].resolveJSON(200, report());
  await settle();
  s.clock.advance(15000);
  await settle();
  assert.ok(collabCalls(s).length >= 3, 'polling must continue after degradation');
});

test('环境降级：缺少 EventSource 或构造抛出时安静回退到轮询', async () => {
  const s0 = makeSandbox(false); // 沙箱没有 EventSource
  const card0 = await mountCard(s0, itFor('foo', '12'), report({ snapshot: SNAP }));
  const mode0 = modeLineOf(card0);
  assert.ok(mode0 && textOf(mode0).includes('EventSource'), 'missing EventSource must degrade');
  assert.ok(textOf(card0).includes('运行状态'), 'rendering must still work');

  const s1 = makeSandbox(true);
  s1.esState.throwOnConstruct = true;
  const card1 = await mountCard(s1, itFor('foo', '12'), report());
  const mode1 = modeLineOf(card1);
  assert.ok(mode1 && textOf(mode1).includes('实时推送不可用') && textOf(mode1).includes('每 15 秒自动刷新'),
    'throwing constructor must degrade, got: ' + (mode1 && textOf(mode1)));
  assert.strictEqual(s1.es.length, 0);
});

test('租约过期回收：active_session 消失后关闭 SSE，仅保留轮询', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  assert.strictEqual(s.es.length, 1);
  s.clock.advance(15000);
  await settle();
  collabCalls(s)[1].resolveJSON(200, report({ active_session: '' }));
  await settle();
  assert.strictEqual(s.es[0].closed, true, 'stream must close when the lease is gone');
  const mode = modeLineOf(card);
  assert.ok(mode && textOf(mode).includes('每 15 秒自动刷新'),
    'without a lease the mode line must state plain polling');
});

test('快速切换防串单：旧响应不落入新单，旧 SSE 让位给新单', async () => {
  const s = makeSandbox();
  const cardA = await mountCard(s, itFor('foo', '12'), report()); // A 已渲染并建流
  assert.strictEqual(s.es.length, 1);
  cardA.remove();
  const cardB = await mountCard(s, itFor('foo', '13'),
    report({ project: 'foo', issue: '13', members: [{ id: 'b-1', session: 'run-9', name: '乙', role: 'worker', active: true, rounds: [] }] }));
  assert.strictEqual(s.es[0].closed, true, 'old issue stream must be closed on switch');
  assert.strictEqual(s.es.length, 2, 'new issue opens its own stream');
  assert.strictEqual(s.es[1].url, '/api/events/stream?project=foo&issue=13');
  assert.strictEqual(s.es[1].closed, false);
  const t = textOf(cardB);
  assert.ok(t.includes('乙') && !t.includes('小明'), 'must show only the new issue data');
  // 旧流的回调不得触发新单刷新
  const before = collabCalls(s).length;
  s.es[0].emit(JSON.stringify({ type: 'update' }));
  await settle();
  s.clock.advance(2000);
  await settle();
  assert.strictEqual(collabCalls(s).length, before, 'old stream callbacks must not refresh the new issue');
  // B 自己的实时更新照常工作，且绝不混入旧单数据
  s.es[1].emit(JSON.stringify({ type: 'update' }));
  s.clock.advance(1000);
  await settle();
  const cs = collabCalls(s);
  cs[cs.length - 1].resolveJSON(200,
    report({ project: 'foo', issue: '13', members: [{ id: 'c-1', session: 'run-9', name: '丙', role: 'worker', active: true, rounds: [] }] }));
  await settle();
  const t2 = textOf(cardB);
  assert.ok(t2.includes('丙'), 'new issue live update must render');
  assert.ok(!t2.includes('小明'), 'must never show the old issue member');
});

test('旧单悬挂响应：新单挂载后旧响应作废，不渲染不报错', async () => {
  const s = makeSandbox();
  const cardA = s.doc.createElement('div');
  s.doc.body.appendChild(cardA);
  s.window.CV.collab.mount(cardA, itFor('foo', '12'));
  await settle(); // A 的 GET 悬挂
  cardA.remove();
  const cardB = await mountCard(s, itFor('foo', '13'),
    report({ project: 'foo', issue: '13', members: [{ id: 'b-1', session: 'run-9', name: '乙', role: 'worker', active: true, rounds: [] }] }));
  collabCalls(s)[0].resolveJSON(200, report()); // A 迟到
  await settle();
  const t = textOf(cardB);
  assert.ok(t.includes('乙') && !t.includes('小明'), 'late A response must be discarded');
  const banners = walk(s.doc.body, []).filter((e) => String(e.className).includes('err'));
  assert.ok(!banners.length, 'late stale response must not raise errors');
});

test('关闭卡片：连接清理，update 不再触发任何请求', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  card.remove();
  s.es[0].emit(JSON.stringify({ type: 'update' }));
  await settle();
  s.clock.advance(60000);
  await settle();
  assert.strictEqual(s.es[0].closed, true, 'removed card must close the stream');
  assert.strictEqual(collabCalls(s).length, 1, 'removed card must not issue requests');
});

test('切标签页：切走同步停止；切回走真实 loadItems 卸载，不要求已卸载卡刷新', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  s.registry['tab-board'].click(); // 真实 tab 接线 → CV.setCollabActive(false)
  assert.strictEqual(s.es[0].closed, true, 'switching tabs must close the stream synchronously');
  await settle();
  s.clock.advance(60000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 1, 'background tab must not poll');
  s.registry['tab-items'].click(); // 真实接线：loadItems 先清旧卡并卸载，再等 items 返回
  assert.strictEqual(s.es[0].closed, true, 'old stream must stay closed');
  assert.ok(itemsCalls(s).length >= 1, 'tab-items must load the item list');
  itemsCalls(s)[itemsCalls(s).length - 1].resolveJSON(200, { items: [] }); // 无选中项：不重挂载
  await settle();
  s.clock.advance(60000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 1,
    'the unmounted card must not be refreshed by the tab return; remount goes through items');
  s.es[0].onmessage({ data: JSON.stringify({ type: 'update' }) }); // 保存的旧 handler 强制回放
  await settle();
  s.clock.advance(2000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 1, 'a replayed old handler must stay inert');
});

test('切回工单标签：loadItems 清旧卡后，经 items 返回选中项重挂载并重建流', async () => {
  const s = makeSandbox();
  const cardA = await mountCard(s, itFor('foo', '12'), report());
  s.registry['tab-board'].click(); // 切走 → 停止
  await settle();
  assert.strictEqual(s.es[0].closed, true);
  s.window.CV.openDiscussion('foo', '12'); // 真实入口：设选中项并点击 tab-items
  assert.strictEqual(s.es[0].closed, true, 'loadItems must have unmounted the old card synchronously');
  assert.strictEqual(collabCalls(s).length, 1, 'no collab refresh before the items response');
  itemsCalls(s)[itemsCalls(s).length - 1].resolveJSON(200, { items: [itemEntry('foo', '12')] });
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'remount via items must refresh the collab card');
  collabCalls(s)[1].resolveJSON(200, report());
  await settle();
  const detail = s.registry['item-detail'];
  assert.strictEqual(s.es.length, 2, 'remount opens its own stream');
  assert.strictEqual(s.es[1].url, '/api/events/stream?project=foo&issue=12');
  assert.strictEqual(s.es[1].closed, false);
  assert.ok(textOf(detail).includes('小明'), 'the new card lives in item-detail and renders');
  s.es[0].onmessage({ data: JSON.stringify({ type: 'update' }) }); // 旧卡保存的 handler 强制回放
  await settle();
  s.clock.advance(2000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'the replayed old handler must not refresh');
  assert.strictEqual(s.es[1].closed, false, 'the new stream is unaffected');
});

test('项目切换真实卸载：非后台 loadItems 同步卸载旧卡，旧流与旧请求立即让位', async () => {
  const s = makeSandbox();
  await mountCard(s, itFor('foo', '12'), report());
  s.clock.advance(15000); // 触发一次对账 GET 在途
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'precondition: reconciliation GET in flight');
  s.registry['items-project'].value = 'bar';
  s.registry['tab-items'].click(); // 项目过滤已变：loadItems 同步卸载
  assert.strictEqual(s.es[0].closed, true, 'unmount must close the stream synchronously');
  assert.strictEqual(collabCalls(s)[1].settled, true, 'in-flight GET must be aborted synchronously');
  itemsCalls(s)[itemsCalls(s).length - 1].resolveJSON(200, { items: [] });
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'no collab GET may follow the unmount');
  assert.strictEqual(s.es.length, 1, 'no new stream without a remount');
  s.es[0].onmessage({ data: JSON.stringify({ type: 'update' }) }); // 保存的旧 handler 强制回放
  await settle();
  s.clock.advance(2000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'a replayed handler after unmount must not fetch');
});

test('隐藏停止后旧请求超时不误杀新请求：abort 与超时按请求私有', async () => {
  const s = makeSandbox();
  const card = s.doc.createElement('div');
  s.doc.body.appendChild(card);
  s.window.CV.collab.mount(card, itFor('foo', '12'));
  await settle();
  collabCalls(s)[0].resolveJSON(200, report());
  await settle();
  s.clock.advance(15000); // GET #2 在途（其超时定在 +12 秒）
  await settle();
  const second = collabCalls(s)[1];
  assert.ok(second && !second.settled, 'precondition: request in flight');
  s.clock.advance(5000); // 距旧请求超时只剩 7 秒
  s.doc.hidden = true;
  fireVisibility(s); // 停止：同步中止 #2 并清掉它的超时
  assert.ok(second.settled, 'stop must abort the in-flight request synchronously');
  s.doc.hidden = false;
  fireVisibility(s); // 恢复：立即发新请求
  await settle();
  const third = collabCalls(s)[2];
  assert.ok(third && !third.settled, 'resume must issue a fresh request');
  s.clock.advance(8000); // 越过旧请求原本的超时时刻，但未到新请求自己的超时
  await settle();
  assert.ok(!third.settled, 'the stopped request timeout must not abort the new one');
  assert.ok(!walk(card, []).some((e) => String(e.className).includes('err')),
    'the stale timeout must not raise a phantom error');
  third.resolveJSON(200, report());
  await settle();
  assert.ok(textOf(card).includes('小明'), 'the new request must complete normally');
});

test('隐藏时挂载不发请求不建流，可见后立即刷新', async () => {
  const s = makeSandbox();
  s.doc.hidden = true;
  const card = s.doc.createElement('div');
  s.doc.body.appendChild(card);
  s.window.CV.collab.mount(card, itFor('foo', '12'));
  await settle();
  assert.strictEqual(collabCalls(s).length, 0, 'a hidden mount must not fetch');
  assert.strictEqual(s.es.length, 0, 'a hidden mount must not open a stream');
  assert.ok(textOf(card).includes('等待页面可见'), 'the card must say it waits for visibility');
  s.clock.advance(60000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 0, 'a hidden mount must not poll');
  s.doc.hidden = false;
  fireVisibility(s);
  await settle();
  assert.strictEqual(collabCalls(s).length, 1, 'becoming visible must refresh immediately');
  collabCalls(s)[0].resolveJSON(200, report());
  await settle();
  assert.ok(textOf(card).includes('小明'));
  assert.strictEqual(s.es.length, 1, 'the stream opens only after data confirms the lease');
});

test('浏览器隐藏：连接关闭、在途请求中止；恢复可见立即刷新且无幽灵错误', async () => {
  const s = makeSandbox();
  const card = s.doc.createElement('div');
  s.doc.body.appendChild(card);
  s.window.CV.collab.mount(card, itFor('foo', '12'));
  await settle();
  s.doc.hidden = true;
  fireVisibility(s);
  await settle();
  assert.ok(collabCalls(s)[0].settled, 'in-flight request must be aborted on hide');
  assert.strictEqual(s.es.length, 0, 'no stream ever opened before data arrived');
  s.clock.advance(60000);
  await settle();
  assert.strictEqual(collabCalls(s).length, 1, 'hidden must not poll');
  s.doc.hidden = false;
  fireVisibility(s);
  await settle();
  assert.strictEqual(collabCalls(s).length, 2, 'visibility restore must refresh immediately');
  collabCalls(s)[1].resolveJSON(200, report());
  await settle();
  assert.ok(textOf(card).includes('小明'));
  const errBanners = walk(card, []).filter((e) => String(e.className).includes('err'));
  assert.ok(!errBanners.length, 'stop/restore cycle must not produce phantom errors');
});

test('同单刷新保留展开状态：details 展开后数据刷新不重置', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report());
  const d = walk(card, []).find((e) => e.tagName === 'details' && e.dataset.dkey.startsWith('round-'));
  assert.ok(d, 'round details missing');
  d.open = true;
  d.fire('toggle');
  s.clock.advance(15000); // 同单对账刷新
  await settle();
  collabCalls(s)[1].resolveJSON(200, report());
  await settle();
  const d2 = walk(card, []).find((e) => e.tagName === 'details' && e.dataset.dkey.startsWith('round-'));
  assert.ok(d2 && d2.open === true, 'expanded state must survive a same-issue refresh');
});

test('全局运行态复用同一快照渲染；teams[].snapshot 畸形仅限本卡拒绝', async () => {
  const withSnap = {
    runners: [], projects: [],
    teams: [{ project: 'foo', issue: '12', ttl_seconds: 60, waiting: false, started: true, snapshot: SNAP }],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
  };
  const s = makeSandbox();
  s.registry['tab-status'].click();
  await settle();
  s.fetcher.calls.filter((c) => c.url === '/api/status')[0].resolveJSON(200, withSnap);
  await settle();
  const t = textOf(s.registry['status-body']);
  assert.ok(t.includes('foo · #12') && t.includes('租约心跳') && t.includes('剩余 60 秒（续期即刷新）'));
  assert.ok(t.includes('运行状态'), 'status team card must reuse the shared snapshot renderer');
  assert.ok(t.includes('已运行 / 时长上限：10 分钟 / 1 小时') && t.includes('剩余 3 分钟') && t.includes('已轮换 2 次'));

  // 非法快照：严格拒绝该快照内容，但只在本卡占位，不拖垮整页与其它卡片。
  const bad = JSON.parse(JSON.stringify(withSnap));
  bad.teams[0].snapshot.used_seconds = -5;
  s.registry['status-refresh'].click();
  await settle();
  s.fetcher.calls.filter((c) => c.url === '/api/status')[1].resolveJSON(200, bad);
  await settle();
  const t2 = textOf(s.registry['status-body']);
  assert.ok(t2.includes('foo · #12') && t2.includes('租约心跳'),
    'team card itself must survive a malformed snapshot');
  assert.ok(t2.includes('运行状态内容异常，已拒绝展示。'),
    'malformed snapshot must show the illegal placeholder');
  assert.ok(!t2.includes('-5') && !t2.includes('已运行 / 时长上限'),
    'malformed snapshot content must not render');
  assert.strictEqual(String(s.registry['status-banner'].className), 'banner empty',
    'malformed per-card snapshot must not raise a page error');
});

test('无快照旧数据在运行态正常显示（快照可选，不缺席即报错）', async () => {
  const legacy = {
    runners: [], projects: [],
    teams: [{ project: 'old', issue: '7', ttl_seconds: 30, waiting: true, started: true }],
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
  };
  const s = makeSandbox();
  s.registry['tab-status'].click();
  await settle();
  s.fetcher.calls.filter((c) => c.url === '/api/status')[0].resolveJSON(200, legacy);
  await settle();
  const t = textOf(s.registry['status-body']);
  assert.ok(t.includes('old · #7') && t.includes('租约心跳') && t.includes('剩余 30 秒（续期即刷新）'));
  assert.ok(!t.includes('已运行 / 时长上限'), 'legacy team must not show a snapshot');
  assert.ok(t.includes('当前运行尚未上报运行状态'), 'legacy team must show the empty placeholder');
  assert.strictEqual(String(s.registry['status-banner'].className), 'banner empty');
});

/* ---- 日志页：组合查询、提交条件快照与导出一致（console.js 真实接线） ---- */
const logCalls = (s) => s.fetcher.calls.filter((c) => c.url.startsWith('/api/logs?'));
/* 沙箱按需注册元素：经 getElementById 取用（含新增输入框与导出链接）。 */
const E = (s, id) => s.doc.getElementById(id);
const paramsOf = (call) => [...new URLSearchParams(call.url.split('?')[1])];
const ev = (text, extra) => Object.assign({ time: '2026-01-02T15:04:05Z', agent: 'Lead',
  role: 'lead', kind: 'message', to: '', project: 'foo', issue: '12', text }, extra || {});

/* 导出链接与列表请求必须携带同一份提交条件（同一快照串，不绑定参数顺序）。 */
function assertExport(s, call) {
  assert.strictEqual(E(s, 'logs-export').style.display, 'inline', 'a successful query shows the export link');
  assert.strictEqual(E(s, 'logs-export').href, '/api/logs/export?' + call.url.split('?')[1],
    'the export link must carry the same submitted condition as the list');
}

test('日志组合查询：新增 kind/agent/session/since/limit 进入请求，敏感字符正确编码', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  const fields = { 'logs-issue': ' 12 ', 'logs-profile': 'wk-1', 'logs-kind': 'command',
    'logs-agent': ' Lead & Co ', 'logs-session': 'run/1?x=1',
    'logs-since': '2026-01-02T15:04:05Z', 'logs-limit': '50' };
  for (const [id, v] of Object.entries(fields)) E(s, id).value = v;
  E(s, 'logs-search').click();
  await settle();
  assert.strictEqual(logCalls(s).length, 1, 'one request per query');
  assert.deepEqual(Object.fromEntries(paramsOf(logCalls(s)[0])),
    Object.assign({ project: 'foo' },
      Object.fromEntries(Object.entries(fields).map(([id, v]) => [id.replace('logs-', ''), v.trim()]))),
    'every condition must be sent trimmed and correctly encoded');
  logCalls(s)[0].resolveJSON(200, { events: [ev('开始实现')] });
  await settle();
  assert.ok(textOf(E(s, 'logs-list')).includes('开始实现'), 'events must render');
  assertExport(s, logCalls(s)[0]);
});

test('日志默认与边界条件：空条件只传 project，limit=0 显式传 0', async () => {
  const s = makeSandbox();
  E(s, 'logs-search').click();
  await settle();
  assert.strictEqual(logCalls(s).length, 1);
  assert.deepEqual(paramsOf(logCalls(s)[0]), [['project', '']], 'empty condition sends only project');
  logCalls(s)[0].resolveJSON(200, { events: [] });
  await settle();
  assertExport(s, logCalls(s)[0]);
  E(s, 'logs-limit').value = '0';
  E(s, 'logs-search').click();
  await settle();
  assert.deepEqual(paramsOf(logCalls(s)[1]).sort(), [['limit', '0'], ['project', '']],
    'limit=0 is an explicit valid condition');
  logCalls(s)[1].resolveJSON(200, { events: [] });
  await settle();
  assertExport(s, logCalls(s)[1]);
});

test('日志提交快照：查询在途时编辑输入，列表与导出链接仍对应当次提交条件', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-agent').value = 'lead';
  E(s, 'logs-search').click();
  await settle();
  E(s, 'logs-agent').value = 'worker'; // 在途期间编辑
  E(s, 'logs-limit').value = '5';
  const first = logCalls(s)[0];
  first.resolveJSON(200, { events: [ev('lead 的记录')] });
  await settle();
  assert.strictEqual(logCalls(s).length, 1, 'editing during flight must not fire requests');
  assert.ok(textOf(E(s, 'logs-list')).includes('lead 的记录'), 'the response still renders');
  assertExport(s, first); // 导出对应提交快照，而非在途期间编辑后的输入
  E(s, 'logs-search').click(); // 下一次查询才采用新值
  await settle();
  assert.deepEqual(paramsOf(logCalls(s)[1]).sort(),
    [['agent', 'worker'], ['limit', '5'], ['project', 'foo']]);
  logCalls(s)[1].resolveJSON(200, { events: [] });
  await settle();
  assertExport(s, logCalls(s)[1]);
});

test('无效条件由服务端裁决：400 诊断上横幅，新查询开始即清空旧列表并隐藏旧导出', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  logCalls(s)[0].resolveJSON(200, { events: [ev('旧记录')] });
  await settle();
  assert.ok(textOf(E(s, 'logs-list')).includes('旧记录'), 'precondition: a successful query first');

  E(s, 'logs-since').value = '2026-01-02t15:04:05Z'; // 小写 t：Go time.Parse 不接受
  E(s, 'logs-search').click();
  await settle();
  assert.strictEqual(logCalls(s).length, 2, 'validation belongs to the server, not the page');
  assert.strictEqual(textOf(E(s, 'logs-list')), '', 'a new query clears the stale list immediately');
  assert.strictEqual(E(s, 'logs-export').style.display, 'none',
    'a new query hides the stale export immediately');
  logCalls(s)[1].resolveJSON(400, { error: 'since 不是合法的 RFC3339 时间' });
  await settle();
  const b = E(s, 'logs-banner');
  assert.ok(String(b.className).includes('error') && textOf(b).includes('RFC3339'),
    'the backend diagnosis must be stated clearly');
  assert.strictEqual(E(s, 'logs-export').style.display, 'none',
    'a failed query must not leave a misleading export link');

  E(s, 'logs-since').value = '';
  E(s, 'logs-limit').value = '-1';
  E(s, 'logs-search').click();
  await settle();
  assert.strictEqual(logCalls(s).length, 3);
  logCalls(s)[2].resolveJSON(400, { error: 'limit 需为非负整数' });
  await settle();
  assert.ok(String(E(s, 'logs-banner').className).includes('error') &&
    textOf(E(s, 'logs-banner')).includes('limit'), 'the limit diagnosis likewise');
  assert.strictEqual(E(s, 'logs-export').style.display, 'none');
});

test('日志查询失败：横幅明确报错，且不残留误导性导出链接', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  logCalls(s)[0].resolveJSON(200, { events: [] });
  await settle();
  assert.strictEqual(E(s, 'logs-export').style.display, 'inline');
  E(s, 'logs-project').value = 'bar';
  E(s, 'logs-search').click();
  await settle();
  logCalls(s)[1].resolveJSON(500, { error: 'boom' });
  await settle();
  const b = E(s, 'logs-banner');
  assert.ok(String(b.className).includes('error') && textOf(b).includes('boom'),
    'the failure must be stated clearly on the banner');
  assert.strictEqual(E(s, 'logs-export').style.display, 'none',
    'a failed query must not leave a misleading export link');
});

/* ---- 成果归档状态：日志页与协作视图共享状态解释 ---- */
const artEv = (text, digest, extra) => ev(text, Object.assign({ kind: 'artifact', to: digest || '' }, extra || {}));
const logButtons = (s) => walk(E(s, 'logs-list'), []).filter((n) => n.tagName === 'button');
const pinCalls = (s) => s.fetcher.calls.filter((c) => c.url.includes('/api/logs/artifact/pin'));
/* 真实日志事件只带 e.to / e.text 与归档状态字段，不含 digest/file 键 */
const statusExtra = (a) => {
  const x = {};
  if (a.artifact_status) x.artifact_status = a.artifact_status;
  if (a.artifact_pinned) x.artifact_pinned = a.artifact_pinned;
  return x;
};

function resolveLastLog(s, events) {
  logCalls(s)[logCalls(s).length - 1].resolveJSON(200, { events });
  return settle();
}

async function mountArtifacts(s, artifacts) {
  const rep = report();
  rep.members[0].artifacts = artifacts;
  return mountCard(s, itFor('foo', '12'), rep);
}

const collabArtifactLines = (card) => walk(card, []).filter((n) =>
  String(n.className).split(' ').includes('kv') && textOf(n).includes('共享材料：'));

const STATES = [
  ['legacy (no status)', { digest: 'dflt', file: 'a.txt' }, '在线', true],
  ['online', { digest: 'd-on', file: 'on.txt', artifact_status: 'online' }, '在线', true],
  ['archived', { digest: 'd-arc', file: 'arc.txt', artifact_status: 'archived' }, '已归档', true],
  ['expired', { digest: 'd-exp', file: 'exp.txt', artifact_status: 'expired' }, '已过期', false],
  ['corrupt', { digest: 'd-cor', file: 'cor.txt', artifact_status: 'corrupt' }, '归档损坏', false],
  ['missing', { digest: 'd-mis', file: 'mis.txt', artifact_status: 'missing' }, '文件缺失', false],
];

function artifactLinkOf(cardOrList, file) {
  return walk(cardOrList, []).filter((n) => n.tagName === 'a')
    .find((n) => (n.textContent || '').includes(file));
}

function assertArtifactRow(root, file, label, downloadable, pinned) {
  const t = textOf(root);
  assert.ok(t.includes(file), file + ': filename must always stay visible');
  assert.ok(t.includes(label), file + ': status label「' + label + '」must be shown');
  const link = artifactLinkOf(root, file);
  if (downloadable) {
    assert.ok(link, file + ': valid artifact keeps a download link');
  } else {
    assert.ok(!link, file + ': invalid artifact must not expose a download link');
  }
  if (pinned) assert.ok(t.includes('· 长期保留'), file + ': pinned marker must show');
  else assert.ok(!t.includes('· 长期保留'), file + ': unpinned must not show the pin marker');
}

function assertArtifactHref(href, project, issue, digest) {
  const q = new URLSearchParams(href.split('?')[1]);
  assert.deepEqual([...q], [['project', project], ['issue', issue], ['digest', digest]],
    'artifact URL must carry exactly project/issue/digest, correctly encoded');
}

for (const [name, a, label, ok] of STATES.slice(0, 3)) {
  test('日志成果有效状态可下载并标注「' + label + '」：' + name, async () => {
    const s = makeSandbox();
    E(s, 'logs-project').value = 'foo';
    E(s, 'logs-search').click();
    await settle();
    await resolveLastLog(s, [artEv('f.txt', a.digest, statusExtra(a))]);
    assertArtifactRow(E(s, 'logs-list'), 'f.txt', label, ok, false);
    const link = artifactLinkOf(E(s, 'logs-list'), 'f.txt');
    assertArtifactHref(link.href, 'foo', '12', a.digest);
    assert.ok(logButtons(s).some((b) => (b.textContent || '').includes('长期保留')),
      'a valid unmarked artifact must offer the pin button');
  });
}

for (const [name, a, label] of STATES.slice(3)) {
  test('日志成果失效状态保留文件名并禁止下载：「' + label + '」', async () => {
    const s = makeSandbox();
    E(s, 'logs-project').value = 'foo';
    E(s, 'logs-search').click();
    await settle();
    await resolveLastLog(s, [artEv('f.txt', a.digest, statusExtra(a))]);
    assertArtifactRow(E(s, 'logs-list'), 'f.txt', label, false, false);
    assert.strictEqual(pinCalls(s).length, 0, 'invalid artifacts must not offer pin actions');
    assert.ok(!logButtons(s).some((b) => (b.textContent || '').includes('长期保留')),
      'invalid artifacts must not render a pin button');
  });
}

test('日志成果缺 digest：保留文件名，无下载链接与标记动作', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  await resolveLastLog(s, [artEv('f.txt', '', { artifact_status: 'online' })]);
  assert.ok(textOf(E(s, 'logs-list')).includes('f.txt'), 'filename kept');
  assert.strictEqual(artifactLinkOf(E(s, 'logs-list'), 'f.txt'), undefined, 'no link without digest');
  assert.strictEqual(pinCalls(s).length, 0);
  assert.ok(!logButtons(s).some((b) => (b.textContent || '').includes('长期保留')),
    'missing digest must not render a pin button');
});

test('日志成果长期保留：已标记的显示长期保留且不再提供标记按钮', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  await resolveLastLog(s, [artEv('f.txt', 'd-pin', { artifact_status: 'online', artifact_pinned: true })]);
  assertArtifactRow(E(s, 'logs-list'), 'f.txt', '在线', true, true);
  assert.strictEqual(pinCalls(s).length, 0);
  assert.ok(!logButtons(s).some((b) => (b.textContent || '').includes('长期保留')),
    'already-pinned artifacts must not offer the pin action again');
});

test('日志 archive_phase：缺省在线，compressed 已归档，compacted 已精简', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  await resolveLastLog(s, [
    ev('默认'),
    ev('压缩的', { archive_phase: 'compressed' }),
    ev('精简的', { archive_phase: 'compacted' }),
    ev('在线的', { archive_phase: 'online' }),
  ]);
  const t = textOf(E(s, 'logs-list'));
  assert.ok(t.includes('在线') && t.includes('已归档') && t.includes('已精简'),
    'each event must state its archive phase explicitly');
});

test('日志成果标记长期保留：POST JSON、编码参数、成功后防重复点击', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  await resolveLastLog(s, [artEv('f.txt', 'd/ok 1', { artifact_status: 'online' })]);
  const btn = logButtons(s).find((b) => (b.textContent || '').includes('长期保留'));
  assert.ok(btn, 'a valid unmarked artifact on the log page offers the pin action');
  btn.click();
  await settle();
  assert.strictEqual(pinCalls(s).length, 1, 'one click, one request');
  const call = pinCalls(s)[0];
  const q = new URLSearchParams(call.url.split('?')[1]);
  assert.deepEqual([...q], [['project', 'foo'], ['issue', '12'], ['digest', 'd/ok 1']],
    'pin URL must encode project/issue/digest');
  assert.strictEqual(call.init.method, 'POST');
  assert.strictEqual(call.init.headers['Content-Type'], 'application/json');
  assert.strictEqual(call.init.credentials, 'same-origin', 'pin must use same-origin credentials');
  assert.strictEqual(call.init.body, '{}', 'pin must send a real JSON {} body');
  call.resolveJSON(200, { ok: true });
  await settle();
  assert.ok(btn.disabled, 'a successful pin must disable the button');
  assert.ok((btn.textContent || '').includes('已长期保留'));
  btn.click(); // 防重复：disabled 守卫下不得再发请求
  await settle();
  assert.strictEqual(pinCalls(s).length, 1, 'no duplicate pin request after success');
  const b = E(s, 'logs-banner');
  assert.ok(String(b.className).includes('ok') || textOf(b).includes('长期保留'),
    'success must be stated on the banner');
});

const PIN_FAILURES = [
  [410, { error: 'expired secret detail' }, '已过期'],
  [500, { error: 'corruption secret detail' }, ['归档可能损坏', '暂时无法写入']],
  [403, { error: 'forbidden secret detail' }, '无访问权限'],
  [401, { error: 'unauthorized secret detail' }, '无访问权限'],
  [503, { error: 'other secret detail' }, ''],
];
for (const [status, body, expect] of PIN_FAILURES) {
  test('日志成果标记失败 ' + status + '：安全诊断、可重试、不泄露响应原文', async () => {
    const s = makeSandbox();
    E(s, 'logs-project').value = 'foo';
    E(s, 'logs-search').click();
    await settle();
    await resolveLastLog(s, [artEv('f.txt', 'd-err', { artifact_status: 'online' })]);
    const btn = logButtons(s).find((b) => (b.textContent || '').includes('长期保留'));
    btn.click();
    await settle();
    pinCalls(s)[0].resolveJSON(status, body);
    await settle();
    const b = E(s, 'logs-banner');
    assert.ok(String(b.className).includes('error'), status + ': failure must show an error banner');
    const t = textOf(b);
    assert.ok(!t.includes('secret detail'), status + ': response body must never be shown');
    if (expect) {
      for (const frag of [].concat(expect))
        assert.ok(t.includes(frag), status + ': safe diagnosis must include「' + frag + '」');
    } else assert.ok(t.includes('失败'), status + ': generic safe diagnosis');
    assert.ok(!btn.disabled, status + ': the button must become operable again');
    assert.ok((btn.textContent || '').includes('长期保留'), status + ': label restored');
    btn.click();
    await settle();
    assert.strictEqual(pinCalls(s).length, 2, 'no automatic retry: only the manual click fires');
  });
}

test('日志成果标记网络故障：安全诊断且可重试，不自动重试', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  await resolveLastLog(s, [artEv('f.txt', 'd-net', { artifact_status: 'online' })]);
  const btn = logButtons(s).find((b) => (b.textContent || '').includes('长期保留'));
  btn.click();
  await settle();
  pinCalls(s)[0].reject(new Error('network down'));
  await settle();
  const b = E(s, 'logs-banner');
  assert.ok(String(b.className).includes('error') && textOf(b).includes('失败'));
  assert.ok(!btn.disabled, 'network failure must restore operability');
  assert.strictEqual(pinCalls(s).length, 1, 'no automatic retry');
});

test('日志成果标记 200 但 ok:false：按失败处理，横幅报错且可重试', async () => {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  await resolveLastLog(s, [artEv('f.txt', 'd-okf', { artifact_status: 'online' })]);
  const btn = logButtons(s).find((b) => (b.textContent || '').includes('长期保留'));
  btn.click();
  await settle();
  pinCalls(s)[0].resolveJSON(200, { ok: false });
  await settle();
  const b = E(s, 'logs-banner');
  assert.ok(String(b.className).includes('error'), 'ok:false must be treated as failure');
  assert.ok(textOf(b).includes('失败'), 'ok:false shows a safe failure diagnosis');
  assert.ok(!btn.disabled, 'button must become operable again after ok:false');
  btn.click();
  await settle();
  assert.strictEqual(pinCalls(s).length, 2, 'manual retry after ok:false is allowed');
});

/* 晚到的旧 pin 响应不得覆盖下一次查询的横幅/列表/导出 */
async function pinSetup() {
  const s = makeSandbox();
  E(s, 'logs-project').value = 'foo';
  E(s, 'logs-search').click();
  await settle();
  await resolveLastLog(s, [artEv('f.txt', 'd-late', { artifact_status: 'online' })]);
  const btn = logButtons(s).find((b) => (b.textContent || '').includes('长期保留'));
  btn.click();
  await settle();
  return { s, btn };
}

async function requery(s, events) {
  E(s, 'logs-search').click();
  await settle();
  logCalls(s).at(-1).resolveJSON(200, { events });
  await settle();
}

const lateEvents = [ev('新事件'), artEv('g.txt', 'd-new', { artifact_status: 'online' })];

for (const [name, resolve] of [
  ['成功', (c) => c.resolveJSON(200, { ok: true })],
  ['失败', (c) => c.resolveJSON(500, { error: 'late secret detail' })],
]) {
  test('旧 pin 请求晚到' + name + '：不覆盖下一次查询的横幅、列表与导出', async () => {
    const { s, btn } = await pinSetup();
    const pinCall = pinCalls(s)[0];
    await requery(s, lateEvents);
    resolve(pinCall);
    await settle();
    const b = E(s, 'logs-banner');
    assert.ok(!String(b.className).includes('ok') && !String(b.className).includes('error'),
      'late pin response must not rewrite the query banner class');
    assert.ok(!textOf(b).includes('长期保留') && !textOf(b).includes('secret detail'),
      'late pin response must not overwrite the banner text');
    assert.ok(textOf(E(s, 'logs-list')).includes('新事件') && textOf(E(s, 'logs-list')).includes('g.txt'),
      'new query results must stay intact');
    const exp = E(s, 'logs-export');
    assert.strictEqual(exp.style.display, 'inline', 'export link stays visible');
    assert.ok(exp.href.startsWith('/api/logs/export?'), 'export href stays the query export');
  });
}

for (const [name, events, bannerText] of [
  ['新日志', lateEvents, null],
  ['空列表', [], '暂无日志'],
]) {
  test('旧 pin 请求晚到失败：' + name + '场景下横幅与导出不改变', async () => {
    const { s, btn } = await pinSetup();
    const pinCall = pinCalls(s)[0];
    await requery(s, events);
    pinCall.reject(new Error('late network down'));
    await settle();
    const b = E(s, 'logs-banner');
    if (bannerText) {
      assert.ok(String(b.className).includes('empty') && textOf(b).includes(bannerText),
        'empty-list banner must stay');
    } else {
      assert.ok(!textOf(b).includes('失败') && !textOf(b).includes('secret'),
        'query banner must stay untouched by the late pin failure');
    }
    assert.ok(!textOf(b).includes('长期保留'), 'late pin failure must not touch the banner');
    const exp = E(s, 'logs-export');
    assert.strictEqual(exp.style.display, 'inline', 'export link stays visible');
    assert.ok(exp.href.startsWith('/api/logs/export?'), 'export href unchanged');
  });
}

test('协作成果共享状态解释：有效可下载，失效仅文件名，长期保留标注', async () => {
  const s = makeSandbox();
  const card = await mountArtifacts(s, [
    { digest: 'd1', file: 'a1.txt', round: 1 },
    { digest: 'd2', file: 'a2.txt', artifact_status: 'archived' },
    { digest: 'd3', file: 'a3.txt', artifact_status: 'expired' },
    { digest: 'd4', file: 'a4.txt', artifact_status: 'corrupt', artifact_pinned: true },
    { file: 'a5.txt' },
  ]);
  const lines = collabArtifactLines(card);
  assert.strictEqual(lines.length, 5, 'each artifact renders its own line');
  const t = textOf(card);
  const l1 = artifactLinkOf(card, 'a1.txt');
  assert.ok(l1, 'legacy artifact stays downloadable');
  assertArtifactHref(l1.href, 'foo', '12', 'd1');
  assert.ok(artifactLinkOf(card, 'a2.txt'), 'archived artifact stays downloadable');
  assert.ok(!artifactLinkOf(card, 'a3.txt'), 'expired artifact must not link');
  assert.ok(!artifactLinkOf(card, 'a4.txt'), 'corrupt artifact must not link');
  assert.ok(t.includes('长期保留'), 'pinned marker shows in collaboration view');
  assert.ok(t.includes('a3.txt') && t.includes('a5.txt'), 'filenames always kept');
  assert.ok(!artifactLinkOf(card, 'a5.txt'), 'missing digest must not link');
  assert.ok(textOf(lines[0]).includes('d1'), 'first line must carry the digest d1');
  assert.ok(textOf(lines[0]).includes('第 1 轮'), 'round 1 must be shown on the first line');
});

test('协作视图纯只读：渲染成果不产生任何 pin/POST 请求', async () => {
  const s = makeSandbox();
  await mountArtifacts(s, [{ digest: 'd1', file: 'a1.txt', artifact_status: 'online' }]);
  assert.strictEqual(pinCalls(s).length, 0, 'collaboration view must never POST pin');
  const posts = s.fetcher.calls.filter((c) =>
    c.init && c.init.method && c.init.method !== 'GET');
  assert.strictEqual(posts.length, 0, 'collaboration rendering must stay read-only');
});

test('协作成果特殊字符编码：URLSearchParams 正确编码下载链接', async () => {
  const s = makeSandbox();
  const rep = report({ project: 'a b&c', issue: '3/4' });
  rep.members[0].artifacts = [{ digest: 'd&g=1', file: 'x y.txt' }];
  const card = await mountCard(s, itFor('a b&c', '3/4'), rep);
  const link = artifactLinkOf(card, 'x y.txt');
  assert.ok(link, 'encoded artifact renders a link');
  assertArtifactHref(link.href, 'a b&c', '3/4', 'd&g=1');
});

/* ---- 协作视图顶层 recap 复盘指标 ---- */

test('复盘指标：完整 recap 全量中文渲染，零显示为 0，毫秒耗时适合人读', async () => {
  const s = makeSandbox();
  const rep = report({ recap: {
    phase_ms: { lead: 1200, worker: 0, reviewer: 3400 },
    model_rounds: 3, watchdog_terminations: 0, context_rotations: 2,
    circuit_breaks: 1, queue_drifts: 0,
  } });
  const card = await mountCard(s, itFor('foo', '12'), rep);
  const t = textOf(card);
  assert.ok(t.includes('复盘指标'), 'recap section missing');
  assert.ok(t.includes('角色模型累计耗时') && t.includes('Lead 1.2 秒') &&
    t.includes('Worker 0 毫秒') && t.includes('Reviewer 3.4 秒'),
    'phase_ms must render per role, human-readable, zeros included');
  assert.ok(t.includes('模型轮次：3 次'));
  assert.ok(t.includes('无进展自动中止：0 次'), 'zero must show as 0, never as unknown');
  assert.ok(t.includes('上下文轮换：2 次'));
  assert.ok(t.includes('熔断：1 次'));
  assert.ok(t.includes('合并队列当前连续失败：0 次'), 'queue_drifts is the current failure streak');
  assert.ok(!t.includes('：未知'), 'a complete recap must not claim unknown');
});

test('复盘指标：缺失、null、负数与非安全整数按未知显示；旧报告无 recap 也可见未知', async () => {
  const legacy = await mountCard(makeSandbox(), itFor('foo', '12'), report());
  const t0 = textOf(legacy);
  assert.ok(t0.includes('复盘指标') && t0.includes('未知'),
    'a legacy report without recap must visibly show unknown');
  assert.ok(t0.includes('小明'), 'recap absence must not break the rest of the view');

  const s2 = makeSandbox();
  const card2 = await mountCard(s2, itFor('foo', '12'), report({ recap: {
    phase_ms: { lead: null, worker: 'x' }, // null、损坏与缺失角色一律未知
    model_rounds: 2, watchdog_terminations: -1, circuit_breaks: 1.5,
    context_rotations: 9007199254740992, // 2^53：越界的非安全整数
  } }));
  const t2 = textOf(card2);
  assert.ok(t2.includes('Lead 未知') && t2.includes('Worker 未知') && t2.includes('Reviewer 未知'));
  assert.ok(t2.includes('模型轮次：2 次'), 'present numbers still render');
  assert.ok(t2.includes('无进展自动中止：未知') && t2.includes('上下文轮换：未知') &&
    t2.includes('熔断：未知') && t2.includes('合并队列当前连续失败：未知'),
    'missing, negative and non-safe-integer metrics are unknown, never zero');

  const s3 = makeSandbox();
  const card3 = await mountCard(s3, itFor('foo', '12'), report({ recap: 'toString' }));
  const t3 = textOf(card3);
  assert.ok(t3.includes('复盘指标：未知'), 'a corrupted recap is unknown as a whole');
  assert.ok(!t3.includes('native code') && !t3.includes('function'),
    'prototype values must never render');
  assert.ok(t3.includes('小明'), 'a corrupted recap must not break the report');
});

test('复盘耗时格式：不足 1 秒原值毫秒，秒带毫秒小数，60 秒以上分秒，1 小时以上时分秒', async () => {
  const s = makeSandbox();
  const card = await mountCard(s, itFor('foo', '12'), report({ recap: {
    phase_ms: { lead: 999, worker: 65123, reviewer: 3661000 },
  } }));
  const t = textOf(card);
  assert.ok(t.includes('Lead 999 毫秒') && t.includes('Worker 1 分 5 秒') &&
    t.includes('Reviewer 1 小时 1 分 1 秒'), 'raw ms / min-sec / hour-min-sec');

  const card2 = await mountCard(s, itFor('foo', '12'), report({ recap: {
    phase_ms: { lead: 1234, worker: 60000, reviewer: 3600000 },
  } }));
  const t2 = textOf(card2);
  assert.ok(t2.includes('Lead 1.234 秒') && t2.includes('Worker 1 分 0 秒') &&
    t2.includes('Reviewer 1 小时 0 分 0 秒'), 'exact boundaries: 1s, 1min, 1h');
});

/* 列表卡停滞原因摘要：各受阻/等待/审批/暂停态展示一行脱敏摘要，
   空 detail 安全降级不报错，非停滞态不渲染摘要。 */
test('工单列表卡展示停滞原因摘要：各状态覆盖，空 detail 与超长截断安全降级', async () => {
  const s = makeSandbox();
  const base = itemEntry('foo', '1');
  const mk = (id, over) => Object.assign(itemEntry('foo', id), over);
  const items = [
    mk('1', { status: 'blocked', detail: '等待依赖 #602 完成，暂不领取' }),
    mk('2', { status: 'paused', detail: '已暂停：CI 修复轮次达上限' }),
    mk('3', { status: 'approval', detail: '等待批准合并 PR' }),
    mk('4', { status: 'needs_input', question_id: 'q-1', detail: '' }),
    mk('5', { status: 'blocked', detail: '' }),   // 旧服务端空 detail：按状态给固定占位
    mk('6', { status: 'running', detail: '不应出现在列表摘要' }),
    mk('7', { status: 'needs_input', question_id: 'q-7', detail: '多  \n 行\t空白折叠' }),
    mk('8', { status: 'blocked', detail: '长'.repeat(200) }),
  ];
  s.window.CV.openDiscussion('foo', '1');
  itemsCalls(s).at(-1).resolveJSON(200, { items });
  await settle();
  const cards = s.registry['items-list'].children;
  assert.equal(cards.length, items.length, 'every item renders a card');
  const reasonOf = (card) => walk(card, []).find((n) => String(n.className).includes('reason'));
  assert.equal(textOf(reasonOf(cards[0])), '等待依赖 #602 完成，暂不领取');
  assert.equal(textOf(reasonOf(cards[1])), '已暂停：CI 修复轮次达上限');
  assert.equal(textOf(reasonOf(cards[2])), '等待批准合并 PR');
  assert.equal(textOf(reasonOf(cards[3])), 'Lead 正在等待你的答复，请点开工单处理', 'empty detail waiting falls back');
  assert.equal(textOf(reasonOf(cards[4])), '等待依赖或项目条件满足，暂不领取', 'old-response empty blocked detail falls back to status placeholder');
  assert.ok(!reasonOf(cards[5]), 'running never renders a reason line');
  assert.equal(textOf(reasonOf(cards[6])), '多 行 空白折叠', 'whitespace collapses to one line');
  const long = textOf(reasonOf(cards[7]));
  assert.ok(long.length === 161 && long.endsWith('…'), `long detail truncates to 160+ellipsis, got ${long.length}`);
});

/* 旧服务端响应（未派生摘要）的空 detail：blocked/paused/approval 也按状态
   给清晰占位，不因缺字段报错或留白；敏感内容永远不会从前端拼接。 */
test('旧响应空 detail：各停滞态状态占位安全降级', async () => {
  const s = makeSandbox();
  const mk = (id, over) => Object.assign(itemEntry('foo', id), over);
  const items = [
    mk('1', { status: 'blocked', detail: '' }),
    mk('2', { status: 'paused', detail: '' }),
    mk('3', { status: 'approval', detail: '' }),
    mk('4', { status: 'blocked', detail: null }),
    mk('5', { status: 'paused', detail: '   \n\t  ' }),
  ];
  s.window.CV.openDiscussion('foo', '1');
  itemsCalls(s).at(-1).resolveJSON(200, { items });
  await settle();
  const cards = s.registry['items-list'].children;
  const reasonOf = (card) => walk(card, []).find((n) => String(n.className).includes('reason'));
  assert.equal(textOf(reasonOf(cards[0])), '等待依赖或项目条件满足，暂不领取');
  assert.equal(textOf(reasonOf(cards[1])), '已暂停，等待人工恢复');
  assert.equal(textOf(reasonOf(cards[2])), '等待批准合并 PR');
  assert.equal(textOf(reasonOf(cards[3])), '等待依赖或项目条件满足，暂不领取', 'null detail also falls back');
  assert.equal(textOf(reasonOf(cards[4])), '已暂停，等待人工恢复', 'whitespace-only detail falls back');
});

(async () => {
  let failed = 0;
  for (const [name, fn] of tests) {
    try { await fn(); console.log('ok   -', name); } catch (e) {
      failed++;
      console.error('FAIL -', name);
      console.error('       ', e && e.stack ? e.stack.split('\n').slice(0, 6).join('\n        ') : e && e.message);
    }
  }
  if (failed) { console.error('\n' + failed + ' test(s) failed'); process.exit(1); }
  console.log('\nall ' + tests.length + ' tests passed');
})();

await runRoundStream(); // #603 实时动作流行为测试：随 CI 现有 mjs 入口执行
await runBoardReads(); // #699 留言板谁看过与导出行为测试：随 CI 现有 mjs 入口执行
