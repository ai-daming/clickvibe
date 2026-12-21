#!/usr/bin/env node
/* 存储与回收视图前端行为测试（无第三方依赖）：在受控 DOM / fetch / 时钟沙箱
   中执行 console.js 与 storage.js 的真实源码，验证只读 GET /api/storage
   契约、全局总量与各目录份额、按日历日的 7 天趋势、回收事实、告警真实
   可见性、失败清理（不泄露响应原文）、隐藏恢复与可见性生命周期。
   运行：node apps/internal/connector/storage_test.mjs */
import { readFileSync } from 'node:fs';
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
    setInterval(fn, ms) { const id = ++seq; timers.set(id, { fn, at: now + (ms || 0), every: ms || 0 }); return id; },
    clearInterval(id) { timers.delete(id); },
    advance(ms) {
      now += ms;
      [...timers.entries()].filter(([, t]) => t.at <= now)
        .forEach(([id, t]) => {
          if (t.every !== undefined) t.at += t.every; else timers.delete(id);
          t.fn();
        });
    },
  };
}

/* 在同一上下文里依次执行 console.js 与 storage.js 的真实源码。 */
function makeSandbox() {
  const doc = makeDocument();
  const f = makeFetch();
  const clock = makeClock();
  const window = { CV: {}, document: doc };
  const sandbox = {
    window, document: doc, CV: window.CV,
    fetch: f.fetch,
    setTimeout: clock.setTimeout, clearTimeout: clock.clearTimeout,
    setInterval: clock.setInterval, clearInterval: clock.clearInterval,
    AbortController, DOMException,
  };
  vm.createContext(sandbox);
  vm.runInContext(readFileSync(path.join(dir, 'console.js'), 'utf8'), sandbox, { filename: 'console.js' });
  vm.runInContext(readFileSync(path.join(dir, 'storage.js'), 'utf8'), sandbox, { filename: 'storage.js' });
  return { window, doc, fetcher: f, clock };
}

const settle = async () => { for (let i = 0; i < 4; i++) await new Promise((r) => setImmediate(r)); };
const textOf = (n) => (n.children || []).reduce((s, c) => s + ' ' + textOf(c), n.textContent || '');
const walk = (n, out = []) => { out.push(n); (n.children || []).forEach((c) => walk(c, out)); return out; };
const fireVisibility = (s) => (s.doc.listeners.visibilitychange || []).forEach((fn) => fn());
const storageCalls = (f) => f.calls.filter((c) => c.url === '/api/storage');

/* ---- 契约冻结的完整样例：与 Server storageView 的真实 JSON 字段一致 ---- */
const RUNNER = {
  id: 'a1b2c3d4e5f60718', at: '2026-12-20T00:05:00Z', stale: false,
  admin_bytes: 100, admin_state: 'measured',
  workspaces: [
    { label: 'task-12', kind: 'workspace', bytes: 60, state: 'measured',
      age_seconds: 10800, confirmed_dead: true },
    { label: 'task-13', kind: 'workspace', bytes: 20, state: 'estimated',
      age_seconds: 60, confirmed_dead: false },
  ],
  build_cache: { label: 'go-build', kind: 'build_cache', bytes: 30,
    state: 'measured', age_seconds: 0, confirmed_dead: false,
    counted_in_admin: true },
  disk: { state: 'measured', total_bytes: 1000, free_bytes: 500,
    inodes_total: 100, inodes_free: 50 },
  consecutive_failures: 1, last_failure: 'reclaim failed: lock held',
  last_reclaim_at: '2026-12-19T00:00:00Z', freed_bytes: 40, truncated: false,
};
const SAMPLE = {
  generated_at: '2026-12-20T00:10:00Z',
  total_bytes: 330, total_state: 'measured',
  runners: [RUNNER],
  server: {
    at: '2026-12-20T00:00:00Z', stale: false, total_bytes: 200, state: 'measured',
    dirs: [
      { label: 'projects', kind: 'dir', bytes: 120, state: 'measured', share_pct: 36.4 },
      { label: 'state', kind: 'dir', bytes: 80, state: 'measured', share_pct: 24.2 },
    ],
  },
  deploy: { at: '2026-12-18T00:00:00Z', freed_bytes: 5, reclaimable_bytes: 7,
    consecutive_failures: 0, reason: 'ok', stale: false },
  git: { 'git.json': { at: '2026-12-19T12:00:00Z', freed_bytes: null,
    reclaimable_bytes: null, consecutive_failures: 3, reason: 'prune failed', stale: false } },
  trend: [
    { at: '2026-12-16T08:00:00Z', total_bytes: 300, admin_bytes: 300,
      build_cache_bytes: 30, disk_used_pct: 50, inode_used_pct: 50 },
    { at: '2026-12-16T12:00:00Z', total_bytes: 400, admin_bytes: 400,
      build_cache_bytes: 31, disk_used_pct: 51, inode_used_pct: 52 },
    { at: '2026-12-18T09:00:00Z', total_bytes: 500, admin_bytes: 500,
      build_cache_bytes: 32, disk_used_pct: 52, inode_used_pct: 53 },
    { at: '2026-12-20T00:00:00Z', total_bytes: 600, admin_bytes: 600,
      build_cache_bytes: 33, disk_used_pct: 53, inode_used_pct: 54 },
  ],
  alerts: [
    { kind: 'reclaim_failures', label: 'git.json', detail: '连续失败 3 次：prune failed' },
    { kind: 'deployment', label: 'release-gc', detail: '最近部署清理失败' },
  ],
  notes: ['排除共享对象目录。'],
};

/* 激活「存储与回收」标签（走 console.js 的真实 tab 接线）并返回沙箱。 */
async function openStorage(initial) {
  const s = makeSandbox();
  s.doc.registry['tab-storage'].click();
  assert.strictEqual(storageCalls(s.fetcher).length, 1,
    'opening the tab must issue exactly one request');
  storageCalls(s.fetcher)[0].resolveJSON(200, initial ?? SAMPLE);
  await settle();
  return s;
}

const tests = [];
const test = (name, fn) => tests.push([name, fn]);

test('读取契约：独立 fetch 只读 GET /api/storage，no-store，同源凭据', async () => {
  const s = await openStorage();
  const call = storageCalls(s.fetcher)[0];
  assert.strictEqual(call.init.method, 'GET');
  assert.strictEqual(call.init.body, undefined);
  assert.strictEqual(call.init.cache, 'no-store');
  assert.strictEqual(call.init.credentials, 'same-origin');
});

