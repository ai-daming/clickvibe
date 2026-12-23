'use strict';
/* 控制台核心逻辑：工单、需求会话、留言板与日志。
   供协作视图（collaboration.js）复用的帮助函数统一挂在 window.CV 上。 */
var $ = function(id){ return document.getElementById(id); };
var CV = window.CV = {};
var state = { conv: null, items: [], projects: [], modelEnabled: true };

function banner(id, kind, text) {
  var el = $(id);
  el.className = 'banner ' + kind;
  el.textContent = text || '';
}
function clearBanner(id){ banner(id, 'empty', ''); }
function busy(btn, on, label) {
  if (on) {
    if (!btn.disabled) btn.dataset.label = btn.textContent;
    btn.disabled = true;
    btn.textContent = label || '处理中…';
  } else { btn.disabled = false; btn.textContent = btn.dataset.label || btn.textContent; }
}
function statusText(s) {
  var m = {available:'待领取',starting:'启动中',running:'进行中',blocked:'受阻',needs_input:'等待输入',approval:'待批准',closed:'已关闭',paused:'已暂停',cancelled:'已取消',queue:'合并队列'};
  return m[s] || s;
}
/* 列表卡停滞原因摘要：只取 Server 权威 detail（服务端已脱敏并限长），
   客户端仅做一次保守截断；detail 为空时按状态给固定占位（覆盖未派生
   摘要的旧服务端响应），绝不用非法字段或本地猜测拼原因。 */
var STALLED_STATUS = { blocked: 1, paused: 1, approval: 1, needs_input: 1, waiting: 1 };
/* 旧服务端响应可能不带派生摘要：detail 为空时按状态给固定占位，不猜原因。 */
var STALL_PLACEHOLDER = {
  blocked: '等待依赖或项目条件满足，暂不领取',
  paused: '已暂停，等待人工恢复',
  approval: '等待批准合并 PR',
  needs_input: '等待你答复，请点开工单处理',
  waiting: 'Lead 正在等待你的答复，请点开工单处理',
};
function stallLine(it) {
  var s = it.question_id ? 'waiting' : it.status;
  if (!STALLED_STATUS[s]) return '';
  /* Server 的 waitLine 已不再内嵌时钟时间，detail 原样透出；结构化的
     wait_next 在此显式追加，使列表卡片与依赖图（共用本函数）和详情页
     一样能看到下次重试/查询时刻（浏览器本地时区）。 */
  var d = String((it && it.detail) || '').replace(/\s+/g, ' ').trim();
  var t = waitNextText(it);
  if (t) {
    /* 先算出重试/查询时间后缀，再为它在 160 字符的既有展示上限内预留
       整段空间：超长诊断截短 detail 换取完整后缀，使列表卡片与依赖图
       与详情页一样始终能看到下次重试/查询时刻（浏览器本地时区）。 */
    var suffix = (d ? '；' : '') + waitNextLabel(it) + '：' + t;
    if (d.length + suffix.length > 160) d = d.slice(0, 160 - suffix.length - 1) + '…';
    return d + suffix;
  }
  if (d) return d.length > 160 ? d.slice(0, 160) + '…' : d;
  return STALL_PLACEHOLDER[s] || '';
}
CV.stallLine = stallLine;
/* 自动退避等待（Status=blocked 且带 wait_kind）与真正受阻（无 wait_kind）
   的区分口径与 Server 一致：自动等待无需人工介入，徽标不渲染为"受阻"。
   wait_next 是协议新增的可选 RFC3339 时间戳；旧服务端响应缺失时全部
   回退到 detail 原文，绝不报错，也绝不本地猜测时间。 */
function autoWait(it) {
  return !!it && it.status === 'blocked' && typeof it.wait_kind === 'string' && it.wait_kind !== '';
}
CV.autoWait = autoWait;
/* 下次重试/查询时间按浏览器本地时区渲染；无法解析时返回空串（调用方
   回退到 Server 权威 detail，不显示错的时间）。 */
function waitNextText(it) {
  if (!autoWait(it) || typeof it.wait_next !== 'string' || it.wait_next === '') return '';
  var t = new Date(it.wait_next);
  if (isNaN(t.getTime())) return '';
  return t.toLocaleString('zh-CN', { hour12: false });
}
CV.waitNextText = waitNextText;
/* checks 等待是正常的 CI 查询，其余自动退避是故障重试；与 Server
   waitLine 的查询/重试措辞保持一致。 */
