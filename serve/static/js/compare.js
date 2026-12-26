// Compare tab: the selected run (A) beside another run (B), aligned by call
// number. Works for any two runs. When the two share a fork history (one
// was forked from the other, or both from a common ancestor), the shared
// prefix is known rather than guessed: it is the seed copied from the
// common ancestor, and the runs part at the fork step. Otherwise leading
// calls whose actions match are collapsed and the first difference marked.
import { $, h, S, registerTab, api, enc, tok, dur, num, when, firstLine, clipText, typeOf, rowLabel, runStatus, buildIndex, writeHash, CHIP, axisLabel } from './core.js';
import { renderToolbar, renderActiveTab, legendTypes, encItem, swatch } from './view.js';
import { select, renderDetail } from './detail.js';
import { selectRun, navigateRun } from './runs.js';

const other = S.extraRuns; // run id -> {detail, ix}; the detail panel reads B's rows from here
const lineages = new Map(); // run id -> [{id, parent_run_id, fork_step, group_id}] root first, or {error}
const lineageLoading = new Set();
let loading = null; // run id being fetched
let loadErr = null; // {id, message}
let prefixOpen = false;
let pollTimer = 0;

function refresh() {
  S.dirty.add('compare');
  if (S.tab === 'compare') renderActiveTab(true);
}

async function fetchB(id) {
  if (loading === id) return;
  loading = id;
  try {
    const d = await api(`/api/runs/${enc(id)}`);
    other.set(id, { detail: d, ix: buildIndex(d) });
    loadErr = null;
  } catch (e) {
    loadErr = { id, message: e.message };
  }
  loading = null;
  refresh();
}

// While B is still running and the tab is shown, follow it like the main
// view follows A.
function scheduleBPoll() {
  clearTimeout(pollTimer);
  const b = S.cmpB && other.get(S.cmpB);
  if (!b || b.detail.ended || S.tab !== 'compare') return;
  pollTimer = setTimeout(async () => {
    const id = S.cmpB;
    const cur = other.get(id);
    if (!cur || S.tab !== 'compare') return;
    try {
      const v = await api(`/api/runs/${enc(id)}/version`);
      if (v.version !== cur.detail.version) { await fetchB(id); return; }
    } catch (e) { /* keep the last copy */ }
    scheduleBPoll();
  }, 3000);
}

// Lineage never changes once a run exists, so one fetch per run is enough.
async function fetchLineage(id) {
  if (lineages.has(id) || lineageLoading.has(id)) return;
  lineageLoading.add(id);
  try {
    lineages.set(id, (await api(`/api/runs/${enc(id)}/lineage`)).lineage);
  } catch (e) {
    lineages.set(id, { error: e.message });
  }
  lineageLoading.delete(id);
  refresh();
}

// forkRelation reads how A and B are related through forks: the deepest
// run both descend from (either may be it), the call at which each line
// left it, and so the call at which they part. null when they share no
// ancestor, or when the lineages are not loaded.
function forkRelation(la, lb) {
  if (!Array.isArray(la) || !Array.isArray(lb) || !la.length || !lb.length) return null;
  let i = 0;
  while (i < la.length && i < lb.length && la[i].id === lb[i].id) i++;
  if (i === 0) return null;
  const anc = la[i - 1];
  const ka = i < la.length ? la[i].fork_step || 0 : Infinity;
  const kb = i < lb.length ? lb[i].fork_step || 0 : Infinity;
  const at = Math.min(ka, kb);
  if (!isFinite(at) || at < 1) return null;
  return { anc, ka, kb, at, aIsAnc: i === la.length, bIsAnc: i === lb.length,
    sameGroup: i < la.length && i < lb.length && la[i].group_id && la[i].group_id === lb[i].group_id && ka === kb };
}

function seedCount(d) {
  return d.rows.filter((r) => r.origin).length;
}

