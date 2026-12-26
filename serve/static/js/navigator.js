// The navigator: the top of Inspect. It shows the goal the run on show
// belongs to, so the person can see which run they are inside and move to
// another. Two faces, switched at its top left (or with B):
//
//   Over time  one lane per agent (a board session, on clock time) or per
//              start (a goal run several times, on call numbers); the run
//              on show is marked. A marker with a number on a call says how
//              many experiments were forked there; opening it goes to
//              Experiment.
//   Board      the session's tasks, findings and event log; each entry
//              opens the run that put it there.
//
// It folds (M) and has a divider to drag; each face keeps its own height.
// Everything shown is model output or task text: only placed with
// textContent (h()).
import { $, h, S, dur, firstLine, clipText, sessionInfo, sessionInfoCached } from './core.js';
import { taskTree, eventLog } from './board.js';
import { boardMatch } from './filters.js';
import { currentGoal, goalOfRun, goInspect, goExperiment, expName, runLabel, endingWords, policyName, modeNow } from './modes.js';

const N = {
  face: 'time', // 'time' or 'board'
  folded: false,
  filter: '', // the Board face's search filter, kept across redraws
  h: { time: null, board: null }, // heights chosen with the divider, px
  sig: '',
};

const MIN_H = 48;
const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;

// ---------- the frame ----------
function frame() {
  let nv = $('#navigator');
  if (nv) return nv;
  nv = h('section', { id: 'navigator', class: 'nv', 'aria-label': 'Navigator: the goal this run belongs to' },
    h('div', { class: 'nv-head' }),
    h('div', { class: 'nv-body cga-scroll' }),
    h('div', { class: 'nv-div', role: 'separator', 'aria-orientation': 'horizontal', tabindex: '0', title: 'Drag to give the navigator more or less room (arrow keys too; double click resets)' }));
  $('#center').prepend(nv);
  nv.addEventListener('click', onClick);
  divider(nv.querySelector('.nv-div'));
  return nv;
}

function onClick(e) {
  const face = e.target.closest('[data-face]');
  if (face) { setFace(face.dataset.face); return; }
  if (e.target.closest('[data-fold]')) { setFolded(!N.folded); return; }
  const exp = e.target.closest('[data-exps]');
  if (exp) { e.stopPropagation(); openExps(exp, JSON.parse(exp.dataset.exps)); return; }
  const go = e.target.closest('[data-run]');
  if (go) {
    const call = go.dataset.call ? Number(go.dataset.call) : null;
    if (call != null) goInspect(go.dataset.run, { tab: S.tab === 'context' ? 'context' : 'timeline', call });
    else if (go.dataset.run !== S.runId) goInspect(go.dataset.run);
  }
}

export function setFace(f) {
  if (f === N.face) return;
  N.face = f;
  N.sig = '';
  renderNavigator();
}
export function setFolded(f) {
  N.folded = f;
  N.sig = '';
  renderNavigator();
}

// divider lets the person drag the navigator's lower edge.
function divider(el) {
  let startY = 0, startH = 0, dragging = false;
  const body = () => $('#navigator .nv-body');
  const maxH = () => Math.max(MIN_H, $('#center').clientHeight - 170);
  const set = (px) => {
    const v = Math.round(Math.min(maxH(), Math.max(MIN_H, px)));
    N.h[N.face] = v;
    body().style.height = v + 'px';
    el.setAttribute('aria-valuenow', String(v));
  };
  el.addEventListener('pointerdown', (e) => {
    if (N.folded) return;
    dragging = true; startY = e.clientY; startH = body().getBoundingClientRect().height;
    el.setPointerCapture(e.pointerId);
    document.body.classList.add('nv-dragging');
    e.preventDefault();
  });
  el.addEventListener('pointermove', (e) => { if (dragging) set(startH + e.clientY - startY); });
  const end = () => { dragging = false; document.body.classList.remove('nv-dragging'); };
  el.addEventListener('pointerup', end);
  el.addEventListener('pointercancel', end);
  el.addEventListener('dblclick', () => { N.h[N.face] = null; N.sig = ''; renderNavigator(); });
  el.addEventListener('keydown', (e) => {
    if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown') return;
    e.preventDefault();
    set(body().getBoundingClientRect().height + (e.key === 'ArrowDown' ? 24 : -24));
  });
}

