// Shared state, fetching, formatting and DOM helpers for the af viewer.
//
// Everything the page shows comes from model output and file contents, so it
// is untrusted: it is only ever placed with textContent or text nodes (see h()),
// never parsed as HTML. The Content-Security-Policy enforces this as well
// (Trusted Types with no policy).

// ---------- DOM helpers ----------
export const $ = (sel, root = document) => root.querySelector(sel);

// h builds an element. Strings among the children become text nodes.
export function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'text') el.textContent = v;
      else if (k === 'data') for (const [dk, dv] of Object.entries(v)) el.dataset[dk] = String(dv);
      else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
      else el.setAttribute(k, v === true ? '' : String(v));
    }
  }
  for (const kid of kids.flat(Infinity)) {
    if (kid == null || kid === false) continue;
    el.append(kid instanceof Node ? kid : document.createTextNode(String(kid)));
  }
  return el;
}

// put appends children like h() does: nulls are skipped, arrays flattened.
export function put(el, ...kids) {
  for (const kid of kids.flat(Infinity)) {
    if (kid == null || kid === false) continue;
    el.append(kid instanceof Node ? kid : document.createTextNode(String(kid)));
  }
  return el;
}

// ---------- formatting ----------
const nf = new Intl.NumberFormat('en');
export const num = (n) => (n == null ? '-' : nf.format(n));
export function tok(n) {
  if (n == null) return '-';
  if (n < 1000) return String(n);
  if (n < 10000) return (n / 1000).toFixed(1).replace(/\.0$/, '') + 'k';
  if (n < 1e6) return Math.round(n / 1000) + 'k';
  return (n / 1e6).toFixed(1) + 'M';
}
export function dur(ms) {
  if (ms == null || !isFinite(ms) || ms < 0) return '-';
  if (ms < 1000) return ms + ' ms';
  const s = ms / 1000;
  if (s < 60) return s.toFixed(s < 10 ? 1 : 0) + ' s';
  const m = Math.floor(s / 60);
  if (m < 60) return m + 'm ' + Math.round(s - m * 60) + 's';
  return Math.floor(m / 60) + 'h ' + (m % 60) + 'm';
}
export function when(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d)) return iso;
  return d.toLocaleString(undefined, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
}
export function whenFull(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  return isNaN(d) ? iso : d.toLocaleString();
}
export const firstLine = (s) => {
  for (const line of String(s || '').split('\n')) {
    const t = line.trim();
    if (t) return t;
  }
  return '';
};
export const clipText = (s, n) => (s.length > n ? s.slice(0, n - 1) + '\u2026' : s);
export const enc = encodeURIComponent;
export const sel = (attr, v) => `[${attr}="${CSS.escape(v)}"]`;

// ---------- the viewer's token ----------
// af serve prints the address with a per-process token in the fragment
// (#t=...); the fragment never reaches the server or its logs. The token is
// read once, kept for this tab in sessionStorage (so a reload works), and
// removed from the address bar. Every /api/ request sends it back in a
// header. The address af serve OPENS carries a one-shot code instead
// (#c=...), because a browser's command line is visible to other users: the
// page removes it from the address bar and trades it, once, for the token
// (POST /api/session/claim, the only route that returns the token). A page
// opened with neither cannot read anything and says to use the printed
// address.
const TOKEN_KEY = 'af-token';
const TOKEN_HEADER = 'X-AF-Token';

function storage() {
  try { return window.sessionStorage; } catch (e) { return null; }
}

// takeToken moves a #t= token from the address bar into sessionStorage. It
// reports whether there was one.
function takeToken() {
  const p = new URLSearchParams(location.hash.slice(1));
  const t = p.get('t');
  if (t === null) return false;
  p.delete('t');
  if (/^[0-9a-f]{64}$/.test(t)) {
    const st = storage();
    if (st) st.setItem(TOKEN_KEY, t);
    memToken = t;
  }
  const rest = p.toString();
  history.replaceState(history.state, '', location.pathname + location.search + (rest ? '#' + rest : ''));
  return true;
}