function setB(id) {
  S.cmpB = id || null;
  prefixOpen = false;
  // A row of the old B in the detail panel no longer belongs on screen.
  if (S.sel && S.sel.run && S.sel.run !== S.runId && S.sel.run !== S.cmpB) { S.sel = null; renderDetail(); }
  for (const k of [...other.keys()]) if (k !== S.cmpB) other.delete(k);
  writeHash();
  renderToolbar();
  refresh();
}

// ---------- alignment ----------

// The produced rows of one call, and a signature of what it did: its
// actions (tool calls with arguments, text) and the results it got back.
// Thinking is shown but not compared. Previews are 200 characters, so two
// long texts that differ only later compare equal; the page says so.
function stepInfo(ix, step) {
  const rows = ix.stepRows.get(step) || [];
  const sig = [];
  for (const r of rows) {
    if (r.kind === 'thinking') continue;
    if (r.kind === 'tool_use') sig.push(['use', r.tool, r.args]);
    else if (r.kind === 'tool_result') sig.push(['result', r.tool, r.is_error ? 1 : 0, r.preview]);
    else sig.push([r.role, r.kind, r.preview]);
  }
  return { rows, call: ix.calls.get(step), sig: JSON.stringify(sig), present: ix.calls.has(step) || rows.length > 0 };
}

function align(a, b, rel) {
  const sameTask = a.detail.run.task === b.detail.run.task;
  const steps = [...new Set([...a.ix.steps, ...b.ix.steps])].sort((x, y) => x - y);
  const rows = steps.map((step) => {
    const sa = stepInfo(a.ix, step), sb = stepInfo(b.ix, step);
    // Before the fork step both hold the same seed by construction.
    const seed = rel ? step < rel.at : false;
    return { step, a: sa, b: sb, seed, same: seed || (sa.present && sb.present && sa.sig === sb.sig) };
  });
  let prefix = 0;
  if (rel) {
    while (prefix < rows.length && rows[prefix].seed) prefix++;
    return { sameTask, rows, prefix, diverge: rel.at, rel };
  }
  if (sameTask) while (prefix < rows.length && rows[prefix].same) prefix++;
  const diverge = sameTask ? (prefix < rows.length ? rows[prefix].step : null) : 0;
  return { sameTask, rows, prefix, diverge, rel: null };
}

// forkMessage says in words how the two runs are related and where the
// shared part ends.
function forkMessage(rel, a, b, firstDiff) {
  const short = (id) => (id === S.runId ? 'A' : id === S.cmpB ? 'B' : id);
  const seedA = seedCount(a.detail), seedB = seedCount(b.detail);
  const seeds = [];
  if (!rel.aIsAnc) seeds.push(`A carries ${seedA} row${seedA === 1 ? '' : 's'} copied from its parent`);
  if (!rel.bIsAnc) seeds.push(`B carries ${seedB} row${seedB === 1 ? '' : 's'} copied from its parent`);
  let head;
  if (rel.aIsAnc) head = `B was forked from A at call ${rel.at}.`;
  else if (rel.bIsAnc) head = `A was forked from B at call ${rel.at}.`;
  else if (rel.sameGroup) head = `A and B are in the same fork group: both were forked from run ${rel.anc.id} at call ${rel.at}.`;
  else if (rel.ka === rel.kb) head = `A and B were both forked from run ${rel.anc.id} at call ${rel.at}.`;
  else head = `A and B both come from run ${short(rel.anc.id)}: A's line left it at call ${rel.ka}, B's at call ${rel.kb}.`;
  const tail = rel.at > 1
    ? ` Calls before ${rel.at} are the shared seed (copied rows, the same by construction); the runs part at call ${rel.at}.`
    : ' They were forked at the root, so nothing before the first call is shared but the task.';
  const diff = firstDiff == null ? ' No call after the fork point differs so far.'
    : firstDiff === rel.at ? ` They already differ at call ${rel.at}.`
      : ` Calls ${rel.at}${firstDiff - 1 > rel.at ? '-' + (firstDiff - 1) : ''} are the same on both sides; the first call that differs is call ${firstDiff}.`;
  return [h('b', null, head + tail), diff, seeds.length ? ` ${seeds.join('; ')}.` : '', ' The shared part comes from the recorded fork links, not from comparing text.'];
}

