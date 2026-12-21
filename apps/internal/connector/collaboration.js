'use strict';
/* 协作与审查视图：只读展示一张工单的团队、交付、审查与 Design Reset 事实。
   数据来源：GET /api/logs/collaboration?project=&issue=（共享 CV.api）；本
   模块从不产生任何写入。在途工单（active_session 有值）另接 SSE
   GET /api/events/stream：type=update 合并突发后重新 GET，type=ping 只证明
   存活并重置静默看门狗；无效包不算存活。连接状态（连接中 / 已连接 / 降级
   回退）显示在专属行上，读取失败与重试只写状态条，互不覆盖；建连失败、
   断流、完全静默、环境不支持 EventSource 或构造抛出时降级到每 15 秒轮询。
   生命周期：同一时刻至多一张挂载卡片持有连接、定时器与在途 GET，全部状态
   属于 mount 闭包，经 current.dispose 一个入口整体卸载；console.js 在清空
   工单详情（项目切换、刷新、工单关闭）时同步调用 CV.collab.unmount，重新
   mount 先完整卸载前一张。切标签或浏览器隐藏同步停止，停止后旧回调、旧流
   与旧超时一律失效；隐藏或工单标签未激活时挂载不发请求不建流，可见后再刷。
   请求私有 AbortController，停止同步清掉本轮超时并中止，旧超时不会再访问
   已卸载状态或误杀新请求。刷新按工单详情的真实 project + issue 计票作废旧
   响应；返回数据先校验形状与归属，失败、错单、缺字段或超时都清除旧数据并
   保留重试按钮。刷新只重写本卡片；全部内容经 textContent 渲染。可选的顶层
   snapshot（冻结契约 protocol/snapshot.go）与 latest_event 由共享的
   CV.snapshot 渲染；顶层可选的 recap 复盘指标逐项渲染，非负安全整数
   如实显示（0 显示 0），缺失、null、负数或损坏的数值显示未知，旧报告
   没有 recap 也明确可见未知，毫秒耗时适合人读。 */
