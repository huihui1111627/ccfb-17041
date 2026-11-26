/* 集群磁盘压力模拟台前端：原生 JS + Canvas，无外部依赖。 */
let DATA = null;
const COLORS = { layer:'#5b8cff', logs:'#4fd6e6', tmp:'#ffab40', images:'#3ddc97', exited:'#b18cff' };
const NAMES = { layer:'可写层', logs:'日志', tmp:'临时目录', images:'镜像', exited:'退出容器残留' };
const SOFT = 0.85, HARD = 0.95;
const TICK_SECS = 10;

const $ = s => document.querySelector(s);
const $$ = s => Array.from(document.querySelectorAll(s));
const mb = v => (v/1024).toFixed(1) + 'GB';
const mbs = v => Math.round(v) + 'MB';
const ts = t => {
  if (t === null || t === undefined || Number.isNaN(t) || t < 0) return '—';
  const secs = t * TICK_SECS;
  return `${Math.floor(secs/60)}分${secs%60}秒`;
};
const pct = v => v.toFixed(1) + '%';
const esc = s => String(s??'').replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));

const EV_META = {
  'soft-evict': ['soft','软驱逐'], 'hard-evict': ['hard','硬驱逐'], 'limit-evict': ['limit','limit驱逐'],
  'gc-image': ['gc','镜像GC'], 'gc-exited': ['gc','容器GC'], 'reschedule': ['gc','重调度'],
  'soft-enter': ['soft','进入软压力'], 'hard-enter': ['hard','进入硬压力'], 'image-pull': ['gc','拉取镜像'],
};
const evTag = t => {
  const m = EV_META[t] || ['gc', t];
  return `<span class="tag ev-${m[0]}">${m[1]}</span>`;
};

fetch('/api/data').then(r => r.json()).then(d => { DATA = d; init(); });

function headerMeta() {
	const r0 = DATA.results[0];
	const ticks = r0.nodeSnapshots[r0.nodeStats[0].name].length
		? Math.max(...Object.values(r0.nodeSnapshots).flat().map(s => s.tick)) + 1 : 0;
	$('#hdr-meta').textContent =
		`${DATA.results[0].nodeCount} 节点 · ${DATA.q2.length} 画像 · ${DATA.results[0].totalPods} 容器 · ` +
		`${ticks} tick（${Math.round(ticks*DATA.tickSecs/60)} 分钟，1 tick=${DATA.tickSecs}s）· ` +
		`节点磁盘 ${mb(DATA.capacityMb)} · 软阈值 ${DATA.softPct}%/硬阈值 ${DATA.hardPct}%`;
}

function init() {
  fillScenarioSelects();
  $$('.tab').forEach(tab => tab.onclick = () => {
    location.hash = tab.dataset.view;
  });
  ['cluster-sc','node-sc','q1-sc','q3-sc','ev-sc'].forEach(id => $('#'+id).onchange = () => {
    if (id === 'cluster-sc') renderCluster();
    if (id === 'node-sc') { fillNodeSelect(); renderNodeView(); }
    if (id === 'q1-sc') renderQ1();
    if (id === 'q3-sc') renderQ3();
    if (id === 'ev-sc') { fillEventNodeSelect(); renderEvents(); }
  });
  $('#node-sel').onchange = renderNodeView;
  $('#node-prev').onclick = () => stepNode(-1);
  $('#node-next').onclick = () => stepNode(1);
  $('#ev-type').onchange = renderEvents;
  $('#ev-node').onchange = renderEvents;
  headerMeta();
  renderCluster(); renderQ2(); renderQ4Table();
  // 支持 #view/scenario/node 形式的深链接，方便直接定位视图与节点
  applyHash();
  window.addEventListener('hashchange', applyHash);
}

function switchView(name) {
  $$('.tab').forEach(t => t.classList.toggle('active', t.dataset.view === name));
  $$('.view').forEach(v => v.classList.toggle('active', v.id === 'view-' + name));
  // 视图从 display:none 切出后，canvas 的 clientWidth 在下一帧才有效；强制同步重排
  const panel = $('#view-' + name);
  if (panel) void panel.offsetWidth;
  if (name === 'cluster') renderCluster();
  if (name === 'node') renderNodeView();
  if (name === 'q4') renderQ4Chart();
}