function totals(d) {
  let inT = 0, outT = 0, rep = 0, est = 0, ms = 0;
  for (const c of d.calls) {
    if (c.input_tokens != null) { inT += c.input_tokens; rep++; }
    if (c.output_tokens != null) outT += c.output_tokens;
    est += c.est_view_tokens;
    ms += c.duration_ms;
  }
  const r = d.run;
  const wall = r.ended ? new Date(r.ended) - new Date(r.started) : null;
  return { calls: d.calls.length, inT: rep ? inT : null, outT: rep ? outT : null, est, ms, wall };
}

// ---------- rendering ----------
function runCard(label, d, ...extra) {
  const r = d.run;
  const [cls, st] = runStatus({ ended: d.ended ? 'y' : '', terminal_reason: r.terminal_reason, error: r.error });
  return h('div', { class: 'cmp-card' },
    h('div', { class: 'cmp-cardh' }, h('span', { class: 'cmp-ab' }, label), h('span', { class: 'status ' + cls }, st), ...extra),
    h('div', { class: 'cmp-task', title: firstLine(r.task) }, firstLine(r.task) || '(no task)'),
    h('div', { class: 'cmp-meta' }, h('span', null, r.model), h('span', null, r.policy), h('span', null, when(r.started)), h('span', { class: 'cmp-id' }, r.id)));
}

function delta(a, b, fmt) {
  if (a == null || b == null) return '';
  const d = b - a;
  if (d === 0) return 'same';
  return (d > 0 ? '+' : '-') + fmt(Math.abs(d));
}

function totalsTable(a, b) {
  const ta = totals(a.detail), tb = totals(b.detail);
  const rows = [
    ['Calls', ta.calls, tb.calls, num],
    ['Input tokens (reported)', ta.inT, tb.inT, num],
    ['Output tokens (reported)', ta.outT, tb.outT, num],
    ['Estimated tokens sent', ta.est, tb.est, num],
    ['Wall time', ta.wall, tb.wall, dur],
    ['Model time', ta.ms, tb.ms, dur],
  ];
  const t = h('table', { class: 'cmp-totals' },
    h('thead', null, h('tr', null, h('th', null, ''), h('th', null, 'A'), h('th', null, 'B'), h('th', null, 'B - A'))));
  const body = h('tbody');
  for (const [label, x, y, fmt] of rows) {
    body.append(h('tr', null, h('th', null, label), h('td', null, x == null ? '-' : fmt(x)), h('td', null, y == null ? '-' : fmt(y)), h('td', { class: 'cmp-delta' }, delta(x, y, fmt))));
  }
  t.append(body);
  return t;
}

function metricsOf(c, label) {
  const m = [];
  if (!c) return m;
  if (label) m.push(h('span', { class: 'cmp-side' }, label));
  m.push(h('span', { class: 'm' }, h('b', null, dur(c.duration_ms))));
  if (c.input_tokens != null) m.push(h('span', { class: 'm' }, 'in ', h('b', null, tok(c.input_tokens))));
  if (c.output_tokens != null) m.push(h('span', { class: 'm' }, 'out ', h('b', null, tok(c.output_tokens))));
  m.push(h('span', { class: 'm' }, 'est ', h('b', null, tok(c.est_view_tokens))));
  if (c.error) m.push(h('span', { class: 'm warn' }, 'model error'));
  return m;
}

// notRun says, for a step fork's call, that the tool calls it asked for
// were never executed (step mode makes one model call and runs no tools).
function notRun(side, info, step) {
  const r = side.detail.run;
  if (r.mode !== 'step' || !r.fork_step || step < r.fork_step) return null;
  const open = info.rows.some((x) => x.kind === 'tool_use' && !(x.call_id && side.ix.resultByCall.has(x.call_id)));
  if (!open) return null;
  return h('li', { class: 'cmp-notrun', title: 'Step mode makes one model call and runs no tools' },
    'Not run: a step fork makes one model call and runs no tools, so this tool call has no result.');
}

