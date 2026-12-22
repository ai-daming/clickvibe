import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const dir = path.dirname(fileURLToPath(import.meta.url));
const depgraphSrc = fs.readFileSync(path.join(dir, 'depgraph.js'), 'utf8');

class FakeClassList {
  constructor(el) { this.el = el; }
  _set() { return new Set(String(this.el.className || '').split(/\s+/).filter(Boolean)); }
  _write(s) { this.el.className = Array.from(s).join(' '); }
  add(...names) { const s = this._set(); names.forEach((n) => s.add(n)); this._write(s); }
  remove(...names) { const s = this._set(); names.forEach((n) => s.delete(n)); this._write(s); }
  contains(n) { return this._set().has(n); }
  toggle(n, force) {
    const s = this._set();
    const on = force === undefined ? !s.has(n) : !!force;
    if (on) s.add(n); else s.delete(n);
    this._write(s);
    return on;
  }
}

class FakeEl {
  constructor(tag) {
    this.tagName = String(tag).toUpperCase();
    this.className = '';
    this.dataset = {};
    this.style = {};
    this.attrs = {};
    this.children = [];
    this.listeners = {};
    this._text = '';
    this.classList = new FakeClassList(this);
  }
  set textContent(v) { this._text = String(v ?? ''); this.children = []; }
  get textContent() { return this._text + this.children.map((c) => c.textContent).join(''); }
  appendChild(c) { this.children.push(c); return c; }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k === 'class') this.className = String(v);
  }
  getAttribute(k) { return this.attrs[k]; }
  addEventListener(ev, fn) { (this.listeners[ev] = this.listeners[ev] || []).push(fn); }
  dispatch(ev, arg) { (this.listeners[ev] || []).forEach((fn) => fn(arg || {})); }
  getBoundingClientRect() { return { left: 0, top: 0, right: 0, bottom: 0, width: 0, height: 0 }; }
}

function makeEnv() {
  const doc = {
    createElement: (tag) => new FakeEl(tag),
    createElementNS: (_ns, tag) => new FakeEl(tag),
  };
  const win = {
    CV: {},
    document: doc,
    addEventListener: () => {},
    removeEventListener: () => {},
  };
  win.window = win;
  vm.runInNewContext(depgraphSrc, { window: win, document: doc });
  return { window: win, document: doc, depgraph: win.CV.depgraph };
}

function walk(el, acc = []) {
  acc.push(el);
  for (const c of el.children || []) walk(c, acc);
  return acc;
}

function mkItem(id, over = {}) {
  return Object.assign({
    project: 'clickvibe',
    status: 'running',
    detail: '',
    issue: { id: String(id), title: 'Issue #' + id, body: '' },
  }, over);
}

const tests = [];
const test = (name, fn) => tests.push([name, fn]);

test('真实多父节点 DAG：按最长前置路径分层并分离独立工单', () => {
  const { depgraph } = makeEnv();
  const items = [
    mkItem(627, { status: 'running' }),
    mkItem(628, { status: 'blocked', blocked_by: ['clickvibe#627'] }),
    mkItem(637, { status: 'running' }),
    mkItem(641, { status: 'blocked', blocked_by: ['clickvibe#637'] }),
    mkItem(642, { status: 'blocked', blocked_by: ['clickvibe#637'] }),
    mkItem(643, { status: 'blocked', blocked_by: ['clickvibe#628'] }),
    mkItem(644, { status: 'running' }),
    mkItem(645, { status: 'blocked', blocked_by: ['clickvibe#641'] }),
    mkItem(646, { status: 'blocked', blocked_by: ['clickvibe#628', 'clickvibe#642', 'clickvibe#645'] }),
    mkItem(650, { status: 'blocked', detail: '带排除标签 clickvibe:ignore，暂不领取' }),
    mkItem(652, { status: 'blocked', blocked_by: ['clickvibe#628'] }),
    mkItem(653, { status: 'blocked', blocked_by: ['clickvibe#652'] }),
  ];

  const g = depgraph.buildGraph(items);
  assert.equal(g.hasEdges, true);
  assert.equal(g.connectedCount, 10);
  assert.equal(g.edgeCount, 10);
  assert.equal(g.standalone.map((n) => n.id).join(','), '644,650');
  assert.equal(g.components.length, 1, '646 bridges the 627 and 637 trees into one DAG');

  const cols = g.components[0].columns.map((c) => c.map((n) => n.id));
  assert.deepEqual(Array.from(cols[0]).sort(), ['627', '637']);
  assert.deepEqual(Array.from(cols[1]).sort(), ['628', '641', '642']);
  assert.deepEqual(Array.from(cols[2]).sort(), ['643', '645', '652']);
  assert.deepEqual(Array.from(cols[3]).sort(), ['646', '653']);
});