// ---------- drawing ----------
// renderNavigator draws the navigator for the goal of the run on show. It
// is cheap to call often: it redraws only when what it shows changed.
export function renderNavigator() {
  if (!$('#center')) return;
  const nv = frame();
  const on = modeNow() === 'inspect';
  nv.hidden = !on;
  if (!on) return;
  const g = currentGoal();
  const sid = g && g.kind === 'session' ? g.session : null;
  const info = sid ? sessionInfoCached(sid) : null;
  if (sid) sessionInfo(sid).then((i) => { if (i !== info) renderNavigator(); }, () => {});
  const sig = JSON.stringify([N.face, N.folded, g, S.runId, info && info.detail && info.detail.version, info && info.ended,
    S.detail && S.detail.run.id, Math.round($('#center').clientWidth / 40)]);
  // A running session's lanes grow with the clock.
  if (sig === N.sig && !(info && !info.ended)) return;
  N.sig = sig;
  const head = nv.querySelector('.nv-head');
  const body = nv.querySelector('.nv-body');
  const div = nv.querySelector('.nv-div');
  head.replaceChildren(...headParts(g, info));
  body.hidden = N.folded;
  div.hidden = N.folded;
  nv.classList.toggle('folded', N.folded);
  if (N.folded) return;
  const top = body.scrollTop;
  const act = document.activeElement;
  const fk = act && body.contains(act) && act.dataset ? act.dataset.k : null;
  const fsel = fk && 'selectionStart' in act ? [act.selectionStart, act.selectionEnd] : null;
  let content;
  if (!g) content = [h('div', { class: 'nv-note' }, S.goals ? 'This run is not part of a goal in the list.' : 'Loading the goal...')];
  else if (N.face === 'board') content = boardFace(g, info);
  else if (g.kind === 'session') content = sessionMap(g, info);
  else if (g.kind === 'runs') content = startsMap(g);
  else content = chatMap(g);
  body.replaceChildren(...[content].flat().filter(Boolean));
  const branch = branchNote(g);
  if (branch) body.append(branch);
  // Height: the person's choice for this face, else what the content needs
  // up to a share of the window (the map a quarter, the board nearly half).
  body.style.height = '';
  const want = N.h[N.face] || Math.min(body.scrollHeight + 2, Math.round(window.innerHeight * (N.face === 'board' ? 0.45 : 0.25)));
  body.style.height = Math.max(MIN_H, want) + 'px';
  body.scrollTop = top;
  if (fk) {
    const el = [...body.querySelectorAll('[data-k]')].find((x) => x.dataset.k === fk);
    if (el) { el.focus({ preventScroll: true }); if (fsel) try { el.setSelectionRange(fsel[0], fsel[1]); } catch (e) { /* not a text field */ } }
  }
}

function headParts(g, info) {
  const seg = h('div', { class: 'seg-group nv-faces', role: 'group', 'aria-label': 'Navigator face' },
    h('button', { type: 'button', 'aria-pressed': N.face === 'time' ? 'true' : 'false', data: { face: 'time' }, title: 'Agents over time (B switches)' }, 'Over time'),
    h('button', { type: 'button', 'aria-pressed': N.face === 'board' ? 'true' : 'false', data: { face: 'board' }, title: 'The board: tasks, findings, events (B switches)' }, 'Board'));
  let what = '';
  if (g && g.kind === 'session') what = `${plural(g.agents || 0, 'agent')}, ${plural(g.runs, 'run')}` + (info && !info.ended ? ', working' : '');
  else if (g && g.kind === 'runs') what = g.starts.length > 1 ? `${g.starts.length} separate starts of this goal` : 'one agent';
  else if (g) what = `a chat, ${plural(g.turns || 1, 'turn')}`;
  return [seg,
    h('span', { class: 'nv-title', title: g ? g.title : '' }, g ? firstLine(g.title) : ''),
    h('span', { class: 'nv-what' }, what),
    h('span', { class: 'spacer' }),
    h('button', { type: 'button', class: 'btn-ghost nv-fold', data: { fold: '1' }, title: N.folded ? 'Show the navigator (M)' : 'Fold the navigator to one line (M)', 'aria-expanded': N.folded ? 'false' : 'true' }, N.folded ? 'Unfold' : 'Fold')];
}

