'use strict';
/* 存储与回收视图（#597）：只读展示全局总占用、Server 安装目录占比、
   Runner 管理目录明细、最近 7 天按日历日的趋势、最近回收时间与实际
   释放量、预计可回收量、未回收类别与原因，以及阈值告警。唯一数据来源
   是受控制台鉴权的 GET /api/storage，用本模块独立的 fetch（GET、
   no-store）发起，本模块不产生任何写入。
   生命周期由 CV.setStorageActive 驱动：切走或浏览器隐藏时取消定时器并
   中止在途请求；浏览器恢复可见时立即刷新。刷新计票与每次请求独立的
   AbortController 使晚到、被中止的响应一律作废，旧定时器绝不误伤新请求。
   失败即清除旧画面：只显示固定文案与数字状态码，绝不展示响应原文；
   估算、排除、缺失、未知、过期与截断数据如实标示。全部内容经
   textContent 渲染。 */
(function () {
  var CV = window.CV;
  if (!CV || !CV.$) return;
  var REFRESH_MS = 30000;
  var TIMEOUT_MS = 10000;
  var TREND_DAYS = 7;
  var rev = 0;       // 计票：新刷新、切走或隐藏都使旧响应作废
  var timer = null; // 一次性的自动刷新定时器
  var ctl = null;    // 在途请求的 AbortController（每次刷新独立）
  var body = null;
  var tabOn = false; // 存储标签页是否处于前台

  var STATE_NAMES = {
    measured: '实测', estimated: '估算（可能与相邻目录共享存储）',
    excluded: '已排除（计入其他目录）', missing: '缺失', unknown: '未知'
  };
  var ALERT_NAMES = {
    admin_total: '运行目录总占用超过 30 GiB',
    build_cache: '专用构建缓存超过 10 GiB',
    workspace: '单任务工作区超过 5 GiB',
    dead_residue: '已确认死亡的任务残留超过 2 小时',
    reclaim_failures: '自动回收连续失败达到 3 次',
    disk: '整盘空间或 inode 使用率超过 80%',
    deployment: '部署清理'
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
  /* 常见原因的中文解释；原字段始终保留，便于与后端日志对账。
     词表覆盖 Server 与 Runner 已知的固定安全原因（含 #597/#598 节点
     采集与回收事实的固定短语）；新后端中文文案与未识别原因一律原样
     透传，绝不猜测、不误译。 */
  var REASON_ZH = {
    'counted in enclosing scope': '计入外层目录，不重复统计',
    'missing': '目录不存在',
    'walk failed': '遍历失败',
    'statfs failed': '磁盘空间采集失败',
    'reclaim failed': '回收失败',
    'reclaim failed: lock held': '回收失败：锁被占用',
    'prune failed': 'Git 清理失败',
    'gc failed': 'Git gc 失败',
    'collection failed': '采集失败',
    'unknown': '未知原因',
    'branch advanced': '分支已推进',
    'reference ownership unclear': '引用归属不明',
    'kept worktree registration': '保留工作树登记',
    'deploy blocked': '部署被阻止',
    'active lease: mutations deferred': '活跃租约：变更延后',
    'spool lock held: live team (active or waiting)': '锁被占用：Team 活跃或等待中（保护，不误报）',
    'inside the startup grace bound': '仍在启动宽限期内',
    'unarchived pending events': '存在未归档的待处理事件',
    'recorded session groups are live or unverifiable': '已记录的会话组仍活跃或无法确认',
    'lockless pure module-cache residue past the grace bound': '超过宽限期的无锁纯模块缓存残留',
    'lockless directory is not proven read-only residue': '无锁目录未被证实为只读残留',
    'directory unreadable': '目录不可读',
    'spool lock unreadable': 'spool 锁不可读',
    'spool lock is not a regular file': 'spool 锁不是常规文件',
    'spool lock unusable': 'spool 锁不可用',
    'the configured build cache path does not exist': '配置的构建缓存路径不存在',
    'confirmed dead claim: workspace reclaimable': '确认已死的任务：工作区可回收',
    'claim directory has no reliable time': '任务目录没有可靠时间',
    'temporary team diagnostics within retention': '临时 Team 诊断在保留期内',
    'temporary team diagnostics past retention': '临时 Team 诊断已到期可回收',
    'temporary team diagnostics have no reliable time': '临时 Team 诊断没有可靠时间',
    'team diagnostics root is not a managed directory': 'Team 诊断根目录不是受管目录',
    'team diagnostics entry is not a managed directory': 'Team 诊断条目不是受管目录',
    'team diagnostics entry is unverifiable': 'Team 诊断条目无法核验',
    'team diagnostics copy is unverifiable': 'Team 诊断副本无法核验',
    'key failure facts have no confirmed durable copy': '关键故障事实尚无确认的持久副本',
    'team diagnostics content is unverifiable': 'Team 诊断内容无法核验',
    'local artifact copies are not confirmed archived': '本地成果副本尚未确认归档',
    'local artifact archived copy is corrupt': '本地成果归档副本损坏',
    'pinned': '已显式 pin 长期保留',
    'formal_review': '正式评审引用',
    'delivery_reference': '交付证据引用',
    'user_original': '用户原件',
    'human_decision': '人工决定引用',
    'incident': '事故引用',
    'unconfirmed_pending': '待补送未确认',
    'issue_active': '工单仍在执行',
    'issue_not_terminal': '工单未确认结束',
    'end_time_unknown': '结束时间未知',
    'unmanaged_legacy': '旧数据无受管分类',
    'artifact_corrupt': '成果损坏',
    'artifact_missing': '成果缺失',
    'already_expired': '已过期',
    'temporary_retention': '临时材料保留期内',
    'temporary_expired': '临时材料已到期',
    'candidate_formal_retention': '候选正式材料保留期内',
    'candidate_formal_expired': '候选正式材料已到期',
    'protection_unreadable': '保护标记不可读',
    'archive_corrupt': '工单归档损坏',
    'snapshot_expired': '重复快照超过 7 天窗口，可回收',
    'snapshot_retention': '重复快照在 7 天窗口内',
    'time_unknown': '时间不可靠，保守保留',
    'history_corrupt': '趋势历史损坏，保守保留',
    'history_unreadable': '趋势历史不可读，保守保留',
    'history_rewrite_failed': '趋势重写失败',
    'history_verify_failed': '趋势回读校验失败，原件已恢复',
    'history_restore_failed': '趋势原件恢复失败',
    'history_reconcile_failed': '中断批次核对失败'
  };
  var CJK = /[\u4e00-\u9fff]/;
  function reasonText(r) {
    if (!r) return '';
    var zh = REASON_ZH[r];
    return zh ? zh + '（' + r + '）' : r;
  }
  /* 告警 label：固定英文词翻译成中文（kind 名称已表达完整语义，不再
     附带英文括号重复原文）；编号、Runner ID、项目名原样。 */
  var ALERT_LABEL_ZH = {
    'disk space': '磁盘空间', 'inodes': 'inode',
    'admin directory': '运行目录', 'deploy': '部署回收',
    'go build cache': '构建缓存'
  };
  function alertLabel(s) {
    if (/^git /.test(s)) return 'Git 项目 ' + s.slice(4);
    return ALERT_LABEL_ZH[s] || s;
  }
  /* 告警 detail：容量类英文形态译成“实测 X，超过阈值 Y”（百分比同样
     保留实际值与阈值）；已是中文的原样透传；已知原因走词表；其余
     未识别原因原样安全呈现。 */
  function alertDetail(s) {
    if (!s) return '';
    if (CJK.test(s)) return s;
    var m = /^measured usage (\S+)% over (\S+)%$/.exec(s);
    if (m) return '实测使用率 ' + m[1] + '%，超过阈值 ' + m[2] + '%';
    m = /^measured (.+?) over (.+) \(largest: (.+)\)$/.exec(s);
    if (m) return '实测 ' + m[1] + '，超过阈值 ' + m[2] + '（最大实测目录：' + m[3] + '）';
    m = /^measured (.+) over (.+)$/.exec(s);
    if (m) return '实测 ' + m[1] + '，超过阈值 ' + m[2];
    var zh = REASON_ZH[s];
    return zh ? zh + '（' + s + '）' : s;
  }
  function stateText(e) {
    var s = STATE_NAMES[e.state] || '未知';
    if (e.reason) s += '：' + reasonText(e.reason);
    if (e.confirmed_dead) s += ' · 已滞留 ' + fmtAge(e.age_seconds);
    return s;
  }
  function fmtAge(sec) {
    if (!isInt(sec)) return '未知时长';
    if (sec < 60) return sec + ' 秒';
    if (sec < 3600) return Math.round(sec / 60) + ' 分钟';
    if (sec < 86400) return Math.round(sec / 360) / 10 + ' 小时';
    return Math.round(sec / 8640) / 10 + ' 天';
  }
  /* 无测量（unknown/missing/excluded）不显示字节数，状态与原因本身就是事实；
     measured 的 0 B 是真实空目录，照常显示。 */
  function isMeasured(e) { return e.state === 'measured' || e.state === 'estimated'; }
  function entryBytes(e) { return isMeasured(e) ? fmtBytes(e.bytes) : null; }
  /* 预览字段：可靠的最早回收时间与预计字节（缺省/未知不显示，绝不造零）。 */
  function entryRetention(e) {
    var s = '';
    if (e.eligible_at) s += ' · 可回收时间 ' + fmtTime(e.eligible_at);
    if (typeof e.estimated_bytes === 'number') s += ' · 预计可回收 ' + fmtBytes(e.estimated_bytes);
    return s;
  }
  function shareText(bytes, base) {
    return (base > 0 && bytes > 0)
      ? '，占运行目录 ' + Math.round(1000 * bytes / base) / 10 + '%' : '';
  }
  /* 独立缓存（counted_in_admin 非 true）的占比分母是全局总量 total_bytes：
     仅当 Runner 未过期、总量为实测/估算（或缺省的旧数据）且为正数、
     且缓存不超过总量时才计算百分比；否则绝不编造百分比，标记占比未知。 */
  function globalCacheShare(bc, r, d) {
    var ts = d.total_state;
    var totalUsable = !r.stale &&
      (ts === undefined || ts === '' ||
      ts === 'measured' || ts === 'estimated') && isInt(d.total_bytes) &&
      d.total_bytes > 0 && d.total_bytes >= bc.bytes;
    return totalUsable
      ? '，占全局总量 ' + Math.round(1000 * bc.bytes / d.total_bytes) / 10 + '%'
      : '，占全局总量未知';
  }

  /* ---- 响应形状校验：缺省、类型不符、负数、无效日期都算畸形 ----
     Go nil slice/map 序列化为 null：runners/trend/alerts/notes/git/deploy
     为 null 是合法空态，按空处理；其余形状仍从严。 */
  function isInt(n) { return typeof n === 'number' && Number.isSafeInteger(n) && n >= 0; }
  function isDate(s) { return typeof s === 'string' && !isNaN(new Date(s).getTime()); }
  function asArray(v) { return Array.isArray(v) ? v : (v === null || v === undefined ? [] : null); }
  function asMap(v) {
    if (v === null || v === undefined) return {};
    if (!v || typeof v !== 'object' || Array.isArray(v)) return null;
    return v;
  }
  function validEntryRetention(e) {
    if (e.eligible_at !== undefined && e.eligible_at !== null && !isDate(e.eligible_at)) return false;
    if (e.estimated_bytes !== undefined && e.estimated_bytes !== null && !isInt(e.estimated_bytes)) return false;
    return true;
  }
  function isEntry(e) {
    return !!e && typeof e === 'object' && !Array.isArray(e) &&
      typeof e.label === 'string' && typeof e.kind === 'string' &&
      typeof e.state === 'string' && Object.hasOwn(STATE_NAMES, e.state) &&
      isInt(e.bytes) && isInt(e.age_seconds) && typeof e.confirmed_dead === 'boolean' &&
      validEntryRetention(e);
  }
  function validTrendPoint(p) {
    if (!p || typeof p !== 'object' || Array.isArray(p) || !isDate(p.at)) return false;
    // 向前兼容：total/disk/cache/inode 可带 state 字段；无 state 时数值为必填，
    // 有 state（或字段缺失）时数值可为 null（未知），绝不伪造 0。
    function optState(v) {
      return v === undefined || v === null || (typeof v === 'string' &&
        (v === '' || Object.hasOwn(STATE_NAMES, v)));
    }
    function numOk(v) {
      return v === undefined || v === null ||
        (typeof v === 'number' && (Number.isSafeInteger(v) ? v >= 0 : isFinite(v)));
    }
    if (!optState(p.total_state) || !optState(p.disk_state) ||
        !optState(p.cache_state) || !optState(p.inode_state)) return false;
    var total = typeof p.total_bytes === 'number' ? p.total_bytes : p.admin_bytes;
    if (!numOk(total) || !numOk(p.build_cache_bytes) ||
        !numOk(p.disk_used_pct) || !numOk(p.inode_used_pct)) return false;
    return true;
  }
  function validRunner(r) {
    if (!r || typeof r !== 'object' || Array.isArray(r)) return false;
    if (typeof r.id !== 'string' || !Array.isArray(r.workspaces)) return false;
    if (!isInt(r.admin_bytes) || typeof r.admin_state !== 'string' || !isDate(r.at)) return false;
    if (Object.hasOwn(STATE_NAMES, r.admin_state) === false && r.admin_state !== '') return false;
    if (!r.disk || typeof r.disk !== 'object') return false;
    for (var i = 0; i < r.workspaces.length; i++) { if (!isEntry(r.workspaces[i])) return false; }
    if (r.other !== undefined && r.other !== null) {
      var others = asArray(r.other);
      if (others === null) return false;
      for (i = 0; i < others.length; i++) { if (!isEntry(others[i])) return false; }
    }
    if (r.stale !== undefined && typeof r.stale !== 'boolean') return false;
    // 新字段出现即必须合法（缺省视为旧后端，优雅兼容）。
    if (r.build_cache !== undefined && r.build_cache !== null) {
      if (!r.build_cache || typeof r.build_cache !== 'object' || Array.isArray(r.build_cache)) return false;
      // counted_in_admin 出现时必须是布尔值：仅 true 表示嵌套在运行目录之内。
      if (r.build_cache.counted_in_admin !== undefined &&
          typeof r.build_cache.counted_in_admin !== 'boolean') return false;
      if (!validEntryRetention(r.build_cache)) return false;
    }
    if (r.last_reclaim_at !== undefined && r.last_reclaim_at !== null && !isDate(r.last_reclaim_at)) return false;
    if (r.freed_bytes !== undefined && r.freed_bytes !== null && !isInt(r.freed_bytes)) return false;
    if (r.truncated !== undefined && typeof r.truncated !== 'boolean') return false;
    return true;
  }
  function validDir(f) {
    return !!f && typeof f === 'object' && !Array.isArray(f) &&
      typeof f.label === 'string' && typeof f.kind === 'string' &&
      isInt(f.bytes) && typeof f.state === 'string' &&
      (f.reason === undefined || typeof f.reason === 'string') &&
      (f.share_pct === undefined || typeof f.share_pct === 'number');
  }
  function validServerScope(c) {
    if (c === null || c === undefined) return true;
    if (!c || typeof c !== 'object' || Array.isArray(c)) return false;
    if (!isDate(c.at) || typeof c.stale !== 'boolean' ||
        !isInt(c.total_bytes) || typeof c.state !== 'string' || !Array.isArray(c.dirs)) return false;
    for (var i = 0; i < c.dirs.length; i++) { if (!validDir(c.dirs[i])) return false; }
    return true;
  }
  function validFact(f) {
    return !!f && typeof f === 'object' && !Array.isArray(f) &&
      isDate(f.at) && typeof f.consecutive_failures === 'number' &&
      typeof f.reason === 'string' && typeof f.stale === 'boolean' &&
      (f.freed_bytes === undefined || f.freed_bytes === null || isInt(f.freed_bytes)) &&
      (f.reclaimable_bytes === undefined || f.reclaimable_bytes === null || isInt(f.reclaimable_bytes));
  }
  function validCleanupEntry(e) {
    if (!e || typeof e !== 'object' || Array.isArray(e)) return false;
    var strs = ['scope', 'owner', 'target', 'kind', 'path', 'reason', 'action', 'failure'];
    for (var i = 0; i < strs.length; i++) {
      if (e[strs[i]] !== undefined && typeof e[strs[i]] !== 'string') return false;
    }
    if (typeof e.reason !== 'string') return false;
    if (e.reclaimable !== undefined && typeof e.reclaimable !== 'boolean') return false;
    if (e.eligible_at !== undefined && e.eligible_at !== null && !isDate(e.eligible_at)) return false;
    if (e.estimated_bytes !== undefined && !isInt(e.estimated_bytes)) return false;
    if (e.released_bytes !== undefined && !isInt(e.released_bytes)) return false;
    return true;
  }
  function validCleanupBatch(b) {
    if (!b || typeof b !== 'object' || Array.isArray(b)) return false;
    if (!isDate(b.at) || !isInt(b.estimated_bytes)) return false;
    if (b.batch !== undefined && typeof b.batch !== 'string') return false;
    if (b.scope !== undefined && typeof b.scope !== 'string') return false;
    if (b.owner !== undefined && typeof b.owner !== 'string') return false;
    if (b.project !== undefined && typeof b.project !== 'string') return false;
    if (b.issue !== undefined && typeof b.issue !== 'string') return false;
    if (b.state !== undefined && typeof b.state !== 'string') return false;
    if (b.failure !== undefined && typeof b.failure !== 'string') return false;
    if (b.released_bytes !== undefined && !isInt(b.released_bytes)) return false;
    if (b.reconciled !== undefined && typeof b.reconciled !== 'boolean') return false;
    var entries = asArray(b.entries);
    if (entries === null) return false;
    for (var i = 0; i < entries.length; i++) { if (!validCleanupEntry(entries[i])) return false; }
    return true;
  }
  function validRetention(rt) {
    if (rt === undefined || rt === null) return true;
    if (!rt || typeof rt !== 'object' || Array.isArray(rt)) return false;
    if (rt.at !== undefined && !isDate(rt.at)) return false;
    var batches = asArray(rt.batches), runs = asArray(rt.runs);
    if (batches === null || runs === null) return false;
    for (var i = 0; i < batches.length; i++) { if (!validCleanupBatch(batches[i])) return false; }
    for (i = 0; i < runs.length; i++) { if (!validCleanupBatch(runs[i])) return false; }
    return true;
  }
  function validStorage(d) {
    if (!d || typeof d !== 'object' || Array.isArray(d)) return false;
    if (!isDate(d.generated_at)) return false;
    if (!validRetention(d.retention)) return false;
    // 全局总量：新字段出现即必须合法（unknown 表示尚无有效采集，不是假零）。
    if (d.total_bytes !== undefined && !isInt(d.total_bytes)) return false;
    if (d.total_state !== undefined && typeof d.total_state !== 'string') return false;
    var runners = asArray(d.runners), trend = asArray(d.trend),
        alerts = asArray(d.alerts), notes = asArray(d.notes);
    if (runners === null || trend === null || alerts === null || notes === null) return false;
    var i, k, r;
    for (i = 0; i < runners.length; i++) { if (!validRunner(runners[i])) return false; }
    if (!validServerScope(d.server)) return false;
    var deploy = asMap(d.deploy), git = asMap(d.git);
    if (deploy === null || git === null) return false;
    if (Object.keys(deploy).length && !validFact(deploy)) return false;
    for (k in git) {
      if (!Object.hasOwn(git, k)) continue;
      if (!validFact(git[k])) return false;
    }
    for (i = 0; i < trend.length; i++) { if (!validTrendPoint(trend[i])) return false; }
    for (i = 0; i < alerts.length; i++) {
      var a = alerts[i];
      if (!a || typeof a !== 'object' || Array.isArray(a) ||
          typeof a.kind !== 'string' || typeof a.label !== 'string' ||
          typeof a.detail !== 'string') return false;
    }
    for (i = 0; i < notes.length; i++) { if (typeof notes[i] !== 'string') return false; }
    return true;
  }

  /* ---- 渲染：全部经 textContent ---- */
  function renderSummary(d) {
    if (d.total_bytes === undefined && d.total_state === undefined) return;
    var card = el('div', 'card');
    card.appendChild(el('h3', '', '全局总占用'));
    var state = STATE_NAMES[d.total_state] || (d.total_state === '' ? null : d.total_state);
    var measuredTotal = d.total_state === 'measured' || d.total_state === 'estimated';
    kv(card, '总量' + (state ? '（' + state + '）' : ''),
      measuredTotal && d.total_bytes !== undefined ? fmtBytes(d.total_bytes) : '未知');
    body.appendChild(card);
  }

  function renderServer(c) {
    if (!c) return;
    var card = el('div', 'card');
    card.appendChild(el('h3', '', 'Server 安装目录' + (c.stale ? '（采集已过期）' : '')));
    kv(card, '采集时间', fmtTime(c.at));
    var cs = c.state === 'measured' || c.state === 'estimated';
    kv(card, '合计（' + (STATE_NAMES[c.state] || '未知') + '）', cs ? fmtBytes(c.total_bytes) : null);
    (c.dirs || []).forEach(function (f) {
      var b = entryBytes(f);
      kv(card, f.label + '（' + (STATE_NAMES[f.state] || '未知') + '）',
        (b ? b : '') + (typeof f.share_pct === 'number' && isFinite(f.share_pct) && b
          ? ' · 占全局 ' + Math.round(f.share_pct * 10) / 10 + '%' : '') +
        (f.reason ? ' · ' + reasonText(f.reason) : ''));
    });
    body.appendChild(card);
  }

  function renderRunner(r, d) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', 'Runner ' + r.id + (r.stale ? '（采集已过期）' : '')));
    kv(card, '采集时间', fmtTime(r.at));
    var adminShown = r.admin_state === 'measured' || r.admin_state === 'estimated';
    kv(card, '运行目录总占用（' + (STATE_NAMES[r.admin_state] || '未知') + '）',
      adminShown ? fmtBytes(r.admin_bytes) : null);
    if (r.disk && r.disk.state === 'measured') {
      kv(card, '磁盘空间使用率', fmtPct(r.disk.total_bytes > 0 ? 100 * (r.disk.total_bytes - r.disk.free_bytes) / r.disk.total_bytes : NaN));
      kv(card, 'inode 使用率', fmtPct(r.disk.inodes_total > 0 ? 100 * (r.disk.inodes_total - r.disk.inodes_free) / r.disk.inodes_total : NaN));
    } else {
      kv(card, '磁盘占用', '未知' + (r.disk && r.disk.reason ? '：' + r.disk.reason : ''));
    }
    if (r.consecutive_failures > 0) {
      kv(card, '连续回收失败', String(r.consecutive_failures) + (r.last_failure ? '：' + reasonText(r.last_failure) : ''));
    }
    if (r.last_reclaim_at !== undefined) {
      kv(card, '最近回收', r.last_reclaim_at ? fmtTime(r.last_reclaim_at) : '暂无回收时间');
    }
    if (r.freed_bytes !== undefined) {
      kv(card, '最近一轮释放量', r.freed_bytes === null ? '实际释放未知' : fmtBytes(r.freed_bytes));
    }
    if (r.truncated) kv(card, '条目清单', '已按上限截断，可能还有未列出的残留');
    var ws = r.workspaces || [];
    if (ws.length) {
      card.appendChild(el('div', '', '任务工作区'));
      ws.forEach(function (w) {
        var b = entryBytes(w);
        kv(card, w.label + (w.confirmed_dead ? '（确认失效残留）' : ''),
          (b ? b : '') + (b && w.bytes > 0 ? shareText(w.bytes, adminShown ? r.admin_bytes : 0) : '') + ' · ' + stateText(w) + entryRetention(w));
      });
    } else if (r.truncated || r.stale || (r.admin_state !== '' && r.admin_state !== 'measured')) {
      card.appendChild(el('div', 'emptyline',
        '任务工作区清单不完整（采集未知、过期或已截断），不能确认没有残留。'));
    } else {
      card.appendChild(el('div', 'emptyline', '当前没有任务工作区残留。'));
    }
    if (r.build_cache) {
      var bc = r.build_cache;
      var bcb = entryBytes(bc);
      // 仅显式 true 表示嵌套在运行目录之内，占比按运行目录列出；false 或
      // 缺省都表示独立于运行目录，占比按全局总量列出并明确分母，绝不显示
      // 占运行目录的误导百分比。
      var nested = bc.counted_in_admin === true;
      kv(card, '专用构建缓存' + (bc.label ? ' ' + bc.label : '') +
        '（' + (STATE_NAMES[bc.state] || '未知') + '）',
        (bcb ? bcb : '') +
        (bcb && bc.bytes > 0
          ? nested
            ? shareText(bc.bytes, adminShown ? r.admin_bytes : 0)
            : globalCacheShare(bc, r, d)
          : '') +
        (bc.reason ? ' · ' + reasonText(bc.reason) : '') +
        entryRetention(bc) +
        (nested ? '' : ' · 独立于运行目录'));
      var wsNested = ws.some(function (w) { return w.bytes > 0 && isMeasured(w); });
      if (nested && wsNested)
        card.appendChild(el('div', 'emptyline',
          '工作区与构建缓存位于运行目录之内，占比按运行目录分别列出，存在嵌套，不与总量重复累加。'));
    }
    var other = Array.isArray(r.other) ? r.other : [];
    if (other.length) {
      card.appendChild(el('div', '', '其他运行目录条目'));
      other.forEach(function (o) {
        var ob = entryBytes(o);
        kv(card, o.label,
          (ob ? ob : '') + ' · ' + stateText(o) + entryRetention(o));
      });
    }
    body.appendChild(card);
  }

  /* 清理预览与执行记录（#640）：预览批次与执行记录分开呈现，沿用同一
     CleanupEntry 字段；所有内容经 textContent。 */
  function cleanupEntryLine(e) {
    var action = e.action === 'reclaim' ? '可回收' : (e.action === 'compress' ? '压缩' : '保留');
    var line = (e.target || '(未命名)') + (e.kind ? ' · ' + e.kind : '') +
      ' · ' + action + (e.reason ? ' · ' + reasonText(e.reason) : '');
    if (e.path) line += ' · ' + e.path;
    if (e.eligible_at) line += ' · 可回收时间 ' + fmtTime(e.eligible_at);
    if (typeof e.estimated_bytes === 'number') line += ' · 预计可回收 ' + fmtBytes(e.estimated_bytes);
    if (typeof e.released_bytes === 'number' && e.released_bytes > 0) line += ' · 实际释放 ' + fmtBytes(e.released_bytes);
    if (e.failure) line += ' · 失败：' + e.failure;
    return line;
  }
  function cleanupBatchTitle(b) {
    var s = '批次 ' + (b.scope || '未知范围') +
      (b.owner ? ' · ' + b.owner : '') +
      (b.project ? ' · ' + b.project : '') +
      (b.issue ? ' #' + b.issue : '') +
      ' · ' + fmtTime(b.at);
    if (b.state) s += ' · 状态 ' + b.state;
    if (b.reconciled) s += ' · 已核对';
    return s;
  }
  function renderRetention(rt) {
    if (!rt || typeof rt !== 'object') return;
    var batches = Array.isArray(rt.batches) ? rt.batches : [];
    var runs = Array.isArray(rt.runs) ? rt.runs : [];
    var card = el('div', 'card');
    card.appendChild(el('h3', '', '清理预览（计划）'));
    if (!batches.length) {
      card.appendChild(el('div', 'emptyline', '尚无清理预览条目。'));
    } else {
      batches.forEach(function (b) {
        card.appendChild(el('div', '', cleanupBatchTitle(b)));
        if (typeof b.estimated_bytes === 'number') {
          card.appendChild(el('div', 'emptyline', '预计可回收合计 ' + fmtBytes(b.estimated_bytes)));
        }
        (Array.isArray(b.entries) ? b.entries : []).forEach(function (e) {
          card.appendChild(el('div', '', cleanupEntryLine(e)));
        });
        if (b.failure) card.appendChild(el('div', 'emptyline', '批次失败：' + b.failure));
      });
    }
    body.appendChild(card);
    var runCard = el('div', 'card');
    runCard.appendChild(el('h3', '', '清理执行记录（实际）'));
    if (!runs.length) {
      runCard.appendChild(el('div', 'emptyline', '尚无清理执行记录。'));
    } else {
      runs.forEach(function (b) {
        runCard.appendChild(el('div', '', cleanupBatchTitle(b)));
        var total = typeof b.released_bytes === 'number' ? fmtBytes(b.released_bytes) : '0 B';
        runCard.appendChild(el('div', 'emptyline', '实际释放合计 ' + total));
        (Array.isArray(b.entries) ? b.entries : []).forEach(function (e) {
          if (!e.failure && !(typeof e.released_bytes === 'number' && e.released_bytes > 0)) return;
          runCard.appendChild(el('div', '', cleanupEntryLine(e)));
        });
        if (b.failure) runCard.appendChild(el('div', 'emptyline', '执行失败：' + b.failure));
      });
    }
    body.appendChild(runCard);
  }

  function factLine(name, f) {
    var line = name + '：最近 ' + fmtTime(f.at) + (f.stale ? '（已过期）' : '');
    if (typeof f.freed_bytes === 'number') line += '，实际释放 ' + fmtBytes(f.freed_bytes);
    else line += '，实际释放未知';
    if (typeof f.reclaimable_bytes === 'number') line += '，预计可回收 ' + fmtBytes(f.reclaimable_bytes);
    else line += '，预计可回收未知';
    if (f.consecutive_failures > 0) line += '，连续失败 ' + f.consecutive_failures + ' 次';
    if (f.reason && f.reason !== 'ok') line += '，原因：' + reasonText(f.reason);
    return line;
  }
  function renderReclaim(title, facts) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', title));
    if (!facts || !Object.keys(facts).length) {
      card.appendChild(el('div', 'emptyline', '尚无回收事实记录：回收或维护尚未运行，或事实文件不可读。'));
      body.appendChild(card);
      return;
    }
    Object.keys(facts).sort().forEach(function (name) {
      card.appendChild(el('div', '', factLine(name, facts[name])));
    });
    body.appendChild(card);
  }
  /* deploy 是单条整安装事实（可为 null），不是映射。 */
  function renderDeploy(f) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', '部署回收（release-gc）'));
    if (!f) {
      card.appendChild(el('div', 'emptyline', '尚无回收事实记录：回收或维护尚未运行，或事实文件不可读。'));
    } else {
      card.appendChild(el('div', '', factLine('最近一轮', f)));
    }
    body.appendChild(card);
  }

  /* 趋势数值：未知/缺失显示“未知”，不伪造 0 或 0%。
     Server 的 trendPoint 数值是非指针 int64：unknown 状态会配实测 0。
     有 state 时状态优先：unknown/missing/excluded 一律未知；
     measured/estimated 显示实测值（0 是真实空值，照常展示）；
     无 state 的旧数据按原逻辑读数值。inode_state 缺省随 disk_state。 */
  function trendNum(v) { return typeof v === 'number' ? v : null; }
  function trendValue(v, state) {
    if (state !== undefined && state !== null && state !== '')
      return (state === 'measured' || state === 'estimated') ? trendNum(v) : null;
    return trendNum(v);
  }
  function fmtOrUnknown(v, f) { return v === null ? '未知' : f(v); }
  function trendTotal(p) {
    var st = p.total_state;
    if (st !== undefined && st !== null && st !== '' &&
        st !== 'measured' && st !== 'estimated') return null; // 不回退 admin_bytes
    var v = trendNum(p.total_bytes) !== null ? p.total_bytes : trendNum(p.admin_bytes);
    return v === undefined ? null : v;
  }

  /* 日历日按采集时间的原时区（ISO 偏移）划分，以 generated_at 的偏移为准，
     不随浏览器时区漂移导致首尾日期缺失。 */
  function isoOffsetMinutes(iso) {
    var m = /([+-])(\d{2}):?(\d{2})$/.exec(iso);
    return m ? (m[1] === '-' ? -1 : 1) * (+m[2] * 60 + +m[3]) : 0;
  }
  function serviceDayKey(iso, offMin) {
    var d = new Date(Date.parse(iso) + offMin * 60000);
    return d.getUTCFullYear() + '-' + (d.getUTCMonth() + 1) + '-' + d.getUTCDate();
  }

  /* 趋势按日历日：取最近 7 个日历日，每天展示当天最后一个有效样本；
     没有采样点的日期如实标注缺失，不伪造。 */
  function renderTrend(trend, generatedAt) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', '最近 7 天趋势（每日最后一个有效样本）'));
    if (!trend || !trend.length) {
      card.appendChild(el('div', 'emptyline', '历史趋势数据不足，按实际采集展示。'));
      body.appendChild(card);
      return;
    }
    var off = isoOffsetMinutes(generatedAt || trend[trend.length - 1].at);
    var byDay = {};
    trend.forEach(function (p) {
      if (isNaN(new Date(p.at).getTime())) return;
      var key = serviceDayKey(p.at, off);
      var cur = byDay[key];
      if (!cur || new Date(cur.at).getTime() <= new Date(p.at).getTime()) byDay[key] = p;
    });
    var endIso = generatedAt || trend[trend.length - 1].at;
    var end = new Date(Date.parse(endIso) + off * 60000);
    if (isNaN(end.getTime())) end = new Date(trend[trend.length - 1].at);
    var days = [];
    for (var i = 0; i < TREND_DAYS; i++) {
      var day = new Date(Date.UTC(end.getUTCFullYear(), end.getUTCMonth(), end.getUTCDate() - (TREND_DAYS - 1 - i)));
      days.push(day.getUTCFullYear() + '-' + (day.getUTCMonth() + 1) + '-' + day.getUTCDate());
    }
    var covered = 0;
    days.forEach(function (key) {
      var p = byDay[key];
      var label = new Date(key.split('-')[0], key.split('-')[1] - 1, key.split('-')[2]).toLocaleDateString();
      if (!p) {
        card.appendChild(el('div', 'emptyline', label + '：无采样（缺失）'));
        return;
      }
      covered++;
      var total = trendTotal(p);
      var cache = trendValue(p.build_cache_bytes, p.cache_state);
      var diskSt = p.disk_state !== undefined && p.disk_state !== null ? p.disk_state : '';
      var inodeSt = p.inode_state !== undefined && p.inode_state !== null ? p.inode_state : diskSt;
      kv(card, label,
        (total === null ? '总量：未知'
          : '总量' + (p.total_state === 'estimated' ? '（估算）' : '') + ' ' + fmtBytes(total)) +
        ' · 构建缓存 ' + fmtOrUnknown(cache, fmtBytes) +
        ' · 磁盘 ' + fmtOrUnknown(trendValue(p.disk_used_pct, diskSt), fmtPct) +
        ' · inode ' + fmtOrUnknown(trendValue(p.inode_used_pct, inodeSt), fmtPct));
    });
    kv(card, '覆盖天数', covered + '/' + TREND_DAYS + ' 天' + (covered < TREND_DAYS ? '（其余缺失）' : ''));
    body.appendChild(card);
  }

  function renderAlerts(alerts) {
    var card = el('div', 'card');
    card.appendChild(el('h3', '', '阈值告警'));
    if (!alerts.length) {
      card.appendChild(el('div', 'emptyline', '当前无告警。'));
    } else {
      // 告警是用户必须看见的内容：用可见的 alertline 样式，绝不用默认
      // display:none 的 banner 类承载。
      alerts.forEach(function (a) {
        card.appendChild(el('div', 'alertline',
          (ALERT_NAMES[a.kind] || a.kind) + ' — ' + alertLabel(a.label) +
          (a.detail ? '：' + alertDetail(a.detail) : '')));
      });
      card.appendChild(el('div', 'emptyline', '告警仅提示，不改变交付、并发、审批或队列判定。'));
    }
    body.appendChild(card);
  }

  function render(d) {
    body.textContent = '';
    var runners = Array.isArray(d.runners) ? d.runners : [];
    if (!runners.length) {
      body.appendChild(el('div', 'emptyline', '尚无 Runner 存储采集数据：采集数据每 10 分钟上报一次。'));
    }
    renderSummary(d);
    renderServer(d.server);
    runners.forEach(function (r) { renderRunner(r, d); });
    renderTrend(Array.isArray(d.trend) ? d.trend : [], d.generated_at);
    renderDeploy(d.deploy);
    renderRetention(d.retention);
    renderReclaim('Git 维护回收', d.git || {});
    renderAlerts(Array.isArray(d.alerts) ? d.alerts : []);
    (Array.isArray(d.notes) ? d.notes : []).forEach(function (n) {
      body.appendChild(el('div', 'emptyline', n));
    });
  }

  /* ---- 横幅与失败处理：文案固定，绝不携带响应原文 ---- */
  function setMeta(text) { CV.$('storage-meta').textContent = text; }
  function showError(msg) {
    CV.banner('storage-banner', 'error', msg);
    var bar = CV.$('storage-banner');
    bar.appendChild(document.createTextNode(' '));
    bar.appendChild(CV.actionButton('重试', '', function () { refresh(); }));
  }
  function fail(msg) {
    body.textContent = '';
    setMeta('未显示存储数据。');
    showError(msg);
  }

  /* ---- 生命周期：存储页可见才拉取，切走或隐藏立即停止 ---- */
  function running() { return tabOn && !document.hidden; }
  function schedule() {
    if (timer) clearTimeout(timer);
    timer = setTimeout(function () { timer = null; refresh(); }, REFRESH_MS);
  }
  function stop() {
    if (timer) { clearTimeout(timer); timer = null; }
    if (ctl) { ctl.abort(); ctl = null; }
    rev++; // 在途响应随之作废
  }

  function refresh() {
    if (!tabOn) return;
    if (timer) { clearTimeout(timer); timer = null; }
    if (ctl) ctl.abort();
    var t = ++rev;
    var c = new AbortController();
    ctl = c; // 每次刷新持有自己的控制器，旧超时定时器不会误伤新请求
    var timedOut = false;
    var to = setTimeout(function () { timedOut = true; c.abort(); }, TIMEOUT_MS);
    var done = function () {
      clearTimeout(to);
      if (ctl === c) ctl = null;
    };
    fetch('/api/storage', { method: 'GET', cache: 'no-store', credentials: 'same-origin', signal: c.signal })
      .then(function (res) {
        if (!res.ok) { // 非 2xx：直接给固定 HTTP 提示，不读响应体
          done();
          if (t !== rev || !running()) return;
          fail('存储视图加载失败（HTTP ' + res.status + '）。已清除旧画面，可点击重试。');
          return;
        }
        return res.json().then(function (d) {
          done();
          if (t !== rev || !running()) return; // 晚到、已切走或已隐藏：作废
          if (!validStorage(d)) fail('存储视图数据格式异常，已清除旧画面，可点击重试。');
          else {
            render(d);
            CV.clearBanner('storage-banner');
            setMeta('更新于 ' + new Date().toLocaleTimeString() + '，存储与回收每 30 秒自动刷新。');
          }
        }, function () { // 200 读取 body 失败：超时与解析异常分开说
          done();
          if (t !== rev || !running()) return;
          fail(timedOut ? '存储视图加载失败：响应超时。已清除旧画面，可点击重试。'
                        : '存储视图数据格式异常，已清除旧画面，可点击重试。');
        });
      }).catch(function () {
        done();
        if (t !== rev || !running()) return;
        fail(timedOut ? '存储视图加载失败：响应超时。已清除旧画面，可点击重试。'
                      : '存储视图加载失败（网络错误或超时）。已清除旧画面，可点击重试。');
      }).then(function () {
        if (t === rev && running()) schedule(); // 无论成败都续排下一次刷新
      });
  }

  function onVisibility() { if (tabOn) { running() ? refresh() : stop(); } }

  CV.setStorageActive = function (on) {
    if (!body) {
      body = CV.$('storage-body');
      CV.$('storage-refresh').addEventListener('click', function () { refresh(); });
      document.addEventListener('visibilitychange', onVisibility);
    }
    tabOn = !!on;
    if (tabOn) refresh();
    else stop();
  };
})();
