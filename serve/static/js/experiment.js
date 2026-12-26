// Experiment: the workspace of one fork group. It is headed by its base
// ("forked from worker-1 on T2, call 12") and has two faces:
//
//   Branches and spread  the grid of branches (grid.js) with the spread of
//                        repeats per setting
//   Compare              two runs of the experiment, or one and its base,
//                        side by side with the whole width (compare.js,
//                        hosted in the centre column without the run tabs)
//
// "New experiment from call N" opens the fork form at the same call. The
// address carries the face: #mode=experiment&run=A&group=G&tab=compare&b=B.
import { $, h, S, api, enc, when, writeHash, axisLabel, runStatus } from './core.js';
import { goInspect, runLabel, expName, modeNow } from './modes.js';
import { openForkForm } from './forkform.js';
import { selectRun, navigateRun } from './runs.js';
import { switchTab, renderActiveTab } from './view.js';

const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;

// expOf is the goal list's entry for a group: its label and base.
function expOf(id) {
  for (const g of S.goals || []) {
    const x = g.experiments.find((e) => e.id === id);
    if (x) return x;
  }
  return null;
}

// expHeader heads the workspace. G is the group view from /api/groups/{id}
// when it has loaded.
export function expHeader(G) {
  const id = S.groupId;
  const x = expOf(id);
  const g = G && G.group.id === id ? G.group : null;
  const parent = (g && g.parent_run_id) || (x && x.parent_run_id) || '';
  const step = (g && g.fork_step) || (x && x.fork_step) || 0;
  const name = x ? expName(x) : g ? (g.label || 'fork group') + (step ? ` at call ${step}` : '') : id;
  const runs = G ? G.runs.length : x ? x.runs : 0;
  const mode = G && G.runs.length ? (G.runs.every((r) => r.mode === 'step') ? 'step' : G.runs.some((r) => r.mode === 'forward') ? 'forward' : '') : x ? x.mode : '';
  const running = G ? G.runs.filter((r) => !r.ended).length : 0;
  const view = S.expView === 'compare' ? 'compare' : 'branches';
  const face = (v, label, title) => h('button', { type: 'button', role: 'tab', 'aria-selected': view === v ? 'true' : 'false', class: 'exp-face' + (view === v ? ' on' : ''), title, onclick: () => setExpView(v) }, label);
  return h('div', { class: 'exp-head' },
    h('div', { class: 'exp-titles' },
      h('h2', { class: 'exp-title', title: name }, 'Experiment: ', name),
      h('div', { class: 'exp-base' },
        parent ? ['Forked from ', h('b', null, runLabel(parent)), step ? `, call ${step}` : ''] : 'No base run recorded',
        mode ? ` \u00B7 ${mode} fork` : '',
        ` \u00B7 ${plural(runs, 'run')}`, running ? `, ${running} still running` : '',
        g ? ` \u00B7 created ${when(g.created)}` : '',
        h('span', { class: 'exp-gid' }, ` \u00B7 ${id}`))),
    h('div', { class: 'exp-faces', role: 'tablist', 'aria-label': 'Experiment views' },
      face('branches', 'Branches and spread', 'Every branch, laid out by the settings that varied, with the spread of repeats'),
      face('compare', 'Compare', 'Two runs of this experiment side by side, or one and its base')),
    h('span', { class: 'spacer' }),
    parent && step ? h('button', { type: 'button', class: 'btn-ghost', title: `Inspect the base run at call ${step}`, onclick: () => goInspect(parent, { tab: 'timeline', call: step }) }, `Look inside the base at call ${step}`) : null,
    S.write && parent && step ? h('button', { type: 'button', class: 'btn-ghost exp-new', title: `Open the fork form at call ${step} of the base run: replay everything before it and vary the settings`, onclick: () => newFrom(parent, step) }, `New experiment from call ${step}`) : null);
}

// newFrom opens the fork form at a call of a run (it needs the run's
// recorded config for its placeholders).
async function newFrom(run, step) {
  let d = S.detail && S.detail.run.id === run ? S.detail : null;
  if (!d) {
    try { d = await api(`/api/runs/${enc(run)}`); } catch (e) { return; }
  }
  openForkForm(d.run, step);
}

// setExpView switches the workspace between the branches and Compare.
export function setExpView(v) {
  if (!S.groupId) return;
  if (v === 'compare') {
    if (S.expView === 'compare') return;
    const pair = S.expPair ? S.expPair() : [];
    if (pair.length === 2) { expCompare(pair[0], pair[1]); return; }
    S.expView = 'compare';
  } else {
    if (S.expView !== 'compare') return;
    S.expView = 'branches';
  }
  writeHash();
  if (S.layout) S.layout();
}

