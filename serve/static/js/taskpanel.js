// What a selected thing is: a task, a wake of the planner, a fact or the
// answer. One component, drawn in the side panel of Summary, Board and Event
// log and in the left pane under the timeline; and the detail pane, on the
// right there, with what each turn did in order. Everything an agent wrote is
// placed as text.
import { h, clipText, firstLine, when, SHARE_TITLE } from './core.js';
import { ms, plural, span, wakeName, wakeTitle, roundName, cutWords } from './session.js';
import { stepsOf, waitedOf, tallyOf, actionsOf } from './progress.js';
import { V } from './workstate.js';
import { hhmm, hms, kids, opener, long, statusTag, plannerTag, derived, ref, refs, list, sec, line, sub, bar, lookBtn, count } from './ui.js';
import { siteRequest, siteOutcome, linked } from './web.js';
import { wakeSummary, wakeDetail } from './wakepanel.js';

const now = () => Date.now();

// aboutOf is the name, tag and title of what is selected, and what its
// summary is called.
export function aboutOf(m, id) {
  const t = m.T.get(id), w = m.W.get(id), f = m.F.get(id), a = m.A.get(id);
  if (t) return { name: t.id, tag: [statusTag(t), carriedTag(m, t)], title: t.title, pane: 'Task summary' };
  if (w) return { name: wakeName(m, w), tag: plannerTag(), title: wakeTitle(w), pane: 'Wake summary' };
  if (f) return { name: f.id, tag: [f.retracted ? h('span', { class: 'bd-flag' }, 'retracted') : f.raw.from_invalidated_task ? h('span', { class: 'bd-flag' }, 'from an invalidated task') : null, carriedTag(m, f)], title: f.head, pane: 'Fact' };
  if (a) return { name: m.multi ? `Goal ${a.n}` : 'The goal', tag: h('span', { class: 'wk-st' }, a.final ? 'answer' : 'report'), title: a.final ? 'The answer, and what it rests on' : 'The report so far, and what it rests on', pane: 'Answer' };
  return null;
}
export function summaryOf(m, id) {
  const t = m.T.get(id), w = m.W.get(id), f = m.F.get(id), a = m.A.get(id);
  return kids(t ? taskSummary(m, t) : w ? wakeSummary(m, w) : f ? factSummary(m, f) : a ? answerSummary(m, a) : []);
}

// carriedTag marks a task or fact carried over from the session this one was
// copied from (its origin is the session it was made in).
export function carriedTag(m, x) {
  if (!x.carried) return null;
  const sd = m.d.session.seeded_from || {}, origin = x.raw.origin || sd.session || '', far = origin && sd.session && origin !== sd.session;
  return h('span', { class: 'bd-carried', title: `Made in session ${origin || 'the source'}; carried over when this session was copied${sd.at ? ' at ' + when(sd.at) : ''}. Agents here can read it; nobody works on it again.` },
    far ? `carried over, made in ${origin}` : 'carried over');
}

// ---------- a task ----------
const factRows = (m, rows, cls) => h('ul', { class: 'wt-facts ' + cls }, rows.map(([id, note]) => h('li', null, h('button', { type: 'button', data: { ref: id } }, h('b', null, id), h('span', null, m.F.get(id).head, note ? h('small', null, note) : null)))));

// usedWords says who says a task used a fact, and where.
function usedWords(t, u) {
  if (t.usedSaid) return u.brief && u.result ? 'the planner gave it, and the worker relied on it' : u.brief ? 'the planner gave it to the task' : 'the worker relied on it';
  return u.brief && u.result ? 'named in its brief and its result' : u.brief ? 'named in its brief' : 'named in its result';
}

function whoLine(m, t) {
  if (t.carried) return 'It was finished in the session this one was copied from.';
  if (!t.turns.length) return t.status === 'open' ? ((t.raw.person_said || []).length ? 'It waits for a worker, with your instruction.' : 'It waits for a worker.') : 'No worker took it.';
  const by = t.turns.map((r) => `${r.who} (${r.calls})`), hands = t.turns.slice(1).filter((r, i) => r.who !== t.turns[i].who).length;
  if (t.turns.length === 1) return t.turns[0].end == null ? `${t.turns[0].who} is on its first turn.` : `${t.turns[0].who} ${t.status === 'done' ? 'did it in one turn' : 'has had one turn'}.`;
  return `${plural(t.turns.length, 'turn')}: ${by.join(', ')}. ${hands ? `It changed hands ${hands === 1 ? 'once' : hands === 2 ? 'twice' : hands + ' times'}.` : 'It stayed with the same worker.'}`;
}

