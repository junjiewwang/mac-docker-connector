// Derived state. Every view reads the same selectors, so a figure has one
// definition and one meaning; nothing here writes to the DOM.
import { ui, fmt, rate, sparkline, canonicalCIDR } from './core.js';

export const statusLabels = {
  ok: 'OK', missing: 'MISSING', conflict: 'CONFLICT', wrong_gw: 'WRONG GW', extra: 'EXTRA',
};
export const containerResolvable = 'resolvable';
export const containerHostNetwork = 'host-network-no-address';
export const containerOutsideOfRouting = 'not-in-routed-network';
export const containerStatusLabels = {
  [containerResolvable]: '可解析',
  [containerHostNetwork]: 'host 网络无地址',
  [containerOutsideOfRouting]: '未在路由网段内',
};

// What the kernel does with a network pair's traffic, as the gateway saw it.
export const PAIR_STATES = {
  untested: ['未检验', 'muted'],
  dropped: ['内核丢弃 · 网关应答', 'ok'],
  forwarded: ['内核自己转发 · 网关不介入', 'warn'],
  rejected: ['内核拒绝 · 网关无效', 'error'],
};
export const SHORT_STATE = { dropped: '已应答', forwarded: '内核转发', rejected: '内核拒绝', untested: '未检验' };

// consistency joins three views of the same CIDR list: Mac config, Mac kernel
// routes (/api/status), and the VM's effective netstack prefixes.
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

// subnetOptions merges the sources the VM knows about, with the source shown
// on each option so a non-Docker prefix is never passed off as a bridge.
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

function activeSessions(stats) {
  return {
    tcp: Math.max(0, (stats.tcp_sessions || 0) - (stats.tcp_closed || 0)),
    udp: Math.max(0, (stats.udp_sessions || 0) - (stats.udp_closed || 0)),
  };
}

export function sampleRates() {
  return ui.history.map((h, i) => {
    if (i === 0) return 0;
    const dt = (h.t - ui.history[i - 1].t) / 1000;
    return dt > 0 ? Math.max(0, ((h.in || 0) - (ui.history[i - 1].in || 0)) / dt) : 0;
  });
}

// liveValues is the only source of the values patchLive writes. It is computed
// once per render; patchLive is scoped to one region at a time.
export function liveValues() {
  const c = ui.status?.connector || {};
  const dp = ui.dataplane || {};
  const s = dp.stats || {};
  const rec = ui.reconcile || {};
  const dns = ui.dns || {};
  const active = activeSessions(s);
  const inRate = rate('in'), outRate = rate('out');
  const points = /points="([^"]*)"/.exec(sparkline(sampleRates()))?.[1] || '';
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
    'health.dp': dp.dataplane || 'unknown',
    'health.vm': ui.vm?.vm_reachable ? 'VM 在线' : 'VM 离线',
    'health.pending': cons.aligned ? '策略已收敛' : `待收敛 ${cons.missing.length + cons.extra.length}`,
    sparkPoints: points,
  };
}
