'use strict';
/* 运行快照共享视图：status.teams[].snapshot 与 collaboration 顶层 snapshot
   是同一份冻结契约（protocol/snapshot.go TeamSnapshot / MemberSnapshot）的
   两个入口，校验与渲染在此只写一次，全局运行态与单工单协作复用。
   只有 running 成员才谈得上看门狗与本轮耗时：running 且 tool_active 表示
   工具确定在执行（看门狗豁免）；running 且未 tool_active 才能由空闲推得
   看门狗余量；其余状态只陈述最近活动，绝不给出虚假的剩余或耗时。活动摘
   要在 tool_active 之外一律标「最近活动」，不假装正在执行。快照全部是脱
   敏后的计数与短摘要（工具名或命令摘要，绝无参数、输出、模型正文、环境
   凭据或 Claim 密钥），本模块不产生任何写入，全部内容经 textContent 渲染。
   字段为可选：缺席即不渲染；未知角色/状态按原文显示，不读取对象原型；
   畸形即由调用方按整体响应失败处理（清空旧数据）。 */
(function () {
  var CV = window.CV;
  if (!CV || !CV.kvLine) return;

  var STATE_NAMES = { queued: '排队', running: '执行中', idle: '空闲', stopped: '已停止' };
  var ROLE_NAMES = { lead: 'Lead', worker: 'Worker', reviewer: 'Reviewer' };
  var STATE_CLASSES = { running: 'st-online', queued: 'st-overturned', idle: 'st-disabled', stopped: 'st-overturned' };

  function isCount(n) { return Number.isSafeInteger(n) && n >= 0; }
  /* 只在自有枚举命中时取值：未知键按原文显示，不读对象原型。 */
  function known(map, k) { return Object.hasOwn(map, k) ? map[k] : null; }

  /* 时长统一换算为人读单位：<60 秒按秒，不足 1 小时按分钟，
     1 小时以上按小时+分钟组合，绝不展示大段纯秒数。 */
  function dur(n) {
    if (n < 60) return n + ' 秒';
    var h = Math.floor(n / 3600);
    var m = Math.floor((n % 3600) / 60);
    if (h === 0) return m + ' 分钟';
    return m === 0 ? h + ' 小时' : h + ' 小时 ' + m + ' 分钟';
  }

  /* 响应形状校验：缺省、类型不符、负数、小数或未知结构都算畸形。角色与
     状态是开放字符串，未知值按原文显示，不判失败（契约新增枚举不炸视图）。 */
  function valid(snap) {
    if (!snap || typeof snap !== 'object' || Array.isArray(snap)) return false;
    if (!isCount(snap.used_seconds) || !isCount(snap.limit_seconds) ||
        !isCount(snap.watchdog_seconds) || !isCount(snap.rotate_bytes)) return false;
    if (typeof snap.paused !== 'boolean' || !Array.isArray(snap.members)) return false;
    for (var i = 0; i < snap.members.length; i++) {
      var m = snap.members[i];
      if (!m || typeof m !== 'object' || Array.isArray(m)) return false;
      if (typeof m.id !== 'string' || !m.id ||
          typeof m.role !== 'string' || typeof m.state !== 'string') return false;
      if (m.activity !== undefined && typeof m.activity !== 'string') return false;
      if (!isCount(m.elapsed_seconds) || !isCount(m.idle_seconds) ||
          !isCount(m.context_bytes) || !isCount(m.rotations) ||
          typeof m.tool_active !== 'boolean') return false;
    }
    return true;
  }

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined && text !== null && text !== '') e.textContent = text;
    return e;
  }
  function badge(text, cls) { return el('span', 'badge ' + (cls || ''), text); }
  function kv(parent, label, value) { CV.kvLine(parent, label, value); }

  /* 看门狗与耗时只对 running 成员有意义：tool_active 时工具确定在执行、
     看门狗豁免；running 且未 tool_active 才由空闲推余量；其余状态只陈述
     最近活动，绝不给出虚假的剩余或本轮耗时。 */
  function memberCard(snap, m) {
    var card = el('div', 'member');
    var head = el('div', 'm-head');
    head.appendChild(el('span', 'm-name', m.id));
    var roleName = known(ROLE_NAMES, m.role);
    head.appendChild(badge(roleName === null ? m.role : roleName,
      roleName === null ? 'role-unknown' : 'role-' + m.role));
    var stateName = known(STATE_NAMES, m.state);
    head.appendChild(badge(stateName === null ? m.state : stateName,
      known(STATE_CLASSES, m.state) || 'st-overturned'));
    card.appendChild(head);
    var running = m.state === 'running';
    if (running) kv(card, '本轮耗时', dur(m.elapsed_seconds));
    kv(card, running && m.tool_active ? '当前活动（脱敏摘要）' : '最近活动（脱敏摘要）', m.activity || '无');
    if (running && m.tool_active) {
      kv(card, '无进展超时', '工具执行中（不计无进展超时）· 已空闲 ' + dur(m.idle_seconds));
    } else if (running) {
      kv(card, '无进展超时', '已无进展 ' + dur(m.idle_seconds) + ' · 剩余 ' +
        dur(Math.max(0, snap.watchdog_seconds - m.idle_seconds)));
    }
    if (snap.rotate_bytes > 0) {
      kv(card, '上下文进度', m.context_bytes + ' / ' + snap.rotate_bytes + ' 字节（' +
        Math.floor(m.context_bytes * 100 / snap.rotate_bytes) + '%）· 已轮换 ' + m.rotations + ' 次');
    } else {
      kv(card, '上下文', m.context_bytes + ' 字节 · 已轮换 ' + m.rotations + ' 次（未设轮换阈值）');
    }
    return card;
  }

  /* 渲染到 parent 末尾：已运行/时长上限与暂停态、无进展超时上限、逐成员状态。 */
  function render(parent, snap) {
    var box = el('div', 'snapshot');
    var head = el('div', 'snap-head');
    head.appendChild(el('span', 'snap-title', '运行状态'));
    if (snap.paused) head.appendChild(badge('时长已暂停', 'st-open'));
    box.appendChild(head);
    /* limit_seconds == 0 表示不设总时长上限：已用时间照常统计并展示，
       上限一侧显示「无上限」，绝不把 0 误渲染成「0 秒上限」。 */
    kv(box, '已运行 / 时长上限', dur(snap.used_seconds) + ' / ' +
      (snap.limit_seconds > 0 ? dur(snap.limit_seconds) : '无上限'));
    kv(box, '无进展自动中止上限', dur(snap.watchdog_seconds));
    if (snap.members.length) {
      var grid = el('div', 'grid');
      snap.members.forEach(function (m) { grid.appendChild(memberCard(snap, m)); });
      box.appendChild(grid);
    } else {
      box.appendChild(el('div', 'note', '运行状态中没有成员记录。'));
    }
    parent.appendChild(box);
  }

  CV.snapshot = { valid: valid, render: render };
})();
