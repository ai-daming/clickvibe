#!/usr/bin/env node
/* 留言板「谁看过」前端行为测试（无第三方依赖）：在受控 DOM / fetch 沙箱中
   执行 console.js 的真实源码，验证 #699 的前端契约：
   - 帖子渲染与阅读统计独立加载（不阻塞帖子正文、引用与查询按钮）；
   - 每条帖子展示可读计数（0 次与非 0 次），同一次读多帖按帖各计一次；
   - 点击展开/收起读者明细（时间、显示名/角色、project #issue），空态明确；
   - 阅读记录超过单页 100 条时沿 before 游标完整分页，计数准确；
   - 阅读接口失败时局部横幅与帖子区域报错，已加载帖子与搜索仍可用；
   - 新查询开始后，晚到的旧帖子/旧阅读成功或失败响应一律作废；
   - 所有动态文本经 textContent 渲染，恶意标记保持为字面文本。
   运行：node apps/internal/connector/board_test.mjs（也已由 CI 现有入口
   collaboration_test.mjs 引入执行） */
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { strict as assert } from 'node:assert';

const dir = path.dirname(fileURLToPath(import.meta.url));

function el(tag) {
  const listeners = {};
  const node = {
    tagName: tag, children: [], parent: null, listeners,
    className: '', disabled: false, style: {}, dataset: {}, attrs: {},
    hidden: false, value: '', type: '', href: '', title: '',
  };
  let text = '';
  Object.defineProperty(node, 'textContent', {
    get: () => text,
    set(v) { text = String(v ?? ''); node.children.length = 0; },
  });
  node.appendChild = (c) => { node.children.push(c); if (c && typeof c === 'object') c.parent = node; return c; };
  node.addEventListener = (t, fn) => { (listeners[t] ||= []).push(fn); };
  node.setAttribute = (k, v) => { node.attrs[k] = String(v); };
  node.getAttribute = (k) => node.attrs[k];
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

function makeSandbox() {
  const doc = makeDocument();
  const f = makeFetch();
  const storage = { _m: new Map(), getItem(k) { return this._m.has(k) ? this._m.get(k) : null; },
    setItem(k, v) { this._m.set(k, String(v)); } };
  const window = { CV: {}, document: doc };
  const sandbox = {
    window, document: doc, CV: window.CV,
    fetch: f.fetch, sessionStorage: storage,
    setTimeout: () => 0, clearTimeout: () => {},
    URLSearchParams, AbortController, DOMException,
  };
  vm.createContext(sandbox);
  vm.runInContext(readFileSync(path.join(dir, 'console.js'), 'utf8'), sandbox, { filename: 'console.js' });
  return { window, doc, fetcher: f, registry: doc.registry };
}

const settle = async () => { for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r)); };
const E = (s, id) => s.doc.getElementById(id);
const textOf = (n) => (n.children || []).reduce((s, c) => s + ' ' + textOf(c), n.textContent || '');
const walk = (n, out = []) => { out.push(n); (n.children || []).forEach((c) => walk(c, out)); return out; };
const postCalls = (s) => s.fetcher.calls.filter((c) => c.url.startsWith('/api/posts?'));
const readCalls = (s) => s.fetcher.calls.filter((c) => c.url.startsWith('/api/board-reads?'));
const lastPostCall = (s) => postCalls(s)[postCalls(s).length - 1];
const lastReadCall = (s) => readCalls(s)[readCalls(s).length - 1];
const toggles = (card) => walk(card, []).filter((n) => String(n.className).includes('reads-toggle'));
const detailOf = (card) => walk(card, []).find((n) => String(n.className).includes('reads-detail'));

const post = (id, over) => Object.assign({
  id, agent: 'author', role: 'worker', op: 'post', text: '正文 ' + id,
  time: '2026-01-02T03:04:05Z', project: 'demo', issue: '12', quotes: [],
  profile: { id: 'author-1', name: '作者' },
}, over || {});
const read = (id, postIDs, over) => Object.assign({
  id, time: '2026-01-02T04:00:00Z', project: 'demo', issue: '12', role: 'worker',
  agent: 'agent-a', profile: { id: 'wk-1', name: '小明' }, query: '',
  post_ids: postIDs,
}, over || {});

