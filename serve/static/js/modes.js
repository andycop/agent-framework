// The three modes of the page and the moves between them (docs/ux-modes.md):
//
//   Work        subject: a goal. The chat, the brief, the board, the answer.
//   Inspect     subject: one run within its goal. Timeline, Context, detail.
//   Experiment  subject: one fork group. Its branches, spread and comparison.
//
// S.mode and S.goal (core.js) hold the mode and Work's subject; Inspect's
// is S.runId and Experiment's S.groupId. The address carries them (see
// hashFor and readHash in core.js); runs.js applyHash restores them.
//
// This module draws the mode bar in the header (a Back button that says
// where it returns to, and one step per mode naming its subject), the goal
// list on the left, and switches which panes are shown. Work's own pane is
// drawn by work.js.
import { $, h, S, api, when, firstLine, clipText, runStatus, writeHash, sessionInfo, sessionInfoCached } from './core.js';
import { renderWork, hostChat, waitingTotal, renderWaiting, firstWaiting, budgetWaiting, pollWaiting } from './work.js';
import { renderActiveTab } from './view.js';
import { openBudget } from './write.js';

const M = {
  left: 'goals', // the left column: 'goals' or 'runs' (every run, as before the modes)
  folded: false, // the goal list is hidden
  // Experiment's Compare starts with the list folded, to give the two runs
  // the room; that choice is remembered on its own.
  foldedCmp: true,
  err: null,
  sig: '',
  lastGroup: null, // the experiment last opened, for the mode bar
};

const OUTCOME = {
  goal_met: 'goal met', limit_model_calls: 'work call limit', limit_planner_wakes: 'planner wake limit',
  limit_wall_time: 'time limit', no_progress: 'no progress', error: 'error', cancelled: 'stopped',
  no_answer: 'no answer', not_approved: 'not approved',
};
// outcomeClass: goal met is ok; an answer saying it could not be answered
// is a note (it still has an answer); the rest did not get there.
export const outcomeClass = (o) => (o === 'goal_met' ? 'ok' : o === 'no_answer' ? 'note' : 'fail');
const ENDING = {
  completed: 'finished', max_turns: 'turn limit, no answer', step_complete: 'one step', cancelled: 'stopped',
  max_duration: 'time limit', error: 'error',
};
export const outcomeWords = (o) => OUTCOME[o] || (o ? o.replace(/_/g, ' ') : '');
export const endingWords = (r) => ENDING[r] || (r ? r.replace(/_/g, ' ') : '');
const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;

// ---------- the goal list ----------
export async function loadGoals() {
  let data;
  try {
    data = await api('/api/goals');
    M.err = null;
  } catch (e) {
    M.err = e;
    // The server cannot read its data (an old database, an upgrade under
    // way or failed, no database): Work shows its words and asks again.
    S.dataProblem = { message: e.message, fix: e.fix || '', code: e.code || '', status: e.status || 0 };
    // An old database stays so until the app is restarted (trackA): asking
    // again only helps for other faults (a network blip, a busy server).
    clearTimeout(M.retry);
    S.dataProblem.retry = e.code !== 'schema_too_old' && e.code !== 'no_database';
    if (S.dataProblem.retry) M.retry = setTimeout(loadGoals, 5000);
    renderGoals();
    renderModeBar();
    if (S.mode === 'work' && !S.groupId) renderWork();
    return;
  }
  clearTimeout(M.retry);
  if (data.no_database || data.old_database) {
    S.goals = [];
    M.err = { message: data.no_database ? 'No database yet.' : 'This database needs upgrading: see All runs.' };
    S.dataProblem = { message: data.old_database || data.no_database, fix: data.fix || '', code: data.old_database ? 'schema_too_old' : 'no_database', retry: false };
  } else {
    S.dataProblem = null;
    // Experiments show as markers on the calls they forked from: redraw
    // the run's tab when the list of them changed.
    const expSig = (gs) => JSON.stringify((gs || []).map((g) => g.experiments.map((x) => x.id)));
    const changed = expSig(S.goals) !== expSig(data.goals);
    S.goals = data.goals;
    if (changed && S.detail && modeNow() === 'inspect') { S.dirty.add('timeline'); renderActiveTab(true); }
  }
  // Work on no goal in particular shows a session waiting on the person,
  // else the most recent session, else the most recent goal.
  if (S.mode === 'work' && !S.groupId && !S.goal && S.goals.length) {
    const ss = S.goals.filter((g) => g.kind === 'session');
    S.goal = (firstWaiting() || ss[0] || S.goals[0]).key;
    writeHash({ replace: true });
  }
  renderWaiting();
  syncGoal();
  renderGoals();
  renderModeBar();
  if (S.mode === 'work' && !S.groupId) renderWork();
  if (S.renderNavigator) S.renderNavigator();
}

