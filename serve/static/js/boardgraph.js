// The Board tab: the tasks as notes, a column for each round of planning, with
// the facts each made under it. A green line leads from a task to a fact it
// made, a red string from a fact to each task that used it, and at the end to
// the answer that rests on it. The same as a list: the ledger.
import { h } from './core.js';
import { V, go } from './workstate.js';
import { plural, roundName, wakeName, flat, clip } from './session.js';
import { swap, place, hhmm, statusTag, ref, refs, derived, rightDrag } from './ui.js';
import { fateWords, carriedTag } from './taskpanel.js';

const store = {
  get(k, d) { try { const v = window.localStorage.getItem('af.board.' + k); return v == null ? d : JSON.parse(v); } catch (e) { return d; } },
  set(k, v) { try { window.localStorage.setItem('af.board.' + k, JSON.stringify(v)); } catch (e) { /* storage off */ } },
};
const B = { id: null, mode: store.get('mode', 'notes'), heads: true, hide: false, find: '', s: 0, x: 0, y: 0, moved: false, drag: false, late: false };
const G = { col: 292, tw: 214, th: 88, fw: 196, fh: 44, ind: 18, top: 112, pad: 24 };
const NS = 'http://www.w3.org/2000/svg';
const svg = (tag, attrs) => { const el = document.createElementNS(NS, tag); for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v); return el; };

// ---------- the graph ----------
// linksOf are the strings: made (task to fact), used (fact to task) and rests
// (fact to answer).
export function linksOf(m) {
  const out = [];
  for (const f of m.facts) if (m.T.has(f.task)) out.push({ kind: 'made', a: f.task, b: f.id });
  for (const t of m.tasks) for (const u of t.used) out.push({ kind: 'used', a: u.id, b: t.id });
  for (const a of m.answers) for (const f of a.rests) out.push({ kind: 'rests', a: f, b: a.id });
  return out;
}

// layoutOf places the notes: a column for each round, each task with its own
// facts under it. Tasks sit near the facts they used, so the strings stay
// short. The answer of a goal follows its last round.
export function layoutOf(m, hide) {
  const pos = new Map(), cols = [];
  const shown = (ids) => ids.filter((f) => !hide || m.F.get(f).used.length || m.F.get(f).answers.length);
  const size = (n) => G.th + 7 + n * (G.fh + 5) + 20, tall = [0];
  const units = (r) => [...r.tasks.map((t) => ({ id: t.id, facts: shown(t.made), used: t.used })), ...(shown(r.loose).length ? [{ id: null, facts: shown(r.loose), used: [] }] : [])];
  for (const r of m.rounds) tall.push(units(r).reduce((n, u) => n + size(u.facts.length), 0));
  const most = Math.max(...tall, 200);
  let c = 0;
  const put = (id, x, y, w, hh) => pos.set(id, { x, y, w, h: hh, c });
  const answersAfter = (goal) => { for (const a of m.answers.filter((x) => x.n === goal)) { const x = G.pad + c * G.col; put(a.id, x, G.top, G.tw, 132); cols.push({ a, x }); c++; } };
  m.rounds.forEach((r, i) => {
    const x = G.pad + c * G.col;
    const items = units(r).map((u, k) => {
      const ys = u.used.map((f) => pos.get(f.id)).filter(Boolean).map((p) => p.y + p.h / 2);
      return { u, k, want: ys.length ? ys.reduce((a, b) => a + b) / ys.length : null, h: size(u.facts.length) };
    });
    if (c) items.sort((a, b) => (a.want ?? 1e9) - (b.want ?? 1e9) || a.k - b.k);
    let y = G.top;
    for (const it of items) { y = Math.max(y, it.want == null ? y : it.want - G.th / 2); it.y = y; y += it.h; }
    const over = Math.max(0, y - (G.top + most));
    let floor = G.top;
    for (const it of items) { it.y = Math.max(floor, it.y - over); floor = it.y + it.h; }
    for (const it of items) {
      if (it.u.id) put(it.u.id, x, it.y, G.tw, G.th);
      it.u.facts.forEach((f, k) => put(f, x + G.ind, it.y + (it.u.id ? G.th + 7 : 0) + k * (G.fh + 5), G.fw, G.fh));
    }
    cols.push({ r, x });
    c++;
    const next = m.rounds[i + 1];
    if (!r.carried && (!next || next.goal !== r.goal)) answersAfter(r.goal);
  });
  for (const a of m.answers) if (!pos.has(a.id)) answersAfter(a.n);
  return { pos, cols, w: G.pad * 2 + Math.max(1, cols.length) * G.col, h: G.top + most + 20 };
}

