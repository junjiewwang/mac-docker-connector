// The layout is a registry of independently-rendered areas. Each region owns
// its structure key, markup, scroll container and post-render lifecycle, so
// app.js only orchestrates: adding an area means adding one entry here.
import { ui, stable } from './core.js';
import { renderRoutes, renderConfig, renderContainers, topologyData } from './views.js';
import { subnetOptions } from './model.js';
import { signal } from './signal.js';
import { renderDiagnostics } from './diagnostics.js';
import { syncTopology, destroyTopology } from './topology.js';

const TAB_VIEWS = { routes: renderRoutes, config: renderConfig, containers: renderContainers };

export const TAB_IDS = Object.keys(TAB_VIEWS);

// Backend builds some lists from maps, so their order changes between polls
// without anything actually changing.
function sorted(list, by) { return [...(list || [])].map(by).sort(); }

// One place for the shape inputs; a region picks only what its markup uses.
export function shape() {
  const dp = ui.dataplane || {}, gw = dp.gateway || {};
  return {
    tab: ui.tab,
    dp: dp.dataplane,
    off: dp.echo_relay_off || '',
    prefixes: sorted(dp.destinations, String),
    gateway: [gw.running,
      sorted(gw.pairs, p => `${p.from}|${p.to}|${p.state}|${p.since}|${p.testing}|${p.evidence}`),
      sorted(gw.bridges, b => `${b.name}|${b.address}|${(b.destinations || []).join(',')}`),
      gw.reprobe, gw.errors],
    dropFlags: [!!dp.stats?.dropped, !!dp.stats?.denied, !!dp.stats?.dial_errors],
    confRoutes: sorted(ui.config?.routes, r => `${r.network}|${r.expose}`),
    confOther: [ui.config?.iptables, ui.config?.tokens, ui.config?.proxies, ui.config?.hosts, ui.config?.expose],
    sysRoutes: sorted(ui.status?.routes?.routes, r => `${r.network}|${r.status}`),
    containers: sorted(ui.containers?.containers, c => `${c.name}|${c.address}|${c.status}`),
    containerError: ui.containers?.error || '',
    dns: [ui.dns?.enabled, ui.dns?.listening, ui.dns?.start_error],
    reconcile: [ui.reconcile?.last_error, sorted(ui.reconcile?.unresolved, String)],
    discover: ui.discover,
    fixResult: ui.fixResult,
    rawOpen: ui.rawOpen,
    raw: ui.rawOpen ? ui.raw : '',
    advancedOpen: ui.advancedOpen,
    search: ui.tab === 'containers' ? ui.search : '',
    subnets: sorted(ui.subnets?.options, o => `${o.cidr}|${o.source}|${o.label}`),
    subnetsVMError: ui.subnets?.vm_error || '',
    picks: [ui.forms.cfgIptA || '', ui.forms.cfgIptB || ''],
    vm: ui.vm?.vm_reachable,
  };
}

const DIAGNOSTIC_SHAPE = ['tab', 'dp', 'off', 'prefixes', 'gateway', 'dropFlags',
  'confRoutes', 'sysRoutes', 'dns', 'reconcile', 'vm'];
const pick = (s, keys) => Object.fromEntries(keys.map(k => [k, s[k]]));

export const REGIONS = [
  {
    id: 'signal',
    // A strip of decisive numbers: only identity and the health class shape it.
    key: s => stable([s.dp, s.vm]),
    render: () => signal(),
  },
  {
    id: 'view',
    scroll: true,
    key: s => stable(s),
    render: () => (TAB_VIEWS[ui.tab] || TAB_VIEWS.routes)(),
    // The topology belongs to the config view; mount runs only on a rebuild.
    mount: (el, ctx) => {
      const canvas = ui.tab === 'config' ? el.querySelector('#topoCanvas') : null;
      if (!canvas) { destroyTopology(); return; }
      syncTopology(canvas, topologyData(ui.config?.iptables || [], subnetOptions()), ctx.reprobe);
    },
  },
  {
    id: 'diagnostics',
    scroll: true,
    key: s => stable(pick(s, DIAGNOSTIC_SHAPE)),
    render: () => renderDiagnostics(),
  },
];
