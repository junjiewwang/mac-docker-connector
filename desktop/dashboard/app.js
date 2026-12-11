import { ui, esc, setHTML, toast, patchLive, normalized, overlaps, HISTORY_LIMIT } from './core.js';
import { api } from './api.js';
import { subnetOptions, liveValues } from './model.js';
import { syncDiagnosticsDrawer } from './diagnostics.js';
import { REGIONS, TAB_IDS, shape } from './regions.js';

const REFRESH_MS = 15000;
let timer = null;
let announced = '';
const regionKeys = {};
const regionContext = {
  reprobe: (from, to) => actions['gateway-reprobe']({ dataset: { from, to } }),
};

function val(id) {
  const typed = ui.forms[id];
  return typed === undefined ? (document.getElementById(id)?.value ?? '') : typed;
}

// A structural re-render is the only thing that can cost focus or scroll
// position; keep both around and put them back afterwards. Scrollable regions
// come from the registry, so a new one is covered without touching this function.
function preserve(fn) {
  const scroll = REGIONS.filter(r => r.scroll).map(r => {
    const el = document.getElementById(r.id);
    return [el, el?.scrollTop ?? 0];
  });
  const active = document.activeElement;
  const focus = active && active.id ? { id: active.id, start: active.selectionStart, end: active.selectionEnd } : null;
  fn();
  for (const [el, top] of scroll) if (el) el.scrollTop = top;
  if (focus) {
    const again = document.getElementById(focus.id);
    if (again) {
      again.focus();
      if (focus.start !== undefined && again.setSelectionRange) again.setSelectionRange(focus.start, focus.end ?? focus.start);
    }
  }
}