function applyHash() {
  const parts = decodeURIComponent(location.hash || '').replace(/^#/, '').split('/');
  const view = parts[0] || 'cluster';
  if (!document.getElementById('view-' + view)) return;
  switchView(view);
  if (parts[1] && $('#' + view + '-sc')) $('#' + view + '-sc').value = parts[1];
  if (view === 'cluster') renderCluster();
  if (view === 'node') {
    if (parts[1]) $('#node-sc').value = parts[1];
    fillNodeSelect();
    if (parts[2] && r0_hasNode(parts[1], parts[2])) $('#node-sel').value = parts[2];
    if (!$('#node-sel').value) $('#node-sel').selectedIndex = 0;
    renderNodeView();
  }
  if (view === 'q1') renderQ1();
  if (view === 'q3') renderQ3();
  if (view === 'events') { fillEventNodeSelect(); renderEvents(); }
}

function results() { const m = {}; DATA.results.forEach(r => m[r.id] = r); return m; }
function byID(id) { return results()[id]; }

function fillScenarioSelects() {
  ['cluster-sc','node-sc','q1-sc','q3-sc','ev-sc'].forEach(id => {
    const sel = $('#'+id);
    sel.innerHTML = DATA.results.map(r => `<option value="${r.id}">${esc(r.name)}</option>`).join('');
  });
  $('#cluster-sc').value = 'S0'; $('#node-sc').value = 'S0';
  $('#q1-sc').value = 'S0'; $('#q3-sc').value = 'S0'; $('#ev-sc').value = 'S0';
}

function fillNodeSelect() {
  const r = byID($('#node-sc').value);
  if (!r) return;
  const cur = $('#node-sel').value;
  $('#node-sel').innerHTML = r.nodeStats.map(n => `<option>${n.name}</option>`).join('');
  if (r.nodeStats.some(n => n.name === cur)) $('#node-sel').value = cur;
}
function r0_hasNode(scenario, node) {
  const r = byID(scenario);
  return !!r && r.nodeStats.some(n => n.name === node);
}
function stepNode(d) {
  const sel = $('#node-sel');
  sel.selectedIndex = (sel.selectedIndex + d + sel.options.length) % sel.options.length;
  renderNodeView();
}

/* ---------- 通用 Canvas 工具 ---------- */
function prepareCanvas(cv) {
  const dpr = window.devicePixelRatio || 1;
  // 元素隐藏（display:none 的视图）时 clientWidth 为 0：沿 DOM 向上找可见祖先，并兜底 1200
  let w = cv.clientWidth;
  if (!w) {
    let el = cv.parentElement;
    while (el && !el.clientWidth) el = el.parentElement;
    w = el ? el.clientWidth : 1200;
  }
  const h = cv.height;
  cv.width = w * dpr; cv.height = h * dpr;
  const ctx = cv.getContext('2d');
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, w, h);
  return { ctx, w, h };
}
function tip(html, e) {
  const t = $('#tooltip');
  t.innerHTML = html; t.style.display = 'block';
  t.style.left = Math.min(e.clientX + 14, window.innerWidth - 320) + 'px';
  t.style.top = (e.clientY + 14) + 'px';
}
function hideTip() { $('#tooltip').style.display = 'none'; }

