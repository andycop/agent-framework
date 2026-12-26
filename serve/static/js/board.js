// Board tab: one blackboard session. The goal and how the session ended,
// its tasks as a top-down tree (status colour, owner, findings attached),
// one lane per agent on a shared time axis built from the event log, and
// the event log itself. Clicking a run in a lane or a task's run opens it in
// the Timeline tab.
//
// This tab does not need a run to be selected, so it draws itself (see
// tick) instead of waiting for the run view to call render. Everything shown
// is model output or task text: only ever placed with textContent (h()).
import { $, h, S, registerTab, api, apiSend, enc, when, whenFull, dur, firstLine, clipText, writeHash, workText, WORK_TITLE, costText, costTitle, shareText, SHARE_TITLE } from './core.js';
import { switchTab } from './view.js';
import { navigateRun } from './runs.js';
import { refusedButton } from './write.js';
import { webText, webView, siteRequest, siteOutcome, siteChange, updatesView } from './web.js';
import { commandsText, commandsView } from './box.js';

const B = {
  list: null, listErr: null, listAt: 0,
  id: null, // the session shown
  picked: false, // chosen by the user or the address, not defaulted
  detail: null, err: null, version: '', loading: false,
  open: new Set(), // task ids expanded
  allEvents: false,
  stops: new Map(), // the Stop control's state by session id: {stopping, msg, err}
  // Answers being written to decisions, by decision id: {answer, note,
  // sending, err}; kept across redraws.
  answers: new Map(),
};

// What can come back to the person (board.EscalationKinds), in words.
export const ESCALATION_TEXT = {
  planner_decision: 'a decision the planner cannot settle from the brief',
  worker_decision: 'a question a worker cannot settle from its task',
  task_failed: 'a task that failed its attempts',
  gate_ask: 'a tool call the approval gate would ask about',
};

const OUTCOME_LABEL = {
  goal_met: 'goal met', limit_model_calls: 'work call limit', limit_planner_wakes: 'planner wake limit',
  limit_wall_time: 'wall-time limit', no_progress: 'no progress', error: 'error', cancelled: 'cancelled',
  no_answer: 'answered: not found', not_approved: 'not approved',
};

// showSession opens the Board tab on a session (used by the Chat tab, and
// through S.showSession by a board run's signpost).
export function showSession(id) {
  B.id = id;
  B.picked = true;
  B.detail = null;
  B.version = '';
  switchTab('board');
  writeHash(); // the session is part of the address; one entry with the tab
  load();
}
S.showSession = showSession;

async function loadList() {
  try {
    const res = await api('/api/board/sessions?limit=200');
    B.list = res.sessions;
    B.listErr = null;
  } catch (e) {
    B.listErr = e.message;
  }
  B.listAt = Date.now();
}

// defaultSession is the session of the run being viewed, else the newest.
function defaultSession() {
  const runSession = S.detail && S.detail.run && S.detail.run.session_id;
  if (runSession) return runSession;
  return B.list && B.list.length ? B.list[0].id : null;
}

async function load() {
  if (B.loading) return;
  B.loading = true;
  try {
    if (!B.list || Date.now() - B.listAt > 5000) await loadList();
    if (!B.picked) {
      const d = defaultSession();
      if (d !== B.id) { B.id = d; B.detail = null; B.version = ''; }
    }
    if (!B.id) { draw(); return; }
    let changed = !B.detail || B.detail.session.id !== B.id;
    if (!changed && !B.detail.ended) {
      const v = await api(`/api/board/sessions/${enc(B.id)}/version`);
      changed = v.version !== B.version;
    }
    if (changed) {
      B.detail = await api(`/api/board/sessions/${enc(B.id)}`);
      B.version = B.detail.version;
      B.err = null;
      draw();
    } else if (!drawn()) {
      draw();
    }
  } catch (e) {
    B.err = e.message;
    draw();
  } finally {
    B.loading = false;
  }
}

const viewEl = () => $('#view-board');
const drawn = () => { const v = viewEl(); return !!(v && v.querySelector('.bd-root')); };

// tick keeps the tab current while it is shown: it polls the session (and
// the list) and redraws when something changed or the view was cleared.
function tick() {
  if (S.tab === 'board' && !S.groupId) load();
}
setInterval(tick, 2000);
setTimeout(tick, 0);
// The axis ticks depend on the width, and the run view only re-renders tabs
// on resize while a run is loaded.
let resizeTimer = 0;
window.addEventListener('resize', () => {
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(() => { if (S.tab === 'board' && B.detail) draw(); }, 150);
});
// The run view only renders tabs while a run is loaded, and clears every
// view while one loads. Redraw whenever the board view is shown or emptied.
new MutationObserver(() => {
  const v = viewEl();
  if (v && !v.hidden && S.tab === 'board' && !drawn()) { draw(); load(); }
}).observe($('#views'), { childList: true, subtree: true, attributes: true, attributeFilter: ['hidden'] });

function draw() {
  const view = viewEl();
  if (!view || S.tab !== 'board') return;
  const top = view.scrollTop;
  const focused = document.activeElement;
  const refocus = focused && view.contains(focused) && focused.dataset.k ? focused.dataset.k : null;
  const root = h('div', { class: 'bd-root' });
  root.append(picker());
  if (B.err) root.append(h('div', { class: 'derr' }, B.err));
  if (!B.id) {
    root.append(h('div', { class: 'empty' }, h('b', null, 'No board sessions yet'),
      'Sessions appear here when af board run or the chat agent starts one.'));
  } else if (B.detail && B.detail.session.id === B.id) {
    const d = B.detail;
    root.append(summary(d));
    if (d.now && d.now.length) root.append(section('Who is doing what', nowView(d)));
    if (d.decisions && d.decisions.length) root.append(section('Decisions put to you', decisionsView(d)));
    const dirs = directionsView(d);
    if (dirs) root.append(section('Directions to the team', dirs));
    root.append(section('Brief', briefView(d)), section('Tasks', taskTree(d)), d.web ? section('Websites', webView(d, () => recorded())) : '', d.commands ? section('Commands', commandsView(d)) : '', section('Agents over time', lanes(d)), section('Event log', eventLog(d)));
  } else {
    root.append(h('div', { class: 'empty' }, 'Loading session...'));
  }
  view.replaceChildren(root);
  view.scrollTop = top;
  if (refocus) { const el = view.querySelector(`[data-k="${refocus}"]`); if (el) el.focus(); }
}