// expCompare shows two runs side by side within the experiment: A is
// loaded as the run on show, B is compare.js's other run.
export function expCompare(a, b) {
  if (!S.groupId) return Promise.resolve();
  S.expView = 'compare';
  if (S.layout) S.layout();
  const loading = selectRun(a, { stay: true });
  S.cmpB = b && b !== a ? b : null;
  S.dirty.add('compare');
  if (S.tab !== 'compare') switchTab('compare');
  else { writeHash(); renderActiveTab(true); }
  renderExpHead();
  return loading;
}
S.expCompare = expCompare;

// renderExpHead keeps the header at the top of the centre column while
// Compare is the face on show (the branches face draws its own, in grid.js).
export function renderExpHead() {
  const center = $('#center');
  if (!center) return;
  let el = $('#expHeadC');
  const on = modeNow() === 'experiment' && S.expView === 'compare';
  if (!on) { if (el) el.hidden = true; return; }
  if (!el) { el = h('div', { id: 'expHeadC', class: 'exp-headc' }); center.prepend(el); }
  el.hidden = false;
  el.replaceChildren(expHeader(S.groupView ? S.groupView() : null),
    h('div', { class: 'exp-cmpnote' }, 'A is on the left, B on the right; pick B in the toolbar from this experiment\'s runs and its base. G shows the experiment list.'));
}
S.renderExpHead = renderExpHead;

// expMap is the experiment's own small map, on call numbers: the base
// run's lane with the fork point marked, then one lane per setting, each
// repeat a thin bar from the fork point (a step fork is one call, so a
// short mark). Clicking the base goes to Inspect at the fork call; a
// repeat opens that branch in Inspect. Nothing is ranked: lanes follow the
// settings' values, as the grid does.
export function expMap(G) {
  if (!G || !G.runs.length || !G.group.parent_run_id) return null;
  const step = G.group.fork_step || 1;
  const baseRun = S.runs.find((r) => r.id === G.group.parent_run_id);
  const baseCalls = baseRun ? baseRun.calls : step;
  const axes = G.varied.filter((k) => !['repeat', 'dropped_thinking_rows', 'mode', 'control'].includes(k));
  const keyOf = (r) => (r.control ? 'control' : axes.map((k) => `${axisLabel(k)} ${r.axes_shown[k]}`).join(', ') || 'the settings');
  const lanes = new Map();
  for (const r of G.runs) { const k = keyOf(r); if (!lanes.has(k)) lanes.set(k, []); lanes.get(k).push(r); }
  const end = Math.max(baseCalls, ...G.runs.map((r) => step + Math.max(1, r.calls) - 1));
  const pct = (c) => (end <= 1 ? 0 : ((c - 1) / (end - 1)) * 100);
  const at = (el, from, to) => { el.style.left = pct(from) + '%'; el.style.width = Math.max(0.6, pct(to) - pct(from)) + '%'; return el; };
  const axis = h('div', { class: 'nv-track nv-axis' });
  for (const t of [...new Set([1, step, end])].sort((a, b) => a - b)) { const x = h('span', { class: 'nv-tick' }, t === step ? `call ${t}` : String(t)); x.style.left = pct(t) + '%'; axis.append(x); }
  const fork = () => { const f = h('span', { class: 'xm-fork', title: `The fork point: call ${step}` }); f.style.left = pct(step) + '%'; return f; };
  const rows = [h('div', { class: 'nv-lane nv-axisrow' }, h('span', { class: 'nv-lab' }, 'call'), axis, h('span', { class: 'nv-sum' }))];
  const baseTrack = h('div', { class: 'nv-track' },
    at(h('button', { type: 'button', class: 'nv-bar xm-base', title: `The base run, ${baseCalls} calls. Inspect it at call ${step}.`, onclick: () => navigateRun(G.group.parent_run_id, { tab: 'timeline', call: step }) }), 1, Math.max(baseCalls, 1.0001)), fork());
  rows.push(h('div', { class: 'nv-lane' }, h('span', { class: 'nv-lab' }, h('b', null, 'the base')), baseTrack, h('span', { class: 'nv-sum' }, `${baseCalls} calls`)));
  const keys = [...lanes.keys()].sort((a, b) => (a === 'control') - (b === 'control') || a.localeCompare(b, undefined, { numeric: true }));
  for (const k of keys) {
    const list = lanes.get(k).sort((a, b) => (Number(a.axes_shown.repeat) || 0) - (Number(b.axes_shown.repeat) || 0));
    const track = h('div', { class: 'nv-track xm-track' }, fork());
    const n = Math.min(list.length, 6);
    list.forEach((r, i) => {
      const own = Math.max(1, r.calls); // a branch counts its own calls, from the fork point on
      const [cls, label] = runStatus(r);
      const bar = at(h('button', { type: 'button', class: `xm-rep ${cls}`, title: `${k}, repeat ${r.axes_shown.repeat || 1}: ${label}, ${own} call${own === 1 ? '' : 's'} from call ${step}. Inspect it.`,
        onclick: () => navigateRun(r.id, { tab: 'timeline', call: r.fork_step || null }) }), step, step + own - 1 + (own === 1 ? 0.35 : 0));
      bar.style.top = (3 + (i % n) * Math.floor(16 / n)) + 'px';
      track.append(bar);
    });
    rows.push(h('div', { class: 'nv-lane' }, h('span', { class: 'nv-lab', title: k }, k), track, h('span', { class: 'nv-sum' }, `x${list.length}`)));
  }
  return h('div', { class: 'xm' }, h('div', { class: 'nv-lanes' }, rows),
    h('div', { class: 'nv-note' }, 'The base run\'s calls, then each setting from the fork point; one thin bar per repeat. Click the base to inspect it at the fork, or a bar to inspect that branch.'));
}