/* 画堆叠面积图：series = [{key,color,name,points[]}], points 与 ticks 数组对齐（降采样后的稀疏 tick） */
function stackedChart(cv, series, opts) {
  const { ctx, w, h } = prepareCanvas(cv);
  const padL = 64, padR = 16, padT = 14, padB = 34;
  const cw = w - padL - padR, ch = h - padT - padB;
  const n = opts.ticks;              // 模拟总 tick 数
  const len = series[0].points.length; // 降采样后的点数
  const tickAt = opts.tickAt;        // 每个点对应的真实 tick
  const cap = opts.capMB;
  const yMax = opts.yMax || cap;
  const X = i => padL + (n <= 1 ? 0 : tickAt(i) / (n - 1) * cw);
  const Y = v => padT + ch - v / yMax * ch;

  // 网格 + Y 轴
  ctx.strokeStyle = '#2a3550'; ctx.fillStyle = '#8595b5'; ctx.font = '10px sans-serif';
  ctx.lineWidth = 1;
  for (let g = 0; g <= 4; g++) {
    const v = yMax * g / 4, y = Y(v);
    ctx.beginPath(); ctx.moveTo(padL, y); ctx.lineTo(w - padR, y); ctx.stroke();
    ctx.fillText((v/1024).toFixed(0)+'GB', 8, y + 3);
  }
  // X 轴时间
  for (let g = 0; g <= 5; g++) {
    const i = Math.round((len - 1) * g / 5), x = X(i);
    ctx.fillText(ts(tickAt(i)), x - 16, h - 12);
  }

  // 堆叠区域（数组长度是降采样点数 len，X 坐标通过 tickAt 映射到全量时间轴）
  const acc = new Array(len).fill(0);
  for (const s of series) {
    ctx.beginPath();
    ctx.moveTo(X(0), Y(acc[0]));
    for (let i = 0; i < len; i++) ctx.lineTo(X(i), Y(acc[i] + s.points[i]));
    for (let i = len - 1; i >= 0; i--) ctx.lineTo(X(i), Y(acc[i]));
    ctx.closePath();
    ctx.fillStyle = s.color + 'cc'; ctx.fill();
    for (let i = 0; i < len; i++) acc[i] += s.points[i];
  }
  // 总量线
  ctx.beginPath();
  for (let i = 0; i < len; i++) { i ? ctx.lineTo(X(i), Y(acc[i])) : ctx.moveTo(X(i), Y(acc[i])); }
  ctx.strokeStyle = '#e8eeff'; ctx.lineWidth = 1.4; ctx.stroke();

  // 阈值线
  const softY = Y(cap * (opts.softPct/100)), hardY = Y(cap * (opts.hardPct/100));
  ctx.setLineDash([7, 5]);
  ctx.strokeStyle = '#ff5d6c'; ctx.beginPath(); ctx.moveTo(padL, softY); ctx.lineTo(w-padR, softY); ctx.stroke();
  ctx.strokeStyle = '#ff2d40'; ctx.beginPath(); ctx.moveTo(padL, hardY); ctx.lineTo(w-padR, hardY); ctx.stroke();
  ctx.setLineDash([]);
  ctx.fillStyle = '#ff5d6c'; ctx.fillText(`软阈值 ${opts.softPct}%`, w - padR - 90, softY - 4);
  ctx.fillStyle = '#ff2d40'; ctx.fillText(`硬阈值 ${opts.hardPct}%`, w - padR - 90, hardY - 4);

  // 事件标记（按真实 tick 定位，与稀疏采样无关）
  const marks = opts.marks || [];
  const Xtick = t => padL + (n <= 1 ? 0 : t / (n - 1) * cw);
  marks.forEach(m => {
    const x = Xtick(m.tick);
    ctx.strokeStyle = m.color; ctx.lineWidth = 1.5;
    ctx.beginPath(); ctx.moveTo(x, padT); ctx.lineTo(x, padT + ch); ctx.stroke();
    ctx.fillStyle = m.color;
    ctx.beginPath();
    const sym = m.type === 'reschedule' ? '◆' : '▼';
    ctx.font = '11px sans-serif';
    ctx.fillText(sym, x - 4, padT + 11);
  });

  // hover
  cv.onmousemove = e => {
    const rect = cv.getBoundingClientRect();
    const mx = e.clientX - rect.left;
    if (mx < padL || mx > w - padR) { hideTip(); return; }
    const frac = (mx - padL) / cw;
    const wantTick = Math.round(frac * (n - 1));
    // 找离 wantTick 最近的采样点
    let bi = 0, bd = Infinity;
    for (let i = 0; i < len; i++) {
      const dd = Math.abs(tickAt(i) - wantTick);
      if (dd < bd) { bd = dd; bi = i; }
    }
    const i = bi;
    let rows = series.map(s => `<tr><td><i style="background:${s.color};width:9px;height:9px;display:inline-block;border-radius:2px;margin-right:5px"></i>${s.name}</td><td style="text-align:right">${mb(s.points[i])}</td></tr>`).join('');
    const atMarks = marks.filter(m => m.tick === tickAt(i));
    tip(`<b>tick ${tickAt(i)} · ${ts(tickAt(i))}</b><br>总占用 <b>${mb(acc[i])}</b>（${(acc[i]/cap*100).toFixed(1)}%）
      <table style="margin-top:6px">${rows}</table>
      ${atMarks.length ? '<div style="margin-top:6px;color:#ffab40">'+atMarks.map(m=>esc(m.label)).join('<br>')+'</div>' : ''}`, e);
  };
  cv.onmouseleave = hideTip;
}