// expsAt groups a goal's experiments by the run and call they forked from.
function expsOf(g) {
  const m = new Map();
  for (const x of (g && g.experiments) || []) {
    const k = x.parent_run_id + '@' + x.fork_step;
    if (!m.has(k)) m.set(k, []);
    m.get(k).push(x);
  }
  return m;
}
// experimentsAt lists the experiments forked from one call of a run.
export function experimentsAt(run, step) {
  const g = goalOfRun(run);
  return (g && expsOf(g).get(run + '@' + step)) || [];
}

function marker(list, title) {
  return h('button', { type: 'button', class: 'nv-exp', data: { exps: JSON.stringify(list.map((x) => x.id)) },
    title: title || `${plural(list.length, 'experiment')} forked here: ${list.map(expName).join('; ')}. Opens in Experiment.` }, String(list.length));
}

// ---------- over time: starts of one goal, on call numbers ----------
function startsMap(g) {
  const max = Math.max(1, ...g.starts.map((s) => s.calls));
  const exps = expsOf(g);
  const pct = (c) => (max === 1 ? 0 : ((c - 1) / (max - 1)) * 100);
  const axis = h('div', { class: 'nv-track nv-axis' });
  const ticks = [...new Set([1, ...[5, 10, 15, 20, 25, 30, 40, 50, 75, 100, 150, 200].filter((t) => t < max), max])];
  for (const t of ticks) { const s = h('span', { class: 'nv-tick' }, String(t)); s.style.left = pct(t) + '%'; axis.append(s); }
  const rows = [h('div', { class: 'nv-lane nv-axisrow' }, h('span', { class: 'nv-lab' }, 'call'), axis, h('span', { class: 'nv-sum' }))];
  g.starts.forEach((s, i) => {
    const on = s.run === S.runId || branchBase() === s.run;
    const track = h('div', { class: 'nv-track' });
    const bar = h('button', { type: 'button', class: 'nv-bar' + (on ? ' on' : '') + (s.ended ? '' : ' running'), data: { run: s.run }, title: `Inspect ${g.starts.length > 1 ? 'start ' + (i + 1) : 'the run'}` });
    bar.style.left = '0%';
    bar.style.width = Math.max(1.2, pct(Math.max(1, s.calls))) + '%';
    track.append(bar);
    if (s.calls <= 80) {
      for (let c = 1; c <= s.calls; c++) {
        const d = h('button', { type: 'button', class: 'nv-dot', data: { run: s.run, call: c }, title: `Call ${c}`, tabindex: '-1' });
        d.style.left = pct(c) + '%';
        track.append(d);
      }
    }
    for (const [k, list] of exps) {
      const [run, step] = [k.slice(0, k.lastIndexOf('@')), Number(k.slice(k.lastIndexOf('@') + 1))];
      if (run !== s.run) continue;
      const m = marker(list);
      m.style.left = pct(step) + '%';
      track.append(m);
    }
    rows.push(h('div', { class: 'nv-lane' + (on ? ' on' : '') },
      h('button', { type: 'button', class: 'nv-lab', data: { run: s.run }, title: 'Inspect this start' },
        g.starts.length > 1 ? `start ${i + 1}: ` : '', h('b', null, policyName(s.policy))),
      track,
      h('span', { class: 'nv-sum' }, `${plural(s.calls, 'call')}, ${s.ended ? endingWords(s.terminal_reason) : 'running'}`)));
  });
  return [h('div', { class: 'nv-lanes' }, rows),
    h('div', { class: 'nv-note' }, 'Each lane is one start, measured in calls. Click a lane or a call to inspect it. A marker with a number shows experiments started at that call.')];
}