test('渲染全部契约字段：全局总量、Server 目录份额、Runner 明细与回收事实', async () => {
  const s = await openStorage();
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('330 B'), 'global total missing');
  assert.ok(t.includes('实测'), 'total state missing');
  assert.ok(t.includes('projects') && t.includes('36.4%'), 'server dir share missing');
  assert.ok(t.includes('state') && t.includes('24.2%'), 'second server dir share missing');
  assert.ok(t.includes('a1b2c3d4e5f60718'), 'runner id missing');
  assert.ok(t.includes('100 B'), 'runner admin bytes missing');
  assert.ok(t.includes('磁盘空间使用率') && t.includes('50%'), 'disk pct missing');
  assert.ok(t.includes('inode 使用率') && t.includes('50%'), 'inode pct missing');
  assert.ok(t.includes('task-12') && t.includes('确认失效残留'), 'dead residue missing');
  assert.ok(t.includes('60 B'), 'workspace bytes missing');
  assert.ok(t.includes('go-build') && t.includes('30 B'), 'build cache missing');
  assert.ok(t.includes('连续回收失败') && t.includes('reclaim failed: lock held'),
    'runner reclaim failures missing');
  assert.ok(t.includes('最近回收') && t.includes('实际释放') && t.includes('40 B'),
    'runner reclaim fact missing');
  assert.ok(t.includes('部署回收') && t.includes('7 B'), 'deploy reclaimable missing');
  assert.ok(t.includes('Git 维护回收') && t.includes('git.json') && t.includes('连续失败 3 次'),
    'git reclaim fact missing');
  assert.ok(t.includes('排除共享对象目录。'), 'notes missing');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
  assert.ok(s.doc.registry['storage-meta'].textContent.includes('更新于'));
});

test('告警真实可见性回归：告警条目不得落入默认 display:none 的 banner 类，deployment 单条也展示', async () => {
  const s = await openStorage();
  const body = s.doc.registry['storage-body'];
  const t = textOf(body);
  assert.ok(t.includes('自动回收连续失败达到 3 次'), 'alert kind text missing');
  assert.ok(t.includes('git.json') && t.includes('连续失败 3 次：prune failed'),
    'alert detail missing');
  assert.ok(t.includes('部署清理') && t.includes('release-gc') && t.includes('最近部署清理失败'),
    'deployment alert missing');
  // 真实 CSS 中 .banner 默认 display:none：告警绝不能用这个类承载。
  const hidden = walk(body, []).filter((e) => String(e.className || '').split(/\s+/).includes('banner'));
  assert.strictEqual(hidden.length, 0, 'alerts must not use the CSS-hidden banner class');
  const visible = walk(body, []).filter((e) => String(e.className || '').includes('alertline'));
  assert.ok(visible.length >= 2, 'each alert must render in a visible alertline element');
});

test('趋势按日历日：每个实际采集日各展示当天最后一个有效样本，覆盖天数与缺失如实标注', async () => {
  const s = await openStorage();
  const t = textOf(s.doc.registry['storage-body']);
  for (const [iso, bytes] of [
    ['2026-12-16T12:00:00Z', '400 B'], // 当天最后一个样本，而非第一个
    ['2026-12-18T09:00:00Z', '500 B'],
    ['2026-12-20T00:00:00Z', '600 B'],
  ]) {
    const day = new Date(iso).toLocaleDateString();
    assert.ok(t.includes(day), 'day row missing for ' + day);
    assert.ok(t.includes(bytes), 'day total missing for ' + day);
  }
  assert.ok(t.includes('400 B →') || /400 B/.test(t), 'must show last sample not first (300 B)');
  assert.ok(!t.includes('300 B'), 'first sample of the day must not be shown as the day value');
  assert.ok(t.includes('覆盖天数：3/7 天'), 'coverage days missing');
  assert.ok(t.includes('缺失'), 'missing days must be stated');
  assert.ok(t.includes('构建缓存') && t.includes('31 B') && t.includes('33 B'),
    'per-day build cache missing');
});

test('趋势旧字段兼容：只有 admin_bytes 的历史点按现有后端结构读取', async () => {
  const legacy = JSON.parse(JSON.stringify(SAMPLE));
  legacy.trend = legacy.trend.map(({ total_bytes, ...rest }) => rest); // 只留 admin_bytes
  const s = await openStorage(legacy);
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('400 B') && t.includes('500 B') && t.includes('600 B'),
    'legacy admin_bytes must still render per-day totals');
  assert.ok(t.includes('覆盖天数：3/7 天'));
});