export const goalByKey = (k) => (k && S.goals ? S.goals.find((g) => g.key === k) || null : null);

// goalOfRun finds the goal a run belongs to: its session, its chat, or the
// run it was forked from, back to a start. null when not (yet) known.
export function goalOfRun(id) {
  if (!id || !S.goals) return null;
  const byId = new Map(S.runs.map((r) => [r.id, r]));
  if (S.detail && S.detail.run.id === id) byId.set(id, { ...(byId.get(id) || {}), ...S.detail.run });
  for (let i = 0, cur = id; cur && i < 100; i++) {
    for (const g of S.goals) {
      if (g.kind === 'runs' && g.starts.some((s) => s.run === cur)) return g;
      if (g.turn_runs && g.turn_runs.includes(cur)) return g;
    }
    const r = byId.get(cur);
    if (!r) return null;
    if (r.session_id) return goalByKey('session:' + r.session_id);
    if (r.agent_role === 'chat') return null;
    cur = r.parent_run_id;
  }
  return null;
}

function groupOf(id) {
  for (const g of S.goals || []) {
    const x = g.experiments.find((e) => e.id === id);
    if (x) return { goal: g, exp: x };
  }
  return null;
}

// currentGoal is the goal of what is on show.
export function currentGoal() {
  const mode = modeNow();
  if (mode === 'work') return goalByKey(S.goal);
  if (mode === 'experiment' && S.newExp && !S.groupId) return goalOfRun(S.newExp.run) || goalByKey(S.goal);
  if (mode === 'experiment') { const x = groupOf(S.groupId); if (x) return x.goal; }
  return goalOfRun(S.runId) || goalByKey(S.goal);
}

// syncGoal keeps S.goal the goal of what Inspect or Experiment shows, so
// Back and the Work step lead to it.
function syncGoal() {
  if (modeNow() === 'work') return;
  const g = currentGoal();
  if (g) S.goal = g.key;
}

export const modeNow = () => (S.groupId || S.newExp ? 'experiment' : S.mode === 'work' ? 'work' : 'inspect');

export const goalShort = (g) => (g ? clipText(firstLine(g.title) || '(no goal text)', 46) : S.goal === 'new' ? 'a new goal' : 'no goal chosen');

function goalMeta(g) {
  const state = g.running ? 'running' : g.kind === 'session' ? outcomeWords(g.state) : g.kind === 'runs' && g.starts.length > 1 ? '' : endingWords(g.state);
  if (g.kind === 'session') {
    return [(g.conversation ? 'Set in a chat. ' : 'Started without a chat. ') + `${plural(g.agents || 0, 'agent')}, ${plural(g.runs, 'run')}`, state];
  }
  if (g.kind === 'chat') return [`A chat, ${plural(g.turns || 1, 'turn')}, no team`, state];
  if (g.starts.length > 1) return [`${g.starts.length} starts of this goal, one agent each`, g.running ? 'running' : ''];
  return ['One agent', state];
}

const stateClass = (g) => (g.running ? 'running' : g.kind === 'session' ? outcomeClass(g.state) : '');

// startLabel names a start of a goal by its number and policy.
export function startLabel(g, run) {
  const i = g.starts.findIndex((s) => s.run === run);
  if (i < 0) return '';
  return g.starts.length > 1 ? `start ${i + 1} (${policyName(g.starts[i].policy)})` : 'the run';
}

// policyName drops a policy's options: "mask(keep=3)" is "mask".
export const policyName = (p) => String(p || '').replace(/\(.*\)$/, '') || '?';

