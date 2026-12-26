// The frame around the tabs: run header, failure banner, tab bar, toolbar,
// legend and empty states.
import { $, h, S, TABS, TYPES, tabById, writeHash, runStatus, firstLine, tok, dur, boardTask, ownTaskText, teamGoal, sessionInfo, sessionInfoCached, costText, costTitle } from './core.js';
import { applySelection, renderDetail } from './detail.js';
import { ENCODINGS } from './afdata.js';
// board.js is reached through S.showSession: importing it here would
// register the Board tab before the Timeline and change the tab order.

// ---------- header and banner ----------
export function renderRunHead() {
  const el = $('#runhead');
  el.replaceChildren();
  const d = S.detail;
  if (!d) return;
  const r = d.run;
  const [cls, label] = runStatus({ ended: d.ended ? 'y' : '', terminal_reason: r.terminal_reason, error: r.error });
  const calls = d.calls;
  let inT = 0, outT = 0, rep = 0, ms = 0;
  for (const c of calls) {
    if (c.input_tokens != null) { inT += c.input_tokens; rep++; }
    if (c.output_tokens != null) outT += c.output_tokens;
    ms += c.duration_ms;
  }
  const wall = r.ended ? new Date(r.ended) - new Date(r.started) : null;
  // A board agent's run is titled with its own task, not the team goal
  // every agent in the session shares.
  const own = r.session_id ? ownTaskText(boardTask(r.task)) : '';
  const goal = own ? teamGoal(r.task) : '';
  el.append(
    h('span', { class: 'status ' + cls }, label),
    h('span', { class: 'rtask', title: own ? `${own}\nTeam goal: ${goal}` : firstLine(r.task) }, own || firstLine(r.task) || '(no task)'),
    h('span', { class: 'stats' },
      h('span', { class: 'stat' }, h('b', null, String(calls.length)), ' calls'),
      rep ? h('span', { class: 'stat', title: 'Reported input / output tokens summed over calls' }, h('b', null, tok(inT)), ' in / ', h('b', null, tok(outT)), ' out') :
        h('span', { class: 'stat' }, 'no usage reported'),
      costText(r) ? h('span', { class: 'stat', title: costTitle(r) }, costText(r)) : null,
      h('span', { class: 'stat', title: 'Wall-clock time of the run (model time ' + dur(ms) + ')' }, h('b', null, dur(wall)), ''),
      h('span', { class: 'stat mp', title: (r.model || '') + ' / ' + (r.policy || '') }, r.model, ' / ', r.policy),
    ),
  );
}

export function renderBanner() {
  const b = $('#banner');
  b.replaceChildren();
  const d = S.detail;
  const failed = d && d.ended && ((d.run.terminal_reason !== 'completed' && d.run.terminal_reason !== 'step_complete') || d.run.error);
  b.hidden = !failed;
  if (!failed) return;
  b.append(h('b', null, 'Run ended: ', d.run.terminal_reason || 'unknown reason'));
  if (d.run.error) b.append(h('div', { class: 'btext' }, d.run.error));
}

// ---------- board signpost ----------
// A run that belongs to a board session says so above every run tab:
// which agent, which task, which session, one of how many runs, with a
// way back to the Board. Hidden on the Board and Chat tabs, which are not
// views of one run.
const RUN_TABS = new Set(['timeline', 'context', 'compare']);
export function renderSignpost() {
  const el = $('#signpost');
  if (!el) return;
  const d = S.detail;
  const sid = d && d.run.session_id;
  if (!sid || !RUN_TABS.has(S.tab)) { el.hidden = true; el.replaceChildren(); return; }
  const r = d.run;
  const info = sessionInfoCached(sid);
  const x = info && info.byRun.get(r.id);
  if (!info) sessionInfo(sid).then(() => { if (S.detail && S.detail.run.id === r.id) renderSignpost(); }, () => {});
  const agent = (x && x.agent) || r.agent_name || r.agent_role || 'an agent';
  const own = (x && x.own) || ownTaskText(boardTask(r.task));
  const what = x && x.taskId ? ['task ', h('b', null, x.taskId), x.title ? ` "${x.title}"` : '']
    : own ? [h('b', null, own)] : [r.agent_role || 'its part'];
  el.hidden = false;
  el.replaceChildren(
    h('span', { class: 'sp-tag' }, 'Board session'),
    h('span', { class: 'sp-text' }, 'This is ', h('b', null, agent), ' working on ', what, ', in session ', h('span', { class: 'gid' }, sid),
      info ? `, one of ${info.runs} agent run${info.runs === 1 ? '' : 's'} in that session` : '', '.'),
    h('button', { type: 'button', class: 'btn-ghost', onclick: () => S.showSession && S.showSession(sid), title: 'Show the goal in Work: its chat, brief, board and answer' }, 'Back to the goal'));
}

