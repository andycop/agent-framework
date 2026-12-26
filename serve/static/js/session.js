// A session's payload (GET /api/board/sessions/{id}) as the tabs of Work show
// it: tasks with the facts they made and used, the planner's wakes, rounds,
// the person's decisions by request, the turns of every agent, and events by
// kind. Nothing here touches the page, so it is tested in node.
//
// What a session recorded comes first. Where it recorded nothing (null in the
// payload: every session from before a field existed) the value is worked out
// from the text or the events, and marked: usedSaid, headSaid, restsSaid and
// the like are false, and the page puts a "worked out" tag on it.

export const ms = (iso) => { const t = iso ? Date.parse(iso) : NaN; return isNaN(t) ? null : t; };
export const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;
// span says a length of time in words, to the second.
export function span(t) {
  const s = Math.max(0, Math.round((t || 0) / 1000));
  if (s < 60) return `${s} s`;
  const m = Math.floor(s / 60), hh = Math.floor(m / 60);
  if (hh) return `${hh} h${m % 60 ? ` ${m % 60} min` : ''}`;
  return `${m} min${s % 60 ? ` ${s % 60} s` : ''}`;
}
export const flat = (s) => String(s || '').replace(/\s+/g, ' ').trim();
export const clip = (s, n) => { const t = String(s || ''); return t.length > n ? t.slice(0, n - 1).trimEnd() + '\u2026' : t; };
const byNum = (a, b) => (parseInt(a.slice(1), 10) || 0) - (parseInt(b.slice(1), 10) || 0);
const cap = (s) => s.slice(0, 1).toUpperCase() + s.slice(1);

// factsIn are the ids of facts a text names, in order of number.
export const factsIn = (text) => [...new Set(String(text || '').match(/\bF\d+\b/g) || [])].sort(byNum);

// headOf is a fact's one line: its headline, or the start of its text without
// the "T3 (b):" many begin with.
export function headOf(f) {
  if (f.headline) return f.headline;
  const text = flat(f.text).replace(/^T\d+\s*(\([^)]*\))?\s*[:.,-]\s*/, '');
  const stop = text.search(/[.;:]\s/);
  return clip(stop > 24 && stop < 90 ? text.slice(0, stop) : text, 90);
}

// noteOf is a round's note without the "Round 3:" it often begins with.
export const noteOf = (s) => cap(String(s || '').replace(/^round \d+\s*[:.,-]\s*/i, '').trim());

// ---------- wakes ----------
// A wake's id: W7, and W2.7 in the second goal (its numbers start again).
const wakeId = (w) => (w.closing ? `C${w.goal || 1}` : (w.goal || 1) > 1 ? `W${w.goal}.${w.wake}` : `W${w.wake}`);
const NONE = Object.freeze({ tasks_done: [], tasks_failed: [], findings: [], decisions: [], directions: [], reopened: [], renewed: [] });
const DID = Object.freeze({ tasks_added: [], tasks_dropped: [], tasks_invalidated: [], findings_retracted: [], asked: [], reports: [], goal: '', verdict: '' });
const some = (o, base) => { const out = { ...base }; for (const k of Object.keys(o || {})) if (o[k] != null) out[k] = o[k]; return out; };

// idsWords names tasks in a few words: T5, T7; T8 to T11; 6 tasks.
export function idsWords(ids) {
  const n = ids.map((x) => parseInt(x.slice(1), 10)), row = n.every((x, i) => !i || x === n[i - 1] + 1);
  return ids.length > 2 && row ? `${ids[0]} to ${ids[ids.length - 1]}` : ids.length < 5 ? listWords(ids) : `${ids.length} tasks`;
}
const listWords = (xs) => (xs.length > 1 ? `${xs.slice(0, -1).join(', ')} and ${xs[xs.length - 1]}` : xs[0] || '');

