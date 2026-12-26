// The fork group grid: the runs of one group laid out by two of the axes
// they varied, each cell listing its repeats with what they did next.
//
// This shows sameness and difference only. Nothing is scored, ranked or
// coloured as better or worse: identical next actions share a letter, and
// each run says whether its action is the same as the parent's.
import { $, h, S, api, enc, tok, firstLine, clipText, runStatus, writeHash, setConn, axisLabel } from './core.js';
import { showGroupPane } from './view.js';
import { navigateRun, oldDatabaseBox } from './runs.js';
import { fidelity, spreadText, controlWarning, viewText, primeText, ENCODINGS } from './afdata.js';
import { expHeader, expCompare, renderExpHead, expMap } from './experiment.js';

let G = null; // the loaded group view
let loadErr = null;
let loadSeq = 0;
let timer = 0;
const chosen = []; // run ids ticked for compare, at most two
const pivots = new Map(); // group id -> {rows, cols}

// Axes that are never rows or columns: repeats live inside a cell, and
// dropped thinking follows from the model.
const NOT_PIVOT = new Set(['repeat', 'dropped_thinking_rows', 'mode']);
// control can be chosen as rows or columns (control runs against the
// others), but is never picked for the default layout: control runs are
// already marked inside each cell.
const NOT_DEFAULT = new Set(['control']);

// openGroup shows a group's grid. The promise resolves once the first load
// has been drawn (window.af waits on it).
export function openGroup(id) {
  if (S.groupId !== id) { G = null; loadErr = null; chosen.length = 0; S.expView = 'branches'; }
  S.newExp = null;
  S.groupId = id;
  S.mode = 'experiment'; // one fork group is Experiment's subject
  showGroupPane(true);
  writeHash();
  render();
  return load();
}

// groupState describes the grid on show, for window.af: whether it has
// loaded, the axes it can lay out, and the rows and columns in use.
export function groupState() {
  if (!S.groupId) return null;
  const loaded = !!(G && G.group.id === S.groupId);
  const choices = loaded ? pivotChoices(G) : [];
  const pv = loaded ? pivots.get(S.groupId) : null;
  return { id: S.groupId, loaded, error: loadErr ? loadErr.message : null, choices, rows: pv ? pv.rows : '', cols: pv ? pv.cols : '' };
}

// setPivot lays the grid out by the given axes ('' for none); the caller
// checks them against groupState().choices.
export function setPivot(rows, cols) {
  if (!S.groupId) return;
  pivots.set(S.groupId, { rows, cols });
  render();
}
S.openGroup = openGroup;
// The group on show, for the Experiment header and Compare's run picker.
S.groupView = () => (G && G.group.id === S.groupId ? G : null);
// The pair Compare opens with: two ticked runs, else the first two
// branches, else the only branch and its base.
S.expPair = () => {
  if (chosen.length === 2) return [...chosen];
  if (!G || G.group.id !== S.groupId) return [];
  const rs = G.runs.filter((r) => !r.control).concat(G.runs.filter((r) => r.control));
  if (rs.length >= 2) return [rs[0].id, rs[1].id];
  if (rs.length === 1 && G.group.parent_run_id) return [rs[0].id, G.group.parent_run_id];
  return [];
};

// incomplete reports whether a group may still gain runs: some are running,
// fewer than planned exist, or af fork is still starting them.
function incomplete(g) {
  if (g.runs.some((r) => !r.ended)) return true;
  if (S.job && S.job.state === 'running' && S.job.group === g.group.id) return true;
  return g.planned_runs > 0 && g.runs.length < g.planned_runs;
}

// pivotChoices is the axes a grid can be laid out by: those that vary
// between the runs so far and, while the group is still filling, those its
// plan says will vary (read from the group's recorded request).
function pivotChoices(g) {
  const out = g.varied.filter((k) => !NOT_PIVOT.has(k));
  if (incomplete(g)) for (const k of g.planned_axes || []) if (!NOT_PIVOT.has(k) && !out.includes(k)) out.push(k);
  return out;
}

export function closeGroup() {
  if (!S.groupId) return;
  S.groupId = null;
  S.expView = 'branches';
  if (S.mode === 'experiment') S.mode = 'inspect';
  clearTimeout(timer);
  showGroupPane(false);
  writeHash();
}
S.closeGroup = closeGroup;