// items lists one side's rows for a call; each opens in the detail panel,
// for whichever run it belongs to.
function items(info, runId) {
  const list = h('ul', { class: 'cmp-items' });
  for (const r of info.rows) {
    const t = typeOf(r);
    list.append(h('li', null, h('button', { type: 'button', class: 'cmp-item', data: { row: r.id, run: runId }, title: `Show row ${r.id} of run ${runId}` },
      h('span', { class: 'chip t-' + t }, CHIP[t] || t), h('span', { class: 'tl-label' }, rowLabel(r)))));
  }
  return list;
}

function cell(side, info, step, runId) {
  if (!info.present) return h('div', { class: 'cmp-cell cmp-none' }, `no call ${step}`);
  const c = info.call;
  const list = items(info, runId);
  if (c && c.error) list.append(h('li', { class: 'cmp-err' }, clipText(firstLine(c.error), 200)));
  const nr = notRun(side, info, step);
  if (nr) list.append(nr);
  return h('div', { class: 'cmp-cell' }, h('div', { class: 'cmp-metrics' }, metricsOf(c)), list);
}

// sharedCell draws a call that is the same on both sides once, across both
// columns: the rows of one side (A when it has them), and each side's
// numbers, which can differ even when the actions match.
function sharedCell(a, b, row) {
  const useA = row.a.present;
  const info = useA ? row.a : row.b;
  const side = useA ? a : b;
  const list = items(info, side.detail.run.id);
  const nr = notRun(side, info, row.step);
  if (nr) list.append(nr);
  const ma = metricsOf(row.a.call, 'A'), mb = metricsOf(row.b.call, 'B');
  return h('div', { class: 'cmp-cell cmp-shared', title: row.seed ? 'The shared seed: the same rows on both sides' : 'The same on both sides' },
    h('div', { class: 'cmp-sharedh' }, row.seed ? 'Shared seed, the same in A and B' : 'The same in A and B'),
    ma.length || mb.length ? h('div', { class: 'cmp-metrics' }, ma, ma.length && mb.length ? h('span', { class: 'cmp-msep' }) : null, mb) : null,
    list);
}

