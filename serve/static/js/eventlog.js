// The Event log tab: every event of the session in order, narrowed by kind,
// agent, task and words. A row opens the task, wake or fact it is about.
import { h, api, enc, whenFull } from './core.js';
import { V } from './workstate.js';
import { ms, plural, KINDS, kindOfEvent, taskOfEvent, wordsOfEvent } from './session.js';
import { eventRows, lit, newLogFilter } from './filters.js';
import { swap, hms, ref } from './ui.js';

// L.older holds events before those the session came with (a long session
// carries only its newest), read on request.
const L = { id: null, rows: new Map(), text: '', older: [], more: true, busy: false, err: null, end: true };
const NAMES = Object.fromEntries(KINDS);

// targetOf is what an event is about: a fact it posted, its task, or the wake
// it happened in.
export function targetOf(m, e) {
  const f = e.type === 'finding_posted' && e.data && e.data.finding_id, w = m.wakeOfRun.get(e.run), t = taskOfEvent(e);
  if (f && m.F.has(f)) return f;
  if (m.T.has(t)) return t;
  return w ? w.id : '';
}

function rowOf(m, e) {
  const kind = kindOfEvent(e), to = targetOf(m, e), t = taskOfEvent(e), words = lit(wordsOfEvent(e), V.log.text).map(([s, on]) => (on ? h('mark', null, s) : s));
  return h('div', { class: `wt-erow g-${kind}`, role: 'row', data: { seq: e.seq, to } },
    h('time', { role: 'cell', title: whenFull(e.at) }, hms(ms(e.at))), h('span', { role: 'cell', class: 'w' }, e.agent || 'server'), h('span', { role: 'cell', class: 'g' }, NAMES[kind]),
    h('span', { role: 'cell' }, m.T.has(t) ? ref(t, '', e.run) : ''),
    h('span', { role: 'cell', class: 's' }, to ? h('button', { type: 'button', title: wordsOfEvent(e), data: { ref: to, ...(e.run ? { turn: e.run } : {}), k: 'ev:' + e.seq } }, words) : h('span', { title: wordsOfEvent(e) }, words)));
}

async function older(m) {
  if (L.busy) return;
  L.busy = true; L.err = null; V.draw({});
  const first = [...L.older, ...(m.d.events || [])][0];
  try {
    const got = await api(`/api/board/sessions/${enc(m.id)}/events?before=${first ? first.seq : 0}&limit=1000`);
    if (L.id !== m.id) return;
    L.older = [...(got.events || []), ...L.older]; L.more = !!got.more && (got.events || []).length > 0;
  } catch (e) { L.err = e.message; }
  L.busy = false;
  if (V.draw) V.draw({});
}