async function load() {
  clearTimeout(timer);
  const id = S.groupId;
  if (!id) return;
  const seq = ++loadSeq;
  try {
    const g = await api(`/api/groups/${enc(id)}`);
    if (seq !== loadSeq || id !== S.groupId) return;
    setConn(null);
    const changed = !G || JSON.stringify(G) !== JSON.stringify(g);
    G = g;
    loadErr = null;
    if (changed) { render(); renderExpHead(); if (S.expView === 'compare' && S.tab === 'compare') S.dirty.add('compare'); }
  } catch (e) {
    if (seq !== loadSeq || id !== S.groupId) return;
    if (!e.status) setConn('Cannot reach af serve. Is it still running?');
    else { loadErr = e; G = null; render(); }
  }
  // Follow the group while any run is still going, or while the fork job
  // that fills it is still starting runs.
  const running = G && G.runs.some((r) => !r.ended);
  const filling = S.job && S.job.state === 'running' && S.job.group === id;
  if (running || filling || (!G && !loadErr)) timer = setTimeout(load, 2000);
}

// ---------- pieces ----------
const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;
const LETTERS = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ';

function actionNode(a, cls) {
  if (!a || a.missing) return h('span', { class: 'act none ' + (cls || '') }, 'no reply recorded (failed, or not there yet)');
  if (a.empty) return h('span', { class: 'act none ' + (cls || ''), title: 'A reply was recorded, but it has no text and no tool call' }, 'empty reply (no text and no tool call)');
  if (a.tools && a.tools.length) {
    return h('span', { class: 'act ' + (cls || '') }, a.tools.map((t, i) => [
      i ? h('span', { class: 'act-sep' }, '; ') : null,
      h('b', { class: 'act-tool' }, t.name), ' ', h('span', { class: 'act-args', title: t.args }, clipText(t.args, 140)),
    ]));
  }
  return h('span', { class: 'act ' + (cls || '') }, h('span', { class: 'act-text' }, 'text: '), clipText(firstLine(a.text || ''), 160));
}

// notRunNode says, for a step fork, that the tool calls shown were never
// executed: step mode makes one model call and stops before running tools.
function notRunNode(a) {
  if (!a || !a.tools || !a.tools.length) return null;
  return h('div', { class: 'gc-notrun', title: 'A step fork makes one model call to see what the model would do next, and runs no tools' },
    a.tools.length === 1 ? 'Not run: this tool call was never executed (a step fork makes one model call and runs no tools).'
      : 'Not run: these tool calls were never executed (a step fork makes one model call and runs no tools).');
}

function sameNode(v) {
  if (v === true) return h('span', { class: 'same yes', title: 'This run did the same as the parent at this call' }, 'same as parent');
  if (v === false) return h('span', { class: 'same no', title: 'This run did something other than the parent at this call' }, 'differs from parent');
  return h('span', { class: 'same unk', title: 'Either reply is missing, so there is nothing to compare' }, 'no comparison');
}

// viewNode says whether the run's context at the fork point matched the
// parent's; the difference is in the title and, when it differs, below.
const VIEW_TITLE = {
  same: 'The first request showed the model the same context as the parent\'s request at the fork point',
  differs: 'The first request showed the model other context than the parent\'s request at the fork point',
  'edits only': 'The context differed from the parent\'s only where this run\'s edit changed the history',
  unknown: 'Not known whether the context matched the parent\'s',
};
function viewNode(r) {
  const t = viewText(r.view);
  if (t === '-') return null;
  const cls = { same: 'yes', differs: 'no', 'edits only': 'edit', unknown: 'unk' }[t];
  const why = r.view.difference ? ': ' + r.view.difference : '';
  return h('span', { class: 'ctx ' + cls, title: VIEW_TITLE[t] + why }, t === 'same' ? 'context same as parent' : t === 'differs' ? 'context differs' : t === 'edits only' ? 'context differs only where edited' : 'context unknown');
}