function section(title, body) {
  return h('section', { class: 'bd-sec' }, h('h3', { class: 'bd-h' }, title), body);
}

// The pieces below take the session detail (GET /api/board/sessions/{id})
// and options, and return nodes; they assume nothing about where they are
// placed. o.onChange redraws after a local change (expanding a task, a
// choice in a form); without it the Board tab redraws itself. o.onAnswered
// runs after an answer or a direction was recorded (to fetch the session
// again); without it the Board tab reloads. The render* functions draw a
// piece into a container and redraw it there on local changes.
const changed = (o) => (o && o.onChange ? o.onChange() : draw());
const recorded = async (o) => { if (o && o.onAnswered) await o.onAnswered(); else await forceReload(); };

function mount(el, piece, d, o) {
  const go = () => { const n = piece(d, { ...(o || {}), onChange: go }); el.replaceChildren(...(n ? [n] : [])); };
  go();
}
export const renderBrief = (el, d, o) => mount(el, briefView, d, o);
export const renderCriteria = (el, d, o) => mount(el, criteriaView, d, o);
export const renderDecisions = (el, d, o) => mount(el, decisionsView, d, o);
export const renderDirections = (el, d, o) => mount(el, directionsView, d, o);
export const renderNow = (el, d, o) => mount(el, nowView, d, o);
export const renderTaskTree = (el, d, o) => mount(el, taskTree, d, o);
export const renderLanes = (el, d, o) => mount(el, lanes, d, { width: el.clientWidth, ...(o || {}) });
export const renderEventLog = (el, d, o) => mount(el, eventLog, d, o);
export function renderAnswerControl(el, sessionId, decision, o) {
  const go = () => el.replaceChildren(answerControl(sessionId, decision, { ...(o || {}), onChange: go }));
  go();
}

function picker() {
  const sel = h('select', { class: 'bd-pick', 'aria-label': 'Session', onchange: (e) => {
    B.id = e.target.value; B.picked = true; B.detail = null; B.version = ''; B.open.clear();
    B.answers.clear();
    B.direction = { text: '', target: '', action: '', sending: false, err: null, msg: null };
    writeHash(); // a move between sessions: back returns to the last one
    draw(); load();
  } });
  const list = B.list || [];
  if (B.id && !list.some((s) => s.id === B.id)) sel.append(h('option', { value: B.id }, B.id));
  for (const s of list) {
    const state = s.outcome ? (OUTCOME_LABEL[s.outcome] || s.outcome) : 'running';
    sel.append(h('option', { value: s.id, selected: s.id === B.id },
      `${when(s.started)}  ${state}  ${clipText(firstLine(s.goal), 70)}`));
  }
  const n = list.length;
  return h('div', { class: 'bd-bar' }, h('span', { class: 'tbl' }, 'Session'), sel,
    h('span', { class: 'bd-count' }, B.listErr ? 'list unavailable: ' + B.listErr : `${n} session${n === 1 ? '' : 's'}`));
}

function outcomeClass(d) {
  if (!d.ended && d.park && d.park.parked) return d.park.runner_gone ? 'fail' : 'waiting';
  if (!d.ended) return d.stalled ? 'fail' : 'running';
  return d.session.outcome === 'goal_met' ? 'ok' : 'fail';
}

function summary(d) {
  const s = d.session;
  const cfg = s.config || {};
  const parked = !d.ended && d.park && d.park.parked;
  const state = d.ended ? (OUTCOME_LABEL[s.outcome] || s.outcome || 'ended')
    : parked ? (d.park.runner_gone ? 'waiting for you; runner gone' : 'waiting for you')
      : d.stalled ? 'stalled: runner not responding' : (d.started_by_runner ? 'running' : 'waiting for a runner');
  const ended = d.events.find((e) => e.type === 'session_ended');
  const detail = ended && ended.data && ended.data.detail;
  const wall = s.ended ? new Date(s.ended) - new Date(s.started) : Date.now() - new Date(s.started);
  const c = d.counts;
  const chips = [];
  const add = (k, v) => { if (v != null && v !== '') chips.push(h('span', { class: 'bd-cfg' }, h('span', null, k), ' ', h('b', null, String(v)))); };
  add('decomposition', cfg.decomposition);
  add('workers', cfg.workers);
  if (cfg.workers_may_add_tasks) add('workers add tasks', 'yes');
  add('wake', cfg.wake_rule === 'every_n' ? `every ${cfg.wake_every}` : cfg.wake_rule === 'new_facts' ? `on new facts (settle ${cfg.wake_settle || '5s'})` : cfg.wake_rule);
  add('decider', cfg.goal_decider);
  add('visibility', cfg.planner_visibility && `planner ${cfg.planner_visibility}, worker ${cfg.worker_visibility}`);
  for (const role of ['planner', 'worker', 'reviewer']) {
    const r = cfg[role];
    if (r) add(role, `${r.model || 'default'} / ${r.policy}`);
  }
  if (cfg.limits) add('limits', `${cfg.limits.max_tasks} tasks, ${cfg.limits.max_planner_wakes} wakes${cfg.limits.max_planner_calls ? ` (${cfg.limits.max_planner_calls} planner calls)` : ''}, ${cfg.limits.max_model_calls} work calls${cfg.limits.closing_calls ? ` and ${cfg.limits.closing_calls} for closing` : ''}, ${cfg.limits.max_wall_time}`);
  const axes = s.axes && Object.keys(s.axes).length ? Object.entries(s.axes).map(([k, v]) => `${k}=${typeof v === 'object' ? JSON.stringify(v) : v}`).join(', ') : '';
  return h('div', { class: 'bd-sum' },
    h('div', { class: 'bd-goalrow' },
      h('span', { class: 'status ' + outcomeClass(d) }, state),
      h('span', { class: 'bd-goal' }, s.goal),
      stopControls(d)),
    detail ? h('div', { class: 'bd-detail' }, detail) : null,
    parkView(d),
    h('div', { class: 'bd-stats' },
      h('span', null, h('b', null, String(c.open + c.claimed + c.done + c.failed + c.dropped + (c.waiting || 0) + (c.invalidated || 0))), ' tasks: ',
        `${c.done} done, ${c.failed} failed, ${c.claimed} in progress, ${c.waiting || 0} waiting for a decision, ${c.open} open, ${c.dropped} dropped` +
        (c.invalidated ? `, ${c.invalidated} invalidated` : '')),
      h('span', null, h('b', null, String(d.findings.length)), ' findings'),
      h('span', null, h('b', null, String(d.runs.length)), ' agent runs'),
      workText(d.work_budget) ? h('span', { title: WORK_TITLE }, workText(d.work_budget)) : null,
      costText(d) ? h('span', { title: costTitle(d) }, costText(d)) : null,
      d.web ? h('span', { title: 'The websites the team may read, and its fetches' }, webText(d.web)) : null,
      d.commands ? h('span', { title: 'What the team ran in the box' }, commandsText(d.commands)) : null,
      refusedButton(s),
      h('span', { title: 'Started ' + whenFull(s.started) }, h('b', null, dur(wall)), d.ended ? '' : ' so far'),
      s.group_id ? h('span', null, 'group ', h('b', null, s.group_id)) : null,
      s.parent_session_id ? h('span', null, 'forked from ', h('b', null, s.parent_session_id)) : null,
      axes ? h('span', null, 'varied: ', h('b', null, axes)) : null),
    h('div', { class: 'bd-cfgs' }, chips),
    d.answer ? h('div', { class: 'bd-answer' }, h('div', { class: 'bd-answer-h' }, 'Final answer'), h('div', { class: 'bd-answer-t' }, d.answer)) : null,
    criteriaView(d),
  );
}

