// Small pieces the tabs of a session share: redrawing in place, things that
// open and close, references to tasks and facts, and tags.
//
// A click is handled where the tabs are (worktabs.js) from what an element
// says of itself, never by a closure over the session, so a piece that did not
// change can stay on the page while the session goes on:
//   data-ref="T4"     open it          data-turn="run"  at that turn
//   data-act="T4"     open it in Activity
//   data-tab="log"    go to a tab
import { h, S } from './core.js';
import { V } from './workstate.js';
import { wakeName, wakeTitle } from './session.js';
import { linked } from './web.js';

export const hhmm = (t) => (t == null ? '' : new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }));
export const hms = (t) => (t == null ? '' : new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }));
export const count = (n) => Number(n || 0).toLocaleString('en-GB');
export const kids = (xs) => [xs].flat(Infinity).filter((x) => x != null && x !== false && x !== '');

// place sets where an element is. The page allows no style attribute (its
// content policy), so it is set on the element.
export function place(el, css) { Object.assign(el.style, css); return el; }

// swap makes el hold the given nodes, touching only those that differ, so
// what the person is reading, typing in or has scrolled stays as it is.
const fieldsOf = (n) => (n.querySelectorAll ? [...(n.matches('input, textarea, select') ? [n] : []), ...n.querySelectorAll('input, textarea, select')] : []);
function same(o, n) {
  if (!o.isEqualNode(n)) return false;
  const a = fieldsOf(o), b = fieldsOf(n); // a field's value is not part of its markup
  return a.every((x, i) => x.value === b[i].value && x.checked === b[i].checked);
}
// A <details> with no key of its own that the person opened stays open.
function keepOpen(o, n) {
  if (!o.querySelectorAll || !n.querySelectorAll) return;
  const at = (x) => [...(x.matches('details') ? [x] : []), ...x.querySelectorAll('details')].filter((d) => !d.dataset.d);
  const was = at(o).filter((d) => d.open);
  if (!was.length) return;
  const words = (d) => (d.firstElementChild ? d.firstElementChild.textContent : '');
  for (const d of at(n)) if (!d.open && was.some((y) => words(y) === words(d))) d.open = true;
}
export function swap(el, nodes) {
  const next = kids(nodes).map((x) => (x instanceof Node ? x : document.createTextNode(String(x)))), old = [...el.childNodes];
  const act = document.activeElement, inside = act && act !== el && el.contains(act);
  const key = inside && act.closest('[data-k]') ? act.closest('[data-k]').dataset.k : null;
  const at = key && 'selectionStart' in act ? [act.selectionStart, act.selectionEnd] : null;
  const top = el.scrollTop, left = el.scrollLeft;
  const inner = new Map([...el.querySelectorAll('[data-scroll]')].map((x) => [x.dataset.scroll, [x.scrollTop, x.scrollLeft]]));
  next.forEach((n, i) => {
    const o = old[i];
    if (!o) el.append(n);
    else { keepOpen(o, n); if (!same(o, n)) o.replaceWith(n); }
  });
  for (const o of old.slice(next.length)) o.remove();
  el.scrollTop = top; el.scrollLeft = left;
  for (const x of el.querySelectorAll('[data-scroll]')) { const s = inner.get(x.dataset.scroll); if (s) { x.scrollTop = s[0]; x.scrollLeft = s[1]; } }
  if (key && !el.contains(document.activeElement)) {
    const f = [...el.querySelectorAll('[data-k]')].find((x) => x.dataset.k === key);
    if (f) { f.focus({ preventScroll: true }); if (at) try { f.setSelectionRange(at[0], at[1]); } catch (e) { /* not a text field */ } }
  }
}

// opened says whether something that opens is open: as the person left it, or
// as it starts.
export const opened = (key, start) => (V.det.has(key) ? V.det.get(key) : !!start);

// opener is a <details> whose state outlives a redraw. body is called only
// once it is open.
export function opener(key, cls, head, body, start) {
  const on = opened(key, start);
  const el = h('details', { class: cls, open: on, data: { d: key } });
  const fill = () => { if (el.childNodes.length < 2) for (const x of kids(body())) el.append(x instanceof Node ? x : String(x)); };
  head.addEventListener('click', (e) => { if (e.target.closest('a, button, input, select, textarea')) return; V.det.set(key, !el.open); if (!el.open) fill(); });
  head.dataset.k = 'd:' + key;
  el.append(head);
  if (on) fill();
  return el;
}

// long is a long text cut to its start, with a button to read all of it.
export function long(key, text, cls) {
  const s = String(text || '');
  if (s.length <= 330) return h('div', { class: cls }, linked(s));
  const on = opened(key, false);
  return h('div', null, h('div', { class: cls + (on ? '' : ' wt-clip') }, linked(s)),
    h('button', { type: 'button', class: 'linkbtn wt-sub', data: { opens: key, k: 'long:' + key }, 'aria-expanded': on ? 'true' : 'false' }, on ? 'Show less' : 'Show all of it'));
}

