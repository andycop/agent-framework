// A session of Work in tabs: Summary, Activity, Board and Event log, with the
// side panel that tells a selected task, wake, fact or answer beside all of
// them but Activity, which has its own two panes. work.js gives the pieces
// that are the session's own (its head, answer, settings, sections); this file
// owns the frame, the clicks and the keyboard.
//
// The frame stays on the page while the session goes on. Each redraw touches
// only what changed (ui.js swap), so the scroll position, the selection and
// what is being typed stay.
import { h, S } from './core.js';
import { V, VIEWS, useSession, go, openRef, openAsk } from './workstate.js';
import { modelOf, has, opens, waits } from './session.js';
import { swap, hoverText } from './ui.js';
import { drawSummary } from './summary.js';
import { drawActivity } from './activity.js';
import { drawBoard } from './boardgraph.js';
import { drawLog } from './eventlog.js';
import { aboutOf, summaryOf } from './taskpanel.js';
import { markSeen } from './web.js';
import { HOST } from './asks.js';

const T = { root: null, id: null, top: {}, opener: null, parts: null, shown: null };
const DRAW = { summary: (m, el, o) => drawSummary(m, el, T.parts, o), activity: drawActivity, board: drawBoard, log: drawLog };

function frame() {
  const tab = ([id]) => h('button', { type: 'button', class: 'tab', role: 'tab', id: 'wt-tab-' + id, 'aria-controls': 'wt-view-' + id, data: { tab: id, k: 'tab:' + id } });
  const view = ([id]) => {
    const el = h('div', { class: `wt-view wt-v-${id} cga-scroll`, role: 'tabpanel', id: 'wt-view-' + id, 'aria-labelledby': 'wt-tab-' + id, hidden: true });
    // A hidden element forgets where it was scrolled to.
    el.addEventListener('scroll', () => { if (!el.hidden) T.top[id] = el.scrollTop; });
    return el;
  };
  T.head = h('div', { class: 'wt-head' });
  T.tabs = h('div', { class: 'wt-tabs', role: 'tablist', 'aria-label': 'Views of the session' }, VIEWS.map(tab));
  T.views = new Map(VIEWS.map((v) => [v[0], view(v)]));
  T.side = h('aside', { class: 'wt-side cga-scroll', 'aria-label': 'What you opened', hidden: true });
  T.root = h('div', { class: 'wt' }, T.head, T.tabs, h('div', { class: 'wt-mid' }, [...T.views.values()], T.side));
  T.root.addEventListener('click', onClick);
  T.tabs.addEventListener('keydown', (e) => {
    const on = [...T.tabs.children].filter((b) => !b.hidden), i = on.indexOf(document.activeElement);
    const to = { ArrowRight: i + 1, ArrowLeft: i - 1, Home: 0, End: on.length - 1 }[e.key];
    if (to == null || i < 0) return;
    e.preventDefault();
    const b = on[(to + on.length) % on.length];
    go(b.dataset.tab);
    b.focus();
  });
  hoverText(T.root);
}

// drawSession draws the session in main. parts: {key, tabs, head(), top(),
// left(), read(n)}; tabs are the ids of the tabs it has.
export function drawSession(main, d, parts, o = {}) {
  if (!T.root) frame();
  useSession(parts.key);
  if (T.id !== parts.key) { T.id = parts.key; T.top = {}; T.shown = null; T.opener = null; for (const el of T.views.values()) el.replaceChildren(); T.side.replaceChildren(); }
  if (T.root.parentNode !== main) { main.replaceChildren(T.root); main.scrollTop = 0; T.shown = null; }
  main.classList.add('tabbed');
  T.parts = parts;
  const m = V.m = modelOf(d);
  if (!parts.tabs.includes(V.tab)) V.tab = 'summary';
  if (V.sel && !has(m, V.sel)) V.sel = null;
  if (V.tab === 'activity' && V.sel && !opens(m, V.sel)) V.sel = null;

  if (!o.tick) {
    swap(T.head, parts.head());
    const open = m.requests.filter((q) => q.asks.some((x) => waits(d, x) && x.status === 'pending')).length;
    const counts = { summary: open ? h('span', { class: 'wt-badge', title: 'Questions waiting for your answer' }, String(open)) : null, board: h('span', { class: 'n' }, `${m.tasks.length} tasks, ${m.facts.length} facts`), log: h('span', { class: 'n' }, String((d.events || []).length) + (d.events_truncated ? '+' : '')) };
    for (const [id, name] of VIEWS) {
      const b = T.tabs.querySelector(`[data-tab="${id}"]`), on = V.tab === id;
      b.hidden = !parts.tabs.includes(id);
      b.setAttribute('aria-selected', on ? 'true' : 'false');
      b.tabIndex = on ? 0 : -1;
      swap(b, [name, counts[id]]);
    }
  }
  const moved = T.shown !== V.tab;
  for (const [id, el] of T.views) el.hidden = id !== V.tab;
  // The panel first: it takes room from the view, which measures itself.
  drawSide(m);
  const view = T.views.get(V.tab);
  // Summary holds what window.af reads of the page, so it is kept current
  // under the other tabs too.
  if (V.tab !== 'summary' && !o.tick) DRAW.summary(m, T.views.get('summary'), {});
  if (!(o.tick && (V.tab === 'board' || V.tab === 'log'))) DRAW[V.tab](m, view, { ...o, moved });
  if (moved) { T.shown = V.tab; if (!(o.center && V.sel)) view.scrollTop = T.top[V.tab] || 0; }
  if (o.focus) back(o.focus);
}
V.draw = (o) => HOST.draw(o);

