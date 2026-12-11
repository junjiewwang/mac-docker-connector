// Views: data in, HTML string out. Every interpolation of data goes through
// esc(); only these literals are markup. Values that change on every poll carry
// data-live keys so app.js can patch text instead of rebuilding the DOM.
import { ui, esc, badge, dash, table, emptyState, fmt, rate, sparkline, ipInPrefix, canonicalCIDR, overlaps } from './core.js';

const statusLabels = {
  ok: 'OK', missing: 'MISSING', conflict: 'CONFLICT', wrong_gw: 'WRONG GW', extra: 'EXTRA',
};
const containerResolvable = 'resolvable';
const containerHostNetwork = 'host-network-no-address';
const containerOutsideOfRouting = 'not-in-routed-network';
const containerStatusLabels = {
  [containerResolvable]: '可解析',
  [containerHostNetwork]: 'host 网络无地址',
  [containerOutsideOfRouting]: '未在路由网段内',
};

function value(id, fallback = '') {
  const typed = ui.forms[id];
  return typed === undefined ? fallback : typed;
}

function input(id, fallback, placeholder, extra = '') {
  return `<input id="${id}" data-field="${id}" value="${esc(value(id, fallback))}" placeholder="${esc(placeholder)}" ${extra}>`;
}

function panel(title, body, id = '', note = '') {
  return `<div class="panel"${id ? ` id="${esc(id)}"` : ''}><div class="panel-head"><h2 class="panel-title">${esc(title)}</h2>` +
    (note ? `<span class="panel-note">${esc(note)}</span>` : '') + `</div>${body}</div>`;
}

function signalCell(label, body, cls = '') {
  return `<div class="signal-cell ${cls}"><div class="signal-label">${esc(label)}</div>${body}</div>`;
}

function activeSessions(stats) {
  return {
    tcp: Math.max(0, (stats.tcp_sessions || 0) - (stats.tcp_closed || 0)),
    udp: Math.max(0, (stats.udp_sessions || 0) - (stats.udp_closed || 0)),
  };
}

function sampleRates() {
  return ui.history.map((h, i) => {
    if (i === 0) return 0;
    const dt = (h.t - ui.history[i - 1].t) / 1000;
    return dt > 0 ? Math.max(0, ((h.in || 0) - (ui.history[i - 1].in || 0)) / dt) : 0;
  });
}

// liveValues is the only source of the values patchLive writes.
export function liveValues() {
  const c = ui.status?.connector || {};
  const dp = ui.dataplane || {};
  const s = dp.stats || {};
  const rec = ui.reconcile || {};
  const dns = ui.dns || {};
  const active = activeSessions(s);
  const inRate = rate('in'), outRate = rate('out');
  const pts = sampleRates();
  const spark = sparkline(pts);
  const points = /points="([^"]*)"/.exec(spark)?.[1] || '';
  const cons = consistency();
  return {
    'dp.name': dp.dataplane || 'unknown',
    'dp.mode': ui.vmHealth?.mode || '--',
    'dp.tunnel': `${c.local_ip || '--'} ↔ ${c.peer_ip || '--'} · UDP :${c.udp_port || '--'}`,
    'dp.health': `${ui.vm?.vm_reachable ? 'VM 在线' : 'VM 离线'} · ${c.tun_interface || '--'} · ${ui.vmHealth?.version || ''}`,
    'tcp.active': active.tcp,
    'tcp.cum': `累计 ${fmt(s.tcp_sessions)} / 关闭 ${fmt(s.tcp_closed)}`,
    'udp.active': active.udp,
    'udp.cum': `累计 ${fmt(s.udp_sessions)} / 关闭 ${fmt(s.udp_closed)}`,
    'rate.in': inRate === null ? '—' : inRate.toFixed(1),
    'rate.out': `出 ${outRate === null ? '—' : outRate.toFixed(1)} · 累计 ${fmt(s.in)}/${fmt(s.out)}`,
    'flow.in': fmt(s.in), 'flow.dropped': fmt(s.dropped), 'flow.denied': fmt(s.denied),
    'flow.echo': fmt(s.echo_relayed), 'flow.dial': fmt(s.dial_errors), 'flow.out': fmt(s.out),
    'cap.dataplane': dp.dataplane || 'unknown',
    'cap.version': `${ui.vmHealth?.mode || '--'} / ${ui.vmHealth?.version || '--'}`,
    'cap.echo': dp.echo_relay_off ? `ping 中继关闭：${dp.echo_relay_off}` : (dp.echo_socket ? `ICMP 套接字 ${dp.echo_socket}` : '无 echo 信息'),
    'cap.dns': dns.enabled ? (dns.listening ? `运行中 .${dns.suffix}` : (dns.start_error || '未运行')) : '未启用',
    'cap.vm': ui.vm?.vm_reachable ? '可达' : '不可达',
    'cap.time': dp.time || '--',
    ...(Object.fromEntries(((dp.gateway || {}).bridges || []).map(b => [`gw.bridge.${b.name}`,
      `${b.address} · 可达 ${(b.destinations || []).join(', ') || '无'} · TCP ${Math.max(0, (b.stats?.tcp_sessions || 0) - (b.stats?.tcp_closed || 0))} 活跃 / UDP ${Math.max(0, (b.stats?.udp_sessions || 0) - (b.stats?.udp_closed || 0))} 活跃 · ping ${fmt(b.stats?.echo_relayed)}`]))),
    'policy.count': `${cons.prefixes.length} 个前缀`,
    'policy.state': cons.aligned ? '与配置一致' : `待收敛：VM 缺少 ${cons.missing.length}，VM 多出 ${cons.extra.length}`,
    'policy.reconcile': `最近收敛 ${rec.last_reconcile || '--'}${rec.last_error ? ` · 错误 ${rec.last_error}` : ''}`,
    'route.summary': `配置 ${cons.conf.length} · VM 生效 ${cons.prefixes.length} · 系统路由 ${cons.sysOk}/${cons.conf.length} 正常`,
    sparkPoints: points,
  };
}