export const STATUS = { open: 'open', claimed: 'in hand', waiting: 'waiting', done: 'done', failed: 'failed', dropped: 'dropped', invalidated: 'invalidated' };
export const statusTag = (t) => h('span', { class: 'wk-st st-' + t.status }, STATUS[t.status] || t.status);
export const plannerTag = () => h('span', { class: 'wk-st wt-planner' }, 'planner');

// derived marks what the session did not record and the page worked out.
export const derived = (why) => h('span', { class: 'wt-derived', title: why, tabindex: '0' }, 'worked out');

// ref is an id that opens what it names. cls: made, used or none.
export function ref(id, cls, turn) {
  const m = V.m, t = m.T.get(id), f = m.F.get(id), w = m.W.get(id);
  const tip = t ? t.title : f ? f.head : w ? `${wakeName(m, w)}: ${wakeTitle(w)}` : null;
  if (!t && !f && !w && !m.A.has(id) && !m.R.has(id)) return h('span', null, id); // not here: only its name
  return h('button', { type: 'button', class: 'wt-ref' + (cls ? ' ' + cls : ''), data: { ref: id, ...(turn ? { turn } : {}), ...(tip ? { tip } : {}) } }, id);
}
export const list = (nodes) => nodes.flatMap((n, i) => (i ? [', ', n] : [n]));
export const refs = (ids, cls) => list(ids.map((id) => ref(id, cls)));

export const sec = (title, note, ...body) => [h('h3', { class: 'wt-h' }, title, note ? h('span', null, note) : null), ...body];
export const line = (...body) => h('div', { class: 'wt-line' }, body);
export const sub = (...body) => h('div', { class: 'wt-sub' }, body);
export function bar(n, of, cls) {
  return h('div', { class: 'wt-bar' + (cls ? ' ' + cls : '') + (of && n >= of ? ' full' : '') }, place(h('i'), { width: `${of ? Math.min(100, Math.max(0, 100 * n / of)) : 0}%` }));
}
export const lookBtn = (run, label, title) => h('button', { type: 'button', class: 'btn-ghost wk-look', data: { look: run }, title: title || 'Inspect this run: its calls, context and cost' }, label || 'Look inside');

// ---------- hover text ----------
let tip = null;
export function hoverText(root) {
  if (tip) return;
  tip = h('div', { class: 'wt-tip', hidden: true });
  document.body.append(tip);
  const hide = () => { tip.hidden = true; };
  root.addEventListener('pointermove', (e) => {
    const el = e.target.closest('[data-tip]');
    if (!el || e.buttons) { hide(); return; }
    if (tip.textContent !== el.dataset.tip) tip.textContent = el.dataset.tip;
    tip.hidden = false;
    const r = tip.getBoundingClientRect();
    tip.style.left = Math.max(4, Math.min(e.clientX + 14, window.innerWidth - r.width - 8)) + 'px';
    tip.style.top = (e.clientY + 18 + r.height > window.innerHeight ? Math.max(4, e.clientY - r.height - 12) : e.clientY + 18) + 'px';
  });
  root.addEventListener('pointerleave', hide);
  root.addEventListener('pointerdown', hide, true);
  document.addEventListener('scroll', hide, true);
  S.hideTip = hide;
}

// ---------- drag with the right button ----------
// Linux and Mac open the browser's menu when the button goes down, before
// anyone can tell a click from a drag. So a right press on a surface that is
// moved this way never opens it: held still, it does nothing.
let pressed = false, wired = false;
export function rightDrag(el, start, move) {
  if (!wired) {
    wired = true;
    window.addEventListener('pointerdown', () => { pressed = false; }, true);
    window.addEventListener('contextmenu', (e) => { if (pressed) e.preventDefault(); }, true);
  }
  let d = null;
  const own = (e) => { e.preventDefault(); e.stopImmediatePropagation(); }; // nothing else sees it: no hover, no selection
  const end = () => { d = null; el.classList.remove('rdrag'); };
  el.addEventListener('pointerdown', (e) => {
    if (e.button !== 2) return;
    own(e);
    pressed = true;
    d = { x: e.clientX, y: e.clientY, on: false, at: start() };
    el.setPointerCapture(e.pointerId);
  }, true);
  el.addEventListener('pointermove', (e) => {
    if (!d) return;
    if (!(e.buttons & 2)) { end(); return; }
    own(e);
    const dx = e.clientX - d.x, dy = e.clientY - d.y;
    if (!d.on && Math.hypot(dx, dy) < 4) return;
    if (!d.on) { d.on = true; el.classList.add('rdrag'); if (S.hideTip) S.hideTip(); }
    move(d.at, dx, dy);
  }, true);
  el.addEventListener('pointerup', (e) => { if (d) { own(e); end(); } }, true);
  for (const k of ['pointercancel', 'lostpointercapture']) el.addEventListener(k, end);
}
