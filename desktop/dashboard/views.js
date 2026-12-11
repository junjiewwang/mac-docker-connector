// Tab views: data in, HTML string out. Every interpolation of data goes through
// esc(); only these literals are markup. Values that change on every poll carry
// data-live keys so app.js can patch text instead of rebuilding the DOM.
import { ui, esc, badge, dash, table, emptyState, ipInPrefix, canonicalCIDR } from './core.js';
import {
  statusLabels, containerResolvable,   containerHostNetwork, containerOutsideOfRouting,
  consistency, subnetOptions, SHORT_STATE,
} from './model.js';
import { input, panel, rosterEmpty, configRows, selectField } from './primitives.js';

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
      effective: effective.has(cidr), source: o?.source || '', bridge: o?.label || '',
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
  const rail = `<aside class="topo-rail" aria-hidden="true">` +
    `<div class="topo-rail-kicker">SUBNETS / ${esc(String(data.nodes.length).padStart(2, '0'))}</div>` +
    `<ol class="topo-rail-list">` + data.nodes.map(n =>
      `<li class="topo-rail-row" data-cidr="${esc(n.cidr)}" title="${esc(n.detail)}">` +
      `<i class="rail-dot${n.effective ? ' is-effective' : ''}"></i>` +
      `<span class="rail-index">${esc(n.index)}</span>` +
      `<span class="rail-cidr">${esc(n.cidr)}</span></li>`).join('') + `</ol></aside>`;
  const summary = data.nodes.map(n => `${n.index} ${n.cidr}`).join('；') +
    '。' + data.edges.map(e => `${e.from} → ${e.to}：${e.label}`).join('；');
  return `<div class="topo-host"><div class="topo">` +
    `<div class="topo-canvas" id="topoCanvas" tabindex="0" role="img" aria-label="子网互通拓扑图：${esc(summary)}"></div>` +
    rail +
    `<ul class="sr-only">${data.nodes.map(n => `<li>${esc(n.index)} ${esc(n.cidr)}</li>`).join('')}` +
    `${data.edges.map(e => `<li>${esc(e.from)} → ${esc(e.to)}：${esc(e.label)}</li>`).join('')}</ul>` +
    legend + `</div></div>`;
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
    (ui.subnets?.vm_error ? `（VM 暂时取不到候选，沿用上一份：${ui.subnets.vm_error}）` : '') +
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
      `<td>${badge(status, `${statusSymbols[status] || ''} ${(data.status_labels || {})[status] || status}`)}</td></tr>`;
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