/* ---------- 集群总览 ---------- */
function renderCluster() {
  const r = byID($('#cluster-sc').value);
  $('#cluster-desc').textContent = r.description;
  const cards = [
    ['总驱逐次数', r.evictions, r.evictions ? 'red' : 'green'],
    ['核心服务被驱逐', r.coreEvictions, r.coreEvictions ? 'red' : 'green'],
    ['limit 直接驱逐', r.limitKills, 'orange'],
    ['进入压力节点', r.nodesInPressure, r.nodesInPressure ? 'orange' : 'green'],
    ['节点峰值占用', pct(r.maxNodeUsedPct), r.maxNodeUsedPct >= 85 ? 'red' : ''],
    ['集群稳定耗时', r.stableTick < 0 ? '未稳定' : ts(r.stableTick), r.stableTick < 0 ? 'red' : 'green'],
    ['镜像GC次数', r.gcImageEvents, ''], ['容器GC次数', r.gcExitedEvents, ''],
  ];
  $('#cluster-cards').innerHTML = cards.map(([k,v,c]) =>
    `<div class="card"><div class="k">${k}</div><div class="v ${c}">${v}</div></div>`).join('');

  // 节点卡片
  $('#node-grid').innerHTML = r.nodeStats.map(n => {
    const c = n.maxUsedPct >= 95 ? 'var(--red)' : n.maxUsedPct >= 85 ? 'var(--orange)' : 'var(--green)';
    return `<div class="nodecard" data-node="${n.name}">
      <div class="nm"><span>${n.name}</span><span style="color:${c}">${pct(n.maxUsedPct)}</span></div>
      <div class="muted" style="font-size:11px">驱逐 ${n.evictions} 次 · 压力 ${n.pressureTicks} tick
      ${n.softFirstTick>=0 ? '· 软@'+n.softFirstTick : ''}${n.hardFirstTick>=0 ? ' · 硬@'+n.hardFirstTick : ''}</div>
    </div>`;
  }).join('');
  $$('#node-grid .nodecard').forEach(c => c.onclick = () => {
    $$('.tab').find(t => t.dataset.view === 'node').click();
    $('#node-sc').value = r.id; fillNodeSelect();
    $('#node-sel').value = c.dataset.node; renderNodeView();
  });

  // 各节点峰值时刻的来源堆叠柱状图
  const cv = $('#cluster-canvas');
  const { ctx, w, h } = prepareCanvas(cv);
  const padL = 60, padB = 60, padT = 16;
  const keys = ['layer','logs','tmp','images','exited'];
  const bars = r.nodeStats.map(ns => {
    const sn = r.nodeSnapshots[ns.name];
    let peak = sn[0], pi = 0;
    sn.forEach((s,i) => { if (s.used > peak.used) { peak = s; pi = i; } });
    return { name: ns.name, s: peak, pi };
  });
  const yMax = DATA.capacityMb;
  const bw = (w - padL - 20) / bars.length * 0.62;
  const gap = (w - padL - 20) / bars.length;
  const Y = v => h - padB - v / yMax * (h - padT - padB);
  ctx.strokeStyle = '#2a3550'; ctx.fillStyle = '#8595b5'; ctx.font = '10px sans-serif';
  for (let g = 0; g <= 4; g++) {
    const v = yMax*g/4, y = Y(v);
    ctx.beginPath(); ctx.moveTo(padL, y); ctx.lineTo(w-10, y); ctx.stroke();
    ctx.fillText((v/1024).toFixed(0)+'GB', 8, y+3);
  }
  const softY = Y(yMax*DATA.softPct/100);
  ctx.setLineDash([6,4]); ctx.strokeStyle='#ff5d6c';
  ctx.beginPath(); ctx.moveTo(padL, softY); ctx.lineTo(w-10, softY); ctx.stroke(); ctx.setLineDash([]);
  bars.forEach((b, idx) => {
    const x = padL + idx*gap + (gap-bw)/2;
    let acc = 0;
    keys.forEach(k => {
      ctx.fillStyle = COLORS[k];
      const y0 = Y(acc), y1 = Y(acc + b.s[k]);
      ctx.fillRect(x, y1, bw, y0 - y1);
      acc += b.s[k];
    });
    ctx.save(); ctx.translate(x + bw/2, h - padB + 8); ctx.rotate(-Math.PI/5);
    ctx.fillStyle = '#8595b5'; ctx.fillText(b.name, 0, 0); ctx.restore();
  });
  $('#cluster-legend').innerHTML = keys.map(k =>
    `<span><i style="background:${COLORS[k]}"></i>${NAMES[k]}</span>`).join('') +
    `<span><i style="background:#ff5d6c"></i>软阈值</span>`;
  cv.onmousemove = e => {
    const rect = cv.getBoundingClientRect();
    const idx = Math.floor((e.clientX - rect.left - padL) / gap);
    if (idx < 0 || idx >= bars.length) return hideTip();
    const b = bars[idx];
    tip(`<b>${b.name} @ tick ${b.pi}（${ts(b.pi)}）峰值</b><table>` +
      keys.map(k => `<tr><td><i style="background:${COLORS[k]};width:9px;height:9px;display:inline-block;border-radius:2px;margin-right:5px"></i>${NAMES[k]}</td><td style="text-align:right">${mb(b.s[k])}</td></tr>`).join('')
      + `<tr><td><b>合计</b></td><td style="text-align:right"><b>${mb(b.s.used)}</b></td></tr></table>`, e);
  };
  cv.onmouseleave = hideTip;
}