// ---------- a new experiment, before it has a group ----------
// "Fork here" (or af.view.openForm("fork")) opens the fork form in
// Experiment's workspace, headed by the base and its call. Cancel goes
// back to Inspect at that call; Start keeps the workspace until af fork
// reports the group, which then opens here (write.js setJob).
let newKey = '';
S.forkHost = (run, step) => {
  if (!$('#groupPane')) return null;
  if (S.groupId) { S.groupId = null; S.expView = 'branches'; }
  S.newExp = { run: run.id, step, started: false };
  newKey = '';
  writeHash();
  if (S.layout) S.layout();
  return $('#groupPane .exp-formhost');
};
S.forkClosed = (d) => {
  if (d.dataset.left) return; // the page moved away and closed it
  if (d.dataset.started && S.newExp) { S.newExp.started = true; newKey = ''; renderNewExp(); return; }
  if (S.newExp && !S.groupId) {
    const { run, step } = S.newExp;
    goInspect(run, { tab: 'timeline', call: step });
  }
};
// openNewExp opens the form again from the address (back, forward, a link).
S.openNewExp = async (run, step) => {
  if (!run) return;
  if (S.runId !== run || !S.detail) { S.newExp = { run, step, started: false }; await selectRun(run, { stay: true }); }
  if (S.detail && S.detail.run.id === run) openForkForm(S.detail.run, step);
};

export function renderNewExp() {
  const pane = $('#groupPane');
  if (!pane) return;
  const on = S.newExp && !S.groupId && modeNow() === 'experiment';
  const open = pane.querySelector('dialog.dlg-inline');
  if (!on) {
    if (open) { open.dataset.left = '1'; open.close(); }
    newKey = '';
    return;
  }
  const { run, step, started } = S.newExp;
  const key = `${run}@${step}@${started}`;
  if (key === newKey && pane.querySelector('.exp-formhost')) return;
  newKey = key;
  const host = pane.querySelector('.exp-formhost') || h('div', { class: 'exp-formhost' });
  const head = h('div', { class: 'exp-head' },
    h('div', { class: 'exp-titles' },
      h('h2', { class: 'exp-title' }, 'New experiment'),
      h('div', { class: 'exp-base' }, 'Forked from ', h('b', null, runLabel(run)), `, call ${step}`, h('span', { class: 'exp-gid' }, ` \u00B7 ${run}`))),
    h('span', { class: 'spacer' }),
    h('button', { type: 'button', class: 'btn-ghost', onclick: () => goInspect(run, { tab: 'timeline', call: step }) }, `Look inside the base at call ${step}`));
  const note = started
    ? h('div', { class: 'grp-filling dnote', role: 'status' }, 'Started. af fork is planning the runs; the experiment opens here as soon as it has its group.')
    : h('div', { class: 'dnote exp-newnote' }, `Calls before ${step} are the base run's and stay as they were; call ${step} is made again with each setting you choose below. Cancel goes back to Inspect.`);
  if (started) host.replaceChildren();
  pane.replaceChildren(h('div', { class: 'grp' }, head, note, host));
}
S.renderNewExp = renderNewExp;