// The signal band is a strip of decisive numbers, not a grid of cards.
export function signal() {
  const v = liveValues();
  const name = v['dp.name'];
  const healthCls = name === 'netstack' && ui.vm?.vm_reachable ? 'good' : (ui.vm?.vm_reachable ? 'warn' : 'bad');
  return [
    signalCell('DATA PLANE / 数据面', `<div class="signal-hero"><strong data-live="dp.name">${esc(name)}</strong>` +
      `<span class="tag" data-live="dp.mode">${esc(v['dp.mode'])}</span></div>` +
      `<div class="signal-mono" data-live="dp.tunnel">${esc(v['dp.tunnel'])}</div>` +
      `<div class="signal-mono" data-live="dp.health">${esc(v['dp.health'])}</div>`, healthCls),
    signalCell('活跃 TCP 会话', `<div class="signal-num" data-live="tcp.active">${esc(v['tcp.active'])}</div>` +
      `<div class="signal-mono" data-live="tcp.cum">${esc(v['tcp.cum'])}</div>`),
    signalCell('活跃 UDP 会话', `<div class="signal-num" data-live="udp.active">${esc(v['udp.active'])}</div>` +
      `<div class="signal-mono" data-live="udp.cum">${esc(v['udp.cum'])}</div>`),
    signalCell('入站 / 出站包每秒', `<div class="signal-num" data-live="rate.in">${esc(v['rate.in'])}</div>` +
      `<div class="signal-mono" data-live="rate.out">${esc(v['rate.out'])}</div>`),
    signalCell('IN / 15S 采样', sparkline(sampleRates()) + `<div class="signal-mono">累计差值算速率，刷新页面后重新采样</div>`),
  ].join('');
}

function flowNode(mark, name, note, liveKey, cls = '', act = '') {
  const label = act
    ? `<button class="link-btn" data-act="${esc(act)}">${esc(name)}</button>`
    : esc(name);
  return `<div class="flow-node"><span class="flow-mark">${esc(mark)}</span>` +
    `<span class="flow-name">${label}<small>${esc(note)}</small></span>` +
    `<span class="flow-value ${cls}" data-live="${esc(liveKey)}"></span></div><div class="flow-axis"></div>`;
}

function flags(rows) {
  return rows.map(([k, liveKey]) =>
    `<div class="flag"><span>${esc(k)}</span><span data-live="${esc(liveKey)}"></span></div>`).join('');
}

// consistency joins the three views of the same CIDR list: Mac config,
// Mac kernel routes (/api/status), and the VM's effective netstack prefixes.
export function consistency() {
  const conf = (ui.config?.routes || []).map(r => String(r.network).trim()).filter(Boolean);
  const prefixes = (ui.dataplane?.destinations || []).map(p => String(p).trim()).filter(Boolean);
  const sys = new Map((ui.status?.routes?.routes || []).map(r => [String(r.network), r.status]));
  const confSet = new Set(conf), prefSet = new Set(prefixes);
  return {
    conf, prefixes, sys,
    missing: conf.filter(c => !prefSet.has(c)),
    extra: prefixes.filter(p => !confSet.has(p)),
    sysBad: conf.filter(c => sys.has(c) && sys.get(c) !== 'ok'),
    sysOk: conf.filter(c => sys.get(c) === 'ok').length,
    aligned: conf.length === prefixes.length && conf.every(c => prefSet.has(c)),
  };
}

// What the kernel does with a network pair's traffic, as the gateway saw it:
// the badge says whether the gateway answers it. A state only changes when a
// held SYN is answered, or not, within the kernel's own handling.
const PAIR_STATES = {
  untested: ['未检验', 'muted'],
  dropped: ['内核丢弃 · 网关应答', 'ok'],
  forwarded: ['内核自己转发 · 网关不介入', 'warn'],
  rejected: ['内核拒绝 · 网关无效', 'error'],
};

