// The Activity tab: the session over time, a lane per agent. Every bar is one
// turn: a worker on a task, or the planner awake. With one open, two panes
// under the timeline tell it: its summary on the left (the same component as
// the side panel) and what it did, in order, on the right.
import { h } from './core.js';
import { V } from './workstate.js';
import { ms, plural, span, axisOf, lanesOf, opens, roundName, wakeName, wakeTitle } from './session.js';
import { swap, place, hhmm, hms, refs, rightDrag } from './ui.js';
import { aboutOf, summaryOf, detailOf, howWords } from './taskpanel.js';

const A = { id: null, zoom: 1, root: null, ax: null, px: 1, drawnFor: null };
const AXH = 26, LABEL = { summary: 'Summary', board: 'the Board', log: 'the Event log' };
const wideOf = (s) => s.length * 7.4 + 10; // about what a label needs

// waitBars are the times a task was paused for the person, stacked so that no
// two overlap.
export function waitBars(m, now) {
  const ends = [], out = [];
  const asks = m.requests.flatMap((q) => q.asks.filter((x) => x.task).map((x) => ({ q, x, a: ms(x.created), b: ms(x.defaulted_at) || ms(x.answered) || (m.live ? now : m.ended) })));
  for (const w of asks.filter((y) => y.a != null && y.b != null).sort((p, r) => p.a - r.a)) {
    let row = ends.findIndex((e) => e + 2000 < w.a);
    if (row < 0) { row = ends.length; ends.push(0); }
    ends[row] = w.b;
    out.push({ ...w, row });
  }
  return out;
}

function frame(view) {
  const root = h('div', { class: 'wt-act-page' },
    h('div', { class: 'wt-abar' }, h('div', { class: 'seg-group', role: 'group', 'aria-label': 'Zoom' }), h('span', { class: 'wt-sub wt-ahelp' }, 'Drag along the strip, or hold the right button and drag, to move. Ctrl and the wheel zoom. Click a bar to open it.')),
    h('div', { class: 'wt-over', title: 'The whole session. Drag to move the part shown below.' }),
    h('div', { class: 'wt-lanes' }, h('div', { class: 'wt-names' }), h('div', { class: 'wt-scroll cga-scroll', tabindex: '0', 'aria-label': 'The session over time' }, h('div', { class: 'wt-track' }))),
    h('div', { class: 'wt-legend' }), h('section', { class: 'wt-panel', 'aria-label': 'What you opened' }), h('div', { class: 'wt-rounds' }));
  view.replaceChildren(root);
  const q = (c) => root.querySelector(c);
  Object.assign(A, { root, seg: q('.seg-group'), over: q('.wt-over'), names: q('.wt-names'), scroll: q('.wt-scroll'), inner: q('.wt-track'), legend: q('.wt-legend'), panel: q('.wt-panel'), rounds: q('.wt-rounds'), help: q('.wt-ahelp'), drawnFor: null, first: true });
  A.win = h('div', { class: 'wt-win' });
  const key = (c, text) => h('span', null, h('i', { class: 'how-' + c }), text);
  A.legend.append(h('span', null, 'How the turn ended:'), key('done', 'task finished'), key('paused', 'paused to ask you'), key('cut', 'stopped before the end'), key('failed', 'task failed'), key('running', 'still going'),
    key('planner', 'planner, woken at the arrow'), h('span', null, h('i', { class: 'wt-waitkey' }), 'waiting for you; dashed when nobody answered in time'));
  A.scroll.addEventListener('scroll', moveWin);
  rightDrag(A.scroll, () => A.scroll.scrollLeft, (from, dx) => { A.scroll.scrollLeft = from - dx; });
  A.scroll.addEventListener('wheel', (e) => {
    if (!e.ctrlKey && !e.metaKey) return;
    e.preventDefault();
    const at = e.clientX - A.scroll.getBoundingClientRect().left;
    zoomTo(A.zoom * Math.exp(-Math.max(-60, Math.min(60, e.deltaY)) * 0.01), at);
  }, { passive: false });
  const seek = (e) => { const r = A.over.getBoundingClientRect(); A.scroll.scrollLeft = (e.clientX - r.left) / r.width * A.inner.offsetWidth - A.scroll.clientWidth / 2; };
  A.over.addEventListener('pointerdown', (e) => { if (e.button) return; A.over.setPointerCapture(e.pointerId); seek(e); });
  A.over.addEventListener('pointermove', (e) => { if (e.buttons & 1) seek(e); });
  A.seg.addEventListener('click', (e) => { const b = e.target.closest('[data-zoom]'); if (b) zoomTo(Number(b.dataset.zoom)); });
  A.rounds.addEventListener('click', (e) => { const b = e.target.closest('[data-at]'); if (b) show(Number(b.dataset.at)); });
  let width = 0;
  new ResizeObserver(() => { const w = A.scroll.clientWidth; if (w && Math.abs(w - width) > 4) { width = w; if (V.m && V.tab === 'activity') draw(V.m); } }).observe(A.scroll);
}

