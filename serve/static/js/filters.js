// The filters of Work's tabs and of Inspect's board: which tasks, decisions,
// planner wakes and events hold the words and fit the chips. Nothing here
// touches the page.
import { clip, flat, kindOfEvent, taskOfEvent, wakeTitle, whyOf, wordsOfEvent } from './session.js';

// boardMatch is a plain text filter, case ignored, against ids, task titles
// and results, and finding text.
export function boardMatch(q) {
  const t = q.trim().toLowerCase();
  if (!t) return { on: false, task: () => true, finding: () => true };
  const has = (...xs) => xs.some((x) => x && String(x).toLowerCase().includes(t));
  return { on: true, task: (x) => has(x.id, x.title, x.result), finding: (f) => has(f.id, f.text) };
}

// The chips of the list of work: a status, of a task or of a wake.
export const CHIPS = [['open', 'Open'], ['claimed', 'In hand'], ['waiting', 'Waiting'], ['done', 'Done'], ['failed', 'Failed'], ['dropped', 'Dropped'], ['invalidated', 'Invalidated']];
const RARE = new Set(['dropped', 'invalidated']); // shown only when there are any

// Whose work is shown (all three to start with), how it is laid out, and what
// narrows it. shut holds the rows folded when the list is grouped by wake.
export const WHO = ['planner', 'team', 'yours'];
export const newFilter = () => ({ planner: true, team: true, yours: true, group: false, shut: new Set(), show: new Set(), text: '', goal: '', newOnly: false });
export const filtering = (q) => q.show.size > 0 || !!q.text.trim() || !!q.goal || q.newOnly;
// unfiltered keeps whose work is shown and the layout, and drops the rest.
export const unfiltered = (q) => ({ ...newFilter(), planner: q.planner, team: q.team, yours: q.yours, group: q.group, shut: q.shut });
// folds: rows can be folded while grouped, unless words or a status are looked
// for, when nothing that fits may be hidden in a fold.
export const folds = (q) => q.group && !q.show.size && !q.text.trim();

// textOfAsk is everything of a request the words are looked for in.
const textOfAsk = (x) => [x.id, x.site, x.site ? '' : x.question, x.why, x.evidence, x.reason, x.note, ...(x.entries || []).flatMap((n) => [n.why, n.evidence])].filter(Boolean).join('\n');

// findTask says where a task, or a request under it, holds the words: null
// when neither does. Without words everything matches.
export function findTask(t, text) {
  const w = text.trim().toLowerCase();
  if (!w) return { t, asks: t.asks, hits: [], where: null };
  const has = (s) => String(s || '').toLowerCase().includes(w);
  const where = has(t.id) || has(t.title) ? 'title' : has(t.brief) ? 'brief' : has(t.result) ? 'result' : null;
  const hits = t.asks.filter((q) => q.asks.some((x) => has(textOfAsk(x))));
  return where || hits.length ? { t, asks: where ? t.asks : hits, hits, where } : null;
}

// findWake does the same for a wake of the planner: its id, why it woke, its
// round's note, what it decided, and what it asked the person.
export function findWake(m, x, asks, text) {
  const w = text.trim().toLowerCase();
  if (!w) return { w: x, asks, hits: [], where: null };
  const has = (s) => String(s || '').toLowerCase().includes(w), r = x.did, ids = [...r.tasks_added.map((t) => t.id), ...r.tasks_dropped, ...r.tasks_invalidated, ...r.findings_retracted];
  const where = has(x.id) || has(wakeTitle(x)) ? 'title' : has(whyOf(m, x).text) || (x.holds && has(x.why)) ? 'why' : has(x.note) ? 'note' : ids.some(has) ? 'made' : null;
  const hits = asks.filter((q) => q.asks.some((y) => has(textOfAsk(y))));
  return where || hits.length ? { w: x, asks: where ? asks : hits, hits, where } : null;
}