// takeCode removes a #c= claim code from the address bar and returns it
// ('' when malformed, null when there is none).
function takeCode() {
  const p = new URLSearchParams(location.hash.slice(1));
  const c = p.get('c');
  if (c === null) return null;
  p.delete('c');
  const rest = p.toString();
  history.replaceState(history.state, '', location.pathname + location.search + (rest ? '#' + rest : ''));
  return /^[0-9a-f]{32}$/.test(c) ? c : '';
}

// claim trades a code for the token. It reports success; on failure
// claimError says why, in the server's words when it gave some.
let claimError = null;
async function claim(code) {
  if (!code) { claimError = 'The one-time address is malformed.'; return false; }
  try {
    const res = await fetch('/api/session/claim', {
      method: 'POST', cache: 'no-store', credentials: 'same-origin',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json' }, body: JSON.stringify({ code }),
    });
    let body = null;
    try { body = await res.json(); } catch (e) { /* not JSON */ }
    if (res.ok && body && typeof body.token === 'string' && /^[0-9a-f]{64}$/.test(body.token)) {
      const st = storage();
      if (st) st.setItem(TOKEN_KEY, body.token);
      memToken = body.token;
      claimError = null;
      return true;
    }
    claimError = (body && typeof body.error === 'string' && body.error) || `The viewer refused the one-time address (HTTP ${res.status}).`;
  } catch (e) {
    claimError = 'Could not reach af serve to use the one-time address.';
  }
  return false;
}

let memToken = null; // when sessionStorage is unavailable
takeToken();
const firstCode = takeCode();
// tokenReady settles once a #c= code (if any) has been traded; start the
// page after it.
export const tokenReady = firstCode === null ? Promise.resolve(true) : claim(firstCode);
// Pasting a freshly printed address into this tab (after af serve was
// restarted) only changes the fragment: take the new token and start over.
// This listener runs before the page's own, which is added later.
window.addEventListener('hashchange', (ev) => {
  if (takeToken()) { ev.stopImmediatePropagation(); location.reload(); return; }
  const c = takeCode();
  if (c === null) return;
  ev.stopImmediatePropagation();
  claim(c).then((ok) => { if (ok) location.reload(); else showNoToken('claim'); });
});

function token() {
  const st = storage();
  return (st && st.getItem(TOKEN_KEY)) || memToken;
}

// hasToken reports whether this tab has a token at all.
export function hasToken() { return !!token(); }

const capital = (t) => t.charAt(0).toUpperCase() + t.slice(1);

// claimFailed reports whether this tab was opened with a one-time address
// that could not be used.
export const claimFailed = () => claimError !== null;

// showNoToken replaces the page with a plain explanation. It is shown when
// the tab has no token (why: false), the server refused the one it has
// (true: af serve was restarted, so the token changed), or the one-time
// address could not be used ('claim').
export function showNoToken(why) {
  if (document.getElementById('noToken')) return;
  const st = storage();
  if (why !== 'claim' && st) st.removeItem(TOKEN_KEY);
  if (why !== 'claim') memToken = null;
  const box = h('main', { id: 'noToken', class: 'no-token', role: 'alert' },
    h('h1', {}, 'Open the address af serve printed'),
    h('p', {}, why === 'claim'
      ? 'The address the browser opened works once, for one minute, and could not be used. ' + capital(claimError || 'it was refused.')
      : why
        ? 'The viewer refused this tab\'s key, most likely because af serve was restarted.'
        : 'This page was opened without its key, so it cannot show anything.'),
    h('p', {}, 'When af serve starts it prints an address ending in #t= followed by a long key. '
      + 'Copy that whole address from the terminal into this tab. The key stays with this tab and is removed from the address bar.'),
    h('p', { class: 'dim' }, 'The key is what stops other programs and other people on this computer from reading your runs. Do not share it.'));
  document.body.replaceChildren(box);
}

// ---------- fetching ----------
async function parse(res) {
  let body = null;
  try { body = await res.json(); } catch (e) { /* not JSON */ }
  if (res.status === 401 && body && body.code === 'no_token') showNoToken(true);
  if (!res.ok) {
    const err = new Error((body && body.error) || `HTTP ${res.status}`);
    err.status = res.status;
    err.code = body && body.code;
    err.fix = body && body.fix;
    err.limits = body && body.limits; // what is left, on a start refused by a limit
    err.next_extension_usd = body && body.next_extension_usd; // with code budget_reached
    err.flag = body && body.flag;
    err.field = body && body.field; // the setting a refused settings change names
    throw err;
  }
  return body;
}

