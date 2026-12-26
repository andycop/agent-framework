// The run list on the left, loading the selected run, and live polling.
import { $, h, S, TABS, api, enc, sel, tok, when, firstLine, clipText, runStatus, buildIndex, readHash, writeHash, setConn, fmtAxis, axisLabel,
  applyingAddress, bootDone, boardTask, ownTaskText, teamGoal, sessionInfo, sessionInfoCached } from './core.js';
import { renderRunHead, renderBanner, renderSignpost, renderActiveTab, showMainEmpty, showGroupPane, switchTab } from './view.js';
import { renderDetail, select } from './detail.js';

// ---------- runs list ----------
export async function loadRuns() {
  let data;
  try {
    data = await api('/api/runs?limit=500');
  } catch (e) {
    showRunsMessage(e);
    bootDone();
    return;
  }
  try { await gotRuns(data); } finally { bootDone(); }
}

async function gotRuns(data) {
  setConn(null);
  if (data.no_database || data.old_database) {
    const box = $('#runsMsg');
    box.replaceChildren(data.no_database
      ? h('div', { class: 'msgbox' }, h('b', null, 'No database yet'), h('br'), `Nothing at ${data.no_database}. Start a run with `,
        h('code', null, 'af run'), ', or restart the viewer with --db. This page checks again every few seconds.')
      : oldDatabaseBox(data.old_database, data.fix));
    $('#runList').replaceChildren();
    $('#runCount').textContent = '';
    S.runsSig = '';
    if (!S.detail) {
      if (data.no_database) showMainEmpty('No database', 'Waiting for the database file to appear.');
      else showMainEmpty('Database needs upgrading', 'See the note on the left: one command upgrades it in place and keeps every run.');
    }
    return;
  }
  const sig = JSON.stringify(data.runs);
  S.runsTotal = data.total;
  if (sig === S.runsSig) return;
  S.runsSig = sig;
  S.runs = data.runs;
  if (S.runs.some((r) => r.group_id && !S.groupLabels.has(r.group_id))) await loadGroupLabels();
  renderRuns();
  // A default, not a move: it replaces the history entry. Only Inspect
  // needs a run; Work shows a goal.
  if (S.mode === 'inspect' && !S.runId && !S.groupId && S.runs.length && !readHash().run) selectRun(S.runs[0].id, { replace: true });
}

async function loadGroupLabels() {
  try {
    for (const g of (await api('/api/groups')).groups) S.groupLabels.set(g.id, g.label || '');
  } catch (e) { /* the tree shows ids instead */ }
}

// oldDatabaseBox explains a database older than this program, with the
// command that upgrades it.
export function oldDatabaseBox(message, fix) {
  return h('div', { class: 'msgbox warnbox', role: 'alert' },
    h('b', null, 'This database is older than this program'), h('br'),
    'The viewer opens it read-only, so it cannot upgrade it. Run this once (it upgrades in place and keeps every run), then reload:',
    h('code', { class: 'fixcmd' }, fix || 'af runs --db <path>'),
    h('div', { class: 'fn' }, message || ''));
}

function showRunsMessage(e) {
  const box = $('#runsMsg');
  if (!box) return; // the page was replaced (no key)
  box.replaceChildren();
  S.runsSig = '';
  $('#runList').replaceChildren();
  $('#runCount').textContent = '';
  if (e.code === 'schema_too_old') box.append(oldDatabaseBox(e.message, e.fix));
  else if (e.status) box.append(h('div', { class: 'msgbox' }, h('b', null, 'Could not list runs. '), e.message));
  else setConn('Cannot reach af serve. Is it still running?');
}

// ---------- the run tree ----------
// Forks are nested under the run they were forked from, gathered by group;
// a chat (runs chained by parent with no group) is one conversation entry.
// A run whose parent is not in the loaded list is shown at the top level
// with a note saying what it was forked from.

const OPEN_LIMIT = 3; // groups with more runs start collapsed