test('旧服务端回退：无 blocked_by 时从 waiting for dependency 摘要解析依赖边', () => {
  const { depgraph } = makeEnv();
  const items = [
    mkItem(627, { status: 'running' }),
    mkItem(628, { status: 'blocked', detail: 'waiting for dependency: ai-daming/clickvibe#627' }),
    mkItem(652, { status: 'blocked', detail: 'waiting for dependency: #628' }),
  ];
  const g = depgraph.buildGraph(items);
  assert.equal(g.hasEdges, true);
  assert.equal(g.edgeCount, 2);
  assert.deepEqual(Array.from(g.components[0].columns, (c) => Array.from(c, (n) => n.id)), [['627'], ['628'], ['652']]);
});

test('环路安全兜底：循环依赖不死循环且标记回边为 cycle', () => {
  const { depgraph } = makeEnv();
  const items = [
    mkItem(1, { status: 'blocked', blocked_by: ['clickvibe#2'] }),
    mkItem(2, { status: 'blocked', blocked_by: ['clickvibe#1'] }),
  ];
  const g = depgraph.buildGraph(items);
  assert.equal(g.hasEdges, true);
  assert.equal(g.connectedCount, 2);
  assert.equal(g.components[0].edges.filter((e) => e.cycle).length, 1);
});

test('渲染交互：悬停节点高亮完整上下游链路并暗化无关节点，平铺模式退回标准网格', () => {
  const { document, depgraph } = makeEnv();
  const items = [
    mkItem(1, { status: 'running' }),
    mkItem(2, { status: 'blocked', blocked_by: ['clickvibe#1'] }),
    mkItem(3, { status: 'blocked', blocked_by: ['clickvibe#2'] }),
    mkItem(10, { status: 'running' }),
    mkItem(11, { status: 'blocked', blocked_by: ['clickvibe#10'] }),
    mkItem(99, { status: 'running' }),
  ];
  const root = document.createElement('div');
  const clicked = [];
  const opts = {
    mode: 'tree',
    statusBadge: (it) => {
      const b = document.createElement('span');
      b.className = 'badge ' + it.status;
      b.textContent = it.status;
      return b;
    },
    stallLine: (it) => it.detail || '',
    onSelect: (it) => clicked.push(it.issue.id),
  };

  const res = depgraph.render(root, items, opts);
  assert.equal(res.mode, 'tree');
  assert.equal(root.className, 'dep-view');

  const all = walk(root);
  const paths = all.filter((n) => n.tagName === 'PATH' && n.classList.contains('dep-edge'));
  assert.equal(paths.length, 3, 'every dependency edge renders an SVG path');
  assert.ok(paths.every((p) => String(p.getAttribute('d') || '').startsWith('M ')));

  const node2 = all.find((n) => n.dataset && n.dataset.nodeKey === 'clickvibe#2');
  const node1 = all.find((n) => n.dataset && n.dataset.nodeKey === 'clickvibe#1');
  const node3 = all.find((n) => n.dataset && n.dataset.nodeKey === 'clickvibe#3');
  const node10 = all.find((n) => n.dataset && n.dataset.nodeKey === 'clickvibe#10');
  assert.ok(node1 && node2 && node3 && node10);

  node2.dispatch('mouseenter');
  assert.equal(node2.classList.contains('is-focus'), true);
  assert.equal(node1.classList.contains('is-upstream'), true);
  assert.equal(node3.classList.contains('is-downstream'), true);
  assert.equal(node10.classList.contains('is-dimmed'), true);

  node2.dispatch('mouseleave');
  assert.equal(node10.classList.contains('is-dimmed'), false);

  node2.dispatch('click');
  assert.deepEqual(clicked, ['2']);

  // 切到平铺模式：全部工单以标准 .grid 渲染
  const flatRes = depgraph.render(root, items, Object.assign({}, opts, { mode: 'flat' }));
  assert.equal(flatRes.mode, 'flat');
  assert.equal(root.className, 'grid');
  assert.equal(root.children.length, items.length);
});

test('无依赖边时自动退回平铺网格', () => {
  const { document, depgraph } = makeEnv();
  const root = document.createElement('div');
  const res = depgraph.render(root, [mkItem(1), mkItem(2)], {
    mode: 'tree',
    statusBadge: () => document.createElement('span'),
    stallLine: () => '',
    onSelect: () => {},
  });
  assert.equal(res.mode, 'flat');
  assert.equal(res.hasEdges, false);
  assert.equal(root.className, 'grid');
  assert.equal(root.children.length, 2);
});

let failed = 0;
for (const [name, fn] of tests) {
  try {
    fn();
    console.log('ok   -', name);
  } catch (e) {
    failed++;
    console.error('FAIL -', name);
    console.error('       ', e && e.stack ? e.stack.split('\n').slice(0, 6).join('\n        ') : e);
  }
}
if (failed) {
  console.error('\n' + failed + ' test(s) failed');
  process.exit(1);
}
console.log('\nall ' + tests.length + ' tests passed');