// gatewayPanel is the bridge gateway's: each network pair with what was
// decided of it, which is the direct answer to "why don't these two networks
// reach each other". Nothing when the data plane has no gateway.
function gatewayPanel() {
  const gw = ui.dataplane?.gateway;
  if (!gw) return '';
  const pairs = gw.pairs || [], bridges = gw.bridges || [];
  const pairRows = pairs.length
    ? pairs.map(p => {
      const [label, cls] = PAIR_STATES[p.state] || [p.state, 'muted'];
      return `<div class="row" style="justify-content:space-between;gap:10px">` +
        `<span class="consistency">${esc(p.from)} → ${esc(p.to)}</span>` +
        `<span class="badge ${cls}">${esc(label)}${p.testing ? ' · 检验中' : ''}</span></div>` +
        `<div class="hint">${esc(p.evidence || '还没有连接来检验它')}${p.since ? ` · ${esc(p.since)}` : ''}</div>` +
        `<button class="link-btn" data-act="gateway-reprobe" data-from="${esc(p.from)}" data-to="${esc(p.to)}">复测（下一个连接重新检验）</button>`;
    }).join('<div style="height:10px"></div>')
    : '<div class="hint">策略里没有网段对：在路由管理里添加 iptables A+B，两个网段的容器才能互访。</div>';
  const errors = Object.entries(gw.errors || {}).map(([k, v]) => `<div class="notice warn">${esc(k)}：${esc(v)}</div>`).join('');
  const served = bridges.length
    ? flags(bridges.map(b => [b.name, `gw.bridge.${b.name}`])) : '';
  return panel('网桥网关（容器跨网段互通）',
    (!gw.running ? '<div class="notice warn">网关没有在运行</div>' : '') + errors +
    pairRows + (served ? '<div class="hint" style="margin-top:10px">各网桥：地址 · 可达网段 · TCP 会话 / UDP 流 / 转发的 ping</div>' + served : '') +
    `<div class="hint" style="margin-top:8px">每 ${esc(gw.reprobe)} 重新检验一次；帧 ${fmt(gw.stats?.frames)} · 进协议栈 ${fmt(gw.stats?.to_stack)} · 暂扣检验 ${fmt(gw.stats?.held)} · 找不到 MAC 丢弃 ${fmt(gw.stats?.no_mac)} · 发送失败 ${fmt(gw.stats?.send_errors)}</div>`,
    'panelGateway');
}

// The diagnostics rail makes the backend's decision chain visible: each node
// of handle() has its own counter, so a drop can be located at a glance.
export function renderDiagnostics() {
  const dp = ui.dataplane || {};
  const stats = dp.stats || {};
  const rec = ui.reconcile || {};
  const name = dp.dataplane || 'unknown';
  const cons = consistency();
  const unresolved = rec.unresolved || [];

  const flow = name === 'tun'
    ? flowNode('01', 'Mac → UDP 隧道', 'tunnel.Recv / 心跳', 'flow.in') +
      flowNode('02', '内核 TUN', '由内核路由与转发链决定', 'flow.out') +
      `<div class="hint">tun 数据面没有目的策略与 echo 中继：这些字段由 netstack 提供。</div>`
    : flowNode('01', 'Mac → UDP 隧道', '入站原始 IPv4 包', 'flow.in') +
      flowNode('02', '完整性 / 分片判定', 'dropped = 畸形、IPv6、分片、echo 无应答', 'flow.dropped', stats.dropped ? 'drop' : 'zero') +
      flowNode('03', '目的策略', 'denied = 不在放行前缀内', 'flow.denied', stats.denied ? 'drop' : 'zero', 'goto-routes') +
      flowNode('04', 'ICMP 中继', 'echo_relayed = 目标真的回了', 'flow.echo') +
      flowNode('05', '协议栈 → 本地拨号', 'dial_errors = 本地连接打不开', 'flow.dial', stats.dial_errors ? 'drop' : 'zero') +
      flowNode('06', '回包 → Mac', '出站原始 IPv4 包', 'flow.out');

  const diff = (!cons.aligned)
    ? `<div class="notice warn">${cons.missing.length ? `VM 未生效：${esc(cons.missing.join(', '))}<br>` : ''}` +
      `${cons.extra.length ? `VM 多出：${esc(cons.extra.join(', '))}` : ''}</div>` : '';
  const policy = `<div class="consistency">` +
    `<div class="row"><b data-live="policy.count">${esc(`${cons.prefixes.length} 个前缀`)}</b>` +
    `<span class="hint" data-live="policy.state">${esc(cons.aligned ? '与配置一致' : `待收敛：VM 缺少 ${cons.missing.length}，VM 多出 ${cons.extra.length}`)}</span></div>` +
    `<div class="hint" data-live="policy.reconcile">${esc(`最近收敛 ${rec.last_reconcile || '--'}${rec.last_error ? ` · 错误 ${rec.last_error}` : ''}`)}</div>` +
    (unresolved.length ? `<div class="notice warn">${esc(unresolved.join(' / '))}</div>` : '') + diff +
    `<div class="row" style="margin-top:10px"><button class="btn" data-act="goto-routes">查看路由管理 →</button></div></div>`;

  const capabilities = flags([
    ['数据面', 'cap.dataplane'], ['模式 / 版本', 'cap.version'], ['ICMP', 'cap.echo'],
    ['容器名解析', 'cap.dns'], ['VM API', 'cap.vm'], ['计数采样于', 'cap.time'],
  ]);

  const boundaries = `<ul class="boundary">` +
    ['隧道 MTU 1400，仅 IPv4；入站分片直接丢弃',
      'ping 需要 NET_RAW 或非特权 ping 套接字',
      '容器看到的来源是网桥网关，不是 Mac',
      '用户态转发比发布端口慢约一个数量级',
      '以下为源码常量与既有实测，不是 API 实时值'].map(s => `<li>${esc(s)}</li>`).join('') + `</ul>`;

  return panel('链路剖面', `<div class="flow">${flow}</div>`) +
    panel('目的策略', policy) +
    panel('能力状态', capabilities) +
    gatewayPanel() +
    panel('已知边界', boundaries);
}

