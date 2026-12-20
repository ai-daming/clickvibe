'use strict';
/* 存储与回收视图（#597）：只读展示管理目录总占用、各目录占比、最近 7 天
   趋势、最近回收时间与实际释放量、预计可回收量、未回收类别与原因，以及
   阈值告警。唯一数据来源是受控制台鉴权的 GET /api/storage，用本模块独立
   的 fetch（GET、no-store）发起，本模块不产生任何写入。
   生命周期由 CV.setStorageActive 驱动：切走或浏览器隐藏时取消定时器并中
   止在途请求；刷新计票使晚到、被中止的响应一律作废。失败只显示固定文案
   与数字状态码，绝不展示响应原文；估算、排除、缺失、未知与过期数据如实
   标示。全部内容经 textContent 渲染。 */
(function () {
  var CV = window.CV;
  if (!CV || !CV.$) return;
  var REFRESH_MS = 30000;
  var TIMEOUT_MS = 10000;
  var rev = 0;
  var timer = null;
  var ctl = null;
  var body = null;
  var tabOn = false;

  var STATE_NAMES = {
    measured: '实测', estimated: '估算（可能与相邻目录共享硬链接）',
    excluded: '已排除（计入其他目录）', missing: '缺失', unknown: '未知'
  };

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined && text !== null && text !== '') e.textContent = text;
    return e;
  }
  function kv(parent, label, value) { CV.kvLine(parent, label, value); }
  function fmtTime(iso) { return iso ? new Date(iso).toLocaleString() : '—'; }
  function fmtBytes(n) {
    if (typeof n !== 'number' || !Number.isSafeInteger(n) || n < 0) return '—';
    var units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    var i = 0;
    while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
    return (i === 0 ? n : Math.round(n * 10) / 10) + ' ' + units[i];
  }
  function fmtPct(v) {
    return (typeof v === 'number' && v >= 0 && isFinite(v)) ? Math.round(v * 10) / 10 + '%' : '—';
  }
  function stateText(e) {
    var s = STATE_NAMES[e.state] || '未知';
    if (e.reason) s += '：' + e.reason;
    return s;
  }

  /* ---- 响应形状校验：缺省、类型不符、负数、无效日期都算畸形 ---- */
  function isInt(n) { return typeof n === 'number' && Number.isSafeInteger(n) && n >= 0; }
  function isDate(s) { return typeof s === 'string' && !isNaN(new Date(s).getTime()); }
  function isEntry(e) {
    return !!e && typeof e === 'object' && !Array.isArray(e) &&
      typeof e.label === 'string' && typeof e.kind === 'string' &&
      typeof e.state === 'string' && Object.hasOwn(STATE_NAMES, e.state) &&
      isInt(e.bytes) && isInt(e.age_seconds) && typeof e.confirmed_dead === 'boolean';
  }
  function validStorage(d) {
    if (!d || typeof d !== 'object' || Array.isArray(d)) return false;
    if (!Array.isArray(d.runners) || !Array.isArray(d.trend) || !Array.isArray(d.alerts)) return false;
    if (!isDate(d.generated_at)) return false;
    var i, r, keys, k;
    for (i = 0; i < d.runners.length; i++) {
      r = d.runners[i];
      if (!r || typeof r !== 'object' || Array.isArray(r)) return false;
      if (typeof r.id !== 'string' || !Array.isArray(r.workspaces)) return false;
      if (!isInt(r.admin_bytes) || typeof r.admin_state !== 'string' || !isDate(r.at)) return false;
      if (!r.disk || typeof r.disk !== 'object' || !Array.isArray(r.workspaces)) return false;
      for (k = 0; k < r.workspaces.length; k++) { if (!isEntry(r.workspaces[k])) return false; }
    }
    keys = [d.deploy, d.git];
    for (i = 0; i < keys.length; i++) {
      if (!keys[i] || typeof keys[i] !== 'object' || Array.isArray(keys[i])) return false;
      for (k in keys[i]) {
        if (!Object.hasOwn(keys[i], k)) continue;
        var f = keys[i][k];
        if (!f || typeof f !== 'object' || !isDate(f.at) || typeof f.consecutive_failures !== 'number' ||
            typeof f.reason !== 'string' || typeof f.stale !== 'boolean') return false;
      }
    }
    return true;
  }

  function renderRunner(r, root) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', 'Runner ' + r.id.slice(0, 6) + '…' + (r.stale ? '（采集已过期）' : '')));
    kv(card, '采集时间', fmtTime(r.at));
    kv(card, '管理目录总占用（' + (STATE_NAMES[r.admin_state] || '未知') + '）', fmtBytes(r.admin_bytes));
    if (r.disk && r.disk.state === 'measured') {
      kv(card, '磁盘空间使用率', fmtPct(r.disk.total_bytes > 0 ? 100 * (r.disk.total_bytes - r.disk.free_bytes) / r.disk.total_bytes : NaN));
      kv(card, 'inode 使用率', fmtPct(r.disk.inodes_total > 0 ? 100 * (r.disk.inodes_total - r.disk.inodes_free) / r.disk.inodes_total : NaN));
    } else {
      kv(card, '磁盘占用', '未知' + (r.disk && r.disk.reason ? '：' + r.disk.reason : ''));
    }
    if (r.consecutive_failures > 0) {
      kv(card, '连续回收失败', String(r.consecutive_failures) + (r.last_failure ? '：' + r.last_failure : ''));
    }
    var ws = r.workspaces || [];
    if (ws.length) {
      card.appendChild(el('div', '', '任务工作区'));
      ws.forEach(function (w) {
        kv(card, w.label + (w.confirmed_dead ? '（确认失效残留）' : ''),
          fmtBytes(w.bytes) + ' · ' + stateText(w));
      });
    } else {
      card.appendChild(el('div', 'emptyline', '当前没有任务工作区残留。'));
    }
    if (r.build_cache) kv(card, '专用构建缓存（' + (STATE_NAMES[r.build_cache.state] || '未知') + '）', fmtBytes(r.build_cache.bytes));
    body.appendChild(card);
  }

  function renderReclaim(title, facts, root) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', title));
    var names = Object.keys(facts || {}).sort();
    if (!names.length) {
      card.appendChild(el('div', 'emptyline', '尚无回收事实记录：回收或维护尚未运行，或事实文件不可读。'));
      body.appendChild(card);
      return;
    }
    names.forEach(function (name) {
      var f = facts[name];
      var line = name + '：最近 ' + fmtTime(f.at) + (f.stale ? '（已过期）' : '');
      if (typeof f.freed_bytes === 'number') line += '，实际释放 ' + fmtBytes(f.freed_bytes);
      if (typeof f.reclaimable_bytes === 'number') line += '，预计可回收 ' + fmtBytes(f.reclaimable_bytes);
      else line += '，预计可回收未知';
      if (f.consecutive_failures > 0) line += '，连续失败 ' + f.consecutive_failures + ' 次';
      if (f.reason && f.reason !== 'ok') line += '，原因：' + f.reason;
      card.appendChild(el('div', '', line));
    });
    body.appendChild(card);
  }

  function renderTrend(trend, root) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', '最近 7 天趋势'));
    if (!trend || trend.length < 2) {
      card.appendChild(el('div', 'emptyline', '历史趋势数据不足，按实际采集展示。'));
      body.appendChild(card);
      return;
    }
    var first = trend[0], last = trend[trend.length - 1];
    kv(card, '采样区间', fmtTime(first.at) + ' ～ ' + fmtTime(last.at) + '（' + trend.length + ' 个采样点）');
    kv(card, '管理目录占用变化', fmtBytes(first.admin_bytes) + ' → ' + fmtBytes(last.admin_bytes));
    kv(card, '构建缓存占用变化', fmtBytes(first.build_cache_bytes) + ' → ' + fmtBytes(last.build_cache_bytes));
    kv(card, '磁盘使用率变化', fmtPct(first.disk_used_pct) + ' → ' + fmtPct(last.disk_used_pct));
    kv(card, 'inode 使用率变化', fmtPct(first.inode_used_pct) + ' → ' + fmtPct(last.inode_used_pct));
    body.appendChild(card);
  }

  function renderAlerts(alerts, root) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', '阈值告警'));
    if (!alerts.length) {
      card.appendChild(el('div', 'emptyline', '当前无告警。'));
    } else {
      var names = {
        admin_total: '管理目录总占用超过 30 GiB',
        build_cache: '专用构建缓存超过 10 GiB',
        workspace: '单任务工作区超过 5 GiB',
        dead_residue: '已确认死亡的任务残留超过 2 小时',
        reclaim_failures: '自动回收连续失败达到 3 次',
        disk: '整盘空间或 inode 使用率超过 80%'
      };
      alerts.forEach(function (a) {
        card.appendChild(el('div', 'banner', (names[a.kind] || a.kind) + ' — ' + a.label + (a.detail ? '：' + a.detail : '')));
      });
      card.appendChild(el('div', 'emptyline', '告警仅提示，不改变交付、并发、审批或队列判定。'));
    }
    body.appendChild(card);
  }

  function render(d) {
    body.textContent = '';
    if (!d.runners.length) {
      body.appendChild(el('div', 'emptyline', '尚无 Runner 存储采集数据：采集数据每 10 分钟上报一次。'));
    }
    d.runners.forEach(function (r) { renderRunner(r, body); });
    renderTrend(d.trend, body);
    renderReclaim('部署回收（release-gc）', d.deploy, body);
    renderReclaim('Git 维护回收', d.git, body);
    renderAlerts(d.alerts, body);
    (d.notes || []).forEach(function (n) { body.appendChild(el('div', 'emptyline', n)); });
  }

  function showError(msg) {
    CV.banner('storage-banner', 'error', msg);
  }
  function setMeta(text) { CV.$('storage-meta').textContent = text; }

  function refresh() {
    if (!tabOn) return;
    var my = ++rev;
    if (ctl) ctl.abort();
    ctl = new AbortController();
    var timerId = setTimeout(function () { ctl.abort(); }, TIMEOUT_MS);
    fetch('/api/storage', { cache: 'no-store', credentials: 'same-origin', signal: ctl.signal })
      .then(function (res) {
        if (my !== rev) return null;
        if (!res.ok) { showError('存储视图加载失败（HTTP ' + res.status + '）'); return null; }
        return res.json();
      })
      .then(function (d) {
        if (my !== rev || d === null) return;
        if (!validStorage(d)) { showError('存储视图数据畸形，已按失败处理'); return; }
        CV.banner('storage-banner', '', '');
        render(d);
        setMeta('存储与回收每 30 秒自动刷新。');
      })
      .catch(function () {
        if (my !== rev) return;
        showError('存储视图加载失败（网络错误或超时）');
      })
      .finally(function () { clearTimeout(timerId); });
  }

  function stop() {
    tabOn = false;
    rev++;
    if (timer) { clearInterval(timer); timer = null; }
    if (ctl) { ctl.abort(); ctl = null; }
  }
  function start() {
    if (tabOn) return;
    tabOn = true;
    body = CV.$('storage-body');
    refresh();
    timer = setInterval(refresh, REFRESH_MS);
  }
  CV.setStorageActive = function (on) { on ? start() : stop(); };
  var btn = CV.$('storage-refresh');
  if (btn) btn.addEventListener('click', function () { if (tabOn) refresh(); });
  document.addEventListener('visibilitychange', function () {
    if (document.hidden) stop(); else if (tabOn) { /* start() 由标签页切换驱动 */ }
  });
})();
