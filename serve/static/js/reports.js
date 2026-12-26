// What a wake changed in the planner's report. Every version's text is kept by
// the server; the texts of a goal are read once, when the person asks to see a
// change. Everything is placed as text.
import { h, api, enc } from './core.js';
import { V } from './workstate.js';
import { opener, long, sub, count } from './ui.js';

// diffLines compares two texts line by line: [' ' | '-' | '+', line].
export function diffLines(a, b) {
  const x = String(a || '').split('\n'), y = String(b || '').split('\n'), out = [];
  let i = 0, end = 0;
  while (i < x.length && i < y.length && x[i] === y[i]) out.push([' ', x[i++]]);
  while (end < x.length - i && end < y.length - i && x[x.length - 1 - end] === y[y.length - 1 - end]) end++;
  const p = x.slice(i, x.length - end), q = y.slice(i, y.length - end), w = q.length + 1;
  if (p.length * q.length > 4e6) out.push(...p.map((s) => ['-', s]), ...q.map((s) => ['+', s])); // too long to compare: all of it
  else {
    const n = new Uint32Array((p.length + 1) * w); // the longest run in common from here on
    for (let r = p.length - 1; r >= 0; r--) for (let c = q.length - 1; c >= 0; c--) n[r * w + c] = p[r] === q[c] ? n[(r + 1) * w + c + 1] + 1 : Math.max(n[(r + 1) * w + c], n[r * w + c + 1]);
    let r = 0, c = 0;
    while (r < p.length || c < q.length) {
      if (r < p.length && c < q.length && p[r] === q[c]) { out.push([' ', p[r]]); r++; c++; } else if (r < p.length && (c === q.length || n[(r + 1) * w + c] >= n[r * w + c + 1])) out.push(['-', p[r++]]);
      else out.push(['+', q[c++]]);
    }
  }
  return out.concat(x.slice(x.length - end).map((s) => [' ', s]));
}

const texts = new Map(); // session and goal -> {reports: Map(version -> text), busy, err}
async function load(key, id, goal) {
  const st = { reports: (texts.get(key) || {}).reports || new Map(), busy: true, err: '' };
  texts.set(key, st);
  try {
    const got = await api(`/api/board/sessions/${enc(id)}/goals/${enc(String(goal))}/reports`);
    st.reports = new Map((got.reports || []).map((r) => [r.version, r.text || '']));
  } catch (e) { st.err = e.message || 'no answer'; }
  st.busy = false;
  if (V.draw) V.draw({});
}

function changed(rows) {
  const out = [];
  let same = 0;
  const skip = () => { if (same) out.push(h('div', { class: 'wt-same' }, `${same} ${same === 1 ? 'line' : 'lines'} as before`)); same = 0; };
  for (const [k, text] of rows) {
    if (!text.trim()) continue;
    if (k === ' ') { same++; continue; }
    skip();
    out.push(h(k === '+' ? 'ins' : 'del', { class: 'wt-diff' }, h('span', { class: 'wt-sign' }, k === '+' ? 'added ' : 'removed '), text));
  }
  skip();
  return out;
}

// reportChange is the fold in a wake's summary: the text it wrote, against the
// version before. Null when it wrote none.
export function reportChange(m, w) {
  const mine = m.versions.filter((v) => v.run === w.run);
  if (!mine.length) return null;
  const last = mine[mine.length - 1], goal = last.goal || 1, before = m.versions.filter((v) => (v.goal || 1) === goal && v.version < mine[0].version).pop(), key = `${m.id}|${goal}`;
  return opener(`report:${w.id}`, 'wt-report', h('summary', null, before ? `What changed from version ${before.version}` : 'Read the first version'), () => {
    const st = texts.get(key), need = [last.version, ...(before ? [before.version] : [])];
    const has = st && need.every((v) => st.reports.has(v));
    if (!has && !(st && (st.busy || st.err)) && !(st && st.asked === last.version)) { load(key, m.id, goal).then(() => { const x = texts.get(key); if (x) x.asked = last.version; }); return sub('Reading the report\u2026'); }
    if (has) return before ? h('div', { class: 'wt-diffs' }, changed(diffLines(st.reports.get(before.version), st.reports.get(last.version)))) : long(`rep:${w.id}`, st.reports.get(last.version), 'wt-brief');
    if (st.busy) return sub('Reading the report\u2026');
    return h('p', { class: 'wt-sub' }, st.err ? `The report could not be read: ${st.err} ` : `Version ${last.version} is not there. `, h('button', { type: 'button', class: 'linkbtn', data: { k: 'report-again' }, onclick: () => { load(key, m.id, goal); if (V.draw) V.draw({}); } }, 'Try again'));
  });
}