// wakeTitle says in one line what a wake decided.
export function wakeTitle(w) {
  const r = w.did, out = [];
  if (w.closing) return w.end == null ? 'Writing the closing report' : 'Wrote the closing report';
  if (r.goal === 'met') out.push('declared the goal met');
  if (r.goal === 'no_answer') out.push('ended the goal without an answer');
  if (r.goal === 'proposed') out.push(`proposed an answer${r.verdict === 'rejected' ? ' (the reviewer sent it back)' : r.verdict === 'approved' ? ' (the reviewer approved it)' : ''}`);
  if (r.tasks_added.length) out.push('added ' + idsWords(r.tasks_added.map((x) => x.id)));
  if (r.tasks_dropped.length) out.push('dropped ' + idsWords(r.tasks_dropped));
  if (r.tasks_invalidated.length) out.push(`declared ${idsWords(r.tasks_invalidated)} invalid`);
  if (r.findings_retracted.length) out.push(`retracted ${plural(r.findings_retracted.length, 'fact')}`);
  if (r.asked.length) out.push(`asked you ${r.asked.length === 1 ? 'a question' : plural(r.asked.length, 'question')}`);
  if (r.reports.length) out.push('updated the report');
  const said = out.length ? listWords(out) : w.status === 'claimed' ? 'thinking now' : w.status === 'failed' ? 'ended before it decided anything' : 'changed nothing';
  return w.roundNo ? `Round ${w.roundNo}: ${said}` : cap(said);
}

// whyOf says in a few words why a wake began: the causes the runner recorded,
// or its older one-line reason. Where that line cannot be right, what had
// changed says it instead, and worked is true.
export function whyOf(m, w) {
  const name = (id) => { const q = m.reqOf.get(id); return q && q.site ? q.site : id; }, names = (ids) => listWords(ids.map(name));
  if (w.closing) return { text: 'the work was over', worked: false };
  if (w.causes && w.causes.length) {
    const SAY = { started: () => 'the goal had just started', idle: () => 'no task was open or in hand', task_finished: (x) => `${idsWords(x)} ended`, fact_posted: (x) => `new facts ${listWords(x)}`,
      decision_answered: (x) => `you answered about ${names(x)}`, decision_answered_late: (x) => `you answered late about ${names(x)}`, decision_timed_out: (x) => `nobody answered in time about ${names(x)}`,
      site_answer_changed: (x) => `you changed your answer about ${names(x)}`, direction: () => 'you gave a direction', answer_rejected: () => 'the reviewer sent the answer back', retry: () => 'the wake before it failed' };
    return { text: w.causes.map((c) => (SAY[c.kind] && (c.ids || []).length + ['started', 'idle', 'direction', 'answer_rejected', 'retry'].includes(c.kind) ? SAY[c.kind](c.ids || []) : String(c.kind || '').replace(/_/g, ' '))).join('; '), worked: false };
  }
  if (w.holds) return { text: w.why.split(';')[0] || 'not recorded', worked: false };
  const n = w.news, did = { answered: 'you answered about', answered_late: 'you answered late about', changed: 'you changed your answer about', timed_out: 'nobody answered in time about' }, out = [];
  for (const how of Object.keys(did)) { const xs = n.decisions.filter((x) => x.how === how).map((x) => x.id); if (xs.length) out.push(`${did[how]} ${names(xs)}`); }
  if (n.directions.length) out.push('you gave a direction');
  if (!out.length && n.findings.length) out.push(n.findings.length > 3 ? `${n.findings.length} new facts` : `new facts ${listWords(n.findings)}`);
  return { text: out.join('; ') || 'nothing we can see had changed', worked: true };
}

function wakesOf(d, runs) {
  const spentSoFar = new Map(); // the planner's calls are given for each goal
  return (d.wakes || []).map((w) => {
    const run = runs.get(w.run);
    const x = {
      id: wakeId(w), raw: w, n: w.wake, goal: w.goal || 1, closing: !!w.closing, run: w.run,
      start: ms(w.started) ?? (run ? run.start : null), end: ms(w.ended), endReason: w.end_reason || '',
      calls: w.calls || 0, why: w.reason || '', causes: w.causes, holds: w.reason_holds !== false,
      open: w.open, claimed: w.claimed, roundNo: w.round || 0, note: noteOf(w.round_note),
      news: some(w.changed, NONE), did: some(w.decided, DID), budget: w.budget || null, prev: null,
    };
    // A wake has a state like a task: in hand while it runs, then done or failed.
    x.status = x.end == null ? (d.ended ? 'failed' : 'claimed') : x.endReason && x.endReason !== 'completed' ? 'failed' : 'done';
    x.callsSoFar = (spentSoFar.get(x.goal) || 0) + x.calls;
    spentSoFar.set(x.goal, x.callsSoFar);
    return x;
  }).map((w, i, all) => { w.prev = i ? all[i - 1].id : null; return w; });
}

