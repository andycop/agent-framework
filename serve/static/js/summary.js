// The Summary tab: what needs the person (as pointers), where the budget
// stands, the answer and the session's own sections on the left (work.js draws
// those), and on the right the list of work: the planner's wakes and the
// team's tasks as peers in the order they began, and the person's decisions
// under whatever asked. It can be grouped, the tasks a wake made under it.
import { h, shareText, SHARE_TITLE, WORK_TITLE, firstLine, clipText } from './core.js';
import { V, setFilter } from './workstate.js';
import { filtering, unfiltered, taskRows, lit, snippet } from './filters.js';
import { plural, span, wakeName, wakeTitle, whyOf, waits } from './session.js';
import { swap, bar, statusTag, plannerTag, count, hhmm } from './ui.js';
import { askRow, askLink } from './asks.js';
import { carriedTag } from './taskpanel.js';
import { updated, updateLine } from './web.js';

const marks = (text) => lit(text, V.q.text).map(([s, on]) => (on ? h('mark', null, s) : s));

// ---------- the strip: pointers only ----------
export function strip(m) {
  const d = m.d, open = m.requests.filter((q) => q.waiting), news = updated(d);
  if (!open.length && !news.length) return null;
  const late = open.filter((q) => !q.asks.some((x) => waits(d, x) && x.status === 'pending')).length, first = open[0];
  const what = (q) => q.site || clipText(firstLine(q.asks[0].question), 90);
  return h('div', { class: 'wt-strip' },
    open.length ? h('button', { type: 'button', class: 'wt-need', data: { ask: first.id, k: 'strip-need' } },
      h('span', { class: 'wt-striph' }, 'Needs your answer', h('span', null, open.length - late ? plural(open.length - late, 'question') + (late ? `, and ${late} you can still answer` : '') : `${plural(late, 'question')} you can still answer`)),
      h('b', null, what(first)), first.task ? `, asked for ${first.task}` : '', open.length > 1 ? ` and ${open.length - 1} more` : '', '. ', h('span', { class: 'go' }, 'Go to it')) : null,
    news.length ? h('button', { type: 'button', class: 'wt-fyi', data: { ask: m.reqOf.get(news[0].id).id, seen: news[0].id, k: 'strip-news' } },
      h('span', { class: 'wt-striph' }, 'Updated since you answered', h('span', null, 'no answer needed: nobody is waiting for you here')),
      news.map((x) => updateLine(x)).join('; '), '. ', h('span', { class: 'go' }, 'See what is new')) : null);
}

// ---------- how it is going, and the budget ----------
export function going(m) {
  const d = m.d, by = {}, own = m.tasks.filter((t) => !t.carried);
  for (const t of own) by[t.status] = (by[t.status] || 0) + 1;
  const WORDS = [['done', 'done'], ['claimed', 'in hand'], ['waiting', 'waiting'], ['open', 'open'], ['failed', 'failed'], ['dropped', 'dropped'], ['invalidated', 'invalidated']];
  const asks = m.requests, carried = m.tasks.length - own.length, facts = m.facts.filter((f) => !f.carried).length;
  const b = d.work_budget || {}, web = d.web, cmd = d.commands, lim = m.cfg.limits || {};
  const now = [...m.goals].reverse().find((g) => g.state !== 'ready' && g.state !== 'waiting') || { n: 1 };
  const cell = (n, of, what, title) => h('span', title ? { title } : null, h('b', null, of ? `${count(n)} of ${count(of)}` : count(n)), ' ' + what, of ? bar(n, of) : null);
  return [
    h('p', { class: 'wt-going' }, own.length ? `${plural(own.length, 'task')}: ${WORDS.filter(([k]) => by[k]).map(([k, w]) => `${by[k]} ${w}`).join(', ')}. ` : m.live ? 'No tasks yet. ' : 'No tasks. ',
      `${plural(facts, 'fact')} found.`, asks.length ? ` ${plural(asks.length, 'question')} put to you.` : '', carried ? ` ${plural(carried, 'task')} carried over.` : ''),
    h('div', { class: 'wt-budget' },
      b.total ? cell(b.spent, b.total, `work calls${m.multi ? ` in goal ${now.n}` : ''}${b.reserved ? `, ${b.reserved} reserved` : ''}`, WORK_TITLE) : null,
      b.planner_calls || lim.max_planner_calls ? cell(b.planner_calls || 0, 0, `planner calls${b.closing_calls ? `, ${b.closing_calls} closing` : ''}`, 'The planner decides what to do next and writes the answer. Its calls are counted apart.') : null,
      web && web.max_fetches ? cell(web.sent || 0, web.max_fetches, 'web requests') : null,
      cmd && cmd.max_commands ? cell(cmd.sent || 0, cmd.max_commands, 'commands') : null)];
}

