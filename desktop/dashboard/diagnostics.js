// The diagnostics rail makes the backend's decision chain visible, but only
// the panels relevant to the active tab. Panels are data: each declares its
// tabs, visibility and attention condition, so adding one needs no new branch
// in a render function.
import { ui, esc, fmt } from './core.js';
import { panel, flags, flowNode } from './primitives.js';
import { consistency, PAIR_STATES } from './model.js';

function flowBody() {
  const dp = ui.dataplane || {}, stats = dp.stats || {};
  return `<div class="flow">` + (dp.dataplane === 'tun'
    ? flowNode('01', 'Mac → UDP 隧道', 'tunnel.Recv / 心跳', 'flow.in') +
      flowNode('02', '内核 TUN', '由内核路由与转发链决定', 'flow.out') +
      `<div class="hint">tun 数据面没有目的策略与 echo 中继：这些字段由 netstack 提供。</div>`
    : flowNode('01', 'Mac → UDP 隧道', '入站原始 IPv4 包', 'flow.in') +
      flowNode('02', '完整性 / 分片判定', 'dropped = 畸形、IPv6、分片、echo 无应答', 'flow.dropped', stats.dropped ? 'drop' : 'zero') +
      flowNode('03', '目的策略', 'denied = 不在放行前缀内', 'flow.denied', stats.denied ? 'drop' : 'zero', 'goto-routes') +
      flowNode('04', 'ICMP 中继', 'echo_relayed = 目标真的回了', 'flow.echo') +
      flowNode('05', '协议栈 → 本地拨号', 'dial_errors = 本地连接打不开', 'flow.dial', stats.dial_errors ? 'drop' : 'zero') +
      flowNode('06', '回包 → Mac', '出站原始 IPv4 包', 'flow.out')) + `</div>`;
}

function policyBody() {
  const rec = ui.reconcile || {}, cons = consistency();
  const unresolved = rec.unresolved || [];
  const diff = (!cons.aligned)
    ? `<div class="notice warn">${cons.missing.length ? `VM 未生效：${esc(cons.missing.join(', '))}<br>` : ''}` +
      `${cons.extra.length ? `VM 多出：${esc(cons.extra.join(', '))}` : ''}</div>` : '';
  return `<div class="consistency">` +
    `<div class="row"><b data-live="policy.count">${esc(`${cons.prefixes.length} 个前缀`)}</b>` +
    `<span class="hint" data-live="policy.state">${esc(cons.aligned ? '与配置一致' : `待收敛：VM 缺少 ${cons.missing.length}，VM 多出 ${cons.extra.length}`)}</span></div>` +
    `<div class="hint" data-live="policy.reconcile">${esc(`最近收敛 ${rec.last_reconcile || '--'}${rec.last_error ? ` · 错误 ${rec.last_error}` : ''}`)}</div>` +
    (unresolved.length ? `<div class="notice warn">${esc(unresolved.join(' / '))}</div>` : '') + diff +
    `<div class="row" style="margin-top:10px"><button class="btn" data-act="goto-routes">查看路由管理 →</button></div></div>`;
}

function capabilitiesBody() {
  return flags([
    ['数据面', 'cap.dataplane'], ['模式 / 版本', 'cap.version'], ['ICMP', 'cap.echo'],
    ['容器名解析', 'cap.dns'], ['VM API', 'cap.vm'], ['计数采样于', 'cap.time'],
  ]);
}

// Each network pair with what the gateway decided of it: the direct answer to
// "why don't these two networks reach each other".
function gatewayBody() {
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
  const served = bridges.length ? flags(bridges.map(b => [b.name, `gw.bridge.${b.name}`])) : '';
  return (!gw.running ? '<div class="notice warn">网关没有在运行</div>' : '') + errors +
    pairRows + (served ? '<div class="hint" style="margin-top:10px">各网桥：地址 · 可达网段 · TCP 会话 / UDP 流 / 转发的 ping</div>' + served : '') +
    `<div class="hint" style="margin-top:8px">每 ${esc(gw.reprobe)} 重新检验一次；帧 ${fmt(gw.stats?.frames)} · 进协议栈 ${fmt(gw.stats?.to_stack)} · 暂扣检验 ${fmt(gw.stats?.held)} · 找不到 MAC 丢弃 ${fmt(gw.stats?.no_mac)} · 发送失败 ${fmt(gw.stats?.send_errors)}</div>`;
}

