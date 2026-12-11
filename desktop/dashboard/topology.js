// Topology is the only module that owns Cytoscape.js. Data comes from views.js
// (topologyData); this module owns the graph instance, its stylesheet,
// deterministic layout, and the out-of-flow tooltip.
import cytoscape from './vendor/cytoscape.esm.min.mjs';
import { stable } from './core.js';

let cy = null;
let tooltip = null;
let container = null;
let rail = null;
let onReprobe = () => {};
let signature = '';
let anchor = null;
let listeners = [];
let observer = null;

const cssVar = name => getComputedStyle(document.documentElement).getPropertyValue(name).trim() || '#888';

function elementsOf(data) {
  const nodes = data.nodes.map(n => ({
    data: { id: n.cidr, label: n.index, index: n.index, detail: n.detail },
    position: n.position,
    classes: n.effective ? 'vm-effective' : '',
  }));
  const edges = data.edges.map(e => ({
    data: {
      id: e.id, source: e.from, target: e.to, label: e.label,
      detail: e.detail, from: e.from, to: e.to, reprobe: !!e.reprobe,
    },
    classes: `${e.connected ? '' : 'off '}state-${e.state}`,
  }));
  return [...nodes, ...edges];
}

function styleOf() {
  const surface = cssVar('--surface'), surface2 = cssVar('--surface-2');
  const dim = cssVar('--text-dim');
  const signal = cssVar('--signal'), caution = cssVar('--caution');
  const fault = cssVar('--fault'), faint = cssVar('--text-faint');
  return [
    {
      selector: 'node',
      style: {
        // A dot plus a small index; the CIDR lives in the fixed right-hand rail.
        'shape': 'ellipse', 'label': 'data(label)',
        'width': 12, 'height': 12,
        'background-color': surface2, 'border-color': faint, 'border-width': 2,
        'color': dim, 'font-family': 'IBM Plex Mono, monospace', 'font-size': 9,
        'text-valign': 'bottom', 'text-halign': 'center', 'text-margin-y': 5,
      },
    },
    { selector: 'node.vm-effective', style: { 'background-color': signal, 'border-color': signal } },
    { selector: 'node.is-active', style: { 'border-width': 3, 'border-color': signal } },
    {
      selector: 'edge',
      style: {
        'width': 2, 'curve-style': 'unbundled-bezier',
        // The distance is perpendicular to source→target. Reversed direction
        // edges with the same value therefore bow to opposite sides.
        'control-point-weights': [0.5], 'control-point-distances': [-34],
        'target-arrow-shape': 'triangle', 'target-arrow-color': faint,
        'arrow-scale': 0.9, 'line-color': faint, 'line-style': 'solid',
        'label': 'data(label)', 'color': dim, 'font-size': 9,
        'font-family': 'IBM Plex Mono, monospace',
        'text-rotation': 'autorotate', 'text-margin-y': -9,
        'text-background-color': surface, 'text-background-opacity': 0.9,
        'text-background-padding': '3px',
      },
    },
    {
      selector: 'edge.off',
      style: {
        'curve-style': 'straight', 'target-arrow-shape': 'none',
        'line-color': faint, 'line-style': 'dashed', 'width': 1.5, 'color': faint,
      },
    },
    { selector: 'edge.state-dropped', style: { 'color': signal, 'line-color': signal, 'target-arrow-color': signal } },
    { selector: 'edge.state-forwarded', style: { 'color': caution, 'line-color': caution, 'target-arrow-color': caution } },
    { selector: 'edge.state-rejected', style: { 'color': fault, 'line-color': fault, 'target-arrow-color': fault } },
    { selector: 'edge.state-untested', style: { 'color': faint, 'line-color': faint, 'target-arrow-color': faint, 'line-style': 'dashed' } },
  ];
}

function ensureTooltip() {
  if (tooltip) return tooltip;
  tooltip = document.createElement('div');
  tooltip.id = 'topoTooltip';
  tooltip.className = 'topo-tooltip';
  tooltip.setAttribute('role', 'tooltip');
  tooltip.hidden = true;
  document.body.appendChild(tooltip);
  return tooltip;
}

// Edges have no renderedPosition(); their midpoint is the anchor instead.
function anchorPoint() {
  if (!anchor || anchor.removed()) return null;
  return anchor.isNode() ? anchor.renderedPosition() : anchor.renderedMidpoint();
}

