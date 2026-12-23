'use strict';
/* 运行态视图：只读展示系统级运行事实 —— 在线 Runner 数与运行中/容量/可再领单、
   活跃 Team、项目合并队列与渠道健康。唯一数据来源是受控制台鉴权的
   GET /api/status，用本模块独立的 fetch（GET、no-store）发起，不复用
   共享 api；本模块不产生任何写入。
   生命周期由 CV.setStatusActive(是否处于运行态标签页) 驱动：切走或浏览器
   隐藏时取消定时器并中止在途请求，绝不后台唤醒；返回或恢复可见时立即
   刷新。刷新计票使晚到、被中止的响应一律作废，旧响应永不覆盖新快照。
   失败即清除旧快照：HTTP 失败只显示固定文案与数字状态码（不读响应体），超时（含读
   body 时）、网络错误或数据畸形（负数、小数、无效日期、未知阶段与渠道状态）同理，
   绝不展示异常响应原文，横幅提供重试入口。全部内容经 textContent 渲染。 */
(function () {
  var CV = window.CV;
  if (!CV || !CV.$) return;
  var REFRESH_MS = 10000;
  var TIMEOUT_MS = 10000;
  var rev = 0;       // 计票：新刷新、切走或隐藏都使旧响应作废
  var timer = null;
  var ctl = null;    // 在途请求的 AbortController
  var body = null;
  var tabOn = false; // 运行态标签页是否处于前台

  var STAGE_NAMES = { wait: '排队等待', verify: '验证中', checks: '检查中', publish: '发布中' };
  var WAIT_KIND_NAMES = { checks: '托管 CI 检查', merge: '合入', publish: '发布',
    review: '审查', close: '关闭工单', remote: '远端读取', claim: '领取', queue: '合并队列', model: '模型服务' };
  var INTAKE_NAMES = { disabled: '未启用', unknown: '未知', ok: '正常', error: '异常' };
  var FEISHU_NAMES = { disabled: '未启用', webhook: 'Webhook', connecting: '长连接建立中',
    connected: '长连接已连接', disconnected: '长连接已断开' };

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined && text !== null && text !== '') e.textContent = text;
    return e;
  }
  function badge(text, cls) { return el('span', 'badge ' + (cls || ''), text); }
  function mono(text) { return el('code', 'mono', text); }
  function kv(parent, label, value) { CV.kvLine(parent, label, value); }
  function fmtTime(iso) { return iso ? new Date(iso).toLocaleString() : '—'; }
  function emptyLine(text) { return el('div', 'emptyline', text); }

  /* ---- 响应形状校验：缺省、类型不符、负数、无效日期或未知枚举都算畸形 ---- */
  function isCount(n) { return Number.isSafeInteger(n) && n >= 0; }
  function isDate(s) { return typeof s === 'string' && !isNaN(new Date(s).getTime()); }
  // 等待的下次时间按 RFC3339 严格校验：既要格式与真实日历有效，也要能被 Date 解析。
  function isRFC3339(s) {
    if (typeof s !== 'string') return false;
    var m = /^(\d{4})-(\d{2})-(\d{2})[Tt](\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(?:[Zz]|([+-])(\d{2}):(\d{2}))$/.exec(s);
    if (!m) return false;
    var y = +m[1], mo = +m[2], d = +m[3], h = +m[4], mi = +m[5], se = +m[6];
    var oh = m[8] === undefined ? 0 : +m[8], om = m[9] === undefined ? 0 : +m[9];
    if (mo < 1 || mo > 12 || h > 23 || mi > 59 || se > 59 || oh > 23 || om > 59) return false;
    var leap = (y % 4 === 0 && y % 100 !== 0) || y % 400 === 0;
    var days = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    if (d < 1 || d > days[mo - 1]) return false;
    return !isNaN(new Date(s).getTime());
  }
  // 可选 wait 由服务端只投影未到期的持久化等待事实；形状必须完整合法，
  // 任一字段畸形都拒绝整份响应，绝不猜测或降级渲染。
  function validWait(w) {
    if (!w || typeof w !== 'object' || Array.isArray(w)) return false;
    if (typeof w.kind !== 'string' || !Object.hasOwn(WAIT_KIND_NAMES, w.kind)) return false;
    if (typeof w.fault !== 'boolean') return false;
    if (!Number.isSafeInteger(w.count) || w.count < 1) return false;
    if (!isRFC3339(w.next)) return false;
    if (w.reason !== undefined && typeof w.reason !== 'string') return false;
    return true;
  }
  function isChan(c, states) {
    return !!c && typeof c === 'object' && !Array.isArray(c) &&
      typeof c.state === 'string' && Object.hasOwn(states, c.state) &&
      (c.at === undefined || isDate(c.at));
  }
  // 审计保全缺口：服务端只投影已脱敏、有界的事实；字段类型必须严格合法。
  function validAuditGap(g) {
    if (!g || typeof g !== 'object' || Array.isArray(g)) return false;
    if (typeof g.scope !== 'string' || typeof g.reason !== 'string') return false;
    if (g.event_id !== undefined && typeof g.event_id !== 'string') return false;
    if (g.preserved_at !== undefined && !isDate(g.preserved_at)) return false;
    if (g.at !== undefined && !isDate(g.at)) return false;
    return true;
  }
  function validAuditPreservation(a) {
    if (!a || typeof a !== 'object' || Array.isArray(a)) return false;
    if (!isCount(a.pending) || typeof a.complete !== 'boolean') return false;
    if (a.gaps !== undefined) {
      if (!Array.isArray(a.gaps)) return false;
      for (var i = 0; i < a.gaps.length; i++) {
        if (!validAuditGap(a.gaps[i])) return false;
      }
    }
    if (a.truncated !== undefined && typeof a.truncated !== 'boolean') return false;
    if (a.unpreserved !== undefined && !isCount(a.unpreserved)) return false;
    if (a.last_unpreserved !== undefined && !validAuditGap(a.last_unpreserved)) return false;
    if (a.diagnostic !== undefined && typeof a.diagnostic !== 'string') return false;
    return true;
  }
  function validStatus(d) {
    if (!d || typeof d !== 'object' || Array.isArray(d)) return false;
    if (!Array.isArray(d.runners) || !Array.isArray(d.teams) || !Array.isArray(d.projects)) return false;
    if (!d.channels || typeof d.channels !== 'object' || Array.isArray(d.channels) ||
        !isChan(d.channels.intake, INTAKE_NAMES) || !isChan(d.channels.feishu, FEISHU_NAMES)) return false;
    // 顶层 audit_preservation 是可选扩展：旧版服务端缺字段时保持既有渲染。
    if (d.audit_preservation !== undefined && !validAuditPreservation(d.audit_preservation)) return false;
    var i, j, r, tm, p, q;
    for (i = 0; i < d.runners.length; i++) {
      r = d.runners[i];
      if (!r || typeof r !== 'object' || Array.isArray(r)) return false;
      if (typeof r.id !== 'string' || typeof r.version !== 'string') return false;
      if (!isCount(r.capacity) || !isCount(r.active) || typeof r.online !== 'boolean') return false;
      if (!isDate(r.started_at) || !isDate(r.last_seen)) return false;
    }
    for (i = 0; i < d.teams.length; i++) {
      tm = d.teams[i];
      if (!tm || typeof tm !== 'object' || Array.isArray(tm)) return false;
      if (typeof tm.project !== 'string' || typeof tm.issue !== 'string' ||
          !isCount(tm.ttl_seconds) ||
          typeof tm.waiting !== 'boolean' || typeof tm.started !== 'boolean') return false;
      // title 与 snapshot 都是可选字段：非字符串标题按缺失处理，非法快照只在
      // 对应卡片内给占位提示（见 renderTeams），都不拖垮整页其它卡片。
    }
    for (i = 0; i < d.projects.length; i++) {
      p = d.projects[i];
      if (!p || typeof p !== 'object' || Array.isArray(p)) return false;
      if (typeof p.name !== 'string' || typeof p.kind !== 'string' ||
          typeof p.base !== 'string' ||
          typeof p.manual !== 'boolean' || typeof p.require_spec !== 'boolean') return false;
      if (!Array.isArray(p.queue)) return false;
      if (p.queue_error !== undefined && typeof p.queue_error !== 'boolean') return false;
      for (j = 0; j < p.queue.length; j++) {
        q = p.queue[j];
        if (!q || typeof q !== 'object' || Array.isArray(q)) return false;
        if (typeof q.issue !== 'string' || typeof q.stage !== 'string' ||
            !Object.hasOwn(STAGE_NAMES, q.stage) || !isCount(q.drifts)) return false;
        if (q.note !== undefined && typeof q.note !== 'string') return false;
        if (q.wait !== undefined && !validWait(q.wait)) return false;
      }
    }
    return true;
  }

  /* ---- 渲染：全部经 textContent ---- */
  /* 只统计在线 Runner，术语与下方 Runner 卡片一致（容量/活跃/剩余容量）：
     运行中与总容量是各节点合计，可再领是各节点 max(0, 容量-活跃) 之和，
     超容量节点不虚增其它节点的可再领数；失联节点完全排除。 */
  function summaryLine(runners) {
    var online = 0, run = 0, cap = 0, spare = 0;
    runners.forEach(function (r) {
      if (!r.online) return;
      online++;
      run += r.active;
      cap += r.capacity;
      spare += Math.max(0, r.capacity - r.active);
    });
    return '在线 Runner ' + online + ' 台 · 失联 ' + (runners.length - online) + ' 台 · 运行中 ' +
      run + ' / ' + cap + '（可再领 ' + spare + ' 单）';
  }

  function renderRunners(runners, teams, root) {
    root.appendChild(el('h2', '', 'Runner 与活跃 Team'));
    var byRunner = new Map();
    teams.forEach(function (tm) {
      var id = typeof tm.runner_id === 'string' ? tm.runner_id : '';
      if (!byRunner.has(id)) byRunner.set(id, []);
      byRunner.get(id).push(tm);
    });
    if (!runners.length && !teams.length) {
      root.appendChild(emptyLine('暂无 Runner 上报，当前没有活跃 Team。'));
      return;
    }
    var grid = el('div', 'grid runner-grid');
    runners.forEach(function (r) {
      var card = el('div', 'runner' + (r.online ? '' : ' offline'));
      var head = el('div', 'r-head');
      var name = typeof r.name === 'string' && r.name;
      head.appendChild(name ? el('span', 'r-name', name) : mono(r.id));
      head.appendChild(r.online ? badge('在线', 'st-online') : badge('失联', 'st-offline'));
      card.appendChild(head);
      if (name) card.appendChild(el('div', 'runner-id', r.id));
      kv(card, '活跃 / 容量', r.active + ' / ' + r.capacity);
      kv(card, '版本', r.version || '—');
      if (r.online) kv(card, '剩余容量', String(Math.max(0, r.capacity - r.active)));
      kv(card, '启动时间', fmtTime(r.started_at));
      kv(card, '最近上报', fmtTime(r.last_seen));
      if (!r.online) card.appendChild(el('div', 'warnline', '超过失联阈值未上报。'));
      renderTeams(byRunner.get(r.id) || [], card);
      byRunner.delete(r.id);
      grid.appendChild(card);
    });
    // Claim ownership is available before the first heartbeat and survives
    // a Server restart. Keep these Teams visible in their own Runner groups.
    byRunner.forEach(function (group, id) {
      var card = el('div', 'runner');
      var named = group.find(function (tm) { return typeof tm.runner_name === 'string' && tm.runner_name; });
      var label = named ? named.runner_name : id || '未记录 Runner';
      var head = el('div', 'r-head');
      head.appendChild(el('span', 'r-name', label));
      if (id) head.appendChild(badge('暂无心跳', 'st-disabled'));
      card.appendChild(head);
      if (named && id) card.appendChild(el('div', 'runner-id', id));
      renderTeams(group, card);
      grid.appendChild(card);
    });
    root.appendChild(grid);
  }

  function renderTeams(teams, root) {
    var list = el('div', 'team-list');
    root.appendChild(list);
    if (!teams.length) {
      list.appendChild(emptyLine('当前没有活跃 Team。'));
      return;
    }
    teams.forEach(function (tm) {
      var card = el('div', 'team');
      var head = el('div', 'r-head');
      head.appendChild(el('span', 'r-name', tm.project + ' · #' + tm.issue));
      head.appendChild(tm.started ? badge('已启动', 'st-online') : badge('未启动', 'st-disabled'));
      if (tm.waiting) head.appendChild(badge('等待答复', 'waiting'));
      if (typeof tm.stage === 'string' && tm.stage && !(tm.waiting && tm.stage === '等待答复')) {
        head.appendChild(badge(tm.stage, 'st-disabled'));
      }
      card.appendChild(head);
      // 可选标题：非字符串按缺失处理，不上线。
      if (typeof tm.title === 'string' && tm.title) card.appendChild(el('div', 'r-sub', tm.title));
      // 租约 TTL 是心跳续期倒计时，弱化为次要信息，避免被误读为任务超时。
      kv(card, '租约心跳', '剩余 ' + tm.ttl_seconds + ' 秒（续期即刷新）');
      // 在途工单的运行快照：与协作视图共用同一渲染（CV.snapshot）。
      // null 与缺失同样视为尚未上报，给明确空态，不留白；非法快照只在此
      // 卡片内给占位提示并拒绝渲染内容，不影响其它卡片。
      if (tm.snapshot === undefined || tm.snapshot === null) {
        card.appendChild(emptyLine('当前运行尚未上报运行状态（刚启动或旧版进程运行中）。'));
      } else if (CV.snapshot.valid(tm.snapshot)) {
        CV.snapshot.render(card, tm.snapshot);
      } else {
        card.appendChild(el('div', 'warnline', '运行状态内容异常，已拒绝展示。'));
      }
      list.appendChild(card);
    });
  }

  function renderProjects(projects, root) {
    root.appendChild(el('h2', '', '项目与合并队列'));
    if (!projects.length) { root.appendChild(emptyLine('暂无项目。')); return; }
    var grid = el('div', 'grid');
    projects.forEach(function (p) {
      var card = el('div', 'project');
      card.appendChild(el('div', 'r-name', p.name));
      kv(card, '类型', p.kind);
      kv(card, '目标分支', p.base);
      kv(card, '人工审批', p.manual ? '是' : '否');
      kv(card, '要求实施说明', p.require_spec ? '是' : '否');
      if (p.queue_error) {
        card.appendChild(el('div', 'warnline', '合并队列暂不可用。'));
      } else if (!p.queue.length) {
        card.appendChild(emptyLine('队列为空。'));
      } else {
        p.queue.forEach(function (q, i) {
          var line = el('div', 'q-row');
          line.appendChild(el('span', 'q-pos', '第 ' + (i + 1) + ' 位'));
          line.appendChild(mono('#' + q.issue));
          // 正常托管 CI 等待展示为检查中（校验原 stage 后再按等待事实呈现），
          // 其它等待保持原阶段徽章。
          var stage = q.wait && q.wait.kind === 'checks' && !q.wait.fault ? 'checks' : q.stage;
          line.appendChild(badge(STAGE_NAMES[stage], 'stage-' + stage));
          line.appendChild(el('span', 'q-drift', '连续失败 ' + q.drifts + ' 次'));
          if (q.note) line.appendChild(el('span', 'q-note', '说明：' + q.note));
          if (q.wait) {
            var w = q.wait;
            var ci = w.kind === 'checks' && !w.fault;
            var detail = ci
              ? '等待 CI 完成：已查询 ' + w.count + ' 次 · 下次查询：' + fmtTime(w.next)
              : '外部故障自动重试（步骤：' + WAIT_KIND_NAMES[w.kind] + '）· 第 ' + w.count +
                ' 次重试 · 下次重试：' + fmtTime(w.next);
            if (w.reason) detail += ' · 原因：' + w.reason;
            line.appendChild(el('span', 'q-wait ' + (ci ? 'q-wait-ci' : 'q-wait-fault'), detail));
          }
          card.appendChild(line);
        });
      }
      grid.appendChild(card);
    });
    root.appendChild(grid);
  }

  function channelRow(label, c, names, atLabel) {
    var row = el('div', 'channel');
    row.appendChild(el('span', 'r-name', label));
    row.appendChild(badge(names[c.state], 'st-' + c.state));
    if (c.at) kv(row, atLabel, fmtTime(c.at));
    return row;
  }

  function renderChannels(channels, root) {
    root.appendChild(el('h2', '', '渠道健康'));
    root.appendChild(channelRow('Intake 讨论服务', channels.intake, INTAKE_NAMES, '最近调用'));
    root.appendChild(channelRow('飞书', channels.feishu, FEISHU_NAMES, '最近状态时间'));
  }

  function auditGapRow(g) {
    var row = el('div', 'q-row audit-gap');
    row.appendChild(el('span', 'q-pos', g.scope === '*' ? '未路由（*）' : g.scope));
    if (g.event_id) row.appendChild(mono(g.event_id));
    var at = g.preserved_at || g.at;
    if (at) row.appendChild(el('span', 'q-drift', (g.preserved_at ? '保全时间：' : '时间：') + fmtTime(at)));
    row.appendChild(el('span', 'q-note', '原因：' + g.reason));
    return row;
  }

  function renderAuditPreservation(a, root) {
    if (a === undefined) return;
    root.appendChild(el('h2', '', '审计留证'));
    var box = el('div', 'audit-preservation');
    var pending = a.pending || 0;
    var unpreserved = a.unpreserved || 0;
    var diag = typeof a.diagnostic === 'string' ? a.diagnostic : '';
    if (a.complete && pending === 0 && unpreserved === 0 && !diag) {
      box.appendChild(el('div', 'emptyline', '审计留证完整：没有待补或无法保全的事实。'));
      root.appendChild(box);
      return;
    }
    if (pending > 0) {
      box.appendChild(el('div', 'warnline',
        '审计待补 ' + pending + ' 条：事实已保全，归档恢复后自动补齐，不重做外部动作。'));
      var gaps = Array.isArray(a.gaps) ? a.gaps : [];
      gaps.forEach(function (g) { box.appendChild(auditGapRow(g)); });
      if (a.truncated) {
        box.appendChild(el('div', 'q-note', '待补记录超过显示上限，仅列出前 ' + gaps.length + ' 条。'));
      }
    }
    if (unpreserved > 0 || a.last_unpreserved) {
      var u = a.last_unpreserved;
      var count = unpreserved > 0 ? unpreserved : 1;
      box.appendChild(el('div', 'warnline',
        '审计无法保全 ' + count + ' 条：事实未落盘，进程重启后无法重建，请查看诊断。'));
      if (u) box.appendChild(auditGapRow(u));
    }
    if (diag) box.appendChild(el('div', 'warnline', '审计保全状态异常：' + diag));
    if (pending === 0 && unpreserved === 0 && !diag && !a.complete) {
      box.appendChild(el('div', 'warnline', '审计留证状态未完整确认。'));
    }
    root.appendChild(box);
  }

  function render(d) {
    body.textContent = '';
    body.appendChild(el('div', 'status-summary', summaryLine(d.runners)));
    renderRunners(d.runners, d.teams, body);
    renderProjects(d.projects, body);
    renderChannels(d.channels, body);
    renderAuditPreservation(d.audit_preservation, body);
  }

  /* ---- 横幅与失败处理：文案固定，绝不携带响应原文 ---- */
  function setMeta(text) { CV.$('status-meta').textContent = text; }
  function showError(msg) {
    CV.banner('status-banner', 'error', msg);
    var bar = CV.$('status-banner');
    bar.appendChild(document.createTextNode(' '));
    bar.appendChild(CV.actionButton('重试', '', function () { refresh(); }));
  }
  function fail(msg) {
    body.textContent = '';
    setMeta('未显示运行态数据。');
    showError(msg);
  }

  /* ---- 生命周期：运行态可见才拉取，切走或隐藏立即停止 ---- */
  function running() { return tabOn && !document.hidden; }
  function stop() {
    if (timer) { clearTimeout(timer); timer = null; }
    if (ctl) { ctl.abort(); ctl = null; }
    rev++; // 在途响应随之作废
  }
  function schedule() {
    if (timer) clearTimeout(timer);
    timer = setTimeout(function () { timer = null; refresh(); }, REFRESH_MS);
  }

  function refresh() {
    if (timer) { clearTimeout(timer); timer = null; }
    if (ctl) ctl.abort();
    var t = ++rev;
    var c = new AbortController();
    ctl = c;
    var timedOut = false;
    var to = setTimeout(function () { timedOut = true; c.abort(); }, TIMEOUT_MS);
    var done = function () {
      clearTimeout(to);
      if (ctl === c) ctl = null;
    };
    fetch('/api/status', { method: 'GET', cache: 'no-store', credentials: 'same-origin', signal: c.signal })
      .then(function (res) {
        if (!res.ok) { // 非 2xx：直接给固定 HTTP 提示，不读响应体
          done();
          if (t !== rev || !running()) return;
          fail('运行态读取失败（HTTP ' + res.status + '）。已清除旧快照，可点击重试。');
          return;
        }
        return res.json().then(function (d) {
          done();
          if (t !== rev || !running()) return; // 晚到、已切走或已隐藏：作废
          if (!validStatus(d)) fail('运行态数据格式异常，已清除旧快照，可点击重试。'); // null 亦然
          else {
            render(d);
            CV.clearBanner('status-banner');
            setMeta('更新于 ' + new Date().toLocaleTimeString() + '，每 10 秒自动刷新。');
          }
        }, function () { // 200 读取 body 失败：超时与解析异常分开说
          done();
          if (t !== rev || !running()) return;
          fail(timedOut ? '运行态读取失败：响应超时。已清除旧快照，可点击重试。'
                        : '运行态数据格式异常，已清除旧快照，可点击重试。');
        });
      }).catch(function () {
        done();
        if (t !== rev || !running()) return;
        fail(timedOut ? '运行态读取失败：响应超时。已清除旧快照，可点击重试。'
                      : '运行态读取失败：网络异常。已清除旧快照，可点击重试。');
      }).then(function () {
        if (t === rev && running()) schedule();
      });
  }

  function onVisibility() { if (tabOn) { running() ? refresh() : stop(); } }

  CV.setStatusActive = function (on) {
    if (!body) {
      body = CV.$('status-body');
      CV.$('status-refresh').addEventListener('click', function () { refresh(); });
      document.addEventListener('visibilitychange', onVisibility);
    }
    tabOn = !!on;
    if (tabOn) refresh();
    else stop();
  };
})();