// primeNode says how the run's policy started at the fork point.
function primeNode(r) {
  if (!r.prime_kind) return null;
  const titles = {
    primed: 'The policy continued from the parent\'s state at the fork point',
    stateless: 'The policy keeps no state between calls, so it needed no priming',
    'primed-unused': 'The policy was primed from the parent but did not use it: ' + r.prime.replace(/^primed, not used:? ?/, ''),
  };
  if (r.prime_kind === 'primed' && r.prime !== 'primed') titles.primed += ' (' + r.prime + ')';
  return h('span', { class: 'prime ' + (r.prime_kind.startsWith('cold') ? 'cold' : 'warm'), title: titles[r.prime_kind] || 'The policy started fresh: ' + r.prime.replace(/^cold: /, '') },
    'policy ' + primeText(r.prime_kind));
}

function sortValues(vals) {
  return [...vals].sort((a, b) => a.localeCompare(b, undefined, { numeric: true }));
}

// ---------- rendering ----------
function render() {
  const pane = $('#groupPane');
  if (!S.groupId) return;
  const wrap = h('div', { class: 'grp' });
  pane.replaceChildren(wrap);
  if (loadErr) {
    wrap.append(expHeader(null),
      loadErr.code === 'schema_too_old' ? oldDatabaseBox(loadErr.message, loadErr.fix)
        : h('div', { class: 'empty' }, h('b', null, loadErr.status === 404 ? 'No such group' : 'Could not load this group'), loadErr.message));
    return;
  }
  if (!G) {
    wrap.append(expHeader(null),
      h('div', { class: 'empty' }, h('b', null, 'Loading the experiment...')));
    return;
  }
  const g = G.group;
  const runs = G.runs;
  const stepFork = runs.length > 0 && runs.every((r) => r.mode === 'step');
  const forward = runs.some((r) => r.mode === 'forward');

  // Letters for distinct next actions, in order of first appearance.
  const letter = new Map();
  const actionOf = new Map();
  for (const r of runs) {
    if (r.action.missing || letter.has(r.action.key)) continue;
    letter.set(r.action.key, LETTERS[letter.size % 26] + (letter.size >= 26 ? Math.floor(letter.size / 26) : ''));
    actionOf.set(r.action.key, r.action);
  }
  const parentKey = G.parent_action && !G.parent_action.missing ? G.parent_action.key : null;

  // Header: the experiment, named by its base.
  const filling = S.job && S.job.state === 'running' && S.job.group === g.id;
  wrap.append(expHeader(G));
  const map = expMap(G);
  if (map) wrap.append(map);
  if (filling) wrap.append(h('div', { class: 'dnote grp-filling' }, 'af fork is still starting runs; they appear here as they finish.'));

  // The parent and its action at the fork point, as the reference.
  if (g.parent_run_id) {
    const p = G.parent;
    wrap.append(h('div', { class: 'grp-parent' },
      // The base is named in the header; here, what it did at the call.
      p ? null : h('div', { class: 'grp-ph' }, h('span', { class: 'grp-pm' }, `The base run ${g.parent_run_id} is not in this database.`)),
      G.parent_action ? h('div', { class: 'grp-pa' }, h('span', { class: 'grp-pl' }, `Parent's action at call ${g.fork_step}`), ' ',
        parentKey && letter.has(parentKey) ? h('span', { class: 'letter' }, letter.get(parentKey)) : null, actionNode(G.parent_action)) : null,
      stepFork ? h('div', { class: 'grp-stepnote' }, h('b', null, 'Step forks: '),
        `each run made one model call at call ${g.fork_step} and stopped. Tool calls they asked for were not run, so there are no results to show; the letters compare what each run chose to do next.`) : null));
  }
  const scripts = scriptsNode(G);
  if (scripts) wrap.append(scripts);

  // Whether the fork point was reproduced: a control run that saw other
  // context than the parent makes every comparison in the grid doubtful.
  const fid = fidelity(G);
  const warn = controlWarning(fid);
  if (warn) {
    const diffs = runs.filter((r) => fid.controlDiffers.includes(r.id) && r.view && r.view.difference);
    wrap.append(h('div', { class: 'grp-warn', role: 'note' },
      h('b', null, 'The fork point was not reproduced'), h('p', null, warn),
      diffs.map((r) => h('p', { class: 'grp-warn-why' }, `Control run ${r.id}: `, clipText(r.view.difference, 400)))));
  }

  // The context edits the runs used, as recorded.
  if (G.edits && G.edits.length) {
    wrap.append(h('div', { class: 'grp-edits' },
      h('span', { class: 'grp-pl' }, G.edits.length === 1 ? 'Context edit' : 'Context edits'),
      G.edits.map((e) => h('details', { class: 'grp-edit', open: G.edits.length === 1 },
        h('summary', null, h('b', null, e.name), e.note ? ' \u00B7 ' + clipText(e.note, 200) : '', h('span', { class: 'grp-pm' }, ` \u00B7 sha256 ${e.sha256.slice(0, 12)}`)),
        h('pre', { class: 'grp-edit-json cga-scroll' }, e.json),
        e.json_clipped ? h('div', { class: 'dnote' }, 'The edit is longer than shown here.') : null))));
  }

  // Axes that were the same for every run.
  const varied = new Set(G.varied);
  if (incomplete(G)) for (const k of G.planned_axes || []) varied.add(k);
  const fixed = G.axis_keys.filter((k) => !varied.has(k) && k !== 'dropped_thinking_rows' && k !== 'control' && k !== 'repeat');
  if (fixed.length && runs.length) {
    wrap.append(h('div', { class: 'grp-fixed' }, h('span', { class: 'grp-pl' }, filling ? 'Same for every run so far' : 'Same for every run'), ' ',
      fixed.map((k) => h('span', { class: 'rchip' }, `${axisLabel(k)} ${runs[0].axes_shown[k]}`))));
  }

  if (!runs.length) {
    wrap.append(h('div', { class: 'empty' }, h('b', null, 'No runs in this group yet'), filling ? 'af fork is starting them; they appear here as they finish.' : 'This group has no runs.'));
    return;
  }

  // Rows and columns: two of the varied axes.
  const choices = pivotChoices(G);
  let pv = pivots.get(g.id);
  if (!pv || (pv.rows && !choices.includes(pv.rows)) || (pv.cols && !choices.includes(pv.cols))) {
    // One varied setting: a single row with a column per value.
    const dflt = choices.filter((k) => !NOT_DEFAULT.has(k));
    pv = dflt.length === 1 ? { rows: '', cols: dflt[0] } : { rows: dflt[0] || '', cols: dflt[1] || '' };
    pivots.set(g.id, pv);
  }
  const axisSel = (label, which) => {
    const s = h('select', { 'aria-label': label },
      h('option', { value: '' }, 'none'),
      choices.map((k) => h('option', { value: k, selected: pv[which] === k }, axisLabel(k))));
    s.addEventListener('change', () => {
      pv[which] = s.value;
      const other = which === 'rows' ? 'cols' : 'rows';
      if (pv[other] === s.value) pv[other] = '';
      render();
    });
    return h('label', { class: 'lg' }, h('span', { class: 'tbl' }, label), s);
  };
  const distinct = letter.size;
  wrap.append(h('div', { class: 'grp-controls' },
    choices.length ? [axisSel('Rows', 'rows'), axisSel('Columns', 'cols')]
      : h('span', { class: 'dnote' }, filling ? 'No setting varies between the runs so far; more arrive as af fork starts them.' : 'No setting varied between these runs: they are repeats.'),
    h('span', { class: 'spacer' }),
    h('span', { class: 'grp-spread' }, spreadText(fid))));

  // The actions, lettered.
  if (distinct) {
    // The wording comes from the shared ENCODINGS table (afdata.js), the
    // same one af.screen() reads; the page adds only the nuance below.
    const enc = (id) => (ENCODINGS[id] ? ENCODINGS[id][1] : '');
    const legend = h('div', { class: 'grp-legend' },
      h('div', { class: 'grp-lhelp' }, h('b', null, 'What a letter means: '), enc('grp-letter') + '. ',
        'Different letters can still be close: the same tool with other arguments, or similar wording, gets a new letter.'));
    for (const [key, l] of letter) {
      const n = runs.filter((r) => r.action.key === key).length;
      legend.append(h('div', { class: 'grp-lrow' }, h('span', { class: 'letter' }, l), actionNode(actionOf.get(key)),
        h('span', { class: 'grp-ln' }, plural(n, 'run')), key === parentKey ? h('span', { class: 'same yes' }, "parent's action") : null));
    }
    wrap.append(legend);
  }
  const spread = spreadNode(G, letter, parentKey);
  if (spread) wrap.append(spread);

  // The grid.
  const rowVals = pv.rows ? sortValues(new Set(runs.map((r) => r.axes_shown[pv.rows]))) : [''];
  const colVals = pv.cols ? sortValues(new Set(runs.map((r) => r.axes_shown[pv.cols]))) : [''];
  // control is already shown on each run as "control", so not as a chip.
  const others = choices.filter((k) => k !== pv.rows && k !== pv.cols && !NOT_DEFAULT.has(k));
  const table = h('table', { class: 'grp-grid' });
  const thead = h('tr', null, h('th', { class: 'corner' }, pv.rows || pv.cols ? [pv.rows ? axisLabel(pv.rows) : '', pv.rows && pv.cols ? ' \u2193 / ' : '', pv.cols ? axisLabel(pv.cols) + ' \u2192' : ''] : ''));
  for (const cv of colVals) thead.append(h('th', { scope: 'col' }, pv.cols ? cv : pv.rows ? '' : 'all runs'));
  table.append(h('thead', null, thead));
  const tbody = h('tbody');
  for (const rv of rowVals) {
    const tr = h('tr', null, h('th', { scope: 'row' }, pv.rows ? rv : pv.cols ? 'all runs' : ''));
    for (const cv of colVals) {
      const list = runs.filter((r) => (!pv.rows || r.axes_shown[pv.rows] === rv) && (!pv.cols || r.axes_shown[pv.cols] === cv));
      tr.append(h('td', null, cellNode(list, letter, others)));
    }
    tbody.append(tr);
  }
  table.append(tbody);
  wrap.append(h('div', { class: 'grp-gridwrap cga-scroll' }, table));

  // What each mark on a card means, from the shared ENCODINGS table.
  const keyIds = ['grp-cell', 'grp-same', 'grp-ctx', 'grp-prime'];
  if (runs.some((r) => r.control)) keyIds.push('grp-control');
  if (runs.some((r) => r.mode === 'step')) keyIds.push('grp-notrun');
  if (forward) keyIds.push('grp-fwd');
  keyIds.push('grp-ticked');
  wrap.append(h('dl', { class: 'grp-key' }, keyIds.filter((id) => ENCODINGS[id]).map((id) => [
    h('dt', null, ENCODINGS[id][0]), h('dd', null, ENCODINGS[id][1])])),
  h('p', { class: 'dnote' },
    'Tokens: in = reported input summed over the run, policy = the calls the context policy made for the run (summarise, curate), est = estimated view (chars/4). Tick two runs to compare them.'));
  wrap.append(compareBar());
}