test('Go nil 序列化为 null 的合法空态：runners/git/deploy/trend/alerts 为 null 不报畸形', async () => {
  const s = await openStorage({
    generated_at: '2026-12-20T00:10:00Z',
    total_bytes: 0, total_state: 'unknown',
    runners: null, server: null, deploy: null, git: null,
    trend: null, alerts: null,
  });
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('尚无 Runner'), 'empty runner state missing');
  assert.ok(t.includes('未知'), 'unknown total state must be shown, not a fake zero-measured');
  assert.ok(t.includes('历史趋势数据不足') || t.includes('缺失'), 'trend empty state missing');
  assert.ok(t.includes('尚无回收事实记录'), 'reclaim empty state missing');
  assert.ok(t.includes('当前无告警'), 'alerts empty state missing');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('可选新字段缺失时优雅降级：无 total/server/last_reclaim_at/freed/truncated 仍完整渲染', async () => {
  const minimal = {
    generated_at: '2026-12-20T00:10:00Z',
    runners: [{
      id: 'ffeeddccbbaa0011', at: '2026-12-20T00:05:00Z', stale: false,
      admin_bytes: 10, admin_state: 'measured', workspaces: [],
      disk: { state: 'measured', total_bytes: 100, free_bytes: 50,
        inodes_total: 10, inodes_free: 5 },
      consecutive_failures: 0,
    }],
    deploy: { at: '2026-12-18T00:00:00Z', freed_bytes: null, reclaimable_bytes: null,
      consecutive_failures: 0, reason: 'ok', stale: false },
    git: {},
    trend: [{ at: '2026-12-20T00:00:00Z', admin_bytes: 10, build_cache_bytes: 0,
      disk_used_pct: 50, inode_used_pct: 50 }],
    alerts: [],
  };
  const s = await openStorage(minimal);
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('ffeeddccbbaa0011'), 'runner must render');
  assert.ok(t.includes('10 B'), 'admin bytes must render');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('HTTP 失败：清空旧画面、固定文案加数字码、重试，绝不泄露服务端原文', async () => {
  const s = await openStorage();
  s.doc.registry['storage-refresh'].click();
  storageCalls(s.fetcher)[1].resolveJSON(503, { error: 'private-data-must-not-appear' });
  await settle();
  assert.strictEqual(storageCalls(s.fetcher)[1].jsonRead, false,
    'non-2xx body must not be parsed');
  assert.strictEqual(textOf(s.doc.registry['storage-body']).trim(), '',
    'stale snapshot must be cleared so failure cannot look healthy');
  const banner = s.doc.registry['storage-banner'];
  assert.ok(String(banner.className).includes('error'), 'failure must raise the error banner');
  const t = textOf(banner);
  assert.ok(t.includes('HTTP 503'), 'fixed message with numeric status, got: ' + t);
  assert.ok(!t.includes('private-data-must-not-appear'), 'must never leak the raw payload');
  const retry = walk(banner, []).find((e) => e.tagName === 'button' && e.textContent === '重试');
  assert.ok(retry, 'failure must provide a retry button');
  assert.ok(!s.doc.registry['storage-meta'].textContent.includes('更新于'),
    'stale updated-at must go');
  retry.click();
  assert.strictEqual(storageCalls(s.fetcher).length, 3, 'retry must issue a fresh request');
  storageCalls(s.fetcher)[2].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['storage-body']).includes('a1b2c3d4'));
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('200 但 JSON 解析失败也清空旧画面并报格式异常', async () => {
  const s = await openStorage();
  s.doc.registry['storage-refresh'].click();
  storageCalls(s.fetcher)[1].resolveBadJSON(200);
  await settle();
  assert.strictEqual(textOf(s.doc.registry['storage-body']).trim(), '');
  assert.ok(String(s.doc.registry['storage-banner'].className).includes('error'));
  assert.ok(textOf(s.doc.registry['storage-banner']).includes('格式异常'));
});

test('畸形字段：负数、小数、无效日期与未知状态都清除旧画面', async () => {
  const bads = [
    ['负数总占用', (d) => { d.total_bytes = -5; }],
    ['负数目录字节', (d) => { d.runners[0].admin_bytes = -1; }],
    ['小数工作区字节', (d) => { d.runners[0].workspaces[0].bytes = 1.5; }],
    ['无效采集时间', (d) => { d.runners[0].at = 'not-a-date'; }],
    ['未知管理目录状态', (d) => { d.runners[0].admin_state = 'toString'; }],
    ['无效趋势时间', (d) => { d.trend[0].at = 'nope'; }],
    ['负数趋势字节', (d) => { d.trend[0].total_bytes = -3; d.trend[0].admin_bytes = -3; }],
    ['无效回收时间', (d) => { d.git['git.json'].at = 42; }],
    ['告警字段类型不符', (d) => { d.alerts[0].detail = { x: 1 }; }],
    ['server 目录负字节', (d) => { d.server.dirs[0].bytes = -8; }],
  ];
  for (const [name, mutate] of bads) {
    const s = await openStorage();
    const bad = JSON.parse(JSON.stringify(SAMPLE));
    mutate(bad);
    s.doc.registry['storage-refresh'].click();
    storageCalls(s.fetcher)[1].resolveJSON(200, bad);
    await settle();
    assert.strictEqual(textOf(s.doc.registry['storage-body']).trim(), '',
      name + ' must clear the snapshot');
    assert.ok(String(s.doc.registry['storage-banner'].className).includes('error'),
      name + ' must error');
    assert.ok(textOf(s.doc.registry['storage-banner']).includes('格式异常'));
  }
});

test('超时（含 body 悬挂）：清空旧画面并提示响应超时', async () => {
  const s = await openStorage();
  s.doc.registry['storage-refresh'].click();
  storageCalls(s.fetcher)[1].hangBodyJSON(200);
  s.clock.advance(11000); // 响应头已到、body 悬挂，快进触发 abort
  await settle();
  assert.strictEqual(textOf(s.doc.registry['storage-body']).trim(), '');
  const banner = s.doc.registry['storage-banner'];
  assert.ok(String(banner.className).includes('error'));
  assert.ok(textOf(banner).includes('响应超时'), 'got: ' + textOf(banner));

  const s2 = await openStorage();
  s2.doc.registry['storage-refresh'].click();
  s2.clock.advance(11000); // 请求整体悬挂
  await settle();
  assert.ok(textOf(s2.doc.registry['storage-banner']).includes('响应超时'));
});

test('延迟超时不误伤新请求：旧定时器不得中止替换后的在途请求', async () => {
  const s = await openStorage();
  s.doc.registry['storage-refresh'].click(); // 请求 2（悬挂）
  s.clock.advance(5000);
  s.doc.registry['storage-refresh'].click(); // 请求 3（新计票、新控制器）
  s.clock.advance(6000); // 请求 2 的超时点已过
  await settle();
  assert.ok(!storageCalls(s.fetcher)[2].settled,
    'the stale timeout must not abort the replacement request');
  storageCalls(s.fetcher)[2].resolveJSON(200, SAMPLE);
  await settle();
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty',
    'no phantom error from the stale timer');
  assert.ok(textOf(s.doc.registry['storage-body']).includes('a1b2c3d4'));
});

test('晚到响应作废：连点刷新后旧响应不得覆盖新快照，也无幽灵错误', async () => {
  const s = makeSandbox();
  s.doc.registry['tab-storage'].click(); // 请求 1（悬挂，随后被中止）
  s.doc.registry['storage-refresh'].click(); // 请求 2（新计票）
  const calls = storageCalls(s.fetcher);
  assert.strictEqual(calls.length, 2);
  calls[1].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['storage-body']).includes('a1b2c3d4'));
  calls[0].resolveJSON(200, SAMPLE); // 迟到（已被中止，应为无操作）
  await settle();
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty', 'no phantom error');
});

test('切走标签页：停止定时与在途请求、不再唤醒、切回立即刷新', async () => {
  const s = await openStorage();
  s.doc.registry['tab-status'].click(); // setStorageActive(false) → 停止
  await settle();
  s.clock.advance(30000);
  assert.strictEqual(storageCalls(s.fetcher).length, 1,
    'background must not wake up the storage view');
  s.doc.registry['tab-storage'].click(); // 切回 → 立即刷新
  assert.strictEqual(storageCalls(s.fetcher).length, 2, 'returning must refresh immediately');
  storageCalls(s.fetcher)[1].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['storage-body']).includes('a1b2c3d4'));
});