// ---------- over time: a board session, on clock time ----------
function sessionMap(g, info) {
  const d = info && info.detail;
  if (!d) return [h('div', { class: 'nv-note' }, 'Loading the session...')];
  const t0 = new Date(d.session.started).getTime();
  const runs = new Map();
  const marks = [];
  for (const e of d.events) {
    const at = new Date(e.at).getTime();
    const x = e.data || {};
    if (e.type === 'run_started' && e.run) {
      runs.set(e.run, { id: e.run, agent: e.agent, role: x.role, start: at, end: null, label: x.closing ? 'closing' : x.role === 'planner' ? `wake ${x.wake || ''}`.trim() : x.task_id || x.role, reason: '' });
    } else if (e.type === 'run_ended' && runs.has(e.run)) {
      const r = runs.get(e.run); r.end = at; r.reason = x.reason || ''; r.error = x.error;
    } else if (['task_added', 'finding_posted', 'task_completed', 'task_auto_completed', 'task_dropped', 'task_invalidated', 'finding_retracted', 'goal_finished'].includes(e.type)) {
      marks.push({ agent: e.agent, at, type: e.type, run: e.run, what: x.task_id || x.finding_id || '' });
    }
  }
  if (!runs.size) return [h('div', { class: 'nv-note' }, 'No agent has run yet.')];
  const now = Date.now();
  const t1 = Math.max(d.session.ended ? new Date(d.session.ended).getTime() : now, ...[...runs.values()].map((r) => r.end || now), t0 + 1000);
  const span = t1 - t0;
  const pct = (t) => Math.min(100, Math.max(0, ((t - t0) / span) * 100));
  const calls = new Map((d.runs || []).map((r) => [r.id, r.calls]));
  const exps = expsOf(g);
  const order = (a) => (a === 'planner' ? '0' : a === 'reviewer' ? '2' : '1') + a.replace(/(\d+)/, (m) => m.padStart(4, '0'));
  const agents = [...new Set([...runs.values()].map((r) => r.agent))].sort((a, b) => order(a).localeCompare(order(b)));
  const axis = h('div', { class: 'nv-track nv-axis' });
  const n = Math.max(1, Math.min(6, Math.floor(($('#center').clientWidth - 400) / 110)));
  for (let i = 0; i <= n; i++) { const t = h('span', { class: 'nv-tick' }, '+' + dur(Math.round((span * i) / n))); t.style.left = (i * 100 / n) + '%'; axis.append(t); }
  const rows = [h('div', { class: 'nv-lane nv-axisrow' }, h('span', { class: 'nv-lab' }, 'clock'), axis, h('span', { class: 'nv-sum' }))];
  const base = branchBase();
  for (const a of agents) {
    const track = h('div', { class: 'nv-track' });
    let mine = 0;
    let onLane = false;
    for (const r of runs.values()) {
      if (r.agent !== a) continue;
      mine++;
      const end = r.end || now;
      const on = r.id === S.runId || r.id === base;
      if (on) onLane = true;
      const cls = !r.end ? 'running' : r.reason === 'completed' && !r.error ? '' : 'fail';
      const seg = h('button', { type: 'button', class: `nv-seg role-${r.role || 'x'} ${cls}${on ? ' on' : ''}`, data: { run: r.id },
        title: `${r.agent} ${r.label}: ${r.end ? r.reason || 'ended' : 'running'}, ${dur(end - r.start)}. Click to inspect.` }, r.label);
      seg.style.left = pct(r.start) + '%';
      seg.style.width = Math.max(0.8, pct(end) - pct(r.start)) + '%';
      track.append(seg);
      const nCalls = calls.get(r.id) || 0;
      for (const [k, list] of exps) {
        const at = k.lastIndexOf('@');
        if (k.slice(0, at) !== r.id) continue;
        const step = Number(k.slice(at + 1));
        const m = marker(list);
        const frac = nCalls > 1 ? (step - 1) / (nCalls - 1) : 0;
        m.style.left = (pct(r.start) + frac * (pct(end) - pct(r.start))) + '%';
        track.append(m);
      }
    }
    for (const mk of marks) {
      if (mk.agent !== a) continue;
      const el = h('button', { type: 'button', class: 'nv-mark m-' + mk.type, data: mk.run ? { run: mk.run } : null, tabindex: '-1',
        title: `${mk.type.replace(/_/g, ' ')}${mk.what ? ' ' + mk.what : ''} at +${dur(mk.at - t0)}` });
      el.style.left = pct(mk.at) + '%';
      track.append(el);
    }
    rows.push(h('div', { class: 'nv-lane' + (onLane ? ' on' : '') }, h('span', { class: 'nv-lab' }, h('b', null, a)), track, h('span', { class: 'nv-sum' }, plural(mine, 'run'))));
  }
  return [h('div', { class: 'nv-lanes' }, rows),
    h('div', { class: 'nv-note' }, 'Each lane is one agent; each bar one run of it (a task, or a planner wake), on clock time. Click a bar to inspect it. Dots are board entries; a marker with a number shows experiments forked from that run.')];
}