function buildTree(runs) {
  const byId = new Map(runs.map((r) => [r.id, r]));
  const kids = new Map();
  for (const r of runs) {
    if (!r.parent_run_id || !byId.has(r.parent_run_id)) continue;
    if (!kids.has(r.parent_run_id)) kids.set(r.parent_run_id, []);
    kids.get(r.parent_run_id).push(r);
  }
  // The list is newest first; children read oldest first.
  for (const list of kids.values()) list.reverse();
  const latest = new Map();
  const latestOf = (r, seen = new Set()) => {
    if (latest.has(r.id)) return latest.get(r.id);
    if (seen.has(r.id)) return r.started;
    seen.add(r.id);
    let t = r.started || '';
    for (const k of kids.get(r.id) || []) { const kt = latestOf(k, seen); if (kt > t) t = kt; }
    latest.set(r.id, t);
    return t;
  };
  const roots = runs.filter((r) => !r.parent_run_id || !byId.has(r.parent_run_id));
  roots.sort((a, b) => (latestOf(b) > latestOf(a) ? 1 : latestOf(b) < latestOf(a) ? -1 : 0));
  return { byId, kids, roots };
}

// chainOf follows a run's ungrouped children while there is exactly one:
// the turns of a chat, first to last.
function chainOf(r, kids) {
  const chain = [r];
  const seen = new Set([r.id]);
  for (let cur = r; ;) {
    const next = (kids.get(cur.id) || []).filter((k) => !k.group_id);
    if (next.length !== 1 || seen.has(next[0].id)) break;
    cur = next[0];
    seen.add(cur.id);
    chain.push(cur);
  }
  return chain;
}

function containsRun(list, id, kids, depth = 0) {
  if (depth > 50) return false;
  for (const r of list) {
    if (r.id === id) return true;
    if (containsRun(kids.get(r.id) || [], id, kids, depth + 1)) return true;
  }
  return false;
}

// variedKeys returns the axis keys whose values differ between runs.
function variedKeys(runs) {
  const vals = new Map();
  for (const r of runs) {
    const ax = r.axes || {};
    for (const k of Object.keys(ax)) {
      if (!vals.has(k)) vals.set(k, new Set());
      vals.get(k).add(JSON.stringify(ax[k]));
    }
  }
  const out = [];
  for (const [k, set] of vals) {
    if (k === 'dropped_thinking_rows' || k === 'control' || k === 'mode') continue;
    if (set.size > 1 || runs.some((r) => !r.axes || !(k in r.axes))) out.push(k);
  }
  return out;
}

const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;

function tokensOf(r) {
  return r.reported_calls ? `${tok(r.input_tokens)} in / ${tok(r.output_tokens)} out` : `${tok(r.est_tokens)} est`;
}

// ownTask is what tells a board agent's run apart from its teammates':
// its own task (or planner wake), read from the task text, else from the
// session record once loaded. '' for runs outside a board session.
function ownTask(r) {
  if (!r.session_id) return '';
  const bt = boardTask(r.task);
  // The list clips task text, which can cut the task's title short.
  const cut = r.task_clipped && bt && bt.kind === 'task' && r.task.trimEnd().endsWith(bt.title);
  if (bt && !cut) return ownTaskText(bt);
  const info = sessionInfoCached(r.session_id);
  const x = info && info.byRun.get(r.id);
  if (x) return x.own;
  // Not known yet: load the session once (cached), then draw again. Every
  // run of a session asks at once, so the redraws are coalesced into one
  // (queueRenderRuns): one per run froze the page on real sessions.
  sessionInfo(r.session_id).then((i) => { if (i && i.byRun.has(r.id)) queueRenderRuns(); }, () => {});
  return bt ? ownTaskText(bt) + '...' : '';
}

function boardChips(r) {
  const out = [];
  if (r.agent_role) out.push(h('span', { class: 'rchip role', title: 'Board session ' + (r.session_id || '') }, r.agent_role));
  if (r.agent_name) out.push(h('span', { class: 'rchip', title: 'Agent name' }, r.agent_name));
  return out;
}