function briefOf(d) { return d.brief || {}; }

// waitingText says how many decisions wait for the person ("" for none):
// "2 decisions waiting for you". Exported for the goals list and other
// hosts; d may be a session detail or a sessions-list item (both carry
// waiting_for_you).
export function waitingText(d) {
  const n = (d && d.waiting_for_you) || 0;
  return n ? `${n} decision${n === 1 ? '' : 's'} waiting for you` : '';
}

// parkView is the banner of a session parked waiting for the person: what
// it waits on, that it makes no model calls and its time limit is paused,
// and, when its runner is gone, how it carries on. Null when not parked.
// Exported for hosts that draw their own session header.
export function parkView(d) {
  const p = d && d.park;
  if (!p || !p.parked || d.ended) return null;
  const on = (p.waiting || []).length ? ` on ${p.waiting.join(', ')}` : '';
  const text = p.runner_gone
    ? `Waiting for you${on} since ${whenFull(p.since)}, and its runner is gone (af serve or its container restarted). ` +
      `Your answers are still recorded. It carries on when resumed (af board run --resume ${d.session.id}); Stop ends it.`
    : `Waiting for you${on} since ${whenFull(p.since)}. Nothing else can go on until you answer, so it makes no model calls ` +
      'and its time limit is paused. Answer below, or give it a direction; it carries on at once.';
  return h('div', { class: 'bd-park' + (p.runner_gone ? ' gone' : ''), role: 'status' }, text);
}

// criteriaView shows the reviewer's verdict on each success criterion
// next to the final answer: a check, not a score (no counts, no totals).
// When the planner declared the goal met and the reviewer found a
// criterion not met, it says so plainly and leaves it unresolved.
export function criteriaView(d) {
  const crit = briefOf(d).success_criteria || [];
  const checks = d.criteria_checks || [];
  if (!crit.length) return null;
  const byN = new Map(checks.map((c) => [c.criterion, c]));
  const rows = crit.map((text, i) => {
    const c = byN.get(i + 1);
    const v = c ? c.verdict : 'not checked';
    return h('li', { class: 'bd-crit v-' + v.replace(/ /g, '-') },
      h('span', { class: 'bd-crit-v' }, v), h('span', { class: 'bd-crit-t' }, text),
      c && c.evidence ? h('div', { class: 'bd-crit-e' }, c.evidence) : null);
  });
  const notMet = checks.some((c) => c.verdict === 'not met');
  const metByPlanner = d.ended && d.session.outcome === 'goal_met';
  if (briefOf(d).recorded && !briefOf(d).review && !checks.length) {
    return h('div', { class: 'bd-crits bd-unchecked' },
      h('div', { class: 'bd-answer-h' }, 'Success criteria: not checked'),
      h('div', { class: 'dnote', role: 'note' }, 'The review was turned off for this session, so no reviewer checks these. Only the planner judges the goal.'),
      h('ul', null, crit.map((text) => h('li', { class: 'bd-crit v-not-checked' }, h('span', { class: 'bd-crit-v' }, 'not checked'), h('span', { class: 'bd-crit-t' }, text)))));
  }
  return h('div', { class: 'bd-crits' },
    h('div', { class: 'bd-answer-h' }, checks.length ? `Success criteria, as the reviewer checked them (${checks[0].author})` : 'Success criteria (the reviewer has not checked them)'),
    metByPlanner && notMet ? h('div', { class: 'bd-disagree', role: 'note' },
      'The planner declared the goal met, but the reviewer found at least one criterion not met. Both are shown as recorded; nothing here decides between them.') : null,
    h('ul', null, rows));
}

// briefView shows what the session was asked to do, read-only.
export function briefView(d) {
  const b = briefOf(d);
  if (!b.recorded) {
    return h('div', { class: 'dnote' }, 'No brief was recorded: this session is from before briefs. Its goal is shown above.');
  }
  const rows = [];
  const row = (k, ...v) => rows.push(h('div', { class: 'bd-brow' }, h('span', { class: 'bd-bk' }, k), h('span', { class: 'bd-bv' }, ...v)));
  const crit = b.success_criteria || [];
  row('What success looks like', crit.length ? h('ol', { class: 'bd-blist' }, crit.map((c) => h('li', null, c))) : 'no criteria given',
    crit.length ? h('div', { class: 'dnote' }, b.review ? 'Checked by a reviewer.' : 'Not checked: the review is off, so only the planner judges the goal.')
      : b.review ? h('div', { class: 'dnote' }, 'A reviewer checks the final answer.') : null);
  const models = b.models || {};
  const tools = b.tools || {};
  for (const role of ['planner', 'worker', 'reviewer']) {
    row(role[0].toUpperCase() + role.slice(1), `model ${models[role] || 'the endpoint default'}; tools ${(tools[role] || []).join(', ') || 'none'}`);
  }
  const targets = (b.scope && b.scope.targets) || [];
  row('Scope', targets.length ? targets.map((t) => `${t.kind} ${t.location}`).join('; ') : 'none');
  if ((b.sites || []).length) row('Websites', b.sites.join(', '));
  if (b.commands) row('Commands', 'may be run in the box, by the roles with run_command' + (b.commands_reach_sites ? '; they can reach the sites above, and nothing else' : ''));
  const g = b.guardrails;
  if (g) {
    row('Guardrails', `${g.max_model_calls} work calls (workers and reviewer), ${g.max_planner_wakes} planner wakes, ${g.max_tasks} tasks, ` +
      `${g.max_attempts} attempts per task, ${g.workers} workers, ${g.max_wall_time} wall time`);
  }
  const e = b.escalation;
  if (e) {
    const kinds = e.kinds || [];
    row('Comes back to you', kinds.length ? h('ul', { class: 'bd-blist' }, kinds.map((k) => h('li', null, ESCALATION_TEXT[k] || k))) : 'nothing',
      kinds.length ? h('div', { class: 'dnote' }, e.unanswered === 'hold'
        ? 'A question waits for your answer with no time limit: the task it concerns is paused and the rest goes on; when nothing else can, the session waits for you, its time limit paused.'
        : `A question waits ${e.decision_wait} for your answer, then its default applies.`) : null);
  }
  return h('div', { class: 'bd-brief' }, rows);
}