function cellNode(list, letter, others) {
  if (!list.length) return h('div', { class: 'gc-empty' }, 'no runs');
  list.sort((a, b) => (a.control === b.control ? (Number(a.axes_shown.repeat) || 0) - (Number(b.axes_shown.repeat) || 0) : a.control ? 1 : -1));
  const keys = new Set(list.map((r) => r.action.key));
  const head = list.length > 1
    ? h('div', { class: 'gc-head' }, keys.size === 1
      ? `${plural(list.length, 'run')}, all the same next action`
      : `${plural(list.length, 'run')}, ${keys.size} different next actions`)
    : null;
  const ul = h('ul', { class: 'gc-runs' });
  for (const r of list) {
    const [cls, label] = runStatus(r);
    const l = r.action.missing ? '-' : letter.get(r.action.key);
    const ticked = chosen.includes(r.id);
    const box = h('input', { type: 'checkbox', 'aria-label': 'Choose run ' + r.id + ' to compare', checked: ticked });
    box.addEventListener('change', () => {
      const i = chosen.indexOf(r.id);
      if (box.checked && i < 0) { chosen.push(r.id); if (chosen.length > 2) chosen.shift(); }
      if (!box.checked && i >= 0) chosen.splice(i, 1);
      render();
    });
    const fwd = r.mode === 'forward';
    const letterNode = h('span', { class: 'letter' + (r.action.missing ? ' none' : ''), title: r.action.missing ? 'No reply recorded' : (fwd ? 'First action ' : 'Next action ') + l }, l);
    const ending = fwd ? h('div', { class: 'gc-end' },
      h('span', { class: 'status ' + cls }, label),
      h('span', null, h('b', null, plural(r.calls, 'call')), r.fork_step ? ` from call ${r.fork_step}` : ''),
      h('span', { title: 'Reported input tokens, summed over the run' }, h('b', null, r.reported_calls ? tok(r.input_tokens) : '-'), ' in'),
      r.reported_calls ? h('span', { title: 'Reported output tokens, summed over the run' }, h('b', null, tok(r.output_tokens)), ' out') : null) : null;
    ul.append(h('li', { class: 'gc-run' + (ticked ? ' ticked' : '') + (fwd ? ' fwd' : '') },
      h('div', { class: 'gc-line' },
        box,
        fwd ? null : letterNode,
        h('span', { class: 'gc-rep' }, r.control ? 'control' : `#${r.axes_shown.repeat || '1'}`),
        others.map((k) => h('span', { class: 'rchip axis' }, `${axisLabel(k)} ${r.axes_shown[k]}`)),
        fwd ? null : sameNode(r.same_as_parent),
        h('span', { class: 'spacer' }),
        h('button', { type: 'button', class: 'linkbtn gc-open', onclick: () => navigateRun(r.id, { tab: 'timeline', call: r.fork_step || null }), title: `Open run ${r.id} in the Timeline` + (r.fork_step ? ` at call ${r.fork_step}` : '') }, 'open')),
      ending,
      fwd ? h('div', { class: 'gc-act gc-first' }, letterNode, ' ', h('span', { class: 'gc-firstl' }, 'first action after the fork: '), actionNode(r.action), ' ', sameNode(r.same_as_parent)) : h('div', { class: 'gc-act' }, actionNode(r.action)),
      r.mode === 'step' ? notRunNode(r.action) : null,
      viewNode(r) || primeNode(r) ? h('div', { class: 'gc-fid' }, viewNode(r), primeNode(r)) : null,
      r.view && r.view.same === false && r.view.difference ? h('div', { class: 'gc-why', title: r.view.difference }, clipText(r.view.difference, 200)) : null,
      r.edit && r.edit !== 'none' ? h('div', { class: 'gc-edit' }, h('span', { class: 'rchip edit' }, 'edit ' + r.edit), r.edit_summary ? ' ' + clipText(r.edit_summary, 200) : '') : null,
      h('div', { class: 'gc-meta' },
        fwd ? null : h('span', { class: 'status ' + cls }, label),
        fwd ? null : h('span', { title: 'Reported input tokens, summed over the run' }, 'in ', h('b', null, r.reported_calls ? tok(r.input_tokens) : '-')),
        auxNode(r.aux),
        h('span', { title: 'Estimated view tokens (chars/4), summed over the run' }, 'est ', h('b', null, tok(r.est_tokens))),
        fwd ? null : h('span', null, plural(r.calls, 'call')),
        r.error ? h('span', { class: 'gc-err', title: r.error }, clipText(firstLine(r.error), 80)) : null)));
  }
  return h('div', { class: 'gc' }, head, ul);
}

