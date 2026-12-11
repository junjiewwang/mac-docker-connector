import { ui, setHTML, toast, patchLive, normalized, stable, HISTORY_LIMIT } from './core.js';
import { api } from './api.js';
import * as views from './views.js';

const RENDERERS = {
  routes: views.renderRoutes,
  config: views.renderConfig,
  containers: views.renderContainers,
};
const REFRESH_MS = 15000;
let timer = null;
let announced = '';

function val(id) {
  const typed = ui.forms[id];
  return typed === undefined ? (document.getElementById(id)?.value ?? '') : typed;
}

// A structural re-render is the only thing that can cost focus or scroll
// position; keep both around and put them back afterwards.
function preserve(fn) {
  const view = document.getElementById('view'), diag = document.getElementById('diagnostics');
  const scroll = { view: view.scrollTop, diag: diag.scrollTop };
  const active = document.activeElement;
  const focus = active && active.id ? { id: active.id, start: active.selectionStart, end: active.selectionEnd } : null;
  fn();
  view.scrollTop = scroll.view;
  diag.scrollTop = scroll.diag;
  if (focus) {
    const again = document.getElementById(focus.id);
    if (again) {
      again.focus();
      if (focus.start !== undefined && again.setSelectionRange) again.setSelectionRange(focus.start, focus.end ?? focus.start);
    }
  }
}

function render(structure = false) {
  if (structure) {
    preserve(() => {
      setHTML(document.getElementById('signal'), views.signal());
      setHTML(document.getElementById('view'), (RENDERERS[ui.tab] || views.renderRoutes)());
      setHTML(document.getElementById('diagnostics'), views.renderDiagnostics());
    });
  }
  patchLive(views.liveValues());
  document.querySelectorAll('.nav-btn[data-tab]').forEach(b => {
    const active = b.dataset.tab === ui.tab;
    b.classList.toggle('active', active);
    if (b.getAttribute('aria-selected') !== String(active)) b.setAttribute('aria-selected', String(active));
  });
  const vm = document.getElementById('vmStatus');
  const vmText = `VM: ${ui.vm?.vm_reachable ? 'online' : 'offline'}`;
  if (vm.textContent !== vmText) vm.textContent = vmText;
  const say = `数据面 ${ui.dataplane?.dataplane || 'unknown'}，VM ${ui.vm?.vm_reachable ? '在线' : '离线'}`;
  if (say !== announced) { announced = say; document.getElementById('announcer').textContent = say; }
}

// Only these shape changes require new markup; everything else is a text patch.
// Lists are sorted: the backend builds some of them from maps, so their order
// changes between polls without anything having actually changed.
function sorted(list, by) {
  return [...(list || [])].map(by).sort();
}
function structureKey() {
  return stable({
    tab: ui.tab,
    dp: ui.dataplane?.dataplane,
    off: ui.dataplane?.echo_relay_off || '',
    prefixes: sorted(ui.dataplane?.destinations, String),
    confRoutes: sorted(ui.config?.routes, r => `${r.network}|${r.expose}`),
    gateway: [ui.dataplane?.gateway?.running,
      sorted(ui.dataplane?.gateway?.pairs, p => `${p.from}|${p.to}|${p.state}|${p.since}|${p.testing}|${p.evidence}`),
      sorted(ui.dataplane?.gateway?.bridges, b => `${b.name}|${b.address}|${(b.destinations || []).join(',')}`),
      ui.dataplane?.gateway?.reprobe, ui.dataplane?.gateway?.errors],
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
  });
}

function sampleCounters() {
  const s = ui.dataplane?.stats;
  if (!s) return;
  const last = ui.history[ui.history.length - 1];
  if (last && last.in === (s.in || 0) && last.out === (s.out || 0)) return;
  ui.history.push({ t: Date.now(), in: s.in || 0, out: s.out || 0 });
  if (ui.history.length > HISTORY_LIMIT) ui.history.shift();
}

function warnOnce(message) {
  const now = Date.now();
  if (ui.lastToast.message === message && now - ui.lastToast.at < 60000) return;
  ui.lastToast = { message, at: now };
  toast(message, 'error');
}