// taskRows is the list of work as filtered: the planner's wakes and the
// team's tasks as peers in the order they began, and what the person was asked
// under whatever asked it. Rows are {kind: 'goal' | 'carried' | 'wake' | 'task'
// | 'asks', ...}. Grouped, the tasks a wake made stand under it, and a wake or
// a task can be folded. A task whose wake a filter hides says which it is from.
export function taskRows(m, q) {
  const words = q.text.trim().toLowerCase(), inGoal = (n) => !q.goal || String(n) === q.goal, fits = (x) => !q.show.size || q.show.has(x.status);
  const own = m.requests.filter((r) => !m.T.has(r.task)); // the planner's, the reviewer's and the runner's
  const found = m.tasks.filter((t) => !(q.newOnly && t.carried) && (t.carried ? !q.goal : inGoal(t.goal))).map((t) => findTask(t, q.text)).filter(Boolean);
  const woke = m.wakes.filter((x) => inGoal(x.goal)).map((x) => findWake(m, x, own.filter((r) => r.wake === x), q.text)).filter(Boolean);
  const tasks = new Map(found.filter((f) => fits(f.t)).map((f) => [f.t.id, f])), wakes = new Map(woke.filter((f) => fits(f.w)).map((f) => [f.w.id, f]));
  const rows = [], n = { tasks: 0, wakes: 0, asks: 0 }, can = folds(q);
  const asksOf = (f) => (q.yours ? f.asks : []);
  const alone = (id, asks) => { if (asks.length) { n.asks += asks.length; rows.push({ kind: 'asks', id: 'asks-' + (id || 'whole'), of: id, asks }); } };
  const task = (f, under) => {
    const t = f.t, asks = asksOf(f);
    if (!q.team) { alone(t.id, asks); return; }
    const shut = can && asks.length > 0 && q.shut.has(t.id);
    n.tasks++; n.asks += asks.length;
    rows.push({ kind: 'task', id: t.id, under, ...f, asks: shut ? [] : asks, fold: can && asks.length ? (shut ? 'shut' : 'open') : null, inside: asks.length, from: q.planner && t.wake && !wakes.has(t.wake.id) ? t.wake.id : null });
  };
  const wake = (f) => {
    const w = f.w, asks = asksOf(f);
    if (!q.planner) { alone(w.id, asks); return; }
    const mine = q.group && q.team ? [...tasks.values()].filter((x) => x.t.wake === w) : [], inside = mine.length + asks.length, shut = can && inside > 0 && q.shut.has(w.id);
    n.wakes++; n.asks += asks.length;
    rows.push({ kind: 'wake', id: w.id, ...f, asks: shut ? [] : asks, fold: can && inside ? (shut ? 'shut' : 'open') : null, inside, thin: q.group && !inside, needs: shut && [...asks, ...mine.flatMap((x) => asksOf(x))].some((r) => r.waiting) });
    if (shut) { n.tasks += mine.length; n.asks += mine.reduce((k, x) => k + asksOf(x).length, 0); } else mine.forEach((x) => task(x, true));
  };

  const carried = [...tasks.values()].filter((f) => f.t.carried);
  if (carried.length && (q.team || (q.yours && carried.some((f) => f.asks.length)))) { rows.push({ kind: 'carried', id: 'carried', n: carried.length }); carried.forEach((f) => task(f, false)); }
  if (q.yours && !q.show.size) alone(null, own.filter((r) => !r.wake && (!words || r.asks.some((x) => textOfAsk(x).toLowerCase().includes(words)))));
  const nested = (t) => q.group && q.team && q.planner && t.wake && wakes.has(t.wake.id);
  const list = [...[...wakes.values()].map((f) => ({ at: f.w.start ?? 0, goal: f.w.goal, f })), ...[...tasks.values()].filter((f) => !f.t.carried && !nested(f.t)).map((f) => ({ at: f.t.created ?? (f.t.wake && f.t.wake.start) ?? 0, goal: f.t.goal, f }))]
    .sort((a, b) => a.goal - b.goal || a.at - b.at || (a.f.w ? 0 : 1) - (b.f.w ? 0 : 1));
  let goal = null;
  for (const x of list) {
    const at = rows.length;
    if (x.f.w) wake(x.f); else task(x.f, false);
    if (rows.length > at && (m.multi || carried.length) && x.goal !== goal) { goal = x.goal; rows.splice(at, 0, { kind: 'goal', id: 'goal-' + goal, n: goal }); }
  }
  const counted = [...(q.team ? found.map((f) => f.t.status) : []), ...(q.planner ? woke.map((f) => f.w.status) : [])];
  return { rows, ...n, all: counted.length, chips: CHIPS.map(([k, name]) => [k, name, counted.filter((x) => x === k).length]).filter(([k, , c]) => c || !RARE.has(k) || q.show.has(k)) };
}