// spreadNode lays the runs out by setting: one row per combination of the
// settings that varied, with each repeat's letter (step forks) or how it
// ended (forward forks), so the spread within a setting shows at a glance.
// Nothing is ranked: rows are in the order of the settings' values.
function spreadNode(G, letter, parentKey) {
  const runs = G.runs;
  const axes = G.varied.filter((k) => k !== 'repeat' && k !== 'dropped_thinking_rows' && k !== 'mode' && k !== 'control');
  const keyOf = (r) => (r.control ? 'control' : axes.map((k) => `${axisLabel(k)} ${r.axes_shown[k]}`).join(', ') || 'the settings');
  const rows = new Map();
  for (const r of runs) {
    const k = keyOf(r);
    if (!rows.has(k)) rows.set(k, []);
    rows.get(k).push(r);
  }
  if (!runs.length) return null;
  const forward = runs.some((r) => r.mode === 'forward');
  const keys = [...rows.keys()].sort((a, b) => (a === 'control') - (b === 'control') || a.localeCompare(b, undefined, { numeric: true }));
  const table = h('table', { class: 'grp-spreadt' },
    h('thead', null, h('tr', null, h('th', null, 'Settings'), h('th', null, 'Repeats'),
      h('th', null, forward ? 'How each repeat ended' : `The spread: next action per repeat at call ${G.group.fork_step}`))));
  const tb = h('tbody');
  for (const k of keys) {
    const list = rows.get(k).sort((a, b) => (Number(a.axes_shown.repeat) || 0) - (Number(b.axes_shown.repeat) || 0));
    const distinct = new Set(list.map((r) => (r.action.missing ? '-' : r.action.key))).size;
    const cells = list.map((r) => {
      const l = r.action.missing ? '-' : letter.get(r.action.key);
      const [cls, label] = runStatus(r);
      const title = `Repeat ${r.axes_shown.repeat || 1}${r.control ? ' (control)' : ''}: ` + (forward ? `${label}, ${plural(r.calls, 'call')}` : r.action.missing ? 'no reply recorded' : `next action ${l}`) + '. Inspect this run.';
      return h('button', { type: 'button', class: 'grp-sp', title, onclick: () => navigateRun(r.id, { tab: 'timeline', call: r.fork_step || null }) },
        forward ? [h('span', { class: 'status ' + cls }, label), ' ', h('span', { class: 'grp-spc' }, plural(r.calls, 'call'))]
          : h('span', { class: 'letter' + (r.action.missing ? ' none' : '') + (parentKey && r.action.key === parentKey ? ' parent' : '') }, l));
    });
    tb.append(h('tr', null, h('th', { scope: 'row' }, k),
      h('td', { class: 'grp-spn' }, `x${list.length}` + (forward ? '' : `, ${distinct} distinct`)),
      h('td', { class: 'grp-spcells' }, cells)));
  }
  table.append(tb);
  return h('div', { class: 'grp-spread-box' },
    h('div', { class: 'grp-pl' }, 'The spread of repeats'),
    h('p', { class: 'dnote' }, forward
      ? 'Each setting, then each of its repeats with how it ended. Click one to inspect it.'
      : 'Each setting, then the letter each repeat chose; outlined letters are the base run\'s own action. Letters say only same or different, nothing about better. Click one to inspect it.'),
    h('div', { class: 'cga-scroll grp-spreadwrap' }, table));
}