function render(view) {
  const a = { detail: S.detail, ix: S.ix };
  const wrap = h('div', { class: 'cmp' });
  view.replaceChildren(wrap);
  if (!S.cmpB) {
    wrap.append(h('div', { class: 'empty' }, h('b', null, 'Compare two runs'), 'Pick a run to compare with this one in the toolbar above. Calls are lined up by number, matching calls at the start are folded together, and the first difference is marked.'));
    return;
  }
  if (S.cmpB === S.runId) {
    wrap.append(h('div', { class: 'empty' }, h('b', null, 'Same run on both sides'), 'Pick a different run to compare with.'));
    return;
  }
  const b = other.get(S.cmpB);
  if (!b) {
    if (loadErr && loadErr.id === S.cmpB) wrap.append(h('div', { class: 'empty' }, h('b', null, 'Could not load the other run'), loadErr.message));
    else { wrap.append(h('div', { class: 'empty' }, h('b', null, 'Loading the other run...'))); fetchB(S.cmpB); }
    return;
  }
  scheduleBPoll();
  fetchLineage(S.runId);
  fetchLineage(S.cmpB);
  const rel = forkRelation(lineages.get(S.runId), lineages.get(S.cmpB));
  const al = align(a, b, rel);
  wrap.append(
    h('div', { class: 'cmp-head' },
      runCard('A', a.detail, h('span', { class: 'cmp-note' }, expLabel(S.runId) || 'selected run')),
      runCard('B', b.detail, expLabel(S.cmpB) ? h('span', { class: 'cmp-note' }, expLabel(S.cmpB)) : null, h('button', { class: 'btn-ghost', type: 'button', title: 'Open run B on its own in the Timeline', onclick: () => navigateRun(S.cmpB, { tab: 'timeline' }) }, 'Open B in the Timeline'))),
    totalsTable(a, b));

  let msg;
  if (al.rel) msg = null;
  else if (!al.sameTask) msg = 'The tasks differ, so calls are lined up by number only.';
  else if (al.diverge == null) msg = al.rows.length ? `All ${al.rows.length} calls match.` : 'Neither run has made a call yet.';
  else if (al.prefix === 0) msg = `Same task; the runs differ from call ${al.diverge}.`;
  else msg = `Same task; calls ${al.rows[0].step}-${al.rows[al.prefix - 1].step} match, first difference at call ${al.diverge}.`;
  // The first call that actually differs, which may come after the fork
  // point (the runs can repeat each other for a while).
  const firstRow = al.rel ? al.rows.find((r) => r.step >= al.rel.at && !r.same) : null;
  const firstDiff = al.rel ? (firstRow ? firstRow.step : null) : al.diverge;
  if (al.rel) wrap.append(h('div', { class: 'cmp-msg cmp-fork' }, forkMessage(al.rel, a, b, firstDiff)));
  else wrap.append(h('div', { class: 'cmp-msg' }, h('b', null, msg), ' Matching compares tool calls, arguments, results and text by their first 200 characters; thinking is not compared.',
    lineages.has(S.runId) && lineages.has(S.cmpB) ? ' The two runs share no fork history, so the shared part is inferred from the text.' : ''));

  const grid = h('div', { class: 'cmp-grid' }, h('div', { class: 'cmp-gh' }, ''), h('div', { class: 'cmp-gh' }, 'A'), h('div', { class: 'cmp-gh' }, 'B'));
  if (!al.sameTask && !al.rel) {
    grid.append(h('div', { class: 'cmp-step div' }, h('span', { class: 'cmp-mark' }, 'differs'), 'Task'),
      h('div', { class: 'cmp-cell' }, clipText(a.detail.run.task, 400)), h('div', { class: 'cmp-cell' }, clipText(b.detail.run.task, 400)));
  }
  al.rows.forEach((row, i) => {
    if (i < al.prefix && !prefixOpen) {
      if (i === 0) {
        const n = al.prefix;
        grid.append(h('button', { type: 'button', class: 'cmp-prefix', onclick: () => { prefixOpen = true; refresh(); } },
          al.rel
            ? `\u25B8 ${n === 1 ? 'Call ' + row.step : 'Calls ' + row.step + '-' + al.rows[n - 1].step}: the shared seed from run ${al.rel.anc.id} (${n} call${n === 1 ? '' : 's'}, the same in both by construction). Show`
            : `\u25B8 ${n === 1 ? 'Call ' + row.step + ' matches' : 'Calls ' + row.step + '-' + al.rows[n - 1].step + ' match'} in both runs (shared prefix, ${n} call${n === 1 ? '' : 's'}). Show`));
      }
      return;
    }
    if (i === 0 && al.prefix > 0 && prefixOpen) {
      grid.append(h('button', { type: 'button', class: 'cmp-prefix', onclick: () => { prefixOpen = false; refresh(); } }, al.rel ? '\u25BE Hide the shared seed' : '\u25BE Hide the shared prefix'));
    }
    const isFork = !!al.rel && row.step === al.rel.at;
    const isDiff = firstDiff != null && row.step === firstDiff;
    grid.append(
      h('div', { class: 'cmp-step' + (row.same ? ' same' : '') + (isFork || isDiff ? ' div' : '') },
        isFork ? h('span', { class: 'cmp-mark fork', title: 'Where the two runs part: before this call they share the seed' }, 'fork point') : null,
        isDiff ? h('span', { class: 'cmp-mark', title: 'The first call where A and B did something different' }, 'first difference') : null,
        `Call ${row.step}`,
        row.seed ? h('span', { class: 'cmp-same' }, 'seed') : row.same ? h('span', { class: 'cmp-same' }, 'same') : null),
      ...(row.same && (row.a.present || row.b.present) ? [sharedCell(a, b, row)] : [cell(a, row.a, row.step, S.runId), cell(b, row.b, row.step, S.cmpB)]));
  });
  wrap.append(grid);
}