async function load() {
  const jobs = [
    ['status', api.status()],
    ['vm', api.vmStatus()],
    ['vmHealth', api.vmHealth()],
    ['dns', api.dnsStatus()],
    ['dataplane', api.dataplane()],
    ['reconcile', api.reconcileStatus()],
    ['containers', api.containers()],
    ['config', api.config()],
  ];
  const optional = new Set(['dataplane', 'vm', 'vmHealth', 'reconcile', 'dns', 'containers', 'config']);
  const results = await Promise.allSettled(jobs.map(([, p]) => p));
  const data = {};
  results.forEach((r, i) => {
    const key = jobs[i][0];
    if (r.status === 'fulfilled') {
      ui[key] = r.value;
      data[key] = r.value;
    } else if (!optional.has(key)) {
      ui[key] = null;
      data[key] = null;
    }
  });
  sampleCounters();
  ui.loading = false;
  ui.error = results[0].status === 'rejected' ? `状态获取失败：${results[0].reason.message}` : '';
  const norm = normalized(data);
  const changed = norm !== ui.prevNorm;
  ui.prevNorm = norm;
  if (changed) {
    const key = structureKey();
    render(key !== ui.structKey);
    ui.structKey = key;
    const live = document.querySelector('.live');
    if (live) { live.classList.remove('pulse'); void live.offsetWidth; live.classList.add('pulse'); }
  }
  if (ui.error) warnOnce(ui.error);
  const clock = new Date().toLocaleTimeString();
  const el = document.getElementById('lastUpdate');
  if (el.textContent !== clock) el.textContent = clock;
}

async function run(action) {
  try {
    const data = await action();
    toast(data?.message || '已保存', data?.ok === false ? 'error' : 'success');
    ui.forms = {};
    ui.discover = null;
    await load();
    return data;
  } catch (e) {
    toast(`操作失败：${e.message}`, 'error');
    return null;
  }
}

const actions = {
  refresh: () => load(),
  'fix-routes': async () => {
    try {
      const data = await api.fixRoutes();
      ui.fixResult = `修复结果：成功 ${data.fixed} 条，失败 ${data.failed} 条` +
        (data.details?.length ? `\n${data.details.join('\n')}` : '');
      toast(`修复完成：${data.fixed} 条路由已添加`, 'success');
      await load();
    } catch (e) { toast(`修复失败：${e.message}`, 'error'); }
  },
  'add-route': () => run(() => api.route('POST', val('cfgRoute').trim(), !!ui.forms.cfgRouteExpose)),
  'del-route': el => run(() => api.route('DELETE', el.dataset.network)),
  'add-iptables': () => run(() => api.iptables('POST', val('cfgIptA').trim(), val('cfgIptB').trim())),
  'del-iptables': el => run(() => api.iptables('DELETE', el.dataset.a, el.dataset.b)),
  'save-expose': () => run(() => api.expose(val('cfgExpose').trim())),
  'add-token': () => run(() => api.token('POST', val('cfgTokenName').trim(), val('cfgTokenIp').trim())),
  'del-token': el => run(() => api.token('DELETE', el.dataset.name)),
  'save-hosts': () => run(() => api.hosts(val('cfgHosts').trim())),
  'add-proxy': () => run(() => api.proxy('POST', val('cfgProxy').trim())),
  'del-proxy': el => run(() => api.proxy('DELETE', el.dataset.rule)),
  'save-basic': () => run(() => api.basic(val('cfgLogLevel'), val('cfgPong') === 'on')),
  discover: async () => {
    try { ui.discover = await api.discover(); render(true); }
    catch (e) { toast(`发现失败：${e.message}`, 'error'); }
  },
  'add-discovered': el => run(() => api.route('POST', el.dataset.network, false)),
  'save-container-dns': () => {
    const port = Number(val('cfgDNSPort')) || 0;
    return run(() => api.containerDNS(val('cfgDNSSuffix').trim(), port));
  },
  'disable-container-dns': () => run(() => api.containerDNS('', 0)),
  'toggle-advanced': () => { ui.advancedOpen = !ui.advancedOpen; render(true); },
  'clear-search': () => {
    ui.search = '';
    ui.forms.search = '';
    render(true);
    document.querySelector('[data-field="search"]')?.focus();
  },
  'gateway-reprobe': el => run(async () => {
    const r = await api.gatewayReprobe(el.dataset.from, el.dataset.to);
    return { ok: r.ok !== false, message: `已安排复测 ${(r.pairs || []).length} 个网段对：各自的下一个连接会重新检验内核` };
  }),
  'goto-routes': () => {
    switchTab('config');
    const panel = document.getElementById('panelRoutes');
    if (panel) panel.scrollIntoView({ block: 'start', behavior: 'smooth' });
  },
  'toggle-raw': async () => {
    ui.rawOpen = !ui.rawOpen;
    if (ui.rawOpen && ui.raw === null) {
      try { ui.raw = (await api.raw()).content || ''; }
      catch (e) { ui.raw = `// 加载失败: ${e.message}`; }
    }
    render(true);
  },
  'load-raw': async () => {
    try {
      ui.raw = (await api.raw()).content || '';
      ui.forms.cfgRaw = ui.raw;
      render(true);
    } catch (e) { toast(`加载失败：${e.message}`, 'error'); }
  },
  'save-raw': () => run(() => api.saveRaw(val('cfgRaw'))),
  'copy-name': async el => {
    try {
      await navigator.clipboard.writeText(el.dataset.name);
      toast(`已复制 ${el.dataset.name}`, 'success');
    } catch (e) { toast(`复制失败：${e.message}`, 'error'); }
  },
};