// ---------- over time: a chat with no team ----------
function chatMap(g) {
  const turns = g.turn_runs || [];
  return [h('div', { class: 'nv-turns' }, turns.map((run, i) => h('button', { type: 'button', class: 'nv-turn' + (run === S.runId ? ' on' : ''), data: { run } }, `turn ${i + 1}`))),
    h('div', { class: 'nv-note' }, 'A chat with no team: each turn is one run of the chat agent.')];
}

// ---------- a branch of an experiment ----------
// branchBase is the run the run on show was forked from, when it is a
// branch of an experiment (the map draws its base marked instead).
function branchBase() {
  const r = S.detail && S.detail.run.id === S.runId ? S.detail.run : S.runs.find((x) => x.id === S.runId);
  if (!r || !r.parent_run_id || r.agent_role === 'chat') return null;
  let cur = r;
  for (let i = 0; cur && cur.parent_run_id && i < 50; i++) {
    const p = S.runs.find((x) => x.id === cur.parent_run_id);
    if (!p) return cur.parent_run_id;
    cur = p;
    if (!p.parent_run_id || p.session_id) break;
  }
  return cur.id;
}
function branchNote(g) {
  const r = S.detail && S.detail.run.id === S.runId ? S.detail.run : null;
  if (!r || !r.parent_run_id || !r.group_id) return null;
  return h('div', { class: 'nv-branch' }, 'You are inside ', h('b', null, runLabel(r.id)), `, forked from ${runLabel(r.parent_run_id)} at call ${r.fork_step}. The map marks its base. `,
    h('button', { type: 'button', class: 'linkbtn', onclick: () => goExperiment(r.group_id) }, 'Open its experiment'));
}

// ---------- the board face ----------
function boardFace(g, info) {
  if (!g || g.kind !== 'session') {
    return [h('div', { class: 'nv-note nv-noboard' }, g && g.kind === 'runs'
      ? 'This goal has no board: each start was one agent working alone.'
      : 'This goal has no board: the chat agent answered without a team.')];
  }
  const d = info && info.detail;
  if (!d) return [h('div', { class: 'nv-note' }, 'Loading the board...')];
  // board.js's pieces: the task tree (findings and runs under each task)
  // and the event log; their "run" links open that run here in Inspect.
  // Answering, directions and Stop are Work's.
  const o = { onChange: () => { N.sig = ''; renderNavigator(); } };
  const c = d.counts || {};
  const cfg = d.session.config || {};
  const chips = [];
  const add = (k, v) => { if (v != null && v !== '') chips.push(h('span', { class: 'nv-chip' }, k + ' ', h('b', null, String(v)))); };
  add('decomposition', cfg.decomposition);
  add('workers', cfg.workers);
  add('wake', cfg.wake_rule === 'every_n' ? `every ${cfg.wake_every}` : cfg.wake_rule);
  add('decider', cfg.goal_decider);
  for (const role of ['planner', 'worker', 'reviewer']) if (cfg[role]) add(role, `${cfg[role].model || 'default'} / ${cfg[role].policy}`);
  if (cfg.limits) add('limits', `${cfg.limits.max_tasks} tasks, ${cfg.limits.max_planner_wakes} wakes${cfg.limits.max_planner_calls ? ` (${cfg.limits.max_planner_calls} planner calls)` : ''}, ${cfg.limits.max_model_calls} work calls${cfg.limits.closing_calls ? ` and ${cfg.limits.closing_calls} for closing` : ''}, ${cfg.limits.max_wall_time}`);
  if (d.session.group_id) add('group', d.session.group_id);
  if (d.session.parent_session_id) add('forked from', d.session.parent_session_id);
  const total = ['open', 'claimed', 'done', 'failed', 'dropped', 'waiting', 'invalidated'].reduce((a, k) => a + (c[k] || 0), 0);
  const retracted = d.findings.filter((f) => f.retracted).length;
  const head = h('div', { class: 'nv-bsum' },
    h('span', null, `${total} tasks: ${c.done || 0} done, ${c.failed || 0} failed, ${c.claimed || 0} in progress, ${c.waiting || 0} waiting for a decision, ${c.open || 0} open, ${c.dropped || 0} dropped`
      + (c.invalidated ? `, ${c.invalidated} invalidated` : '') + `; ${d.findings.length} findings${retracted ? ` (${retracted} retracted)` : ''}; ${d.runs.length} agent runs; session ${d.session.id}`),
    h('button', { type: 'button', class: 'linkbtn', onclick: () => S.goWork && S.goWork('session:' + d.session.id), title: 'Answer decisions, give directions or stop the session in Work' }, 'Answer, direct or stop in Work'),
    chips.length ? h('div', { class: 'nv-chips' }, chips) : null);
  // The search filter: matching tasks, and matching findings under their
  // task (a task shown only for its findings is not counted as a match).
  const m = boardMatch(N.filter);
  const ts = d.tasks.filter(m.task);
  const fs = d.findings.filter(m.finding);
  let view = d;
  if (m.on) {
    const keep = new Set([...ts.map((t) => t.id), ...fs.map((f) => f.task).filter(Boolean)]);
    view = { ...d, tasks: d.tasks.filter((t) => keep.has(t.id)), findings: fs };
  }
  const box = h('input', { type: 'search', class: 'wk-filter', 'data-k': 'nv-filter', placeholder: 'Filter tasks and findings', 'aria-label': 'Filter the board', spellcheck: 'false',
    oninput: (e) => { N.filter = e.target.value; N.sig = ''; renderNavigator(); } });
  box.value = N.filter;
  const filter = h('div', { class: 'nv-filterrow' }, box,
    m.on ? h('span', { class: 'wk-note', role: 'status' }, `${fs.length} of ${d.findings.length} findings, ${ts.length} of ${d.tasks.length} tasks`) : null,
    m.on ? h('button', { type: 'button', class: 'btn-ghost', onclick: () => { N.filter = ''; N.sig = ''; renderNavigator(); const f = $('#navigator [data-k="nv-filter"]'); if (f) f.focus(); } }, 'Clear') : null);
  return [head, filter, h('div', { class: 'nv-board' },
    h('div', { class: 'nv-col' }, h('div', { class: 'nv-colh' }, 'Tasks, with their findings and runs'), view.tasks.length || !m.on ? taskTree(view, o) : h('div', { class: 'dnote' }, 'Nothing matches the filter.')),
    h('div', { class: 'nv-col nv-log' }, h('div', { class: 'nv-colh' }, 'Event log'), eventLog(d, o)))];
}