const madePath = (a, b) => { const x = a.x + 7, y = b.y + b.h / 2; return `M${x} ${a.y + a.h}V${y - 6}Q${x} ${y} ${x + 6} ${y}H${b.x}`; };
function usedPath(a, b, i, n) {
  const y1 = a.y + a.h / 2, y2 = b.y + 14 + (n > 1 ? i * (b.h - 28) / (n - 1) : (b.h - 28) / 2), x2 = b.c > a.c ? b.x : b.x + b.w;
  if (b.c > a.c) { const x1 = a.x + a.w, k = Math.max(34, (x2 - x1) * 0.42); return { d: `M${x1} ${y1}C${x1 + k} ${y1} ${x2 - k} ${y2} ${x2} ${y2}`, x: x2, y: y2 }; }
  if (b.c === a.c) { const x1 = a.x + a.w; return { d: `M${x1} ${y1}C${x1 + 44} ${y1} ${x2 + 44} ${y2} ${x2} ${y2}`, x: x2, y: y2 }; }
  return { d: `M${a.x} ${y1}C${a.x - 60} ${y1} ${x2 + 60} ${y2} ${x2} ${y2}`, x: x2, y: y2, back: true };
}

// ---------- drawing ----------
const factText = (f) => (B.heads ? f.head : clip(flat(f.text).replace(/^T\d+\s*(\([^)]*\))?\s*[:.,-]\s*/, ''), 220));

function bars(m) {
  const notes = B.mode === 'notes', links = linksOf(m), n = (k) => links.filter((l) => l.kind === k).length, fates = (...k) => m.facts.filter((f) => k.includes(f.fate)).length;
  const seg = (label, name, opts, cur) => h('div', { class: 'seg-group', role: 'group', 'aria-label': label }, opts.map(([id, text]) => h('button', { type: 'button', 'aria-pressed': cur === id ? 'true' : 'false', data: { set: `${name}:${id}`, k: `bd:${name}:${id}` } }, text)));
  const key = (cls, text, tip) => h('span', tip ? { title: tip } : null, h('i', { class: cls }), text);
  const find = h('input', { type: 'search', class: 'wt-find', 'data-k': 'bd-find', placeholder: 'Find on the board', 'aria-label': 'Find on the board', spellcheck: 'false', oninput: (e) => { B.find = e.target.value; markFound(m); } });
  find.value = B.find;
  return [
    h('div', { class: 'wt-bbar' }, seg('Layout', 'mode', [['notes', 'Notes and strings'], ['ledger', 'Ledger']], B.mode), seg('Fact text', 'heads', [['on', 'Headlines'], ['off', 'As recorded']], B.heads ? 'on' : 'off'),
      h('label', null, h('input', { type: 'checkbox', checked: B.hide, 'data-k': 'bd-hide', data: { set: 'hide' } }), 'Hide facts nothing used'), find, h('span', { class: 'wt-sub wt-bfound', role: 'status' }),
      h('span', { class: 'spacer' }), notes ? h('div', { class: 'seg-group', role: 'group', 'aria-label': 'Zoom' }, [['out', '-', 'Zoom out'], ['in', '+', 'Zoom in'], ['fit', 'Whole board'], ['read', 'Readable']].map(([id, text, name]) => h('button', { type: 'button', 'aria-label': name || null, data: { set: 'zoom:' + id, k: 'bd:zoom:' + id } }, text))) : null),
    h('div', { class: 'wt-key' }, key('k-made', `task made this fact (${n('made')})`), key('k-used', `task used this fact (${n('used')})`), n('rests') ? key('k-rests', `the answer rests on it (${n('rests')})`) : null,
      m.linksSaid && m.answers.every((a) => a.said) ? null : derived('This session did not record which facts its tasks used, or not for all of them. Those strings are worked out from the facts a task\'s brief and result name, and the answer or its report names.'),
      key('k-back', 'used by a task of an earlier round', 'The task was still open when the fact was posted, so its string runs backwards.'),
      key('k-box f-used', `fact a task used (${fates('used')})`), key('k-box f-report', `only the answer rests on it (${fates('report')})`), key('k-box f-loose', `used nowhere ${m.live ? 'yet' : 'we can see'} (${fates('loose', 'late')})`), fates('gone') ? key('k-box f-gone', `retracted (${fates('gone')})`) : null,
      notes ? h('span', { class: 'wt-hint' }, 'Point at a note to see its strings, click to hold them. Drag to move, or drag with the right button from anywhere.') : null)];
}