function waitingOn(m, t) {
  const ask = t.asks.find((q) => q.waiting);
  if (t.status === 'waiting' || ask) {
    const q = ask || t.asks[t.asks.length - 1];
    if (!m.live) return sub('It was waiting for your answer when the session ended.');
    return line(ask && t.status !== 'waiting' ? 'Its default applied, and you can still answer ' : 'Your answer ', q ? [q.site ? `about ${q.site}. ` : 'to its question. ', h('button', { type: 'button', class: 'linkbtn', data: { ask: q.id } }, 'Answer it')] : '');
  }
  if (t.status === 'claimed') return sub(m.live ? 'Nothing: it is being worked on.' : 'Nothing: it was being worked on when the session ended.');
  if (t.status === 'open') return sub(m.live ? 'A free worker.' : 'A free worker: nobody took it before the session ended.');
  return sub('Nothing: the task has ended.');
}

function taskSummary(m, t) {
  const r = t.raw, waited = waitedOf(t, now()), from = t.created, until = t.done || (m.live ? now() : m.ended);
  const steps = t.carried ? [] : stepsOf(m, t), tally = tallyOf(t), last = t.turns[t.turns.length - 1];
  const theirs = t.carried ? r.runs || [] : [];
  return [
    t.brief ? long('brief:' + t.id, t.brief, 'wt-brief') : null,
    (r.person_said || []).length ? h('div', { class: 'wk-said', title: 'Your notes with your answers about this task: its worker is told them when it carries on' }, r.person_said.map((x) => h('div', { class: 'wk-saidl' }, x))) : null,
    r.replaces ? line('It replaces ', ref(r.replaces), '.') : null,
    r.replaced_by ? line('It was replaced by ', ref(r.replaced_by), '.') : null,
    t.status === 'invalidated' ? line(h('span', { class: 'wt-bad' }, `Invalidated by ${r.invalid_by || 'the planner'}`), `: ${r.invalid_reason || 'no reason recorded'}`) : null,
    t.given || t.spent ? [sec('Calls', t.given ? `${t.spent} used of ${t.given} given` : `${t.spent} used; its share was not recorded`), t.given ? bar(t.spent, t.given) : null] : sec('Who'),
    h('div', { class: 'wt-sub', title: SHARE_TITLE }, whoLine(m, t), r.scope ? ` It is confined to ${r.scope}.` : ''),
    t.carried ? null : [
      sec('Progress', [t.round ? roundName(m, t.round).toLowerCase() : '', from && until ? `${t.done || !m.live ? 'took' : 'going for'} ${span(until - from)}` : '', waited >= 1000 ? `${span(waited)} of it waiting for you` : ''].filter(Boolean).join(', ')),
      tally.length ? h('div', { class: 'wt-tally' }, tally.map(([n, what]) => h('span', null, h('b', null, n), ' ' + what))) : null,
      m.d.events_truncated || r.progress_cut ? sub('The session is long: its oldest events are not listed here.') : null,
      h('ol', { class: 'wt-steps' }, steps.map((s) => h('li', { class: 'k-' + s.k }, h('time', null, hhmm(s.at)), h('span', { class: 'd' }),
        h('div', null, s.k === 'fact' ? [`Posted ${s.facts.length === 1 ? 'fact' : s.facts.length + ' facts'} `, refs(s.facts, 'made')]
          : [s.text, s.ask ? [' ', h('button', { type: 'button', class: 'linkbtn wt-sub', data: { ask: s.ask } }, 'see the request')] : s.wake ? [', in its wake ', ref(s.wake)] : null], s.sub ? h('small', null, s.sub) : null))),
      m.live && t.status === 'claimed' ? h('li', { class: 'k-now' }, h('time', null, 'now'), h('span', { class: 'd' }), h('div', null, `${r.claimed_by || 'a worker'} is working on it`)) : null)],
    t.carried ? null : sec('Waiting on', null, waitingOn(m, t)),
    sec('Facts it made', t.made.length ? null : 'none', t.made.length ? factRows(m, t.made.map((f) => [f, m.F.get(f).retracted ? 'retracted' : m.F.get(f).used.length ? `used by ${m.F.get(f).used.join(', ')}` : '']), 'made') : null),
    sec('Facts it used', [t.used.length ? '' : t.usedSaid ? 'none' : 'none named', t.usedSaid ? '' : derived('This task did not record which facts it used. These are the facts its brief and its result name.')],
      t.used.length ? factRows(m, t.used.map((u) => [u.id, `from ${m.F.get(u.id).task || 'the planner'}, ${usedWords(t, u)}`]), 'used') : null),
    t.result ? [sec(t.status === 'dropped' ? 'Why it was dropped' : t.status === 'invalidated' ? 'Result before it was invalidated' : 'Result', t.status === 'invalidated' ? 'not the answer' : null), long('result:' + t.id, t.result, 'wt-brief')] : null,
    last ? h('div', { class: 'wk-acts' }, lookBtn(last.id, 'Look inside', `Inspect the ${t.turns.length > 1 ? 'last ' : ''}run that worked on ${t.id}`), h('span', { class: 'wk-hint' }, 'every call, word for word'))
      : theirs.length ? h('div', { class: 'wk-acts' }, lookBtn(theirs[theirs.length - 1], `Look inside (in session ${r.origin || 'of origin'})`), theirs.length > 1 ? h('span', { class: 'wk-hint' }, `the last of ${theirs.length} runs`) : null) : null,
  ];
}