function ipToNum(ip) {
  const m = (ip || '').match(/^(\d+)\.(\d+)\.(\d+)\.(\d+)/);
  return m ? (((+m[1]) << 24 | (+m[2]) << 16 | (+m[3]) << 8 | (+m[4])) >>> 0) : 0;
}

export function renderRoutes() {
  const result = ui.status?.routes;
  if (!result) return emptyState('路由状态加载中…');
  const s = result.summary || {};
  const pills = [
    ['OK', s.ok, 'ok'], ['Missing', s.missing, 'missing'], ['Conflict', s.conflict, 'conflict'],
    ['Wrong GW', s.wrong_gw, 'wrong_gw'], ['Extra', s.extra, 'extra'],
  ].map(([label, count, cls]) => `<div class="pill"><b>${esc(count ?? 0)}</b><span>${esc(label)}</span></div>`).join('');

  const fix = (s.missing > 0)
    ? `<div class="notice warn row"><span>检测到 ${esc(s.missing)} 条路由缺失</span>` +
      `<button class="btn primary" data-act="fix-routes">一键修复</button></div>`
    : '';
  const fixResult = ui.fixResult ? `<div class="notice">${esc(ui.fixResult)}</div>` : '';

  const order = { missing: 0, conflict: 1, wrong_gw: 2, extra: 3, ok: 4 };
  const rows = [...(result.routes || [])]
    .sort((a, b) => (order[a.status] ?? 99) - (order[b.status] ?? 99) || ipToNum(a.network) - ipToNum(b.network))
    .map(r => `<tr>` +
      `<td>${esc(r.network)}</td>` +
      `<td>${badge(r.status, statusLabels[r.status])}</td>` +
      `<td>${dash(r.system_gateway)}</td><td>${dash(r.system_interface)}</td>` +
      `<td>${dash(r.expected_gateway)}</td></tr>`);
  const details = rows.length
    ? table(['Network', 'Status', 'System Gateway', 'System Interface', 'Expected Gateway'], rows)
    : emptyState('暂无路由数据');
  return panel('Route Verification', `<div class="pills">${pills}</div>`) + fix + fixResult +
    panel('Route Details', details);
}

function configRows(rows, columns, rowFn, cls = '') {
  return rows.length ? table(columns, rows.map(rowFn), cls) : '';
}

// subnetOptions merges the three sources the VM knows about, with the source
// shown on each option so a non-Docker prefix is never passed off as a bridge.
export function subnetOptions() {
  const byCIDR = new Map();
  const add = (raw, source, label, priority) => {
    const cidr = canonicalCIDR(raw);
    if (!cidr) return;
    const old = byCIDR.get(cidr);
    if (!old || priority < old.priority) byCIDR.set(cidr, { cidr, source, label, priority });
  };
  for (const b of ui.dataplane?.gateway?.bridges || []) {
    add(b.address, '网关已打开', b.name, 0);
    for (const d of b.destinations || []) add(d, '网关可达', b.name, 1);
  }
  for (const n of ui.discover?.networks || []) add(n.network, 'VM Docker 网桥', n.name, 2);
  for (const d of ui.dataplane?.destinations || []) add(d, '已生效放行网段', '', 3);
  for (const p of ui.config?.iptables || []) {
    add(p.subnet_a, '当前规则', '', 4);
    add(p.subnet_b, '当前规则', '', 4);
  }
  return [...byCIDR.values()].sort((a, b) => a.priority - b.priority || a.cidr.localeCompare(b.cidr));
}

// A combobox: the native popup is drawn by the OS and can neither be styled
// nor searched, so the field is an input with its own listbox (app.js patches).
function selectField(id, options, selected, placeholder, exclude = '') {
  return `<div class="select-wrap" data-combo="${id}" data-exclude="${esc(exclude)}">` +
    `<label class="pair-kicker" for="${id}">${esc(placeholder)}</label>` +
    `<div class="combo-input">` +
    `<input id="${id}" data-field="${id}" data-combo-input="${id}" type="text" role="combobox" ` +
    `aria-expanded="false" aria-controls="${id}-list" aria-autocomplete="list" aria-label="${esc(placeholder)}" ` +
    `autocomplete="off" spellcheck="false" value="${esc(options.length ? selected : '')}" placeholder="${esc(placeholder)}">` +
    `<span class="combo-icon" aria-hidden="true"></span></div>` +
    `<ul class="combo-list" id="${id}-list" role="listbox" aria-label="${esc(placeholder)}候选网段" hidden></ul></div>`;
}

const PAIR_STATE_CLASS = Object.fromEntries(Object.keys(PAIR_STATES).map(k => [k, k]));
const PAIR_STATE_LABEL = Object.fromEntries(Object.entries(PAIR_STATES).map(([k, [label]]) => [k, label]));