// auxNode shows the calls a policy made on the run's behalf (summarise,
// curate): part of what the run cost, beside its own input tokens.
function auxNode(a) {
  if (!a || !a.calls) return null;
  const notes = [];
  if (a.unreported) notes.push(`${a.unreported} without reported usage, not in the sums`);
  if (a.errors) notes.push(`${a.errors} failed`);
  if (a.more) notes.push('only the first calls are summed');
  return h('span', { class: 'gc-aux', title: 'Model calls the context policy made for this run, with their reported tokens' + (notes.length ? '; ' + notes.join('; ') : '') },
    'policy ', h('b', null, plural(a.calls, 'call')), ` ${tok(a.input_tokens)} in / ${tok(a.output_tokens)} out`,
    a.unreported || a.errors || a.more ? '*' : '');
}

// scriptsNode shows the script text of a scripted policy the group's runs
// used, read-only, the way a context edit is shown.
function scriptsNode(g) {
  const list = g.scripts || [];
  if (!list.length) return null;
  return h('div', { class: 'grp-edits grp-scripts' },
    h('span', { class: 'grp-pl' }, list.length === 1 ? 'Scripted policy' : 'Scripted policies'),
    list.map((x) => h('details', { class: 'grp-edit', open: list.length === 1 },
      h('summary', null, h('b', null, 'script'), ` \u00B7 used by ${plural(x.runs, 'run')}`, h('span', { class: 'grp-pm' }, ` \u00B7 sha256 ${String(x.sha256 || '').slice(0, 12)}`)),
      h('pre', { class: 'grp-edit-json cga-scroll' }, x.text),
      x.clipped ? h('div', { class: 'dnote' }, 'The script is longer than shown here.') : null,
      h('div', { class: 'dnote' }, 'Read-only: the script as recorded with the runs.'))));
}

function compareBar() {
  if (!chosen.length) return h('div', { class: 'grp-cmpbar', hidden: true });
  const [a, b] = chosen;
  return h('div', { class: 'grp-cmpbar', role: 'status' },
    chosen.length === 1 ? `Run ${a} chosen; tick one more to compare.` : `Runs ${a} and ${b} chosen.`,
    h('span', { class: 'spacer' }),
    h('button', { type: 'button', class: 'btn-ghost', onclick: () => { chosen.length = 0; render(); } }, 'Clear'),
    h('button', {
      type: 'button', class: 'btn-primary', disabled: chosen.length < 2,
      onclick: () => {
        // Compare within the experiment, with the whole width.
        expCompare(a, b);
      },
    }, 'Compare these two'));
}