// decisions lists the questions the team put to the person: pending ones
// first, each with its options, its default and when the default applies;
// in write mode the person answers here.
export function decisionsView(d, o) {
  const rank = (x) => (x.status === 'pending' ? 0 : x.status === 'defaulted' ? 1 : 2);
  const list = [...(d.decisions || [])].sort((a, b) => rank(a) - rank(b));
  if (!list.length) return h('div', { class: 'dnote' }, 'The team has not asked you anything.');
  const news = updatesView(d, () => recorded(o));
  return h('div', { class: 'bd-decs' }, news ? h('div', { class: 'sr-box' }, h('b', null, 'Updated since you answered'), h('span', { class: 'sr-who' }, ' no answer needed'), news) : null, list.map((x) => decisionCard(d, x, o)));
}

function decisionCard(d, x, o) {
  const pending = x.status === 'pending' && !d.ended;
  const late = x.status === 'defaulted' && !d.ended; // its default applied; a late answer still counts
  const about = x.task ? ` (task ${x.task} waits for it)` : '';
  const card = h('div', { class: 'bd-dec st-' + x.status },
    h('div', { class: 'bd-nh' }, h('b', null, x.id), h('span', { class: 'bd-who' }, x.site ? 'wants one more website' : `asked by ${x.asked_by}${about}`),
      h('span', { class: 'bd-st' }, x.state)),
    x.site ? siteRequest(x, d) : h('div', { class: 'bd-dq' }, x.question),
    x.context && !x.site ? h('details', { class: 'bd-dctx' }, h('summary', null, 'Context'), h('div', { class: 'bd-txt' }, x.context)) : null,
    h('div', { class: 'bd-dopts' }, 'Options: ', x.options.map((o) => h('span', { class: 'bd-dopt' + (o === x.default ? ' def' : '') },
      o, o === x.default ? ' (default)' : ''))));
  if (x.status === 'answered' || x.status === 'defaulted') {
    if (x.answered_by_agent) {
      card.classList.add('by-agent');
      card.append(h('div', { class: 'bd-byagent', role: 'note' }, `Answered by an agent on the person's behalf: ${x.answered_by}`));
    }
    if (x.answered_by_chat) card.append(h('div', { class: 'bd-byagent', role: 'note' }, `Answered by the chat agent on your behalf: ${x.answered_by}`));
    const res = x.site ? siteOutcome(x) : x.status === 'defaulted' ? `Nobody answered in time; the default applied: ${x.answer}`
      : x.late ? `Answer (late; the default "${x.default}" had applied first): ${x.answer}` : `Answer: ${x.answer}`;
    card.append(h('div', { class: 'bd-res' }, res, x.note && !x.site ? h('div', { class: 'bd-who' }, 'the person said: ' + x.note) : null));
  }
  const change = x.site ? siteChange(d, x, () => recorded(o)) : null;
  if (change) {
    if (x.status === 'cancelled') card.append(h('div', { class: 'bd-res' }, siteOutcome(x)));
    card.append(change);
  }
  if (pending && x.site) {
    card.append(h('div', { class: 'dnote' }, siteOutcome(x)));
  } else if (pending && x.held) {
    card.append(h('div', { class: 'dnote' }, 'It waits for your answer with no time limit; the rest of the session carries on meanwhile.'));
  } else if (pending && x.wait_until) {
    card.append(h('div', { class: 'dnote' }, `If nobody answers by ${whenFull(x.wait_until)}, the default applies.`));
  }
  if (late && !x.site) card.append(h('div', { class: 'dnote' }, 'You can still answer it: a different answer now changes what happens (a late "try it once more" reopens the task).'));
  if ((pending || late) && S.write) card.append(answerControl(d.session.id, x, o));
  else if (pending || late) card.append(h('div', { class: 'dnote' }, `Read-only viewer. Answer with: af board decide ${d.session.id} ${x.id} --answer "${x.default}" [--note "..."]`));
  return card;
}

// answerControl is the person's answer to one pending decision: its
// options as radio buttons, a note and the Answer button. Exported for
// hosts that draw their own decision cards; renderAnswerControl draws it
// into a container.
export function answerControl(sessionId, x, o) {
  const st = B.answers.get(x.id) || { answer: '', note: '', sending: false, err: null };
  B.answers.set(x.id, st);
  const name = `ans-${sessionId}-${x.id}`;
  const opts = h('div', { class: 'bd-dradios', role: 'radiogroup', 'aria-label': 'Your answer' }, x.options.map((o) => h('label', { class: 'bd-dradio' },
    h('input', { type: 'radio', name, value: o, checked: st.answer === o, onchange: () => { st.answer = o; } }), ' ', o)));
  const note = h('input', { type: 'text', maxlength: '2000', placeholder: 'Optional instruction with it, e.g. "use grep to search"', 'aria-label': 'Note',
    'data-k': `note-${x.id}`, oninput: (e) => { st.note = e.target.value; } });
  note.value = st.note;
  const btn = h('button', { type: 'button', class: 'btn-primary', disabled: st.sending, onclick: async () => {
    if (!st.answer) { st.err = 'Choose one of the options first.'; changed(o); return; }
    st.sending = true; st.err = null; changed(o);
    try {
      await apiSend('POST', `/api/board/sessions/${enc(sessionId)}/decisions/${enc(x.id)}/answer`, { answer: st.answer, note: st.note.trim() });
      B.answers.delete(x.id);
    } catch (e) {
      st.sending = false;
      st.err = e.code === 'busy' ? 'Another answer for this session is being recorded. Try again in a moment.' : e.message;
    }
    await recorded(o);
  } }, st.sending ? 'Recording...' : 'Answer');
  return h('div', { class: 'bd-dform' }, opts, h('div', { class: 'ch-row' }, note, btn),
    st.err ? h('div', { class: 'derr', role: 'alert' }, st.err) : null);
}