function runButton(r, opts) {
  const [cls, label] = runStatus(r);
  const on = opts.selected;
  const ax = r.axes || {};
  const chips = [];
  if (opts.axisKeys) {
    for (const k of opts.axisKeys) chips.push(h('span', { class: 'rchip axis', title: axisLabel(k) }, k === 'repeat' ? `#${fmtAxis(ax[k])}` : `${axisLabel(k)} ${fmtAxis(ax[k])}`));
    if (ax.control === true) chips.push(h('span', { class: 'rchip control', title: 'Control: the parent\'s settings unchanged' }, 'control'));
  }
  if (r.parent_run_id && r.mode && !opts.chat) chips.push(h('span', { class: 'rchip mode', title: r.mode === 'step' ? 'Step mode: one model call, no tools run' : 'Forward mode: ran on, executing tools' }, r.mode));
  chips.push(...boardChips(r));
  const own = ownTask(r);
  const goal = own ? teamGoal(r.task) : '';
  const title = opts.title != null ? opts.title : own || r.task || '(no task)';
  return h('button', {
    class: 'runitem' + (opts.child ? ' child' : '') + (on ? ' selected' : ''), data: { run: opts.open || r.id }, type: 'button',
    'aria-current': on ? 'true' : null, title: r.task + (r.task_clipped ? '...' : ''),
  },
  opts.child ? null : h('div', { class: 'rt' }, title),
  own && opts.child ? h('div', { class: 'rown' }, own) : null,
  own && goal ? h('div', { class: 'rnote', title: 'The goal of the whole team' }, 'team goal: ' + clipText(goal, 140)) : null,
  opts.note ? h('div', { class: 'rnote' }, opts.note) : null,
  chips.length ? h('div', { class: 'rm rchips' }, chips) : null,
  h('div', { class: 'rm' },
    h('span', { class: 'status ' + cls }, label),
    h('span', null, plural(r.calls, 'call')),
    h('span', null, tokensOf(r)),
    opts.extra || null),
  opts.child ? null : h('div', { class: 'rm' }, h('span', null, r.model), h('span', null, r.policy), h('span', null, when(r.started))));
}

function renderNode(r, tree, depth, seen) {
  const li = h('li', { class: 'tnode' });
  if (seen.has(r.id) || depth > 40) return li;
  seen.add(r.id);
  const chain = chainOf(r, tree.kids);
  const last = chain[chain.length - 1];
  const inChain = chain.some((c) => c.id === S.runId);
  // Forks of any run in the chain, by group.
  const forkKids = [];
  for (const c of chain) for (const k of tree.kids.get(c.id) || []) if (!chain.includes(k)) forkKids.push(k);
  const groups = new Map();
  for (const k of forkKids) {
    const g = k.group_id || '';
    if (!groups.has(g)) groups.set(g, []);
    groups.get(g).push(k);
  }
  const forkNote = r.parent_run_id && depth === 0 ? `fork of ${r.parent_run_id}${r.fork_step ? ' at call ' + r.fork_step : ''} (parent not in this list)` : null;
  const extra = forkKids.length ? h('span', { class: 'rforks' }, plural(forkKids.length, 'fork')) : null;
  if (chain.length > 1) {
    // One conversation entry: opens the latest turn, which holds them all.
    const key = 'chat:' + r.id;
    const open = S.treeOpen.get(key) === true;
    li.append(runButton(last, {
      selected: inChain, title: r.task || '(no task)', open: last.id, extra, chat: true,
      note: h('span', null, h('span', { class: 'rchip chat' }, 'conversation'), ` ${plural(chain.length, 'turn')}`, forkNote ? ' \u00B7 ' + forkNote : ''),
    }));
    li.append(h('button', { type: 'button', class: 'ttoggle', data: { tkey: key }, 'aria-expanded': open ? 'true' : 'false' },
      `${open ? '\u25BE' : '\u25B8'} ${open ? 'Hide' : 'Show'} the ${chain.length} turns`));
    if (open) {
      const ol = h('ol', { class: 'tturns' });
      chain.forEach((c, i) => ol.append(h('li', null, h('button', {
        type: 'button', class: 'turnitem' + (c.id === S.runId ? ' selected' : ''), data: { run: c.id }, title: c.task,
      }, h('span', { class: 'tn' }, `${i + 1}`), h('span', { class: 'tt' }, firstLine(c.task) || '(no message)'), h('span', { class: 'status ' + runStatus(c)[0] }, runStatus(c)[1])))));
      li.append(ol);
    }
  } else {
    li.append(runButton(r, { selected: r.id === S.runId, note: forkNote, extra, axisKeys: depth > 0 ? r._axisKeys : null, child: depth > 0 }));
  }
  for (const [gid, list] of groups) {
    const key = 'group:' + (gid || r.id);
    const hasSel = containsRun(list, S.runId, tree.kids);
    const open = S.treeOpen.has(key) ? S.treeOpen.get(key) : list.length <= OPEN_LIMIT || hasSel;
    const keys = variedKeys(list);
    for (const k of list) k._axisKeys = keys;
    const at = list[0].fork_step;
    const head = h('div', { class: 'tgroup' },
      h('button', { type: 'button', class: 'ttoggle', data: { tkey: key }, 'aria-expanded': open ? 'true' : 'false', title: gid ? 'Group ' + gid : null },
        `${open ? '\u25BE' : '\u25B8'} `, gid ? (S.groupLabels.get(gid) || 'group ') : 'forks ', gid && !S.groupLabels.get(gid) ? h('span', { class: 'gid' }, gid) : null,
        ` \u00B7 ${plural(list.length, 'run')}`, at ? ` \u00B7 at call ${at}` : '',
        !open && hasSel ? ' (selected run inside)' : ''),
      gid ? h('button', { type: 'button', class: 'gridbtn', data: { group: gid }, title: 'Show this group as a grid' }, 'Grid') : null);
    const sub = h('ol', { class: 'tkids', hidden: !open });
    if (open) for (const k of list) sub.append(renderNode(k, tree, depth + 1, seen));
    li.append(h('div', { class: 'tbranch' }, head, sub));
  }
  return li;
}