// runLabel names a run within its goal: "worker-1 on T2", "start 3 (mask)",
// "chat turn 2", "a branch of policies at call 12".
export function runLabel(id) {
  if (!id) return '';
  const r = (S.detail && S.detail.run.id === id && S.detail.run) || S.runs.find((x) => x.id === id);
  const g = goalOfRun(id);
  if (r && r.session_id) {
    const info = sessionInfoCached(r.session_id);
    const x = info && info.byRun.get(id);
    if (!info) sessionInfo(r.session_id).then(() => { renderModeBar(); renderGoals(); }, () => {});
    if (x) return `${x.agent || r.agent_name || 'agent'} on ${x.taskId || (x.wake ? 'wake ' + x.wake : x.closing ? 'the closing report' : x.role || 'its part')}`;
    return r.agent_name || r.agent_role || 'a board agent';
  }
  if (g && g.kind === 'runs' && g.starts.some((s) => s.run === id)) return startLabel(g, id);
  if (g && g.turn_runs && g.turn_runs.includes(id)) return `chat turn ${g.turn_runs.indexOf(id) + 1}`;
  if (r && r.parent_run_id && r.group_id) {
    const x = groupOf(r.group_id);
    return `a branch of ${x ? expName(x.exp) : 'a fork group'}`;
  }
  return 'run ' + id.slice(-12);
}

// expName names an experiment by its label and fork point.
export function expName(x) {
  const label = x.label || 'fork group';
  return x.fork_step && !/call \d+/.test(label) ? `${label} at call ${x.fork_step}` : label;
}

export function renderGoals() {
  const mode = modeNow();
  const list = $('#goalList');
  if (!list) return; // the page was replaced (no key)
  const msg = $('#goalsMsg');
  const g = currentGoal();
  const info = g && g.kind === 'session' ? sessionInfoCached(g.session) : null;
  if (g && g.kind === 'session' && !info && mode === 'inspect') sessionInfo(g.session).then(renderGoals, () => {});
  const sig = JSON.stringify([S.goals, mode, S.goal, S.runId, S.groupId, g && g.key, info ? [...info.byRun.keys()] : null, M.err && M.err.message, S.write]);
  if (sig === M.sig) return;
  M.sig = sig;
  $('#btnNewGoal').hidden = !S.write || mode === 'experiment';
  msg.replaceChildren(...(M.err ? [h('div', { class: 'msgbox' }, M.err.message)] : []));
  if (mode === 'experiment') {
    $('#goalsTitle').textContent = 'Experiments';
    const exps = g ? g.experiments : [];
    list.replaceChildren(...exps.map((x) => h('li', null, h('button', {
      type: 'button', class: 'goalitem' + (x.id === S.groupId ? ' selected' : ''), data: { group: x.id }, 'aria-current': x.id === S.groupId ? 'true' : null,
    }, h('div', { class: 'gt' }, expName(x)),
    h('div', { class: 'gm' }, `${x.mode === 'forward' ? 'forward' : x.mode === 'step' ? 'step' : ''} fork from ${runLabel(x.parent_run_id)}, call ${x.fork_step}; ${plural(x.runs, 'run')}`)))),
    h('li', { class: 'gnote' }, 'The experiments on this goal, and only those. Each opens as its own workspace.'));
    return;
  }
  $('#goalsTitle').textContent = 'Goals';
  if (!S.goals) { list.replaceChildren(h('li', { class: 'gnote' }, 'Loading goals...')); return; }
  const items = [];
  if (S.goal === 'new' && mode === 'work') {
    items.push(h('li', null, h('div', { class: 'goalitem selected' }, h('div', { class: 'gt' }, 'A new goal'), h('div', { class: 'gm' }, 'Write it in the chat'))));
  }
  for (const x of S.goals) {
    const on = g && g.key === x.key;
    const [meta, state] = goalMeta(x);
    const li = h('li', null, h('button', {
      type: 'button', class: 'goalitem' + (on ? ' selected' : ''), data: { goal: x.key }, 'aria-current': on ? 'true' : null, title: x.title,
    }, h('div', { class: 'gt' }, firstLine(x.title) || '(no goal text)'),
    h('div', { class: 'gm' }, meta, state ? h('span', { class: 'gstate ' + stateClass(x) }, state) : null, ' ', h('span', { class: 'gwhen' }, when(x.updated)))));
    const sub = on ? subList(x, mode, info) : null;
    if (sub) li.append(sub);
    items.push(li);
  }
  if (!S.goals.length && !M.err) items.push(h('li', { class: 'gnote' }, 'No goals yet. A goal appears here when a chat, a board session or a run starts.'));
  list.replaceChildren(...items);
}