// ---------- the list of work ----------
const LIST = 'Work'; // the heading of the list
const LIST_SAYS = 'What the planner, the team and you did, in order. On the right: model calls used, of those given, and when it began.';

function chip(id, label, on, press, cls, title) {
  return h('button', { type: 'button', class: 'wt-chip' + (cls ? ' ' + cls : ''), 'aria-pressed': on ? 'true' : 'false', title, data: { chip: id, k: 'chip:' + id }, onclick: press }, label);
}
const zero = (n) => (n ? '' : ' zero');

export function filterBar(m, got) {
  const q = V.q, own = (k) => () => setFilter((x) => { x[k] = !x[k]; });
  const find = h('input', { type: 'search', class: 'wt-find', 'data-k': 'task-find', placeholder: 'Find in the work', 'aria-label': 'Find in wakes, tasks and decisions', spellcheck: 'false',
    oninput: (e) => { const v = e.target.value; setFilter((x) => { x.text = v; }); } });
  find.value = q.text;
  const goals = m.goals.filter((g) => g.state !== 'ready' && g.state !== 'waiting');
  const pick = m.multi && goals.length > 1 ? h('select', { class: 'wk-gfilter', 'data-k': 'task-goal', 'aria-label': 'Show the work on one goal', onchange: (e) => { const v = e.target.value; setFilter((x) => { x.goal = v; }); } },
    h('option', { value: '' }, 'Every goal'), goals.map((g) => h('option', { value: String(g.n) }, `Goal ${g.n}`))) : null;
  if (pick) pick.value = q.goal;
  const some = m.tasks.some((t) => t.carried) || m.facts.some((f) => f.carried);
  const n = [q.planner && m.wakes.length ? `${got.wakes} of ${plural(m.wakes.length, 'wake')}` : null, q.team ? `${got.tasks} of ${plural(m.tasks.length, 'task')}` : null, q.yours && m.requests.length ? `${got.asks} of ${plural(m.requests.length, 'decision')}` : null].filter(Boolean);
  return h('div', { class: 'wt-filter' },
    h('div', { class: 'wt-chips', role: 'group', 'aria-label': 'Whose work' },
      chip('planner', `Planner ${m.wakes.length}`, q.planner, own('planner'), 'plan' + zero(m.wakes.length), 'Show or hide the planner\'s wakes'),
      chip('team', `Team ${m.tasks.length}`, q.team, own('team'), 'team' + zero(m.tasks.length), 'Show or hide the team\'s tasks'),
      chip('yours', `Yours ${m.requests.length}`, q.yours, own('yours'), 'you' + zero(m.requests.length), 'Show or hide what you were asked to decide')),
    h('div', { class: 'wt-chips', role: 'group', 'aria-label': 'Status' },
      chip('all', `All ${got.all}`, !q.show.size, () => setFilter((x) => x.show.clear())),
      got.chips.map(([k, name, c]) => chip(k, `${name} ${c}`, q.show.has(k), () => setFilter((x) => { if (x.show.has(k)) x.show.delete(k); else x.show.add(k); }), zero(c).trim()))),
    find, pick,
    m.wakes.length ? h('label', { title: 'Put the tasks a wake made under it' }, h('input', { type: 'checkbox', checked: q.group, 'data-k': 'task-group', onchange: (e) => { const v = e.target.checked; setFilter((x) => { x.group = v; }); } }), 'Group by wake') : null,
    some ? h('label', { class: 'wk-newonly', title: 'Hide what was carried over from the session this was copied from' }, h('input', { type: 'checkbox', checked: q.newOnly, 'data-k': 'task-new', onchange: (e) => { const v = e.target.checked; setFilter((x) => { x.newOnly = v; }); } }), 'New here only') : null,
    h('div', { class: 'wt-count', role: 'status' }, h('span', null, n.join(', ') || 'Nothing is chosen above.'),
      filtering(q) ? h('button', { type: 'button', class: 'linkbtn', data: { k: 'task-clear' }, onclick: () => setFilter((x) => Object.assign(x, unfiltered(x))) }, 'Clear filters') : null));
}