// stopControls is the Stop control of a running session (write mode
// only): its button and, after a stop, what happened. After a stop was
// requested and the runner has not ended the session (its process may be
// gone), it offers to end it by force. Null when there is nothing to show.
function stopState(id) {
  if (!B.stops.has(id)) B.stops.set(id, { stopping: false, msg: null, err: null });
  return B.stops.get(id);
}

export function stopControls(d, o) {
  const id = d.session.id;
  const st = stopState(id);
  const note = [st.msg ? h('div', { class: 'dnote' }, st.msg) : null, st.err ? h('div', { class: 'derr', role: 'alert' }, st.err) : null];
  if (d.ended || !S.write) return st.msg || st.err ? h('div', { class: 'bd-stopc' }, note) : null;
  // A stalled session is ended at once (as error) by a plain stop.
  const force = !d.stalled && (d.events || []).some((e) => e.type === 'stop_requested');
  // Confirmed in the page, not with window.confirm (which freezes the page
  // for an agent driving it): the first press asks, the second stops.
  if (st.arm && !st.stopping) {
    const q = force ? `End session ${id} by force? Its claimed tasks are released. Use this when its runner is gone.`
      : `Stop session ${id}? It ends as cancelled and its running agents are stopped.`;
    return h('div', { class: 'bd-stopc bd-confirm', role: 'group', 'aria-label': 'Confirm stop' },
      h('span', { class: 'dnote' }, q),
      h('button', { type: 'button', class: 'btn-danger', onclick: () => { st.arm = false; stopSession(id, force, o); } }, force ? 'Yes, end by force' : 'Yes, stop'),
      h('button', { type: 'button', class: 'btn-ghost', onclick: () => { st.arm = false; changed(o); } }, 'Keep it running'), note);
  }
  return h('div', { class: 'bd-stopc' }, h('button', {
    type: 'button', class: 'btn-danger', disabled: st.stopping,
    title: force ? 'The runner has not ended it yet. End it here, releasing its claimed tasks (for a runner that is gone).'
      : 'Ask the runner to stop this session. It ends as cancelled, and running agents are stopped.',
    onclick: () => { st.arm = true; st.msg = null; st.err = null; changed(o); },
  }, st.stopping ? 'Stopping...' : force ? 'End by force' : d.stalled ? 'End stalled session' : 'Stop'), note);
}
export const renderStopControls = (el, d, o) => mount(el, stopControls, d, o);

async function stopSession(id, force, o) {
  const st = stopState(id);
  st.stopping = true; st.msg = null; st.err = null;
  changed(o);
  try {
    const res = await apiSend('POST', `/api/board/sessions/${enc(id)}/stop`, { force });
    st.msg = res.ended ? `Stopped (${res.outcome}).` : 'Stop requested; the runner has not ended the session yet. If it does not, use End by force.';
  } catch (e) {
    // 409 "busy": a stop of this session (or the most allowed at once) is already running.
    st.err = e.code === 'busy' ? 'A stop is already running. Wait for it to finish, then reload.' : e.message;
  }
  st.stopping = false;
  await recorded(o);
}

async function forceReload() {
  if (!B.id || S.tab !== 'board') return;
  try {
    B.detail = await api(`/api/board/sessions/${enc(B.id)}`);
    B.version = B.detail.version;
    B.listAt = 0;
  } catch (e) {
    B.err = e.message;
  }
  draw();
}

// workerRunOf maps each task to the runs that worked on it.
function runsByTask(d) {
  const m = new Map();
  for (const e of d.events) {
    if (e.type === 'run_started' && e.data && e.data.task_id && e.run) {
      if (!m.has(e.data.task_id)) m.set(e.data.task_id, []);
      m.get(e.data.task_id).push(e.run);
    }
  }
  return m;
}

// openRun opens an agent's run in the Timeline as one move (back returns
// here); the run's tabs then say which agent, task and session it is.
function openRun(id) {
  (S.navigateRun || navigateRun)(id, { tab: 'timeline' });
}

// boardFilter is a plain text filter over a session's tasks and findings:
// every word of q (case ignored) must appear in a task's id, title, detail,
// result or invalidation reason, or in a finding's id, text or author. It
// returns the ids that match, and the tasks to show: those that match, those
// with a matching finding, and their ancestors (so the tree keeps its
// shape). An empty q matches everything (null).
export function boardFilter(d, q) {
  const words = String(q || '').toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return null;
  const hit = (...parts) => { const s = parts.join(' ').toLowerCase(); return words.every((w) => s.includes(w)); };
  const findings = new Set(d.findings.filter((f) => hit(f.id, f.text, f.author, f.task)).map((f) => f.id));
  const tasks = new Set(d.tasks.filter((t) => hit(t.id, t.title, t.detail, t.result, t.invalid_reason || '')).map((t) => t.id));
  const show = new Set(tasks);
  for (const f of d.findings) if (findings.has(f.id) && f.task) show.add(f.task);
  const parent = new Map(d.tasks.map((t) => [t.id, t.parent]));
  for (const id of [...show]) {
    let p = parent.get(id);
    for (let n = 0; p && n < 50 && !show.has(p); n++) { show.add(p); p = parent.get(p); }
  }
  return { tasks, findings, show };
}