function moveWin() {
  const w = A.inner.offsetWidth || 1;
  place(A.win, { left: 100 * A.scroll.scrollLeft / w + '%', width: 100 * Math.min(1, A.scroll.clientWidth / w) + '%' });
}
function zoomTo(z, at) {
  const x = at == null ? A.scroll.clientWidth / 2 : at, t = (A.scroll.scrollLeft + x) / A.px;
  A.zoom = Math.max(1, Math.min(60, z));
  draw(V.m);
  A.scroll.scrollLeft = t * A.px - x;
  moveWin();
}
function show(t) { A.scroll.scrollLeft = A.ax.x(t) * A.px - 60; moveWin(); }

// ticks are clock times along the axis, at a step that leaves room to read.
function ticks(ax, px) {
  const STEPS = [10e3, 30e3, 60e3, 120e3, 300e3, 600e3, 1800e3, 3600e3], out = [];
  const step = STEPS.find((s) => s * px >= 74) || 7200e3;
  let last = -Infinity;
  for (const p of ax.parts) {
    if (p.idle) { out.push(h('div', { class: 'wt-cut', title: `${span(p.b - p.a)} with nobody at work, cut short here` }, `${span(p.b - p.a)} idle`)); place(out[out.length - 1], { left: p.x * px + 'px', width: p.w * px + 'px' }); continue; }
    for (let t = Math.ceil(p.a / step) * step; t < p.b; t += step) {
      const x = ax.x(t) * px;
      if (x - last < 60) continue;
      last = x;
      out.push(place(h('div', { class: 'wt-tick' }, step < 60e3 ? hms(t) : hhmm(t)), { left: x + 'px' }));
    }
  }
  return out;
}