// subList shows, under the selected goal, the runs inside it: each start
// of a goal run several times, or (in Inspect) each agent run of a board
// session. Clicking one inspects it.
function subList(g, mode, info) {
  const rows = [];
  if (g.kind === 'runs' && g.starts.length > 1) {
    g.starts.forEach((s, i) => rows.push([s.run, h('span', null, `start ${i + 1}: `, h('b', null, policyName(s.policy))),
      `, ${s.ended ? endingWords(s.terminal_reason) : 'running'}` + (mode === 'inspect' && s.experiments ? `, ${plural(s.experiments, 'experiment')}` : '')]));
  } else if (g.kind === 'session' && mode === 'inspect' && info) {
    const list = [...info.byRun.entries()].sort((a, b) => a[1].index - b[1].index);
    for (const [run, x] of list) rows.push([run, h('b', null, x.agent || x.role), ': ' + clipText(x.taskId ? `${x.taskId}: ${x.title || ''}` : x.wake ? `wake ${x.wake}` : x.closing ? 'closing report' : x.role || '', 60)]);
  } else if (g.kind !== 'runs' && mode === 'inspect' && g.turn_runs && g.turn_runs.length > 1) {
    g.turn_runs.forEach((run, i) => rows.push([run, h('b', null, `chat turn ${i + 1}`), '']));
  }
  if (!rows.length) return null;
  return h('ol', { class: 'gsub' }, rows.map(([run, ...label]) => h('li', null, h('button', {
    type: 'button', class: 'gsubitem' + (mode === 'inspect' && run === S.runId ? ' selected' : ''), data: { run },
    title: 'Look inside this run (Inspect)',
  }, label))));
}

$('#goalList').addEventListener('click', (e) => {
  const sub = e.target.closest('.gsubitem');
  if (sub) { goInspect(sub.dataset.run); return; }
  const b = e.target.closest('.goalitem');
  if (!b) return;
  if (b.dataset.group) { if (b.dataset.group !== S.groupId) goExperiment(b.dataset.group); return; }
  if (b.dataset.goal) goWork(b.dataset.goal);
});

// ---------- moves ----------
// goWork shows a goal in Work. Without a key it keeps the current goal.
export function goWork(key, opts) {
  if (S.dropHighlights) S.dropHighlights();
  S.mode = 'work';
  S.newExp = null;
  if (key) S.goal = key;
  else syncGoalFromView();
  if (!S.goal && S.goals && S.goals.length) S.goal = S.goals[0].key;
  if (S.groupId && S.closeGroup) S.closeGroup(); // writes the address too
  writeHash(opts);
  layout();
}
function syncGoalFromView() {
  const g = goalOfRun(S.runId);
  if (g && !S.goal) S.goal = g.key;
}

// goInspect opens a run in Inspect, optionally on a tab and at a call.
// selectRun (runs.js) makes the move into Inspect and lays the page out.
const RUN_TABS = new Set(['timeline', 'context', 'compare']);
export function goInspect(run, dest) {
  const tab = S.mode === 'inspect' && !S.groupId && RUN_TABS.has(S.tab) ? S.tab : 'timeline';
  const g = goalOfRun(run);
  if (g) S.goal = g.key;
  return S.navigateRun(run, dest || { tab });
}

// goExperiment opens one fork group as its own workspace.
export function goExperiment(id) {
  // The run in an experiment's address is its base or one of its branches;
  // opening another experiment makes it that one's base (loaded on leaving).
  const x = groupOf(id);
  const r = S.runId && S.runs.find((y) => y.id === S.runId);
  if (x && x.exp.parent_run_id && S.runId !== x.exp.parent_run_id && !(r && r.group_id === id)) {
    S.runId = x.exp.parent_run_id; S.detail = null; S.ix = null; S.sel = null; S.cmpB = null;
  }
  if (S.openGroup) S.openGroup(id);
}

// workForTab answers a request for the Board or the Chat tab (an old
// address, a link, af.view): the goal it showed, in Work. params are the
// address's (session= for the Board, chat= for the Chat).
export async function workForTab(tab, params, run) {
  const p = params || new URLSearchParams(location.hash.slice(1));
  const id = run || p.get('run') || S.runId;
  if (tab === 'board') {
    let sid = p.get('session');
    if (!sid && id) {
      const r = (S.detail && S.detail.run.id === id && S.detail.run) || S.runs.find((x) => x.id === id);
      sid = r && r.session_id;
    }
    if (sid) { goWork('session:' + sid); return; }
  }
  const c = tab === 'chat' ? p.get('chat') || id : id;
  if (c && !S.goals) await loadGoals();
  const g = c ? goalOfRun(c) || (S.goals || []).find((x) => x.conversation === c || (x.turn_runs && x.turn_runs.includes(c))) : null;
  goWork(g ? g.key : tab === 'chat' && !c ? 'new' : null);
}
S.workForTab = workForTab;
S.goWork = goWork;
S.goInspect = goInspect;
// A board session is a goal: links to one (the chat's, the signpost's)
// open it in Work.
S.showSession = (id) => goWork('session:' + id);