/* 打开留言板查询：提交后断言帖子已渲染，阅读统计仍在途。 */
async function searchPosts(s, q, posts) {
  E(s, 'board-q').value = q;
  E(s, 'board-search').click();
  await settle();
  const pcall = lastPostCall(s);
  pcall.resolveJSON(200, { posts });
  await settle();
  return pcall;
}

const tests = [];
const test = (name, fn) => tests.push([name, fn]);

test('帖子计数、正负区分、展开/收起明细、空态与安全 DOM', async () => {
  const s = makeSandbox();
  const p1 = post('p1', { text: '<b>正文一</b>' });
  const p2 = post('p2', { text: '正文二' });
  const p3 = post('p3', { text: '正文三' });
  const pcall = await searchPosts(s, '  进度  ', [p1, p2, p3]);
  assert.strictEqual(pcall.url, '/api/posts?q=' + encodeURIComponent('进度'),
    'search query must be trimmed and encoded');
  const r1 = read('r1', ['p1', 'p2'], {
    time: '2026-01-02T05:06:07Z', role: 'worker', project: 'projA', issue: '7',
    agent: 'a1', profile: { id: 'wk-1', name: '<img src=x onerror=alert(1)>' },
  });
  const r2 = read('r2', ['p1'], {
    time: '2026-01-01T01:02:03Z', role: 'lead', project: 'projB', issue: '9',
    agent: 'lead-agent', profile: null,
  });

  // 阅读统计独立加载：帖子与查询按钮已可用，不被在途阅读请求阻塞。
  const cardsBefore = E(s, 'board-list').children;
  assert.strictEqual(cardsBefore.length, 3, 'posts must render before reads resolve');
  assert.ok(textOf(cardsBefore[0]).includes('<b>正文一</b>'), 'post body must render as literal text');
  assert.strictEqual(E(s, 'board-search').disabled, false, 'post render must release the search button');
  assert.strictEqual(readCalls(s).length, 1, 'reads load starts independently after posts');
  assert.strictEqual(lastReadCall(s).url, '/api/board-reads?limit=100',
    'reads query uses the explicit max page size');

  lastReadCall(s).resolveJSON(200, { reads: [r1, r2] });
  await settle();
  const cards = E(s, 'board-list').children;
  assert.strictEqual(toggles(cards[0])[0].textContent, '阅读 2 次', 'p1 counts both reads including multi-post read');
  assert.strictEqual(toggles(cards[1])[0].textContent, '阅读 1 次', 'p2 counts the multi-post read once');
  assert.strictEqual(toggles(cards[2])[0].textContent, '阅读 0 次', 'p3 has an explicit zero count');
  assert.strictEqual(toggles(cards[0])[0].disabled, false, 'loaded post count is clickable');

  const toggle = toggles(cards[0])[0];
  const detail = detailOf(cards[0]);
  assert.strictEqual(detail.hidden, true, 'details start collapsed');
  toggle.click();
  assert.strictEqual(detail.hidden, false, 'click expands details');
  assert.strictEqual(toggle.getAttribute('aria-expanded'), 'true');
  const detailText = textOf(detail);
  assert.ok(detailText.includes(new Date(r1.time).toLocaleString()), 'details show read time');
  assert.ok(detailText.includes('<img src=x onerror=alert(1)>（worker）'),
    'profile display name and role are shown literally');
  assert.ok(detailText.includes('projA #7'), 'details show reader project #issue');
  assert.ok(detailText.includes('lead-agent（lead）') && detailText.includes('projB #9'),
    'missing profile falls back to the agent name without losing project #issue');
  assert.ok(detailText.includes(new Date(r2.time).toLocaleString()), 'second read time shown');
  assert.ok(!walk(cards[0], []).some((n) => n.tagName === 'img'),
    'markup in reader names must never create DOM elements');
  toggle.click();
  assert.strictEqual(detail.hidden, true, 'second click collapses details');
  assert.strictEqual(toggle.getAttribute('aria-expanded'), 'false');

  toggles(cards[2])[0].click();
  assert.strictEqual(detailOf(cards[2]).hidden, false);
  assert.ok(textOf(detailOf(cards[2])).includes('暂无阅读记录'),
    'a zero-read post expands to an explicit empty state');
});

