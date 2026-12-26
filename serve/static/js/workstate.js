// The tabs of a session in Work: which one is open, what is selected, the
// filters, and the moves between them. The tabs draw themselves from this
// (worktabs.js sets V.draw); the address holds the tab, the selection and the
// task filter, so a reload and a link come back to the same place.
import { S, writeHash } from './core.js';
import { newFilter, newLogFilter, filterParams, readFilter, unfiltered } from './filters.js';
import { has, opens } from './session.js';

export const VIEWS = [['summary', 'Summary'], ['activity', 'Activity'], ['board', 'Board'], ['log', 'Event log']];
const isView = (id) => VIEWS.some((v) => v[0] === id);
const ID = /^[A-Z]\d{1,6}(\.\d{1,6})?$/; // T4, F12, W3, W2.3, D7, A1

const blank = () => ({
  tab: 'summary', sel: null, // T4, F12, W3, a request's D7, an answer's A1
  turn: null, // the turn open in the detail pane
  from: null, // the tab "Open in Activity" was pressed in
  pane: 'summary', // the pane on show under the timeline on a narrow page
  q: newFilter(), log: newLogFilter(), det: new Map(), // what the person opened or closed
});
export const V = { key: null, m: null, draw: null, pending: null, ...blank() };

// useSession points the state at a goal; another goal starts afresh, or as
// its address says.
export function useSession(key) {
  if (V.key === key) return;
  const p = V.pending && V.pending.key === key ? V.pending : null;
  Object.assign(V, blank(), { key, m: null, pending: null }, p ? { tab: p.tab, sel: p.sel, q: p.q } : {});
}

S.workParams = () => {
  const x = S.goal === V.key ? V : V.pending && V.pending.key === S.goal ? V.pending : null;
  if (!x) return [];
  return [...(x.tab !== 'summary' ? [['view', x.tab]] : []), ...(x.sel ? [['sel', x.sel]] : []), ...filterParams(x.q)];
};
// The address was opened, or gone back to: its tab, selection and filter.
S.readWork = (key, params) => {
  const view = params.get('view'), sel = params.get('sel') || '';
  const next = { key, tab: isView(view) ? view : 'summary', sel: ID.test(sel) ? sel : null, q: readFilter(params) };
  if (key !== V.key) { V.pending = next; return; }
  if (next.sel !== V.sel) V.turn = null;
  Object.assign(V, { tab: next.tab, sel: next.sel, q: next.q, from: null });
  if (V.draw) V.draw({ center: true });
};

// go moves to a tab (null: the one on show) and a selection (undefined: keep
// it). A tab is a step of the browser's history; a selection is not.
export function go(tab, sel, o = {}) {
  const was = V.tab, before = V.sel;
  if (tab) V.tab = tab;
  if (sel !== undefined) { if (sel !== V.sel) V.turn = null; V.sel = sel; }
  if (o.turn) V.turn = o.turn;
  V.from = V.tab !== 'activity' || !V.sel ? null : o.from !== undefined ? o.from : V.sel === before ? V.from : null;
  writeHash({ replace: V.tab === was });
  if (V.draw) V.draw({ center: !!o.center, moved: V.tab !== was, focus: o.focus });
}

// openRef opens whatever an id names, in the tab on show where it can: a
// request has one home, its row in Summary, and Activity has no side panel, so
// a fact or an answer goes to the Board from there.
export function openRef(id, turn) {
  const m = V.m;
  if (!m || !has(m, id)) return;
  if (m.R.has(id)) { openAsk(id); return; }
  if (V.tab === 'activity' && !opens(m, id)) { go('board', id, { center: true }); return; }
  go(null, id, { turn, center: V.tab === 'board' || V.tab === 'log' });
}
// openAsk brings a request on screen, clearing a filter or a fold that hides it.
export function openAsk(id) {
  const q = V.m && (V.m.R.get(id) || V.m.reqOf.get(id));
  if (!q) return;
  V.q = { ...unfiltered(V.q), yours: true };
  const t = V.m.T.get(q.task), wake = t ? t.wake : q.wake;
  for (const x of [t, wake]) if (x) V.q.shut.delete(x.id);
  V.det.set('ask:' + q.id, true);
  go('summary', q.id, { center: true });
}
export const setFilter = (change) => { change(V.q); writeHash({ replace: true }); if (V.draw) V.draw({}); };
