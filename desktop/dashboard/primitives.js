// Shared HTML fragments. Data goes through esc(); only these literals are
// markup. Kept separate from the views so a new panel or tab reuses them.
import { ui, esc, table } from './core.js';

export function value(id, fallback = '') {
  const typed = ui.forms[id];
  return typed === undefined ? fallback : typed;
}

export function input(id, fallback, placeholder, extra = '') {
  return `<input id="${id}" data-field="${id}" value="${esc(value(id, fallback))}" placeholder="${esc(placeholder)}" ${extra}>`;
}

export function panel(title, body, id = '', note = '') {
  return `<div class="panel"${id ? ` id="${esc(id)}"` : ''}><div class="panel-head"><h2 class="panel-title">${esc(title)}</h2>` +
    (note ? `<span class="panel-note">${esc(note)}</span>` : '') + `</div>${body}</div>`;
}

export function signalCell(label, body, cls = '') {
  return `<div class="signal-cell ${cls}"><div class="signal-label">${esc(label)}</div>${body}</div>`;
}

export function rosterEmpty(title, hint) {
  return `<div class="empty roster-empty"><div class="empty-title">${esc(title)}</div>` +
    (hint ? `<div class="empty-hint">${esc(hint)}</div>` : '') + `</div>`;
}

export function configRows(rows, columns, rowFn, cls = '') {
  return rows.length ? table(columns, rows.map(rowFn), cls) : '';
}

// A combobox: the native popup is drawn by the OS and can neither be styled
// nor searched, so the field is an input with its own listbox (app.js patches).
export function selectField(id, options, selected, placeholder, exclude = '') {
  return `<div class="select-wrap" data-combo="${id}" data-exclude="${esc(exclude)}">` +
    `<label class="pair-kicker" for="${id}">${esc(placeholder)}</label>` +
    `<div class="combo-input">` +
    `<input id="${id}" data-field="${id}" data-combo-input="${id}" type="text" role="combobox" ` +
    `aria-expanded="false" aria-controls="${id}-list" aria-autocomplete="list" aria-label="${esc(placeholder)}" ` +
    `autocomplete="off" spellcheck="false" value="${esc(options.length ? selected : '')}" placeholder="${esc(placeholder)}">` +
    `<span class="combo-icon" aria-hidden="true"></span></div>` +
    `<ul class="combo-list" id="${id}-list" role="listbox" aria-label="${esc(placeholder)}候选网段" hidden></ul></div>`;
}

export function flags(rows) {
  return rows.map(([k, liveKey]) =>
    `<div class="flag"><span>${esc(k)}</span><span data-live="${esc(liveKey)}"></span></div>`).join('');
}

export function flowNode(mark, name, note, liveKey, cls = '', act = '') {
  const label = act
    ? `<button class="link-btn" data-act="${esc(act)}">${esc(name)}</button>`
    : esc(name);
  return `<div class="flow-node"><span class="flow-mark">${esc(mark)}</span>` +
    `<span class="flow-name">${label}<small>${esc(note)}</small></span>` +
    `<span class="flow-value ${cls}" data-live="${esc(liveKey)}"></span></div><div class="flow-axis"></div>`;
}