// topology draws the network pairs as an inline SVG: + is a two-way pair of
// directed arrows (one per kernel probe), - is a dashed line for a pair the
// netstack gateway does not serve. Nothing here depends on a canvas or library.
const SHORT_STATE = { dropped: '已应答', forwarded: '内核转发', rejected: '内核拒绝', untested: '未检验' };

// Pure graph data: views own no renderer. topology.js turns this into a
// Cytoscape.js graph, so rendering and layout are no longer tied to markup.
export function topologyData(rules, options = []) {
  const gw = ui.dataplane?.gateway;
  const gwPairs = gw?.pairs || [];
  const byCIDR = new Map(options.map(o => [o.cidr, o]));
  const effective = new Set(consistency().prefixes);
  const endpoints = new Set();
  for (const p of rules) { endpoints.add(canonicalCIDR(p.subnet_a)); endpoints.add(canonicalCIDR(p.subnet_b)); }
  for (const p of gwPairs) { endpoints.add(canonicalCIDR(p.from)); endpoints.add(canonicalCIDR(p.to)); }
  const cidrs = [...endpoints].filter(Boolean).sort();
  if (!rules.length && !gwPairs.length) return { empty: true, nodes: [], edges: [] };

  const position = (i, n) => {
    if (n === 1) return { x: 0, y: 0 };
    if (n === 2) return { x: i === 0 ? 0 : 260, y: 0 };
    return { x: (i % 3) * 230, y: Math.floor(i / 3) * 90 };
  };
  const nodes = cidrs.map((cidr, i) => {
    const o = byCIDR.get(cidr);
    const related = rules.filter(r => canonicalCIDR(r.subnet_a) === cidr || canonicalCIDR(r.subnet_b) === cidr);
    const plus = related.filter(r => r.action !== 'disconnect').length;
    const dirs = gwPairs.filter(p => canonicalCIDR(p.from) === cidr)
      .map(p => `  → ${canonicalCIDR(p.to)}：${SHORT_STATE[p.state] || '未检验'}`);
    return {
      cidr, index: String(i + 1).padStart(2, '0'), position: position(i, cidrs.length),
      detail: [`网段 ${cidr}`, `来源：${o?.source || '—'}${o?.label ? ` (${o.label})` : ''}`,
        `VM 放行：${effective.has(cidr) ? '已生效' : '未生效'}`, `规则：+ ${plus} / − ${related.length - plus}`,
        ...(dirs.length ? ['方向检验：', ...dirs] : [])].join('\n'),
    };
  });

  const edges = [];
  for (const r of rules) {
    const a = canonicalCIDR(r.subnet_a), b = canonicalCIDR(r.subnet_b);
    const connected = r.action !== 'disconnect';
    if (!connected) {
      edges.push({ id: `off|${a}|${b}`, from: a, to: b, connected: false, direction: 'a',
        state: 'untested', label: '− 断开', reprobe: false,
        detail: `${a} ↔ ${b}\n− 断开互通（netstack 网关不生效）` });
      continue;
    }
    for (const [direction, from, to] of [['a', a, b], ['b', b, a]]) {
      const probe = gwPairs.find(p => canonicalCIDR(p.from) === from && canonicalCIDR(p.to) === to);
      const state = probe?.state || 'untested';
      const label = SHORT_STATE[state] || '未检验';
      const evidence = (probe?.evidence || '').slice(0, 90);
      edges.push({
        id: `${direction}|${a}|${b}`, from, to, connected: true, direction, state, label,
        reprobe: !!gw?.running,
        detail: [`${from} → ${to}`, `+ 双向互通 · ${label}`,
          ...(evidence ? [`依据：${evidence}`] : []),
          ...(probe?.since ? [`时间：${probe.since}`] : []),
          '点击这条边可复测'].join('\n'),
      });
    }
  }
  return { empty: false, nodes, edges };
}

function topology(rules, options = []) {
  const data = topologyData(rules, options);
  if (data.empty) {
    return rosterEmpty('暂无互通规则', '选择两个子网并点 + 添加双向互通，拓扑图会展示连通情况');
  }
  const legend = `<div class="topo-legend">` +
    `<span><i class="lg bi"></i>+ 双向互通（两条贝塞尔曲线）</span>` +
    `<span><i class="lg off"></i>− 断开互通（虚线）</span>` +
    Object.entries(SHORT_STATE).map(([k, v]) =>
      `<span title="${esc(v)}"><i class="lg dot state-${esc(k)}"></i></span>`).join('') +
    `<span>状态色点见边标签；hover 看详情，点击边复测</span></div>`;
  const summary = data.nodes.map(n => `${n.index} ${n.cidr}`).join('；') +
    '。' + data.edges.map(e => `${e.from} → ${e.to}：${e.label}`).join('；');
  return `<div class="topo">` +
    `<div class="topo-canvas" id="topoCanvas" tabindex="0" role="img" aria-label="子网互通拓扑图：${esc(summary)}"></div>` +
    `<ul class="sr-only">${data.nodes.map(n => `<li>${esc(n.index)} ${esc(n.cidr)}</li>`).join('')}` +
    `${data.edges.map(e => `<li>${esc(e.from)} → ${esc(e.to)}：${esc(e.label)}</li>`).join('')}</ul>` +
    legend + `</div>`;
}