function draw(m) {
  const now = Date.now(), ax = axisOf(m, now), lanes = lanesOf(m), open = opens(m, V.sel), w0 = open ? m.W.get(V.sel) : null;
  const waits = waitBars(m, now), rows = Math.max(0, ...waits.map((w) => w.row + 1));
  // The lanes get lower while something is open, to leave room for it, and
  // show only that task's own waits. The planner never waits for the person.
  const H = open ? 28 : 36, WR = 20, waitsH = w0 || !waits.length ? 0 : (open ? 1 : rows) * WR + 9;
  const wide = Math.max(300, A.scroll.clientWidth), atEnd = m.live && !A.first && A.scroll.scrollLeft + A.scroll.clientWidth >= A.inner.offsetWidth - 8, was = A.first || !A.ax ? null : A.ax.t(A.scroll.scrollLeft / A.px);
  const width = wide * A.zoom, px = width / Math.max(1, ax.len);
  Object.assign(A, { ax, px });
  swap(A.seg, [[1, 'Whole session'], [4, '4x'], [10, '10x']].map(([z, label]) => h('button', { type: 'button', 'aria-pressed': Math.abs(A.zoom - z) < 0.01 ? 'true' : 'false', data: { zoom: z, k: 'zoom:' + z } }, label)));
  swap(A.names, [place(h('div'), { height: AXH + 'px' }), lanes.map((n) => place(h('div', null, n), { height: H + 'px' })), waitsH ? place(h('div', null, open ? 'Waiting' : 'Waiting for you'), { height: waitsH + 'px' }) : null]);
  place(A.inner, { width: width + 'px', height: AXH + lanes.length * H + waitsH + 'px', paddingTop: AXH + 'px' });
  const kin = new Set(w0 ? w0.did.tasks_added.map((x) => x.id) : []), turn = turnOn(m);
  const barsOf = (who) => [...m.runs.values()].filter((r) => r.who === who && r.start != null).flatMap((r) => {
    const w = m.wakeOfRun.get(r.id), id = w ? w.id : r.task || '', b = r.end ?? now, x = ax.x(r.start) * px, bw = ax.x(b) * px - x, t = m.T.get(r.task);
    const full = w && w.round ? `${id}, round ${w.roundNo}` : t && t.round && !t.round.carried ? `${id}, round ${t.round.n}` : id, label = bw >= wideOf(full) ? full : id;
    const tip = w ? `${wakeName(m, w)}, ${hhmm(r.start)}, ${span(b - r.start)}, ${plural(r.calls, 'call')}\n${wakeTitle(w)}${w.note ? ': ' + w.note : ''}${w.why ? `\nWhy: ${w.why}` : ''}`
      : t ? `${t.id}: ${t.title}\n${who}, ${hhmm(r.start)}, ${span(b - r.start)}, ${plural(r.calls, 'call')}: ${howWords(r)}` : `${who}, ${hhmm(r.start)}, ${span(b - r.start)}, ${plural(r.calls, 'call')}. Click to look inside.`;
    const on = open && id === V.sel;
    const el = h('button', { type: 'button', class: `wt-run how-${r.how}` + (bw < wideOf(label) ? ' tiny' : '') + (on ? ' on' : '') + (kin.has(id) ? ' kin' : '') + (on && r.id === turn ? ' cur' : ''),
      data: { ...(w || t ? { ref: id, turn: r.id } : { look: r.id }), tip, k: 'bar:' + r.id }, 'aria-label': tip }, label || who);
    place(el, { left: x + 'px', width: Math.max(4, bw - 1) + 'px', top: (w ? H - 20 : (H - 22) / 2) + 'px', height: (w ? 16 : 22) + 'px' });
    return w ? [place(h('div', { class: 'wt-wakemark' }), { left: x + 'px' }), el] : [el];
  });
  swap(A.inner, [ticks(ax, px), lanes.map((who) => place(h('div', { class: 'wt-lane' }, barsOf(who)), { height: H + 'px' })),
    waitsH ? place(h('div', { class: 'wt-lane' }, waits.filter((w) => !open || w.x.task === V.sel).map(({ q, x, a, b, row }) => {
      const left = ax.x(a) * px, what = `${x.task}: ${x.site || 'a question'}`;
      return place(h('button', { type: 'button', class: 'wt-waitbar' + (x.defaulted_at ? ' none' : '') + (open ? ' on' : ''), data: { ref: x.task, tip: `${x.task} ${x.site ? `asked to read ${x.site}` : 'asked you a question'}. It waited ${span(b - a)}${x.status === 'pending' ? ' so far' : x.defaulted_at ? ', and nobody answered in time' : ''}.`, k: `wait:${q.id}:${x.id}` } }, what),
        { left: left + 'px', width: Math.max(6, ax.x(b) * px - left) + 'px', top: 5 + (open ? 0 : row) * WR + 'px', height: WR - 2 + 'px' });
    })), { height: waitsH + 'px' }) : null]);
  A.inner.classList.toggle('pick', open);
  swap(A.over, [[...m.runs.values()].filter((r) => r.start != null).map((r) => place(h('i', { class: 'how-' + r.how }), { left: 100 * ax.x(r.start) / ax.len + '%', width: 100 * (ax.x(r.end ?? now) - ax.x(r.start)) / ax.len + '%', top: 4 + lanes.indexOf(r.who) * (38 / Math.max(5, lanes.length)) + 'px' })), A.win]);
  if (!A.over.contains(A.win)) A.over.append(A.win);
  A.scroll.scrollLeft = atEnd ? A.inner.offsetWidth : was == null ? 0 : ax.x(was) * px;
  A.first = false;
  moveWin();
}
// turnOn is the turn on show for what is open: the one chosen, or its last.
function turnOn(m) {
  const w = m.W.get(V.sel), t = m.T.get(V.sel);
  if (w) return w.run;
  if (!t || !t.turns.length) return null;
  return V.turn && t.turns.some((r) => r.id === V.turn) ? V.turn : t.turns[t.turns.length - 1].id;
}

