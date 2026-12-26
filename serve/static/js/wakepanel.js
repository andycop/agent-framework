// A wake of the planner, told like a task: why it woke, what had changed, what
// it decided and what budget it saw (the summary), and what it did in order
// (the detail).
import { h } from './core.js';
import { ms, plural, span, noteOf, wakeTitle, whyOf, budgetAt, kindOfEvent, taskOfEvent, wordsOfEvent } from './session.js';
import { hms, kids, long, derived, ref, refs, list, sec, line, sub, bar, count } from './ui.js';
import { flatRow, foldRow } from './taskpanel.js';
import { reportChange } from './reports.js';

// causeWords says what set the planner off, from the kinds the runner records.
function causeWords(m, c) {
  const ids = c.ids || [], ask = (id) => { const q = m.reqOf.get(id); return q ? h('button', { type: 'button', class: 'linkbtn', data: { ask: q.id } }, q.site || id) : id; };
  switch (c.kind) {
    case 'started': return 'The goal had just started.';
    case 'idle': return 'No task was open or being worked on.';
    case 'task_finished': return [ids.length === 1 ? 'A task ended: ' : 'Tasks ended: ', refs(ids), '.'];
    case 'fact_posted': return ['New facts: ', refs(ids, 'made'), '.'];
    case 'decision_answered': return ['You answered: ', list(ids.map(ask)), '.'];
    case 'decision_answered_late': return ['You answered after the default had applied: ', list(ids.map(ask)), '.'];
    case 'decision_timed_out': return ['Nobody answered in time: ', list(ids.map(ask)), '.'];
    case 'site_answer_changed': return ['You changed your answer: ', list(ids.map(ask)), '.'];
    case 'direction': return `You gave the team a direction (${ids.join(', ')}).`;
    case 'answer_rejected': return 'The reviewer sent the answer back.';
    case 'retry': return 'The wake before it failed.';
    default: return String(c.kind || '').replace(/_/g, ' ') + '.';
  }
}

function newsLines(m, w) {
  const c = w.news, by = (how) => c.decisions.filter((x) => x.how === how);
  const asks = (xs) => list(xs.map((x) => { const q = m.reqOf.get(x.id); return [h('button', { type: 'button', class: 'linkbtn', data: { ask: q ? q.id : x.id } }, q && q.site ? q.site : x.id), x.answer && !(q && q.site) ? ` (${x.answer})` : '', x.task ? [' for ', ref(x.task)] : '']; }));
  const said = (xs, a) => xs.filter((x) => { const q = m.reqOf.get(x.id); return q && q.site ? x.answer === a : a === 'other'; });
  const got = [...by('answered'), ...by('answered_late'), ...by('changed')];
  return [
    c.tasks_done.length ? line(h('b', null, 'Tasks done: '), refs(c.tasks_done)) : null,
    c.tasks_failed.length ? line(h('b', null, 'Tasks failed: '), refs(c.tasks_failed)) : null,
    c.findings.length ? line(h('b', null, 'New facts: '), refs(c.findings, 'made')) : null,
    said(got, 'allow').length ? line(h('b', null, 'You allowed: '), asks(said(got, 'allow'))) : null,
    said(got, 'refuse').length ? line(h('b', null, 'You refused: '), asks(said(got, 'refuse'))) : null,
    said(got, 'other').length ? line(h('b', null, 'You answered: '), asks(said(got, 'other'))) : null,
    by('timed_out').length ? line(h('b', null, 'Nobody answered in time: '), asks(by('timed_out'))) : null,
    c.directions.length ? line(h('b', null, 'Your directions: '), c.directions.join(', ')) : null,
    c.reopened.length ? line(h('b', null, 'Opened again: '), refs(c.reopened)) : null,
    c.renewed.length ? line(h('b', null, 'Fresh calls for another attempt: '), list(c.renewed.map((x) => [ref(x.task), ` (${x.calls})`]))) : null,
  ].filter(Boolean);
}

// reportWords is what a wake did to the report: the versions it wrote, their
// length, and how much longer or shorter than the one before.
export function reportWords(m, w) {
  const vs = m.versions.filter((v) => v.run === w.run);
  if (!vs.length) return w.did.reports.length ? `version ${w.did.reports.join(', ')}.` : 'not changed.';
  const v = vs[vs.length - 1], before = m.versions.filter((x) => (x.goal || 1) === (v.goal || 1) && x.version < vs[0].version).pop(), d = before ? v.chars - before.chars : 0;
  return `version ${vs.map((x) => x.version).join(', ')}, ${count(v.chars)} characters${before ? ` (${d < 0 ? '-' : '+'}${count(Math.abs(d))})` : ', the first one'}.`;
}