// row is one line of the list, the same for a wake and a task: its state, id,
// what it is, the calls and the time, and under that a line of small print.
function row(r, x) {
  const id = r.id, sel = V.sel === id;
  return [
    r.fold ? h('button', { type: 'button', class: 'wt-fold', 'aria-expanded': r.fold === 'open' ? 'true' : 'false', 'aria-label': `What is under ${id}`, title: r.fold === 'open' ? 'Fold what is under it' : `Show the ${r.inside} under it`, data: { fold: id, k: 'fold:' + id },
      onclick: () => setFilter((q) => { if (q.shut.has(id)) q.shut.delete(id); else q.shut.add(id); }) }, r.fold === 'open' ? '\u25BE' : '\u25B8') : null,
    h('button', { type: 'button', class: `wt-task st-${x.status} ${x.cls}` + (r.under ? ' under' : '') + (r.thin ? ' thin' : '') + (sel ? ' sel' : ''), title: x.tip, data: { ref: id, k: 'row:' + id }, 'aria-current': sel ? 'true' : null },
      statusTag(x), h('b', null, marks(id)), h('span', { class: 'ti' }, marks(x.title)),
      h('span', { class: 'c', title: x.callsTip }, x.calls), h('time', { class: 'at' }, x.at == null ? '' : hhmm(x.at)),
      h('span', { class: 'sb' }, x.sub, r.fold === 'shut' ? h('span', null, `${r.inside} folded`) : null, r.needs ? h('span', { class: 'wt-wait' }, 'one needs your answer') : null, r.from ? h('span', { class: 'wt-from' }, `from ${r.from}`) : null),
      x.more || null)];
}

function taskRow(m, r) {
  const t = r.t, live = m.live && t.status === 'claimed', who = t.raw.claimed_by || (t.turns.length ? t.turns[t.turns.length - 1].who : '');
  const state = t.status === 'waiting' && m.live ? 'waits for your answer' : t.status === 'open' && !who ? (m.live ? 'waits for a worker' : 'no worker took it') : who;
  return row(r, { status: t.status, title: t.title, tip: t.title, cls: t.carried ? 'carried' : '', at: t.created,
    calls: t.given ? `${t.spent}/${t.given}` : t.spent ? String(t.spent) : '', callsTip: shareText(t.raw) ? `${shareText(t.raw)}. ${SHARE_TITLE}.` : null,
    sub: [h('span', null, live ? `${state}, for ${span(Date.now() - t.claimed)}` : state, t.made.length ? `${state ? ', ' : ''}${plural(t.made.length, 'fact')}${live ? ' so far' : ''}` : ''),
      t.status !== 'waiting' && t.asks.some((q) => q.waiting) ? h('span', { class: 'wt-wait' }, 'you can still answer') : null, t.raw.replaced_by ? h('span', null, `replaced by ${t.raw.replaced_by}`) : null, carriedTag(m, t)],
    more: live && t.given ? h('span', { class: 'prog' }, bar(t.spent, t.given)) : null });
}

function wakeRow(m, r) {
  const w = r.w, why = whyOf(m, w);
  return row(r, { status: w.status, title: wakeTitle(w), tip: `${wakeName(m, w)}: ${wakeTitle(w)}${w.note ? `\n${w.note}` : ''}\nWhy it woke: ${why.text}`, cls: 'plan', at: w.start, calls: String(w.calls), callsTip: plural(w.calls, 'call'),
    sub: [plannerTag(), h('span', null, marks(why.text)), why.worked ? h('span', { class: 'wt-derived', title: `The record says "${w.why}", which cannot be right: this is what had changed.` }, 'worked out') : null] });
}