function placeTooltip() {
  if (!tooltip || tooltip.hidden || !container) return;
  const p = anchorPoint();
  if (!p) { hideTooltip(); return; }
  const r = container.getBoundingClientRect();
  const x = r.left + p.x, y = r.top + p.y;
  const w = tooltip.offsetWidth, h = tooltip.offsetHeight;
  let left = x + 14, top = y - h - 12;
  if (left + w > innerWidth - 8) left = x - w - 14;
  if (top < 8) top = y + 16;
  left = Math.max(8, Math.min(left, innerWidth - w - 8));
  top = Math.max(8, Math.min(top, innerHeight - h - 8));
  tooltip.style.transform = `translate(${left}px, ${top}px)`;
}

function showTooltip(ele) {
  const detail = ele.data('detail');
  if (!detail) { hideTooltip(); return; }
  const tip = ensureTooltip();
  anchor = ele;
  tip.textContent = detail;
  tip.hidden = false;
  container.setAttribute('aria-describedby', tip.id);
  placeTooltip();
}

function hideTooltip() {
  anchor = null;
  if (tooltip) tooltip.hidden = true;
  if (container) container.removeAttribute('aria-describedby');
}

// The rail is markup owned by views.js; this module only finds it and toggles
// its highlight classes. No graph state is duplicated here.
function findRail() {
  return container?.closest('.topo')?.querySelector('.topo-rail') || null;
}

function setActive(cidr) {
  if (cy) cy.nodes().removeClass('is-active');
  if (cidr && cy) cy.getElementById(cidr).addClass('is-active');
  rail?.querySelectorAll('.topo-rail-row').forEach(row =>
    row.classList.toggle('is-active', !!cidr && row.dataset.cidr === cidr));
}

// A collapsible rail changes the container width without changing the data.
// Refit deterministically so the graph stays centred after a layout change.
function reflow() {
  if (!cy) return;
  cy.resize();
  cy.layout({ name: 'preset', fit: true, padding: 22, animate: false }).run();
  placeTooltip();
}

function bind(c) {
  const onKey = e => { if (e.key === 'Escape') { hideTooltip(); setActive(null); } };
  const onReflow = () => placeTooltip();
  const onRailOver = e => setActive(e.target.closest?.('.topo-rail-row')?.dataset.cidr || null);
  const onRailOut = () => setActive(null);
  document.addEventListener('keydown', onKey);
  window.addEventListener('scroll', onReflow, true);
  window.addEventListener('resize', onReflow);
  rail?.addEventListener('mouseover', onRailOver);
  rail?.addEventListener('mouseout', onRailOut);
  listeners = [
    () => document.removeEventListener('keydown', onKey),
    () => window.removeEventListener('scroll', onReflow, true),
    () => window.removeEventListener('resize', onReflow),
    () => rail?.removeEventListener('mouseover', onRailOver),
    () => rail?.removeEventListener('mouseout', onRailOut),
  ];
  c.on('mouseover', 'node,edge', e => {
    showTooltip(e.target);
    setActive(e.target.isNode() ? e.target.id() : null);
  });
  c.on('mouseout', 'node,edge', () => { hideTooltip(); setActive(null); });
  c.on('tap', 'edge[?reprobe]', e => onReprobe(e.target.data('from'), e.target.data('to')));
  c.on('position', 'node', onReflow);
}

function destroy() {
  listeners.forEach(off => off());
  listeners = [];
  observer?.disconnect();
  observer = null;
  hideTooltip();
  if (cy) { cy.destroy(); cy = null; }
  container = null;
  rail = null;
  signature = '';
}

// syncTopology is called only on structural renders. The graph is reused;
// a poll that only changes counters never touches it.
export function syncTopology(el, data, reprobe) {
  if (!el || !data || data.empty) { destroy(); return; }
  onReprobe = reprobe || (() => {});
  const sig = stable(data);
  if (cy && container === el && sig === signature) return;
  signature = sig;
  const elements = elementsOf(data);
  if (!cy || container !== el) {
    destroy();
    container = el;
    rail = findRail();
    cy = cytoscape({
      container: el,
      elements,
      style: styleOf(),
      layout: { name: 'preset', fit: true, padding: 22, animate: false },
      minZoom: 0.5, maxZoom: 2,
      userZoomingEnabled: false, userPanningEnabled: false, autoungrabify: true,
      boxSelectionEnabled: false,
    });
    bind(cy);
    observer = new ResizeObserver(reflow);
    observer.observe(el);
  } else {
    hideTooltip();
    rail = findRail();
    cy.elements().remove();
    cy.add(elements);
    cy.layout({ name: 'preset', fit: true, padding: 22, animate: false }).run();
  }
}

export function destroyTopology() { destroy(); }
