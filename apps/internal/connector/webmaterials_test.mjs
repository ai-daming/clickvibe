#!/usr/bin/env node
/* #558 Web 采集与预览前端行为测试（无第三方依赖）：在受控 DOM / fetch /
   时钟 / 媒体设备沙箱中执行 console.js 的真实源码，验证音频回听、录屏
   预览、HTML 隔离预览、Markdown 查看、录音授权拒绝与不支持、录音产物进
   待发列表、会话与标签页刷新恢复，以及发送失败保留原文的失败路径。
   运行：node apps/internal/connector/webmaterials_test.mjs */
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { strict as assert } from 'node:assert';

const dir = path.dirname(fileURLToPath(import.meta.url));

/* ---- 最小 DOM 桩 ---- */
function el(tag) {
  const listeners = {};
  const node = {
    tagName: tag, children: [], parent: null,
    className: '', disabled: false, style: {}, dataset: {}, listeners,
    value: '', alt: '', href: '', src: '', type: '', controls: false,
    preload: '', open: false, naturalWidth: 0,
  };
  let text = '';
  Object.defineProperty(node, 'textContent', {
    get: () => text,
    set(v) { text = String(v ?? ''); node.children.length = 0; },
  });
  node.appendChild = (c) => { node.children.push(c); c.parent = node; return c; };
  node.insertBefore = (c, ref) => {
    const i = ref ? node.children.indexOf(ref) : -1;
    if (i < 0) node.children.push(c); else node.children.splice(i, 0, c);
    c.parent = node; return c;
  };
  node.remove = () => {
    if (!node.parent) return;
    const i = node.parent.children.indexOf(node);
    if (i >= 0) node.parent.children.splice(i, 1);
  };
  node.addEventListener = (t, fn) => { (listeners[t] ||= []).push(fn); };
  node.setAttribute = (k, v) => { node[k] = v; };
  node.getAttribute = (k) => node[k];
  node.click = () => (listeners.click || []).forEach((fn) => fn({ preventDefault() {}, target: node }));
  node.dispatchEvent = (ev) => (listeners[ev.type] || []).forEach((fn) => fn(ev));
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
  node.showModal = () => { node.open = true; };
  node.close = () => { node.open = false; (listeners.close || []).forEach((fn) => fn({})); };
  return node;
}

function makeDocument(registry, storage) {
  const doc = {
    hidden: false,
    listeners: {},
    getElementById(id) { return registry[id] ||= el('div'); },
    createElement(tag) { return el(tag.toLowerCase()); },
    createTextNode(t) { return { textContent: String(t), children: [] }; },
    addEventListener(t, fn) { (doc.listeners[t] ||= []).push(fn); },
  };
  return doc;
}