test('浏览器隐藏后恢复可见：中止在途、停止轮询、恢复后立即刷新（不永久停摆）', async () => {
  const s = await openStorage();
  s.doc.registry['storage-refresh'].click(); // 在途请求
  s.doc.hidden = true;
  fireVisibility(s);
  await settle();
  assert.ok(storageCalls(s.fetcher)[1].settled, 'in-flight request must be aborted on hide');
  assert.ok(!String(s.doc.registry['storage-banner'].className).includes('error'), 'no phantom error');
  s.clock.advance(60000);
  assert.strictEqual(storageCalls(s.fetcher).length, 2, 'hidden must not poll');
  s.doc.hidden = false;
  fireVisibility(s);
  await settle();
  assert.strictEqual(storageCalls(s.fetcher).length, 3,
    'becoming visible must refresh immediately');
  storageCalls(s.fetcher)[2].resolveJSON(200, SAMPLE);
  await settle();
  assert.ok(textOf(s.doc.registry['storage-body']).includes('a1b2c3d4'));
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('自动刷新：成功后按周期再次拉取', async () => {
  const s = await openStorage();
  s.clock.advance(30000);
  await settle();
  assert.strictEqual(storageCalls(s.fetcher).length, 2, 'auto refresh must poll again');
  storageCalls(s.fetcher)[1].resolveJSON(200, SAMPLE);
  await settle();
  s.clock.advance(30000);
  await settle();
  assert.strictEqual(storageCalls(s.fetcher).length, 3, 'polling must continue');
});

test('XSS 安全：不可信字段只按文本渲染，不产生元素、不执行', async () => {
  const evil = JSON.parse(JSON.stringify(SAMPLE));
  evil.runners[0].id = '<img src=x onerror=window.__pwned=1>';
  evil.server.dirs[0].label = '<script>window.__pwned=1</script>';
  evil.alerts[0].detail = '"><svg onload=window.__pwned=1>';
  evil.git = { '<b>evil</b>': evil.git['git.json'] };
  const s = await openStorage(evil);
  const tags = walk(s.doc.registry['storage-body'], []).map((e) => e.tagName);
  for (const dangerous of ['img', 'script', 'svg', 'b']) {
    assert.ok(!tags.includes(dangerous), 'must never create <' + dangerous + '> from data');
  }
  assert.ok(textOf(s.doc.registry['storage-body']).includes('<img src=x onerror=window.__pwned=1>'),
    'data must stay visible as plain text');
  assert.strictEqual(s.window.__pwned, undefined);
});

/* ---- #597 审查补充：无测量不显示 0 B、原因中文解释、份额与滞留时长、
   运行目录命名、受限空列表、趋势服务日口径与向前兼容 ---- */

const reasonTexts = (t) => [
  ['计入外层目录', 'counted in enclosing scope'],
  ['目录不存在', 'missing'],
  ['遍历失败', 'walk failed'],
].filter(([zh, raw]) => t.includes(zh) && t.includes(raw));

test('无测量不显示 0 B：unknown/missing/excluded 只显示状态与原因', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.total_bytes = 0; d.total_state = 'unknown';
  d.server.dirs = [
    { label: 'projects', kind: 'dir', bytes: 0, state: 'excluded', reason: 'counted in enclosing scope' },
    { label: 'state', kind: 'dir', bytes: 0, state: 'missing', reason: 'missing' },
  ];
  const r = d.runners[0];
  r.admin_bytes = 0; r.admin_state = 'unknown';
  r.workspaces = [{ label: 'task-12', kind: 'workspace', bytes: 0, state: 'unknown',
    age_seconds: 0, confirmed_dead: false, reason: 'walk failed' }];
  delete r.build_cache;
  const s = await openStorage(d);
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(!/(^|[^0-9])0 B/.test(t), 'unmeasured zeros must not render as 0 B, got: ' + t);
  assert.strictEqual(reasonTexts(t).length, 3,
    'common protection reasons must get a Chinese explanation while keeping the raw reason');
  assert.ok(t.includes('未知'), 'unknown states must still be stated');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('确认失效残留显示滞留时长；工作区与构建缓存展示占运行目录份额并注明嵌套', async () => {
  const s = await openStorage();
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('已滞留 3 小时'), 'dead residue age must be shown, got: ' + t);
  assert.ok(t.includes('占运行目录 60%'), 'workspace share of admin bytes missing');
  assert.ok(t.includes('占运行目录 30%'), 'build cache share of admin bytes missing');
  assert.ok(t.includes('嵌套') && t.includes('重复累加'),
    'nested shares must be annotated as separate, not re-added into the total');
  const bc = JSON.parse(JSON.stringify(SAMPLE));
  bc.runners[0].build_cache = { label: 'go-build', kind: 'go_build_cache', bytes: 0,
    state: 'unknown', age_seconds: 0, confirmed_dead: false, reason: 'walk failed' };
  const s2 = await openStorage(bc);
  const t2 = textOf(s2.doc.registry['storage-body']);
  assert.ok(t2.includes('遍历失败') && t2.includes('walk failed'),
    'build cache must surface its reason');
  assert.ok(!/(^|[^0-9])0 B/.test(t2), 'unknown build cache must not render 0 B');
});

test('Runner 运行目录命名、暂无回收时间与实际释放未知', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.runners[0].last_reclaim_at = null;
  d.runners[0].freed_bytes = null;
  d.git['git.json'].freed_bytes = null;
  const s = await openStorage(d);
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('运行目录总占用'), 'admin_bytes must be labelled as the runtime dir');
  assert.ok(!t.includes('尚未运行'), 'null last_reclaim_at must not claim it never ran');
  assert.ok(t.includes('暂无回收时间'), 'null last_reclaim_at wording missing');
  assert.ok(t.split('实际释放未知').length - 1 >= 2,
    'unknown freed amount must be stated as 实际释放未知 in both the runner card and git facts');
});