// ---------- which panes show ----------
// layout shows the panes of the current mode. runs.js, grid.js and this
// module call it (as S.layout) after every change of mode.
export function layout() {
  if (!$('#workPane')) return; // the page was replaced (no key)
  const mode = modeNow();
  if (mode === 'experiment') M.lastGroup = S.groupId;
  document.body.dataset.mode = mode;
  // Experiment's Compare face uses the centre column and the detail panel,
  // without the run's tabs (CSS hides them under body.exp-compare).
  const cmp = mode === 'experiment' && S.expView === 'compare';
  document.body.classList.toggle('exp-compare', cmp);
  $('#workPane').hidden = mode !== 'work';
  $('#center').hidden = !(mode === 'inspect' || cmp);
  $('#detail').hidden = !(mode === 'inspect' || cmp);
  $('#groupPane').hidden = !(mode === 'experiment' && !cmp);
  $('#runhead').hidden = mode !== 'inspect';
  if (S.renderExpHead) S.renderExpHead();
  if (S.renderNewExp) S.renderNewExp();
  // Work draws its own columns (the chat and the sessions list).
  const work = mode === 'work';
  $('#runs').hidden = M.left !== 'runs' || work;
  const folded = isFolded();
  $('#goals').hidden = M.left !== 'goals' || folded || work;
  $('#goalsTab').hidden = M.left !== 'goals' || !folded || work;
  $('#goalsTab').textContent = mode === 'experiment' ? 'Experiments' : 'Goals';
  // The list of every run is not drawn while hidden: draw it now if it
  // changed meanwhile.
  if (!$('#runs').hidden && S.runsDirty && S.renderRuns) S.renderRuns();
  if (mode === 'work') {
    renderWork();
  } else {
    // Leaving Work: the Chat tab's view goes back among the tabs.
    hostChat(false);
  }
  syncGoal();
  renderModeBar();
  renderGoals();
  if (S.renderNavigator) S.renderNavigator();
}
S.layout = layout;
// renderModes redraws the mode bar and the goal list after the subject
// changed within a mode (another run, a run that finished loading).
S.renderModes = () => { syncGoal(); renderModeBar(); renderGoals(); if (S.renderNavigator) S.renderNavigator(); };

// ---------- the mode bar ----------
function inspectBack() {
  // From an experiment back to its base run, at the call it forked from.
  if (S.newExp && !S.groupId) {
    const { run, step } = S.newExp;
    return { label: `Inspect: ${runLabel(run)}, call ${step}`, go: () => goInspect(run, { tab: 'timeline', call: step }) };
  }
  const x = groupOf(S.groupId);
  const parent = x ? x.exp.parent_run_id : S.runId;
  const step = x ? x.exp.fork_step : null;
  if (!parent) return null;
  return { label: `Inspect: ${runLabel(parent)}` + (step ? `, call ${step}` : ''), go: () => goInspect(parent, { tab: 'timeline', call: step }) };
}