// api GETs a JSON endpoint. A failed request throws an Error with .status
// (unset when the server could not be reached) and .code.
function stopped() {
  if (token() && !document.getElementById('noToken')) return;
  const err = new Error('the viewer has no key: open the address af serve printed');
  err.code = 'no_token';
  throw err;
}

export async function api(path, extra) {
  stopped();
  return parse(await fetch(path, { headers: { ...(extra || {}), Accept: 'application/json', [TOKEN_HEADER]: token() || '' }, cache: 'no-store' }));
}

// session fetches, once, whether the server accepts changes (write) and
// whether it runs in setup mode. It never carries the token.
let sessionP = null;
export function session() {
  if (!sessionP) sessionP = api('/api/session').catch((e) => { sessionP = null; throw e; });
  return sessionP;
}

// apiSend makes a non-GET request with a JSON body. The server refuses it
// unless it was started with --write; the browser adds the Origin header the
// server also checks. extra adds request headers (window.af uses it to say a
// start comes from an agent); it cannot replace the key.
export async function apiSend(method, path, body, extra) {
  stopped();
  const s = await session();
  if (!s.write) throw new Error('the viewer is read-only: start af serve with --write to make changes');
  const headers = { ...(extra || {}), Accept: 'application/json', [TOKEN_HEADER]: token() || '' };
  const init = { method, headers, cache: 'no-store', credentials: 'same-origin' };
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  return parse(await fetch(path, init));
}

// ---------- activity types and labels ----------
export const TYPES = [
  ['task', 'Task'], ['thinking', 'Thinking'], ['text', 'Assistant text'], ['call', 'Tool call'],
  ['result', 'Tool result'], ['error', 'Error'], ['injected', 'Harness message'],
];
export const TYPE_LABEL = Object.fromEntries(TYPES);
TYPE_LABEL.other = 'Other';
export const CHIP = { task: 'task', thinking: 'think', text: 'text', call: 'call', result: 'result', error: 'error', injected: 'harness', other: 'other' };
export const STATES = [['full', 'Sent full'], ['masked', 'Masked'], ['summary', 'Summary'],
  ['overhead', 'Overhead: system prompt and tool definitions (estimated)'],
  ['gap', 'Unexplained: reported input that no row or overhead estimate accounts for']];

export function typeOf(row) {
  if (row.kind === 'tool_use') return 'call';
  if (row.kind === 'tool_result') return row.is_error ? 'error' : 'result';
  if (row.kind === 'thinking') return 'thinking';
  if (row.role === 'user') return row.step === 0 ? 'task' : 'injected';
  if (row.kind === 'text') return 'text';
  return 'other';
}

const MAIN_ARGS = ['pattern', 'query', 'path', 'file', 'filename', 'url', 'command', 'name', 'dir'];
export function argSummary(args) {
  if (!args) return '';
  let o;
  try { o = JSON.parse(args); } catch (e) { return firstLine(args); }
  if (!o || typeof o !== 'object') return String(o);
  const keys = Object.keys(o);
  const main = MAIN_ARGS.find((k) => typeof o[k] === 'string') || keys.find((k) => typeof o[k] === 'string');
  const parts = [];
  if (main) parts.push(o[main]);
  for (const k of keys) {
    if (k === main) continue;
    const v = o[k];
    if (v == null || typeof v === 'object') continue;
    parts.push(`${k}=${v}`);
  }
  return parts.join(' ');
}

export function rowLabel(row) {
  const t = typeOf(row);
  if (t === 'call') {
    const a = argSummary(row.args) || firstLine(row.preview.slice((row.tool || '').length));
    return clipText(`${row.tool || 'tool'} ${a}`.trim(), 160);
  }
  if (t === 'result' || t === 'error') {
    const l = firstLine(row.preview);
    return clipText(`${row.tool || 'result'}: ${l || '(empty)'}`, 160);
  }
  return clipText(firstLine(row.preview) || '(empty)', 160);
}

export function runStatus(r) {
  if (!r.ended) return ['running', 'running'];
  if (r.terminal_reason === 'completed' && !r.error) return ['ok', 'completed'];
  // A step-mode fork makes one call and stops: that is its normal end.
  if (r.terminal_reason === 'step_complete' && !r.error) return ['ok', 'step complete'];
  return ['fail', r.terminal_reason || 'failed'];
}