test('阅读记录跨页沿 before 游标完整加载，计数不截断', async () => {
  const s = makeSandbox();
  await searchPosts(s, '', [post('p1')]);
  const firstPage = Array.from({ length: 100 }, (_, i) => read('r' + String(i).padStart(3, '0'), ['p1']));
  lastReadCall(s).resolveJSON(200, { reads: firstPage });
  await settle();
  assert.strictEqual(readCalls(s).length, 2, 'a full page must request the next page');
  assert.strictEqual(lastReadCall(s).url, '/api/board-reads?limit=100&before=r099',
    'pagination resumes after the last record using the opaque before cursor');
  assert.ok(textOf(E(s, 'board-list')).includes('阅读统计加载中…'),
    'count stays pending until every page is loaded');

  lastReadCall(s).resolveJSON(200, { reads: [read('tail', ['p1'])] });
  await settle();
  assert.strictEqual(toggles(E(s, 'board-list').children[0])[0].textContent, '阅读 101 次',
    'multi-page selection counts every read, not only the first page');
});

test('无阅读记录：明确空态提示，0 次计数可展开且无报错', async () => {
  const s = makeSandbox();
  await searchPosts(s, '', [post('p1')]);
  lastReadCall(s).resolveJSON(200, { reads: [] });
  await settle();
  const bannerEl = E(s, 'board-banner');
  assert.ok(String(bannerEl.className).includes('empty'), 'empty archive must use the empty banner style');
  assert.strictEqual(textOf(bannerEl).trim(), '暂无阅读记录');
  const card = E(s, 'board-list').children[0];
  assert.strictEqual(toggles(card)[0].textContent, '阅读 0 次');
  toggles(card)[0].click();
  assert.ok(textOf(detailOf(card)).includes('暂无阅读记录'));
  assert.ok(textOf(card).includes('正文 p1'), 'posts stay visible when no read records exist');
});

test('阅读接口失败：局部错误提示、不破坏帖子正文/引用，且搜索仍可用并恢复', async () => {
  const s = makeSandbox();
  const p1 = post('p1', { text: '第一帖正文', quotes: ['p2'] });
  const p2 = post('p2', { text: '被引用正文' });
  await searchPosts(s, '第一', [p1, p2]);
  lastReadCall(s).resolveJSON(500, { error: '归档损坏' });
  await settle();
  const bannerEl = E(s, 'board-banner');
  assert.ok(String(bannerEl.className).includes('error'), 'read failure must be an explicit error banner');
  assert.ok(textOf(bannerEl).includes('阅读记录加载失败') && textOf(bannerEl).includes('归档损坏'),
    'banner states the read failure and the redacted server diagnostic');
  const cards = E(s, 'board-list').children;
  assert.strictEqual(cards.length, 2, 'read failure must not remove loaded posts');
  assert.ok(textOf(cards[0]).includes('第一帖正文'), 'post body remains readable on read failure');
  assert.ok(textOf(cards[0]).includes('被引用正文'), 'post quote remains readable on read failure');
  assert.strictEqual(toggles(cards[0])[0].disabled, true,
    'failed post read toggle is disabled instead of claiming zero');
  assert.strictEqual(toggles(cards[0])[0].textContent, '阅读记录加载失败',
    'post area carries a local read failure label');

  // 搜索不受阅读失败影响，重新查询触发新的阅读请求并恢复。
  E(s, 'board-q').value = '第二';
  E(s, 'board-search').click();
  await settle();
  assert.strictEqual(postCalls(s).length, 2, 'search still issues a new posts query');
  lastPostCall(s).resolveJSON(200, { posts: [post('p3', { text: '第二帖正文' })] });
  await settle();
  assert.ok(!textOf(E(s, 'board-list')).includes('第一帖正文'), 'new search replaces the post list');
  assert.ok(textOf(E(s, 'board-list')).includes('第二帖正文'));
  lastReadCall(s).resolveJSON(200, { reads: [read('r3', ['p3'])] });
  await settle();
  assert.ok(!String(E(s, 'board-banner').className).includes('error'),
    'a successful retry clears the previous read failure banner');
  assert.strictEqual(toggles(E(s, 'board-list').children[0])[0].textContent, '阅读 1 次');
});