export function drawLog(m, view, o = {}) {
  let root = view.firstElementChild;
  if (!root || L.id !== m.id) {
    Object.assign(L, { id: m.id, rows: new Map(), text: '', older: [], more: true, busy: false, err: null, end: true });
    const list = h('div', { class: 'wt-elist', role: 'table', 'aria-label': 'Events' });
    const box = h('div', { class: 'wt-escroll cga-scroll', data: { scroll: 'log' } }, h('div', { class: 'wt-emore' }), list);
    box.addEventListener('scroll', () => { L.end = box.scrollTop + box.clientHeight >= box.scrollHeight - 12; });
    root = h('div', { class: 'wt-log' }, h('div', { class: 'wt-ebar', role: 'group', 'aria-label': 'Filter the events' }), box);
    view.replaceChildren(root);
    L.end = false;
  }
  const q = V.log, whole = L.older.length ? { ...m, d: { ...m.d, events: [...L.older, ...m.d.events] } } : m, { rows, counts } = eventRows(whole, q);
  const all = whole.d.events || [], agents = [...new Set(all.map((e) => e.agent).filter(Boolean))].sort((a, b) => a.localeCompare(b, 'en', { numeric: true }));
  const set = (fn) => { fn(q); V.draw({}); };
  const pick = (k, label, any, opts) => { const el = h('select', { 'aria-label': label, 'data-k': 'log-' + k, onchange: (e) => { const v = e.target.value; set((x) => { x[k] = v; }); } }, h('option', { value: '' }, any), opts.map(([v, text]) => h('option', { value: v }, text))); el.value = q[k]; return el; };
  const find = h('input', { type: 'search', class: 'wt-find', 'data-k': 'log-find', placeholder: 'Find in the events', 'aria-label': 'Find in the events', spellcheck: 'false', oninput: (e) => { const v = e.target.value; set((x) => { x.text = v; }); } });
  find.value = q.text;
  const on = q.off.size || q.who || q.task || q.text.trim();
  swap(root.firstElementChild, [KINDS.map(([k, name]) => h('button', { type: 'button', class: 'wt-chip' + (counts[k] ? '' : ' zero'), 'aria-pressed': q.off.has(k) ? 'false' : 'true', title: `Show or hide: ${name.toLowerCase()}`, data: { kind: k, k: 'log:' + k }, onclick: () => set((x) => { if (x.off.has(k)) x.off.delete(k); else x.off.add(k); }) }, `${name} ${counts[k] || 0}`)),
    pick('who', 'Agent', 'Every agent', agents.map((a) => [a, a])), pick('task', 'Task', 'Every task', m.tasks.filter((t) => !t.carried).map((t) => [t.id, `${t.id} ${t.title.slice(0, 48)}`])), find,
    h('span', { class: 'wt-sub', role: 'status' }, `${rows.length} of ${plural(all.length, 'event')}`),
    on ? h('button', { type: 'button', class: 'linkbtn', data: { k: 'log-clear' }, onclick: () => { V.log = newLogFilter(); V.draw({}); } }, 'Clear filters') : null]);
  const box = root.lastElementChild, list = box.lastElementChild;
  swap(box.firstElementChild, m.d.events_truncated && L.more ? [h('button', { type: 'button', class: 'linkbtn', disabled: L.busy, onclick: () => older(m) }, L.busy ? 'Reading earlier events...' : 'Show earlier events'), ' The session is long: it comes with its newest events.', L.err ? h('span', { class: 'derr', role: 'alert' }, L.err) : null] : []);
  if (L.text !== q.text) { L.text = q.text; L.rows.clear(); }
  // A row is made once and kept, so new events are added below what is read.
  const nodes = rows.map((e) => { let el = L.rows.get(e.seq); if (!el || el.dataset.to !== targetOf(m, e)) { el = rowOf(m, e); L.rows.set(e.seq, el); } return el; });
  const old = list.children, height = box.scrollHeight, top = box.scrollTop;
  if (nodes.length < old.length || nodes.some((n, i) => old[i] && old[i] !== n)) {
    const grown = old.length && nodes.length > old.length && nodes[nodes.length - old.length] === old[0];
    list.replaceChildren(...nodes);
    box.scrollTop = grown ? top + box.scrollHeight - height : top; // earlier events came in above
  } else if (nodes.length > old.length) { list.append(...nodes.slice(old.length)); if (L.end && m.live) box.scrollTop = box.scrollHeight; }
  if (!nodes.length) list.replaceChildren(h('div', { class: 'empty' }, h('b', null, all.length ? 'No events match' : 'No events yet'), all.length ? 'Change the words or clear the filters.' : ''));
  const mine = [];
  for (const [i, e] of rows.entries()) { const sel = !!V.sel && (nodes[i].dataset.to === V.sel || taskOfEvent(e) === V.sel || (m.wakeOfRun.get(e.run) || {}).id === V.sel); nodes[i].classList.toggle('sel', sel); if (sel) mine.push(nodes[i]); }
  if ((o.moved || o.center) && mine.length) {
    const r = box.getBoundingClientRect(), seen = mine.some((el) => { const b = el.getBoundingClientRect(); return b.top >= r.top && b.bottom <= r.bottom; });
    if (!seen) mine[0].scrollIntoView({ block: 'center' });
  }
}