// ---------- state ----------
export const S = {
  // The mode the page is in and its subject (see modes.js): 'work' (a
  // goal: chat, brief, board, answer), 'inspect' (one run: runId) or
  // 'experiment' (one fork group: groupId). goal is the key of the goal
  // Work shows ("session:<id>", "chat:<first turn>", "run:<first start>",
  // or "new" for a new conversation); in Inspect and Experiment it is the
  // goal of the run or group on show, once known.
  mode: 'work', goal: null,
  // expView is Experiment's face: 'branches' (the grid) or 'compare'.
  expView: 'branches',
  // newExp is a new experiment being set up ({ run, step }): Experiment's
  // subject before it has a group, with the fork form in its workspace.
  newExp: null,
  goals: null, // the goal list (GET /api/goals), null until loaded
  runs: [], runsSig: '', runsTotal: 0,
  runId: null, detail: null, ix: null, loadErr: null,
  tab: 'timeline',
  sel: null, // {kind:'row', id} or {kind:'call', step}
  collapsed: new Set(),
  compact: false,
  cxColour: 'state', cxSize: 'sent',
  rowCache: new Map(),
  dirty: new Set(),
  // Fork groups and write mode.
  groupId: null, // the group shown as a grid instead of the run view
  nav: 'runs', // the left list: 'runs' or 'groups'
  treeOpen: new Map(), // run-tree node key -> open (explicit toggles only)
  groupLabels: new Map(), // group id -> label, for the run tree
  write: false,
  job: null, // the launcher's current or last job (write mode)
  afterSelection: null, // set by agent.js: re-applies its highlights after a render
  // Compare: the run shown beside the selected one (B), or null. Cleared
  // when the selected run changes to one outside the comparison.
  cmpB: null,
  // Runs loaded besides the selected one (Compare's B), by id, as
  // {detail, ix}: the detail panel can show a row of either side.
  extraRuns: new Map(),
  // Optional hook another module may set: drops highlights the agent put
  // on screen. Explicit moves such as "Forked from" call it so old marks do
  // not reappear on the run they land on.
  dropHighlights: null,
};

// ---------- tab registry ----------
// A tab is { id, label, render(view, keep), toolbar(tb), legend() -> nodes }
// plus optional hooks:
//   onClick(e)   a click inside the views area while this tab is shown
//   onKey(e)     a keydown while this tab is shown and a run is loaded
//   relayout     true to re-render when the window is resized
//   hashParams() [[key, value], ...] kept in the URL while this tab is shown
//   fromHash(p)  read those back from a URLSearchParams (on load and on
//                hash changes)
// Tab modules call registerTab at load; js/tabs.js imports them in order.
export const TABS = [];
export function registerTab(tab) {
  if (TABS.some((t) => t.id === tab.id)) throw new Error('tab registered twice: ' + tab.id);
  TABS.push(tab);
}
export const tabById = (id) => TABS.find((t) => t.id === id) || TABS[0];

// ---------- URL hash ----------
// readHash reads the address. mode is 'work', 'inspect' or 'experiment':
// as written, else from what the address names (a group: Experiment; a
// run or a tab: Inspect, as every address before the modes was), else
// Work.
export const MODES = ['work', 'inspect', 'experiment'];
export function readHash() {
  const p = new URLSearchParams(location.hash.slice(1));
  const run = p.get('run'), tab = p.get('tab'), group = p.get('group');
  let mode = p.get('mode');
  if (!MODES.includes(mode)) mode = group ? 'experiment' : run || tab ? 'inspect' : 'work';
  const fork = Number(p.get('fork')) || null;
  if (mode === 'experiment' && !group && !(run && fork)) mode = run ? 'inspect' : 'work';
  return { mode, goal: p.get('goal'), run, tab, group, fork: mode === 'experiment' && !group ? fork : null, params: p };
}
// Browser history: a move between a run, a group, a session, a
// conversation or a tab changes the address, and writeHash records it as a
// new history entry, so back and forward step through the moves. Small
// changes (selecting a call or row, hover, density) are not in the address,
// so they never add entries. Several writes in one task (for example "open
// this run on the Timeline tab") make one entry. While the page is applying
// an address (back, forward, a pasted link, the first load) it only
// rewrites the current entry. The token and claim fragments (#t=, #c=) are
// removed before anything here runs and are never written back.
let applyingHash = 0;
let pushedThisTask = false;
let booting = true;