function goalWords(w) {
  const g = w.did.goal;
  if (g === 'met') return ['declared met. ', h('button', { type: 'button', class: 'linkbtn', data: { read: String(w.goal) } }, 'Read the answer')];
  if (g === 'no_answer') return ['ended without finding an answer; it says why. ', h('button', { type: 'button', class: 'linkbtn', data: { read: String(w.goal) } }, 'Read it')];
  if (g === 'proposed') return `an answer was put to the reviewer${w.did.verdict ? `, who ${w.did.verdict} it` : ''}.`;
  return w.end == null ? 'still being thought about.' : 'not met yet, so the work went on.';
}

export function wakeSummary(m, w) {
  const why = whyOf(m, w), up = (s) => s.slice(0, 1).toUpperCase() + s.slice(1) + '.';
  const news = newsLines(m, w), did = w.did, b = budgetAt(m, w), lim = m.cfg.limits || {};
  const max = b.maxPlanner || lim.max_planner_calls || 0, endsBad = w.end != null && w.endReason && w.endReason !== 'completed';
  return [
    sub(`${w.closing ? 'The closing turn' : `Wake ${w.n}${b.maxWakes ? ` of at most ${b.maxWakes}` : ''}`}, at ${hms(w.start)}. ${w.end == null ? `It has been going for ${span(Date.now() - w.start)}.` : `It took ${span(w.end - w.start)}.`}`),
    endsBad ? line(h('span', { class: 'wt-bad' }, 'It did not end as it should'), `: ${w.endReason.replace(/_/g, ' ')}.`) : null,
    sec('Calls', `${w.calls} in this wake`), max ? bar(w.callsSoFar, max) : null,
    max ? sub(`${w.callsSoFar} of the planner's ${max} calls used by the end of it.`) : null,
    w.closing ? null : [
      sec('Why it woke', w.causes ? null : why.worked ? derived('The recorded reason cannot be right, so this is what had changed since the last wake.') : 'as recorded'),
      w.causes ? w.causes.map((c) => line(causeWords(m, c))) : line(up(why.worked ? why.text : w.why || 'not recorded')),
      w.holds ? null : line(h('span', { class: 'wt-bad' }, `The record says "${w.why}", which does not fit`), ': no task had ended since the last wake.'),
      w.open != null ? sub(`On the board then: ${w.claimed || 0} in hand, ${w.open || 0} open.`) : null,
      w.prev || news.length ? [sec('What had changed', w.prev ? ['since ', ref(w.prev), ' began'] : 'since the goal started'), news.length ? news : line('Nothing we can see.')] : null],
    sec('What it decided'),
    w.round ? line(h('b', null, `Round ${w.roundNo}: `), w.note || 'no note was written.') : line(w.end == null ? 'No new round yet.' : 'No new round.'),
    did.tasks_added.length ? h('ul', { class: 'wt-made' }, did.tasks_added.map((x) => { const t = m.T.get(x.id); return h('li', null, ref(x.id), h('span', null, t ? t.title : '',
      h('small', null, x.calls ? `${x.calls} calls to spend. ` : '', x.replaces ? ['It replaces ', ref(x.replaces), '. '] : '', t && t.used.some((u) => u.brief) ? ['Built on ', refs(t.used.filter((u) => u.brief).map((u) => u.id), 'used')] : 'It names no fact.'))); })) : null,
    did.tasks_dropped.length ? line(h('b', null, 'Dropped: '), refs(did.tasks_dropped)) : null,
    did.tasks_invalidated.length ? line(h('b', null, 'Declared invalid: '), refs(did.tasks_invalidated)) : null,
    did.findings_retracted.length ? line(h('b', null, 'Facts retracted: '), refs(did.findings_retracted, 'used')) : null,
    did.asked.length ? line(h('b', null, 'Asked you: '), list(did.asked.map((id) => h('button', { type: 'button', class: 'linkbtn', data: { ask: id } }, id)))) : null,
    line(h('b', null, 'Report: '), reportWords(m, w)), reportChange(m, w),
    w.closing ? null : line(h('b', null, 'Goal: '), goalWords(w)),
    w.closing ? null : [sec('Budget at that moment', b.said ? 'what the planner was shown' : derived('This session did not record what the planner was shown. This is added up from the turns and the web events.')),
      b.total ? line(`${!b.said && b.running ? 'At least ' : ''}${b.spent} of ${b.total} work calls spent${b.reserved ? `, ${b.reserved} reserved` : ''}, ${b.said ? b.free : (b.running ? 'at most ' : '') + Math.max(0, b.total - b.spent)} free.`, b.running ? h('small', null, `${plural(b.running, 'turn')} going on.${b.said ? '' : ' The calls of a turn are known when it ends.'}`) : null) : null,
      b.fetches != null && b.maxFetches ? line(`${b.fetches} of ${b.maxFetches} web requests sent, ${Math.max(0, b.maxFetches - b.fetches)} left.`) : null,
      b.said && b.maxTasks ? line(`${b.tasks} of ${b.maxTasks} tasks made.`) : null,
      b.said && b.maxSecs ? line(`${span(b.secs * 1000)} of ${span(b.maxSecs * 1000)} gone.`) : null],
  ];
}