// lit splits a text at the words looked for: [text, isMatch] pairs.
export function lit(text, words) {
  const w = words.trim().toLowerCase(), s = String(text || '');
  if (!w) return [[s, false]];
  const out = [], low = s.toLowerCase();
  let i = 0;
  for (let j; (j = low.indexOf(w, i)) >= 0; i = j + w.length) { if (j > i) out.push([s.slice(i, j), false]); out.push([s.slice(j, j + w.length), true]); }
  if (i < s.length) out.push([s.slice(i), false]);
  return out;
}
// snippet is the stretch of a long text around the first match.
export function snippet(text, words) {
  const s = flat(text), w = flat(words).toLowerCase(), at = Math.max(0, s.toLowerCase().indexOf(w));
  const a = Math.max(0, at - 45), b = at + w.length + 70;
  return (a ? '\u2026' : '') + s.slice(a, b) + (b < s.length ? '\u2026' : '');
}

// ---------- the event log ----------
export const newLogFilter = () => ({ off: new Set(), who: '', task: '', text: '' });
export function eventRows(m, q) {
  const w = q.text.trim().toLowerCase();
  const base = (m.d.events || []).filter((e) => (!q.who || e.agent === q.who) && (!q.task || taskOfEvent(e) === q.task)
    && (!w || `${wordsOfEvent(e)} ${e.type} ${(e.data && e.data.finding_id) || ''} ${(e.data && e.data.decision_id) || ''}`.toLowerCase().includes(w)));
  const counts = {};
  for (const e of base) { const k = kindOfEvent(e); counts[k] = (counts[k] || 0) + 1; }
  return { rows: base.filter((e) => !q.off.has(kindOfEvent(e))), counts };
}

// ---------- in the address ----------
// The filters that are on, as address parameters, and back.
export function filterParams(q) {
  const out = [];
  if (q.show.size) out.push(['show', [...q.show].join(',')]);
  if (q.text.trim()) out.push(['find', q.text.trim()]);
  for (const k of WHO) if (!q[k]) out.push([k, 'off']);
  if (q.group) out.push(['group', 'wake']);
  if (q.group && q.shut.size) out.push(['shut', [...q.shut].join(',')]);
  if (q.goal) out.push(['ofgoal', q.goal]);
  if (q.newOnly) out.push(['new', 'only']);
  return out;
}
export function readFilter(p) {
  const q = newFilter();
  for (const k of (p.get('show') || '').split(',')) if (CHIPS.some((c) => c[0] === k)) q.show.add(k);
  q.text = clip(p.get('find') || '', 200);
  for (const k of WHO) q[k] = p.get(k) !== 'off';
  q.group = p.get('group') === 'wake';
  for (const k of (p.get('shut') || '').split(',').slice(0, 500)) if (/^[WCT][\d.]{1,12}$/.test(k)) q.shut.add(k);
  q.goal = /^\d{1,3}$/.test(p.get('ofgoal') || '') ? p.get('ofgoal') : '';
  q.newOnly = p.get('new') === 'only';
  return q;
}