// ---------- a fact ----------
export function fateWords(m, f) {
  if (f.retracted) return `Retracted by ${f.raw.retracted_by || 'an agent'}${f.raw.retract_reason ? ': ' + f.raw.retract_reason : ''}. Agents no longer see it.`;
  if (f.used.length) return `Used by ${f.used.join(', ')}.`;
  return { report: 'No task used it, but the answer or its report rests on it.', loose: m.live ? 'No task has used it yet.' : 'No task used it, and the answer does not rest on it.', late: 'Posted after the last report was begun, so it could not be in it.' }[f.fate];
}
function factSummary(m, f) {
  const t = m.T.get(f.task), chip = (id) => h('div', { class: 'wt-line' }, ref(id), ' ', m.T.get(id).title);
  return [
    sub(`Posted at ${hhmm(f.at)} by ${f.who || 'an agent'}.`),
    f.retracted ? line(h('span', { class: 'wt-bad' }, fateWords(m, f))) : null,
    sec('Made by', null, t ? chip(t.id) : sub(f.task ? `${f.task}${f.carried ? ', which was not carried over: it was still open in the source' : ', which is not listed here'}` : 'no task')),
    sec('Used by', [f.used.length ? plural(f.used.length, 'task') : '', m.linksSaid ? '' : derived('Tasks of this session did not all record the facts they used. A task counts here when its brief or its result names this fact.')],
      f.used.length ? f.used.map(chip) : f.retracted ? sub('No task.') : sub(fateWords(m, f))),
    f.answers.length ? line('In ', list(f.answers.map((a) => ref(a))), ': ', m.A.get(f.answers[0]).final ? 'the answer rests on it.' : 'the report rests on it.') : null,
    f.refs.length ? [sec('Rests on'), factRows(m, f.refs.map((r) => [r, 'from ' + (m.F.get(r).task || 'the planner')]), '')] : null,
    sec('As recorded', f.headSaid ? null : 'its headline above is the start of this text', h('div', { class: 'wt-brief' }, linked(f.text))),
  ];
}