(function () {
  var CV = window.CV;
  if (!CV || !CV.api) return;
  var REFRESH_MS = 15000;
  var TIMEOUT_MS = 12000;
  var MERGE_MS = 1000;    // update 突发合并窗口
  var SILENCE_MS = 45000; // 任何事件（含 ping）都未到达的超时，3 倍 ping 间隔
  var openMap = {};       // 工单键 -> { details 键: 是否展开 }
  var current = null;     // 当前挂载卡片的生命周期入口

  var ROLE_NAMES = { lead: 'Lead', worker: 'Worker', reviewer: 'Reviewer' };
  var DEC_NAMES = { approve: '批准', changes: '要求修改', wait: '等待外部条件',
    invite: '评审邀请', reset: '设计重置' };
  var KIND_NAMES = { '': '交付审查', specialist: '正式专项', consult: '咨询' };
  /* 成员卡上的结论关联按该轮真实 kind 标注：正式交付审查、正式专项与
     咨询各用各的名字，咨询不再冒充正式审查。 */
  var REVIEW_KIND_NAMES = { '': '正式审查', specialist: '正式专项', consult: '咨询' };
  var SEV_NAMES = { blocker: '阻塞', suggestion: '建议（不阻塞）', gap: '证据缺口', reset: '设计重置' };
  var ST_NAMES = { open: '打开', resolved: '已解决', overturned: '已被推翻' };
  var STALE_NAME = '失效待复核';
  var HOLD_NAMES = { needs_input: '等待用户答复', approval: '等待批准', blocked: '受阻',
    paused: '已暂停', closed: '已关闭', cancelled: '已取消' };
  var PEND_NAMES = { publish: '发布 PR', review: '记录托管审查', merge: '合入 PR',
    checks: '等待托管检查结果', close: '关闭 Issue' };

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined && text !== null && text !== '') e.textContent = text;
    return e;
  }
  function badge(text, cls) { return el('span', 'badge ' + (cls || ''), text); }
  function kv(parent, label, value) { CV.kvLine(parent, label, value); }
  function mono(text) { return el('code', 'mono', text); }
  function sub(parent, label, value) {
    if (value) parent.appendChild(el('div', 'sub', label + '：' + value));
  }
  /* 摘要行追加徽标：保持 details 默认标题简短，状态由徽标表达。 */
  function summaryBadge(d, text, cls) {
    var s = d.firstChild;
    s.appendChild(document.createTextNode(' '));
    s.appendChild(badge(text, cls));
  }

  /* 卡片开头的轻量跳转：目标只在点击时刻解析，纯滚动、不发任何请求。
     正文与操作（含审批入口）是工单详情的尾容器，随挂载自动更新；审查与
     交付是本卡片内的审查小节标题。刷新清空、读取失败或尚未渲染时目标
     不存在，按钮安静地不动，不报错也不假装成功。 */
  function jumpTo(t) { if (t) t.scrollIntoView({ block: 'start' }); }
  function sectionHead(root, text) {
    var hs = root.querySelectorAll('h3');
    for (var i = 0; i < hs.length; i++) if (hs[i].textContent === text) return hs[i];
    return null;
  }

  /* collaboration 顶层可选的 latest_event：{time(RFC3339), agent, kind}。 */
  function validLatest(le) {
    if (!le || typeof le !== 'object' || Array.isArray(le)) return false;
    if (typeof le.agent !== 'string' || typeof le.kind !== 'string') return false;
    return typeof le.time === 'string' && !isNaN(new Date(le.time).getTime());
  }

  /* 响应形状校验：渲染路径读到的每个字段必须类型正确，且归属与所查工单
     一致。顶层可选的 snapshot 与 latest_event 一旦出现就必须完整合法；
     不符合即按失败处理，旧数据一律清除。 */
  function validReport(rep, project, issue) {
    if (!rep || typeof rep !== 'object' || Array.isArray(rep)) return false;
    if (rep.project !== project || rep.issue !== issue) return false;
    if (!Array.isArray(rep.members)) return false;
    var rv = rep.review;
    if (!rv || typeof rv !== 'object' || Array.isArray(rv)) return false;
    if (!Array.isArray(rv.rounds) || typeof rv.ready !== 'boolean') return false;
    if (rv.findings !== undefined && !Array.isArray(rv.findings)) return false;
    if (rv.reasons !== undefined && !Array.isArray(rv.reasons)) return false;
    if (rv.stale_resets !== undefined && !Array.isArray(rv.stale_resets)) return false;
    if (rep.delivery !== null && rep.delivery !== undefined &&
        (typeof rep.delivery !== 'object' || Array.isArray(rep.delivery))) return false;
    if (rep.snapshot !== undefined && !CV.snapshot.valid(rep.snapshot)) return false;
    if (rep.latest_event !== undefined && !validLatest(rep.latest_event)) return false;
    return true;
  }

  function mount(card, it, onReport) {
    if (current) current.dispose(); // 重新挂载先完整卸载前一张
    var key = it.project + '#' + it.issue.id;
    card.dataset.collabKey = key;
    var bar = el('div', 'collab-bar');
    var modeLine = el('div', 'collab-mode');
    var body = el('div', 'collab-body');
    card.textContent = '';
    card.appendChild(el('h2', '', '协作与审查'));
    card.appendChild(el('div', 'note',
      '只读展示 Server 记录的协作、审查与交付事实；不含私有消息与凭据。'));
    var jumps = el('div', 'collab-jumps');
    jumps.appendChild(el('span', 'jumps-label', '跳到'));
    jumps.appendChild(CV.actionButton('正文与操作', '', function () {
      var d = CV.$('item-detail');
      jumpTo(d && d.lastElementChild);
    }));
    jumps.appendChild(CV.actionButton('审查与交付', '', function () {
      jumpTo(sectionHead(body, '审查与 Design Reset'));
    }));
    card.appendChild(jumps);
    card.appendChild(bar);
    card.appendChild(modeLine);
    card.appendChild(body);

    // —— 本挂载的全部生命周期状态（mount 闭包私有）——
    var disposed = false, active = true;
    var rev = 0;         // 本挂载计票：新刷新或停止都使旧响应作废
    var timer = null, mergeTimer = null;
    var ctl = null, ctlTimer = null; // 在途请求的 AbortController 与本轮超时
    var stream = null;   // { es, silence, live }：至多一条，属于本挂载
    var degraded = '';   // 非空 = 本挂载已降级的原因，不再尝试重连
    var lastReport = null, inFlight = false, wantMore = false;

    function liveUI() {
      return !document.hidden && !!CV.$('sec-items').classList.contains('active');
    }
    function alive(t) { return !disposed && active && t === rev && card.isConnected; }
    /* 停止一切本挂载启动的活动：定时器、合并窗口、在途 GET（含本轮超时）
       与实时连接。停止后旧回调不可再连、旧超时不会再触发。 */
    function halt() {
      if (timer) { clearTimeout(timer); timer = null; }
      if (mergeTimer) { clearTimeout(mergeTimer); mergeTimer = null; }
      if (ctlTimer) { clearTimeout(ctlTimer); ctlTimer = null; }
      if (ctl) { ctl.abort(); ctl = null; }
      wantMore = false;
      inFlight = false;
      closeStream();
      setMode();
    }
    /* 切标签或浏览器隐藏：同步停止，恢复时再刷。 */
    function suspend() {
      if (disposed) return;
      active = false;
      rev++;
      halt();
    }
    /* 整体卸载：console.js 清空工单详情或重新挂载时调用，幂等。 */
    function dispose() {
      if (disposed) return;
      disposed = true;
      active = false;
      rev++;
      halt();
      document.removeEventListener('visibilitychange', onVisible);
      if (current && current.dispose === dispose) current = null;
    }
    function wake() {
      if (disposed) return;
      if (!card.isConnected) { dispose(); return; }
      active = true;
      if (liveUI()) refresh();
    }
    function setBar(kind, text, retry) {
      bar.className = 'collab-bar' + (kind === 'error' ? ' err' : '');
      bar.textContent = text;
      if (retry) {
        bar.appendChild(document.createTextNode(' '));
        bar.appendChild(CV.actionButton('立即重试', '', function () { refresh(); }));
      }
    }
    /* 失败、错单、缺字段或超时：已显示的旧数据一并清除，页面明确表达
       未知，等待用户重试；绝不留下过期的绿色判定。 */
    function clearStale(msg) {
      lastReport = null;
      if (onReport) onReport(null);
      body.textContent = '';
      body.appendChild(el('div', 'warnline', msg));
    }
    /* 连接状态独立成行：建连中、已连接与降级回退各有措辞；读取失败的
       错误条与重渲染只写 bar / body，永远不覆盖这一行。 */
    function setMode() {
      if (stream) {
        modeLine.textContent = stream.live
          ? '实时推送已连接，每 15 秒自动刷新。'
          : '实时推送连接中…每 15 秒自动刷新。';
      } else if (degraded) {
        modeLine.textContent = '实时推送不可用（' + degraded + '），已回退到每 15 秒自动刷新。';
      } else {
        modeLine.textContent = '每 15 秒自动刷新。';
      }
    }
    /* 降级：关闭连接、记录原因并在连接状态行说明；之后由对账轮询接管，
       本挂载不再尝试重连，直到切换工单重新挂载。 */
    function degrade(reason) {
      degraded = reason;
      closeStream();
      setMode();
    }
    function closeStream() {
      if (!stream) return;
      clearTimeout(stream.silence);
      stream.es.close();
      stream = null;
    }
    /* SSE 实时推送：仅在 active_session 有值时接入。服务端在建立后立即
       推一次 update，Log 新事件和 tick 存快照时也推 update，空闲时每 15
       秒 ping；update 合并突发后重新 GET，连接保持不重连。首个有效消息
       （update/ping）或 onopen 之前只说连接中；无效包既不算已连接也不
       重置静默看门狗，完全收不到任何有效事件时触发降级。 */
    function ensureStream() {
      if (stream || degraded || disposed) return;
      if (typeof EventSource === 'undefined') { degrade('环境不支持 EventSource'); return; }
      var es;
      try {
        es = new EventSource('/api/events/stream?project=' + encodeURIComponent(it.project) +
          '&issue=' + encodeURIComponent(it.issue.id));
      } catch (e) { degrade('连接建立失败'); return; }
      var s = { es: es, silence: null, live: false };
      function onSilence() {
        if (stream !== s || disposed) return;
        if (!card.isConnected) { dispose(); return; }
        degrade('连接静默超时');
      }
      function bump() {
        clearTimeout(s.silence);
        s.silence = setTimeout(onSilence, SILENCE_MS);
      }
      s.silence = setTimeout(onSilence, SILENCE_MS);
      stream = s;
      setMode();
      es.onopen = function () {
        if (stream !== s || disposed) return;
        s.live = true;
        setMode();
      };
      es.onmessage = function (ev) {
        if (stream !== s || disposed) { es.close(); return; }
        if (!card.isConnected) { closeStream(); return; }
        var m = null;
        try { m = JSON.parse(ev.data); } catch (e) { return; } // 无效包不喂狗
        if (!m || (m.type !== 'update' && m.type !== 'ping')) return;
        if (!s.live) { s.live = true; setMode(); }
        bump();
        if (m.type === 'update') poke();
      };
      es.onerror = function () {
        if (stream !== s || disposed) { es.close(); return; }
        degrade('连接中断');
      };
    }
    /* update 合并突发：合并窗口内的多条 update 只发一次 GET；GET 在途时
       只记一次待补，收尾后补发，任何时刻至多一个在途请求。 */
    function poke() {
      if (inFlight) { wantMore = true; return; }
      if (mergeTimer) return;
      mergeTimer = setTimeout(function () {
        mergeTimer = null;
        if (!disposed && card.isConnected && liveUI()) refresh();
      }, MERGE_MS);
    }
    /* 单一定时器：每次调度先取消上一个，重试或后台返回恢复都不会叠加
       多条刷新链。隐藏或切走时不再安排，恢复可见时立即刷新。 */
    function schedule() {
      if (timer) clearTimeout(timer);
      timer = setTimeout(function () {
        timer = null;
        if (!disposed && card.isConnected && liveUI()) {
          if (mergeTimer) return; // 合并窗口即将发出的请求足够新鲜
          refresh();
        }
      }, REFRESH_MS);
    }
    function refresh() {
      if (disposed || !card.isConnected) return;
      if (mergeTimer) { clearTimeout(mergeTimer); mergeTimer = null; }
      if (timer) { clearTimeout(timer); timer = null; }
      if (inFlight) { wantMore = true; return; }
      inFlight = true;
      var t = ++rev;
      if (!lastReport) setBar('load', '正在读取协作与审查记录…');
      var c = new AbortController(); // 请求私有：停止只中止本次请求
      ctl = c;
      var timedOut = false;
      ctlTimer = setTimeout(function () {
        if (ctl !== c) return; // 已被停止或取代：旧超时不误杀新请求
        timedOut = true;
        c.abort();
      }, TIMEOUT_MS);
      CV.api('/api/logs/collaboration?project=' + encodeURIComponent(it.project) +
        '&issue=' + encodeURIComponent(it.issue.id), { signal: c.signal }).then(function (rep) {
        if (ctl === c) { clearTimeout(ctlTimer); ctlTimer = null; ctl = null; }
        if (!alive(t)) return;
        if (!validReport(rep, it.project, it.issue.id)) {
          clearStale('返回数据不完整或与工单不符，已丢弃旧数据。');
          setBar('error', '协作与审查数据不完整或与工单不符。', true);
          return;
        }
        lastReport = rep;
        render(rep, body);
        if (onReport) onReport(rep);
        if (rep.active_session) ensureStream();
        else { closeStream(); degraded = ''; } // 新租约可重新连接
        setMode();
        setBar('ok', '更新于 ' + new Date().toLocaleTimeString() + '。');
      }).catch(function (e) {
        if (ctl === c) { clearTimeout(ctlTimer); ctlTimer = null; ctl = null; }
        if (!alive(t)) return;
        clearStale('最近一次读取未成功，已清除可能过期的旧数据；点击重试重新加载。');
        setBar('error', '读取协作与审查记录失败：' + (timedOut ? '响应超时' : e.message), true);
      }).then(function () {
        if (!alive(t)) return; // 被停止或卸载取代：不碰本挂载状态
        inFlight = false;
        if (wantMore) { wantMore = false; refresh(); return; }
        schedule();
      });
    }
    /* 后台页签返回时立即恢复刷新，隐藏或切走时彻底停止。监听随挂载
       登记、随卸载摘除，同一时刻全页至多一条。 */
    function onVisible() {
      if (disposed) return;
      if (!liveUI()) { suspend(); return; }
      active = true;
      refresh();
    }
    current = { card: card, wake: wake, suspend: suspend, dispose: dispose };
    document.addEventListener('visibilitychange', onVisible);
    setMode();
    if (liveUI()) refresh();
    else setBar('load', '等待页面可见后开始读取。');
  }

  /* 切走「工单」标签页或浏览器隐藏时由 console.js / visibilitychange 调用：
     停止当前卡片的轮询与连接，恢复时立即刷新。 */
  CV.setCollabActive = function (on) {
    if (!current) return;
    if (on) current.wake();
    else current.suspend();
  };

  /* ---- 展开状态：按工单记录，刷新不重置 ---- */

  function openState(key) { return openMap[key] || (openMap[key] = {}); }
  function makeDetails(key, dkey, summaryText) {
    var d = el('details');
    d.dataset.dkey = dkey;
    var s = document.createElement('summary');
    s.textContent = summaryText;
    d.appendChild(s);
    d.open = !!openState(key)[dkey];
    d.addEventListener('toggle', function () { openState(key)[dkey] = d.open; });
    return d;
  }

  function render(rep, body) {
    var key = rep.project + '#' + rep.issue;
    body.textContent = '';
    renderTeam(rep, key, body);
    renderRecap(rep, body);
    renderReview(rep, key, body);
    renderDelivery(rep, key, body);
  }

  /* ---- 复盘指标：报告顶层可选 recap ---- */

  /* 单个复盘数值：非负安全整数如实显示（0 显示 0），null、缺失、负数或
     类型损坏一律未知；不读对象原型，不凭缺失猜零。 */
  function recapMetric(v, unit, human) {
    if (!Number.isSafeInteger(v) || v < 0) return '未知';
    return human ? recapDuration(v) : v + ' ' + unit;
  }
  /* 毫秒耗时适合人读：不足 1 秒显示原值毫秒，1 秒以上显示带毫秒小数的秒，
     60 秒以上显示分秒，1 小时以上显示时分秒。 */
  function recapDuration(ms) {
    if (ms < 1000) return ms + ' 毫秒';
    if (ms < 60000) return String(ms / 1000) + ' 秒';
    var s = Math.round(ms / 1000);
    if (s < 3600) return Math.floor(s / 60) + ' 分 ' + (s % 60) + ' 秒';
    return Math.floor(s / 3600) + ' 小时 ' + Math.floor((s % 3600) / 60) + ' 分 ' + (s % 60) + ' 秒';
  }
  /* phase_ms：各角色模型累计耗时，逐角色独立判定。 */
  function recapPhaseMs(p) {
    if (!p || typeof p !== 'object' || Array.isArray(p)) return '未知';
    var names = { lead: 'Lead', worker: 'Worker', reviewer: 'Reviewer' };
    return Object.keys(names).map(function (role) {
      return names[role] + ' ' + recapMetric(p[role], '毫秒', true);
    }).join(' · ');
  }
  /* 顶层 recap 可选：旧报告没有时也明确显示未知，不让读者误以为无数据
     即为零；recap 损坏不拖垮整张报告，其余部分照常渲染，不暴露正文或
     凭据。沿用现有 kv/note 样式，窄屏与刷新行为不变。 */
  function renderRecap(rep, body) {
    body.appendChild(el('h3', '', '复盘指标'));
    var r = rep.recap;
    if (!r || typeof r !== 'object' || Array.isArray(r)) {
      body.appendChild(el('div', 'note', '复盘指标：未知（本报告未提供复盘数据）。'));
      return;
    }
    kv(body, '角色模型累计耗时', recapPhaseMs(r.phase_ms));
    kv(body, '模型轮次', recapMetric(r.model_rounds, '次'));
    kv(body, '无进展自动中止', recapMetric(r.watchdog_terminations, '次'));
    kv(body, '上下文轮换', recapMetric(r.context_rotations, '次'));
    kv(body, '熔断', recapMetric(r.circuit_breaks, '次'));
    kv(body, '合并队列当前连续失败', recapMetric(r.queue_drifts, '次'));
  }

  /* ---- (a) 团队与分工 ---- */

  function renderTeam(rep, key, body) {
    body.appendChild(el('h3', '', '团队与分工'));
    var act = el('div', 'collab-active' + (rep.active_session ? '' : ' none'));
    if (rep.active_session) {
      act.appendChild(document.createTextNode('当前领取团队（运行标识 '));
      act.appendChild(mono(rep.active_session));
      act.appendChild(document.createTextNode('）。成员是否仍在进行，以工单状态为准。'));
    } else {
      act.textContent = '当前没有持有工单的团队，以下为历史运行记录。';
    }
    body.appendChild(act);
    /* 可选的最新事件与运行快照：在途工单的事实放在当前团队下面最显眼处；
       渲染复用共享的 CV.snapshot（与运行态同一份代码）。 */
    if (rep.latest_event) {
      var le = el('div', 'kv latest-event');
      le.textContent = '最新事件：' + new Date(rep.latest_event.time).toLocaleString() + ' · ' +
        rep.latest_event.agent + ' · ' + rep.latest_event.kind;
      body.appendChild(le);
    }
    if (rep.snapshot) {
      var snapBox = el('div', 'snapshot-wrap');
      CV.snapshot.render(snapBox, rep.snapshot);
      body.appendChild(snapBox);
    } else if (rep.active_session) {
      body.appendChild(el('div', 'note', '当前运行尚未上报运行状态。'));
    }
    var members = rep.members || [];
    if (!members.length) {
      body.appendChild(el('div', 'warnline',
        '暂无成员记录：团队可能尚未组建，或历史记录缺失（未知）。'));
    } else {
      var grid = el('div', 'grid');
      members.slice().sort(function (a, b) { return (b.active ? 1 : 0) - (a.active ? 1 : 0); })
        .forEach(function (m) { grid.appendChild(renderMember(rep, key, m)); });
      body.appendChild(grid);
    }
    if (rep.unattributed > 0) {
      body.appendChild(el('div', 'warnline', '另有 ' + rep.unattributed +
        ' 条早期记录无法归属到具体运行（历史信息不足，未与同名成员合并）。'));
    }
  }

  /* 名字的回退次序：记录的显示名 → 内置专业 → 成员 ID；不从名字推断专业。 */
  function memberName(m) {
    if (m.name) return m.name;
    if (m.specialist === 'builtin') return '内置';
    return m.id;
  }
  function specialistName(m) {
    if (m.specialist === 'builtin') return '内置';
    return m.specialist || '';
  }

  function renderMember(rep, key, m) {
    var card = el('div', 'member' + (m.active ? ' current' : ''));
    var head = el('div', 'm-head');
    head.appendChild(el('span', 'm-name', memberName(m)));
    // 角色是开放字符串：未知值按「角色未记录」显示，不读取对象原型。
    head.appendChild(badge(Object.hasOwn(ROLE_NAMES, m.role) ? ROLE_NAMES[m.role] : '角色未记录',
      'role-' + (m.role || 'unknown')));
    if (m.active) head.appendChild(badge('当前轮', 'current-run'));
    card.appendChild(head);
    kv(card, '成员 ID', m.id);
    // 运行标识逐卡可见：同名成员属于不同运行时各归各的运行，多次领取
    // 时当前轮在前，历史卡片标明其运行已结束。
    var runLine = el('div', 'kv', m.active ? '运行标识：' : '运行标识（历史运行）：');
    runLine.appendChild(mono(m.session || '未记录'));
    card.appendChild(runLine);
    var prof = specialistName(m);
    if (m.specialist || m.version) {
      kv(card, '专业', (prof || '未记录') + (m.version ? ' · 指导版本 ' + m.version : ''));
    }
    var ad = {};
    (m.adoptions || []).forEach(function (a) { ad[a.round] = a; });
    var rounds = m.rounds || [];
    rounds.forEach(function (rd) { card.appendChild(renderRound(key, m, rd, ad[rd.round])); });
    if (!rounds.length) {
      // 只陈述缺失本身：记录里没有派工轮次，不据此猜测该成员的角色或
      // 权限（Lead 的组织与决策就不经派工轮次记录）。
      card.appendChild(el('div', 'note', '无派工轮次记录。'));
    }
    var artifacts = m.artifacts || [];
    if (artifacts.length) {
      artifacts.forEach(function (a) { card.appendChild(renderArtifact(rep, a)); });
    } else if (rounds.length) {
      kv(card, '共享材料', '无');
    }
    (m.messages || []).forEach(function (l) {
      card.appendChild(el('div', 'kv',
        '沟通：与 ' + l.with + ' 发 ' + (l.sent || 0) + ' / 收 ' + (l.received || 0)));
    });
    if ((m.reviews || []).length) {
      card.appendChild(el('div', 'kv', '结论关联：' + reviewLabels(rep, m.reviews).join('、') + '。'));
    }
    return card;
  }

  /* 结论关联按决策记录里该轮的真实 kind 标注，轮次号即关联；该轮不在
     记录中时如实说明，不凭编号猜 kind。 */
  function reviewLabels(rep, reviews) {
    var byRound = {};
    (((rep || {}).review || {}).rounds || []).forEach(function (r) {
      if (r && r.round) byRound[r.round] = r;
    });
    return reviews.map(function (n) {
      var r = byRound[n];
      if (!r) return '第 ' + n + ' 轮（轮次记录缺失）';
      var kind = REVIEW_KIND_NAMES[r.kind || ''] || r.kind || '正式审查';
      return '第 ' + n + ' 轮（' + kind + '）';
    });
  }

  /* 每轮任务一行直接可见的概览：轮次、结论徽标与任务本身；成果状态只区分
     「已交回」（成员自述）与「已进入候选」（Lead 采纳，交付事实），历史或
     被撤回的未完成轮从不说成正在进行。 */
  function renderRound(key, m, rd, a) {
    var wrap = el('div', 'round');
    var st, cls;
    if (rd.done) {
      if (a) { st = '已进入候选'; cls = 'st-resolved'; }
      else { st = '已交回（成员自述）'; cls = ''; }
    } else if (rd.stopped) { st = '已终止（撤回）'; cls = 'st-overturned'; }
    else if (!rd.assigned) { st = '轮次外参与'; cls = 'st-overturned'; }
    else if (m.active) { st = '未交回（进行中或已中断）'; cls = 'st-open'; }
    else { st = '未交回（运行已结束，未完成）'; cls = 'st-open'; }
    var ov = el('div', 'ovline');
    ov.appendChild(el('span', 'round-label', rd.round > 0 ? '第 ' + rd.round + ' 轮' : '轮次外'));
    ov.appendChild(badge(st, cls));
    if (rd.task) ov.appendChild(el('span', 'ov-task', rd.task));
    wrap.appendChild(ov);
    var d = makeDetails(key, 'round-' + m.session + '-' + m.id + '-' + rd.round, '详情');
    sub(d, '成果说明（成员自述）', rd.summary);
    if ((rd.commits || []).length) {
      var cl = el('div', 'sub', '交回的提交 ' + rd.commits.length + ' 个：');
      rd.commits.forEach(function (c) { cl.appendChild(mono(c)); cl.appendChild(document.createTextNode(' ')); });
      d.appendChild(cl);
    }
    if (a) {
      var al = el('div', 'sub', '成果采纳：已进入候选 ');
      al.appendChild(mono(a.candidate));
      if ((a.commits || []).length) {
        al.appendChild(document.createTextNode('（直接采纳提交 ' + a.commits.length + ' 个）'));
      }
      d.appendChild(al);
    } else if (rd.done) {
      d.appendChild(el('div', 'sub', '成果采纳：暂无直接采纳记录（提交仍可能经后续轮次间接进入候选）。'));
    }
    var counters = [];
    if (rd.commands > 0) counters.push('命令进展 ' + rd.commands + ' 条');
    if (rd.failures > 0) counters.push('过程中失败 ' + rd.failures + ' 次');
    if (rd.stopped) counters.push('该轮后被撤回');
    if (counters.length) d.appendChild(el('div', 'sub', counters.join(' · ')));
    wrap.appendChild(d);
    return wrap;
  }

  /* 成果渲染为纯只读展示：与日志页共享同一份归档状态解释（CV.artifactState）。
     状态缺省的旧数据仍可下载；已过期、归档损坏、文件缺失或缺 digest 时
     保留文件名，不给下载链接，也不提供任何标记动作。 */
  function renderArtifact(rep, a) {
    var line = el('div', 'kv');
    line.appendChild(document.createTextNode('共享材料：'));
    var st = CV.artifactState(a);
    if (st.downloadable) {
      var link = document.createElement('a');
      link.textContent = a.file || '(未命名)';
      link.download = String(a.file || 'artifact').split('/').pop();
      link.href = '/api/logs/artifact?' + new URLSearchParams({ project: rep.project, issue: rep.issue, digest: a.digest });
      line.appendChild(link);
      line.appendChild(document.createTextNode('（' + st.text + (st.pinned ? ' · 长期保留' : '') + '）'));
      line.appendChild(document.createTextNode(' '));
      line.appendChild(mono(a.digest));
    } else {
      var why = a.digest ? st.text + '，无法下载' : '归档摘要缺失，无法下载';
      line.appendChild(document.createTextNode((a.file || '(未命名)') + '（' + why + (st.pinned ? ' · 长期保留' : '') + '）'));
    }
    if (a.round > 0) line.appendChild(document.createTextNode('（第 ' + a.round + ' 轮）'));
    return line;
  }

  /* ---- (b) 审查与 Design Reset ---- */

  function renderReview(rep, key, body) {
    var rv = rep.review || {};
    body.appendChild(el('h3', '', '审查与 Design Reset'));
    if (rv.legacy_delivery) {
      body.appendChild(el('div', 'warnline',
        '旧版单人交付记录：无审查轮次历史，审查信息不足；交付依据见「交付」。'));
    }
    body.appendChild(renderVerdict(rv));
    if ((rv.reasons || []).length) {
      var rd = makeDetails(key, 'reasons', '阻塞判定原始依据（Server 重算的英文判定，权威来源）');
      rd.appendChild(el('pre', '', rv.reasons.join('\n')));
      body.appendChild(rd);
    }
    var staleIds = {};
    (rv.stale_resets || []).forEach(function (f) { if (f.id) staleIds[f.id] = true; });
    var rounds = rv.rounds || [];
    var formal = [], consult = [];
    rounds.forEach(function (r) { (r.kind === 'consult' ? consult : formal).push(r); });
    body.appendChild(el('h3', '', '审查轮次（完整历史）'));
    if (!formal.length && !consult.length) {
      if (!rv.legacy_delivery) body.appendChild(el('div', 'note', '暂无审查轮次记录。'));
    } else {
      formal.forEach(function (r) { body.appendChild(renderReviewRound(key, r)); });
      if (consult.length) {
        body.appendChild(el('h3', '', '咨询记录（仅供参考，不进入门禁追踪，不阻塞交付）'));
        consult.forEach(function (r) { body.appendChild(renderReviewRound(key, r)); });
      }
    }
    renderTracker(rv, staleIds, body);
    renderStaleResets(rv, body);
  }

  /* 交付判定：区分「所审版本已通过」（批准只覆盖被审查的版本）与当前最新
     是否已发布（看「交付」的平台记录）；空历史与旧版记录从不说成受阻，
     而是明确未知。 */
  function renderVerdict(rv) {
    var rounds = rv.rounds || [];
    var v = el('div', 'verdict' + (rv.ready ? ' ok' : ''));
    var head = el('div', 'v-head');
    if (!rounds.length) {
      head.appendChild(badge(rv.legacy_delivery ? '旧版交付记录' : '暂无审查记录', 'st-overturned'));
      v.appendChild(head);
      v.appendChild(el('div', 'v-fact', rv.legacy_delivery
        ? '无轮次历史，无法重算审查依据（未知）；交付时的记录见「交付」部分。'
        : '尚无正式审查结论，交付依据未知；当前进展以工单状态为准。'));
      return v;
    }
    head.appendChild(badge(rv.ready ? '所审版本已通过' : '交付未获支持',
      rv.ready ? 'st-resolved' : 'sev-blocker'));
    if (rv.approval > 0) {
      head.appendChild(el('span', '', '第 ' + rv.approval + ' 轮批准支持它所审的候选'));
    }
    v.appendChild(head);
    if (rv.ready) {
      v.appendChild(el('div', 'v-fact',
        '批准只覆盖被审查的版本，不表示当前最新版本已发布；实际发布与合入以「交付」部分为准。'));
      return v;
    }
    var open = (rv.findings || []).filter(function (f) {
      return (f.status || 'open') === 'open' &&
        (f.severity === 'blocker' || f.severity === 'gap' || f.severity === 'reset');
    });
    var counts = { blocker: 0, gap: 0, reset: 0 };
    open.forEach(function (f) { counts[f.severity]++; });
    if (rv.approval > 0) {
      v.appendChild(el('div', 'v-fact', '第 ' + rv.approval + ' 轮批准绑定的是其他候选或版本，不支持本次交付。'));
    } else {
      v.appendChild(el('div', 'v-fact', '尚无支持当前候选的批准轮次。'));
    }
    if (open.length) {
      var parts = [];
      if (counts.blocker) parts.push('阻塞 ' + counts.blocker + ' 项（等待修复）');
      if (counts.gap) parts.push('证据缺口 ' + counts.gap + ' 项（等待证据）');
      if (counts.reset) parts.push('设计重置 ' + counts.reset + ' 项（待重新复核）');
      var line = el('div', 'v-fact', '未解决的发现 ' + open.length + ' 项：' + parts.join('、'));
      open.forEach(function (f) {
        line.appendChild(el('div', 'sub', (f.id ? f.id + ' ' : '') + f.title));
      });
      v.appendChild(line);
    }
    if ((rv.stale_resets || []).length) {
      v.appendChild(el('div', 'v-fact', rv.stale_resets.length +
        ' 项重置解除对当前候选已失效，待复核（见下方列表）。'));
    }
    return v;
  }

  function renderReviewRound(key, r) {
    var d = makeDetails(key, 'review-' + (r.round || 'x') + '-' + r.decision,
      (r.round > 0 ? '#' + r.round : '交付记录'));
    if (r.decision === 'invite') {
      d.firstChild.textContent = (r.round > 0 ? '#' + r.round + ' ' : '') +
        '评审邀请 · ' + (r.assignments || []).length + ' 名评审';
      summaryBadge(d, DEC_NAMES.invite, 'dec-invite');
      return renderInvite(key, r, d);
    }
    if (r.decision === 'reset') {
      var rf = (r.findings || [])[0];
      d.firstChild.textContent = (r.round > 0 ? '#' + r.round : '') +
        ' 设计重置记录' + (rf ? ' · ' + rf.title : '');
      summaryBadge(d, DEC_NAMES[r.decision] || r.decision, 'dec-reset');
      return renderResetRecord(key, r, d);
    }
    d.firstChild.textContent = (r.round > 0 ? '#' + r.round : '交付记录') +
      (r.member ? ' · ' + r.member : '');
    // 对象级通过从摘要行就不叫完整批准：它只覆盖写明的对象。
    var decLabel = (r.decision === 'approve' && r.object) ? '对象批准（局部）'
      : (DEC_NAMES[r.decision] || r.decision);
    summaryBadge(d, decLabel, 'dec-' + r.decision);
    if (r.kind && r.kind !== 'consult') {
      d.firstChild.appendChild(document.createTextNode(' '));
      d.firstChild.appendChild(badge(KIND_NAMES[r.kind] || r.kind, ''));
    }
    kv(d, '结论', r.message);
    kv(d, '审查成员', r.member);
    if (r.reviewer) kv(d, '评审定义', r.reviewer + (r.guidance ? '（指导版本 ' + r.guidance + '）' : ''));
    if (r.kind === 'specialist') {
      d.appendChild(el('div', 'note', '正式专项：交付必须满足其受邀正式范围；范围级通过不等于完整候选通过。'));
    }
    if (r.invite > 0) {
      kv(d, '评审单元', '邀请 #' + r.invite + '（同一邀请的回答构成一个评审单元，分歧须独立复审裁决）');
    }
    kv(d, '受邀正式范围', r.assigned);
    kv(d, '自述覆盖范围', r.scope);
    kv(d, '验收情况', r.acceptance);
    sub(d, '验证依据', r.evidence);
    sub(d, '架构判断', r.architecture);
    if (r.object) {
      kv(d, '审查对象（非代码差异成果）', r.object);
      if (r.object_digest) {
        var od = el('div', 'kv');
        od.textContent = '对象内容摘要：';
        od.appendChild(mono(r.object_digest));
        d.appendChild(od);
      }
      if (r.decision === 'approve') {
        d.appendChild(el('div', 'note', '对象级通过仅覆盖该对象，不是完整候选的交付批准。'));
      }
    }
    appendVersions(key, d, r);
    (r.findings || []).forEach(function (f) { d.appendChild(renderFinding(f)); });
    return d;
  }

  function renderInvite(key, r, d) {
    kv(d, '送审说明', r.message);
    if (r.head) {
      var ol = el('div', 'kv');
      ol.textContent = '所审快照（候选 head）：';
      ol.appendChild(mono(r.head));
      d.appendChild(ol);
    }
    (r.assignments || []).forEach(function (a) {
      var line = el('div', 'sub', '成员 ' + a.member + ' · 定义 ' + (a.reviewer || '未记录') +
        (a.guidance ? '（版本 ' + a.guidance + '）' : '') + ' · 类型 ' + (KIND_NAMES[a.kind || ''] || '交付审查'));
      if (a.kind === 'specialist' && a.scope) line.textContent += ' · 正式范围：' + a.scope;
      d.appendChild(line);
    });
    appendVersions(key, d, r);
    return d;
  }

  function renderResetRecord(key, r, d) {
    kv(d, '触发原因与进展', r.message);
    (r.findings || []).forEach(function (f) { d.appendChild(renderFinding(f)); });
    appendVersions(key, d, r);
    d.appendChild(el('div', 'note', '重置记录只陈述触发与进展，本身不解除重置。'));
    return d;
  }

  function appendVersions(key, d, r) {
    if (!r.head) return;
    var vd = makeDetails(key, 'versions-' + (r.round || 'x') + '-' + r.decision, '版本绑定（基线 / 需求版本）');
    kv(vd, '基线 base', r.base);
    kv(vd, '需求版本 digest', r.digest);
    d.appendChild(vd);
  }

  function renderFinding(f, stale) {
    var row = el('div', 'finding');
    var fh = el('div', 'f-head');
    if (f.id) fh.appendChild(mono(f.id));
    fh.appendChild(badge(SEV_NAMES[f.severity] || f.severity, 'sev-' + f.severity));
    var st = f.status || 'open';
    if (stale && st === 'resolved') {
      // 解除绑定的是更早候选：对当前候选失效，不再显示绿色「已解决」。
      fh.appendChild(badge(STALE_NAME, 'st-open'));
    } else {
      fh.appendChild(badge(ST_NAMES[st] || st,
        st === 'resolved' ? 'st-resolved' : st === 'overturned' ? 'st-overturned' : 'st-open'));
    }
    fh.appendChild(el('span', 'f-title', f.title));
    row.appendChild(fh);
    sub(row, '位置 / 触发 / 影响', f.detail);
    sub(row, '本轮判定依据', f.basis);
    return row;
  }

  function renderTracker(rv, staleIds, body) {
    body.appendChild(el('h3', '', '发现追踪（各发现的最新判定）'));
    var findings = rv.findings || [];
    if (!findings.length) {
      body.appendChild(el('div', 'note',
        '暂无进入门禁追踪的发现（咨询与邀请记录不计入；空历史为未知，不代表没有问题）。'));
      return;
    }
    findings.forEach(function (f) { body.appendChild(renderFinding(f, staleIds[f.id])); });
    body.appendChild(el('div', 'note',
      '未被后续轮次提及的发现保持打开；完整候选获批前须逐项处理打开的阻塞、缺口与设计重置。'));
  }

  function renderStaleResets(rv, body) {
    var stale = rv.stale_resets || [];
    if (!stale.length) return;
    body.appendChild(el('h3', '', '对当前候选失效的重置解除'));
    stale.forEach(function (f) { body.appendChild(renderFinding(f, true)); });
    body.appendChild(el('div', 'warnline',
      '这些解除绑定的是更早的候选与需求版本；须由下一轮正式审查复核后才能对当前候选生效，不视为自动批准。'));
  }

  /* ---- (c) 交付 ---- */

  function renderDelivery(rep, key, body) {
    body.appendChild(el('h3', '', '交付'));
    var d = rep.delivery;
    if (!d) {
      body.appendChild(el('div', 'note', '暂无交付记录。'));
      return;
    }
    kv(body, '暂停状态', HOLD_NAMES[d.hold] || d.hold || '无');
    if (d.partial) {
      body.appendChild(el('div', 'warnline', '部分交付：' + d.partial));
    }
    kv(body, '待执行步骤', PEND_NAMES[d.pending] || d.pending || '无');
    if (d.pr && d.pr.id) {
      kv(body, 'PR 分支', d.pr.branch);
      kv(body, 'PR head', d.pr.head);
      kv(body, 'PR 已合入', d.pr.merged ? '是' : '否');
      kv(body, 'PR 已关闭', d.pr.closed ? '是' : '否');
      if (d.pr.closed && !d.pr.merged) {
        body.appendChild(el('div', 'dangerline', 'PR 已关闭但未合入：关闭不等于合入。'));
      }
      if (d.pr.url) {
        var pu = el('div', 'kv');
        pu.textContent = 'PR 链接：';
        pu.appendChild(CV.safeLink(d.pr.url));
        body.appendChild(pu);
      }
    }
    if (d.review) {
      body.appendChild(el('div', 'note', '最终交付依据：交付时的审查记录（版本通过 ≠ 当前已发布）。'));
      body.appendChild(renderReviewRound(key, d.review));
    }
  }

  /* ---- 日志页跳转：为不在列表中的历史（含已关闭）工单提供入口 ---- */

  var logsBtn = CV.$('logs-collab');
  if (logsBtn) {
    logsBtn.addEventListener('click', function () {
      var project = CV.$('logs-project').value;
      var issue = CV.$('logs-issue').value.trim();
      if (!project || !issue) {
        CV.banner('logs-banner', 'error', '请先选择项目并准确填写工单号，再查看协作与审查');
        return;
      }
      CV.openDiscussion(project, issue);
    });
  }

  CV.collab = {
    mount: mount,
    makeDetails: makeDetails,
    /* console.js 在清空工单详情（项目切换、刷新、工单关闭）时同步调用。 */
    unmount: function () { if (current) current.dispose(); },
  };
})();