export function renderModeBar() {
  const bar = $('#modebar');
  if (!bar || !document.body.contains(bar)) return;
  const mode = modeNow();
  const g = currentGoal();
  // A branch of an experiment lives inside it: Back from it goes there.
  const run = S.runId && ((S.detail && S.detail.run.id === S.runId && S.detail.run) || S.runs.find((x) => x.id === S.runId));
  const branchOf = mode === 'inspect' && run && run.parent_run_id && run.group_id ? groupOf(run.group_id) : null;
  const back = branchOf ? { label: `Experiment: ${expName(branchOf.exp)}`, go: () => goExperiment(branchOf.exp.id) }
    : mode === 'inspect' ? { label: `Work: ${goalShort(g)}`, go: () => goWork(g ? g.key : S.goal) }
      : mode === 'experiment' ? inspectBack() : null;
  const x = M.lastGroup ? groupOf(M.lastGroup) : null;
  const sameGoal = (k) => g && k && k.key === g.key;
  const steps = [
    { id: 'work', n: 1, name: 'Work', subject: goalShort(g), go: () => goWork(g ? g.key : S.goal), on: true },
    // From Experiment, Inspect is the base run at the call it forked from.
    { id: 'inspect', n: 2, name: 'Inspect', subject: mode === 'experiment' ? (back ? back.label.replace(/^Inspect: /, '') : '')
      : S.runId && (mode !== 'work' || sameGoal(goalOfRun(S.runId))) ? runLabel(S.runId) : '',
      go: mode === 'experiment' ? (back && back.go) : () => goInspect(S.runId), on: !!S.runId && (mode !== 'work' || sameGoal(goalOfRun(S.runId))) },
    // An experiment is reached from Inspect only, never from Work.
    { id: 'experiment', n: 3, name: 'Experiment', subject: mode === 'experiment' && S.newExp && !S.groupId ? `new, at call ${S.newExp.step}` : x && (mode !== 'work') && sameGoal(x.goal) ? expName(x.exp) : '',
      go: () => goExperiment(M.lastGroup), on: mode === 'inspect' && !!x && sameGoal(x.goal) || mode === 'experiment' },
  ];
  const kids = [];
  if (back) {
    kids.push(h('button', { type: 'button', class: 'mb-back', title: 'Back to ' + back.label, onclick: back.go }, '\u2039 Back to ', back.label));
  }
  steps.forEach((s, i) => {
    if (i) kids.push(h('span', { class: 'mb-sep', 'aria-hidden': 'true' }, '\u203A'));
    const current = s.id === mode;
    kids.push(h('button', {
      type: 'button', class: 'mb-step' + (current ? ' current' : ''), 'aria-current': current ? 'step' : null,
      disabled: !current && !s.on ? true : null, data: { mode: s.id },
      title: current ? `You are in ${s.name}` + (s.subject ? `: ${s.subject}` : '') : s.on ? `Go to ${s.name}: ${s.subject}` : modeHint(s.id, mode),
      onclick: current ? null : s.go,
    }, h('span', { class: 'mb-n' }, String(s.n)), h('span', { class: 'mb-label' }, s.name, s.subject ? h('span', { class: 'mb-subj' }, ': ' + s.subject) : null)));
  });
  // Decisions waiting on the person, from anywhere: the count, and a way
  // to the first session that waits.
  const waiting = waitingTotal();
  if (waiting) {
    const first = firstWaiting();
    kids.push(h('button', { type: 'button', class: 'mb-waiting', title: 'The team waits for your answer. Open the session that asks.',
      onclick: () => { if (first) goWork(first.key); } }, `${waiting} decision${waiting === 1 ? '' : 's'} waiting`));
  }
  const money = S.write ? budgetWaiting() : 0;
  if (money) {
    kids.push(h('button', { type: 'button', class: 'mb-waiting mb-budget', title: 'A start was refused: it could cost more than the budget has left.',
      onclick: () => openBudget(pollWaiting) }, `budget reached: ${money} start${money === 1 ? '' : 's'} refused`));
  }
  bar.replaceChildren(...kids);
}

function modeHint(id, mode) {
  if (id === 'inspect') return 'Inspect one run: use Look inside on a task, an agent or the answer';
  if (id === 'experiment') return mode === 'work' ? 'Experiments start from a call in Inspect' : 'Open an experiment from its marker on a call, or fork from a call';
  return '';
}

// ---------- the left column ----------
function setLeft(which) {
  M.left = which;
  if (which === 'runs' && S.runsSig !== undefined) { S.runsSig = ''; }
  layout();
  if (which === 'runs' && S.renderRuns) S.renderRuns();
}
function cmpFace() { return modeNow() === 'experiment' && S.expView === 'compare'; }
function isFolded() { return cmpFace() ? M.foldedCmp : M.folded; }
function setFolded(f) {
  if (cmpFace()) M.foldedCmp = f; else M.folded = f;
  $('#btnHideGoals').setAttribute('aria-expanded', f ? 'false' : 'true');
  layout();
}
$('#btnAllRuns').addEventListener('click', () => setLeft('runs'));
$('#btnGoals').addEventListener('click', () => setLeft('goals'));
$('#btnHideGoals').addEventListener('click', () => setFolded(true));
$('#goalsTab').addEventListener('click', () => setFolded(false));
$('#btnNewGoal').addEventListener('click', () => goWork('new'));
document.addEventListener('keydown', (e) => {
  if (e.altKey || e.ctrlKey || e.metaKey || e.key !== 'g' && e.key !== 'G') return;
  const t = e.target;
  if (t && (t.closest('input, textarea, select, [contenteditable]'))) return;
  if (M.left !== 'goals') return;
  setFolded(!isFolded());
});