function switchTab(tab) {
  if (!RENDERERS[tab]) return;
  ui.tab = tab;
  ui.forms = {};
  render(true);
  load();
}

document.getElementById('app').addEventListener('click', e => {
  const tab = e.target.closest('[data-tab]');
  if (tab) { switchTab(tab.dataset.tab); return; }
  const el = e.target.closest('[data-act]');
  if (!el) return;
  const action = actions[el.dataset.act];
  if (action) action(el);
});

// ARIA tablist: arrow keys move between tabs, Tab still leaves the list.
document.querySelector('.rail').addEventListener('keydown', e => {
  if (!['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown'].includes(e.key)) return;
  const tabs = [...document.querySelectorAll('.nav-btn[data-tab]')];
  const i = tabs.findIndex(t => t.dataset.tab === ui.tab);
  if (i < 0) return;
  e.preventDefault();
  const step = e.key === 'ArrowLeft' || e.key === 'ArrowUp' ? -1 : 1;
  const next = tabs[(i + step + tabs.length) % tabs.length];
  next.focus();
  switchTab(next.dataset.tab);
});

document.getElementById('app').addEventListener('input', e => {
  const el = e.target.closest('[data-field]');
  if (!el) return;
  const id = el.dataset.field;
  ui.forms[id] = el.type === 'checkbox' ? el.checked : el.value;
  if (id === 'search') {
    ui.search = el.value;
    render(true);
    const again = document.querySelector('[data-field="search"]');
    if (again) { again.focus(); again.setSelectionRange(ui.search.length, ui.search.length); }
  }
});

document.getElementById('app').addEventListener('change', e => {
  const el = e.target.closest('select[data-field], input[type=checkbox][data-field]');
  if (el) ui.forms[el.dataset.field] = el.type === 'checkbox' ? el.checked : el.value;
});

function startPolling() {
  if (timer) return;
  timer = setInterval(load, REFRESH_MS);
}
function stopPolling() {
  clearInterval(timer);
  timer = null;
}
document.addEventListener('visibilitychange', () => {
  if (document.hidden) stopPolling();
  else { startPolling(); load(); }
});

const app = document.getElementById('app');
app.classList.add('is-entering');
render(true);
load();
startPolling();
setTimeout(() => app.classList.remove('is-entering'), 600);