export function taskTree(d, o) {
  if (!d.tasks.length) return h('div', { class: 'dnote' }, 'No tasks yet.');
  const flt = o && o.filter ? boardFilter(d, o.filter) : null;
  if (flt && !flt.show.size && !flt.findings.size) return h('div', { class: 'dnote' }, `Nothing on the board matches "${o.filter}".`);
  const ids = new Set(d.tasks.map((t) => t.id));
  const kids = new Map();
  const roots = [];
  for (const t of d.tasks) {
    if (t.parent && ids.has(t.parent) && t.parent !== t.id) {
      if (!kids.has(t.parent)) kids.set(t.parent, []);
      kids.get(t.parent).push(t);
    } else roots.push(t);
  }
  const findings = new Map();
  const loose = [];
  for (const f of d.findings) {
    if (flt && !flt.findings.has(f.id) && !(f.task && flt.tasks.has(f.task))) continue;
    if (f.task && ids.has(f.task)) {
      if (!findings.has(f.task)) findings.set(f.task, []);
      findings.get(f.task).push(f);
    } else loose.push(f);
  }
  const runs = runsByTask(d);
  const seen = new Set();
  const branch = (list) => h('ul', null, list.map((t) => {
    if (seen.has(t.id) || (flt && !flt.show.has(t.id))) return null;
    seen.add(t.id);
    const ch = kids.get(t.id);
    return h('li', null, node(t, findings.get(t.id) || [], runs.get(t.id) || [], o), ch ? branch(ch) : null);
  }));
  const out = h('div', { class: 'bd-tree' }, h('div', { class: 'bd-goalnode' }, 'Goal'), branch(roots));
  if (loose.length) {
    out.append(h('div', { class: 'bd-loose' }, h('div', { class: 'bd-sub' }, 'Findings not attached to a task'),
      loose.map((f) => finding(f, true))));
  }
  return out;
}

function finding(f, full) {
  return h('div', { class: 'bd-find' + (f.retracted ? ' retracted' : '') + (f.from_invalidated_task ? ' from-invalid' : '') },
    h('b', null, f.id), ' ', h('span', { class: 'bd-who' }, f.author), ' ',
    f.retracted ? h('span', { class: 'bd-flag' }, 'retracted') : f.from_invalidated_task ? h('span', { class: 'bd-flag' }, 'from an invalidated task') : null, ' ',
    h('span', { class: 'bd-ftext' }, full ? f.text : clipText(firstLine(f.text), 140)),
    f.retracted ? h('div', { class: 'bd-why' }, `Retracted by ${f.retracted_by}: ${f.retract_reason}. Agents no longer see it.`) : null);
}

// taskLink is a button that opens task id in the tree.
function taskLink(id, o) {
  return h('button', { type: 'button', class: 'linkbtn', title: `Open task ${id}`, onclick: () => { B.open.add(id); changed(o); } }, id);
}

function node(t, fs, runs, o) {
  const open = B.open.has(t.id);
  const owner = t.claimed_by || (t.status === 'open' ? 'unclaimed' : t.status === 'waiting' ? 'waits for your decision' : '');
  const el = h('div', { class: `bd-node st-${t.status}${open ? ' open' : ''}`, tabindex: '0', role: 'button',
    'aria-expanded': open ? 'true' : 'false',
    onclick: (e) => {
      if (e.target.closest('a,button')) return;
      if (open) B.open.delete(t.id); else B.open.add(t.id);
      changed(o);
    },
    onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); e.currentTarget.click(); } },
  },
  h('div', { class: 'bd-nh' }, h('b', null, t.id), h('span', { class: 'bd-st' }, t.status === 'claimed' ? 'in progress' : t.status === 'waiting' ? 'waiting for a decision' : t.status),
    owner ? h('span', { class: 'bd-who' }, owner) : null),
  h('div', { class: 'bd-title' }, t.title));
  if (t.status === 'invalidated') {
    el.append(h('div', { class: 'bd-why' }, `Invalidated by ${t.invalid_by || 'the planner'}: ${t.invalid_reason}`,
      t.replaced_by ? h('span', null, ' Replaced by ', taskLink(t.replaced_by, o), '.') : null));
  }
  if (t.replaces) el.append(h('div', { class: 'bd-who' }, 'replaces ', taskLink(t.replaces, o)));
  if (t.round) el.append(h('div', { class: 'bd-who' }, `round: planner wake ${t.round}`));
  if (shareText(t)) el.append(h('div', { class: 'bd-who', title: SHARE_TITLE }, shareText(t)));
  for (const said of t.person_said || []) el.append(h('div', { class: 'bd-said' }, said));
  if (open && t.detail) el.append(h('div', { class: 'bd-txt' }, t.detail));
  if (t.auto_completed) {
    el.append(h('div', { class: 'bd-who', title: 'The worker never called complete_task. Its run stopped naturally with a final reply, and the runner recorded that reply as the result.' },
      'result taken from the final reply (no complete_task)'));
  }
  if (t.resumed_after_cut_off) {
    el.append(h('div', { class: 'bd-who', title: 'The final reply hit the output token limit and was resumed. The result is the joined parts.' },
      'resumed after a cut-off'));
  }
  if (t.result) {
    const label = t.status === 'dropped' ? 'dropped: ' : t.status === 'invalidated' ? 'before it was invalidated (not the answer): ' : '';
    el.append(h('div', { class: 'bd-res' + (open ? ' full' : '') }, label, open ? t.result : clipText(firstLine(t.result), 160)));
  }
  if (fs.length) {
    const shown = open ? fs : fs.slice(0, 2);
    el.append(h('div', { class: 'bd-finds' }, shown.map((f) => finding(f, open)),
      !open && fs.length > shown.length ? h('div', { class: 'bd-more' }, `+${fs.length - shown.length} more findings`) : null));
  }
  if (runs.length) {
    el.append(h('div', { class: 'bd-runs' }, runs.map((id, i) => h('button', {
      type: 'button', class: 'linkbtn', title: 'Open this worker run in the Timeline tab', onclick: () => openRun(id),
    }, runs.length > 1 ? `run ${i + 1}` : 'open run'))));
  }
  if (!open && (t.detail || (t.result && t.result.length > 160) || fs.length > 2)) el.setAttribute('title', 'Click to expand');
  return el;
}