/* ---------- 节点视图 ---------- */
function renderNodeView() {
  if (!$('#node-sel').options.length) fillNodeSelect();
  const r = byID($('#node-sc').value);
  if (!r || !r.nodeStats.length) return;
  const nodeName = $('#node-sel').value || r.nodeStats[0].name;
  const sn = r.nodeSnapshots[nodeName];
  if (!sn || !sn.length) return;
  const cap = DATA.capacityMb;
  $('#node-title').textContent = `${r.name} / ${nodeName}（容量 ${mb(cap)}）`;
  const n = sn.length;
  const marks = r.events.filter(e => e.node === nodeName &&
    ['soft-evict','hard-evict','limit-evict','gc-image','gc-exited'].includes(e.type))
    .map(e => ({ tick: e.tick, type: e.type, color:
      e.type === 'hard-evict' ? '#ff2d40' : e.type === 'soft-evict' ? '#ffab40'
      : e.type === 'limit-evict' ? '#b18cff' : '#4fd6e6',
      label: `${EV_META[e.type][1]} ${e.profileId||''} ${mbs(e.amountMb)}` }));
  const series = ['layer','logs','tmp','images','exited'].map(k =>
    ({ key:k, name:NAMES[k], color:COLORS[k], points: sn.map(s => s[k]) }));
  // ticks 传模拟总 tick 数（不是采样点数），X 轴按每个快照的真实 tick 归一化
  const totalTicks = sn[sn.length-1].tick + 1;
  stackedChart($('#node-canvas'), series, {
    ticks: totalTicks, capMB: cap, softPct: r.id === 'S4' ? 75 : DATA.softPct,
    hardPct: DATA.hardPct, marks, tickAt: i => sn[i].tick,
  });
  const evs = r.events.filter(e => e.node === nodeName);
  $('#node-events').innerHTML = evs.length ? evs.map(evLine).join('') : '<div class="muted">该节点无事件</div>';
}

function evLine(e) {
  const cls = (EV_META[e.type]||['gc'])[0];
  return `<div class="evline ${cls}">
    <span class="t">tick ${e.tick} · ${ts(e.tick)}</span> ${evTag(e.type)}
    <b>${esc(e.profileId || '')}</b>${e.toNode ? ` → 重建于 <b>${e.toNode}</b>` : ''}
    ${e.amountMb ? ` · ${mbs(e.amountMb)}` : ''}
    <div class="muted" style="margin-top:3px">${esc(e.reason)}</div></div>`;
}