// ---------- the experiments menu ----------
let menuEl = null;
function closeMenu() { if (menuEl) { menuEl.remove(); menuEl = null; } }
// openExps lists experiments (ids) beside the element that was clicked;
// one experiment opens straight away.
export function openExps(anchor, ids) {
  closeMenu();
  const all = new Map();
  for (const g of S.goals || []) for (const x of g.experiments) all.set(x.id, x);
  const list = ids.map((id) => all.get(id) || { id, label: id });
  if (list.length === 1) { goExperiment(list[0].id); return; }
  const r = anchor.getBoundingClientRect();
  menuEl = h('div', { class: 'nv-menu', role: 'menu' }, h('div', { class: 'nv-menuh' }, `${plural(list.length, 'experiment')} forked here: open one in Experiment`),
    list.map((x) => h('button', { type: 'button', role: 'menuitem', class: 'nv-menuitem', onclick: () => { closeMenu(); goExperiment(x.id); } },
      h('b', null, expName(x)), h('span', null, `${x.mode || ''} fork, ${plural(x.runs || 0, 'run')}`))));
  document.body.append(menuEl);
  menuEl.style.left = Math.min(r.left, window.innerWidth - 340) + 'px';
  menuEl.style.top = (r.bottom + 4) + 'px';
  menuEl.querySelector('button').focus();
}
S.openExps = openExps;
S.experimentsAt = experimentsAt;
document.addEventListener('click', (e) => { if (menuEl && !menuEl.contains(e.target)) closeMenu(); });
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && menuEl) { closeMenu(); e.stopPropagation(); return; }
  if (e.altKey || e.ctrlKey || e.metaKey || modeNow() !== 'inspect') return;
  const t = e.target;
  if (t && t.closest && t.closest('input, textarea, select, [contenteditable]')) return;
  if (e.key === 'm' || e.key === 'M') setFolded(!N.folded);
  else if (e.key === 'b' || e.key === 'B') setFace(N.face === 'time' ? 'board' : 'time');
}, true);

S.renderNavigator = renderNavigator;
setInterval(() => { if (modeNow() === 'inspect') renderNavigator(); }, 3000);
let rt = 0;
window.addEventListener('resize', () => { clearTimeout(rt); rt = setTimeout(() => { N.sig = ''; renderNavigator(); }, 150); });