// queueRenderRuns asks for one redraw of the list soon, however many ask.
let runsQueued = false;
function queueRenderRuns() {
  if (runsQueued) return;
  runsQueued = true;
  setTimeout(() => { runsQueued = false; renderRuns(); }, 0);
}

// renderRuns draws the list of every run. While the list is hidden (Work,
// or the goal list shown instead) it only notes that it is out of date;
// it is drawn when shown (modes.js layout).
function renderRuns() {
  if (S.nav !== 'runs') return;
  if ($('#runs').hidden) { S.runsDirty = true; return; }
  S.runsDirty = false;
  const list = $('#runList');
  const box = $('#runsMsg');
  box.replaceChildren();
  $('#runCount').textContent = S.runsTotal > S.runs.length ? `${S.runs.length} of ${S.runsTotal}` : String(S.runs.length);
  if (!S.runs.length) {
    list.replaceChildren();
    box.append(h('div', { class: 'msgbox' }, h('b', null, 'No runs recorded yet. '), 'Start one with ', h('code', null, 'af run --task "..." --root <dir>'), ' and it appears here.'));
    if (!S.runId && !S.groupId) showMainEmpty('No runs yet', 'Runs appear here as soon as af run starts writing them.');
    return;
  }
  const tree = buildTree(S.runs);
  const frag = document.createDocumentFragment();
  const seen = new Set();
  for (const r of tree.roots) frag.append(renderNode(r, tree, 0, seen));
  list.replaceChildren(frag);
}
export { renderRuns };
S.renderRuns = renderRuns;

$('#runList').addEventListener('click', (e) => {
  const t = e.target.closest('.ttoggle');
  if (t) {
    const key = t.dataset.tkey;
    S.treeOpen.set(key, t.getAttribute('aria-expanded') !== 'true');
    renderRuns();
    const again = document.querySelector(`#runList .ttoggle${sel('data-tkey', key)}`);
    if (again) again.focus();
    return;
  }
  const g = e.target.closest('.gridbtn');
  if (g) { if (S.openGroup) S.openGroup(g.dataset.group); return; }
  const b = e.target.closest('.runitem, .turnitem');
  if (b) selectRun(b.dataset.run);
});

// ---------- the groups list ----------
let groupsSig = '';
export async function loadGroups() {
  if (S.nav !== 'groups') return;
  const list = $('#groupList');
  const box = $('#runsMsg');
  let data;
  try {
    data = await api('/api/groups');
  } catch (e) {
    groupsSig = '';
    list.replaceChildren();
    if (e.code === 'schema_too_old') box.replaceChildren(oldDatabaseBox(e.message, e.fix));
    else if (e.status) box.replaceChildren(h('div', { class: 'msgbox' }, h('b', null, 'Could not list groups. '), e.message));
    else setConn('Cannot reach af serve. Is it still running?');
    return;
  }
  const sig = JSON.stringify(data.groups) + '|' + S.groupId;
  if (sig === groupsSig) return;
  groupsSig = sig;
  box.replaceChildren();
  $('#runCount').textContent = String(data.groups.length);
  if (!data.groups.length) {
    list.replaceChildren();
    box.append(h('div', { class: 'msgbox' }, h('b', null, 'No fork groups yet. '),
      'A group is a set of runs forked from one call of a run. Start one with ', h('code', null, 'af fork --from <run> --at <call>'),
      S.write ? ', or with the Fork button on a call in the Timeline.' : '.'));
    return;
  }
  const byId = new Map(S.runs.map((r) => [r.id, r]));
  const frag = document.createDocumentFragment();
  for (const g of data.groups) {
    const parent = g.parent_run_id ? byId.get(g.parent_run_id) : null;
    const on = g.id === S.groupId;
    frag.append(h('li', null, h('button', {
      type: 'button', class: 'runitem' + (on ? ' selected' : ''), data: { group: g.id }, 'aria-current': on ? 'true' : null,
    },
    h('div', { class: 'rt' }, g.label || (parent ? firstLine(parent.task) : '') || 'group ' + g.id),
    h('div', { class: 'rm' }, h('span', { class: 'gid' }, g.id)),
    h('div', { class: 'rm' }, h('span', null, plural(g.runs, 'run')),
      g.parent_run_id ? h('span', null, `from ${g.parent_run_id}${g.fork_step ? ' at call ' + g.fork_step : ''}`) : null,
      h('span', null, when(g.created))))));
  }
  list.replaceChildren(frag);
}