export function renderConfig() {
  const cfg = ui.config;
  if (!cfg) return emptyState('配置加载中…');
  const basic = cfg.basic || {};
  const cons = consistency();

  const basics = `<div class="row">` +
    `<span class="hint">addr ${esc(basic.addr)}</span><span class="hint">port ${esc(basic.port)}</span>` +
    `<span class="hint">mtu ${esc(basic.mtu)}</span><span class="hint">host ${esc(basic.host)}</span></div>` +
    `<div class="notice">基础配置（addr/port/mtu/host）修改需重启服务才能生效</div>` +
    `<div class="row" style="margin-top:12px">` +
    `<select data-field="cfgLogLevel">${['DEBUG', 'INFO', 'WARNING', 'ERROR'].map(v =>
      `<option value="${v}"${v === (ui.forms.cfgLogLevel ?? basic.loglevel ?? 'INFO') ? ' selected' : ''}>${v}</option>`).join('')}</select>` +
    `<select data-field="cfgPong">${['off', 'on'].map(v =>
      `<option value="${v}"${v === (ui.forms.cfgPong ?? (basic.pong ? 'on' : 'off')) ? ' selected' : ''}>pong ${v}</option>`).join('')}</select>` +
    `<button class="btn" data-act="save-basic">保存</button></div>`;

  const dns = ui.dns || {};
  const dnsStatus = dns.enabled
    ? `状态：${dns.listening ? '运行中' : (dns.start_error || '未运行')} · resolver ${esc(dns.resolver_path || '--')}${dns.resolver_exists ? '（已写入）' : '（未找到）'}`
    : '未启用；保存后会在配置热加载时生效';
  const containerDNS = `<div class="notice">方向：Mac 解析容器名。下节的 hosts 是反方向（VM 解析 Mac 主机名），仅 tun 数据面可用。</div>` +
    `<div class="field" style="margin-top:12px"><label>container-dns 后缀</label>` +
    input('cfgDNSSuffix', cfg.container_dns || '', 'docker') + `</div>` +
    `<div class="field"><label>container-dns-port 端口</label>` +
    input('cfgDNSPort', String(cfg.container_dns_port || 53534), '53534') + `</div>` +
    `<div class="row"><button class="btn primary" data-act="save-container-dns">保存并启用</button>` +
    `<button class="btn" data-act="disable-container-dns">关闭解析</button></div>` +
    `<div class="hint" style="margin-top:10px">${esc(dnsStatus)}</div>`;

  const discovered = (ui.discover?.networks || []).map(n =>
    `<div class="row"><span>${esc(n.network)} · ${esc(n.name)}</span>` +
    (n.added ? '<span class="hint">已配置</span>' :
      `<button class="btn" data-act="add-discovered" data-network="${esc(n.network)}">加入路由</button>`) + `</div>`).join('');
  const discoverNotice = ui.discover
    ? (discovered || `<div class="hint">${esc(ui.discover.message || '没有发现新的子网')}</div>`) : '';
  const routes = configRows(cfg.routes || [], ['Network (CIDR)', 'Expose', '系统路由', 'VM 生效', '操作'],
    r => {
      const sys = cons.sys.get(String(r.network).trim()) || 'missing';
      const live = cons.prefixes.includes(String(r.network).trim());
      return `<tr><td>${esc(r.network)}</td><td>${r.expose ? badge('ok', 'expose') : dash('')}</td>` +
        `<td>${badge(sys, statusLabels[sys] || sys)}</td>` +
        `<td>${live ? badge('ok', '已生效') : badge('warn', '待收敛')}</td>` +
        `<td><button class="btn danger" data-act="del-route" data-network="${esc(r.network)}">删除</button></td></tr>`;
    }) || emptyState('暂无路由配置');
  const routesBody = `<div class="consistency"><div class="row">` +
    `<span class="hint" data-live="route.summary">${esc(`配置 ${cons.conf.length} · VM 生效 ${cons.prefixes.length} · 系统路由 ${cons.sysOk}/${cons.conf.length} 正常`)}</span></div></div>` +
    `<div class="row" style="margin:12px 0"><button class="btn" data-act="discover">自动发现 Docker 子网</button></div>` +
    (discoverNotice ? `<div class="notice">${discoverNotice}</div>` : '') + routes +
    `<div class="row" style="margin-top:12px">` + input('cfgRoute', '', '172.17.0.0/16') +
    `<label class="hint"><input type="checkbox" data-field="cfgRouteExpose"${ui.forms.cfgRouteExpose ? ' checked' : ''}> expose</label>` +
    `<button class="btn primary" data-act="add-route">添加</button></div>`;

  const rules = cfg.iptables || [];
  const options = subnetOptions();
  const pickedA = ui.forms.cfgIptA || '';
  const pickedB = ui.forms.cfgIptB || '';
  const iptables = configRows(rules,
    ['Subnet A', 'Subnet B', '动作', '操作'],
    p => {
      const connected = p.action !== 'disconnect';
      return `<tr><td>${esc(p.subnet_a)}</td><td>${esc(p.subnet_b)}</td>` +
        `<td>${connected ? badge('ok', '+ 双向互通') : badge('warn', '− 断开互通')}</td>` +
        `<td><button class="btn danger" data-act="del-iptables" data-a="${esc(p.subnet_a)}" data-b="${esc(p.subnet_b)}">删除</button></td></tr>`;
    }, 'pair-table') || rosterEmpty('暂无互通规则', '在上方选择两个子网并点 + 添加');
  const fromA = options.find(o => o.cidr === pickedA);
  const fromB = options.find(o => o.cidr === pickedB);
  const sources = [...new Set(options.map(o => o.source))].join(' / ');
  const pairMeta = `候选 ${options.length} 个：${sources}` +
    (fromA ? ` · A：${fromA.source}` : '') + (fromB ? ` · B：${fromB.source}` : '') +
    '；相同/重叠网段已禁用（后端 NewSubnetPair 会拒绝）';
  const pairForm = `<div class="pair-form">` +
    selectField('cfgIptA', options, pickedA, '子网 A') +
    `<span class="pair-plus" aria-hidden="true" title="+ 双向互通">+</span>` +
    selectField('cfgIptB', options, pickedB, '子网 B', pickedA) +
    `<button class="btn primary pair-add" data-act="add-iptables" title="添加 + 双向互通（A ↔ B）" aria-label="添加 + 双向互通">+</button>` +
    `<div class="pair-meta">${esc(pairMeta)}；点 + 添加双向互通。</div></div>`;
  const iptablesBody = `<div class="pair-kicker">+ 双向互通 / − 断开互通（netstack 网关不生效）</div>` +
    topology(rules, options) + pairForm + iptables;
  const hosts = `<div class="notice">方向：VM 解析 Mac 主机名（把 Mac 的 hosts 同步给 VM 的 DNS 服务），仅 tun 数据面可用。</div>` +
    `<div class="field" style="margin-top:12px"><label>hosts 配置</label>` +
    input('cfgHosts', cfg.hosts || '', '/etc/hosts .local .inc') +
    `<button class="btn" data-act="save-hosts">保存</button></div>`;
  const proxies = configRows(cfg.proxies || [], ['Proxy Rule', '操作'],
    p => `<tr><td>${esc(p)}</td><td><button class="btn danger" data-act="del-proxy" data-rule="${esc(p)}">删除</button></td></tr>`) ||
    emptyState('暂无代理规则');
  const proxiesBody = hosts + proxies + `<div class="row" style="margin-top:12px">` +
    input('cfgProxy', '', '127.0.0.1:80:80') + `<button class="btn primary" data-act="add-proxy">添加代理</button></div>`;
  const tokens = configRows(cfg.tokens || [], ['Name', 'Virtual IP', '操作'],
    t => `<tr><td>${esc(t.name)}</td><td>${esc(t.ip)}</td>` +
      `<td><button class="btn danger" data-act="del-token" data-name="${esc(t.name)}">删除</button></td></tr>`) ||
    emptyState('暂无令牌');
  const tokensBody = `<div class="notice">expose / token 用于让别的机器经这台 Mac 接入隧道；当前未配置，pong 也只在外部客户端路径生效。</div>` +
    `<div class="field" style="margin-top:12px"><label>expose 地址</label><div class="row">` +
    input('cfgExpose', cfg.expose || '', '0.0.0.0:2512') +
    `<button class="btn" data-act="save-expose">保存</button></div></div>` + tokens +
    `<div class="row" style="margin-top:12px">` + input('cfgTokenName', '', '名称') +
    input('cfgTokenIp', '', '虚拟 IP') + `<button class="btn primary" data-act="add-token">添加</button></div>`;

  const raw = ui.rawOpen
    ? `<textarea data-field="cfgRaw" spellcheck="false">${esc(ui.raw ?? '')}</textarea>` +
      `<div class="row" style="margin-top:10px"><button class="btn primary" data-act="save-raw">保存配置文件</button>` +
      `<button class="btn" data-act="load-raw">重新加载</button></div>`
    : '';
  const rawBody = `<button class="btn" data-act="toggle-raw">${ui.rawOpen ? '收起' : '展开'}原始配置</button>` +
    `<div style="margin-top:12px">${raw}</div>`;

  const advanced = ui.advancedOpen
    ? `<div class="panel-grid" style="margin-top:12px"><div>${panel('DNS & 代理', proxiesBody)}</div>` +
      `<div>${panel('导出与令牌', tokensBody)}</div></div>`
    : '';
  const advancedPanel = `<div class="panel"><div class="panel-head"><h2 class="panel-title">高级 / 旧功能</h2>` +
    `<span class="panel-note">${ui.advancedOpen ? '展开' : '折叠'}</span></div>` +
    `<div class="hint">hosts / dns 重定向仅 tun 可用；proxy、expose / token 用于外部机器接入，当前未配置。代码保留，仅折叠。</div>` +
    `<button class="btn" style="margin-top:10px" data-act="toggle-advanced">${ui.advancedOpen ? '收起旧功能' : '展开旧功能'}</button>` +
    advanced + `</div>`;

  return `<div class="panel-grid"><div>${panel('基础配置', basics)}${panel('容器名解析', containerDNS)}` +
    `${panel('子网互通 (iptables)', iptablesBody, 'panelIptables', `${rules.length} 条规则 · ${options.length} 个候选网段`)}${advancedPanel}</div>` +
    `<div>${panel('路由管理', routesBody, 'panelRoutes')}${panel('原始配置文件', rawBody)}</div></div>`;
}