test('空工作区清单不可断言无残留：截断或采集未知/过期时改为受限说明', async () => {
  const tr = JSON.parse(JSON.stringify(SAMPLE));
  tr.runners[0].truncated = true; tr.runners[0].workspaces = [];
  const s1 = await openStorage(tr);
  const t1 = textOf(s1.doc.registry['storage-body']);
  assert.ok(!t1.includes('当前没有任务工作区残留'),
    'a truncated listing must not claim there is no residue');
  assert.ok(t1.includes('不能确认'), 'limited listing must say so');
  const st = JSON.parse(JSON.stringify(SAMPLE));
  st.runners[0].admin_state = 'unknown'; st.runners[0].workspaces = [];
  const s2 = await openStorage(st);
  const t2 = textOf(s2.doc.registry['storage-body']);
  assert.ok(!t2.includes('当前没有任务工作区残留'));
  assert.ok(t2.includes('不能确认'));
});

test('估算表述中性：不把估算仅归因于硬链接', async () => {
  const s = await openStorage();
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(!t.includes('硬链接'), 'estimate wording must stay neutral, got: ' + t);
  assert.ok(t.includes('估算'), 'estimate state must still be labelled');
});

test('趋势向前兼容：total/disk/cache/inode state 字段与 null 数值展示未知，整页不报错', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.trend = [
    { at: '2026-12-16T12:00:00Z', total_bytes: 400, build_cache_bytes: null,
      cache_state: 'unknown', disk_used_pct: null, disk_state: 'unknown',
      inode_used_pct: null, inode_state: 'unknown' },
    { at: '2026-12-20T00:00:00Z', total_bytes: null, total_state: 'unknown',
      build_cache_bytes: null, disk_used_pct: null, inode_used_pct: null },
  ];
  const s = await openStorage(d);
  const t = textOf(s.doc.registry['storage-body']);
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty',
    'forward-compatible data must not break the whole page');
  assert.ok(t.includes('400 B'), 'measured total must render');
  assert.ok(t.includes('构建缓存 未知') && t.includes('磁盘 未知') && t.includes('inode 未知'),
    'null trend values must render as 未知, not fake 0%, got: ' + t);
  assert.ok(!/(磁盘|inode) 0%/.test(t), 'no fabricated zero percent for unknown trend data');
  assert.ok(t.includes('覆盖天数：2/7 天'));
});

test('趋势按采集时间的原时区分日：不随浏览器时区漂移（+08:00 样本）', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.generated_at = '2026-12-20T03:10:00+08:00';
  d.trend = [
    { at: '2026-12-19T16:30:00+08:00', total_bytes: 300, build_cache_bytes: 30,
      disk_used_pct: 50, inode_used_pct: 50 },
    { at: '2026-12-20T02:00:00+08:00', total_bytes: 400, build_cache_bytes: 31,
      disk_used_pct: 51, inode_used_pct: 52 },
  ];
  const s = await openStorage(d);
  // 桩 DOM 中父节点 textContent 恒为空：先找叶子标题，再取其父卡片。
  const trendTitle = walk(s.doc.registry['storage-body'], []).find((n) =>
    !n.children.length && (n.textContent || '') === '最近 7 天趋势（每日最后一个有效样本）');
  const card = trendTitle.parent;
  const rowFor = (label) => {
    const leaf = walk(card, []).find((n) => !n.children.length &&
      String(n.textContent || '').indexOf(label) === 0);
    return leaf ? leaf.parent : null;
  };
  const d19 = new Date(2026, 11, 19).toLocaleDateString();
  const d20 = new Date(2026, 11, 20).toLocaleDateString();
  assert.ok(textOf(rowFor(d19)).includes('300 B'),
    'Dec 19 service-day sample must stay on Dec 19, got: ' + textOf(card));
  assert.ok(textOf(rowFor(d20)).includes('400 B'),
    'Dec 20 service-day sample must stay on Dec 20 in every browser timezone');
  assert.ok(textOf(card).includes('覆盖天数：2/7 天'));
});