// lanes draws one row per agent with its runs as bars on a shared time axis.
export function lanes(d, o) {
  const t0 = new Date(d.session.started).getTime();
  const runs = new Map(); // run id -> {agent, role, start, end, label, reason}
  const marks = []; // {agent, at, type}
  for (const e of d.events) {
    const at = new Date(e.at).getTime();
    if (e.type === 'run_started' && e.run) {
      const data = e.data || {};
      const label = data.closing ? 'closing' : data.role === 'planner' ? `wake ${data.wake || ''}`.trim() : data.role === 'worker' ? (data.task_id || 'task') : data.role;
      runs.set(e.run, { id: e.run, agent: e.agent, role: data.role, start: at, end: null, label, reason: '' });
    } else if (e.type === 'run_ended' && runs.has(e.run)) {
      const r = runs.get(e.run);
      r.end = at;
      r.reason = (e.data && e.data.reason) || '';
      r.error = e.data && e.data.error;
    } else if (['task_added', 'finding_posted', 'task_completed', 'task_auto_completed', 'task_dropped', 'task_invalidated', 'finding_retracted', 'goal_finished', 'goal_proposed', 'goal_approved', 'goal_rejected'].includes(e.type)) {
      marks.push({ agent: e.agent, at, type: e.type, run: e.run, note: (e.data && e.data.note) || '' });
    }
  }
  if (!runs.size) return h('div', { class: 'dnote' }, 'No agent has run yet.');
  const t1 = Math.max(d.session.ended ? new Date(d.session.ended).getTime() : Date.now(),
    ...[...runs.values()].map((r) => r.end || Date.now()), t0 + 1000);
  const span = t1 - t0;
  const pct = (t) => Math.min(100, Math.max(0, ((t - t0) / span) * 100));
  const order = (a) => (a === 'planner' ? '0' : a === 'reviewer' ? '2' : '1') + a.replace(/(\d+)/, (m) => m.padStart(4, '0'));
  const agents = [...new Set([...runs.values()].map((r) => r.agent))].sort((a, b) => order(a).localeCompare(order(b)));
  // As many ticks as fit: about 120px each across the track's width (the
  // view less the page padding and the agent column).
  const v = viewEl();
  const trackW = Math.min((o && o.width) || (v && v.clientWidth) || 1100, 1100) - 162;
  const n = Math.max(1, Math.min(4, Math.floor(trackW / 120)));
  const axis = h('div', { class: 'bd-axis' });
  for (let i = 0; i <= n; i++) {
    const tick = h('span', { class: 'bd-tick' }, '+' + dur(Math.round((span * i) / n)));
    tick.style.left = (i * 100 / n) + '%';
    axis.append(tick);
  }
  const rows = agents.map((a) => {
    const track = h('div', { class: 'bd-track' });
    for (const r of runs.values()) {
      if (r.agent !== a) continue;
      const end = r.end || Date.now();
      const cls = !r.end ? 'running' : r.reason === 'completed' && !r.error ? 'ok' : 'fail';
      const bar = h('button', {
        type: 'button', class: `bd-bar-run role-${r.role} ${cls}`,
        title: `${r.agent} ${r.label}: ${r.end ? r.reason : 'running'}, ${dur(end - r.start)}${r.error ? '\n' + r.error : ''}\n${r.id}\nClick to open in the Timeline tab`,
        onclick: () => openRun(r.id),
      }, r.label);
      bar.style.left = pct(r.start) + '%';
      bar.style.width = Math.max(0.6, pct(end) - pct(r.start)) + '%';
      track.append(bar);
    }
    for (const m of marks) {
      if (m.agent !== a) continue;
      const mk = h('span', { class: 'bd-mark m-' + m.type, title: `${m.type}${m.note ? ' (' + m.note + ')' : ''} at +${dur(m.at - t0)}` });
      mk.style.left = pct(m.at) + '%';
      track.append(mk);
    }
    return h('div', { class: 'bd-lane' }, h('div', { class: 'bd-agent' }, a), track);
  });
  return h('div', { class: 'bd-lanes' }, h('div', { class: 'bd-lane bd-axisrow' }, h('div', { class: 'bd-agent' }), axis), rows,
    h('div', { class: 'bd-legend' },
      // Bar colour is the agent's role; the ending is drawn on top of it.
      ['planner', 'worker', 'reviewer'].filter((role) => [...runs.values()].some((r) => r.role === role))
        .map((role) => h('span', { class: 'lg' }, h('span', { class: 'bd-sw role-' + role }), role)),
      h('span', { class: 'lg' }, h('span', { class: 'bd-sw neutral fail' }), 'ended otherwise'),
      h('span', { class: 'lg' }, h('span', { class: 'bd-sw neutral running' }), 'running'),
      h('span', { class: 'lg' }, h('span', { class: 'bd-mark m-task_added static' }), 'task added'),
      h('span', { class: 'lg' }, h('span', { class: 'bd-mark m-finding_posted static' }), 'finding'),
      h('span', { class: 'lg' }, h('span', { class: 'bd-mark m-task_completed static' }), 'task completed')));
}

function dataText(data) {
  if (!data || typeof data !== 'object') return '';
  return Object.entries(data).map(([k, v]) => `${k}=${typeof v === 'object' ? JSON.stringify(v) : v}`).join('  ');
}

export function eventLog(d, o) {
  const t0 = new Date(d.session.started).getTime();
  const evs = B.allEvents ? d.events : d.events.slice(-60);
  const out = h('div', { class: 'bd-log' });
  if (d.events.length > evs.length || d.events_truncated) {
    out.append(h('button', { type: 'button', class: 'linkbtn', onclick: () => { B.allEvents = true; changed(o); } },
      `Show all ${d.events.length} events${d.events_truncated ? ' (the server sent the last 5000)' : ''}`));
  }
  out.append(h('table', { class: 'bd-events' }, h('tbody', null, evs.map((e) => h('tr', null,
    h('td', { class: 'bd-t', title: whenFull(e.at) }, '+' + dur(new Date(e.at).getTime() - t0)),
    h('td', { class: 'bd-who' }, e.agent || '-'),
    h('td', { class: 'bd-ty' }, e.type),
    h('td', { class: 'bd-dt' }, clipText(dataText(e.data), 400)),
    h('td', null, e.run ? h('button', { type: 'button', class: 'linkbtn', title: e.run, onclick: () => openRun(e.run) }, 'run') : null),
  )))));
  return out;
}

// nowView is one row per agent that has run: what it is doing now, since
// when, its last action and its model calls so far (from d.now).
export function nowView(d) {
  const now = d.now || [];
  if (!now.length) return h('div', { class: 'dnote' }, 'No agent has run yet.');
  const ago = (t) => (t ? dur(Math.max(0, Date.now() - new Date(t).getTime())) : '');
  return h('div', { class: 'bd-now', role: 'list' }, now.map((a) => h('div', { class: 'bd-now-row st-' + a.state, role: 'listitem' },
    h('span', { class: 'bd-sw role-' + a.role, title: a.role }),
    h('b', { class: 'bd-now-a' }, a.agent),
    h('span', { class: 'bd-now-d' }, a.doing, a.title ? h('span', { class: 'bd-who' }, ' ', clipText(firstLine(a.title), 80)) : null),
    h('span', { class: 'bd-now-t', title: a.since ? 'since ' + whenFull(a.since) : '' }, a.since && a.state !== 'finished' ? `for ${ago(a.since)}` : ''),
    h('span', { class: 'bd-now-l', title: a.last_at ? whenFull(a.last_at) : '' }, a.last_action ? `last: ${a.last_action}${a.last_at ? ', ' + ago(a.last_at) + ' ago' : ''}` : ''),
    h('span', { class: 'bd-now-c' }, `${a.calls} model call${a.calls === 1 ? '' : 's'}`),
    a.run ? h('button', { type: 'button', class: 'linkbtn', title: 'Open this run in the Timeline tab: ' + a.run, onclick: () => openRun(a.run) }, 'run') : null)));
}