function panel(m) {
  const id = V.sel, fresh = A.panel.dataset.id !== id, about = aboutOf(m, id);
  if (fresh || !A.panel.firstElementChild) {
    if (fresh) V.pane = 'summary';
    const pane = (cls, k) => h('div', { class: 'wt-pane cga-scroll ' + cls, role: 'tabpanel', tabindex: '0', id: 'wt-pane-' + k });
    A.left = pane('left', 'summary'); A.right = pane('right', 'detail');
    const tab = (k) => h('button', { type: 'button', class: 'tab', role: 'tab', id: 'wt-ptab-' + k, 'aria-controls': 'wt-pane-' + k, onclick: () => { V.pane = k; faces(); } });
    A.tabs = h('div', { class: 'wt-ptabs', role: 'tablist', 'aria-label': 'What to show of it' }, tab('summary'), tab('detail'));
    A.head = h('div', { class: 'wt-phead' }); A.cue = h('div', { class: 'wt-cue' });
    A.panel.replaceChildren(A.cue, A.head, A.tabs, h('div', { class: 'wt-panes' }, A.left, A.right));
    A.panel.dataset.id = id; A.turn = null;
  }
  A.cue.hidden = !V.from;
  swap(A.cue, V.from ? [h('span', null, `You opened ${about.name} from ${LABEL[V.from]}.`), h('button', { type: 'button', class: 'linkbtn', data: { tab: V.from, k: 'cue' } }, 'Back to ' + LABEL[V.from])] : []);
  swap(A.head, [h('b', null, about.name), about.tag, h('h2', { class: 'wt-title' }, about.title), h('button', { type: 'button', class: 'btn-ghost lh-btn', data: { shut: '1', k: 'panel-close' } }, 'Close')]);
  A.left.setAttribute('aria-label', about.pane); A.right.setAttribute('aria-label', 'Detail');
  A.tabs.children[0].textContent = about.pane; A.tabs.children[1].textContent = 'Detail';
  swap(A.left, [h('div', { class: 'wt-pname' }, about.pane), summaryOf(m, id)]);
  swap(A.right, [h('div', { class: 'wt-pname' }, 'Detail'), detailOf(m, id)]);
  const turn = turnOn(m);
  if (A.turn !== turn) { A.turn = turn; const el = A.right.querySelector('.wt-turn.open'), r = A.right.getBoundingClientRect(), b = el && el.getBoundingClientRect(); if (b && r.height && (b.top < r.top || Math.min(b.bottom, b.top + r.height) > r.bottom)) A.right.scrollTop += b.top - r.top - 10; }
  faces();
}
function faces() {
  for (const [el, k, i] of [[A.left, 'summary', 0], [A.right, 'detail', 1]]) {
    const on = V.pane === k;
    el.classList.toggle('off', !on);
    A.tabs.children[i].setAttribute('aria-selected', on ? 'true' : 'false');
    A.tabs.children[i].tabIndex = on ? 0 : -1;
  }
}

export function drawActivity(m, view, o = {}) {
  if (!A.root || !view.contains(A.root)) frame(view);
  if (A.id !== m.id) { A.id = m.id; A.zoom = 1; A.first = true; A.scroll.scrollLeft = 0; A.panel.removeAttribute('data-id'); A.panel.replaceChildren(); }
  const open = opens(m, V.sel);
  A.root.classList.toggle('open', open);
  A.panel.hidden = !open;
  A.help.hidden = A.legend.hidden = A.rounds.hidden = open;
  if (!m.runs.size) { swap(A.inner, [h('div', { class: 'empty' }, h('b', null, 'Nothing has run yet'), 'The turns of the planner and the workers appear here.')]); }
  else draw(m);
  if (!open) {
    A.panel.removeAttribute('data-id');
    const rounds = m.rounds.filter((r) => !r.carried);
    swap(A.rounds, rounds.length ? [h('h2', { class: 'wt-h2' }, 'What the planner was after', h('span', null, 'a round is one batch of tasks')), rounds.map((r) => h('div', { class: 'wt-round' },
      r.wake ? h('button', { type: 'button', class: 'linkbtn', title: 'Open the wake that started it', data: { ref: r.wake.id } }, roundName(m, r)) : h('b', null, roundName(m, r)),
      r.at != null ? h('button', { type: 'button', class: 'linkbtn', title: 'Move the timeline there', data: { at: r.at } }, hhmm(r.at)) : h('span'),
      h('div', null, r.note || 'No note was written.', ' ', h('span', { class: 'wt-chips' }, refs(r.tasks.map((t) => t.id))))))] : []);
    A.drawnFor = null;
    return;
  }
  panel(m);
  // What was just opened may be off screen: a link leads here too.
  const key = V.sel + '/' + turnOn(m);
  if (o.center || A.drawnFor !== key) {
    const r = m.runs.get(turnOn(m));
    if (r) { const a = A.ax.x(r.start) * A.px, b = A.ax.x(r.end ?? Date.now()) * A.px, left = A.scroll.scrollLeft; if (b < left + 4 || a > left + A.scroll.clientWidth - 4) show(r.start); }
    if (V.from && A.drawnFor !== key) { A.panel.classList.remove('flash'); void A.panel.offsetWidth; A.panel.classList.add('flash'); }
    A.drawnFor = key;
  }
}