// tick redraws what says how long something has been going.
export const tick = () => { if (T.root && T.root.isConnected && V.m && V.m.live) V.draw({ tick: true }); };

function drawSide(m) {
  const about = V.sel && V.tab !== 'activity' && !m.R.has(V.sel) ? aboutOf(m, V.sel) : null;
  T.side.hidden = !about;
  if (!about) { T.side.replaceChildren(); T.side.dataset.id = ''; return; }
  const fresh = T.side.dataset.id !== V.sel, f = m.F.get(V.sel);
  swap(T.side, [h('div', { class: 'wt-pname' }, about.pane), h('div', { class: 'wt-ptop' }, h('b', null, about.name), about.tag, h('button', { type: 'button', class: 'btn-ghost lh-btn', data: { shut: '1', k: 'panel-close' } }, 'Close')),
    h('h2', { class: 'wt-title' }, about.title),
    opens(m, V.sel) && T.parts.tabs.includes('activity') ? h('button', { type: 'button', class: 'btn-ghost wt-go', data: { act: V.sel, k: 'panel-act' } }, 'Open in Activity') : null,
    (f || m.A.has(V.sel)) && V.tab !== 'board' ? h('button', { type: 'button', class: 'btn-ghost wt-go', data: { onboard: V.sel, k: 'panel-board' } }, 'Show it on the Board') : null,
    summaryOf(m, V.sel)]);
  if (fresh) { T.side.dataset.id = V.sel; T.side.scrollTop = 0; }
}

// back gives the focus to what opened the panel that was closed: by its key,
// or where the thing is drawn on this tab.
function back(id) {
  const key = T.opener, view = T.views.get(V.tab);
  const el = (key && [...T.root.querySelectorAll('[data-k]')].find((x) => x.dataset.k === key && x.offsetParent)) || [...view.querySelectorAll('[data-id], [data-ref]')].find((x) => (x.dataset.id || x.dataset.ref) === id);
  if (el) el.focus({ preventScroll: true });
}
export function closePanel() {
  if (!V.sel) return false;
  go(null, null, { focus: V.sel });
  return true;
}

function onClick(e) {
  const el = e.target.closest('[data-ref], [data-act], [data-tab], [data-ask], [data-opens], [data-shut], [data-read], [data-onboard]');
  if (!el || !T.root.contains(el) || el.matches('.wt-ask, .wt-note')) return;
  const x = el.dataset, m = V.m;
  if (x.shut) { closePanel(); return; }
  if (x.tab) { go(x.tab, undefined, { center: !!V.from }); return; }
  if (x.opens) { V.det.set(x.opens, !V.det.get(x.opens)); V.draw({}); return; }
  if (x.read) { T.parts.read(Number(x.read)); return; }
  if (x.onboard) { go('board', x.onboard, { center: true }); return; }
  if (x.act) { go('activity', x.act, { turn: V.turn, from: V.tab, center: true }); return; }
  if (x.ask) {
    openAsk(x.ask);
    if (x.seen) { const ask = (m.d.decisions || []).find((y) => y.id === x.seen); if (ask) markSeen(m.d, ask, e, () => { HOST.draw(); return HOST.reload(); }); }
    return;
  }
  if (!T.side.contains(el) && x.k) T.opener = x.k;
  // The same row or bar again closes it.
  const again = el.matches('.wt-task, .wt-run, .wt-waitbar') && V.sel === x.ref && (!x.turn || x.turn === (V.turn || x.turn) && el.matches('.wt-task, .cur'));
  if (again) { closePanel(); return; }
  openRef(x.ref, x.turn);
}

// Escape closes the panel, unless something nearer takes it: a field being
// typed in, a dialog, a menu.
document.addEventListener('keydown', (e) => {
  if (e.key !== 'Escape' || e.defaultPrevented || S.mode !== 'work' || S.groupId || !T.root || !T.root.isConnected || !V.sel) return;
  const at = document.activeElement;
  if ((at && at.matches('input, textarea, select') && !(T.side.contains(at))) || document.querySelector('dialog[open], [role="dialog"]:not([hidden])')) return;
  if (closePanel()) e.preventDefault();
});