export function wakeDetail(m, w) {
  const rows = [], own = (m.d.events || []).filter((e) => e.run === w.run);
  let tasks = null;
  for (const e of own) {
    const x = e.data || {}, at = ms(e.at);
    if (e.type === 'run_started' || e.type === 'read_shortened') continue;
    if (e.type === 'task_added') { if (!tasks) { tasks = { at, ids: [], calls: 0 }; rows.push({ tasks }); } tasks.ids.push(x.task_id); tasks.calls += x.calls || 0; continue; }
    tasks = null;
    if (e.type === 'planner_woken') rows.push(flatRow(at, 'Woken: ' + (w.why || 'no reason recorded')));
    else if (e.type === 'round_noted') rows.push(foldRow(`wake:${w.id}:note`, at, `Wrote the note for round ${w.roundNo || ''}`, '', () => h('div', { class: 'wt-brief' }, noteOf(x.note))));
    else if (e.type === 'report_updated') rows.push(flatRow(at, `Wrote version ${x.version} of its report, ${count(x.chars)} characters`));
    else if (e.type === 'run_ended') rows.push(flatRow(at, `Stopped after ${plural(x.calls || w.calls, 'call')}`));
    else rows.push(flatRow(at, wordsOfEvent(e)));
  }
  const drawn = rows.map((r) => (!r.tasks ? r : foldRow(`wake:${w.id}:${r.tasks.ids[0]}`, r.tasks.at, [`Made ${plural(r.tasks.ids.length, 'task')}: `, r.tasks.ids.join(', ')], r.tasks.calls ? `${r.tasks.calls} calls given` : '',
    () => r.tasks.ids.map((id) => { const t = m.T.get(id); return t ? [line(ref(id), ' ', t.title), long('made:' + id, t.brief, 'wt-brief')] : line(id); }))));
  const end = w.end ?? Infinity;
  const others = (m.d.events || []).filter((e) => { const at = ms(e.at); return e.run !== w.run && at > w.start && at < end && !['web', 'commands', 'planning'].includes(kindOfEvent(e)) && e.type !== 'run_started' && e.type !== 'run_ended'; });
  return kids([
    h('div', { class: 'wt-turn open' }, h('div', { class: 'wt-turnh still' }, h('i', { class: 'how-planner' }), h('span', null, h('b', null, w.closing ? 'The closing turn' : `Wake ${w.n}`), h('small', null, ', ' + wakeTitle(w).replace(/^[A-Z](?!ound )/, (c) => c.toLowerCase()))),
      h('small', null, `${hms(w.start)}, ${span((w.end ?? Date.now()) - w.start)}, ${plural(w.calls, 'call')}`)), h('div', { class: 'wt-acts' }, drawn)),
    others.length ? h('div', { class: 'wt-turn' }, foldRow(`wake:${w.id}:others`, null, `Meanwhile: ${plural(others.length, 'thing')} happened while it was thinking`, '',
      () => others.map((e) => h('div', { class: 'wt-act wt-row' }, h('time', null, hms(ms(e.at))), h('span', null, wordsOfEvent(e)), h('span', { class: 'm2' }, taskOfEvent(e) ? ref(taskOfEvent(e)) : ''))))) : null,
  ]);
}