// ---------- turns ----------
// How a worker's turn left its task, from what happened in it.
const HOW = { task_waiting: 'paused', task_released: 'cut' };
function runsOf(d) {
  const of = new Map();
  for (const e of d.events || []) {
    if (!e.run) continue;
    const x = of.get(e.run) || {};
    const v = e.data || {};
    if (e.type === 'run_started') { x.task = v.task_id || ''; x.wake = v.wake || 0; x.given = v.allocated || 0; } else if (e.type === 'task_completed') { x.how = v.status === 'failed' ? 'failed' : 'done'; }
    else if (e.type === 'task_auto_completed') x.how = 'done';
    else if (HOW[e.type]) { x.how = HOW[e.type]; if (v.reason) x.why = v.reason; }
    of.set(e.run, x);
  }
  // A carried task's runs belong to the session it was made in.
  const task = new Map();
  for (const t of d.tasks || []) if (!t.carried) for (const r of t.runs || []) task.set(r, t.id);
  return new Map((d.runs || []).map((r) => {
    const x = of.get(r.id) || {}, role = r.agent_role || (r.agent_name === 'planner' ? 'planner' : r.agent_name === 'reviewer' ? 'reviewer' : 'worker');
    const end = ms(r.ended);
    const how = role === 'planner' ? 'planner' : role === 'reviewer' ? 'review' : end == null ? 'running' : x.how || 'cut';
    return [r.id, { id: r.id, who: r.agent_name || role, role, start: ms(r.started), end, calls: r.calls || 0, task: x.task || task.get(r.id) || '', how, why: x.why || r.terminal_reason || '' }];
  }));
}

// cutWords says why a turn stopped before its task was done.
export function cutWords(why) {
  const s = String(why || '');
  const m = /(\d+)-minute limit/.exec(s);
  if (/timeout|max_duration/.test(s)) return m ? `stopped at its ${m[1]} minute limit` : 'stopped at its time limit';
  if (/max_turns/.test(s)) return 'stopped at its limit of turns';
  if (/context window|no longer fits/.test(s)) return 'stopped: the conversation no longer fits the model';
  if (/session reached its limit/.test(s)) return 'stopped: the session reached its limit of calls';
  if (/empty final reply/.test(s)) return 'ended with an empty reply';
  if (/max_tokens/.test(s)) return 'cut off in the middle of a reply';
  if (/board stop|cancell?ed|deadline/.test(s)) return 'stopped with the session';
  if (/model_error/.test(s)) return 'stopped by an error of the model';
  return 'ended before the task was done';
}

// ---------- decisions ----------
// waits: still open for the person, as Work has always counted it.
export const waits = (d, x) => !d.ended && (x.status === 'pending' || !!(x.answerable && x.status === 'defaulted'));

// requestsOf puts what the person was asked under the task that asked first.
// One website is one request, however many tasks asked for it: newer servers
// join them (entries), older sessions hold one decision each.
function requestsOf(d) {
  const out = [], bySite = new Map();
  for (const x of d.decisions || []) {
    let q = x.site ? bySite.get(x.site) : null;
    if (!q) {
      q = { id: x.id, site: x.site || '', task: x.task || '', asks: [], needs: [] };
      out.push(q);
      if (x.site) bySite.set(x.site, q);
    }
    q.asks.push(x);
    for (const t of [x.task, ...(x.entries || []).map((n) => n.task)]) if (t && t !== q.task && !q.needs.includes(t)) q.needs.push(t);
  }
  for (const q of out) {
    q.waiting = q.asks.some((x) => waits(d, x));
    q.updated = q.asks.reduce((n, x) => n + (x.new_since_answer || 0), 0);
  }
  return out;
}

// ---------- events ----------
export const KINDS = [['planning', 'Planning'], ['tasks', 'Tasks'], ['facts', 'Facts'], ['decisions', 'Your decisions'], ['web', 'Web'], ['commands', 'Commands']];
const WEB = new Set(['web_fetch', 'web_connection', 'dns_lookup', 'host_check', 'site_closed', 'site_reopened']);
export function kindOfEvent(e) {
  const t = e.type;
  if (WEB.has(t)) return 'web';
  if (t === 'run_command') return 'commands';
  if (t.startsWith('finding_')) return 'facts';
  if (t.startsWith('decision_') || t.startsWith('direction') || t === 'site_needed' || t === 'site_needs_seen') return 'decisions';
  if (t.startsWith('task_') || t === 'read_shortened') return 'tasks';
  return (t === 'run_started' || t === 'run_ended') && taskOfEvent(e) ? 'tasks' : 'planning';
}
export const taskOfEvent = (e) => e.task || (e.data && e.data.task_id) || '';
export const wordsOfEvent = (e) => e.summary || cap(String(e.type).replace(/_/g, ' '));