function noteOf(m, id, p) {
  const t = m.T.get(id), f = m.F.get(id), a = m.A.get(id);
  const el = t ? h('button', { type: 'button', class: `wt-note task st-${t.status}` + (t.used.length ? '' : ' root') + (t.carried ? ' carried' : ''), data: { id, tip: `${t.id}: ${t.title}\nMade ${plural(t.made.length, 'fact')}, used ${t.used.length || 'none'}.` } },
    h('div', { class: 'nh' }, h('b', null, t.id), t.status === 'done' ? null : h('span', null, statusTag(t).textContent), h('em', null, t.given ? `${t.spent}/${t.given} calls` : plural(t.spent, 'call'))), h('div', { class: 'nt' }, t.title))
    : f ? h('button', { type: 'button', class: `wt-note fact f-${f.fate}` + (f.carried ? ' wk-find carried' : ''), data: { id, tip: `${f.id}: ${f.head}\n${fateWords(m, f)}${f.carried ? '\nCarried over.' : ''}` } }, h('span', { class: 'id' }, f.id), f.used.length ? h('span', { class: 'u' }, f.used.length + 'x') : null, h('div', { class: 'nt' }, factText(f)))
      : h('button', { type: 'button', class: 'wt-note answer', data: { id, tip: `${a.final ? 'The answer' : 'The report so far'}${m.multi ? ` of goal ${a.n}` : ''}\nIt rests on ${plural(a.rests.length, 'fact')}${a.said ? '' : ', worked out from its text'}.` } },
        h('div', { class: 'nh' }, h('b', null, a.final ? 'Answer' : 'Report so far'), m.multi ? h('span', null, `goal ${a.n}`) : null, h('em', null, plural(a.rests.length, 'fact'))), h('div', { class: 'nt' }, clip(flat(a.text.replace(/^#.*$/gm, '').replace(/[*`>#]/g, '')), 190)));
  return place(el, { left: p.x + 'px', top: p.y + 'px', width: p.w + 'px', height: p.h + 'px' });
}

function frame(view) {
  const stage = h('div', { class: 'wt-stage', tabindex: '-1', 'aria-label': 'The board' }, h('div', { class: 'wt-world' }));
  const root = h('div', { class: 'wt-board' }, h('div', { class: 'wt-btop' }), stage, h('div', { class: 'wt-ledger cga-scroll' }));
  view.replaceChildren(root);
  Object.assign(B, { root, top: root.firstElementChild, stage, world: stage.firstElementChild, ledger: root.lastElementChild });
  wire(root);
}

export function drawBoard(m, view, o = {}) {
  if (!B.root || !view.contains(B.root)) frame(view);
  if (B.id !== m.id) Object.assign(B, { id: m.id, s: 0, moved: false, find: '', hide: false, pos: null });
  if (B.drag) { B.late = true; return; } // not under the person's hand
  B.m = m;
  const f = m.F.get(V.sel);
  if (B.hide && f && !f.used.length && !f.answers.length) B.hide = false;
  swap(B.top, bars(m));
  const notes = B.mode === 'notes';
  B.stage.hidden = !notes; B.ledger.hidden = notes;
  if (!m.rounds.length) {
    B.stage.hidden = true; B.ledger.hidden = false; B.pos = null;
    swap(B.ledger, [h('div', { class: 'empty' }, h('b', null, 'The board is empty'), m.live ? 'Tasks appear here once the planner makes them.' : 'No task was made.')]);
    return;
  }
  if (notes) drawNotes(m); else { swap(B.ledger, ledger(m)); }
  mark(o.center);
  markFound(m);
}

function drawNotes(m) {
  // The part on show stays where it is when notes arrive: what is selected, or
  // the note nearest the middle, is held in place.
  const old = B.pos, { pos, cols, w, h: hh } = layoutOf(m, B.hide);
  const anchor = old && B.s ? hold(old, pos) : null;
  Object.assign(B, { pos, w, h: hh });
  const under = svg('svg', { class: 'under', width: w, height: hh });
  B.links = [];
  const add = (l, cls, d, end) => { under.append(svg('path', { class: cls, d })); B.links.push({ ...l, cls, d, end }); };
  const into = new Map();
  for (const l of linksOf(m)) {
    if (!pos.has(l.a) || !pos.has(l.b)) continue;
    if (l.kind === 'made') add(l, 'l-made', madePath(pos.get(l.a), pos.get(l.b)));
    else { if (!into.has(l.b)) into.set(l.b, []); into.get(l.b).push(l); }
  }
  for (const ls of into.values()) ls.sort((a, b) => pos.get(a.a).y - pos.get(b.a).y).forEach((l, i) => { const p = usedPath(pos.get(l.a), pos.get(l.b), i, ls.length); add(l, `l-${l.kind}` + (p.back ? ' back' : ''), p.d, p); });
  const bands = cols.filter((c, i) => i % 2 === 0).map(({ x }) => place(h('div', { class: 'band' }), { left: x - 14 + 'px', width: G.tw + 28 + 'px', height: hh - 8 + 'px' }));
  const heads = cols.map(({ r, a, x }) => {
    const wake = r && r.wake, name = a ? (m.multi ? `Goal ${a.n}` : 'The goal') : roundName(m, r), note = a ? (a.final ? 'How it ended' : m.live ? 'What there is so far' : 'It ended without an answer') : r.carried ? 'Made in the session this was copied from' : r.note;
    const el = wake ? h('button', { type: 'button', class: 'rh', data: { wake: wake.id, tip: `${name}, ${hhmm(r.at)}${r.note ? ': ' + r.note : ''}\nClick to see the planner's wake that started it.` } }, h('b', null, name), h('span', null, note)) : h('div', { class: 'rh' }, h('b', null, name), h('span', null, note));
    return place(el, { left: x + 'px', width: G.tw + 6 + 'px', height: G.top - 24 + 'px' });
  });
  const els = [...pos].map(([id, p]) => noteOf(m, id, p));
  B.els = new Map(els.map((el) => [el.dataset.id, el]));
  B.over = svg('svg', { class: 'over', width: w, height: hh });
  const act = document.activeElement, focus = act && B.world.contains(act) ? act.dataset.id || act.dataset.wake : null;
  B.world.replaceChildren(...bands, under, ...heads, ...els, B.over);
  place(B.world, { width: w + 'px', height: hh + 'px' });
  if (focus) { const el = [...B.world.querySelectorAll('[data-id], [data-wake]')].find((x) => (x.dataset.id || x.dataset.wake) === focus); if (el) el.focus({ preventScroll: true }); }
  if (anchor) { const p = pos.get(anchor); B.x += (old.get(anchor).x - p.x) * B.s; B.y += (old.get(anchor).y - p.y) * B.s; }
  if (!B.s) readable(); else apply();
}
function hold(old, pos) {
  if (V.sel && old.has(V.sel) && pos.has(V.sel)) return V.sel;
  const r = B.stage.getBoundingClientRect();
  let best = null, d0 = Infinity;
  for (const [id, p] of old) {
    if (!pos.has(id)) continue;
    const d = Math.hypot((p.x + p.w / 2) * B.s + B.x - r.width / 2, (p.y + p.h / 2) * B.s + B.y - r.height / 2);
    if (d < d0) { d0 = d; best = id; }
  }
  return best;
}

// ---------- moving about ----------
function apply() {
  const r = B.stage.getBoundingClientRect(), keep = 60;
  if (!r.width) return;
  B.x = Math.min(r.width - keep, Math.max(keep - B.w * B.s, B.x)); B.y = Math.min(r.height - keep, Math.max(keep - B.h * B.s, B.y));
  place(B.world, { transform: `translate(${B.x}px,${B.y}px) scale(${B.s})` });
  B.world.classList.toggle('far', B.s < 0.66);
}
function fit() { const r = B.stage.getBoundingClientRect(); B.s = Math.min(1.2, (r.width - 16) / B.w, (r.height - 12) / B.h); B.x = Math.max(8, (r.width - B.w * B.s) / 2); B.y = 6; apply(); }
function readable() { const r = B.stage.getBoundingClientRect(); if (!r.width) return; B.s = Math.min(1, Math.max(0.82, (r.height - 10) / B.h)); B.x = 0; B.y = 0; apply(); }
function zoomBy(k, cx, cy) {
  const r = B.stage.getBoundingClientRect(), x = cx ?? r.width / 2, y = cy ?? r.height / 2, s = Math.min(2, Math.max(0.2, B.s * k));
  B.x = x - (x - B.x) * s / B.s; B.y = y - (y - B.y) * s / B.s; B.s = s;
  apply();
}
function center(id) {
  const p = B.pos && B.pos.get(id), r = B.stage.getBoundingClientRect();
  if (!p || !r.width) return;
  const x = p.x * B.s + B.x, y = p.y * B.s + B.y;
  if (x > 20 && y > 20 && x + p.w * B.s < r.width - 20 && y + p.h * B.s < r.height - 20) return;
  B.x = r.width / 2 - (p.x + p.w / 2) * B.s; B.y = r.height / 2 - (p.y + p.h / 2) * B.s;
  apply();
}

function wire(root) {
  const st = B.stage;
  root.addEventListener('click', (e) => {
    const b = e.target.closest('[data-set]');
    if (!b) return;
    const [k, v] = b.dataset.set.split(':');
    if (k === 'zoom') { ({ out: () => zoomBy(1 / 1.25), in: () => zoomBy(1.25), fit, read: readable })[v](); return; }
    if (k === 'mode') { B.mode = v; store.set('mode', v); } else if (k === 'heads') B.heads = v === 'on'; else if (k === 'hide') B.hide = b.checked;
    if (V.draw) V.draw({ center: k === 'mode' });
  });
  rightDrag(st, () => ({ x: B.x, y: B.y }), (from, dx, dy) => { B.x = from.x + dx; B.y = from.y + dy; apply(); });
  st.addEventListener('wheel', (e) => {
    e.preventDefault();
    const r = st.getBoundingClientRect(), unit = e.deltaMode === 1 ? 18 : 1;
    if (e.ctrlKey || e.metaKey) zoomBy(Math.exp(-Math.max(-60, Math.min(60, e.deltaY * unit)) * 0.008), e.clientX - r.left, e.clientY - r.top);
    else { B.x -= (e.shiftKey && !e.deltaX ? e.deltaY : e.deltaX) * unit; B.y -= (e.shiftKey && !e.deltaX ? 0 : e.deltaY) * unit; apply(); }
  }, { passive: false });
  let from = null, moved = false;
  const end = () => { from = null; st.classList.remove('drag'); B.drag = false; if (B.late) { B.late = false; if (V.draw) V.draw({}); } };
  st.addEventListener('pointerdown', (e) => { if (e.button) return; from = { x: e.clientX - B.x, y: e.clientY - B.y, sx: e.clientX, sy: e.clientY }; moved = false; });
  st.addEventListener('pointermove', (e) => {
    if (from && e.buttons & 1) {
      if (!moved && Math.hypot(e.clientX - from.sx, e.clientY - from.sy) < 5) return;
      if (!moved) { moved = true; B.drag = true; st.setPointerCapture(e.pointerId); st.classList.add('drag'); }
      B.x = e.clientX - from.x; B.y = e.clientY - from.y; apply();
      return;
    }
    const n = e.target.closest('.wt-note');
    hot(n ? n.dataset.id : V.sel);
  });
  st.addEventListener('pointerup', end);
  st.addEventListener('pointercancel', end);
  st.addEventListener('pointerleave', () => { if (!from) hot(V.sel); });
  // A click holds a note's strings and opens it beside the board; the same
  // note again, or the empty board, lets go.
  st.addEventListener('click', (e) => {
    if (moved) { moved = false; return; }
    const n = e.target.closest('.wt-note, button.rh'), id = n && (n.dataset.id || n.dataset.wake);
    if (id || V.sel) go(null, !id || id === V.sel ? null : id);
  });
  st.addEventListener('focusin', (e) => { const n = e.target.closest('.wt-note'); if (n && n.matches(':focus-visible')) { hot(n.dataset.id); center(n.dataset.id); } });
  st.addEventListener('scroll', () => { st.scrollLeft = 0; st.scrollTop = 0; });
}

// heldBy are the ids lit with one: itself, what is at the other ends of its
// strings, the facts a fact rests on; for a wake, the tasks it made.
export function heldBy(m, links, id) {
  const w = m.W.get(id), on = new Set(w ? w.did.tasks_added.map((x) => x.id) : id && (m.T.has(id) || m.F.has(id) || m.A.has(id)) ? [id] : []);
  if (w || !on.size) return on;
  for (const l of links) if (l.a === id || l.b === id) { on.add(l.a); on.add(l.b); }
  if (m.F.has(id)) for (const r of m.F.get(id).refs) on.add(r);
  return on;
}
function hot(id) {
  if (!B.els || (B.hotId === id && B.hotOver === B.over)) return;
  B.hotId = id; B.hotOver = B.over;
  const on = heldBy(B.m, B.links, id), lines = [];
  B.world.classList.toggle('hot', on.size > 0);
  for (const l of B.links) if (id && (l.a === id || l.b === id)) { lines.push(svg('path', { class: l.cls, d: l.d })); if (l.end) lines.push(svg('circle', { cx: l.end.x, cy: l.end.y, r: 4 })); }
  const f = B.m.F.get(id), b = f && B.pos.get(id);
  if (b) for (const r of f.refs) if (B.pos.has(r)) { const a = B.pos.get(r), y1 = a.y + a.h / 2, y2 = b.y + b.h / 2; lines.push(svg('path', { class: 'l-ref', d: `M${a.x + a.w} ${y1}C${a.x + a.w + 40} ${y1} ${b.x - 40} ${y2} ${b.x} ${y2}` })); }
  B.over.replaceChildren(...lines);
  B.els.forEach((el, k) => el.classList.toggle('hot', on.has(k)));
}

function mark(move) {
  const id = V.sel;
  if (B.mode === 'ledger') {
    for (const el of B.ledger.querySelectorAll('[data-row]')) { const on = el.dataset.row === id; el.classList.toggle('on', on); if (on && move) el.scrollIntoView({ block: 'center' }); }
    return;
  }
  if (!B.els) return;
  B.els.forEach((el, k) => { el.classList.toggle('sel', k === id); if (k === id) el.setAttribute('aria-current', 'true'); });
  for (const el of B.world.querySelectorAll('.rh')) el.classList.toggle('sel', !!id && el.dataset.wake === id);
  B.hotId = undefined; hot(id);
  if (!move || !id) return;
  const w = B.m.W.get(id);
  center(w ? (w.did.tasks_added[0] || {}).id : id);
}

// markFound outlines what holds the words, and says how many there are.
function markFound(m) {
  const w = B.find.trim().toLowerCase(), has = (...xs) => xs.some((x) => String(x || '').toLowerCase().includes(w));
  const hits = new Set(!w ? [] : [...m.tasks.filter((t) => has(t.id, t.title, t.brief, t.result)), ...m.facts.filter((f) => has(f.id, f.head, f.text))].map((x) => x.id));
  const mode = B.mode === 'notes';
  if (mode && B.els) { B.world.classList.toggle('finding', !!w); B.els.forEach((el, k) => el.classList.toggle('found', hits.has(k))); }
  if (!mode) for (const el of B.ledger.querySelectorAll('[data-row]')) el.classList.toggle('found', hits.has(el.dataset.row));
  const out = B.top.querySelector('.wt-bfound');
  if (out) out.textContent = w ? `${hits.size || 'nothing'} found` : '';
}

// ---------- the ledger ----------
function ledger(m) {
  const went = (f) => (f.retracted ? 'retracted' : f.used.length || f.answers.length ? ['to ', refs([...f.used, ...f.answers], 'used')] : f.fate === 'late' ? 'too late for the report' : m.live ? 'nowhere yet' : 'nowhere we can see');
  const factRow = (id) => { const f = m.F.get(id); return h('div', { class: 'wt-lfact', data: { row: id } }, ref(id, 'made'), h('span', null, factText(f), carriedTag(m, f)), h('span', { class: 'to' }, went(f))); };
  const seen = (ids) => ids.filter((f) => !B.hide || m.F.get(f).used.length || m.F.get(f).answers.length);
  return [
    h('div', { class: 'wt-lhead' }, h('span', null, 'Task, and the facts it used'), h('div', null, h('span'), h('span', null, 'Facts it made'), h('span', null, 'Where each went'))),
    m.rounds.map((r) => h('section', { class: 'wt-lround' },
      h('div', { class: 'wt-lrh', data: r.wake ? { row: r.wake.id } : {} }, r.wake ? h('button', { type: 'button', class: 'wt-ref', title: `${wakeName(m, r.wake)} started it`, data: { ref: r.wake.id } }, roundName(m, r)) : h('b', null, roundName(m, r)), ' ', r.note),
      r.tasks.map((t) => h('div', { class: 'wt-lrow' },
        h('div', { data: { row: t.id } }, ref(t.id), ' ', t.status === 'done' ? null : [statusTag(t), ' '], h('span', null, t.title), h('div', { class: 'wt-sub' }, t.used.length ? ['used ', refs(t.used.map((u) => u.id), 'used')] : t.usedSaid ? 'used no facts' : 'names no facts')),
        h('div', null, seen(t.made).length ? seen(t.made).map(factRow) : h('span', { class: 'wt-sub' }, t.made.length ? 'its facts are hidden: nothing used them' : 'made no facts')))),
      seen(r.loose).length ? h('div', { class: 'wt-lrow' }, h('div', { class: 'wt-sub' }, 'made by no task listed here'), h('div', null, seen(r.loose).map(factRow))) : null)),
    m.answers.map((a) => h('div', { class: 'wt-lrow' }, h('div', { data: { row: a.id } }, h('button', { type: 'button', class: 'wt-ref', data: { ref: a.id } }, a.final ? 'Answer' : 'Report so far'), m.multi ? ` of goal ${a.n}` : ''), h('div', null, a.rests.length ? ['rests on ', refs(a.rests, 'used')] : h('span', { class: 'wt-sub' }, 'rests on no fact')))),
  ];
}