/* ---------- Q1 ---------- */
function renderQ1() {
  const r = byID($('#q1-sc').value);
  const total = r.matches.length;
  $('#q1-cards').innerHTML = [
    ['压力相关事件总数', total, ''],
    ['预测命中（±5tick）', r.matchedOk, 'green'],
    ['命中率', total ? pct(r.matchedOk/total*100) : '100%', r.matchedOk === total ? 'green' : 'orange'],
  ].map(([k,v,c]) => `<div class="card"><div class="k">${k}</div><div class="v ${c}">${v}</div></div>`).join('');

  $('#q1-pred-table').querySelector('tbody').innerHTML = r.pressurePred.map(p => `
    <tr><td><b>${p.node}</b></td>
    <td>${p.softTick>=0 ? p.softTick+' ('+ts(p.softTick)+')' : '不会触及'}</td>
    <td>${p.hardTick>=0 ? p.hardTick+' ('+ts(p.hardTick)+')' : '不会触及'}</td>
    <td>${p.firstAction==='evict' ? '驱逐' : p.firstAction==='gc-image' ? '镜像GC' : p.firstAction}</td>
    <td>${esc(p.firstVictim || '—')}</td>
    <td class="wrap">${esc(p.reason)}</td></tr>`).join('');

  $('#q1-match-table').querySelector('tbody').innerHTML = r.matches.map(m => `
    <tr><td>${m.index}</td><td>${m.tick}<div class="muted">${ts(m.tick)}</div></td>
    <td>${m.node}</td><td>${evTag(m.type)}</td><td>${esc(m.profileId||'')}</td>
    <td>${m.predTick || '—'}</td><td>${m.tickDelta || 0}</td>
    <td><span class="tag ${m.matched?'ok':'bad'}">${m.matched?'命中':'偏差'}</span></td>
    <td class="wrap">${esc(m.note)}</td></tr>`).join('');
}

/* ---------- Q2 ---------- */
function renderQ2() {
  const s0 = byID('S0');
  const firstEv = s0.events.find(e => e.type === 'soft-evict' || e.type === 'hard-evict');
  const culprit = s0.evictByProfile['batch-burst'] || 0;
  $('#q2-explain').html = '';
  $('#q2-explain').innerHTML = `
    <p><b>事故链：</b>批处理容器 <code>batch-burst</code> 在 tick 360 进入突发窗口，每 tick 写可写层 250MB + 临时目录 130MB（突发期单容器累计约 95GB），
    但它申请过 CPU/内存资源，QoS 是 <span class="tag q1">Burstable</span>；节点上同时跑着没设任何请求的
    <span class="tag q0">BestEffort</span> 服务（config-agent、readonly-catalog，以及部署时漏配请求的核心鉴权 core-auth）。</p>
    <p><b>驱逐规则第一关键字是 QoS 而不是写盘量：</b>kubelet 风格的排序先按 BestEffort → Burstable → Guaranteed 分层，
    层内才看"实际用量超出 request 的比例"。BestEffort 容器无论多安静、哪怕是核心服务，都排在最前；
    而 batch-burst 作为 Burstable，必须等节点上所有 BestEffort 容器被清完才会轮到。
    它没有声明存储 request，层内因子按 +Inf 处理，所以在 Burstable 内部仍然最先——但这救不了排在它前面的安静服务。</p>
    <p><b>本场景实测：</b>第一次软驱逐发生在 <b>tick ${firstEv ? firstEv.tick : '—'}（${firstEv ? ts(firstEv.tick) : '—'}）的 ${firstEv ? firstEv.node : '—'}</b>，
    被赶走的是 <b>${firstEv ? firstEv.profileId : '—'}</b> 而不是 batch-burst；基线全程 batch-burst 被驱逐 ${culprit} 次，
    核心服务被驱逐 <b style="color:var(--red)">${s0.coreEvictions}</b> 次（core-auth 因漏配请求沦为 BestEffort 而被殃及）。
    补上存储请求的 S1/S5 场景中，核心服务被驱逐次数归零。</p>
    <p><b>修法：</b>给所有容器显式声明 ephemeral-storage request（把"无请求因子+Inf"变成可计算因子），并给写盘大户设置 limit ——
    超限容器由 limit 机制<b>立即驱逐、不经过节点压力、不享受宽限期</b>，直接在源头掐断，见下表。</p>`;
  const qosTag = q => {
    const c = q === 'BestEffort' ? 'q0' : q === 'Burstable' ? 'q1' : 'q2';
    return `<span class="tag ${c}">${q}</span>`;
  };
  $('#q2-table').querySelector('tbody').innerHTML = DATA.q2.map(r => `
    <tr><td><b>${esc(r.profileId)}</b><div class="muted">${esc(r.name)}</div></td>
    <td><span class="tag ${r.tier}">${r.tier}</span></td>
    <td>${r.oldRequest ? mbs(r.oldRequest) : '未设置'}</td>
    <td>${r.oldLimit ? mbs(r.oldLimit) : '未设置'}</td>
    <td>${qosTag(r.oldQos)}</td>
    <td>${mbs(r.observedPeak)}</td>
    <td><b>${mbs(r.newRequest)}</b></td>
    <td><b>${mbs(r.newLimit)}</b></td>
    <td>${qosTag(r.newQos)}</td>
    <td class="wrap">${esc(r.why)}</td></tr>`).join('');
}