// ---------- the answer ----------
function answerSummary(m, a) {
  return [
    h('div', { class: 'wt-brief' }, clipText(firstLine(a.text.replace(/^#.*$/gm, '').replace(/^[>*\-\s]+/gm, '')), 320)),
    h('div', { class: 'wk-acts' }, h('button', { type: 'button', class: 'btn-ghost', data: { read: String(a.n) } }, a.final ? 'Read the answer' : 'Read the report')),
    sec('Rests on', [a.rests.length ? plural(a.rests.length, 'fact') : 'no fact', a.said ? '' : derived(`The planner did not record which facts ${a.kind === 'answer' ? 'this answer' : 'this report'} rests on. These are the facts ${a.from === 'answer' ? 'its text names' : 'its report names'}.`)],
      a.rests.length ? factRows(m, a.rests.map((f) => [f, 'from ' + (m.F.get(f).task || 'the planner')]), '') : null),
  ];
}

// ---------- the detail pane ----------
const HOW = { done: 'finished the task', paused: 'paused the task to ask you', failed: 'gave the task up', running: 'still working', review: 'reviewed the answer' };
export const howWords = (r) => HOW[r.how] || cutWords(r.why);
const took = (n) => (n < 1000 ? `${n} ms` : span(n));

export function detailOf(m, id) {
  const w = m.W.get(id), t = m.T.get(id);
  if (w) return kids([wakeDetail(m, w), inside(w.run)]);
  if (!t) return [];
  const open = V.turn && t.turns.some((r) => r.id === V.turn) ? V.turn : t.turns.length ? t.turns[t.turns.length - 1].id : null;
  return kids([
    t.turns.length ? null : sub(t.carried ? 'It was worked on in the session this one was copied from.' : 'No worker has taken it, so there is nothing to show yet.'),
    ...t.turns.map((r, i) => h('div', { class: 'wt-turn' + (r.id === open ? ' open' : '') },
      h('button', { type: 'button', class: 'wt-turnh', 'aria-expanded': r.id === open ? 'true' : 'false', data: { ref: t.id, turn: r.id, k: 'turn:' + r.id } },
        h('i', { class: 'how-' + r.how }), h('span', null, h('b', null, `Turn ${i + 1}: ${r.who}`), h('small', null, ', ' + howWords(r))),
        h('small', null, `${hms(r.start)}, ${span((r.end ?? now()) - r.start)}, ${plural(r.calls, 'call')}`)),
      r.id === open ? h('div', { class: 'wt-acts' }, turnRows(m, r), inside(r.id)) : null)),
  ]);
}
const inside = (run) => h('div', { class: 'wt-inside' }, lookBtn(run, 'Look inside'), h('span', { class: 'wk-hint' }, 'every call, word for word, with its context and cost'));

function turnRows(m, r) {
  const rows = actionsOf(m, r.id);
  return rows.length ? rows.map((g, i) => actionRow(m, r, g, i)) : sub(r.end == null ? 'Nothing recorded yet: it is thinking or reading files.' : 'Nothing but reading and thinking. Look inside for its calls.');
}

export const flatRow = (at, ...main) => h('div', { class: 'wt-act wt-row' }, h('time', null, hms(at)), h('span', null, main), h('span'));
export const foldRow = (key, at, main, right, body) => opener(key, 'wt-act', h('summary', { class: 'wt-row' }, h('time', null, hms(at)), h('span', { class: 'tw' }, main), h('span', { class: 'm2' }, right)), () => h('div', { class: 'wt-in' }, body()));
const bad = (...x) => h('span', { class: 'wt-bad' }, x);

function hostWords(hosts) {
  return Object.entries(hosts).map(([s, o], i) => [i ? ', and ' : ': ', `${plural(o.n, 'request')} to ${s}`, o.bad ? bad(`, ${o.bad === o.n ? (o.n === 1 ? 'which failed' : 'all failed') : o.bad + ' failed'}`) : '']);
}

function actionRow(m, r, g, i) {
  const its = g.items, at = its[0].at, key = `act:${r.id}:${i}`;
  const total = (k) => its.reduce((n, it) => n + (Array.isArray(it.x[k]) ? it.x[k].length : it.x[k] || 0), 0);
  switch (g.k) {
    case 'fact': return flatRow(at, `Posted ${its.length === 1 ? 'fact' : its.length + ' facts'}: `, refs(its.map((it) => it.x.finding_id), 'made'));
    case 'made': return flatRow(at, 'Added ', refs(its.map((it) => it.x.task_id)));
    case 'end': return flatRow(at, its[0].x.status === 'failed' ? [bad('Gave the task up'), ' and wrote down why'] : 'Wrote its result and finished the task');
    case 'read': return flatRow(at, `Read ${plural(its.length, 'long file')}, shown in part: ${clipText(its.map((it) => it.x.path || 'a file').join(', '), 160)}`);
    case 'ask': {
      const q = m.reqOf.get(its[0].x.decision_id), x = q && q.asks.find((y) => y.id === its[0].x.decision_id);
      if (!x) return flatRow(at, 'Asked you to decide something');
      return foldRow(key, at, x.site ? ['Asked you to allow ', h('b', null, x.site)] : 'Asked you a question', x.status === 'answered' ? (x.site ? (x.answer === 'allow' ? 'allowed' : 'refused') : 'answered') + (x.late ? ' late' : '') : x.status, () => [
        x.site ? [siteRequest(x, m.d), sub(siteOutcome(x))] : h('div', { class: 'wt-brief' }, x.question), h('button', { type: 'button', class: 'linkbtn', data: { ask: q.id } }, 'See it under its task')]);
    }
    case 'dns': return foldRow(key, at, `Looked up ${plural(total('sent') || total('rows'), 'name')}: ${total('found') || 'none'} exist`, took(total('ms')), () => h('pre', null, its.flatMap((it) => it.x.rows || []).join('\n')));
    case 'check': return foldRow(key, at, `Checked ${plural(total('rows'), 'host')}: ${total('answered') || 'none'} answered`, took(total('ms')), () => h('pre', null, its.flatMap((it) => it.x.rows || []).join('\n')));
    case 'page': {
      const off = its.filter((it) => !it.ok);
      return foldRow(key, at, [`Asked ${g.site} for ${plural(its.length, 'page')}`, off.length ? bad(`, ${off.length === its.length ? (off.length === 1 ? 'which did not come back' : 'none came back') : off.length + ' did not come back'}`) : ''], took(total('ms')),
        () => its.map(({ x, ok }) => h('div', { class: 'wt-act wt-row' }, h('span', { class: ok ? '' : 'wt-bad' }, String(x.status || 'none')), h('span', null, clipText(x.url || '', 200), x.refused || x.failed ? h('small', { class: 'wt-sub' }, ' ' + (x.refused || x.failed)) : null), h('span', { class: 'm2' }, took(x.ms || 0)))));
    }
    case 'conn': return flatRow(at, 'Commands made requests', hostWords(its[0].hosts));
    default: {
      const hosts = {};
      for (const it of its) for (const [s, o] of Object.entries(it.hosts)) { hosts[s] = hosts[s] || { n: 0, bad: 0 }; hosts[s].n += o.n; hosts[s].bad += o.bad; }
      const real = its.some((it) => !it.wait);
      return foldRow(key, at, [real ? `Ran ${plural(its.length, 'command')}` : `Waited (${plural(its.length, 'command')})`, hostWords(hosts)], took(total('ms')), () => its.map(({ x, wait }) => opener(`cmd:${r.id}:${x.id}`, 'wt-act',
        h('summary', { class: 'wt-row' }, h('b', null, x.id), h('span', { class: 'one tw' }, wait ? 'waiting: ' : '', clipText(String(x.command || '').replace(/^cd \/tmp && /, '').replace(/\s+/g, ' '), 200)),
          h('span', { class: 'm2' }, x.refused ? bad('refused') : x.failed ? bad('could not run') : x.timed_out ? bad('stopped at the limit') : x.exit_code ? bad('exit code ' + x.exit_code) : 'exit code 0', ', ' + took(x.ms || 0))),
        () => [h('pre', null, x.command || ''), x.refused || x.failed ? sub(x.refused || x.failed) : null, sub(x.output ? `What it printed${x.output_bytes > x.output.length + 200 ? ` (${count(x.output_bytes)} bytes, shown in part)` : ''}` : 'It printed nothing.'), x.output ? h('pre', null, x.output) : null])));
    }
  }
}