export function taskList(m, got) {
  const q = V.q, words = q.text.trim(), only = q.yours && !q.team && !q.planner;
  const src = (m.d.session.seeded_from || {}).session;
  const asks = (list, hits) => list.map((r) => askRow(m.d, r, words, only || r.waiting || V.sel === r.id || !!(hits && hits.includes(r))));
  const foundIn = (where, text) => h('div', { class: 'wt-found' }, `in its ${where}: `, marks(snippet(text, q.text)));
  if (!got.rows.length) {
    const any = m.tasks.length || m.wakes.length || m.requests.length;
    return [h('div', { class: 'empty' }, h('b', null, any ? 'Nothing matches' : m.live ? 'No work yet' : 'No work'), any ? 'Change the words, clear the filters, or choose whose work to show.' : m.live ? 'The planner is thinking about the goal.' : 'The planner made no tasks.')];
  }
  return got.rows.map((r) => {
    if (r.kind === 'goal') { const g = m.goals.find((x) => x.n === r.n); return h('div', { class: 'wt-group' }, h('b', null, m.multi ? `Goal ${r.n}` : 'New here'), m.multi && g ? h('span', { title: g.text }, clipText(firstLine(g.text), 110)) : null); }
    if (r.kind === 'carried') return h('div', { class: 'wt-group carried' }, h('b', null, 'Carried over'), h('span', null, src ? `from session ${src}: finished there, kept here as history` : 'finished elsewhere, kept here as history'));
    if (r.kind === 'asks') {
      const t = m.T.get(r.of);
      return h('div', { class: 'wt-item' }, h('div', { class: 'wt-group' }, r.of ? ['asked by ', h('button', { type: 'button', class: 'wt-ref', data: { ref: r.of, k: 'of:' + r.of } }, r.of), t ? ' ' + clipText(t.title, 80) : ' the planner'] : h('b', null, 'For the whole session')), asks(r.asks, words ? r.asks : null));
    }
    const cls = 'wt-item' + (q.group ? ' grouped' : '') + (r.under ? ' under' : '');
    if (r.kind === 'wake') return h('div', { class: cls }, wakeRow(m, r), r.where === 'note' ? foundIn('note', r.w.note) : null, asks(r.asks, r.hits));
    const t = r.t;
    return h('div', { class: cls }, taskRow(m, r), r.where === 'brief' || r.where === 'result' ? foundIn(r.where, t[r.where]) : null,
      asks(r.asks, r.hits), q.yours && !words && r.fold !== 'shut' ? t.needs.map(askLink) : null);
  });
}

// drawSummary fills the tab. parts are what work.js draws of a session: what
// goes on top, and the sections of the left column.
export function drawSummary(m, view, parts, o = {}) {
  let pad = view.firstElementChild;
  if (!pad) {
    pad = h('div', { class: 'wt-pad' }, h('div', { class: 'wt-top' }), h('div', { class: 'wt-grid' }, h('div', { class: 'wt-left' }),
      h('section', { class: 'wt-right', 'aria-label': LIST }, h('h2', { class: 'wt-h2' }, LIST, h('span', null, LIST_SAYS)), h('div', { class: 'wt-filterslot' }), h('div', { class: 'wt-tasks' }))));
    view.append(pad);
  }
  const got = taskRows(m, V.q), top = view.scrollTop;
  swap(pad.querySelector('.wt-top'), [parts.top(), strip(m), m.d.session.state === 'draft' ? null : going(m)]);
  swap(pad.querySelector('.wt-left'), parts.left());
  swap(pad.querySelector('.wt-filterslot'), filterBar(m, got));
  swap(pad.querySelector('.wt-tasks'), taskList(m, got));
  view.scrollTop = top;
  if (o.center && V.sel) {
    const el = m.R.has(V.sel) ? pad.querySelector(`.wt-ask[data-ask="${V.sel}"]`) : pad.querySelector(`.wt-task[data-ref="${V.sel}"]`);
    if (el) {
      el.scrollIntoView({ block: m.R.has(V.sel) ? 'center' : 'nearest' });
      if (m.R.has(V.sel)) { el.classList.remove('flash'); void el.offsetWidth; el.classList.add('flash'); }
    }
  }
}