test('告警按真实 API 形状呈现简体中文：保留编号/ID/项目名与数值，容量实际与阈值可读', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.alerts = [
    { kind: 'workspace', label: 'claim#12ab…', detail: 'measured 5.2 GiB over 5 GiB' },
    { kind: 'dead_residue', label: 'session#0123456789abcdef0123456789abcdef',
      detail: 'lockless pure module-cache residue past the grace bound' },
    { kind: 'reclaim_failures', label: 'runner a1b2…', detail: 'reclaim failed: lock held' },
    { kind: 'disk', label: 'disk space', detail: 'measured usage 85.3% over 80%' },
    { kind: 'disk', label: 'inodes', detail: 'measured usage 82.4% over 80%' },
    { kind: 'admin_total', label: 'admin directory', detail: 'measured 31.4 GiB over 30 GiB (largest: projects)' },
    { kind: 'reclaim_failures', label: 'git myproj', detail: 'prune failed' },
    { kind: 'deployment', label: 'release-gc', detail: '部署清理失败：仓库不可用' },
    { kind: 'reclaim_failures', label: 'git otherproj', detail: 'unrecognised failure text' },
  ];
  const s = await openStorage(d);
  const t = textOf(s.doc.registry['storage-body']);
  // 容量：实际值与阈值都要可读
  assert.ok(t.includes('实测 5.2 GiB，超过阈值 5 GiB'), 'measured-over-threshold GiB missing, got: ' + t);
  assert.ok(t.includes('实测 31.4 GiB，超过阈值 30 GiB（最大实测目录：projects）'),
    'admin total alert must name actual, threshold and largest dir');
  assert.ok(t.includes('实测使用率 85.3%，超过阈值 80%'), 'disk pct actual/threshold missing');
  assert.ok(t.includes('实测使用率 82.4%，超过阈值 80%'), 'inode pct actual/threshold missing');
  // 任务会话编号与 Runner ID 原样保留
  assert.ok(t.includes('claim#12ab…') && t.includes('session#0123456789abcdef0123456789abcdef'),
    'task session labels must stay verbatim');
  assert.ok(t.includes('a1b2…'), 'runner id must stay verbatim');
  // 项目名保留：git 前缀译成中文但项目名原样
  assert.ok(t.includes('Git 项目 myproj'), 'project name must stay verbatim');
  assert.ok(t.includes('Git 项目 otherproj'));
  // 已知英文原因给出中文并保留原文以便对账
  assert.ok(t.includes('超过宽限期的无锁纯模块缓存残留') && t.includes('lockless pure module-cache residue past the grace bound'),
    'known dead-residue cause must get a Chinese explanation with the raw text kept');
  assert.ok(t.includes('回收失败：锁被占用') && t.includes('reclaim failed: lock held'));
  assert.ok(t.includes('Git 清理失败') && t.includes('prune failed'));
  // 新后端中文文案原样透传，不被二次加工
  assert.ok(t.includes('部署清理失败：仓库不可用'), 'Chinese detail must pass through unchanged');
  // 未识别的报错安全原样呈现，不猜测、不误译
  assert.ok(t.includes('unrecognised failure text'), 'unknown reason must render verbatim');
  const lines = walk(s.doc.registry['storage-body'], []).filter((e) =>
    String(e.className || '').includes('alertline'));
  assert.strictEqual(lines.length, 9, 'every alert must render');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

/* Server trendPoint 的数值是非指针 int64：unknown 状态配实测 0。
   有 state 时状态优先，unknown/missing/excluded 显示未知而不是 0/0%；
   无 state 的旧数据保持原逻辑；measured 的 0 是真实空值，照常展示。
   inode_state 缺省随 disk_state；total_state=unknown 不得回退 admin_bytes。 */
const trendCard = (s) => {
  const title = walk(s.doc.registry['storage-body'], []).find((n) =>
    !n.children.length && (n.textContent || '') === '最近 7 天趋势（每日最后一个有效样本）');
  return title.parent;
};
const rowFor = (card, label) => {
  const leaf = walk(card, []).find((n) => !n.children.length &&
    String(n.textContent || '').indexOf(label + '：') === 0);
  return leaf ? leaf.textContent : null;
};

test('趋势状态优先：unknown/missing/excluded 配数值 0 显示未知，不伪造 0 B 或 0%', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.trend = [
    { at: '2026-12-16T12:00:00Z', total_bytes: 0, admin_bytes: 7, total_state: 'unknown',
      build_cache_bytes: 0, cache_state: 'unknown',
      disk_used_pct: 0, disk_state: 'unknown', inode_used_pct: 0 }, // inode_state 缺省随 disk_state
    { at: '2026-12-20T00:00:00Z', total_bytes: 10,
      build_cache_bytes: 0, cache_state: 'measured',
      disk_used_pct: 0, disk_state: 'measured',
      inode_used_pct: 0, inode_state: 'measured' },
  ];
  const s = await openStorage(d);
  const card = trendCard(s);
  const dayUnknown = new Date('2026-12-16T12:00:00Z').toLocaleDateString();
  const rowUnknown = rowFor(card, dayUnknown);
  assert.ok(rowUnknown, 'unknown-state day row missing');
  assert.ok(rowUnknown.includes('总量：未知'), 'unknown total must show 未知, got: ' + rowUnknown);
  assert.ok(!rowUnknown.includes('7 B'),
    'total_state=unknown must not fall back to admin_bytes, got: ' + rowUnknown);
  assert.ok(rowUnknown.includes('构建缓存 未知'), 'unknown cache with 0 must show 未知, got: ' + rowUnknown);
  assert.ok(rowUnknown.includes('磁盘 未知') && rowUnknown.includes('inode 未知'),
    'unknown disk/inode with 0 must show 未知 (inode follows disk_state), got: ' + rowUnknown);
  assert.ok(!/(构建缓存 0 B|磁盘 0%|inode 0%)/.test(rowUnknown),
    'no fabricated zero for unknown trend state, got: ' + rowUnknown);
  const dayZero = new Date('2026-12-20T00:00:00Z').toLocaleDateString();
  const rowZero = rowFor(card, dayZero);
  assert.ok(rowZero, 'measured-zero day row missing');
  assert.ok(rowZero.includes('构建缓存 0 B'), 'measured zero cache is a real zero, got: ' + rowZero);
  assert.ok(rowZero.includes('磁盘 0%') && rowZero.includes('inode 0%'),
    'measured zero disk/inode stays visible, got: ' + rowZero);
});

test('趋势 total_state=estimated 标注估算；legacy 无 state 的数值 0 照常展示', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.trend = [
    { at: '2026-12-16T12:00:00Z', total_bytes: 400, admin_bytes: 400, total_state: 'estimated',
      build_cache_bytes: 30, disk_used_pct: 50, inode_used_pct: 50 },
    { at: '2026-12-20T00:00:00Z', total_bytes: 0, admin_bytes: 0,
      build_cache_bytes: 0, disk_used_pct: 0, inode_used_pct: 0 },
  ];
  const s = await openStorage(d);
  const card = trendCard(s);
  const t = textOf(card);
  const dayEst = new Date('2026-12-16T12:00:00Z').toLocaleDateString();
  const rowEst = rowFor(card, dayEst);
  assert.ok(rowEst.includes('400 B') && rowEst.includes('估算'),
    'estimated total must be annotated, got: ' + rowEst);
  const dayZero = new Date('2026-12-20T00:00:00Z').toLocaleDateString();
  const rowZero = rowFor(card, dayZero);
  assert.ok(rowZero.includes('总量 0 B') && rowZero.includes('构建缓存 0 B') &&
      rowZero.includes('磁盘 0%'),
    'legacy points without state keep the original numeric rendering, got: ' + rowZero);
});

test('告警 label 中文不再附带英文括号；go build cache 译为构建缓存；数值与原因原文保留', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.alerts = [
    { kind: 'disk', label: 'disk space', detail: 'measured usage 85.3% over 80%' },
    { kind: 'admin_total', label: 'admin directory',
      detail: 'measured 31.4 GiB over 30 GiB (largest: projects)' },
    { kind: 'build_cache', label: 'go build cache', detail: 'measured 11.2 GiB over 10 GiB' },
    { kind: 'reclaim_failures', label: 'deploy', detail: 'reclaim failed: lock held' },
    { kind: 'reclaim_failures', label: 'git myproj', detail: 'prune failed' },
  ];
  const s = await openStorage(d);
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('磁盘空间') && !t.includes('（disk space）'),
    'translated label must not repeat the English in parentheses, got: ' + t);
  assert.ok(t.includes('运行目录') && !t.includes('（admin directory）'),
    'admin directory label must be Chinese only');
  assert.ok(t.includes('构建缓存') && !t.includes('（go build cache）'),
    'go build cache label must get a Chinese translation');
  assert.ok(t.includes('部署回收') && !t.includes('（deploy）'),
    'deploy label must be Chinese only');
  // 数值、阈值、最大目录与原因原文必须保留
  assert.ok(t.includes('实测 11.2 GiB，超过阈值 10 GiB'), 'cache alert numbers missing');
  assert.ok(t.includes('（最大实测目录：projects）'), 'largest dir must stay');
  assert.ok(t.includes('回收失败：锁被占用') && t.includes('reclaim failed: lock held'),
    'known reason must keep the raw English');
  assert.ok(t.includes('Git 项目 myproj') && t.includes('Git 清理失败') && t.includes('prune failed'),
    'project name and reason raw text must stay');
});