// ---------- the whole of it ----------
const memo = new WeakMap();
export function modelOf(d) {
  let m = memo.get(d);
  if (!m) { m = build(d); memo.set(d, m); }
  return m;
}

function build(d) {
  const s = d.session || {}, runs = runsOf(d), wakes = wakesOf(d, runs);
  const goals = s.goals || [];
  const findings = d.findings || [], known = new Set(findings.map((f) => f.id));
  const wakeOfTask = new Map(), callsOf = new Map();
  for (const w of wakes) for (const x of w.did.tasks_added) { wakeOfTask.set(x.id, w); callsOf.set(x.id, x.calls || 0); }

  // Tasks, with the facts each used: what the planner and the worker said,
  // or, where neither said anything, the facts its text names.
  const madeBy = new Map();
  for (const f of findings) { if (!madeBy.has(f.task)) madeBy.set(f.task, []); madeBy.get(f.task).push(f.id); }
  const tasks = (d.tasks || []).map((t) => {
    const made = madeBy.get(t.id) || [], mine = new Set(made);
    const said = t.uses != null || t.used != null;
    const brief = said ? t.uses || [] : factsIn(t.detail), result = said ? t.used || [] : factsIn(t.result);
    const used = [...new Set([...brief, ...result])].filter((f) => known.has(f) && !mine.has(f)).sort(byNum)
      .map((f) => ({ id: f, brief: brief.includes(f), result: result.includes(f) }));
    return {
      id: t.id, raw: t, title: t.title || '', brief: t.detail || '', result: t.result || '', status: t.status, goal: t.goal || 1, carried: !!t.carried,
      made, used, usedSaid: said, given: t.calls_allocated || callsOf.get(t.id) || 0, spent: t.calls_used || 0,
      created: ms(t.created), claimed: ms(t.claimed), done: ms(t.done), wake: wakeOfTask.get(t.id) || null, round: null,
      turns: [...runs.values()].filter((r) => r.task === t.id).sort((a, b) => a.start - b.start), asks: [], needs: [], prog: t.progress || null,
    };
  });
  const T = new Map(tasks.map((t) => [t.id, t]));

  // Rounds: a wake that made tasks started one. A task no wake made (a
  // worker added it) goes to the round it was made in.
  const rounds = [];
  if (tasks.some((t) => t.carried) || findings.some((f) => f.carried)) rounds.push({ id: 'R0', n: 0, goal: 0, wake: null, note: '', at: null, tasks: [], loose: [], carried: true });
  const nth = new Map();
  for (const w of wakes) {
    if (!w.did.tasks_added.length && !w.roundNo) continue;
    const n = w.roundNo || (nth.get(w.goal) || 0) + 1;
    nth.set(w.goal, n);
    w.roundNo = n;
    w.round = { id: 'R' + w.id, n, goal: w.goal, wake: w, note: w.note, at: w.start, tasks: [], loose: [], carried: false };
    rounds.push(w.round);
  }
  const real = rounds.filter((r) => !r.carried);
  if (!real.length && tasks.some((t) => !t.carried)) { const r = { id: 'R1', n: 1, goal: 1, wake: null, note: '', at: ms(s.started), tasks: [], loose: [], carried: false }; rounds.push(r); real.push(r); }
  const roundAt = (at) => [...real].reverse().find((r) => r.at == null || at == null || r.at <= at) || real[0];
  for (const t of tasks) {
    t.round = t.carried ? rounds[0] : (t.wake && t.wake.round) || roundAt(t.created);
    t.placed = !t.carried && !t.wake; // by time, not by the wake that made it
    if (t.round) t.round.tasks.push(t);
  }

  const usedBy = new Map();
  for (const t of tasks) for (const u of t.used) { if (!usedBy.has(u.id)) usedBy.set(u.id, []); usedBy.get(u.id).push(t.id); }

  // The answer of each goal, and the facts it rests on: as the planner said,
  // or those its answer (or, failing that, its report) names.
  const gs = goals.length ? goals : [{ n: 1, text: s.goal || '', answer: d.answer || '', outcome: s.outcome || '', state: d.ended ? 'done' : 'running' }];
  const versions = d.report_versions || [];
  const answers = gs.filter((g) => g.answer || g.report_version).map((g) => {
    const last = g.answer ? 'answer' : 'report';
    let rec = g.answer ? g.answer_uses : g.report_uses;
    if (rec == null && g.answer && gs.length === 1) rec = d.answer_uses;
    let from = last, rests = rec, said = rec != null;
    if (!said) {
      rests = factsIn(g.answer);
      if (!rests.some((f) => known.has(f)) && g.report_version) { rests = g.report_uses != null ? g.report_uses : factsIn(g.report); from = 'report'; said = g.report_uses != null; }
    }
    return { id: 'A' + (g.n || 1), n: g.n || 1, goal: g, kind: last, from, said, rests: [...new Set(rests)].filter((f) => known.has(f)).sort(byNum), text: g.answer || g.report || '', final: !!g.answer };
  });
  const rested = new Map();
  for (const a of answers) for (const f of a.rests) { if (!rested.has(f)) rested.set(f, []); rested.get(f).push(a.id); }

  // When the last report began: a fact posted after it could not be in it.
  const wrote = wakes.filter((w) => w.did.reports.length || w.did.goal).pop();
  const facts = findings.map((f) => {
    const by = usedBy.get(f.id) || [], inAnswer = rested.get(f.id) || [], at = ms(f.created);
    return {
      id: f.id, raw: f, task: f.task || '', who: f.author || '', at, head: headOf(f), headSaid: !!f.headline, text: f.text || '', refs: (f.refs || []).filter((r) => known.has(r)),
      used: by, answers: inAnswer, retracted: !!f.retracted, carried: !!f.carried,
      fate: f.retracted ? 'gone' : by.length ? 'used' : inAnswer.length ? 'report' : d.ended && wrote && at > wrote.start ? 'late' : 'loose',
    };
  });
  const F = new Map(facts.map((f) => [f.id, f]));
  // A fact whose task is not here (it was not carried over, or the planner
  // posted it) still has a place: the round it was posted in.
  for (const f of facts) if (!T.has(f.task)) { const r = f.carried ? rounds[0] : roundAt(f.at); if (r) r.loose.push(f.id); }

  const requests = requestsOf(d), R = new Map(requests.map((q) => [q.id, q])), reqOf = new Map();
  for (const q of requests) {
    for (const x of q.asks) reqOf.set(x.id, q);
    if (T.has(q.task)) T.get(q.task).asks.push(q); else { q.wake = wakes.find((w) => q.asks.some((x) => w.did.asked.includes(x.id))) || null; }
    for (const t of q.needs) if (T.has(t)) T.get(t).needs.push(q);
  }

  const web = d.web || {};
  return {
    d, id: s.id, live: !d.ended, start: ms(s.started), ended: ms(s.ended), multi: gs.length > 1, goals: gs, cfg: s.config || {},
    tasks, T, facts, F, wakes, W: new Map(wakes.map((w) => [w.id, w])), wakeOfRun: new Map(wakes.map((w) => [w.run, w])),
    rounds, answers, A: new Map(answers.map((a) => [a.id, a])), versions,
    requests, R, reqOf, runs, sites: [...(web.sites || []), ...(web.approved || []).map((a) => a.site || a)].map((x) => (typeof x === 'string' ? x : x.site || '')).filter(Boolean),
    linksSaid: tasks.filter((t) => !t.carried).every((t) => t.usedSaid || !['done', 'failed'].includes(t.status)),
  };
}