// Each region rebuilds only when its own key changes; a tab switch therefore
// never touches the global signal band, and a poll that changes nothing calls
// no setHTML at all. Every render patches live values inside each region.
function render() {
  const s = shape();
  preserve(() => {
    for (const region of REGIONS) {
      const key = region.key(s);
      if (key === regionKeys[region.id]) continue;
      const el = document.getElementById(region.id);
      if (!el) continue;
      setHTML(el, region.render());
      region.mount?.(el, regionContext);
      regionKeys[region.id] = key;
    }
    syncDiagnosticsDrawer();
  });
  const values = liveValues();
  for (const region of REGIONS) {
    const el = document.getElementById(region.id);
    if (el) patchLive(values, el);
  }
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
    ['subnets', api.subnets()],
    ['config', api.config()],
  ];
  const optional = new Set(['dataplane', 'vm', 'vmHealth', 'reconcile', 'dns', 'containers', 'subnets', 'config']);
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
    render();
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
  'toggle-diagnostics': () => {
    ui.diagOpen = !ui.diagOpen;
    ui.diagUserSet = true;
    syncDiagnosticsDrawer();
  },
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
    try { ui.discover = await api.discover(); await load(); }
    catch (e) { toast(`发现失败：${e.message}`, 'error'); }
  },
  'add-discovered': el => run(() => api.route('POST', el.dataset.network, false)),
  'save-container-dns': () => {
    const port = Number(val('cfgDNSPort')) || 0;
    return run(() => api.containerDNS(val('cfgDNSSuffix').trim(), port));
  },
  'disable-container-dns': () => run(() => api.containerDNS('', 0)),
  'toggle-advanced': () => { ui.advancedOpen = !ui.advancedOpen; render(); },
  'clear-search': () => {
    ui.search = '';
    ui.forms.search = '';
    render();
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
    render();
  },
  'load-raw': async () => {
    try {
      ui.raw = (await api.raw()).content || '';
      ui.forms.cfgRaw = ui.raw;
      render();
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
  if (!TAB_IDS.includes(tab)) return;
  ui.tab = tab;
  ui.forms = {};
  render();
  load();
}

document.getElementById('app').addEventListener('click', e => {
  if (!e.target.closest?.('[data-combo]') && ui.combo.open) {
    const id = ui.combo.open;
    closeCombo(id, document.getElementById(id));
  }
  const icon = e.target.closest('.combo-icon');
  if (icon) {
    const wrap = icon.closest('[data-combo]');
    const id = wrap?.dataset.combo;
    const input = document.getElementById(id);
    if (ui.combo.open === id) closeCombo(id, input);
    else { input?.focus(); openCombo(id, input); }
    return;
  }
  const option = e.target.closest('.combo-option[aria-disabled="false"]');
  if (option) {
    selectCombo(option.closest('[data-combo]')?.dataset.combo, option.dataset.value);
    return;
  }
  const tab = e.target.closest('[data-tab]');
  if (tab) { switchTab(tab.dataset.tab); return; }
  const el = e.target.closest('[data-act]');
  if (!el) return;
  const action = actions[el.dataset.act];
  if (action) action(el);
});

// Searchable combobox: the listbox is patched on its own, never as part of
// #view, so typing/being open cannot disturb the polling render path.
function comboCandidates(id) {
  const exclude = id === 'cfgIptB' ? (ui.forms.cfgIptA || '') : '';
  const q = String(ui.combo.query[id] || '').toLowerCase();
  return subnetOptions()
    .filter(o => `${o.cidr} ${o.source} ${o.label || ''}`.toLowerCase().includes(q))
    .map(o => ({ ...o, disabled: overlaps(exclude, o.cidr) }));
}

function patchCombo(id, input) {
  const list = document.getElementById(`${id}-list`);
  if (!list) return;
  const open = ui.combo.open === id;
  list.hidden = !open;
  if (input) input.setAttribute('aria-expanded', String(open));
  if (!open) {
    if (input) input.removeAttribute('aria-activedescendant');
    return;
  }
  const candidates = comboCandidates(id);
  const groups = new Map();
  for (const o of candidates) {
    if (!groups.has(o.source)) groups.set(o.source, []);
    groups.get(o.source).push(o);
  }
  let html = '', n = 0, activeId = '';
  for (const [source, items] of groups) {
    html += `<li class="combo-group" role="presentation">${esc(source)}</li>`;
    for (const o of items) {
      const optId = `${id}-opt-${n++}`;
      if (ui.combo.active[id] === o.cidr) activeId = optId;
      html += `<li class="combo-option${o.disabled ? ' is-disabled' : ''}${o.cidr === ui.combo.active[id] ? ' is-active' : ''}" ` +
        `id="${optId}" role="option" data-value="${esc(o.cidr)}" aria-selected="${o.cidr === (ui.forms[id] || '')}" aria-disabled="${o.disabled}">` +
        `<span class="combo-cidr">${esc(o.cidr)}</span>` +
        `<span class="combo-meta">${esc(o.source)}${o.label ? ` · ${esc(o.label)}` : ''}${o.disabled ? ' · 重叠' : ''}</span></li>`;
    }
  }
  if (!candidates.length) html = `<li class="combo-empty" role="presentation">无匹配网段</li>`;
  setHTML(list, html);
  if (input) {
    if (activeId) input.setAttribute('aria-activedescendant', activeId);
    else input.removeAttribute('aria-activedescendant');
  }
}

function openCombo(id, input) {
  ui.combo.open = id;
  patchCombo(id, input);
}

function closeCombo(id, input) {
  ui.combo.open = null;
  ui.combo.query[id] = '';
  ui.combo.active[id] = '';
  if (input) input.value = ui.forms[id] || '';
  patchCombo(id, input);
}

function selectCombo(id, value) {
  if (!value) return;
  ui.forms[id] = value;
  ui.combo.open = null;
  ui.combo.query[id] = '';
  ui.combo.active[id] = '';
  if (id === 'cfgIptA' && overlaps(value, ui.forms.cfgIptB || '')) ui.forms.cfgIptB = '';
  render();
  patchCombo(id, document.getElementById(id));
}

document.getElementById('app').addEventListener('focusin', e => {
  const input = e.target.closest?.('[data-combo-input]');
  if (input) openCombo(input.dataset.comboInput, input);
});
document.getElementById('app').addEventListener('keydown', e => {
  const input = e.target.closest?.('[data-combo-input]');
  if (!input) return;
  const id = input.dataset.comboInput;
  const items = [...document.querySelectorAll(`#${id}-list .combo-option[aria-disabled="false"]`)];
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    e.preventDefault();
    if (ui.combo.open !== id) openCombo(id, input);
    const at = items.findIndex(x => x.dataset.value === ui.combo.active[id]);
    const step = e.key === 'ArrowDown' ? 1 : -1;
    const next = items[(at + step + items.length) % Math.max(1, items.length)];
    if (next) { ui.combo.active[id] = next.dataset.value; patchCombo(id, input); }
  } else if (e.key === 'Enter') {
    e.preventDefault();
    const value = ui.combo.active[id] || items[0]?.dataset.value;
    if (value) selectCombo(id, value);
  } else if (e.key === 'Escape') {
    closeCombo(id, input);
  } else if (e.key === 'Tab') {
    ui.combo.open = null;
    patchCombo(id, input);
  }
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
  if (el.dataset.comboInput) {
    ui.combo.query[id] = el.value;
    ui.combo.active[id] = '';
    if (el.value === '') ui.forms[id] = '';
    openCombo(id, el);
    return;
  }
  ui.forms[id] = el.type === 'checkbox' ? el.checked : el.value;
  if (id === 'search') {
    ui.search = el.value;
    render();
    const again = document.querySelector('[data-field="search"]');
    if (again) { again.focus(); again.setSelectionRange(ui.search.length, ui.search.length); }
  }
});

document.getElementById('app').addEventListener('change', e => {
  const el = e.target.closest('select[data-field], input[type=checkbox][data-field]');
  if (!el) return;
  ui.forms[el.dataset.field] = el.type === 'checkbox' ? el.checked : el.value;
  // Subnet B's options depend on A: the same or an overlapping network is disabled.
  if (el.dataset.field === 'cfgIptA') {
    if (overlaps(ui.forms.cfgIptA || '', ui.forms.cfgIptB || '')) ui.forms.cfgIptB = '';
    render();
  }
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
render();
load();
startPolling();
setTimeout(() => app.classList.remove('is-entering'), 600);
