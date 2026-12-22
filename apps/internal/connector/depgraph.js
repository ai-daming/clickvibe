/* 工单依赖树（DAG）布局与只读渲染：基于 Server 权威 blocked_by（旧响应回退
   解析 detail / issue.dependencies）将开放工单排布为从左到右的依赖层级图，
   绘制平滑 Bézier 连线并支持悬停高亮上下游完整链路；无依赖关系的工单自然
   归入下方「独立工单」网格。所有节点仅经 DOM API 与 textContent 渲染。 */
(function () {
  var CV = window.CV = window.CV || {};
  var SVG_NS = 'http://www.w3.org/2000/svg';
  var cleanupFns = [];

  function itemKey(it) {
    return String(it.project || '') + '#' + String(it.issue && it.issue.id || '');
  }

  function idOrder(id) {
    var n = Number(id);
    return Number.isFinite(n) ? n : Number.MAX_SAFE_INTEGER;
  }

  function cmpNodes(a, b) {
    if (a.project !== b.project) return a.project < b.project ? -1 : 1;
    var na = idOrder(a.id), nb = idOrder(b.id);
    if (na !== nb) return na - nb;
    return a.id < b.id ? -1 : (a.id > b.id ? 1 : 0);
  }

  /* 从单个工单提取原始前置引用：优先 Server 权威 blocked_by；旧服务端响应
     未带该字段时，保守回退到 waiting for dependency 摘要与 issue.dependencies。 */
  function rawBlockers(it) {
    var out = [];
    if (Array.isArray(it.blocked_by) && it.blocked_by.length) {
      it.blocked_by.forEach(function (r) { if (r) out.push(String(r)); });
      return out;
    }
    if (it.issue && Array.isArray(it.issue.dependencies)) {
      it.issue.dependencies.forEach(function (r) { if (r) out.push(String(r)); });
    }
    var detail = String(it.detail || '');
    var m = detail.match(/waiting for dependency:\s*(.+)$/i);
    if (m && m[1]) {
      m[1].split(/[,\s]+/).forEach(function (tok) {
        tok = tok.replace(/[.;，。]+$/, '').trim();
        if (tok) out.push(tok);
      });
    }
    return out;
  }

  /* 将原始引用解析到当前开放工单集合中的目标键；无法唯一命中则视为外部依赖。 */
  function resolveRef(ref, itemProject, byKey, byId) {
    ref = String(ref || '').trim();
    if (!ref) return null;
    if (byKey[ref]) return ref;
    var hash = ref.indexOf('#');
    var prefix = hash >= 0 ? ref.slice(0, hash).trim() : '';
    var id = hash >= 0 ? ref.slice(hash + 1).trim() : ref;
    if (!id) return null;
    var same = itemProject + '#' + id;
    if (!prefix) return byKey[same] ? same : null;
    if (byKey[prefix + '#' + id]) return prefix + '#' + id;
    var tail = prefix.indexOf('/') >= 0 ? prefix.slice(prefix.lastIndexOf('/') + 1) : prefix;
    if (tail && byKey[tail + '#' + id]) return tail + '#' + id;
    if (byId[id] && byId[id].length === 1) return byId[id][0];
    return null;
  }

  /* 构建依赖图：返回按连通分量分层、最小化交叉后的组件列表与独立工单列表。 */
  function buildGraph(items) {
    var nodes = [];
    var byKey = {};
    var byId = {};
    (items || []).forEach(function (it, idx) {
      var key = itemKey(it);
      if (byKey[key]) return;
      var id = String(it.issue && it.issue.id || '');
      var node = {
        key: key,
        project: String(it.project || ''),
        id: id,
        index: idx,
        item: it,
        parents: [],
        children: [],
        externalDeps: []
      };
      nodes.push(node);
      byKey[key] = node;
      (byId[id] = byId[id] || []).push(key);
    });

    var edgeCount = 0;
    nodes.forEach(function (node) {
      var seenParent = {};
      rawBlockers(node.item).forEach(function (ref) {
        var targetKey = resolveRef(ref, node.project, byKey, byId);
        if (targetKey && targetKey !== node.key) {
          if (!seenParent[targetKey]) {
            seenParent[targetKey] = true;
            node.parents.push(targetKey);
            byKey[targetKey].children.push(node.key);
            edgeCount++;
          }
        } else if (ref && targetKey !== node.key) {
          node.externalDeps.push(ref);
        }
      });
    });

    var standalone = [];
    var connected = [];
    nodes.forEach(function (n) {
      if (n.parents.length || n.children.length) connected.push(n);
      else standalone.push(n);
    });

    // 弱连通分量切分
    var visited = {};
    var components = [];
    connected.forEach(function (start) {
      if (visited[start.key]) return;
      var comp = [];
      var q = [start];
      visited[start.key] = true;
      while (q.length) {
        var cur = q.shift();
        comp.push(cur);
        cur.parents.concat(cur.children).forEach(function (nk) {
          if (!visited[nk]) {
            visited[nk] = true;
            q.push(byKey[nk]);
          }
        });
      }
      components.push(layoutComponent(comp, byKey));
    });

    // 活跃或较大的依赖树优先展示
    components.sort(function (a, b) {
      if (a.hasUrgent !== b.hasUrgent) return a.hasUrgent ? -1 : 1;
      if (a.nodeCount !== b.nodeCount) return b.nodeCount - a.nodeCount;
      return cmpNodes(a.firstNode, b.firstNode);
    });

    return {
      hasEdges: edgeCount > 0,
      edgeCount: edgeCount,
      connectedCount: connected.length,
      components: components,
      standalone: standalone
    };
  }

  /* 单个连通分量：Kahn 拓扑最长路径分层（含环路安全兜底）+ 双向重心排序减交叉。 */
  function layoutComponent(compNodes, byKey) {
    var inComp = {};
    var indeg = {};
    compNodes.forEach(function (n) {
      inComp[n.key] = true;
      indeg[n.key] = n.parents.length;
    });

    var layer = {};
    var placed = {};
    var order = [];
    var ready = compNodes.filter(function (n) { return indeg[n.key] === 0; }).sort(cmpNodes);
    var backEdges = {};

    while (order.length < compNodes.length) {
      if (!ready.length) {
        // 存在环路：挑入度最小且编号最小的未放置节点安全破环
        var rem = compNodes.filter(function (n) { return !placed[n.key]; });
        rem.sort(function (a, b) {
          if (indeg[a.key] !== indeg[b.key]) return indeg[a.key] - indeg[b.key];
          return cmpNodes(a, b);
        });
        ready.push(rem[0]);
      }
      var cur = ready.shift();
      if (placed[cur.key]) continue;
      placed[cur.key] = true;
      order.push(cur);
      var lv = 0;
      cur.parents.forEach(function (pk) {
        if (placed[pk]) {
          if (layer[pk] + 1 > lv) lv = layer[pk] + 1;
        } else if (inComp[pk]) {
          backEdges[pk + '->' + cur.key] = true;
        }
      });
      layer[cur.key] = lv;
      cur.children.forEach(function (ck) {
        if (placed[ck]) {
          backEdges[cur.key + '->' + ck] = true;
          return;
        }
        indeg[ck]--;
        if (indeg[ck] <= 0) {
          ready.push(byKey[ck]);
          ready.sort(cmpNodes);
        }
      });
    }

    var maxLayer = 0;
    compNodes.forEach(function (n) { if (layer[n.key] > maxLayer) maxLayer = layer[n.key]; });
    var columns = [];
    for (var i = 0; i <= maxLayer; i++) columns.push([]);
    compNodes.forEach(function (n) {
      n.layer = layer[n.key];
      columns[n.layer].push(n);
    });
    columns.forEach(function (col) { col.sort(cmpNodes); });

    // 两轮重心法减少交叉：先按父节点均值排序，再按子节点均值微调
    var pos = {};
    function indexPos() {
      columns.forEach(function (col) {
        col.forEach(function (n, idx) { pos[n.key] = idx; });
      });
    }
    indexPos();
    for (var pass = 0; pass < 2; pass++) {
      for (var c = 1; c < columns.length; c++) {
        columns[c].sort(function (a, b) {
          var ba = barycenter(a.parents, pos);
          var bb = barycenter(b.parents, pos);
          if (ba !== bb) return ba - bb;
          return cmpNodes(a, b);
        });
        indexPos();
      }
      for (var c2 = columns.length - 2; c2 >= 0; c2--) {
        columns[c2].sort(function (a, b) {
          var ba = barycenter(a.children, pos);
          var bb = barycenter(b.children, pos);
          if (ba !== bb) return ba - bb;
          return cmpNodes(a, b);
        });
        indexPos();
      }
    }

    var edges = [];
    compNodes.forEach(function (n) {
      n.children.forEach(function (ck) {
        edges.push({
          from: n.key,
          to: ck,
          cycle: !!backEdges[n.key + '->' + ck]
        });
      });
    });

    var hasUrgent = compNodes.some(function (n) {
      return n.item.question_id || n.item.status === 'running' || n.item.status === 'approval';
    });

    return {
      columns: columns,
      edges: edges,
      nodeCount: compNodes.length,
      hasUrgent: hasUrgent,
      firstNode: columns[0] && columns[0][0] ? columns[0][0] : compNodes[0]
    };
  }

  function barycenter(keys, pos) {
    if (!keys.length) return Number.MAX_SAFE_INTEGER;
    var sum = 0, count = 0;
    keys.forEach(function (k) {
      if (pos[k] !== undefined) { sum += pos[k]; count++; }
    });
    return count ? sum / count : Number.MAX_SAFE_INTEGER;
  }

  /* 收集某个节点的全部上游祖先与下游后代集合，供悬停/聚焦链路高亮使用。 */
  function lineageOf(key, nodeMap) {
    var upNodes = {}, upEdges = {}, downNodes = {}, downEdges = {};
    var qUp = [key];
    while (qUp.length) {
      var cur = qUp.shift();
      var n = nodeMap[cur];
      if (!n) continue;
      n.parents.forEach(function (pk) {
        upEdges[pk + '->' + cur] = true;
        if (!upNodes[pk]) { upNodes[pk] = true; qUp.push(pk); }
      });
    }
    var qDown = [key];
    while (qDown.length) {
      var cur2 = qDown.shift();
      var n2 = nodeMap[cur2];
      if (!n2) continue;
      n2.children.forEach(function (ck) {
        downEdges[cur2 + '->' + ck] = true;
        if (!downNodes[ck]) { downNodes[ck] = true; qDown.push(ck); }
      });
    }
    return { upNodes: upNodes, upEdges: upEdges, downNodes: downNodes, downEdges: downEdges };
  }

  function clearListeners() {
    while (cleanupFns.length) {
      try { cleanupFns.pop()(); } catch (_) {}
    }
  }

  function svgEl(tag, attrs) {
    var el = document.createElementNS(SVG_NS, tag);
    if (attrs) {
      Object.keys(attrs).forEach(function (k) { el.setAttribute(k, String(attrs[k])); });
    }
    return el;
  }

  /* 创建标准工单卡片 DOM：与平铺列表复用同一信息结构，并附加状态色条与依赖计数。 */
  function makeCard(node, opts, inGraph) {
    var it = node.item;
    var status = it.question_id ? 'waiting' : (it.status || 'available');
    var card = document.createElement('div');
    card.className = 'item' + (inGraph ? ' dep-node status-' + status : '');
    if (opts.isSelected && opts.isSelected(it)) card.classList.add('is-selected');
    card.dataset.nodeKey = node.key;
    card.setAttribute('tabindex', '0');
    card.setAttribute('role', 'button');

    var head = document.createElement('div');
    head.className = 'row dep-head';
    it.badge = opts.statusBadge(it);
    head.appendChild(it.badge);
    var prj = document.createElement('span');
    prj.className = 'm';
    prj.textContent = it.project;
    head.appendChild(prj);

    if (inGraph && (node.parents.length || node.children.length)) {
      var counts = document.createElement('span');
      counts.className = 'dep-counts';
      var parts = [];
      if (node.parents.length) parts.push('↑' + node.parents.length);
      if (node.children.length) parts.push('↓' + node.children.length);
      counts.textContent = parts.join(' ');
      counts.title = (node.parents.length ? '前置依赖 ' + node.parents.length + ' 项' : '') +
        (node.parents.length && node.children.length ? ' · ' : '') +
        (node.children.length ? '阻塞后续 ' + node.children.length + ' 项' : '');
      head.appendChild(counts);
    }

    var title = document.createElement('div');
    title.className = 't';
    title.textContent = it.issue.title;

    var meta = document.createElement('div');
    meta.className = 'm';
    meta.textContent = '#' + it.issue.id + (it.pr && it.pr.branch ? ' · ' + it.pr.branch : '');

    card.appendChild(head);
    card.appendChild(title);
    card.appendChild(meta);

    var reason = opts.stallLine ? opts.stallLine(it) : '';
    if (reason) {
      var r = document.createElement('div');
      r.className = 'm reason';
      r.textContent = reason;
      card.appendChild(r);
    }

    card.addEventListener('click', function () {
      opts.onSelect(it, card);
    });
    card.addEventListener('keydown', function (ev) {
      if (ev.key === 'Enter' || ev.key === ' ') {
        ev.preventDefault();
        opts.onSelect(it, card);
      }
    });
    return card;
  }

  /* 计算单条连线路径：正常前向边走平滑水平 Bézier；跨列边与环回边做轻度弧线避让。 */
  function edgePath(x1, y1, x2, y2, span, cycle) {
    if (cycle) {
      var lift = Math.max(36, Math.abs(x1 - x2) * 0.25);
      var topY = Math.min(y1, y2) - lift;
      return 'M ' + x1 + ' ' + y1 + ' C ' + (x1 + 36) + ' ' + topY + ', ' + (x2 - 36) + ' ' + topY + ', ' + x2 + ' ' + y2;
    }
    var dx = Math.max(32, Math.abs(x2 - x1) * 0.48);
    if (span > 1 && Math.abs(y2 - y1) < 24) {
      var dip = 22;
      return 'M ' + x1 + ' ' + y1 + ' C ' + (x1 + dx) + ' ' + (y1 + dip) + ', ' + (x2 - dx) + ' ' + (y2 + dip) + ', ' + x2 + ' ' + y2;
    }
    return 'M ' + x1 + ' ' + y1 + ' C ' + (x1 + dx) + ' ' + y1 + ', ' + (x2 - dx) + ' ' + y2 + ', ' + x2 + ' ' + y2;
  }

  function renderFlat(container, items, opts) {
    container.className = 'grid';
    items.forEach(function (it, idx) {
      var node = { key: itemKey(it), project: String(it.project || ''), id: String(it.issue && it.issue.id || ''), index: idx, item: it, parents: [], children: [] };
      container.appendChild(makeCard(node, opts, false));
    });
  }

  /* 渲染主入口：mode === 'flat' 或图内无任何依赖边时退回标准平铺网格；否则渲染依赖树画布。 */
  function render(container, items, opts) {
    clearListeners();
    container.textContent = '';
    if (!items || !items.length) {
      container.className = 'grid';
      return { mode: 'flat', hasEdges: false };
    }
    var graph = buildGraph(items);
    if (opts.mode === 'flat' || !graph.hasEdges) {
      renderFlat(container, items, opts);
      return { mode: 'flat', hasEdges: graph.hasEdges };
    }

    container.className = 'dep-view';

    var nodeMap = {};
    graph.components.forEach(function (comp) {
      comp.columns.forEach(function (col) {
        col.forEach(function (n) { nodeMap[n.key] = n; });
      });
    });

    // 顶部概览与图例条
    var summary = document.createElement('div');
    summary.className = 'dep-summary';
    var summaryText = document.createElement('span');
    summaryText.className = 'dep-summary-text';
    summaryText.textContent = '依赖树 · ' + graph.connectedCount + ' 个关联工单 · ' + graph.edgeCount + ' 条依赖边' +
      (graph.standalone.length ? ' · ' + graph.standalone.length + ' 个独立工单' : '');
    summary.appendChild(summaryText);

    var hint = document.createElement('span');
    hint.className = 'dep-hint';
    hint.textContent = '从左到右：前置 → 后续 · 悬停高亮完整链路';
    summary.appendChild(hint);
    container.appendChild(summary);

    var canvas = document.createElement('div');
    canvas.className = 'dep-canvas';
    container.appendChild(canvas);

    var cardEls = {};
    var edgeEls = [];
    var stageDrawers = [];

    graph.components.forEach(function (comp, compIdx) {
      var stage = document.createElement('div');
      stage.className = 'dep-stage';
      if (compIdx > 0) stage.classList.add('dep-stage-sep');

      var svg = svgEl('svg', { class: 'dep-edges', 'aria-hidden': 'true' });
      var defs = svgEl('defs');
      var markerId = 'dep-arrow-' + compIdx;
      var markerUpId = 'dep-arrow-up-' + compIdx;
      var markerDownId = 'dep-arrow-down-' + compIdx;
      [
        { id: markerId, cls: 'dep-marker' },
        { id: markerUpId, cls: 'dep-marker is-upstream' },
        { id: markerDownId, cls: 'dep-marker is-downstream' }
      ].forEach(function (m) {
        var mk = svgEl('marker', {
          id: m.id, viewBox: '0 0 10 10', refX: '8', refY: '5',
          markerWidth: '6', markerHeight: '6', orient: 'auto-start-reverse'
        });
        mk.appendChild(svgEl('path', { d: 'M 0 1.5 L 9 5 L 0 8.5 z', class: m.cls }));
        defs.appendChild(mk);
      });
      svg.appendChild(defs);

      var edgeLayer = svgEl('g');
      svg.appendChild(edgeLayer);
      stage.appendChild(svg);

      var colsWrap = document.createElement('div');
      colsWrap.className = 'dep-cols';

      var logicalPos = {};
      comp.columns.forEach(function (col, cIdx) {
        var colEl = document.createElement('div');
        colEl.className = 'dep-col';
        col.forEach(function (node, rIdx) {
          var card = makeCard(node, opts, true);
          cardEls[node.key] = card;
          logicalPos[node.key] = { col: cIdx, row: rIdx };
          colEl.appendChild(card);
        });
        colsWrap.appendChild(colEl);
      });
      stage.appendChild(colsWrap);
      canvas.appendChild(stage);

      var compEdgeRecords = comp.edges.map(function (e) {
        var p = svgEl('path', {
          class: 'dep-edge' + (e.cycle ? ' is-cycle' : ''),
          'marker-end': 'url(#' + markerId + ')',
          'data-from': e.from,
          'data-to': e.to
        });
        edgeLayer.appendChild(p);
        var rec = { edge: e, el: p, markerDefault: markerId, markerUp: markerUpId, markerDown: markerDownId };
        edgeEls.push(rec);
        return rec;
      });

      function drawEdges() {
        var sr = stage.getBoundingClientRect ? stage.getBoundingClientRect() : null;
        var hasLayout = sr && sr.width > 0 && sr.height > 0;
        var maxX = hasLayout ? Math.ceil(stage.scrollWidth || sr.width) : comp.columns.length * 310;
        var maxY = hasLayout ? Math.ceil(stage.scrollHeight || sr.height) : 240;
        svg.setAttribute('width', String(maxX));
        svg.setAttribute('height', String(maxY));
        svg.setAttribute('viewBox', '0 0 ' + maxX + ' ' + maxY);

        compEdgeRecords.forEach(function (rec) {
          var fromEl = cardEls[rec.edge.from];
          var toEl = cardEls[rec.edge.to];
          if (!fromEl || !toEl) return;
          var x1, y1, x2, y2;
          if (hasLayout && fromEl.getBoundingClientRect && toEl.getBoundingClientRect) {
            var fr = fromEl.getBoundingClientRect();
            var tr = toEl.getBoundingClientRect();
            x1 = Math.round(fr.right - sr.left);
            y1 = Math.round(fr.top - sr.top + fr.height / 2);
            x2 = Math.round(tr.left - sr.left) - 2;
            y2 = Math.round(tr.top - sr.top + tr.height / 2);
          } else {
            var fp = logicalPos[rec.edge.from] || { col: 0, row: 0 };
            var tp = logicalPos[rec.edge.to] || { col: 1, row: 0 };
            x1 = fp.col * 308 + 252;
            y1 = fp.row * 124 + 54;
            x2 = tp.col * 308;
            y2 = tp.row * 124 + 54;
          }
          var span = Math.abs((nodeMap[rec.edge.to].layer || 0) - (nodeMap[rec.edge.from].layer || 0));
          rec.el.setAttribute('d', edgePath(x1, y1, x2, y2, span, rec.edge.cycle));
        });
      }

      stageDrawers.push(drawEdges);
    });

    // 悬停 / 键盘聚焦高亮完整上下游链路
    function applyHighlight(focusKey) {
      if (!focusKey) {
        Object.keys(cardEls).forEach(function (k) {
          cardEls[k].classList.remove('is-focus', 'is-upstream', 'is-downstream', 'is-dimmed');
        });
        edgeEls.forEach(function (rec) {
          rec.el.classList.remove('is-upstream', 'is-downstream', 'is-dimmed');
          rec.el.setAttribute('marker-end', 'url(#' + rec.markerDefault + ')');
        });
        return;
      }
      var lin = lineageOf(focusKey, nodeMap);
      Object.keys(cardEls).forEach(function (k) {
        var el = cardEls[k];
        el.classList.remove('is-focus', 'is-upstream', 'is-downstream', 'is-dimmed');
        if (k === focusKey) el.classList.add('is-focus');
        else if (lin.upNodes[k]) el.classList.add('is-upstream');
        else if (lin.downNodes[k]) el.classList.add('is-downstream');
        else el.classList.add('is-dimmed');
      });
      edgeEls.forEach(function (rec) {
        var ek = rec.edge.from + '->' + rec.edge.to;
        rec.el.classList.remove('is-upstream', 'is-downstream', 'is-dimmed');
        if (lin.upEdges[ek]) {
          rec.el.classList.add('is-upstream');
          rec.el.setAttribute('marker-end', 'url(#' + rec.markerUp + ')');
        } else if (lin.downEdges[ek]) {
          rec.el.classList.add('is-downstream');
          rec.el.setAttribute('marker-end', 'url(#' + rec.markerDown + ')');
        } else {
          rec.el.classList.add('is-dimmed');
          rec.el.setAttribute('marker-end', 'url(#' + rec.markerDefault + ')');
        }
      });
    }

    Object.keys(cardEls).forEach(function (k) {
      var el = cardEls[k];
      el.addEventListener('mouseenter', function () { applyHighlight(k); });
      el.addEventListener('mouseleave', function () { applyHighlight(null); });
      el.addEventListener('focus', function () { applyHighlight(k); });
      el.addEventListener('blur', function () { applyHighlight(null); });
    });

    function redrawAll() { stageDrawers.forEach(function (fn) { fn(); }); }
    redrawAll();
    if (typeof window.requestAnimationFrame === 'function') {
      window.requestAnimationFrame(redrawAll);
    }
    if (typeof window.ResizeObserver === 'function') {
      var ro = new window.ResizeObserver(redrawAll);
      ro.observe(canvas);
      cleanupFns.push(function () { ro.disconnect(); });
    } else if (typeof window.addEventListener === 'function') {
      window.addEventListener('resize', redrawAll);
      cleanupFns.push(function () { window.removeEventListener('resize', redrawAll); });
    }

    // 独立工单区（无依赖关系的开放工单）
    if (graph.standalone.length) {
      var sec = document.createElement('div');
      sec.className = 'dep-standalone';
      var heading = document.createElement('div');
      heading.className = 'dep-standalone-title';
      heading.textContent = '独立工单（' + graph.standalone.length + '）';
      sec.appendChild(heading);
      var grid = document.createElement('div');
      grid.className = 'grid';
      graph.standalone.forEach(function (node) {
        grid.appendChild(makeCard(node, opts, false));
      });
      sec.appendChild(grid);
      container.appendChild(sec);
    }

    return { mode: 'tree', hasEdges: true, graph: graph };
  }

  CV.depgraph = {
    buildGraph: buildGraph,
    render: render
  };
})();