/* ---------- Q3 ---------- */
function renderQ3() {
  const r = byID($('#q3-sc').value);
  const sp = r.spread;
  if (!sp) { $('#q3-summary').textContent = '该场景无传播数据'; return; }
  $('#q3-summary').innerHTML = `
    <div class="cards" style="margin-bottom:12px">
      <div class="card"><div class="k">被感染节点数</div><div class="v ${sp.infectedNodes.length?'orange':'green'}">${sp.infectedNodes.length}</div></div>
      <div class="card"><div class="k">首节点→次节点</div><div class="v">${sp.firstToSecondSecs ? ts(sp.firstToSecondTicks) : '—'}</div></div>
      <div class="card"><div class="k">集群稳定时刻</div><div class="v ${sp.stableTick<0?'red':'green'}">${sp.stableTick<0?'未稳定':ts(sp.stableTick)}</div></div>
      <div class="card"><div class="k">迁移次数</div><div class="v">${sp.hopEvents.length}</div></div>
    </div>
    <p class="muted">${esc(sp.explanation)}</p>
    <p class="muted">注：重建延迟固定 3 tick（30 秒）；新节点从基线写到软阈值的时间 ≈ (阈值−当前占用) ÷ 大户每 tick 写盘量，
    因此基线配置下每轮传播约几十分钟；带 limit 的场景中大户在新节点超限即被再次拦截，传播链在源头终止。</p>`;
  $('#q3-table').querySelector('tbody').innerHTML = sp.infectedNodes.length ? sp.infectedNodes.map(x => `
    <tr><td>${esc(x.burstPodUid)}</td><td><b>${x.node}</b></td>
    <td>${x.arrivalTick}</td><td>${ts(x.arrivalTick)}</td>
    <td>${x.pressureTick>=0 ? x.pressureTick+' ('+ts(x.pressureTick)+')' : '未进入压力'}</td>
    <td>${x.evictTick>=0 ? x.evictTick+' ('+ts(x.evictTick)+')' : '未再被驱逐'}</td></tr>`).join('')
    : '<tr><td colspan="6" class="muted">该场景下写盘大户未发生跨节点迁移（改法生效）</td></tr>';
  $('#q3-hops').innerHTML = sp.hopEvents.length ? sp.hopEvents.map(evLine).join('')
    : '<div class="muted">无迁移事件 —— 大户在原节点即被 limit 拦截或从未触发压力。</div>';
}

/* ---------- Q4 ---------- */
function renderQ4Table() {
  $('#q4-table').querySelector('tbody').innerHTML = DATA.comparisons.rows.map(r => `
    <tr><td><b>${esc(r.name)}</b></td>
    <td>${r.evictions}</td>
    <td><b style="color:${r.coreEvictions?'var(--red)':'var(--green)'}">${r.coreEvictions}</b></td>
    <td>${r.limitKills}</td><td>${pct(r.maxNodeUsedPct)}</td>
    <td>${r.nodesInPressure}</td>
    <td>${r.stableSecs < 0 ? '<span style="color:var(--red)">未稳定</span>' : ts(r.stableSecs / TICK_SECS)}</td>
    <td>${r.evictions === 0 ? '<span class="tag ok">无压力事件</span>'
      : `<span class="tag ${r.predMatchRate>=95?'ok':'bad'}">${pct(r.predMatchRate)}</span>`}</td></tr>`).join('');
  const concl = [
    ['S1 存储请求与上限', '给所有容器补上 ephemeral-storage request 并给大户设 16GB 紧凑 limit：BestEffort 容器（含漏配请求的 core-auth）全部升出最易被驱逐的层级，事故节点的驱逐对象从"安静的无关服务和核心服务"变成写盘大户本身；总驱逐从 24 次降到 4 次且全部指向大户，核心服务被驱逐从 1 次降到 0。'],
    ['S2 日志轮转', '只堵住日志这一类来源，可写层/临时目录大户仍在增长，单独使用缓解有限，通常需要与其他改法组合。'],
    ['S3 tmpfs', '把临时目录从节点磁盘挪到内存，节点磁盘峰值直接下降一块；代价是占用节点内存（本模拟不计内存压力，生产需同时核算内存上限）。'],
    ['S4 阈值/宽限期', '更早触发、更快动手，硬驱逐比例上升、波及面可能更大；争取了反应时间但不解决写盘源头，核心服务仍可能在连锁反应中受影响。'],
    ['S5 综合改法', '四管齐下：13 次驱逐全部是写盘大户撞到 16GB limit 的精准拦截，不经过节点压力、不殃及任何邻居；日志有界、tmp 不落盘。实测核心服务被驱逐归零、节点峰值从 95% 降到 51%、无节点进入压力，集群在模拟窗口内保持稳定。'],
  ];
  $('#q4-conclusions').innerHTML = concl.map(([t,d]) =>
    `<p><b>${t}：</b><span class="muted">${d}</span></p>`).join('');
}