// B.direction is the direction being written, kept across redraws.
B.direction = { text: '', target: '', action: '', sending: false, err: null, msg: null };

// directionsView lists the person's directions and, in write mode while
// the session runs, offers a form to give one: text for the session, the
// planner or one task, with at most one action. Null when there is
// nothing to show.
export function directionsView(d, o) {
  const dirs = d.directions || [];
  const canWrite = S.write && !d.ended;
  if (!dirs.length && !canWrite) return null;
  const out = h('div', { class: 'bd-dirs' });
  for (const x of dirs) {
    const who = x.task ? `task ${x.task}` : x.for === 'planner' ? 'the planner' : 'the session';
    out.append(h('div', { class: 'bd-dir st-' + x.status },
      h('div', { class: 'bd-nh' }, h('b', null, x.id), h('span', { class: 'bd-who' }, `for ${who}, from ${x.by}`), h('span', { class: 'bd-st' }, x.state),
        x.by_agent ? h('span', { class: 'bd-byagent' }, 'given by an agent') : null),
      h('div', { class: 'bd-dq' }, x.text),
      x.result ? h('div', { class: 'bd-who' }, 'done: ' + x.result) : null));
  }
  if (canWrite) out.append(directionForm(d, o));
  return out;
}

function directionForm(d, o) {
  const st = B.direction;
  const id = d.session.id;
  const ta = h('textarea', { rows: '2', maxlength: '2000', 'data-k': 'dir-text', 'aria-label': 'Direction',
    placeholder: 'What should change? For example: Only look at api.log; the other logs are noise.',
    oninput: (e) => { st.text = e.target.value; } });
  ta.value = st.text;
  const tasks = d.tasks || [];
  const target = h('select', { 'aria-label': 'For', 'data-k': 'dir-target', onchange: (e) => { st.target = e.target.value; st.action = ''; st.armCancel = false; changed(o); } },
    h('option', { value: '' }, 'the session'), h('option', { value: 'planner' }, 'the planner'),
    tasks.filter((t) => t.status !== 'done' && t.status !== 'dropped' && t.status !== 'invalidated').map((t) => h('option', { value: t.id }, `task ${t.id}: ${clipText(firstLine(t.title), 50)}`)));
  target.value = st.target;
  const task = tasks.find((t) => t.id === st.target);
  const actions = [['', 'no action, just tell them'], ['replan', 'ask the planner to replan']];
  if (task && ['open', 'claimed', 'waiting'].includes(task.status)) actions.push(['cancel', `cancel task ${task.id}`]);
  if (task && task.status === 'failed') actions.push(['reopen', `reopen task ${task.id} for one more attempt`]);
  const action = h('select', { 'aria-label': 'Action', 'data-k': 'dir-action', onchange: (e) => { st.action = e.target.value; if (st.armCancel) { st.armCancel = false; changed(o); } } },
    actions.map(([v, l]) => h('option', { value: v }, l)));
  action.value = actions.some(([v]) => v === st.action) ? st.action : '';
  const btn = h('button', { type: 'button', class: 'btn-primary', disabled: st.sending, onclick: async () => {
    const text = st.text.trim();
    if (!text) { st.err = 'Write the direction first.'; changed(o); return; }
    const body = { text };
    if (st.target === 'planner') body.to = 'planner';
    else if (st.target) body.task = st.target;
    if (action.value) body.action = action.value;
    // Cancelling a task is confirmed in the page (not window.confirm, which
    // freezes the page for an agent driving it): the first press asks.
    if (body.action === 'cancel' && st.armCancel !== body.task) { st.armCancel = body.task; st.err = null; st.msg = null; changed(o); return; }
    st.armCancel = false;
    st.sending = true; st.err = null; st.msg = null; changed(o);
    try {
      const res = await apiSend('POST', `/api/board/sessions/${enc(id)}/directions`, body);
      st.text = ''; st.action = '';
      st.msg = res.direction ? `Recorded as ${res.direction.id}.${res.direction.result ? ' ' + res.direction.result + '.' : ''}` : 'Recorded.';
    } catch (e) {
      st.err = e.code === 'busy' ? 'Another change to this session is being recorded. Try again in a moment.' : e.message;
    }
    st.sending = false;
    await recorded(o);
  } }, st.sending ? 'Recording...' : st.armCancel && st.armCancel === st.target ? `Yes, cancel task ${st.armCancel}` : 'Give direction');
  const armed = !!st.armCancel && st.armCancel === st.target && !st.sending;
  return h('div', { class: 'bd-dform bd-dirform' },
    h('div', { class: 'fl' }, 'Give the team a direction'), ta,
    h('div', { class: 'ch-row' }, h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'For'), target),
      h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'Action'), action), btn,
      armed ? h('button', { type: 'button', class: 'btn-ghost', onclick: () => { st.armCancel = false; changed(o); } }, 'Keep the task') : null),
    armed ? h('div', { class: 'dnote bd-confirm', role: 'status' }, `Cancel task ${st.armCancel}? Its worker is stopped and the task is dropped. Press "Yes, cancel task ${st.armCancel}" to go ahead.`) : null,
    h('div', { class: 'fn' }, 'The planner sees it at its next wake (a replan wakes it now); a task\'s worker sees it when it next takes the task. It cannot change the brief\'s limits, tools or folders.'),
    st.msg ? h('div', { class: 'dnote' }, st.msg) : null,
    st.err ? h('div', { class: 'derr', role: 'alert' }, st.err) : null);
}

registerTab({
  id: 'board',
  label: 'Board',
  render(view) {
    if (view.id === 'view-board') { draw(); load(); }
  },
  toolbar() {},
  legend() { return []; },
  hashParams() { return B.picked && B.id ? [['session', B.id]] : []; },
  fromHash(p) {
    const id = p.get('session');
    if (id && id !== B.id) { B.id = id; B.picked = true; B.detail = null; B.version = ''; B.open.clear(); setTimeout(tick, 0); }
  },
});