// expPool is the runs Compare offers within an experiment: its base, then
// each branch named by its settings and repeat.
function expPool(G) {
  const pool = [];
  if (G.group.parent_run_id) pool.push([G.group.parent_run_id, 'the base run']);
  for (const r of G.runs) pool.push([r.id, `${r.control ? 'control' : Object.entries(r.axes_shown).filter(([k]) => G.varied.includes(k) && k !== 'repeat' && k !== 'control').map(([k, v]) => `${axisLabel(k)} ${v}`).join(', ') || 'branch'} #${r.axes_shown.repeat || 1}`]);
  return pool;
}
function expLabel(id) {
  const G = S.groupId && S.groupView ? S.groupView() : null;
  const hit = G ? expPool(G).find(([x]) => x === id) : null;
  return hit ? hit[1] : null;
}

function toolbar(tb) {
  const sel = h('select', { class: 'cmp-select', 'aria-label': 'Compare with' }, h('option', { value: '' }, 'Pick a run...'));
  // In Experiment, B is picked from the experiment's runs and its base.
  const G = S.groupId && S.groupView ? S.groupView() : null;
  if (G) {
    for (const [id, label] of expPool(G)) {
      if (id === S.runId) continue;
      sel.append(h('option', { value: id, selected: id === S.cmpB }, `${label} \u00B7 ${id}`));
    }
  } else {
    for (const r of S.runs) {
      if (r.id === S.runId) continue;
      const label = `${clipText(firstLine(r.task) || '(no task)', 50)} \u00B7 ${r.model} \u00B7 ${r.policy} \u00B7 ${when(r.started)} \u00B7 ${r.id}`;
      sel.append(h('option', { value: r.id, selected: r.id === S.cmpB }, label));
    }
  }
  sel.addEventListener('change', () => setB(sel.value));
  tb.append(h('span', { class: 'lg' }, h('span', { class: 'tbl' }, 'Compare with'), sel));
  if (S.cmpB && S.cmpB !== S.runId) {
    tb.append(h('button', {
      class: 'btn-ghost', type: 'button', title: 'Make B the selected run and A the one compared with',
      // Selecting B swaps the two (see selectRun); in Experiment it stays there.
      onclick: () => (G && S.expCompare ? S.expCompare(S.cmpB, S.runId) : selectRun(S.cmpB)),
    }, 'Swap'));
  }
}

function onClick(e) {
  const item = e.target.closest('button.cmp-item');
  if (!item) return;
  const run = item.dataset.run;
  select(run && run !== S.runId ? { kind: 'row', id: item.dataset.row, run } : { kind: 'row', id: item.dataset.row });
}

// legend: the row colours, and once a comparison is drawn, its marks, with
// meanings from the shared ENCODINGS table.
function legend() {
  const out = legendTypes();
  if (S.cmpB && S.cmpB !== S.runId && other.has(S.cmpB)) {
    out.push(encItem('cmp-shared', swatch('sw sw-shared')),
      encItem('cmp-forkpoint', h('span', { class: 'cmp-mark fork' }, 'fork point')),
      encItem('cmp-diverge', h('span', { class: 'cmp-mark' }, 'first difference')));
    const steps = [S.detail, other.get(S.cmpB).detail].some((d) => d && d.run.mode === 'step');
    if (steps) out.push(encItem('cmp-notrun', h('span', { class: 'lg-sample cmp-notrun' }, 'not run')));
  }
  return out.filter(Boolean);
}

registerTab({
  id: 'compare', label: 'Compare', render, toolbar, onClick, legend,
  hashParams: () => [['b', S.cmpB]],
  // On back and forward the address says what B is; an address showing
  // Compare with no b has no other run.
  fromHash: (p) => {
    const b = p.get('b');
    if (b === S.cmpB || (!b && p.get('tab') !== 'compare')) return;
    S.cmpB = b || null;
    prefixOpen = false;
    S.dirty.add('compare');
  },
});