// ---------- tabs ----------
// The Board and the Chat are Work's now: their tabs keep their views (the
// modules draw into them only while their tab is on show, which no longer
// happens) but have no button in Inspect, and asking for one moves to the
// goal in Work.
export const WORK_TABS = new Set(['board', 'chat']);
const inspectTabs = () => TABS.filter((t) => !WORK_TABS.has(t.id));
export function renderTabs() {
  const bar = $('#tabs');
  bar.replaceChildren();
  for (const t of inspectTabs()) {
    bar.append(h('button', {
      class: 'tab', role: 'tab', id: 'tab-' + t.id, type: 'button', 'aria-controls': 'view-' + t.id,
      'aria-selected': t.id === S.tab ? 'true' : 'false', tabindex: t.id === S.tab ? '0' : '-1',
      onclick: () => switchTab(t.id),
    }, t.label));
  }
  const views = $('#views');
  views.replaceChildren();
  for (const t of TABS) {
    views.append(h('div', { class: 'view cga-scroll', id: 'view-' + t.id, role: 'tabpanel', 'aria-labelledby': 'tab-' + t.id, hidden: t.id !== S.tab }));
  }
}
$('#tabs').addEventListener('keydown', (e) => {
  if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return;
  const list = inspectTabs();
  const i = list.findIndex((t) => t.id === S.tab);
  const n = list[(i + (e.key === 'ArrowRight' ? 1 : list.length - 1)) % list.length];
  switchTab(n.id);
  $('#tab-' + n.id).focus();
});

export function switchTab(id) {
  if (WORK_TABS.has(id)) { if (S.workForTab) S.workForTab(id); return; }
  // The tabs belong to Inspect: asking for one from Work moves there.
  if (S.mode === 'work' && !S.groupId) { S.mode = 'inspect'; if (S.layout) S.layout(); }
  // In Experiment only Compare is a tab: any other one is Inspect's.
  if (S.groupId && id !== 'compare' && S.closeGroup) S.closeGroup();
  if (S.tab === id) return;
  S.tab = id;
  writeHash();
  for (const t of TABS) {
    const b = $('#tab-' + t.id);
    if (b) { b.setAttribute('aria-selected', t.id === id ? 'true' : 'false'); b.tabIndex = t.id === id ? 0 : -1; }
    $('#view-' + t.id).hidden = t.id !== id;
  }
  renderActiveTab(true);
}

export function renderActiveTab(keep) {
  const t = tabById(S.tab);
  const view = $('#view-' + t.id);
  renderToolbar();
  renderLegend();
  renderSignpost();
  if (!S.detail) return;
  if (!S.dirty.has(t.id) && keep) return;
  const top = view.scrollTop;
  const left = view.scrollLeft;
  t.render(view, keep);
  S.dirty.delete(t.id);
  if (keep) { view.scrollTop = top; view.scrollLeft = left; }
  applySelection();
}

export function showMainEmpty(title, text) {
  for (const t of TABS) {
    const v = $('#view-' + t.id);
    if (v) v.replaceChildren(h('div', { class: 'empty' }, h('b', null, title), text));
  }
  if (!S.detail) {
    $('#runhead').replaceChildren();
    $('#banner').hidden = true;
    renderSignpost();
    $('#live').hidden = true;
    if (!S.runId) renderDetail();
  }
}

// ---------- toolbar and legend ----------
export function renderToolbar() {
  const tb = $('#toolbar');
  tb.replaceChildren();
  if (!S.detail) return;
  tabById(S.tab).toolbar(tb);
}

export function segGroup(label, options, value, onPick) {
  const g = h('div', { class: 'seg-group', role: 'group', 'aria-label': label });
  for (const [v, text] of options) {
    g.append(h('button', { type: 'button', 'aria-pressed': v === value ? 'true' : 'false', onclick: () => onPick(v) }, text));
  }
  return h('span', { class: 'lg' }, h('span', { class: 'tbl' }, label), g);
}

export function renderLegend() {
  const el = $('#legend');
  el.replaceChildren(...tabById(S.tab).legend());
}
// ---------- legends from the shared table ----------
// Every legend on the page takes its wording from ENCODINGS in afdata.js,
// the same table af.screen() reads, so what the page says a mark means and
// what an agent is told cannot drift apart. The page adds only the sample
// of the mark itself (a swatch, a tag); the table's mark text is the title.
export function encItem(id, sample) {
  const e = ENCODINGS[id];
  if (!e) return null;
  return h('span', { class: 'lg', title: e[0] }, sample || null, e[1]);
}
export const swatch = (cls) => h('span', { class: cls });
export function legendTypes() {
  return TYPES.map(([id]) => encItem('type-' + id, swatch('sw t-' + id)));
}

// showGroupPane swaps the run view (tabs and detail panel) for the fork
// group grid, or back. modes.js decides what else shows (S.layout).
export function showGroupPane(on) {
  if (!on) $('#groupPane').replaceChildren();
  if (S.layout) { S.layout(); return; }
  $('#center').hidden = on;
  $('#detail').hidden = on;
  $('#groupPane').hidden = !on;
}