$('#groupList').addEventListener('click', (e) => {
  const b = e.target.closest('.runitem');
  if (b && S.openGroup) S.openGroup(b.dataset.group);
});

export function setNav(nav) {
  S.nav = nav;
  for (const b of document.querySelectorAll('#navSeg button')) b.setAttribute('aria-pressed', b.dataset.nav === nav ? 'true' : 'false');
  $('#runList').hidden = nav !== 'runs';
  $('#groupList').hidden = nav !== 'groups';
  $('#runsMsg').replaceChildren();
  groupsSig = '';
  if (nav === 'runs') { S.runsSig = ''; loadRuns(); } else loadGroups();
}
$('#navSeg').addEventListener('click', (e) => {
  const b = e.target.closest('button[data-nav]');
  if (b && b.dataset.nav !== S.nav) setNav(b.dataset.nav);
});

// ---------- selecting and loading a run ----------
let loadSeq = 0;
// selectRun shows a run in the run view, keeping the tab on show.
// opts.replace rewrites the current history entry instead of adding one
// (for defaults that are not the person's move).
export async function selectRun(id, opts) {
  // A run is Inspect's subject: showing one is a move into Inspect, unless
  // opts.stay says it is Experiment's Compare loading its run A.
  if (!(opts && opts.stay)) {
    const moved = S.mode !== 'inspect' || !!S.newExp;
    S.newExp = null;
    S.mode = 'inspect';
    if (S.groupId) {
      S.groupId = null;
      S.expView = 'branches';
      showGroupPane(false); // lays the page out again
      if (S.nav === 'groups') loadGroups();
    } else if (moved && S.layout) S.layout();
  }
  // Compare's other run belongs to the comparison it was picked for: when
  // the selected run moves to B, the two swap; when it moves to a run
  // outside the comparison, B is dropped instead of being carried along.
  if (S.cmpB && S.runId && id !== S.runId) {
    S.cmpB = id === S.cmpB ? S.runId : null;
    S.dirty.add('compare');
  }
  if (id === S.runId && S.detail) { writeHash(opts); return; }
  S.runId = id;
  S.detail = null;
  S.ix = null;
  S.sel = null;
  S.collapsed = new Set();
  S.loadErr = null;
  writeHash(opts);
  if (S.renderModes) S.renderModes();
  const hadFocus = document.activeElement && document.activeElement.closest('#runList');
  renderRuns();
  if (hadFocus) {
    const b = document.querySelector(`#runList .selected${sel('data-run', id)}`) || document.querySelector('#runList .runitem.selected');
    if (b) b.focus({ preventScroll: true });
  }
  showMainEmpty('Loading run...', '');
  await loadRun(id, false);
}

async function loadRun(id, keep) {
  const seq = ++loadSeq;
  let d;
  try {
    d = await api(`/api/runs/${enc(id)}`);
  } catch (e) {
    if (seq !== loadSeq) return;
    if (!e.status) { setConn('Cannot reach af serve. Is it still running?'); schedulePoll(); return; }
    S.loadErr = e;
    showMainEmpty('Could not load this run', e.message);
    renderDetail();
    return;
  }
  if (seq !== loadSeq || id !== S.runId) return;
  setConn(null);
  S.detail = d;
  S.ix = buildIndex(d);
  if (S.sel && S.sel.kind === 'row' && !S.ix.rows.has(S.sel.id)) S.sel = null;
  renderRunHead();
  renderBanner();
  renderSignpost();
  if (!keep && S.renderModes) S.renderModes();
  for (const t of TABS) S.dirty.add(t.id);
  renderActiveTab(keep);
  // Row content is cached, so re-rendering the panel does not refetch it.
  const aside = $('#detail');
  const top = aside.scrollTop;
  renderDetail();
  if (keep) aside.scrollTop = top;
  $('#live').hidden = d.ended;
  schedulePoll();
}