// The status is derived from the VM's effective netstack prefixes, not from
// /api/containers.status: older VM images omit the selected "address" field,
// which used to mark every container as outside the routed networks.
function containerStatus(c, prefixes) {
  const addresses = c.addresses || [];
  if (addresses.length === 0) return containerHostNetwork;
  return prefixes.some(p => ipInPrefix(c.address || addresses[0], p))
    ? containerResolvable : containerOutsideOfRouting;
}

const statusSymbols = {
  resolvable: '●', 'host-network-no-address': '○', 'not-in-routed-network': '△',
};

function rosterEmpty(title, hint) {
  return `<div class="empty roster-empty"><div class="empty-title">${esc(title)}</div>` +
    (hint ? `<div class="empty-hint">${esc(hint)}</div>` : '') + `</div>`;
}

export function renderContainers() {
  const data = ui.containers;
  const dns = ui.dns || {};
  if (!data) return emptyState('容器清单加载中…');
  const list = data.containers || [];
  const prefixes = consistency().prefixes;
  const statuses = new Map(list.map(c => [c.name, containerStatus(c, prefixes)]));
  const resolvable = [...statuses.values()].filter(s => s === containerResolvable).length;
  const dnsState = dns.enabled ? (dns.listening ? '运行中' : (dns.start_error ? `启动失败：${dns.start_error}` : '未运行')) : '未启用';

  // Editorial manifest: one decisive number, then a definition list. No equal
  // card grid, no orphaned status box.
  const summary = `<div class="manifest-summary">` +
    `<div class="manifest-lead"><div class="manifest-number">${esc(list.length)}</div>` +
    `<div class="manifest-label">运行中容器</div></div>` +
    `<div class="manifest-defs">` +
    `<div class="manifest-def"><span>可按名字访问</span><b>${esc(resolvable)}</b></div>` +
    `<div class="manifest-def"><span>可解析的名字</span><b>${esc(dns.names_count ?? 0)}</b></div>` +
    `<div class="manifest-def"><span>解析服务</span><b>${esc(dns.enabled ? `${dnsState} · .${dns.suffix}` : dnsState)}</b></div>` +
    `<div class="hint manifest-note">状态依据：VM 生效的放行前缀内是否有该容器的地址</div>` +
    `</div></div>`;

  const needle = ui.search.toLowerCase();
  const shown = list.filter(c => !needle ||
    [c.name, c.service, c.project, c.address, ...(c.addresses || []), ...(c.names || [])]
      .some(v => String(v || '').toLowerCase().includes(needle)));
  const rows = shown.map(c => {
    const status = statuses.get(c.name) || containerOutsideOfRouting;
    const sub = [c.service, c.project].filter(Boolean).join(' / ');
    const chips = (c.names || []).map(n =>
      `<button class="name-chip" data-act="copy-name" data-name="${esc(n)}" title="${esc(n)}" aria-label="复制 ${esc(n)}">${esc(n)}</button>`).join('');
    return `<tr>` +
      `<td><div class="roster-main" title="${esc(c.name)}">${esc(c.name)}</div>` +
      (sub ? `<div class="roster-sub" title="${esc(sub)}">${esc(sub)}</div>` : '') + `</td>` +
      `<td>${dash(c.address || (c.addresses || []).join(', '))}</td>` +
      `<td><div class="name-chips">${chips || dash('')}</div></td>` +
      `<td>${badge(status, `${statusSymbols[status] || ''} ${containerStatusLabels[status] || status}`)}</td></tr>`;
  });
  const body = shown.length
    ? table(['容器', '地址', '可用的名字', '状态'], rows, 'roster')
    : (list.length ? rosterEmpty('没有匹配的容器', '换个关键字，或点「清除」回到完整名册')
      : rosterEmpty('没有可显示的容器', containerHint(data, dns)));
  const toolbar = `<div class="roster-toolbar">` +
    `<input data-field="search" value="${esc(ui.search)}" placeholder="按名字、服务名、地址过滤" aria-label="过滤容器">` +
    `<span class="hint">显示 ${shown.length} / 共 ${list.length}</span>` +
    `<button class="btn" data-act="clear-search">清除</button></div>`;
  const notice = data.error ? `<div class="notice warn">${esc(data.error)}${data.stale ? '（清单已过期，沿用上一份）' : ''}</div>` : '';
  return panel('容器与名字', summary) + notice + panel('容器列表', toolbar + body);
}

function containerHint(data, dns) {
  if (!dns.enabled) return '未启用：在配置页保存 container-dns 后缀，或在配置文件中加入 container-dns docker';
  if (dns.start_error) return `解析服务启动失败：${dns.start_error}`;
  if (!dns.tunnel_connected) return '隧道未连接：确认 VM 端连接器已启动';
  if (data.error) return data.error.includes('socket')
    ? 'VM 端没有挂载 Docker socket：启动 VM 端连接器时加 -docker-socket /var/run/docker.sock'
    : data.error;
  return '当前没有运行中的容器';
}