/* ---- #597 UI 严重错误修复：build_cache.counted_in_admin 布尔契约 ----
   仅显式 true 表示嵌套在运行目录之内；false 或缺省都表示独立于运行目录，
   占比按有效全局 total_bytes 计算（分母明确）；总量未知/0 时绝不显示
   误导百分比，标记占比未知但保留实测字节。工作区占比始终按运行目录。 */
const GiB = 1024 * 1024 * 1024;
/* 独立缓存场景夹具：11 GiB 缓存 + 24 GiB 运行目录 + 35 GiB 全局总量。
   误导值：11/24 = 45.8%（不得出现）；正确值：11/35 = 31.4%。 */
function independentCacheFixture(countedInAdmin) {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  const r = d.runners[0];
  r.admin_bytes = 24 * GiB;
  r.workspaces = [{ label: 'task-12', kind: 'workspace', bytes: 3 * GiB,
    state: 'measured', age_seconds: 10800, confirmed_dead: true }];
  r.build_cache = { label: 'go-build', kind: 'build_cache', bytes: 11 * GiB,
    state: 'measured', age_seconds: 0, confirmed_dead: false };
  if (countedInAdmin !== undefined) r.build_cache.counted_in_admin = countedInAdmin;
  else delete r.build_cache.counted_in_admin;
  d.total_bytes = 35 * GiB; d.total_state = 'measured';
  return d;
}

test('counted_in_admin=true 契约：缓存嵌套在运行目录之内，占比按运行目录列出并注明嵌套', async () => {
  const s = await openStorage(independentCacheFixture(true));
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('占运行目录 45.8%'),
    'nested cache share must be of the runtime dir, got: ' + t);
  assert.ok(t.includes('工作区与构建缓存位于运行目录之内') && t.includes('重复累加'),
    'nested layout must keep the original nesting annotation');
  assert.ok(t.includes('11 GiB'), 'measured cache bytes must stay visible');
});

test('counted_in_admin=false：缓存独立于运行目录，占全局总量 31.4%（分母明确），绝无误导的运行目录占比', async () => {
  const s = await openStorage(independentCacheFixture(false));
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('11 GiB'), 'measured cache bytes must stay visible');
  assert.ok(t.includes('占全局总量 31.4%'),
    'independent cache must show its share of the global total, got: ' + t);
  assert.ok(t.includes('35 GiB'), 'the denominator (global total) must be explicit');
  assert.ok(t.includes('独立于运行目录'),
    'the separation must be stated on the cache line even with a reason');
  assert.ok(!t.includes('位于运行目录之内'), 'no false nesting claim');
  assert.ok(!t.includes('45.8%'),
    'the misleading share of the runtime dir must never appear');
  // 工作区占比保持按运行目录不变
  assert.ok(t.includes('占运行目录 12.5%'),
    'workspace share of the runtime dir must stay unchanged');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('独立缓存失败路径：Runner 过期或缓存超过全局总量时占全局总量未知，绝不显示错误百分比', async () => {
  for (const [name, mutate] of [
    ['runner stale', function (d) { d.runners[0].stale = true; }],
    ['cache bytes exceed global total', function (d) { d.total_bytes = 5 * GiB; }],
  ]) {
    const d = independentCacheFixture(false);
    mutate(d);
    const s = await openStorage(d);
    const t = textOf(s.doc.registry['storage-body']);
    assert.ok(t.includes('占全局总量未知'),
      name + ': an uncomputable share must be marked unknown, got: ' + t);
    assert.ok(t.includes('11 GiB'), name + ': measured cache bytes must stay visible');
    assert.ok(!t.includes('31.4%') && !t.includes('45.8%') && !t.includes('220%'),
      name + ': no fabricated percentage may appear');
    assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty',
      name + ': valid shape must not raise an error');
  }
});

test('counted_in_admin 缺省（旧后端）：同样按独立于运行目录渲染', async () => {
  const s = await openStorage(independentCacheFixture(undefined));
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('11 GiB'), 'measured cache bytes must stay visible');
  assert.ok(t.includes('占全局总量 31.4%') && t.includes('35 GiB'),
    'legacy absence must render as independent with an explicit denominator');
  assert.ok(t.includes('独立于运行目录'),
    'legacy absence must state the separation on the cache line');
  assert.ok(!t.includes('45.8%'), 'no misleading runtime-dir share');
  assert.ok(!t.includes('位于运行目录之内'), 'no false nesting claim');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('独立缓存失败路径：全局总量未知或 0 时标记占比未知，保留实测值，绝不显示百分比', async () => {
  for (const [name, totalState, totalBytes] of [
    ['total_state unknown', 'unknown', 0],
    ['total_bytes zero', 'measured', 0],
  ]) {
    const d = independentCacheFixture(false);
    d.total_state = totalState; d.total_bytes = totalBytes;
    const s = await openStorage(d);
    const t = textOf(s.doc.registry['storage-body']);
    assert.ok(t.includes('占全局总量未知'),
      name + ': an uncomputable share must be marked unknown, got: ' + t);
    assert.ok(t.includes('11 GiB'), name + ': measured bytes must stay visible');
    assert.ok(!t.includes('31.4%') && !t.includes('45.8%'),
      name + ': no misleading percentage may appear');
    assert.ok(!t.includes('构建缓存位于运行目录之内'),
      name + ': no false nesting claim');
    assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty',
      name + ': valid shape must not raise an error');
  }
});

test('畸形失败路径：counted_in_admin 非布尔清除旧画面并报格式异常', async () => {
  const d = independentCacheFixture(false);
  d.runners[0].build_cache.counted_in_admin = 'yes';
  const s = await openStorage(d);
  assert.strictEqual(textOf(s.doc.registry['storage-body']).trim(), '',
    'a non-boolean counted_in_admin must clear the snapshot');
  assert.ok(String(s.doc.registry['storage-banner'].className).includes('error'));
  assert.ok(textOf(s.doc.registry['storage-banner']).includes('格式异常'));
});