const BOUNDARIES = ['隧道 MTU 1400，仅 IPv4；入站分片直接丢弃',
  'ping 需要 NET_RAW 或非特权 ping 套接字',
  '容器看到的来源是网桥网关，不是 Mac',
  '用户态转发比发布端口慢约一个数量级',
  '以下为源码常量与既有实测，不是 API 实时值'];
function boundariesBody() {
  return `<ul class="boundary">${BOUNDARIES.map(s => `<li>${esc(s)}</li>`).join('')}</ul>`;
}

const dp = () => ui.dataplane || {};

const DIAGNOSTIC_PANELS = [
  {
    id: 'policy', title: '目的策略', tabs: ['routes', 'containers'], render: policyBody,
    attention: () => !consistency().aligned || !!ui.reconcile?.last_error,
  },
  {
    id: 'flow', title: '链路剖面', tabs: ['routes', 'config'], render: flowBody,
    attention: () => ['dropped', 'denied', 'dial_errors'].some(k => (dp().stats || {})[k] > 0),
  },
  {
    id: 'capabilities', title: '能力状态', tabs: ['config', 'containers'], render: capabilitiesBody,
    attention: () => !ui.vm?.vm_reachable || !!dp().echo_relay_off,
  },
  {
    id: 'gateway', title: '网桥网关（容器跨网段互通）', tabs: ['config', 'containers'],
    render: gatewayBody, visible: () => !!dp().gateway,
    attention: () => {
      const gw = dp().gateway;
      return !!gw && (!gw.running || Object.keys(gw.errors || {}).length > 0 ||
        (gw.pairs || []).some(p => p.state === 'rejected' || p.state === 'forwarded'));
    },
  },
  { id: 'boundaries', title: '已知边界', tabs: ['config'], render: boundariesBody },
];

function panelsFor(tab) {
  return DIAGNOSTIC_PANELS.filter(p => p.tabs.includes(tab) && (p.visible?.() ?? true));
}

function attentionCount(tab) {
  return panelsFor(tab).filter(p => p.attention?.()).length;
}

export function renderDiagnostics() {
  const panels = panelsFor(ui.tab).map(p => panel(p.title, p.render(), `panelDiag-${p.id}`)).join('');
  return `<div class="diag-head">` +
    `<button class="diag-toggle" id="diagToggle" data-act="toggle-diagnostics" ` +
    `aria-expanded="false" aria-controls="diagPanels" aria-label="展开诊断面板">` +
    `<span class="diag-toggle-icon" aria-hidden="true">◧</span><span class="diag-toggle-text">诊断</span></button>` +
    `<div class="diag-summary">` +
    `<span class="diag-chip" data-live="health.dp"></span>` +
    `<span class="diag-chip" data-live="health.vm"></span>` +
    `<span class="diag-chip" data-live="health.pending"></span></div>` +
    `<span class="diag-attention" id="diagAttention" hidden></span>` +
    `<span class="diag-dot" aria-hidden="true"></span></div>` +
    `<div class="diag-panels" id="diagPanels" hidden>${panels}</div>`;
}

// Drawer state is local UI state, not part of any region key: syncing it never
// rebuilds markup, so a poll cannot close the rail or lose its scroll position.
export function syncDiagnosticsDrawer() {
  const aside = document.getElementById('diagnostics');
  if (!aside) return;
  const attention = attentionCount(ui.tab);
  if (!ui.diagUserSet) ui.diagOpen = attention > 0;
  const open = !!ui.diagOpen;
  aside.classList.toggle('is-open', open);
  aside.dataset.attention = attention > 0 ? 'true' : 'false';
  const toggle = document.getElementById('diagToggle');
  if (toggle) {
    toggle.setAttribute('aria-expanded', String(open));
    toggle.setAttribute('aria-label', open ? '收起诊断面板' : '展开诊断面板');
  }
  const body = document.getElementById('diagPanels');
  if (body) body.hidden = !open;
  const count = document.getElementById('diagAttention');
  if (count) { count.textContent = attention ? String(attention) : ''; count.hidden = !attention; }
}