// ---------- explicit moves ----------
// navigateRun opens a run on a named tab, optionally at one call, as a
// single move: one history entry, no comparison or agent highlight left
// over from before (unless the destination is Compare), and the call
// selected and scrolled into view once the run has loaded.
export async function navigateRun(id, dest) {
  const d = dest || {};
  const tab = d.tab || 'timeline';
  if (S.dropHighlights) S.dropHighlights();
  if (tab !== 'compare' && S.cmpB) { S.cmpB = null; S.dirty.add('compare'); }
  const loading = selectRun(id);
  switchTab(tab);
  await loading;
  if (d.call == null || S.runId !== id || !S.ix) return;
  if (S.collapsed.delete(d.call)) S.dirty.add('timeline');
  if (S.tab === 'timeline') renderActiveTab(true);
  if (S.ix.calls.has(d.call) || S.ix.stepRows.has(d.call)) select({ kind: 'call', step: d.call }, { focus: true });
  const head = document.querySelector(`#view-${S.tab} .tl-callhead${sel('data-step', String(d.call))}, #view-${S.tab} .cx-col${sel('data-step', String(d.call))}`);
  if (head) head.scrollIntoView({ block: 'center', inline: 'nearest' });
}

S.navigateRun = navigateRun;

// applyHash makes the page match its address: on back and forward, and
// when a link or window.af sets the address. It replaces history entries,
// never adds them. The mode comes first (see readHash); in Inspect a
// missing tab means the Timeline.
export function applyHash() {
  const { mode, goal, run, tab, group, fork, params } = readHash();
  if (params.has('t') || params.has('c')) return; // core.js handles keys
  applyingAddress(() => {
    if (fork) {
      // A new experiment being set up: its form opens again.
      if (S.openNewExp) S.openNewExp(run, fork);
      return;
    }
    if (S.newExp) { S.newExp = null; if (S.layout) S.layout(); }
    if (mode === 'work') {
      if (S.readWork && goal) S.readWork(goal, params);
      if (S.goWork) S.goWork(goal);
      return;
    }
    if (group) {
      if (tab === 'compare') {
        // Experiment's Compare face: run A loaded, B from the address.
        if (group !== S.groupId && S.openGroup) S.openGroup(group);
        S.expView = 'compare';
        if (S.layout) S.layout();
        if (run && (run !== S.runId || (!S.detail && !S.loadErr))) selectRun(run, { stay: true });
        for (const t of TABS) if (t.fromHash) t.fromHash(params);
        if (S.tab !== 'compare') switchTab('compare');
        else renderActiveTab(true);
        if (S.renderExpHead) S.renderExpHead();
        return;
      }
      // The branches face. The run in a group's address is the base or the
      // run last on show; it is loaded when the group is left.
      if (run && run !== S.runId) { S.runId = run; S.detail = null; S.ix = null; S.sel = null; }
      const was = S.expView;
      S.expView = 'branches';
      if (group !== S.groupId && S.openGroup) S.openGroup(group);
      else if (was === 'compare' && S.layout) S.layout();
      return;
    }
    if (run && (run !== S.runId || (!S.detail && !S.loadErr))) selectRun(run);
    else if (S.groupId && S.closeGroup) S.closeGroup();
    for (const t of TABS) if (t.fromHash) t.fromHash(params);
    const want = tab && TABS.some((t) => t.id === tab) ? tab : 'timeline';
    if (want !== S.tab) switchTab(want);
    else renderActiveTab(true);
  });
}
// app.js listens for hashchange with applyHash once the page has started.

// ---------- live polling ----------
let pollTimer = 0;
function schedulePoll() {
  clearTimeout(pollTimer);
  if (S.runId && (!S.detail || !S.detail.ended)) pollTimer = setTimeout(poll, 2000);
}
async function poll() {
  const id = S.runId;
  if (!id) return;
  try {
    const v = await api(`/api/runs/${enc(id)}/version`);
    setConn(null);
    if (id !== S.runId) return;
    if (!S.detail || v.version !== S.detail.version) {
      await loadRun(id, true);
      return;
    }
  } catch (e) {
    if (!e.status) setConn('Cannot reach af serve. Is it still running?');
  }
  schedulePoll();
}