test('Runner 预览字段与临时 Team 诊断：展示可回收时间、预计字节与固定原因，other 条目可见', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.runners[0].workspaces[0].reason = 'confirmed dead claim: workspace reclaimable';
  d.runners[0].workspaces[0].eligible_at = '2026-12-20T00:30:00Z';
  d.runners[0].workspaces[0].estimated_bytes = 60;
  d.runners[0].other = [{
    label: 'session#' + 'ab'.repeat(16), kind: 'team_diagnostics', bytes: 80,
    state: 'measured', age_seconds: 100, confirmed_dead: false,
    reason: 'temporary team diagnostics past retention',
    eligible_at: '2026-12-21T00:00:00Z', estimated_bytes: 80,
  }];
  const s = await openStorage(d);
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('确认已死的任务') && t.includes('confirmed dead claim: workspace reclaimable'),
    'fixed workspace reason must be explained and preserved');
  assert.ok(t.includes('可回收时间') && t.includes('预计可回收 60 B'),
    'workspace retention preview fields missing: ' + t);
  assert.ok(t.includes('其他运行目录条目') && t.includes('session#' + 'ab'.repeat(16)),
    'team diagnostics entry must render from other');
  assert.ok(t.includes('临时 Team 诊断已到期可回收') &&
    t.includes('temporary team diagnostics past retention'),
    'team diagnostics reason must be explained and preserved');
  assert.ok(t.includes('预计可回收 80 B'), 'team diagnostics estimate missing');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('统一清理预览与执行记录：计划与实际分开呈现，含归属、原因、可回收时间、预计/实际字节与失败', async () => {
  const d = JSON.parse(JSON.stringify(SAMPLE));
  d.retention = {
    at: '2026-12-20T00:10:00Z',
    batches: [{
      batch: 'b-copy', scope: 'server_copy', owner: 'server', at: '2026-12-20T00:10:00Z',
      estimated_bytes: 1024,
      entries: [
        { scope: 'server_copy', owner: 'server', target: 'trend_history/expired',
          kind: 'trend_snapshot', path: 'storage/trend.json',
          reason: 'snapshot_expired', action: 'reclaim', reclaimable: true,
          eligible_at: '2026-12-20T00:00:00Z', estimated_bytes: 1024 },
        { scope: 'server_copy', owner: 'server', target: 'trend_history/2026-12-19',
          kind: 'trend_snapshot', path: 'storage/trend.json',
          reason: 'snapshot_retention', eligible_at: '2026-12-26T00:00:00Z',
          estimated_bytes: 400 },
      ],
    }, {
      batch: 'b-art', scope: 'server_artifact', owner: 'demo#opaque', project: 'demo', issue: 'opaque',
      at: '2026-12-20T00:10:00Z', estimated_bytes: 10,
      entries: [{ scope: 'server_artifact', owner: 'demo#opaque', target: 'abc',
        kind: 'artifact', path: 'temporary/a.png', reason: 'unconfirmed_pending',
        estimated_bytes: 10 }],
    }],
    runs: [{
      batch: 'b-copy', scope: 'server_copy', owner: 'server', at: '2026-12-20T00:09:00Z',
      state: 'completed', reconciled: true, estimated_bytes: 1024, released_bytes: 1024,
      entries: [{ scope: 'server_copy', owner: 'server', target: 'trend_history/expired',
        kind: 'trend_snapshot', path: 'storage/trend.json', reason: 'snapshot_expired',
        estimated_bytes: 1024, released_bytes: 1024 }],
    }, {
      batch: 'b-fail', scope: 'server_copy', owner: 'server', at: '2026-12-20T00:08:00Z',
      state: 'failed', failure: 'history_rewrite_failed', estimated_bytes: 0,
      entries: [{ scope: 'server_copy', owner: 'server', target: 'trend_history/expired',
        reason: 'history_rewrite_failed', failure: 'history_rewrite_failed', estimated_bytes: 0 }],
    }],
  };
  const s = await openStorage(d);
  const t = textOf(s.doc.registry['storage-body']);
  assert.ok(t.includes('清理预览（计划）') && t.includes('清理执行记录（实际）'),
    'preview and actual records must be separated');
  assert.ok(t.includes('重复快照超过 7 天窗口，可回收') && t.includes('snapshot_expired'),
    'expired preview reason missing');
  assert.ok(t.includes('重复快照在 7 天窗口内') && t.includes('snapshot_retention'),
    'retained preview reason missing');
  assert.ok(t.includes('待补送未确认') && t.includes('unconfirmed_pending'),
    'artifact preview entry missing from unified display');
  assert.ok(t.includes('可回收时间') && t.includes('预计可回收 1 KiB'),
    'eligible time / estimate missing: ' + t);
  assert.ok(t.includes('实际释放 1 KiB') && t.includes('已核对'),
    'actual release record missing');
  assert.ok(t.includes('趋势重写失败') && t.includes('执行失败：history_rewrite_failed'),
    'execution failure must be readable');
  assert.ok(t.includes('状态 completed') && t.includes('状态 failed'),
    'planned vs actual state must be visible');
  assert.strictEqual(s.doc.registry['storage-banner'].className, 'banner empty');
});

test('畸形清理预览：非法时间/字节/批次形状清除旧画面并报格式异常', async () => {
  for (const [name, mutate] of [
    ['negative estimate', (d) => { d.retention.batches[0].entries[0].estimated_bytes = -1; }],
    ['bad eligible time', (d) => { d.retention.batches[0].entries[0].eligible_at = 'nope'; }],
    ['batches not array', (d) => { d.retention.batches = { x: 1 }; }],
    ['entry reason missing', (d) => { delete d.retention.batches[0].entries[0].reason; }],
    ['negative released', (d) => { d.retention.runs[0].released_bytes = -5; }],
  ]) {
    const d = JSON.parse(JSON.stringify(SAMPLE));
    d.retention = {
      at: '2026-12-20T00:10:00Z',
      batches: [{ scope: 'server_copy', at: '2026-12-20T00:10:00Z', estimated_bytes: 1,
        entries: [{ target: 'x', reason: 'snapshot_expired', estimated_bytes: 1 }] }],
      runs: [{ scope: 'server_copy', at: '2026-12-20T00:10:00Z', estimated_bytes: 1,
        entries: [] }],
    };
    mutate(d);
    const s = await openStorage(d);
    assert.strictEqual(textOf(s.doc.registry['storage-body']).trim(), '',
      name + ' must clear the snapshot');
    assert.ok(String(s.doc.registry['storage-banner'].className).includes('error'),
      name + ' must raise an error banner');
    assert.ok(textOf(s.doc.registry['storage-banner']).includes('格式异常'));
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