test('陈旧响应隔离：旧帖子与旧阅读（成功或失败）不覆盖新查询', async () => {
  const s = makeSandbox();
  // 第一次查询在途时发起第二次查询。
  E(s, 'board-q').value = 'old';
  E(s, 'board-search').click();
  await settle();
  const oldPosts = lastPostCall(s);
  E(s, 'board-q').value = 'new';
  E(s, 'board-search').click();
  await settle();
  const newPosts = lastPostCall(s);
  assert.notStrictEqual(oldPosts, newPosts);
  newPosts.resolveJSON(200, { posts: [post('pNew', { text: '新查询正文' })] });
  await settle();
  oldPosts.resolveJSON(200, { posts: [post('pOld', { text: '旧查询正文' })] });
  await settle();
  assert.ok(textOf(E(s, 'board-list')).includes('新查询正文'));
  assert.ok(!textOf(E(s, 'board-list')).includes('旧查询正文'),
    'stale posts response must not overwrite the newer list');
  assert.strictEqual(readCalls(s).length, 1, 'stale posts response must not launch reads');

  // 新查询的阅读请求 R2 在 R1 之后开始；R2 先成功，晚到的 R1 成功/失败均无效。
  const readR2 = lastReadCall(s);
  readR2.resolveJSON(200, { reads: [read('rNew', ['pNew'])] });
  await settle();
  assert.strictEqual(toggles(E(s, 'board-list').children[0])[0].textContent, '阅读 1 次');

  E(s, 'board-q').value = 'mid';
  E(s, 'board-search').click();
  await settle();
  lastPostCall(s).resolveJSON(200, { posts: [post('pMid', { text: '中间查询' })] });
  await settle();
  const readR3 = lastReadCall(s);

  E(s, 'board-q').value = 'final';
  E(s, 'board-search').click();
  await settle();
  lastPostCall(s).resolveJSON(200, { posts: [post('pFinal', { text: '最终查询' })] });
  await settle();
  const readR4 = lastReadCall(s);
  readR4.resolveJSON(200, { reads: [read('rFinal', ['pFinal'])] });
  await settle();
  assert.strictEqual(toggles(E(s, 'board-list').children[0])[0].textContent, '阅读 1 次');

  // 晚到的旧成功响应不能把计数改成更旧/更多。
  readR3.resolveJSON(200, { reads: [read('rOldA', ['pFinal']), read('rOldB', ['pFinal'])] });
  await settle();
  assert.strictEqual(toggles(E(s, 'board-list').children[0])[0].textContent, '阅读 1 次',
    'stale read success must not overwrite the newer count');

  // 晚到的旧失败响应不能污染新查询的横幅，也不能破坏帖子。
  E(s, 'board-q').value = 'final2';
  E(s, 'board-search').click();
  await settle();
  lastPostCall(s).resolveJSON(200, { posts: [post('pFinal2', { text: '再次查询' })] });
  await settle();
  const staleRead = lastReadCall(s);
  E(s, 'board-q').value = 'final3';
  E(s, 'board-search').click();
  await settle();
  lastPostCall(s).resolveJSON(200, { posts: [post('pFinal3', { text: '最新查询' })] });
  await settle();
  lastReadCall(s).resolveJSON(200, { reads: [read('rLatest', ['pFinal3'])] });
  await settle();
  staleRead.reject(new Error('stale read failure'));
  await settle();
  assert.ok(!String(E(s, 'board-banner').className).includes('error'),
    'stale read failure must not set the board error banner');
  assert.ok(!textOf(E(s, 'board-banner')).includes('stale read failure'));
  assert.ok(textOf(E(s, 'board-list')).includes('最新查询'));
  assert.strictEqual(toggles(E(s, 'board-list').children[0])[0].textContent, '阅读 1 次');
});

/* 已由 collaboration_test.mjs（CI 现有入口）引入执行；直接运行本文件亦可。 */
export async function run() {
  let failed = 0;
  for (const [name, fn] of tests) {
    try {
      await fn();
      console.log('ok   - board -', name);
    } catch (e) {
      failed++;
      console.error('FAIL - board -', name);
      console.error('       ', e && e.stack ? e.stack.split('\n').slice(0, 8).join('\n        ') : e && e.message);
    }
  }
  if (failed) {
    console.error('\n' + failed + ' board test(s) failed');
    if (process.argv[1] && fileURLToPath(import.meta.url) === path.resolve(process.argv[1])) process.exit(1);
    throw new Error(failed + ' board test(s) failed');
  }
  console.log('all ' + tests.length + ' board tests passed');
}
if (process.argv[1] && fileURLToPath(import.meta.url) === path.resolve(process.argv[1])) {
  await run();
}