function renderQ4Chart() {
  const cv = $('#q4-canvas');
  const { ctx, w, h } = prepareCanvas(cv);
  const rows = DATA.comparisons.rows;
  const padL = 46, padB = 70, padT = 16;
  const maxV = Math.max(4, ...rows.map(r => r.evictions));
  const gap = (w - padL - 20) / rows.length;
  const bw = gap * 0.34;
  const Y = v => h - padB - v / maxV * (h - padT - padB);
  ctx.strokeStyle = '#2a3550'; ctx.fillStyle = '#8595b5'; ctx.font = '10px sans-serif';
  for (let g = 0; g <= 4; g++) {
    const v = maxV*g/4, y = Y(v);
    ctx.beginPath(); ctx.moveTo(padL, y); ctx.lineTo(w-10, y); ctx.stroke();
    ctx.fillText(Math.round(v), 12, y+3);
  }
  rows.forEach((r, i) => {
    const x = padL + i*gap + gap*0.12;
    ctx.fillStyle = '#ffab40';
    ctx.fillRect(x, Y(r.evictions), bw, h-padB-Y(r.evictions));
    ctx.fillStyle = '#ff5d6c';
    ctx.fillRect(x+bw+4, Y(r.coreEvictions), bw, h-padB-Y(r.coreEvictions));
    ctx.fillStyle = '#b18cff';
    ctx.fillRect(x+2*(bw+4), Y(r.limitKills), bw, h-padB-Y(r.limitKills));
    ctx.fillStyle = '#dce4f5'; ctx.font = '11px sans-serif';
    ctx.fillText(r.evictions, x+bw/2-4, Y(r.evictions)-4);
    ctx.fillStyle = '#ff5d6c';
    ctx.fillText(r.coreEvictions, x+bw+4+bw/2-4, Y(r.coreEvictions)-4);
    ctx.fillStyle = '#b18cff';
    ctx.fillText(r.limitKills, x+2*(bw+4)+bw/2-4, Y(r.limitKills)-4);
    ctx.save(); ctx.translate(x+gap/2, h-padB+10); ctx.rotate(-Math.PI/6);
    ctx.fillStyle = '#8595b5'; ctx.font = '10px sans-serif';
    ctx.fillText(r.id, 0, 0); ctx.restore();
  });
  ctx.fillStyle = '#ffab40'; ctx.fillRect(padL, h-14, 10, 10);
  ctx.fillStyle = '#8595b5'; ctx.fillText('总驱逐', padL+14, h-5);
  ctx.fillStyle = '#ff5d6c'; ctx.fillRect(padL+80, h-14, 10, 10);
  ctx.fillStyle = '#8595b5'; ctx.fillText('核心服务驱逐', padL+94, h-5);
  ctx.fillStyle = '#b18cff'; ctx.fillRect(padL+200, h-14, 10, 10);
  ctx.fillStyle = '#8595b5'; ctx.fillText('limit 驱逐', padL+214, h-5);
}

/* ---------- 事件流水 ---------- */
function fillEventNodeSelect() {
  const r = byID($('#ev-sc').value);
  const cur = $('#ev-node').value;
  $('#ev-node').innerHTML = '<option value="">全部</option>' +
    r.nodeStats.map(n => `<option>${n.name}</option>`).join('');
  if (cur) $('#ev-node').value = cur;
}
function renderEvents() {
  if (!$('#ev-node').options.length) fillEventNodeSelect();
  const r = byID($('#ev-sc').value);
  const type = $('#ev-type').value, node = $('#ev-node').value;
  const evs = r.events.filter(e => (!type || e.type === type) && (!node || e.node === node));
  $('#ev-list').innerHTML = evs.length ? evs.map(evLine).join('') : '<div class="muted">无匹配事件</div>';
}