/* ---- fetch 桩 ---- */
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
        text: async () => JSON.stringify(data),
      }));
      call.resolveText = once((status, textData) => resolve({
        ok: status >= 200 && status < 300, status,
        json: async () => { throw new SyntaxError('no json'); },
        text: async () => textData,
      }));
      call.resolveBlob = once((status, blob) => resolve({
        ok: status >= 200 && status < 300, status,
        json: async () => { throw new SyntaxError('no json'); },
        text: async () => '',
        blob: async () => blob,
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

function makeSessionStorage() {
  const m = new Map();
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => m.set(k, String(v)),
    removeItem: (k) => m.delete(k),
    _map: m,
  };
}

/* 在受控沙箱里执行 console.js 真实源码。media 参数控制媒体设备行为。 */
function makeSandbox({ media } = {}) {
  const registry = {};
  const storage = makeSessionStorage();
  const doc = makeDocument(registry, storage);
  const f = makeFetch();
  const clock = makeClock();
  const window = { CV: {}, document: doc, MediaRecorder: media ? media.MediaRecorder : undefined };
  const sandbox = {
    window, document: doc, CV: window.CV,
    fetch: f.fetch,
    setTimeout: clock.setTimeout, clearTimeout: clock.clearTimeout,
    sessionStorage: storage,
    URL: Object.assign(Object.create(URL), { createObjectURL: () => 'blob:x', revokeObjectURL() {} }),
    Blob, File, FormData,
    navigator: media ? media.navigator || {} : {},
    MediaRecorder: media ? media.MediaRecorder : undefined,
    AbortController, DOMException, console,
  };
  vm.createContext(sandbox);
  vm.runInContext(readFileSync(path.join(dir, 'console.js'), 'utf8'), sandbox, { filename: 'console.js' });
  return { window, doc, registry, fetcher: f, clock, storage, sandbox };
}

const settle = async () => { for (let i = 0; i < 4; i++) await new Promise((r) => setImmediate(r)); };
const textOf = (n) => (n.children || []).reduce((s, c) => s + ' ' + textOf(c), n.textContent || '');
const walk = (n, out = []) => { out.push(n); (n.children || []).forEach((c) => walk(c, out)); return out; };
const find = (n, pred) => walk(n).find(pred) || null;
const findAll = (n, pred) => walk(n).filter(pred);

/* 初始加载：项目列表 + 空工单列表 */
async function boot(opts) {
  const s = makeSandbox(opts);
  s.fetcher.calls[0].resolveJSON(200, { projects: ['demo'], model_enabled: true });
  await settle();
  return s;
}

/* ---- 1. 材料渲染：音频回放、视频、HTML 隔离预览、Markdown 查看 ---- */
{
  const s = await boot();
  const box = s.doc.createElement('div');
  const convID = 'c1';
  vm.runInContext('renderMaterial', s.sandbox)(box, {
    id: 'm1', name: '语音.webm', content_type: 'audio/webm', size: 1024,
    ref: '/api/conversations/c1/materials/m1',
  }, convID);
  const audio = find(box, (n) => n.tagName === 'audio');
  assert.ok(audio, 'audio element rendered');
  assert.ok(audio.controls, 'audio controls on');
  assert.equal(audio.src, '/api/conversations/c1/materials/m1', 'audio src is the material endpoint');
  assert.ok(find(box, (n) => n.textContent === '下载'), 'download link present');

  const box2 = s.doc.createElement('div');
  vm.runInContext('renderMaterial', s.sandbox)(box2, {
    id: 'm2', name: '录屏.mp4', content_type: 'video/mp4', size: 2048,
    ref: '/api/conversations/c1/materials/m2',
  }, convID);
  assert.ok(find(box2, (n) => n.tagName === 'video' && n.controls), 'video element rendered');

  const box3 = s.doc.createElement('div');
  vm.runInContext('renderMaterial', s.sandbox)(box3, {
    id: 'm3', name: '原型.html', content_type: 'text/html', size: 300,
    ref: '/api/conversations/c1/materials/m3',
  }, convID);
  const htmlBtn = find(box3, (n) => n.tagName === 'button' && n.textContent === '隔离预览');
  assert.ok(htmlBtn, 'html preview button rendered');
  htmlBtn.click();
  const dlg = s.registry['material-preview'];
  assert.ok(dlg.open, 'preview dialog opened');
  const frame = find(s.registry['material-preview-body'], (n) => n.tagName === 'iframe');
  assert.ok(frame, 'iframe rendered');
  assert.equal(frame.sandbox, 'allow-scripts', 'iframe sandboxed without same-origin');
  assert.equal(frame.src, '/api/conversations/c1/materials/m3', 'iframe loads the material');
  dlg.close();
  assert.equal(s.registry['material-preview-body'].children.length, 0, 'dialog body unloaded on close');

  const box4 = s.doc.createElement('div');
  vm.runInContext('renderMaterial', s.sandbox)(box4, {
    id: 'm4', name: '说明.md', content_type: 'text/markdown', size: 120,
    ref: '/api/conversations/c1/materials/m4',
  }, convID);
  const mdBtn = find(box4, (n) => n.tagName === 'button' && n.textContent === '查看内容');
  assert.ok(mdBtn, 'markdown view button rendered');
  mdBtn.click();
  const mdCall = s.fetcher.calls[s.fetcher.calls.length - 1];
  assert.equal(mdCall.url, '/api/conversations/c1/materials/m4', 'markdown fetch uses material endpoint');
  mdCall.resolveText(200, '# 需求说明\n- 第一版');
  await settle();
  const pre = find(s.registry['material-preview-body'], (n) => n.tagName === 'pre');
  assert.ok(pre && pre.textContent.includes('# 需求说明'), 'markdown text shown');

  // 引用地址校验失败：不给展示或下载
  const box5 = s.doc.createElement('div');
  vm.runInContext('renderMaterial', s.sandbox)(box5, {
    id: 'm5', name: 'x.png', content_type: 'image/png',
    ref: '/api/conversations/other/materials/m5',
  }, convID);
  assert.ok(textOf(box5).includes('材料地址校验失败'), 'ref mismatch blocked');
  assert.ok(!find(box5, (n) => n.textContent === '下载'), 'no download for unverified ref');
}

/* ---- 2. 录音失败路径：不支持、授权被拒绝 ---- */
{
  const s = await boot();
  s.registry['talk-record'].click();
  await settle();
  assert.ok(s.registry['talk-banner'].textContent.includes('不支持录音'),
    'unsupported browser shows fixed banner: ' + s.registry['talk-banner'].textContent);
}
{
  const s = await boot({ media: { navigator: { mediaDevices: { getUserMedia: () => Promise.reject(Object.assign(new Error('denied'), { name: 'NotAllowedError' })) } }, MediaRecorder: class {} } });
  s.registry['talk-record'].click();
  await settle();
  assert.ok(s.registry['talk-banner'].textContent.includes('麦克风授权被拒绝'),
    'denied mic shows actionable banner: ' + s.registry['talk-banner'].textContent);
}

/* ---- 3. 录音正常路径：MediaRecorder 产物进入待发列表并可回听 ---- */
{
  let recInstance = null;
  class MediaRecorderStub {
    constructor(stream) {
      this.stream = stream; this.mimeType = 'audio/webm'; this.state = 'inactive';
      this.listeners = {};
      recInstance = this;
    }
    addEventListener(t, fn) { (this.listeners[t] ||= []).push(fn); }
    start() { this.state = 'recording'; }
    stop() { this.state = 'inactive'; (this.listeners.stop || []).forEach((fn) => fn()); }
  }
  const track = { stop() {} };
  const stream = { getTracks: () => [track] };
  const s = await boot({ media: { navigator: { mediaDevices: { getUserMedia: () => Promise.resolve(stream) } }, MediaRecorder: MediaRecorderStub } });
  s.registry['talk-record'].click();
  await settle();
  assert.ok(recInstance && recInstance.state === 'recording', 'recording started');
  assert.ok(s.registry['talk-record'].textContent === '停止录音', 'button shows stop state');
  recInstance.listeners.dataavailable.forEach((fn) => fn({ data: new Blob(['abc'], { type: 'audio/webm' }) }));
  s.registry['talk-record'].click(); // 用户点“停止录音”按钮结束
  await settle();
  const rows = findAll(s.registry['talk-file-list'], (n) => n.className === 'file-row');
  assert.ok(rows.length === 1, 'recorded clip queued as pending file');
  assert.ok(textOf(rows[0]).includes('.webm'), 'queued clip is a .webm: ' + textOf(rows[0]));
  assert.ok(s.registry['talk-record'].textContent === '录音', 'button reset after stop');
}

/* ---- 4. 刷新恢复：标签页与会话在 reload 后还原 ---- */
{
  const s = await boot();
  s.registry['tab-talk'].click();
  const listCall = s.fetcher.calls[s.fetcher.calls.length - 1];
  assert.ok(listCall.url === '/api/conversations', 'talk tab loads conversations');
  listCall.resolveJSON(200, { conversations: [{ id: 'c9', project: 'demo', updated_at: new Date().toISOString() }] });
  await settle();
  const convNode = find(s.registry['conv-list'], (n) => n.className.includes('conv'));
  convNode.click();
  const convCall = s.fetcher.calls[s.fetcher.calls.length - 1];
  assert.ok(convCall.url.includes('/api/conversations/c9'), 'conversation fetched');
  convCall.resolveJSON(200, { id: 'c9', project: 'demo', messages: [], drafts: [], round: null });
  await settle();
  const saved = JSON.parse(s.storage.getItem('cv-view'));
  assert.equal(saved.tab, 'talk', 'tab saved');
  assert.equal(saved.conv, 'c9', 'conversation saved');

  // 新“页面加载”：同一 sessionStorage，全新沙箱
  const s2 = makeSandbox({ sessionFrom: s.storage });
  // 手动共享存储：makeSandbox 内部生成独立 storage，这里直接复制
  s2.storage._map.clear();
  for (const [k, v] of s.storage._map) s2.storage._map.set(k, v);
  s2.fetcher.calls[0].resolveJSON(200, { projects: ['demo'], model_enabled: true });
  await settle();
  const restoredConv = s2.fetcher.calls.find((c) => c.url.includes('/api/conversations/c9'));
  assert.ok(restoredConv, 'reload reopens the previous conversation');
  assert.ok(s2.registry['tab-talk'].classList.contains('active'), 'reload restores the talk tab');
  restoredConv.resolveJSON(200, { id: 'c9', project: 'demo', messages: [], drafts: [], round: null });
  await settle();
}

/* ---- 5. 发送失败保留原文与附件（断线失败路径） ---- */
{
  const s = await boot();
  // 打开已有会话
  s.registry['tab-talk'].click();
  const lc = s.fetcher.calls[s.fetcher.calls.length - 1];
  lc.resolveJSON(200, { conversations: [{ id: 'c7', project: 'demo', updated_at: new Date().toISOString() }] });
  await settle();
  const convNode = find(s.registry['conv-list'], (n) => n.className.includes('conv'));
  convNode.click();
  const cc = s.fetcher.calls[s.fetcher.calls.length - 1];
  cc.resolveJSON(200, { id: 'c7', project: 'demo', messages: [], drafts: [], round: null });
  await settle();
  s.registry['talk-text'].value = '断线前的一条消息';
  s.registry['talk-form'].dispatchEvent({ type: 'submit', preventDefault() {} });
  const sendCall = s.fetcher.calls[s.fetcher.calls.length - 1];
  assert.equal(sendCall.url, '/api/conversations/talk', 'talk posted');
  sendCall.reject(new Error('网络中断'));
  await settle();
  assert.ok(s.registry['talk-banner'].className.includes('error'), 'failure banner shown');
  assert.ok(s.registry['talk-banner'].textContent.includes('网络中断'), 'sanitized cause shown');
  assert.equal(s.registry['talk-text'].value, '断线前的一条消息', 'draft text kept for retry');
}

console.log('webmaterials_test: all checks passed');