// has says whether an id is something the page can open: a task, a wake, a
// fact, a request or an answer.
export const has = (m, id) => !!id && (m.T.has(id) || m.W.has(id) || m.F.has(id) || m.R.has(id) || m.A.has(id));
// opens: what has the two panes under the timeline.
export const opens = (m, id) => !!id && (m.T.has(id) || m.W.has(id));

export const wakeName = (m, w) => (w.closing ? 'Planner, closing report' : `Planner, wake ${w.n}`) + (m.multi ? ` of goal ${w.goal}` : '');
export const roundName = (m, r) => (r.carried ? 'Carried over' : `Round ${r.n}`) + (m.multi && r.goal > 1 ? ` of goal ${r.goal}` : '');

// siteOf is the listed or allowed website a host or address belongs to.
export function siteOf(m, where) {
  const host = String(where || '').replace(/^\w+:\/\//, '').split(/[/?#]/)[0].split(':')[0];
  return m.sites.find((x) => host === x || host.endsWith('.' + x)) || host;
}

// budgetAt is what was left when a wake began. Newer sessions record it; for
// the others it is added up from the turns and the web events.
export function budgetAt(m, w) {
  const b = w.budget;
  if (b) {
    return { said: true, spent: b.work_spent, total: b.work_total, reserved: b.work_reserved || 0, free: b.work_free, running: b.in_flight || 0, planner: b.planner_calls, maxPlanner: b.max_planner_calls,
      wakes: b.wakes, maxWakes: b.max_wakes, tasks: b.tasks, maxTasks: b.max_tasks, secs: b.wall_seconds, maxSecs: b.max_wall_seconds,
      fetches: b.max_fetches != null && b.fetches_left != null ? b.max_fetches - b.fetches_left : null, maxFetches: b.max_fetches };
  }
  const lim = m.cfg.limits || {}, web = m.d.web, at = w.start, from = m.wakes.find((x) => x.goal === w.goal).start; // work calls are given for each goal too
  let spent = 0, running = 0;
  for (const r of m.runs.values()) {
    if (r.role === 'planner' || r.start < from) continue;
    if (r.end != null && r.end <= at) spent += r.calls; else if (r.start <= at && (r.end == null || r.end > at)) running++;
  }
  const cut = web && (web.truncated || web.checks_truncated);
  const fetches = web && !cut ? (web.fetches || []).filter((f) => f.sent && ms(f.at) <= at).length + (web.checks || []).filter((c) => ms(c.at) <= at).reduce((n, c) => n + (c.fetches || 0), 0) : null;
  return { said: false, spent, total: (m.d.work_budget && m.d.work_budget.total) || lim.max_model_calls || 0, running, planner: null, maxPlanner: lim.max_planner_calls || 0, wakes: null, maxWakes: lim.max_planner_wakes || 0,
    fetches, maxFetches: web ? web.max_fetches : null };
}

// ---------- the time axis ----------
// axisOf maps time to a line on which long stretches with nobody at work
// (between a goal and the next, or waiting overnight) are cut short.
export function axisOf(m, now) {
  const CUT = 90e3, KEEP = 14e3;
  const spans = [...m.runs.values()].filter((r) => r.start != null).map((r) => [r.start, r.end ?? now]).sort((a, b) => a[0] - b[0]);
  const from = Math.min(m.start ?? Infinity, spans.length ? spans[0][0] : Infinity);
  const a0 = isFinite(from) ? from : now;
  const parts = [];
  let x = 0, at = a0;
  const add = (a, b, idle) => { if (b <= a) return; const w = idle && b - a > CUT ? KEEP : b - a; parts.push({ a, b, x, w, idle: w !== b - a }); x += w; };
  for (const [a, b] of spans) { if (a > at) add(at, a, true); if (b > at) { add(Math.max(at, a), b); at = b; } }
  if (m.live && now > at) { add(at, now, true); at = now; }
  if (!parts.length) add(a0, a0 + 1000);
  const len = x;
  const seg = (t) => parts.find((p) => t <= p.b) || parts[parts.length - 1];
  return {
    a: a0, b: at, len, parts,
    x: (t) => { const p = seg(t); return Math.max(0, Math.min(len, p.x + (Math.max(p.a, Math.min(p.b, t)) - p.a) * p.w / (p.b - p.a))); },
    t: (v) => { const p = parts.find((q) => v <= q.x + q.w) || parts[parts.length - 1]; return p.a + (v - p.x) * (p.b - p.a) / p.w; },
  };
}

// lanesOf are the agents in order: the planner, the workers, the reviewer.
export function lanesOf(m) {
  const names = new Set([...m.runs.values()].map((r) => r.who));
  for (const n of m.d.now || []) if (n.agent) names.add(n.agent);
  const role = (n) => (n === 'planner' ? '0' : n === 'reviewer' ? '2' : '1');
  return [...names].sort((a, b) => (role(a) + a.replace(/\d+/, (x) => x.padStart(4, '0'))).localeCompare(role(b) + b.replace(/\d+/, (x) => x.padStart(4, '0'))));
}