// applyingAddress runs fn while the page follows the address it was given
// (back, forward, a link): writeHash then replaces instead of pushing.
export function applyingAddress(fn) {
  applyingHash++;
  try { return fn(); } finally { applyingHash--; }
}
// bootDone ends the first load, during which every write replaces.
export function bootDone() { booting = false; }
setTimeout(bootDone, 5000); // in case the first list load never finishes

const sameParams = (a, b) => {
  const norm = (h) => [...new URLSearchParams(h.replace(/^#/, ''))].map(([k, v]) => k + '=' + v).sort().join('&');
  return norm(a) === norm(b);
};

export function hashFor() {
  const p = new URLSearchParams();
  const mode = S.groupId || S.newExp ? 'experiment' : S.mode === 'work' ? 'work' : 'inspect';
  p.set('mode', mode);
  if (mode === 'work') {
    if (S.goal) p.set('goal', S.goal);
    // The session's tab, selection and filter (workstate.js).
    if (S.workParams) for (const [k, v] of S.workParams()) p.set(k, v);
    return '#' + p.toString();
  }
  if (S.runId) p.set('run', S.runId);
  if (S.newExp && !S.groupId) {
    p.set('fork', String(S.newExp.step));
  } else if (S.groupId) {
    p.set('group', S.groupId);
    // Experiment's Compare face: the run in the address is A.
    if (S.expView === 'compare') {
      p.set('tab', 'compare');
      if (S.cmpB) p.set('b', S.cmpB);
    }
  } else {
    if (S.tab !== 'timeline') p.set('tab', S.tab);
    const t = tabById(S.tab);
    if (t && t.hashParams) for (const [k, v] of t.hashParams()) if (v != null && v !== '') p.set(k, v);
  }
  return '#' + p.toString();
}

// writeHash puts the view in the address. opts.replace rewrites the
// current history entry instead of adding one.
export function writeHash(opts) {
  const s = hashFor();
  if (location.hash === s || (location.hash === '' && s === '#')) return;
  const url = s === '#' ? location.pathname + location.search : s;
  const replace = (opts && opts.replace) || applyingHash > 0 || booting || pushedThisTask || sameParams(location.hash, s);
  if (replace) { history.replaceState(null, '', url); return; }
  history.pushState(null, '', url);
  pushedThisTask = true;
  setTimeout(() => { pushedThisTask = false; }, 0);
}

// ---------- index over a run ----------
export function buildIndex(d) {
  const rows = new Map();
  const resultByCall = new Map();
  const stepRows = new Map();
  for (const r of d.rows) {
    rows.set(r.id, r);
    if (r.kind === 'tool_result' && r.call_id) resultByCall.set(r.call_id, r);
    if (!stepRows.has(r.step)) stepRows.set(r.step, []);
    stepRows.get(r.step).push(r);
  }
  const sentIn = new Map();
  const calls = new Map();
  for (const c of d.calls) {
    calls.set(c.step, c);
    for (const it of c.view) {
      if (!sentIn.has(it.row)) sentIn.set(it.row, []);
      sentIn.get(it.row).push({ step: c.step, state: it.state, tokens: it.tokens });
    }
  }
  const steps = new Set(d.calls.map((c) => c.step));
  for (const s of stepRows.keys()) if (s > 0) steps.add(s);
  // Aux calls (a policy's own model calls) by the request they served.
  const aux = new Map();
  for (const a of d.aux_calls || []) {
    if (!aux.has(a.step)) aux.set(a.step, []);
    aux.get(a.step).push(a);
  }
  return { rows, resultByCall, stepRows, sentIn, calls, aux, steps: [...steps].sort((a, b) => a - b) };
}

// auxTotals sums a list of aux calls; in/out are null when none reported.
export function auxTotals(list) {
  let inT = 0, outT = 0, rep = 0, errs = 0, ms = 0;
  for (const a of list || []) {
    if (a.input_tokens != null) { inT += a.input_tokens; rep++; }
    if (a.output_tokens != null) outT += a.output_tokens;
    if (a.error) errs++;
    ms += a.duration_ms;
  }
  return { n: (list || []).length, inT: rep ? inT : null, outT: rep ? outT : null, errs, ms };
}

// ---------- token estimates ----------
// callTokens explains one call's input: rows sent (estimated), overhead
// (system prompt and tool definitions, estimated; null when the run is too
// old to have it measured), what the provider reported, and the unexplained
// rest. factor is the calibration (reported / estimated) to apply to calls
// without reported usage: the call's own, else the run's latest.
export function callTokens(c, runCal) {
  const sent = c.view.reduce((a, it) => a + it.tokens, 0);
  const overhead = c.est_overhead_tokens > 0 ? c.est_overhead_tokens : null;
  const est = sent + (overhead || 0);
  const reported = c.input_tokens;
  const gap = reported != null ? reported - est : null;
  const factor = c.calibration != null ? c.calibration : runCal ? runCal.factor : null;
  const calibrated = reported == null && factor != null && overhead != null ? Math.round(est * factor) : null;
  return { sent, overhead, est, reported, gap, factor, calibrated };
}
export const fmtFactor = (f) => (f == null ? '-' : '\u00D7' + f.toFixed(2));

// ---------- axis values ----------
// fmtAxis renders a fork axis value like af group does.
export function fmtAxis(v) {
  if (v == null || v === '') return '-';
  if (v === true) return 'yes';
  if (v === false) return 'no';
  if (typeof v === 'number') return String(Math.round(v * 10000) / 10000);
  if (typeof v === 'string') return v;
  return JSON.stringify(v);
}
export const AXIS_LABEL = {
  policy: 'policy', model: 'model', base_url: 'endpoint', temperature: 'temperature', target_tokens: 'target',
  context_window: 'window', mode: 'mode', repeat: 'repeat', control: 'control', dropped_thinking_rows: 'thinking dropped',
};
export const axisLabel = (k) => AXIS_LABEL[k] || k;

// editLabel names what a fork's context edit did to a row: "inserted by
// the edit" for a row it added, "edited: replaced, truncated" and so on for
// a copied row it changed; "" for a row it did not touch.
export function editLabel(row) {
  if (!row || !row.edit) return '';
  const marks = row.edit.split(',').map((m) => m.trim()).filter(Boolean);
  if (marks.includes('inserted')) return 'inserted by the edit';
  return 'edited: ' + marks.join(', ');
}
export const EDIT_TITLE = 'A context edit changed or added this row before the fork\'s first call; the parent\'s row is unchanged';

// ---------- board runs ----------
// boardTask reads, from a board agent's task text, which part of the
// session the run is for: a worker's own task ("YOUR TASK (T2): title",
// as the board writes it), a planner's wake, or its closing turn. null for anything else, or
// when the list clipped the text before that line.
export function boardTask(text) {
  const t = String(text || '');
  const m = /^YOUR TASK \(([^)\n]{1,40})\): *(.*)$/m.exec(t);
  if (m) return { kind: 'task', id: m[1], title: m[2].trim() };
  const w = /^This is wake (\d+) /m.exec(t);
  if (w) return { kind: 'wake', wake: Number(w[1]) };
  if (/^This is the CLOSING TURN /m.test(t)) return { kind: 'closing' };
  return null;
}

// ownTaskText is the line that tells one board agent's run from another:
// "T2: Find the port" for a worker, "planner, wake 2" for a planner.
// '' when it cannot be told.
export function ownTaskText(bt) {
  if (!bt) return '';
  if (bt.kind === 'task') return `${bt.id}: ${bt.title || '(untitled task)'}`;
  if (bt.kind === 'wake') return `planner, wake ${bt.wake}`;
  if (bt.kind === 'closing') return 'planner, closing report';
  return '';
}

// teamGoal is the goal line of a board agent's task text ("GOAL OF THE
// TEAM:" for a worker, "GOAL:" for a planner), '' when there is none.
export function teamGoal(text) {
  const m = /^GOAL(?: OF THE TEAM)?:\s*\n([^\n]*)/m.exec(String(text || ''));
  return m ? m[1].trim() : '';
}

// sessionInfo loads what the viewer needs about a board session to place
// one of its runs: per run, the agent, its own task (or planner wake) and
// the order it started in; the number of runs; and whether the session has
// ended. Ended sessions are fetched once; running ones at most every 5 s.
const sessionCache = new Map(); // id -> {at, info, p}
export function sessionInfoCached(id) {
  const c = sessionCache.get(id);
  return c ? c.info : null;
}
export function sessionInfo(id) {
  const c = sessionCache.get(id);
  if (c && c.p) return c.p;
  if (c && c.info && (c.info.ended || Date.now() - c.at < 5000)) return Promise.resolve(c.info);
  if (c && !c.info && Date.now() - c.at < 30000) return Promise.reject(new Error('the session could not be loaded'));
  const entry = c || { at: 0, info: null, p: null };
  sessionCache.set(id, entry);
  entry.p = api(`/api/board/sessions/${enc(id)}`).then((d) => {
    const titles = new Map((d.tasks || []).map((t) => [t.id, t.title]));
    const byRun = new Map();
    let n = 0;
    for (const e of d.events || []) {
      if (e.type !== 'run_started' || !e.run || byRun.has(e.run)) continue;
      const data = e.data || {};
      n++;
      const x = { agent: e.agent || '', role: data.role || '', index: n };
      if (data.task_id) { x.taskId = data.task_id; x.title = titles.get(data.task_id) || ''; }
      if (data.wake) x.wake = data.wake;
      if (data.closing) x.closing = true; // the planner's closing turn
      x.own = x.taskId ? `${x.taskId}: ${x.title || '(untitled task)'}` : x.wake ? `planner, wake ${x.wake}` : x.closing ? 'planner, closing report' : x.role;
      byRun.set(e.run, x);
    }
    // detail is the session as the server sent it (tasks, findings, runs,
    // events), for the navigator.
    const info = { id, goal: d.session ? d.session.goal : '', ended: !!d.ended, runs: (d.runs || []).length || n, byRun, detail: d };
    entry.info = info;
    entry.at = Date.now();
    entry.p = null;
    return info;
  }, (e) => { entry.p = null; entry.at = Date.now(); throw e; });
  return entry.p;
}

// ---------- connection status ----------
export function setConn(msg) {
  const el = $('#conn');
  el.hidden = !msg;
  el.textContent = msg || '';
}

// The work budget of a session (work_budget in its payload): the model calls
// the workers and the reviewer may make for the goal, where they went, and
// the planner's own, which are not counted. '' when there is none to say.
export const WORK_TITLE = 'Work calls are the model calls of the workers and the reviewer. The planner gives each task a share; a task gives back what it does not use. The planner\'s own calls are not counted.';
export function workText(w) {
  if (!w || !w.total) return '';
  return `work calls: ${w.spent} spent${w.reserved ? `, ${w.reserved} reserved` : ''}, ${w.free} free of ${w.total}; planner: ${w.planner_calls || 0}` +
    (w.closing_calls ? ` and ${w.closing_calls} closing` : '');
}

// usdText writes dollars; costText is the estimated cost of a run or a
// session payload, with a note in the title when a model has no price.
export const usdText = (n) => (n > 0 && n < 0.01 ? 'less than $0.01' : '$' + Number(n || 0).toFixed(2));
export function costText(x) {
  if (!x) return '';
  const about = (n) => (n > 0 && n < 0.01 ? '' : 'about ') + usdText(n);
  if (typeof x.estimated_cost_usd === 'number') return `cost: ${about(x.estimated_cost_usd)}`;
  return x.cost_at_fallback_rate ? `cost: ${about(x.cost_usd_at_fallback_rate)}, no price set` : '';
}
export const costTitle = (x) => 'Estimated from the recorded tokens at the prices in Settings' + (x && x.price_note ? `; ${x.price_note}` : '');

// shareText is what a task was given and used, and what it is confined to.
export const SHARE_TITLE = 'The model calls its worker made, of the most the planner gave it, and the folder or file it is confined to';
export function shareText(t) {
  return [t.calls_allocated ? `used ${t.calls_used || 0} of ${t.calls_allocated} calls` : '', t.scope ? `only in ${t.scope}` : ''].filter(Boolean).join(', ');
}