function waitNextLabel(it) {
  return it && it.wait_kind === 'checks' ? '下次查询' : '下次重试';
}
CV.waitNextLabel = waitNextLabel;
function statusBadge(it) {
  var b = document.createElement('span');
  if (autoWait(it)) {
    b.className = 'badge autowait';
    b.textContent = '自动重试中';
    return b;
  }
  b.className = 'badge ' + (it.question_id ? 'waiting' : it.status);
  b.textContent = it.question_id ? '等待你答复' : statusText(it.status);
  return b;
}
function safeLink(url, text) {
  var span = document.createElement('span');
  if (/^https?:\/\//i.test(url || '')) {
    var a = document.createElement('a');
    a.href = url; a.target = '_blank'; a.rel = 'noopener noreferrer';
    a.textContent = text || url;
    span.appendChild(a);
  } else { span.textContent = text || url || ''; }
  return span;
}
function candidatePRLink(pr, label) {
  if (!pr || typeof pr.url !== 'string' || !/^https?:\/\//i.test(pr.url)) return null;
  try {
    var url = new URL(pr.url);
    if (url.username || url.password) return null;
    return safeLink(url.href, label);
  } catch (_) {
    return null;
  }
}
function api(path, opts) {
  opts = opts || {};
  var init = { method: opts.method || 'GET', headers: {}, credentials: 'same-origin' };
  if (opts.signal) init.signal = opts.signal;
  if (opts.body !== undefined) {
    init.method = 'POST';
    if (opts.body instanceof FormData) {
      init.body = opts.body;
    } else {
      init.headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(opts.body);
    }
  }
  return fetch(path, init).then(function(res) {
    return res.json().catch(function(){ return {}; }).then(function(data) {
      if (!res.ok) {
        var err = new Error(data.error || ('请求失败（' + res.status + '）'));
        err.status = res.status;
        throw err;
      }
      return data;
    });
  });
}

/* 成果归档状态的共享解释：日志页与协作视图（collaboration.js）共用同一
   份语义。状态缺省的旧数据仍视为在线、可下载；已过期、归档损坏、文件
   缺失或缺 digest 时一律不给下载链接，也不提供标记动作。 */
var ARTIFACT_STATUS_TEXT = {
  online: '在线', archived: '已归档', expired: '已过期',
  corrupt: '归档损坏', missing: '文件缺失',
};
function artifactState(a) {
  var s = (a && a.artifact_status) || 'online';
  return {
    status: s,
    text: Object.hasOwn(ARTIFACT_STATUS_TEXT, s) ? ARTIFACT_STATUS_TEXT[s] : '状态未知',
    downloadable: !!a && !!a.digest && (s === 'online' || s === 'archived'),
    pinned: !!a && a.artifact_pinned === true,
  };
}
/* 协作视图在本脚本之后立即加载，共享解释必须此刻就可用。 */
CV.artifactState = artifactState;
var ARCHIVE_PHASE_TEXT = { online: '在线', compressed: '已归档', compacted: '已精简' };
function archivePhaseText(e) {
  var ph = e && e.archive_phase;
  return Object.hasOwn(ARCHIVE_PHASE_TEXT, ph) ? ARCHIVE_PHASE_TEXT[ph] : '在线';
}
/* 长期保留：仅日志页提供，同站 POST JSON；200 且 {ok:true} 才算成功并
   防重复点击；失败恢复可操作性，展示按状态区分的安全固定诊断，不展示
   响应原文或凭据，不自动重试。 */
var logsGen = 0; // 每次新日志查询递增：晚到的旧 pin 回调据此自我作废
function pinDiagnosis(err) {
  if (err && err.status === 410) return '该成果已过期，无法标记长期保留';
  if (err && err.status === 500) return '长期保留失败，归档可能损坏或暂时无法写入';
  if (err && (err.status === 401 || err.status === 403)) return '无访问权限，无法标记长期保留';
  return '标记长期保留失败，请稍后手动重试';
}
function pinArtifactButton(e) {
  var params = new URLSearchParams({ project: e.project, issue: e.issue, digest: e.to });
  var gen = logsGen;
  var btn = actionButton('长期保留', '', function() {
    if (btn.disabled) return;
    btn.disabled = true;
    api('/api/logs/artifact/pin?' + params, { body: {} }).then(function(d) {
      if (gen !== logsGen) return; // 晚到成功：不覆盖下一次查询的横幅
      if (d && d.ok === true) {
        btn.textContent = '已长期保留'; // 保持 disabled：防重复点击
        banner('logs-banner', 'ok', '已标记长期保留');
      } else {
        btn.disabled = false;
        banner('logs-banner', 'error', pinDiagnosis(null));
      }
    }).catch(function(err) {
      if (gen !== logsGen) return; // 晚到失败：不覆盖下一次查询的横幅
      btn.disabled = false;
      banner('logs-banner', 'error', pinDiagnosis(err));
    });
  });
  return btn;
}

/* ---- tabs ---- */
var tabs = ['items','talk','board','logs','status','storage'];
var currentTab = 'items';
tabs.forEach(function(t) {
  $('tab-' + t).addEventListener('click', function() {
    currentTab = t;
    saveView();
    tabs.forEach(function(u) {
      $('tab-' + u).classList.toggle('active', u === t);
      $('sec-' + u).classList.toggle('active', u === t);
    });
    if (t === 'items') loadItems();
    if (t === 'talk') loadConvs();
    if (t === 'board') { $('board-search').click(); }
    if (t === 'logs') $('logs-search').click();
    if (CV.setStatusActive) CV.setStatusActive(t === 'status');
    if (CV.setStorageActive) CV.setStorageActive(t === 'storage');
    if (CV.setCollabActive) CV.setCollabActive(t === 'items');
  });
});

/* ---- projects ---- */
function fillProjects(sel, withAll) {
  sel.textContent = '';
  if (withAll) {
    var o = document.createElement('option'); o.value = ''; o.textContent = '全部项目'; sel.appendChild(o);
  }
  state.projects.forEach(function(p) {
    var o = document.createElement('option'); o.value = p; o.textContent = p; sel.appendChild(o);
  });
}
function loadProjects() {
  return api('/api/projects').then(function(d) {
    state.projects = d.projects || [];
    state.modelEnabled = !!d.model_enabled;
    fillProjects($('items-project'), true);
    fillProjects($('talk-project'), false);
    fillProjects($('logs-project'), true);
    var hint = $('talk-model-hint');
    if (!state.modelEnabled) {
      hint.textContent = '模型未启用，暂时无法讨论需求。';
      hint.style.display = 'block';
      $('talk-submit').disabled = true;
    }
  }).catch(function(e){ banner('items-banner','error', e.message); });
}

/* ---- items ---- */
var itemTicket = 0;
var selectedItem;
var itemsViewMode = 'tree';
function syncViewToggle(hasEdges) {
  var wrap = $('items-view-toggle');
  if (!wrap) return;
  wrap.style.display = hasEdges ? '' : 'none';
  var treeBtn = $('items-view-tree');
  var flatBtn = $('items-view-flat');
  if (treeBtn && flatBtn) {
    var isTree = itemsViewMode !== 'flat';
    treeBtn.classList.toggle('active', isTree);
    treeBtn.setAttribute('aria-pressed', isTree ? 'true' : 'false');
    flatBtn.classList.toggle('active', !isTree);
    flatBtn.setAttribute('aria-pressed', !isTree ? 'true' : 'false');
  }
}
function renderItemsList() {
  var list = $('items-list');
  if (CV.depgraph && CV.depgraph.render) {
    var res = CV.depgraph.render(list, state.items, {
      mode: itemsViewMode,
      statusBadge: statusBadge,
      stallLine: stallLine,
      isSelected: isSelected,
      onSelect: function(it, card) {
        var prev = list.querySelector && list.querySelector('.item.is-selected');
        if (prev && prev !== card) prev.classList.remove('is-selected');
        if (card) card.classList.add('is-selected');
        showItem(it);
      }
    });
    syncViewToggle(!!(res && res.hasEdges));
    return;
  }
  list.textContent = '';
  list.className = 'grid';
  state.items.forEach(function(it) {
    var card = document.createElement('div'); card.className = 'item';
    var head = document.createElement('div'); head.className = 'row';
    it.badge = statusBadge(it);
    head.appendChild(it.badge);
    var prj = document.createElement('span'); prj.className = 'm';
    prj.textContent = it.project; head.appendChild(prj);
    var title = document.createElement('div'); title.className = 't'; title.textContent = it.issue.title;
    var meta = document.createElement('div'); meta.className = 'm';
    meta.textContent = '#' + it.issue.id + (it.pr && it.pr.branch ? ' · ' + it.pr.branch : '');
    card.appendChild(head); card.appendChild(title); card.appendChild(meta);
    var reason = stallLine(it);
    if (reason) {
      var r = document.createElement('div'); r.className = 'm reason';
      r.textContent = reason;
      card.appendChild(r);
    }
    card.addEventListener('click', function(){ showItem(it); });
    list.appendChild(card);
  });
}
function openDiscussion(project, issue) {
  $('items-project').value = project;
  selectedItem = {project: project, id: issue};
  $('tab-items').click();
}
var listTimer;
function loadItems(background) {
  clearTimeout(listTimer);
  var ticket = ++itemTicket;
  if (!background) {
    banner('items-banner', 'info', '正在加载工单…');
    // 清空详情前同步卸载协作卡：项目切换、刷新与工单操作后的重渲染都经
    // 这里，旧卡的连接、定时器与在途请求立即让位，绝不留给已卸载的 DOM。
    if (CV.collab && CV.collab.unmount) CV.collab.unmount();
    $('items-list').textContent = '';
    $('item-detail').textContent = '';
    $('item-detail').style.display = 'none';
  }
  return api('/api/items?project=' + encodeURIComponent($('items-project').value)).then(function(d) {
    if (ticket !== itemTicket) return;
    // The open discussion refreshes itself. Keep its form, attachments and draft.
    var active = background && state.items.find(isSelected);
    state.items = (d.items || []).map(it => active && isSelected(it) ? active : it);
    $('items-list').textContent = '';
    clearBanner('items-banner');
    if (!state.items.length) banner('items-banner','empty','暂无开放工单');
    renderItemsList();
    if (background) return;
    var current = state.items.find(isSelected);
    if (current) showItem(current);
    else if (selectedItem && (!$('items-project').value || selectedItem.project === $('items-project').value)) {
      var selected = selectedItem;
      return api('/api/issues/discussion?project=' + encodeURIComponent(selected.project) + '&issue=' + encodeURIComponent(selected.id)).then(function(c) {
        if (ticket === itemTicket && selected === selectedItem && c.item) showItem(c.item);
      });
    }
  }).catch(function(e){ if (ticket === itemTicket) banner('items-banner','error', e.message); })
    .finally(function(){ if (ticket === itemTicket) listTimer = setTimeout(refreshList, 30000); });
}
function isSelected(it) {
  return selectedItem && it.project === selectedItem.project && it.issue.id === selectedItem.id;
}
function refreshList() {
  if (document.hidden || !$('sec-items').classList.contains('active')) {
    listTimer = setTimeout(refreshList, 30000);
    return;
  }
  loadItems(true);
}
function kvLine(parent, label, value) {
  var el = document.createElement('div'); el.className = 'kv';
  el.textContent = label + '：' + (value === undefined || value === null || value === '' ? '—' : value);
  parent.appendChild(el);
}
function renderApproval(panel, it) {
  panel.textContent = '';
  panel.hidden = it.status !== 'approval';
  if (panel.hidden) return;

  var approval = it.approval || {};
  panel.appendChild(document.createElement('h3')).textContent = '审批依据';
  kvLine(panel, '审批原因', approval.reason || '审批依据暂不可用');
  kvLine(panel, '候选来源', approval.source || '暂不可用');
  if (approval.reapproval_reason) kvLine(panel, '再次审批原因', approval.reapproval_reason);
  var paths = approval.protected_paths;
  if (Array.isArray(paths) && paths.length) {
    var label = '受保护路径（' + paths.length + ' 个）';
    panel.appendChild(document.createElement('h4')).textContent = label;
    var list = panel.appendChild(document.createElement('ul'));
    list.tabIndex = 0;
    list.setAttribute('aria-label', label);
    paths.forEach(function(path) {
      list.appendChild(document.createElement('li')).textContent = path;
    });
  }
  var stats = approval.stats;
  var hasStats = stats && [stats.files, stats.additions, stats.deletions].every(function(n) {
    return Number.isSafeInteger(n) && n >= 0;
  });
  kvLine(panel, '改动统计', hasStats ? stats.files + ' 个文件，+' + stats.additions + ' / −' + stats.deletions : '暂不可用');
  kvLine(panel, '交付摘要', approval.delivery_summary || '暂不可用');
  kvLine(panel, 'Reviewer 审查结论', approval.review_summary || '暂不可用');
  kvLine(panel, '托管 CI', approval.ci_status === 'passed' ? '通过' : (approval.ci_status || '暂不可用'));
  var link = candidatePRLink(it.pr, '查看候选 PR');
  if (link) panel.appendChild(link);
  else kvLine(panel, 'PR 链接', '暂不可用');
}
function actionButton(label, cls, onClick) {
  var b = document.createElement('button');
  b.type = 'button'; b.className = 'btn ' + (cls || ''); b.textContent = label;
  b.addEventListener('click', onClick);
  return b;
}
function doAction(req, btn) {
  busy(btn, true);
  if (!req.request_id) req = Object.assign({request_id: newClientRef()}, req);
  api('/api/actions', {body: req}).then(function() {
    busy(btn, false);
    loadItems();
  }).catch(function(e){ busy(btn, false); banner('items-banner','error', e.message); });
}
function sendTalk(payload, uploads) {
  var body = payload;
  if (uploads.length) {
    body = new FormData();
    body.append('payload', JSON.stringify(payload));
    uploads.forEach(function (f) { body.append('files', f); });
  }
  return api('/api/conversations/talk', {body: body});
}
function mountDiscussion(box, it, changed) {
  box.appendChild($('discussion-template').content.cloneNode(true));
  var messages = $('discussion-messages'), form = $('discussion-form');
  var input = $('discussion-text'), files = $('discussion-files'), btn = $('discussion-send');
  var lastPayload = null, refreshErrored = false;
  function draw(c) {
    var atBottom = messages.scrollTop + messages.clientHeight >= messages.scrollHeight - 4;
    var top = messages.scrollTop;
    messages.textContent = '';
    (c.messages || []).forEach(function(m) { appendMessage(messages, m, c.id, false); });
    messages.scrollTop = atBottom ? messages.scrollHeight : top;
  }
  var timer, revision = 0;
  async function refresh() {
    var current = ++revision;
    clearTimeout(timer);
    try {
      if (!form.isConnected || form.inert || document.hidden || !$('sec-items').classList.contains('active')) return;
      const c = await api('/api/issues/discussion?project=' + encodeURIComponent(it.project) +
          '&issue=' + encodeURIComponent(it.issue.id));
      if (!form.isConnected || form.inert || current !== revision) return;
      if (!c.item || c.item.project !== it.project || !c.item.issue || c.item.issue.id !== it.issue.id) {
        throw new Error('工单数据不完整或与当前工单不符');
      }
      it.progress = c.item.progress;
      it.approval = c.item.approval;
      if (c.item.status !== it.status || c.item.question_id !== it.question_id ||
          (c.item.proposal || {}).id !== (it.proposal || {}).id ||
          c.item.detail !== it.detail || c.item.pr.head !== it.pr.head || c.item.pr.url !== it.pr.url) {
        Object.assign(it, c.item, {detail:c.item.detail, question_id:c.item.question_id, proposal:c.item.proposal});
        if (it.badge) {
          var next = statusBadge(it);
          it.badge.replaceWith(next);
          it.badge = next;
        }
        changed(true);
      } else { changed(false); }
      var payload = JSON.stringify(c.messages || []);
      if (payload !== lastPayload) draw(c);
      lastPayload = payload;
      if (refreshErrored) { clearBanner('discussion-error'); refreshErrored = false; }
      btn.disabled = false;
    } catch (e) {
      if (!form.isConnected || form.inert || current !== revision) return;
      it.progress = null; changed(false);
      refreshErrored = true;
      banner('discussion-error', 'error', '刷新开发对话失败，' + e.message);
    } finally {
      if (current === revision && form.isConnected) timer = setTimeout(refresh, 10000);
    }
  }
  refresh();
  form.addEventListener('submit', function(ev) {
    ev.preventDefault();
    if (btn.disabled || !form.isConnected) return;
    var text = input.value.trim(), uploads = Array.from(files.files);
    if (!text && !uploads.length) { banner('discussion-error','error','请输入消息或添加附件'); return; }
    if (uploads.length > MATERIAL_LIMIT_COUNT || uploads.reduce(function(n,f){ return n + f.size; }, 0) > MATERIAL_LIMIT_BYTES) {
      banner('discussion-error','error','最多添加 10 个文件，总大小不能超过 50 MiB'); return;
    }
    clearBanner('discussion-error');
    refreshErrored = false;
    form.inert = true;
    busy(btn, true, '发送中…');
    sendTalk({project: it.project, issue: it.issue.id, text: text}, uploads).then(function() {
      if (!form.isConnected) return;
      form.reset();
      form.inert = false;
      busy(btn, false);
      refresh();
    }).catch(function(e) {
      if (!form.isConnected) return;
      form.inert = false;
      busy(btn, false);
      banner('discussion-error','error',e.message);
    });
  });
}
function showItem(it) {
  selectedItem = {project: it.project, id: it.issue.id};
  var box = $('item-detail');
  box.textContent = ''; box.style.display = 'block';
  var summary = box.appendChild(document.createElement('div'));
  var header = box.appendChild(document.createElement('div'));
  var approvalPanel = box.appendChild(document.createElement('div'));
  approvalPanel.className = 'approval-evidence';
  var approvalSnapshot;
  function drawApproval() {
    var next = it.status === 'approval' ? JSON.stringify([it.approval, it.pr.url]) : '';
    if (next === approvalSnapshot) return;
    approvalSnapshot = next;
    renderApproval(approvalPanel, it);
  }
  // 首次读取用列表快照，失败时清空，租约消失后不能回退到旧的在途脉搏。
  var report;
  function drawProgress() {
    var p = it.progress;
    if (report === null) p = null;
    else if (report && report.active_session) p = report.progress;
    else if (report && (it.status === 'running' || it.status === 'starting')) p = null;
    summary.className = 'progress-summary';
    summary.textContent = '';
    if (!p || typeof p.stage !== 'string' || !p.stage.trim() ||
        typeof p.pulse !== 'string' || !p.pulse.trim() || typeof p.needs_action !== 'boolean') {
      summary.textContent = '进展暂不可用';
      return;
    }
    summary.appendChild(document.createElement('strong')).textContent = p.stage;
    var tag = summary.appendChild(document.createElement('span'));
    tag.className = 'badge ' + (p.needs_action ? 'waiting' : 'running');
    tag.textContent = p.needs_action ? '需要你拍板' : '当前无需你操作';
    summary.appendChild(document.createElement('div')).textContent = p.pulse;
    // 活跃时间是服务端渲染好的 compact 展示字段，前端不解析、不拼句。
    var activeAt = typeof p.active_at === 'string' && p.active_at.trim()
      ? '最近活跃于 ' + p.active_at : '最近进展时间未知';
    summary.appendChild(document.createElement('div')).textContent = activeAt;
  }
  mountDiscussion(box, it, function (changed) {
    if (changed) {
      if (report && report.active_session && it.status !== 'running' && it.status !== 'starting') report = undefined;
      updateDetails(box, it, header, technical);
    }
    drawProgress();
    drawApproval();
  });
  var engineering = CV.collab ? CV.collab.makeDetails(it.project + '#' + it.issue.id, 'engineering', '展开工程细节') : document.createElement('details');
  if (!CV.collab) engineering.appendChild(document.createElement('summary')).textContent = '展开工程细节';
  engineering.className = 'engineering';
  box.appendChild(engineering);
  var technical = engineering.appendChild(document.createElement('div'));
  var collab = engineering.appendChild(document.createElement('div'));
  collab.className = 'card collab';
  collab.textContent = '协作与审查组件加载中…';
  if (CV.collab) CV.collab.mount(collab, it, function (rep) {
    report = rep;
    drawProgress();
  });
  box.appendChild(document.createElement('div'));
  updateDetails(box, it, header, technical);
  drawProgress();
  drawApproval();
  if ($('sec-items').classList.contains('active')) box.scrollIntoView({block:'start'});
}
function updateDetails(container, it, header, technical) {
  var box = header;
  technical.textContent = '';
  box.textContent = '';
  var h = document.createElement('h2');
  h.appendChild(statusBadge(it));
  var sp = document.createElement('span'); sp.textContent = '　' + it.issue.title; h.appendChild(sp);
  box.appendChild(h);
  kvLine(box, '项目', it.project);
  kvLine(box, 'Issue', it.issue.id);
  if (!it.question_id) kvLine(technical, '状态说明', String((it && it.detail) || ''));
  if (autoWait(it)) {
    var t = waitNextText(it);
    if (t) kvLine(technical, waitNextLabel(it), t);
  }
  if (it.issue.url) {
    var u = document.createElement('div'); u.className = 'kv'; u.textContent = '链接：';
    u.appendChild(safeLink(it.issue.url)); box.appendChild(u);
  }
  var input = $('discussion-text');
  $('discussion-form').parentElement.classList.toggle('waiting', !!it.question_id);
  $('discussion-send').textContent = it.question_id ? '回复 Lead' : '发送';
  input.placeholder = it.question_id ? '在这里答复 Lead，原 Team 会继续工作' : $('discussion-template').content.querySelector('textarea').placeholder;
  if (it.question_id) {
    var q = document.createElement('div');
    q.className = 'question';
    q.setAttribute('role', 'status');
    q.textContent = it.detail || 'Lead 正在等待你的答复，请查看开发对话。';
    box.appendChild(q);
  }
  box = container.lastElementChild;
  box.textContent = '';
  var body = document.createElement('h3'); body.textContent = 'Issue 正文'; box.appendChild(body);
  var pre = document.createElement('pre'); pre.textContent = it.issue.body || '（空）'; box.appendChild(pre);
  if (it.pr && it.pr.id) {
    var pr = document.createElement('h3'); pr.textContent = '候选 PR'; technical.appendChild(pr);
    kvLine(technical, '分支', it.pr.branch);
    kvLine(technical, 'head', it.pr.head);
    kvLine(technical, 'base', it.pr.base);
    kvLine(technical, '已合入', it.pr.merged ? '是' : '否');
    kvLine(technical, '已关闭', it.pr.closed ? '是' : '否');
    var prLink = candidatePRLink(it.pr);
    if (prLink) {
      var pu = document.createElement('div'); pu.className = 'kv'; pu.textContent = 'PR 链接：';
      pu.appendChild(prLink); technical.appendChild(pu);
    }
  }
  var act = document.createElement('h3'); act.textContent = '操作'; box.appendChild(act);
  var row = document.createElement('div'); row.className = 'row'; box.appendChild(row);
  var baseReq = {project: it.project, issue: it.issue.id, expected_status:it.status, head:it.pr.head};
  if (it.proposal && it.proposal.id) {
    // 正文修改提案：只有原提出人的明确确认会改变正文，普通答复不会。
    // 修改前后与理由必须完整可见，不能只显示指针或截断的提案。
    var prop = it.proposal;
    if (prop.reason) kvLine(box, '提案原因', prop.reason);
    kvLine(box, '修改前标题', it.issue.title);
    var bbody = document.createElement('div'); bbody.className = 'kv'; bbody.textContent = '修改前正文：';
    var bpre = document.createElement('pre'); bpre.style.whiteSpace = 'pre-wrap'; bpre.textContent = it.issue.body || '（空）';
    bbody.appendChild(bpre); box.appendChild(bbody);
    kvLine(box, '修改后标题', prop.title);
    var pbody = document.createElement('div'); pbody.className = 'kv'; pbody.textContent = '修改后正文：';
    var ppre = document.createElement('pre'); ppre.style.whiteSpace = 'pre-wrap'; ppre.textContent = prop.body || '';
    pbody.appendChild(ppre); box.appendChild(pbody);
    var prow = document.createElement('div'); prow.className = 'row'; box.appendChild(prow);
    var decide = function(accept, label, cls) {
      var b = actionButton(label, cls, function() {
        busy(b, true);
        api('/api/issues/body', {body: {project: it.project, issue: it.issue.id, accept: accept, digest: prop.id, request_id: newClientRef()}}).then(function() {
          busy(b, false);
          loadItems();
        }).catch(function(e){ busy(b, false); banner('items-banner','error', e.message); });
      });
      prow.appendChild(b);
    };
    decide(true, '采纳修改', 'primary');
    decide(false, '拒绝修改', '');
  }
  if (it.status === 'approval' && it.pr && it.pr.head) {
    var seenHead = it.pr.head;
    var appr = actionButton('批准候选 ' + seenHead.slice(0,10), 'primary', function() {
      doAction(Object.assign({}, baseReq, {action:'approve', head: seenHead}), appr);
    });
    row.appendChild(appr);
  }
  if (['available','starting','running','blocked','approval'].includes(it.status)) {
    var pause = actionButton('暂停', '', function() {
      doAction(Object.assign({}, baseReq, {action:'pause'}), pause);
    });
    row.appendChild(pause);
  }
  if (['paused','needs_input'].includes(it.status)) {
    var resume = actionButton('恢复', '', function() {
      doAction(Object.assign({}, baseReq, {action:'resume'}), resume);
    });
    row.appendChild(resume);
  }
  if (['needs_input','paused','approval'].includes(it.status)) {
    // 答复与部分交付各自跟随自己的按钮，互不混淆。
    var wrap1 = document.createElement('div'); wrap1.className = 'row';
    var ta = document.createElement('textarea');
    ta.placeholder = '直接将补充要求发送给开发团队';
    ta.style.flex = '1';
    var send = actionButton('发送答复', 'primary', function() {
      if (!ta.value.trim()) { banner('items-banner','error','答复内容不能为空'); return; }
      doAction(Object.assign({}, baseReq, {action:'reply', text: ta.value}), send);
    });
    wrap1.appendChild(ta); wrap1.appendChild(send);
    box.appendChild(wrap1);
  }
  if (['needs_input','paused','approval','running'].includes(it.status)) {
    var wrap2 = document.createElement('div'); wrap2.className = 'row';
    var part = document.createElement('textarea');
    part.placeholder = '部分交付：本轮剩余事项说明';
    part.style.flex = '1';
    var partBtn = actionButton('记录部分交付', '', function() {
      if (!part.value.trim()) { banner('items-banner','error','剩余事项说明不能为空'); return; }
      doAction(Object.assign({}, baseReq, {action:'partial', text: part.value}), partBtn);
    });
    wrap2.appendChild(part); wrap2.appendChild(partBtn);
    box.appendChild(wrap2);
  }
  if (it.status !== 'closed' && it.status !== 'cancelled') {
    var cancel = actionButton('取消工单', 'danger', function() {
      if (!window.confirm('确认取消该工单？')) return;
      doAction(Object.assign({}, baseReq, {action:'cancel'}), cancel);
    });
    row.appendChild(cancel);
  }
}
$('items-refresh').addEventListener('click', function(){ loadItems(); });
$('items-project').addEventListener('change', function(){ selectedItem = null; loadItems(); });
if ($('items-view-tree')) {
  $('items-view-tree').addEventListener('click', function(){
    if (itemsViewMode === 'tree') return;
    itemsViewMode = 'tree';
    renderItemsList();
  });
}
if ($('items-view-flat')) {
  $('items-view-flat').addEventListener('click', function(){
    if (itemsViewMode === 'flat') return;
    itemsViewMode = 'flat';
    renderItemsList();
  });
}

/* ---- conversations ---- */
function loadConvs() {
  return api('/api/conversations').then(function(d) {
    var list = $('conv-list'); list.textContent = '';
    var convs = d.conversations || [];
    if (!convs.length) { banner('convlist-banner','empty','暂无会话'); return; }
    clearBanner('convlist-banner');
    convs.forEach(function(c) {
      var el = document.createElement('div');
      el.className = 'conv' + (state.conv && state.conv.id === c.id ? ' active' : '');
      var t = document.createElement('div'); t.style.fontWeight = '600';
      t.textContent = (c.project || '未选项目') + ' · ' + new Date(c.updated_at).toLocaleString();
      var m = document.createElement('div'); m.className = 'kv';
      m.textContent = c.issue_id ? issueStatus(c) : (c.archived_at ? '已归档' : '讨论中');
      el.appendChild(t); el.appendChild(m);
      el.addEventListener('click', function(){ openConv(c.id); });
      list.appendChild(el);
    });
  }).catch(function(e){ banner('convlist-banner','error', e.message); });
}
var convTicket = 0;

function unlockTalk() {
  $('talk-form').inert = false;
  busy($('talk-submit'), false);
  $('talk-submit').disabled = !state.modelEnabled;
}

function openConv(id, afterSend) {
  stopRoundWatch(); // 切换/刷新会话时退出旧轮次轮询
  $('talk-form').inert = true;
  var t = ++convTicket;
  api('/api/conversations/' + encodeURIComponent(id)).then(function (c) {
    if (t !== convTicket) return; // 期间已切换/新建，丢弃旧响应
    unlockTalk();
    state.conv = c;
    saveView();
    fillProjects($('talk-project'), false);
    $('talk-project').value = c.project;
    $('talk-project').disabled = true;
    clearAttRows();
    $('talk-text').value = '';
    renderConv();
    loadConvs();
    if (afterSend && c.issue_id && $('sec-talk').classList.contains('active')) openDiscussion(c.project, c.issue_id);
  }).catch(function (e) {
    if (t !== convTicket) return;
    unlockTalk();
    banner('convlist-banner', 'error', e.message);
  });
}

function issueStatus(c) {
  return (c.reused ? '已沿用 #' : '已建单 #') + c.issue_id;
}
function appendMessage(msgs, m, convID, inDraft) {
  var el = document.createElement('div'); el.className = 'msg ' + m.role;
  var who = document.createElement('div'); who.className = 'who';
  who.textContent = msgs.id === 'discussion-messages'
    ? (m.role === 'server' ? 'Server' : m.role === 'lead' ? 'Lead' : m.role === 'assistant' ? '助手' : '用户')
    : (m.role === 'user' ? '我' : m.role === 'server' ? 'Server' : '助手');
  var body = document.createElement('div'); body.textContent = inDraft ? '' : m.text;
  el.appendChild(who); el.appendChild(body);
  (m.attachments || []).forEach(function(a) { renderMaterial(el, a, convID); });
  msgs.appendChild(el);
}
function renderConv() {
  var c = state.conv;
  $('conv-empty').style.display = c ? 'none' : '';
  if (!c) {
    $('conv-title').textContent = ''; $('conv-issue').textContent = '';
    $('conv-messages').textContent = ''; $('conv-draftbox').textContent = '';
    $('conv-round').textContent = '';
    return;
  }
  $('conv-title').textContent = '项目：' + c.project + (c.archived_at ? '（已归档）' : '');
  $('conv-issue').textContent = '';
  if (c.issue_id) {
    $('conv-issue').textContent = issueStatus(c) + '　';
    if (c.issue_url && /^https?:\/\//i.test(c.issue_url)) {
      $('conv-issue').appendChild(safeLink(c.issue_url, '打开'));
    }
  }
  $('talk-form').style.display = c.issue_id ? 'none' : '';
  if (c.issue_id) {
    var open = actionButton('进入开发对话', 'primary', function() { openDiscussion(c.project, c.issue_id); });
    open.id = 'discussion-open';
    $('conv-issue').appendChild(open);
    banner('talk-banner','empty','可在工单中继续讨论。其他需求请新建会话。');
  } else {
    clearBanner('talk-banner');
  }
  var msgs = $('conv-messages'); msgs.textContent = '';
  var list = c.messages || [];
  var last = list[list.length - 1];
  // 只将本轮未确认的预览移到操作区，历史消息保留原文。
  var preview;
  if (!c.issue_id && last && last.role === 'assistant' && last.draft_version) {
    var receipt = c.confirms && c.confirms[last.draft_version];
    if (!receipt || !receipt.issue_id) {
      preview = (c.drafts || []).find(function(d) { return d.version === last.draft_version; });
    }
  }
  list.forEach(function(m) {
    var inDraft = preview && m === last;
    if (inDraft && !(m.attachments || []).length) return;
    appendMessage(msgs, m, c.id, inDraft);
  });
  renderRoundStream(c.round);
  renderDraft(c, preview);
  renderStart(c);
}

/* ---- 本轮实时动作流 ----
   会话快照携带 round 对象（runtime 侧产生，事件摘要已脱敏）：
   {state: "running"|"done"|"failed", seq, ref, events: [{seq, phase, summary, at}], error}。
   进行中：一行显示最新动作，可展开查看逐步记录；每 2 秒轮询刷新。
   终态：折叠留存，不再被迟到的轮询覆盖；failed 附单行诊断并停止轮询。 */
function renderRoundStream(r) {
  var box = $('conv-round');
  box.textContent = '';
  if (!r) return;
  var events = Array.isArray(r.events) ? r.events : [];
  var running = r.state === 'running';
  var failed = r.state === 'failed';
  var last = events.length ? events[events.length - 1] : null;
  var panel = document.createElement('div');
  panel.className = 'round ' + (running ? 'round-running' : failed ? 'round-failed' : 'round-done');
  var head = document.createElement('div'); head.className = 'round-head';
  var tag = document.createElement('span');
  tag.className = 'badge ' + (running ? 'running' : failed ? 'failed' : 'done');
  tag.textContent = running ? '进行中' : failed ? '失败' : '已完成';
  head.appendChild(tag);
  var line = document.createElement('span'); line.className = 'round-current';
  line.textContent = running
    ? (last ? (last.summary || '正在执行…') : '正在整理本轮动作…')
    : (failed ? '本轮动作流已结束' : '本轮动作 ' + events.length + ' 步，已折叠留存');
  head.appendChild(line);
  panel.appendChild(head);
  if (events.length) {
    var det = document.createElement('details'); det.className = 'round-detail';
    var sum = document.createElement('summary'); sum.textContent = running ? '展开进行中的动作' : '展开本轮动作记录';
    det.appendChild(sum);
    var list = document.createElement('div'); list.className = 'round-events';
    events.forEach(function (e) {
      var row = document.createElement('div'); row.className = 'round-event';
      var t = document.createElement('span'); t.className = 'round-time';
      t.textContent = e.at ? new Date(e.at).toLocaleTimeString() : '';
      row.appendChild(t);
      row.appendChild(document.createTextNode(e.summary || e.phase || ''));
      list.appendChild(row);
    });
    det.appendChild(list);
    panel.appendChild(det);
  }
  if (failed && r.error) {
    var err = document.createElement('div'); err.className = 'round-error'; err.setAttribute('role', 'alert');
    err.textContent = r.error;
    panel.appendChild(err);
  }
  box.appendChild(panel);
}

/* 新会话首轮的精确关联标识：随机 client_ref 随 talk 提交，服务端回显在
   本轮 round.ref 上，前端据此在会话列表中精确认领自己的轮次，不按项目或
   时间猜测（同项目并发轮次存在时也不会取错）。 */
function newClientRef() {
  if (typeof crypto !== 'undefined' && crypto.randomUUID) return crypto.randomUUID();
  var s = '';
  for (var i = 0; i < 24; i++) s += '0123456789abcdef'[Math.floor(Math.random() * 16)];
  return 'cr-' + s;
}

/* 进行中轮次的轻量轮询：只更新 round 与动作流渲染，不动表单与草稿区。
   终态或连续多次读取失败即停止；POST 返回（成功或失败）是最终裁决。 */
var roundWatch = null;
function stopRoundWatch() {
  if (roundWatch) { clearTimeout(roundWatch.timer); roundWatch = null; }
}
function watchRound(convID, clientRef) {
  stopRoundWatch();
  var errors = 0;
  var w = { conv: convID, timer: null };
  roundWatch = w;
  var schedule = function (ms, poll) { w.timer = setTimeout(poll, ms); };
  var fail = function () {
    if (roundWatch !== w) return;
    errors++;
    if (errors >= 3) {
      banner('talk-banner', 'error', '进度暂不可用，正在等待本轮结果…');
      stopRoundWatch(); // 流中断：退出实时态，最终结果由本轮 POST 裁决
      return;
    }
    schedule(2000, w.conv ? poll : pollList);
  };
  /* 首条消息（会话尚无 id）：轮询会话列表，按提交时生成的 client_ref
     与 round.ref 精确认领本轮（同项目并发轮次不会取错）。允许匹配到
     已终结的本轮，避免首轮轮询错过短轮次——终态直接渲染并停止。
     旧服务端不回显 ref 时列表永不匹配，POST 返回是最终裁决。 */
  var pollList = function () {
    if (roundWatch !== w) return;
    api('/api/conversations').then(function (d) {
      if (roundWatch !== w) return;
      errors = 0;
      var hit = (d.conversations || []).find(function (c) {
        return c.round && c.round.ref === clientRef;
      });
      if (hit) {
        if (hit.round.state !== 'running') {
          renderRoundStream(hit.round); // 短轮次：终态直接留存，不再轮询
          stopRoundWatch();
          return;
        }
        watchRound(hit.id);
        return;
      }
      schedule(2000, pollList);
    }).catch(fail);
  };
  var poll = function () {
    if (roundWatch !== w) return;
    api('/api/conversations/' + encodeURIComponent(w.conv)).then(function (c) {
      if (roundWatch !== w) return;
      errors = 0;
      if (c.round) {
        if (state.conv && state.conv.id === w.conv) state.conv.round = c.round;
        renderRoundStream(c.round); // 新建会话首轮：未经 openConv 也能直接渲染动作流
      }
      if (c.round && c.round.state !== 'running') {
        stopRoundWatch(); // 终态后不再轮询，防止迟到中间事件覆盖终态
        return;
      }
      schedule(2000, poll);
    }).catch(fail);
  };
  if (w.conv) schedule(300, poll); else schedule(300, pollList);
}
/* 新会话首轮建会话前的进行中占位：一行状态，创建成功后由真实快照替换。 */
function renderRoundPending() {
  var box = $('conv-round');
  box.textContent = '';
  var panel = document.createElement('div'); panel.className = 'round round-running';
  var head = document.createElement('div'); head.className = 'round-head';
  var tag = document.createElement('span'); tag.className = 'badge running'; tag.textContent = '进行中';
  head.appendChild(tag);
  var line = document.createElement('span'); line.className = 'round-current';
  line.textContent = '正在整理本轮动作…';
  head.appendChild(line);
  panel.appendChild(head);
  box.appendChild(panel);
}
// 「开始开发」按钮只在当前轮次收敛标记仍有效时出现：会话未建单、
// 最新一条消息是本轮回复，且会话携带未过期的 dev_round 令牌。
function renderStart(c) {
  var list = c.messages || [];
  var last = list[list.length - 1];
  if (c.issue_id || !c.dev_round || !last || (last.role !== 'assistant' && last.role !== 'server')) return;
  var box = $('conv-draftbox');
  var tip = document.createElement('div'); tip.className = 'kv';
  tip.textContent = '需求看起来已经清楚了，点击「开始开发」即整理契约并创建 Issue。';
  box.appendChild(tip);
  var btn = actionButton('开始开发', 'primary', function() { doStart(c); });
  btn.dataset.startBtn = '1';
  box.appendChild(btn);
}
function setStartBusy(disabled) {
  var btns = $('conv-draftbox').querySelectorAll('button[data-start-btn]');
  for (var i = 0; i < btns.length; i++) btns[i].disabled = disabled;
}
function doStart(c) {
  clearBanner('talk-banner');
  setStartBusy(true);
  watchRound(c.id); // 「开始开发」轮同样进入实时动作流
  api('/api/conversations/start', {body: {conversation_id: c.id, round: c.dev_round}}).then(function(r) {
    stopRoundWatch();
    if (r.item && r.item.issue && r.item.issue.id) {
      banner('talk-banner','ok','已建单 #' + r.item.issue.id + '，进入开发流程');
    } else {
      banner('talk-banner','ok', r.reply || '已受理');
    }
    openConv(c.id, true);
  }).catch(function(e){
    stopRoundWatch(); // 失败退出：展示错误并恢复按钮，不卡在进行中
    banner('talk-banner','error', e.message);
    openConv(c.id, true);
  });
}
function renderDraft(c, d) {
  var box = $('conv-draftbox'); box.textContent = '';
  if (!d) return;
  var el = document.createElement('div'); el.className = 'draft';
  var h = document.createElement('h3'); h.textContent = '草稿 v' + d.version;
  el.appendChild(h);
  var tl = document.createElement('div'); tl.className = 'kv'; tl.textContent = '标题：' + d.title; el.appendChild(tl);
  var body = document.createElement('pre'); body.textContent = d.body; el.appendChild(body);
  if (d.duplicates && d.duplicates.length) {
    var dup = document.createElement('div'); dup.className = 'dup';
    dup.textContent = '发现相似 Issue：' + d.duplicates.map(function(x){ return '#' + x.id + ' ' + x.title; }).join('；');
    el.appendChild(dup);
  }
  var dups = d.duplicates || [];
  if (dups.length) {
    dups.forEach(function(x) {
      var use = actionButton('沿用已有单 #' + x.id + ' ' + x.title, '', function() {
        doConfirm(c, d.version, x.id, []);
      });
      el.appendChild(use);
    });
  }
  var ack = null;
  if (dups.length) {
    ack = document.createElement('label');
    var cb = document.createElement('input'); cb.type = 'checkbox';
    ack.appendChild(cb);
    ack.appendChild(document.createTextNode(' 已核对以上相似 Issue，确认为不同需求'));
    el.appendChild(ack);
  }
  var btn = actionButton(dups.length ? '确认新建' : '确认建单', 'primary', function() {
    clearBanner('talk-banner');
    if (ack && !ack.querySelector('input').checked) {
      banner('talk-banner','error','请先核对相似 Issue 并勾选确认'); return;
    }
    doConfirm(c, d.version, '', dups.map(function(x){ return x.id; }));
  });
  el.appendChild(btn);
  box.appendChild(el);
}
function setDraftBusy(disabled) {
  var btns = $('conv-draftbox').querySelectorAll('button');
  for (var i = 0; i < btns.length; i++) btns[i].disabled = disabled;
}
function doConfirm(c, version, reuseID, ackIDs) {
  clearBanner('talk-banner');
  var ticket = convTicket;
  setDraftBusy(true);
  var body = {conversation_id: c.id, version: version, ack: ackIDs || []};
  if (reuseID) body.reuse = reuseID;
  api('/api/conversations/confirm', {body: body}).then(function(r) {
    if (ticket !== convTicket) return;
    banner('talk-banner','ok', reuseID ? ('已沿用 Issue #' + r.issue.id) : ('已建单 #' + r.issue.id));
    openConv(c.id, true);
  }).catch(function(e){ if (ticket !== convTicket) return; setDraftBusy(false); banner('talk-banner','error', e.message); });
}
$('conv-new').addEventListener('click', function() {
  convTicket++;
  unlockTalk();
  state.conv = null;
  saveView();
  fillProjects($('talk-project'), false);
  $('talk-project').disabled = false;
  $('talk-form').style.display = '';
  clearAttRows();
  $('talk-text').value = '';
  clearBanner('talk-banner');
  renderConv();
  $('talk-text').focus();
});
function clearAttRows() {
  pendingFiles = [];
  $('talk-files').value = '';
  $('talk-atts').textContent = '';
  renderPendingFiles();
  clearBanner('talk-banner');
}

var pendingFiles = [];
var MATERIAL_LIMIT_COUNT = 10;
var MATERIAL_LIMIT_BYTES = 50 * 1024 * 1024;
var RENDERABLE_MIMES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp'];

function addAttRow(name, ref) {
  var box = $('talk-atts');
  if (box.children.length + pendingFiles.length >= MATERIAL_LIMIT_COUNT) {
    banner('talk-banner', 'error', '最多添加 10 项，包括文件和引用'); return;
  }
  var row = document.createElement('div'); row.className = 'row';
  var n = document.createElement('input'); n.type = 'text'; n.placeholder = '附件名称'; n.value = name || ''; n.style.flex = '1';
  var r = document.createElement('input'); r.type = 'text'; r.placeholder = '可核实的引用（仓库路径或 URL）'; r.value = ref || ''; r.style.flex = '2';
  var del = actionButton('删除', 'danger', function(){ row.remove(); clearBanner('talk-banner'); });
  row.appendChild(n); row.appendChild(r); row.appendChild(del);
  box.appendChild(row);
}
$('talk-add-att').addEventListener('click', function(){ addAttRow('', ''); });

function fileSize(size) {
  if (size < 1024) return size + ' 字节';
  if (size < 1048576) return (size / 1024).toFixed(1) + ' KiB';
  return (size / 1048576).toFixed(1) + ' MiB';
}

function addPendingFiles(list) {
  var files = Array.prototype.slice.call(list || []);
  if (!files.length) return;
  clearBanner('talk-banner');
  var next = pendingFiles.concat(files);
  if (next.length + $('talk-atts').children.length > MATERIAL_LIMIT_COUNT) {
    banner('talk-banner', 'error', '附件上限 10 个（含引用），请先移除部分再添加');
    return;
  }
  var bytes = next.reduce(function (s, f) { return s + f.size; }, 0);
  if (bytes > MATERIAL_LIMIT_BYTES) {
    banner('talk-banner', 'error', '文件总计超过 50 MiB 上限，请先移除部分文件');
    return;
  }
  pendingFiles = next;
  renderPendingFiles();
}

function renderPendingFiles() {
  var box = $('talk-file-list');
  box.textContent = '';
  pendingFiles.forEach(function (f, idx) {
    var row = document.createElement('div'); row.className = 'file-row';
    if (RENDERABLE_MIMES.indexOf(f.type) >= 0) {
      var img = document.createElement('img');
      img.alt = '';
      var url = URL.createObjectURL(f);
      img.onload = img.onerror = function () { URL.revokeObjectURL(url); if (!img.naturalWidth) img.remove(); };
      img.src = url;
      row.appendChild(img);
    }
    var name = document.createElement('span'); name.className = 'fname';
    name.textContent = f.name + '（' + fileSize(f.size) + '）';
    var del = actionButton('移除', 'danger', function () {
      pendingFiles.splice(idx, 1);
      clearBanner('talk-banner');
      renderPendingFiles();
    });
    del.setAttribute('aria-label', '移除 ' + f.name);
    row.appendChild(name); row.appendChild(del);
    box.appendChild(row);
  });
}

function openMaterialPreview(src, name) {
  openMaterialDialog(function (body) {
    var img = document.createElement('img');
    img.alt = name;
    img.onerror = function () { closeMaterialDialog('图片加载失败，可下载原文件'); };
    img.src = src;
    body.appendChild(img);
  });
}

/* 材料预览对话框通用化：图片放大、音频/视频回放、HTML 隔离沙箱预览与
   文本/Markdown 查看共用同一对话框。fill 负责填入内容节点；失败时由
   closeMaterialDialog 给出单行原因后关闭。 */
function openMaterialDialog(fill) {
  var dlg = $('material-preview');
  var body = $('material-preview-body');
  body.textContent = '';
  fill(body);
  dlg.showModal();
}
function closeMaterialDialog(reason) {
  var dlg = $('material-preview');
  if (!dlg.open) return;
  if (reason) banner('talk-banner', 'error', reason);
  dlg.close();
}
function openSandboxedHTML(src) {
  openMaterialDialog(function (body) {
    var tip = document.createElement('div');
    tip.className = 'material-desc';
    tip.textContent = '以下页面在隔离沙箱中预览，无法访问会话数据或站点凭据。';
    var frame = document.createElement('iframe');
    frame.setAttribute('sandbox', 'allow-scripts'); // 不给同源权限：脚本可运行，站点数据不可达
    frame.setAttribute('title', '隔离预览');
    frame.src = src;
    body.appendChild(tip);
    body.appendChild(frame);
  });
}
function openTextMaterial(src, name) {
  openMaterialDialog(function (body) {
    var pre = document.createElement('pre');
    pre.textContent = '加载中…';
    body.appendChild(pre);
    fetch(src, {credentials: 'same-origin'}).then(function (res) {
      if (!res.ok) throw new Error('读取失败（' + res.status + '）');
      return res.text();
    }).then(function (text) {
      pre.textContent = text; // 原样展示 Markdown/纯文本内容
    }).catch(function (e) {
      pre.textContent = '';
      closeMaterialDialog('无法读取 ' + (name || '文件') + '：' + e.message);
    });
  });
}

function renderMaterial(parent, a, convID) {
  var d = document.createElement('div'); d.className = 'material';
  var name = document.createElement('div'); name.className = 'material-name';
  name.textContent = (a.name || '附件') + (typeof a.size === 'number' ? '（' + fileSize(a.size) + '）' : '');
  d.appendChild(name);
  if (a.description) {
    var desc = document.createElement('div'); desc.className = 'material-desc';
    desc.textContent = a.description;
    d.appendChild(desc);
  }
  if (a.id) {
    var expected = '/api/conversations/' + encodeURIComponent(convID) +
      '/materials/' + encodeURIComponent(a.id);
    if (a.ref !== expected) {
      var warn = document.createElement('div'); warn.className = 'material-warn';
      warn.textContent = '材料地址校验失败，已禁止展示或下载';
      d.appendChild(warn);
      parent.appendChild(d);
      return;
    }
    var kind = (a.content_type || '').split(';')[0].trim().toLowerCase();
    var link = document.createElement('a');
    link.className = 'material-download';
    link.href = expected + '?download=1';
    link.download = a.name || 'material';
    link.textContent = '下载';
    link.setAttribute('aria-label', '下载 ' + (a.name || '附件'));
    if (RENDERABLE_MIMES.indexOf(kind) >= 0) {
      var img = document.createElement('img');
      img.className = 'material-thumb'; img.alt = a.name || ''; img.loading = 'lazy';
      img.src = expected;
      var preview = document.createElement('button');
      preview.type = 'button';
      preview.setAttribute('aria-label', '放大 ' + (a.name || '图片'));
      preview.addEventListener('click', function () { openMaterialPreview(expected, a.name); });
      img.addEventListener('error', function () {
        var tip = document.createElement('div'); tip.className = 'material-warn';
        tip.textContent = '缩略图加载失败，可下载原文件';
        preview.remove();
        d.insertBefore(tip, link);
      });
      preview.appendChild(img);
      d.appendChild(preview);
    } else if (kind.indexOf('audio/') === 0) {
      // 回听原音：收到的语音/音频直接在原消息里回放。
      var audio = document.createElement('audio');
      audio.controls = true;
      audio.preload = 'metadata';
      audio.setAttribute('aria-label', '回放 ' + (a.name || '音频'));
      audio.src = expected;
      audio.addEventListener('error', function () {
        var tip = document.createElement('div'); tip.className = 'material-warn';
        tip.textContent = '音频无法播放，可下载原文件';
        d.insertBefore(tip, link);
      });
      d.appendChild(audio);
    } else if (kind.indexOf('video/') === 0) {
      var video = document.createElement('video');
      video.controls = true;
      video.preload = 'metadata';
      video.className = 'material-video';
      video.setAttribute('aria-label', '回放 ' + (a.name || '录屏'));
      video.src = expected;
      video.addEventListener('error', function () {
        var tip = document.createElement('div'); tip.className = 'material-warn';
        tip.textContent = '视频无法播放，可下载原文件';
        d.insertBefore(tip, link);
      });
      d.appendChild(video);
    } else if (kind === 'text/html') {
      var openHtml = actionButton('隔离预览', '', function () { openSandboxedHTML(expected); });
      openHtml.setAttribute('aria-label', '隔离预览 ' + (a.name || 'HTML'));
      d.appendChild(openHtml);
    } else if (kind === 'text/markdown' || kind === 'text/plain') {
      var openText = actionButton('查看内容', '', function () { openTextMaterial(expected, a.name); });
      openText.setAttribute('aria-label', '查看 ' + (a.name || '文件') + ' 内容');
      d.appendChild(openText);
    }
    d.appendChild(link);
  } else if (a.ref) {
    d.appendChild(safeLink(a.ref, a.ref));
  }
  parent.appendChild(d);
}

$('talk-add-files').addEventListener('click', function () { $('talk-files').click(); });

/* ---- 录音 ----
   MediaRecorder 只在点击时请求麦克风授权；拒绝、不支持或中断都停在第
   一行提示，不改变已就绪的表单。停止后的录音作为普通音频文件进入待发
   列表，发送前可回听。 */
var recorder = null; // {rec, chunks, stream, btn}
function setRecordLabel(text, recording) {
  recorder.btn.textContent = text;
  recorder.btn.classList.toggle('recording', !!recording);
}
function stopRecording() {
  if (!recorder) return;
  var r = recorder;
  recorder = null;
  try { if (r.rec.state !== 'inactive') r.rec.stop(); } catch (e) {}
  r.stream.getTracks().forEach(function (t) { t.stop(); }); // 释放麦克风
  r.btn.textContent = '录音';
  r.btn.classList.remove('recording');
}
$('talk-record').addEventListener('click', function () {
  var btn = $('talk-record');
  if (recorder) { stopRecording(); return; }
  if (!navigator.mediaDevices || !window.MediaRecorder) {
    banner('talk-banner', 'error', '当前浏览器不支持录音，可上传音频文件代替');
    return;
  }
  clearBanner('talk-banner');
  btn.disabled = true;
  navigator.mediaDevices.getUserMedia({audio: true}).then(function (stream) {
    btn.disabled = false;
    var chunks = [];
    var rec;
    try {
      rec = new MediaRecorder(stream);
    } catch (e) {
      stream.getTracks().forEach(function (t) { t.stop(); });
      banner('talk-banner', 'error', '录音启动失败：' + e.message);
      return;
    }
    rec.addEventListener('dataavailable', function (ev) { if (ev.data && ev.data.size) chunks.push(ev.data); });
    rec.addEventListener('error', function () {
      banner('talk-banner', 'error', '录音中断，已停止；已录部分不会自动发送');
      stopRecording();
    });
    rec.addEventListener('stop', function () {
      if (!chunks.length) {
        banner('talk-banner', 'error', '没有录到声音，请检查麦克风后重试');
        return;
      }
      var type = rec.mimeType || 'audio/webm';
      var blob = new Blob(chunks, {type: type});
      var stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
      addPendingFiles([new File([blob], '录音 ' + stamp + '.webm', {type: type})]);
    });
    recorder = {rec: rec, chunks: chunks, stream: stream, btn: btn};
    rec.start();
    setRecordLabel('停止录音', true);
  }).catch(function (err) {
    btn.disabled = false;
    var why = err && err.name === 'NotAllowedError'
      ? '麦克风授权被拒绝，请在浏览器地址栏的站点设置中允许后重试'
      : err && err.name === 'NotFoundError'
        ? '没有可用的麦克风设备'
        : (err && err.message) || '无法访问麦克风';
    banner('talk-banner', 'error', why);
  });
});
$('talk-files').addEventListener('change', function (ev) {
  addPendingFiles(ev.target.files);
  ev.target.value = '';
});
$('talk-text').addEventListener('paste', function (ev) {
  var files = ev.clipboardData && ev.clipboardData.files;
  if (files && files.length > 0) {
    ev.preventDefault();
    addPendingFiles(files);
  }
});
$('talk-form').addEventListener('dragover', function (ev) { ev.preventDefault(); });
$('talk-form').addEventListener('drop', function (ev) {
  ev.preventDefault();
  if (ev.dataTransfer && ev.dataTransfer.files && ev.dataTransfer.files.length > 0) {
    addPendingFiles(ev.dataTransfer.files);
  }
});
$('material-preview-close').addEventListener('click', function () { $('material-preview').close(); });
$('material-preview').addEventListener('close', function () {
  $('material-preview-body').textContent = ''; // 关闭即卸载 iframe/媒体，不留在后台
});

$('talk-form').addEventListener('submit', function (ev) {
  ev.preventDefault();
  clearBanner('talk-banner');
  var btn = $('talk-submit');
  if (btn.disabled) return; // 防止提交重复
  var text = $('talk-text').value.trim();
  var project = $('talk-project').value;
  var convID = state.conv ? state.conv.id : '';
  if (!project) { banner('talk-banner', 'error', '请选择项目'); return; }
  var atts = [];
  var rows = $('talk-atts').children;
  for (var i = 0; i < rows.length; i++) {
    var inputs = rows[i].querySelectorAll('input');
    var name = inputs[0].value.trim(), ref = inputs[1].value.trim();
    if ((name && !ref) || (!name && ref)) {
      banner('talk-banner', 'error', '第 ' + (i + 1) + ' 条附件引用的名称与地址必须同时填写');
      return;
    }
    if (name && ref) atts.push({ name: name, ref: ref });
  }
  if (!text && !atts.length && !pendingFiles.length) {
    banner('talk-banner', 'error', '请输入消息或添加附件'); return;
  }
  if (atts.length + pendingFiles.length > MATERIAL_LIMIT_COUNT) {
    banner('talk-banner', 'error', '附件上限 10 个（含引用）'); return;
  }
  var payload = { conversation_id: convID, project: project, text: text, attachments: atts };
  var clientRef = '';
  if (!convID) {
    clientRef = newClientRef(); // 新会话首轮：随机标识用于精确认领本轮
    payload.client_ref = clientRef;
  }
  var t = ++convTicket; // 提交同样递增，期间切换即作废本次响应
  busy(btn, true, '讨论中…');
  $('talk-form').inert = true;
  $('conv-draftbox').textContent = '';
  if (convID) watchRound(convID); // 已有会话：立即进入实时动作流
  else { renderRoundPending(); watchRound('', clientRef); } // 新会话：占位 + 按 client_ref 跟进
  sendTalk(payload, pendingFiles).then(function (turn) {
    if (t !== convTicket) return; // 请求未完成已切换会话/新建，不写回
    stopRoundWatch(); // POST 返回是终态裁决，先停轮询再整体刷新
    clearAttRows();
    $('talk-text').value = '';
    openConv(turn.conversation_id, true);
  }).catch(function (e) {
    if (t !== convTicket) return;
    stopRoundWatch(); // 失败退出：不再留在进行中态
    unlockTalk();
    banner('talk-banner', 'error', e.message); // 错误时保留当前消息与文件
  });
});

/* ---- board ---- */
/* 每次帖子查询递增；晚到的帖子或阅读记录响应据此整体作废。阅读统计在
   帖子渲染完成后独立加载，失败只在留言板区域提示，不影响帖子正文、
   引用与下一次搜索。 */
var boardGen = 0;
var BOARD_READ_PAGE_LIMIT = 100;

function boardTimeText(raw) {
  var t = new Date(raw);
  if (!raw || isNaN(t.getTime())) return raw || '时间未知';
  return t.toLocaleString();
}
function boardReaderName(r) {
  return (r && r.profile && r.profile.name) || (r && r.agent) || '未知读者';
}
function boardReadScope(r) {
  var project = (r && r.project) || '未知项目';
  return r && r.issue ? project + ' #' + r.issue : project;
}
/* 一次读取可返回多条帖子：同一条阅读记录按 post_ids 归入每条命中的帖子，
   每条帖子各计一次，不重复计数。 */
function groupBoardReads(reads) {
  var byPost = Object.create(null);
  (reads || []).forEach(function(r) {
    if (!r) return;
    var ids = Array.isArray(r.post_ids) ? r.post_ids : [];
    ids.forEach(function(id) {
      if (typeof id !== 'string' || !id) return;
      if (!byPost[id]) byPost[id] = [];
      if (byPost[id].indexOf(r) < 0) byPost[id].push(r);
    });
  });
  return byPost;
}
/* 阅读记录接口默认每页 20、最大 100；沿 before 游标取完全部分页后再统计，
   避免超过一页时计数偏小。游标不前进或记录缺少 ID 时明确失败，不谎报 0。 */
function fetchBoardReads(gen) {
  var all = [];
  var seen = Object.create(null);
  var cursors = Object.create(null);
  function step(before) {
    var url = '/api/board-reads?limit=' + BOARD_READ_PAGE_LIMIT +
      (before ? '&before=' + encodeURIComponent(before) : '');
    return api(url).then(function(d) {
      if (gen !== boardGen) return null;
      var reads = d && Array.isArray(d.reads) ? d.reads : [];
      reads.forEach(function(r) {
        if (!r || typeof r.id !== 'string' || !r.id) throw new Error('阅读记录响应格式无效');
        if (seen[r.id]) return;
        seen[r.id] = true;
        all.push(r);
      });
      if (reads.length < BOARD_READ_PAGE_LIMIT) return all;
      var last = reads[reads.length - 1].id;
      if (!last || cursors[last]) throw new Error('阅读记录分页游标无效');
      cursors[last] = true;
      return step(last);
    });
  }
  return step('');
}
function renderBoardReadDetail(cell, reads) {
  cell.detail.textContent = '';
  if (!reads.length) {
    var empty = document.createElement('div');
    empty.className = 'reads-empty';
    empty.textContent = '暂无阅读记录';
    cell.detail.appendChild(empty);
    return;
  }
  var list = document.createElement('ul');
  list.className = 'reads-list';
  reads.forEach(function(r) {
    var li = document.createElement('li');
    li.className = 'read-item';
    var time = document.createElement('span');
    time.className = 'read-time';
    time.textContent = boardTimeText(r.time);
    var who = document.createElement('span');
    who.className = 'read-who';
    who.textContent = boardReaderName(r) + '（' + (r.role || '未知角色') + '）';
    var scope = document.createElement('span');
    scope.className = 'read-scope';
    scope.textContent = boardReadScope(r);
    li.appendChild(time); li.appendChild(who); li.appendChild(scope);
    list.appendChild(li);
  });
  cell.detail.appendChild(list);
}
function loadBoardReads(gen, cells) {
  fetchBoardReads(gen).then(function(reads) {
    if (gen !== boardGen || reads === null) return;
    var byPost = groupBoardReads(reads);
    var any = false;
    cells.forEach(function(cell) {
      var rows = cell.postID ? (byPost[cell.postID] || []) : [];
      if (rows.length) any = true;
      cell.toggle.disabled = false;
      cell.toggle.textContent = '阅读 ' + rows.length + ' 次';
      cell.toggle.setAttribute('aria-expanded', cell.detail.hidden ? 'false' : 'true');
      renderBoardReadDetail(cell, rows);
    });
    clearBanner('board-banner');
    if (!any) banner('board-banner', 'empty', '暂无阅读记录');
  }).catch(function(e) {
    if (gen !== boardGen) return;
    banner('board-banner', 'error', '阅读记录加载失败：' + ((e && e.message) || '请稍后重试'));
    cells.forEach(function(cell) {
      cell.toggle.disabled = true;
      cell.toggle.textContent = '阅读记录加载失败';
      cell.detail.hidden = true;
      cell.toggle.setAttribute('aria-expanded', 'false');
    });
  });
}
$('board-search').addEventListener('click', function() {
  var gen = ++boardGen;
  clearBanner('board-banner');
  var btn = $('board-search'); busy(btn, true);
  var list = $('board-list'); list.textContent = '';
  var q = $('board-q').value.trim();
  api('/api/posts?q=' + encodeURIComponent(q)).then(function(d) {
    if (gen !== boardGen) return;
    busy(btn, false);
    var posts = d.posts || [];
    if (!posts.length) { banner('board-banner','empty','留言板暂无内容'); return; }
    var cells = [];
    posts.forEach(function(p) {
      var el = document.createElement('div'); el.className = 'post';
      var meta = document.createElement('div'); meta.className = 'm';
      meta.textContent = new Date(p.time).toLocaleString() + ' · ' + p.project +
        (p.issue ? ' · #' + p.issue : '') + ' · ' + p.agent + '（' + p.role + '）';
      if (p.profile) meta.textContent += ' · ' + p.profile.name + ' (' + p.profile.id + ')';
      if (p.id) meta.textContent += ' · ' + p.id;
      var body = document.createElement('div'); body.textContent = p.text;
      (p.quotes || []).forEach(function(id) {
        var quoted = posts.find(function(q) { return q.id === id; });
        var quote = document.createElement('blockquote');
        quote.textContent = quoted ? quoted.agent + '　' + quoted.text : id;
        body.appendChild(quote);
      });
      var box = document.createElement('div'); box.className = 'post-reads';
      var toggle = document.createElement('button');
      toggle.type = 'button'; toggle.className = 'reads-toggle';
      toggle.textContent = '阅读统计加载中…'; toggle.disabled = true;
      toggle.setAttribute('aria-expanded', 'false');
      var detail = document.createElement('div');
      detail.className = 'reads-detail'; detail.hidden = true;
      toggle.addEventListener('click', function() {
        if (toggle.disabled) return;
        var open = !!detail.hidden;
        detail.hidden = !open;
        toggle.setAttribute('aria-expanded', open ? 'true' : 'false');
      });
      box.appendChild(toggle); box.appendChild(detail);
      el.appendChild(meta); el.appendChild(body); el.appendChild(box);
      list.appendChild(el);
      cells.push({ postID: p.id || '', toggle: toggle, detail: detail });
    });
    loadBoardReads(gen, cells);
  }).catch(function(e){
    if (gen !== boardGen) return;
    busy(btn, false);
    banner('board-banner','error', e.message);
  });
});

/* ---- logs ---- */
/* 查询条件在提交时刻形成快照：列表请求与 NDJSON 导出链接共用同一份参数
   串，期间编辑输入框不影响已提交的查询与其导出，下一次查询才采用新值。
   除 project（恒传）外空条件不发送，值一律 encodeURIComponent；since/limit
   的合法性由服务端裁决，400 诊断经 api() 上横幅。 */
function logsQuery() {
  return '/api/logs?' + [
    ['project', $('logs-project').value],
    ['issue', $('logs-issue').value.trim()],
    ['profile', $('logs-profile').value.trim()],
    ['kind', $('logs-kind').value.trim()],
    ['agent', $('logs-agent').value.trim()],
    ['session', $('logs-session').value.trim()],
    ['since', $('logs-since').value.trim()],
    ['limit', $('logs-limit').value.trim()],
  ].filter(function (p) { return p[0] === 'project' || p[1] !== ''; })
   .map(function (p) { return p[0] + '=' + encodeURIComponent(p[1]); })
   .join('&');
}
$('logs-search').addEventListener('click', function() {
  logsGen++; // 新查询开始：在途 pin 回调全部作废
  clearBanner('logs-banner');
  var btn = $('logs-search');
  busy(btn, true);
  var exp = $('logs-export');
  exp.style.display = 'none'; // 新查询开始即隐藏旧导出
  $('logs-list').textContent = ''; // 并清空旧列表，失败或空结果不留旧数据
  var q = logsQuery(); // 提交时刻快照：列表与导出链接共用
  api(q).then(function(d) {
    busy(btn, false);
    var list = $('logs-list');
    var events = d.events || [];
    exp.style.display = 'inline';
    exp.href = q.replace('/api/logs?', '/api/logs/export?');
    if (!events.length) { banner('logs-banner','empty','暂无日志'); return; }
    events.forEach(function(e) {
      var el = document.createElement('div'); el.className = 'event';
      var meta = document.createElement('div'); meta.className = 'm';
      meta.textContent = new Date(e.time).toLocaleString() + ' · ' + e.agent + '（' + e.role + '） · ' + e.kind +
        (e.to && e.kind !== 'artifact' ? ' → ' + e.to : '') + (e.project ? ' · ' + e.project : '') + (e.issue ? ' · #' + e.issue : '') +
        ' · 归档：' + archivePhaseText(e);
      if (e.profile) {
        var profile = e.profile;
        var filter = actionButton(profile.name + ' · ' + profile.id, '', function() {
          $('logs-profile').value = profile.id;
          $('logs-search').click();
        });
        filter.title = profile.description || '';
        meta.appendChild(document.createTextNode(' '));
        meta.appendChild(filter);
      }
      var body = document.createElement('div');
      if (e.kind === 'artifact' && e.to) {
        var st = artifactState({ digest: e.to, artifact_status: e.artifact_status, artifact_pinned: e.artifact_pinned });
        var holder = document.createElement('span');
        if (st.downloadable) {
          var link = document.createElement('a');
          link.textContent = e.text;
          link.download = e.text.split('/').pop();
          link.href = '/api/logs/artifact?' + new URLSearchParams({project:e.project, issue:e.issue, digest:e.to});
          holder.appendChild(link);
        } else {
          holder.appendChild(document.createTextNode(e.text));
        }
        holder.appendChild(document.createTextNode('（' + st.text + (st.pinned ? ' · 长期保留' : '') + '）'));
        body.appendChild(holder);
        if (st.downloadable && !st.pinned) {
          body.appendChild(document.createTextNode(' '));
          body.appendChild(pinArtifactButton(e));
        }
      } else body.textContent = e.text;
      el.appendChild(meta); el.appendChild(body);
      list.appendChild(el);
    });
  }).catch(function(e){
    busy(btn, false);
    banner('logs-banner','error', e.message); // 列表与旧导出已在开始时清掉
  });
});

/* ---- 供协作视图复用的帮助函数 ---- */
CV.$ = $;
CV.api = api;
CV.banner = banner;
CV.clearBanner = clearBanner;
CV.kvLine = kvLine;
CV.actionButton = actionButton;
CV.safeLink = safeLink;
CV.statusText = statusText;
CV.openDiscussion = openDiscussion;

/* ---- 会话与标签页的恢复 ----
   刷新、断线重连或浏览器返回后，回到原来的标签页并重新打开原会话，
   历史消息、附件、草稿版本与答复都来自服务端快照，不依赖页面内存。
   sessionStorage 足够：恢复只关心同一标签页的来路。 */
function saveView() {
  try {
    sessionStorage.setItem('cv-view', JSON.stringify({tab: currentTab, conv: state.conv ? state.conv.id : null}));
  } catch (e) {}
}
function restoreView() {
  var v;
  try { v = JSON.parse(sessionStorage.getItem('cv-view') || ''); } catch (e) {}
  if (!v || tabs.indexOf(v.tab) < 0) return;
  if (v.tab !== currentTab) $('tab-' + v.tab).click();
  if (v.conv) openConv(v.conv);
}

loadProjects().then(function(){ loadItems(); restoreView(); });
