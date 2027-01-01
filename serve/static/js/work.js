// Work mode, three columns:
//
//   Chat       far left: the conversation with the chat agent (chat.js,
//              mounted here), not tied to the session on show. A session
//              the chat creates shows in it as a card that selects it.
//   Sessions   every board session, newest first: its state, goal line,
//              decisions waiting and where it was copied from.
//   The panel  the selected session in tabs (worktabs.js): Summary,
//              Activity, Board and Event log. This file draws what is the
//              session's own: its head, and in Summary the answer or its
//              goals, Session settings (a form while it is a draft, with Run),
//              Websites, Commands, Who is doing what, Give a direction and
//              Brief, as sections that open and close. Which are open is
//              remembered per section and per state of a session (draft,
//              running, ended). A draft that starts empty has no tabs.
//
// "Look inside" on a task, an agent or the answer moves to Inspect at that
// run: its calls, context and cost. Everything shown is model output or task
// text: placed with textContent (h()), the answer and replies through md.js,
// which builds nodes from text and never parses HTML.
import { $, h, S, api, apiSend, enc, whenFull, when, dur, firstLine, clipText, workText, costText, costTitle, usdText } from './core.js';
import { goalByKey, goInspect, goWork, outcomeWords, outcomeClass, endingWords, loadGoals, renderModeBar } from './modes.js';
import { mountChat, unmountChat, chatInfo } from './chat.js';
import { briefView, directionsView, criteriaView, stopControls, parkView } from './board.js';
import { mdNodes } from './md.js';
import { webText, webView, lookupWords, checkWords, updateLine, updatesView } from './web.js';
import { commandsText, commandsView } from './box.js';
import { limitMessage, adviceNote, refusedButton } from './write.js';
import { V, go, openAsk } from './workstate.js';
import { drawSession, tick } from './worktabs.js';
import { swap } from './ui.js';
import { HOST } from './asks.js';

const store = {
  get(k, d) { try { const v = window.localStorage.getItem('af.work.' + k); return v ? JSON.parse(v) : d; } catch (e) { return d; } },
  set(k, v) { try { window.localStorage.setItem('af.work.' + k, JSON.stringify(v)); } catch (e) { /* storage off */ } },
};

const W = {
  key: null, // the goal drawn
  sess: null, sessVer: '', sessAt: 0,
  conv: null, convFor: '', convAt: 0,
  answers: new Map(), // run id -> its final text, for ended runs
  err: null,
  busy: false,
  open: new Set(), // expanded pieces: 'gans:1', 'report:1', 'start:<run>'
  // The columns folded to rails: the person's choice, kept; until then the
  // sessions column starts as a rail on a narrow window.
  fold: store.get('fold', {}),
  // Open sections by "<state>:<section>", the person's choices.
  secs: store.get('secs', {}),
  // The settings of the session on show: the server's answer, the values
  // being edited, and saving and running state.
  set: null,
  hosted: false,
  chatKey: undefined, // the goal key the chat was last pointed at
  goalSt: new Map(), // goal number -> {arm, busy, err}: Run and Remove
  add: null, // the add-a-goal form: {sid, open, text, sending, err, field}
};

const plural = (n, one, many) => `${n} ${n === 1 ? one : many || one + 's'}`;
const clock = (iso) => { const d = new Date(iso); return isNaN(d) ? '' : d.toLocaleTimeString(); };
const hhmm = (iso) => { const d = new Date(iso); return isNaN(d) ? '' : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }); };
const since = (iso) => (iso ? dur(Math.max(0, Date.now() - new Date(iso).getTime())) : '');

// ---------- sessions: state ----------
// A draft is a session the chat created that has not been run yet.
// The session's own record decides when it is at hand (the goals list may
// lag a Run by a moment).
export const isDraft = (g, d) => (d && d.session ? !!(d.session.state === 'draft' || d.session.status === 'draft' || d.session.draft)
  : !!(g && (g.draft || g.status === 'draft' || g.state === 'draft')));

// ---------- what waits for the person ----------
// GET /api/board/waiting says, over every running session, how many
// decisions wait for the person and which sessions are parked waiting for
// them. It is asked every few seconds from any mode (the mode bar and the
// tab title show the count). On a server without the route the count falls
// back to the goals list's.
const WAIT = { data: null, missing: false, sig: '', busy: false, updated: new Map() };
export async function pollWaiting() {
  if (WAIT.missing || WAIT.busy || document.hidden) return;
  WAIT.busy = true;
  try {
    const res = await api('/api/board/waiting');
    const by = new Map((res.sessions || []).map((x) => [x.id, x]));
    const sig = JSON.stringify(res);
    WAIT.updated = new Map((res.updated || []).map((x) => [x.id, x.requests || []]));
    WAIT.data = { total: res.total || 0, sessions: res.sessions || [], by };
    if (sig !== WAIT.sig) { WAIT.sig = sig; renderWaiting(); renderModeBar(); }
  } catch (e) {
    if (e.status === 404 || e.status === 405) { WAIT.missing = true; WAIT.data = null; }
  } finally {
    WAIT.busy = false;
  }
}
setInterval(pollWaiting, 4000);
setTimeout(pollWaiting, 0);

// waitOf is what waits on the person in one session: {waiting, parked,
// runner_gone}, from the waiting route when it answers, else the goals list.
export function waitOf(g) {
  if (!g || g.kind !== 'session' || !g.running || isDraft(g)) return { waiting: 0, parked: false, runner_gone: false };
  if (WAIT.data) return WAIT.data.by.get(g.session) || { waiting: 0, parked: false, runner_gone: false };
  return { waiting: g.waiting || 0, parked: false, runner_gone: false };
}

// updatesOf are the website requests of a session, running or ended, that more
// tasks have needed since the person answered: no answer is needed there.
export const updatesOf = (g) => (g && g.kind === 'session' && WAIT.updated.get(g.session)) || [];

// sessState is a session's state in words and as a class.
export function sessState(g) {
  if (isDraft(g)) return ['draft', 'draft'];
  if (g.running) {
    const w = waitOf(g);
    if (w.parked) return w.runner_gone ? ['parked, its runner is gone', 'gone'] : ['parked: waiting for you', 'waiting'];
    return w.waiting ? ['waiting for you', 'waiting'] : ['running', 'running'];
  }
  // Ended, with a follow-on goal ready to run (it never starts by itself).
  if (g.goals_ready) return [g.goals_ready > 1 ? `${g.goals_ready} goals ready to run` : 'goal ready to run', 'ready'];
  return ['ended: ' + (outcomeWords(g.state) || 'ended'), outcomeClass(g.state)];
}

// waitingTotal is the count of decisions waiting on the person, over every
// running session (the mode bar and the tab title show it).
export function waitingTotal() {
  if (WAIT.data) return WAIT.data.total;
  return (S.goals || []).reduce((n, g) => n + waitOf(g).waiting, 0);
}

// firstWaiting is the goal of the session that waits most for the person
// (the waiting route lists them most waiting first), or null.
export function firstWaiting() {
  const ss = (S.goals || []).filter((g) => g.kind === 'session');
  if (WAIT.data) {
    for (const x of WAIT.data.sessions) { const g = ss.find((y) => y.session === x.id); if (g && (x.waiting || x.parked)) return g; }
    return null;
  }
  return ss.find((g) => waitOf(g).waiting) || null;
}

const kindOf = (g, d) => (isDraft(g, d) ? 'draft' : d ? (d.ended ? 'ended' : 'running') : g && g.running ? 'running' : 'ended');

// ---------- the frame ----------
function frame() {
  const pane = $('#workPane');
  let wk = pane.querySelector('.wk');
  if (wk) return wk;
  const rail = (which, label) => h('button', { type: 'button', class: 'wk-rail', data: { unfold: which }, title: `Show the ${label.toLowerCase()} column` },
    h('span', { class: 'wk-rail-t' }, label), h('span', { class: 'wk-rail-n', hidden: true }), h('span', { class: 'wk-rail-u', hidden: true, title: 'Website requests updated since you answered: no answer needed' }));
  wk = h('div', { class: 'wk' },
    h('section', { class: 'wk-chat', 'aria-label': 'Chat' },
      h('div', { class: 'wk-colhead' }, h('b', null, 'Chat'), h('span', { class: 'spacer' }),
        h('button', { type: 'button', class: 'btn-ghost lh-btn', data: { foldcol: 'chat' }, title: 'Fold the chat to a rail' }, 'Hide')),
      h('div', { class: 'wk-chatoffer', hidden: true }), h('div', { class: 'wk-chatslot' }), rail('chat', 'Chat')),
    h('nav', { class: 'wk-sess', 'aria-label': 'Sessions' },
      h('div', { class: 'wk-colhead' }, h('b', null, 'Sessions'), h('span', { class: 'spacer' }),
        h('button', { type: 'button', class: 'btn-ghost lh-btn', data: { foldcol: 'sess' }, title: 'Fold the sessions list to a rail' }, 'Hide')),
      h('ol', { class: 'wk-slist cga-scroll' }), rail('sess', 'Sessions')),
    h('section', { class: 'wk-main cga-scroll', 'aria-label': 'The session' }));
  wk.addEventListener('click', onFrameClick);
  wk.querySelector('.wk-main').addEventListener('click', onClick);
  wk.querySelector('.wk-main').addEventListener('keydown', (e) => {
    if ((e.key === 'Enter' || e.key === ' ') && e.target.matches('[data-open]')) { e.preventDefault(); e.target.click(); }
  });
  pane.replaceChildren(wk);
  applyFold(wk);
  return wk;
}

function folded(which) {
  if (W.fold[which] != null) return W.fold[which];
  return which === 'sess' ? window.innerWidth < 1440 : false;
}
function applyFold(wk) {
  wk.querySelector('.wk-chat').classList.toggle('folded', folded('chat'));
  wk.querySelector('.wk-sess').classList.toggle('folded', folded('sess'));
}
function setFold(which, f) {
  W.fold[which] = f;
  store.set('fold', W.fold);
  applyFold(frame());
}
window.addEventListener('resize', () => { const wk = $('#workPane .wk'); if (wk) applyFold(wk); });

function onFrameClick(e) {
  const fc = e.target.closest('[data-foldcol]');
  if (fc) { setFold(fc.dataset.foldcol, true); return; }
  const uf = e.target.closest('[data-unfold]');
  if (uf) { setFold(uf.dataset.unfold, false); return; }
  const row = e.target.closest('.wk-srow');
  if (row && row.dataset.goal) { if (row.dataset.goal !== S.goal) goWork(row.dataset.goal); }
}

function onClick(e) {
  const look = e.target.closest('[data-look]');
  if (look) { goInspect(look.dataset.look, { tab: 'timeline' }); return; }
  const fd = e.target.closest('[data-fold]');
  if (fd) { toggleSection(fd.dataset.fold); return; }
  const tg = e.target.closest('[data-toggle]');
  if (tg) { const k = tg.dataset.toggle; if (W.open.has(k)) W.open.delete(k); else W.open.add(k); draw(); return; }
  if (e.target.closest('a, button, select, input, textarea, label, summary')) return;
  const card = e.target.closest('[data-open]');
  if (card) {
    const k = card.dataset.open;
    if (W.open.has(k)) W.open.delete(k); else W.open.add(k);
    draw();
  }
}

// ---------- the chat column ----------
// hostChat mounts the chat (on) or unmounts it when Work is left. The chat
// keeps its own conversation; run, when given, points it at one (a chat
// goal's conversation, or null for a new conversation).
export function hostChat(on, run) {
  if (!on) {
    if (!W.hosted) return;
    W.hosted = false;
    unmountChat();
    return;
  }
  const slot = frame().querySelector('.wk-chatslot');
  // Already showing and not pointed elsewhere: nothing to do (renderWork
  // runs on every goal list refresh).
  if (W.hosted && run === undefined && slot.firstChild) return;
  W.hosted = true;
  mountChat(slot, run);
}

// ---------- the chat column follows ----------
// A session set by a chat brings its conversation into the chat column,
// unless the person is writing a message or one is on its way: then a line
// above the chat offers it instead. The chat is never locked to it.
const turnsOf = (g) => (g.turn_runs && g.turn_runs.length ? g.turn_runs : [g.conversation]);
function chatFor(g) {
  const c = chatInfo();
  const turns = turnsOf(g);
  if (turns.includes(c.run) || c.turns.some((t) => turns.includes(t))) return undefined; // already shown
  if (c.typing || c.pending) { W.offer = { run: g.conversation, first: turns[0], why: 'session' }; return undefined; }
  return g.conversation;
}

// runClock is the time a run started, from its id (UTC: 20261223-170914...).
function runClock(id) {
  const m = /^(\d{4})(\d{2})(\d{2})-(\d{2})(\d{2})(\d{2})/.exec(id || '');
  return m ? hhmm(new Date(Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5], +m[6])).toISOString()) : '';
}

function renderOffer() {
  const el = frame().querySelector('.wk-chatoffer');
  const o = W.offer;
  if (o && (chatInfo().run === o.run || chatInfo().turns.includes(o.run))) W.offer = null;
  if (!W.offer) { el.hidden = true; el.replaceChildren(); return; }
  const at = runClock(o.first || o.run);
  el.hidden = false;
  el.replaceChildren(h('span', null, o.why === 'session' ? `This session came from the conversation of ${at || 'earlier'}.` : `A chat was started at ${at || 'just now'}.`),
    h('button', { type: 'button', class: 'linkbtn', onclick: () => { const r = o.run; W.offer = null; hostChat(true, r); renderOffer(); } }, 'Open it'),
    h('button', { type: 'button', class: 'btn-ghost lh-btn', title: 'Keep the chat as it is', onclick: () => { W.offer = null; renderOffer(); } }, 'Dismiss'));
}

// A chat started without the chat column (af.write.start from an in-page
// agent): once its run is known, the chat column shows it and the page
// moves to its goal, or offers it when the person is writing.
S.followChatJob = (j) => {
  if (!$('#workPane') || S.mode !== 'work' || S.groupId) return;
  const run = j.runs[0];
  const c = chatInfo();
  if (c.jobId === j.id || c.run === run || c.turns.includes(run)) return; // the chat's own message
  if (c.typing || c.pending) { W.offer = { run, why: 'job' }; renderOffer(); return; }
  hostChat(true, run);
  renderOffer();
  if (S.onChatStarted) S.onChatStarted(run, S.goal);
};

// ---------- the sessions column ----------
function renderSessions() {
  const wk = frame();
  const list = wk.querySelector('.wk-slist');
  const goals = S.goals || [];
  const sessions = goals.filter((g) => g.kind === 'session').sort((a, b) => (b.started || '').localeCompare(a.started || ''));
  const others = goals.filter((g) => g.kind !== 'session');
  const sig = JSON.stringify([sessions, others.map((g) => [g.key, g.title, g.running, g.state]), S.goal, W.othersOpen, WAIT.sig, S.dataProblem]);
  const waiting = waitingTotal();
  const n = wk.querySelector('.wk-sess .wk-rail-n');
  n.hidden = !waiting;
  n.textContent = waiting ? `${waiting} waiting` : '';
  const news = sessions.reduce((k, g) => k + updatesOf(g).length, 0), nu = wk.querySelector('.wk-sess .wk-rail-u');
  nu.hidden = !news;
  nu.textContent = news ? `${news} updated` : '';
  if (sig === W.slistSig) return;
  W.slistSig = sig;
  const row = (g) => {
    const on = g.key === S.goal;
    if (g.kind !== 'session') {
      return h('li', null, h('button', { type: 'button', class: 'wk-srow other' + (on ? ' selected' : ''), data: { goal: g.key }, 'aria-current': on ? 'true' : null, title: g.title },
        h('div', { class: 'wk-srow-top' }, h('span', { class: 'wk-sstate' }, g.kind === 'chat' ? 'chat, no team' : g.starts.length > 1 ? `${g.starts.length} single-agent starts` : 'single agent'),
          h('span', { class: 'gwhen' }, when(g.updated))),
        h('div', { class: 'wk-sgoal' }, firstLine(g.title) || '(no goal text)')));
    }
    const [st, cls] = sessState(g);
    const w = waitOf(g), news = updatesOf(g);
    return h('li', null, h('button', {
      type: 'button', class: 'wk-srow' + (on ? ' selected' : '') + (w.waiting || w.parked ? ' waiting' : '') + (w.parked ? ' parked' : '') + (w.runner_gone ? ' gone' : ''),
      data: { goal: g.key, session: g.session }, 'aria-current': on ? 'true' : null,
      title: g.title + (w.parked ? (w.runner_gone ? '\nParked waiting for you, and its runner is gone.' : '\nParked: nothing else can proceed until you answer.') : ''),
    },
    h('div', { class: 'wk-srow-top' }, h('span', { class: 'wk-sstate st-' + cls }, st),
      w.waiting ? h('span', { class: 'wk-swait' }, plural(w.waiting, 'decision') + ' waiting') : null,
      news.length ? h('span', { class: 'wk-supd', title: `Updated since you answered, no answer needed: ${news.map(updateLine).join('; ')}` }, `${plural(news.length, 'website request')} updated`) : null,
      g.goal_count > 1 ? h('span', { class: 'wk-sgn', title: `This session has ${g.goal_count} goals; the one shown is its first` }, `goal ${g.goal_n || '?'} of ${g.goal_count}`) : null,
      h('span', { class: 'gwhen' }, when(g.started))),
    h('div', { class: 'wk-sgoal' }, firstLine(g.title) || '(no goal text)'),
    g.seeded_from ? h('div', { class: 'wk-scopy seeded', title: 'A copy with the board: it started with that session\'s findings and finished tasks' }, 'seeded from ' + g.seeded_from)
      : g.copied_from ? h('div', { class: 'wk-scopy' }, 'copied from ' + g.copied_from) : null));
  };
  const items = [];
  if (S.goal === 'new') items.push(h('li', null, h('div', { class: 'wk-srow selected' }, h('div', { class: 'wk-sgoal' }, 'A new conversation'), h('div', { class: 'wk-scopy' }, 'its session appears here once the chat creates it'))));
  if (S.dataProblem && !sessions.length) items.push(h('li', { class: 'gnote derr' }, 'The sessions cannot be read: the panel says why.'));
  else if (!S.goals) items.push(h('li', { class: 'gnote' }, 'Loading sessions...'));
  else if (!sessions.length) items.push(h('li', { class: 'gnote' }, 'No sessions yet. Ask for something in the chat: it creates a draft session here for you to review and run.'));
  items.push(...sessions.map(row));
  if (others.length) {
    const open = W.othersOpen || others.some((g) => g.key === S.goal);
    items.push(h('li', { class: 'wk-others' }, h('button', { type: 'button', class: 'linkbtn wk-otoggle', 'aria-expanded': open ? 'true' : 'false',
      onclick: () => { W.othersOpen = !open; renderSessions(); } }, `${open ? 'Hide' : 'Show'} ${plural(others.length, 'other goal')}: chats without a team, single-agent runs`)));
    if (open) items.push(...others.map(row));
  }
  list.replaceChildren(...items);
}

// ---------- drawing ----------
export function renderWork() {
  if (!$('#workPane')) return;
  const wk = frame();
  applyFold(wk);
  const key = S.goal;
  const g = goalByKey(key);
  if (key !== W.key) {
    W.key = key; W.sess = null; W.sessVer = ''; W.conv = null; W.err = null; W.open.clear(); W.set = null;
    W.goalSt.clear(); W.add = null; W.goalStarting = 0;
  }
  // The chat follows the goal only when the goal is a conversation (a chat
  // that set no team) or a new one; a session leaves it where it is.
  let run;
  if (key !== W.chatKey) {
    W.offer = null;
    if (key === 'new') run = null;
    else if (g && g.kind === 'chat') run = g.conversation;
    else if (g && g.kind === 'session' && g.conversation) run = chatFor(g);
    W.chatKey = key;
  }
  hostChat(true, run);
  renderOffer();
  renderSessions();
  draw();
  refresh();
}

function draw(o) {
  const main = $('#workPane .wk-main');
  if (!main) return;
  const g = goalByKey(W.key), d = W.sess;
  if (g && g.kind === 'session' && d && !(isDraft(g, d) && !d.session.seeded_from)) { drawSession(main, d, tabbed(g, d), o || {}); return; }
  if (main.classList.contains('tabbed')) { main.classList.remove('tabbed'); main.replaceChildren(); }
  let body;
  if (S.dataProblem && !(S.goals && S.goals.length)) body = dataProblemView();
  else if (W.key === 'new') body = newGoal();
  else if (!g) body = [h('div', { class: 'empty' }, h('b', null, S.goals ? (S.goals.length ? 'This session is not in the list' : 'No sessions yet') : 'Loading sessions...'),
    S.goals && S.goals.length ? 'Pick a session from the list.' : S.goals ? 'Ask for something in the chat: it creates a draft session for you to review and run.' : '')];
  else if (g.kind === 'session') body = plainSession(g, d);
  else if (g.kind === 'chat') body = chatView(g);
  else body = runsView(g);
  swap(main, body);
}

// dataProblemView is what Work shows when the server cannot read its data:
// the server's own words, and what to do about it when it says.
function dataProblemView() {
  const p = S.dataProblem;
  const head = p.code === 'no_database' ? 'No database yet'
    : p.code === 'schema_too_old' ? 'The database needs upgrading'
      : p.code === 'upgrading' ? 'The database is being upgraded' : 'The data cannot be read';
  // The server's fix is the main sentence: it holds its full reason and the
  // step to take (in the container, what to run on the host). The store's
  // own text is detail: its advice may not apply where the server runs.
  // No database: /api/goals names only its path, so it is put in words.
  const nodb = p.code === 'no_database' && !p.fix && p.message && !/no database/i.test(p.message);
  const main = nodb ? `There is no database at ${p.message} yet. Start a run with af run, or restart af serve with --write, which creates it.`
    : p.fix || p.message || 'The server did not say why.';
  return [h('div', { class: 'wk-dataprob', role: 'alert' },
    h('h1', { class: 'wk-title' }, head),
    h('div', { class: 'wk-fixmain' }, main),
    p.fix && p.message ? h('details', { class: 'wk-dctx' }, h('summary', null, 'Details from the server'), h('div', { class: 'wk-ctext' }, p.message)) : null,
    h('div', { class: 'dnote' }, p.retry ? `The page asks again every few seconds${p.status ? ` (the server answered ${p.status})` : ''}.`
      : p.code === 'no_database' ? 'Reload the page once the database exists.' : 'Reload the page once the step above is done.'))];
}

// D's pieces redraw through draw() and fetch the session again after an
// answer, a direction or a stop.
const pieceOpts = () => ({ onChange: draw, onAnswered: reloadSession });
async function reloadSession() {
  W.sessAt = 0; W.sessVer = '';
  const g = goalByKey(W.key);
  if (!g || g.kind !== 'session') return;
  try {
    const d = await api(`/api/board/sessions/${enc(g.session)}`);
    if (goalByKey(W.key) !== g) return;
    W.sess = d; W.sessVer = d.version; W.sessAt = Date.now(); W.err = null;
  } catch (e) { W.err = e.message; }
  draw();
  loadGoals();
}

function newGoal() {
  return [h('h1', { class: 'wk-title' }, 'A new conversation'),
    h('p', { class: 'wk-origin' }, S.write
      ? 'Write what you want in the chat. The chat agent creates a draft session; it appears in the sessions list, where you review its settings and run it.'
      : 'This viewer is read-only: restart af serve with --write to set goals from here, or use af chat in a terminal.')];
}

const lookBtn = (run, title) => h('button', { type: 'button', class: 'btn-ghost wk-look', data: { look: run }, title: title || 'Inspect this run: its calls, context and cost' }, 'Look inside');

// ---------- sections ----------
function secOpen(kind, id, dflt) {
  const v = W.secs[kind + ':' + id];
  return v == null ? dflt : v;
}
function toggleSection(id) {
  const kind = kindOf(goalByKey(W.key), W.sess);
  const sec = $(`#workPane .wk-fold[data-sec="${id}"]`);
  const now = sec ? sec.classList.contains('open') : false;
  W.secs[kind + ':' + id] = !now;
  store.set('secs', W.secs);
  draw();
}

// fold is one section: a heading that opens and closes it, with a one-line
// summary, and its body (built only while open). o.fixed: always open.
function fold(id, title, summary, open, body, o = {}) {
  const head = o.fixed
    ? h('span', { class: 'wk-fold-h fixed' }, h('span', { class: 'wk-fold-t' }, title))
    : h('button', { type: 'button', class: 'wk-fold-h', data: { fold: id }, 'aria-expanded': open ? 'true' : 'false',
      title: open ? `Close ${title}` : `Open ${title}` }, h('span', { class: 'wk-chev', 'aria-hidden': 'true' }), h('span', { class: 'wk-fold-t' }, title));
  return h('section', { class: 'wk-fold' + (open ? ' open' : '') + (o.cls ? ' ' + o.cls : ''), data: { sec: id }, 'aria-label': title },
    h('div', { class: 'wk-fold-hd' }, head, summary ? h('span', { class: 'wk-fold-s', title: summary }, summary) : null, o.extra || null),
    open ? h('div', { class: 'wk-fold-b' }, body()) : null);
}

// ---------- a board session ----------
// headOf is a session's title, where it stands, its cost and its controls.
function headOf(g, d) {
  const draft = isDraft(g, d);
  const stop = draft ? null : stopControls(d, pieceOpts());
  // A session whose goal ended with a follow-on goal ready: Run it at the
  // head too, as a draft's Run.
  const gs = goalsOf(d);
  const ready = !draft && S.write && d.session.state === 'ready' && gs ? gs.find((x) => x.state === 'ready') : null;
  const gst = ready ? goalSt(ready.n) : null;
  if (S.write && (draft || ready)) loadSettings(d.session.id); // for its advice
  // In tabs the goal is one line, with its whole text on request.
  const text = (gs && gs[0] && gs[0].text) || g.title, whole = V.det.get('goaltext');
  return [draft ? h('h1', { class: 'wk-title', title: g.title }, g.title)
    : h('div', { class: 'wt-goal' + (whole ? ' open' : '') }, h('h1', { class: 'wk-title', title: g.title }, whole ? text : g.title),
      h('button', { type: 'button', class: 'linkbtn', data: { opens: 'goaltext', k: 'goaltext' }, 'aria-expanded': whole ? 'true' : 'false' }, whole ? 'Less' : 'Whole goal')),
    h('div', { class: 'wk-originrow' }, h('div', { class: 'wk-origin' }, originText(g, d),
      !draft && costText(d) ? h('span', { class: 'wk-cost', title: costTitle(d) }, ` ${costText(d)}.`) : null, ' ', refusedButton(d.session)),
    draft && S.write ? runButton(d, 'head')
      : ready ? h('button', { type: 'button', class: 'btn-primary wk-run head', data: { runGoal: ready.n }, disabled: goalBusy(gst), title: `Start the team on goal ${ready.n}, on this board`, onclick: () => runGoal(d, ready) }, goalBusy(gst) === 'run' ? 'Starting...' : `Run goal ${ready.n}`)
        : stop ? h('div', { class: 'wk-stop' }, stop) : null,
    canAddGoal(g, d) && !(W.add && W.add.sid === d.session.id && W.add.open) ? h('button', { type: 'button', class: 'linkbtn wk-gadd-head', title: 'Give this session another goal, worked on the same board', onclick: () => openAddGoal() }, 'Add a follow-on goal') : null),
    S.write && (draft || ready) ? adviceNote(adviceOf(d)) : null,
    W.err ? h('div', { class: 'derr' }, W.err) : null];
}

// plainSession is a session with nothing to show in tabs: one being read, or
// a draft that starts empty.
function plainSession(g, d) {
  if (!d) return [h('h1', { class: 'wk-title', title: g.title }, g.title), W.err ? h('div', { class: 'derr' }, W.err) : h('div', { class: 'wk-origin' }, 'Loading the session...')];
  return [...headOf(g, d), settingsSection(g, d, 'draft'), h('div', { class: 'wk-draftnote dnote' }, 'Nothing has run yet. The answer, the board and who is doing what appear here once you run it.')];
}

// tabbed is what worktabs.js draws of a session: its head, what goes on top of
// Summary, and the sections beside its task list.
function tabbed(g, d) {
  const draft = isDraft(g, d), kind = kindOf(g, d);
  return {
    key: W.key,
    // A copy with the board that has not run yet shows what it starts with.
    tabs: draft ? ['summary', 'board'] : ['summary', 'activity', 'board', 'log'],
    head: () => headOf(g, d),
    top: () => [draft ? null : parkView(d), seedView(d)],
    left: () => {
      if (draft) return [settingsSection(g, d, kind), h('div', { class: 'wk-draftnote dnote' }, 'Nothing has run here yet. The board holds what was carried over; the answer and who is doing what appear here once you run it.')];
      const out = [];
      // Several goals: the Goals section, each with its answer, in the
      // Answer's place. One goal: the Answer, and the add form below it only
      // while the person is adding one.
      if (multiGoal(d)) out.push(goalsSection(g, d, kind));
      else {
        out.push(answerSection(d, kind));
        if (canAddGoal(g, d) && W.add && W.add.sid === d.session.id && W.add.open) out.push(goalsSection(g, d, kind));
      }
      const news = updatesView(d, redrawn, (x) => openAsk(x.id));
      if (news) out.push(fold('updates', 'Updated since you answered', 'no answer needed: nobody is waiting for you here', secOpen(kind, 'updates', false), () => news, { cls: 'wk-updsec' }));
      out.push(settingsSection(g, d, kind));
      if (d.web) out.push(fold('web', 'Websites', webText(d.web), secOpen(kind, 'web', false), () => webView(d, redrawn)));
      if (d.commands) out.push(fold('commands', 'Commands', commandsText(d.commands), secOpen(kind, 'commands', false), () => commandsView(d)));
      out.push(nowSection(d, kind), directionsSection(d, kind), briefSection(d, kind));
      return out;
    },
    read: readAnswer,
  };
}

// readAnswer opens the answer of a goal, or its report, in Summary.
function readAnswer(n) {
  const d = W.sess, kind = kindOf(goalByKey(W.key), d), sec = multiGoal(d) ? 'goals' : 'answer';
  W.secs[kind + ':' + sec] = true; store.set('secs', W.secs);
  if (sec === 'goals') { W.open.delete('-gans:' + n); W.open.add('gans:' + n); }
  go('summary');
  const el = $(sec === 'goals' ? `#workPane li.wk-goal[data-goal-n="${n}"]` : '#workPane .wk-fold[data-sec="answer"]');
  if (el) el.scrollIntoView({ block: 'start' });
}

function teamText(cfg) {
  const n = cfg && cfg.workers;
  return n ? `a planner and ${plural(n, 'worker')}` : 'a planner and workers';
}

function originText(g, d) {
  const s = d.session;
  const team = teamText(s.config);
  // A copy with the board says where it came from in its own line below.
  const from = s.seeded_from ? '' : g.copied_from || s.copied_from ? ` Copied from ${g.copied_from || s.copied_from}.` : '';
  if (isDraft(g, d)) return `A draft for ${team}${g.conversation ? ', created in the chat' : ''}. Review the settings, then Run.${from}`;
  const start = g.conversation ? `Set in the chat at ${clock(s.started)} for ${team}.` : `Started at ${clock(s.started)} for ${team}, without a chat.`;
  const gs = goalsOf(d);
  if (gs && gs.length > 1) return `${start}${from} ${goalsLine(d, gs)}`;
  if (!d.ended) {
    const p = d.park || {};
    // Parked: nothing else can proceed until the person answers (the
    // banner below says since when and how it carries on).
    if (p.parked) return `${start}${from} ${p.runner_gone ? 'Waiting for you, and its runner is gone: answer, then resume it (below).' : 'Waiting for you: nothing else can proceed until you answer.'}`;
    return `${start}${from} ${d.stalled ? 'The runner has stopped responding.' : d.started_by_runner ? 'The team is working.' : 'Waiting for the runner to start.'}`;
  }
  const ended = d.events.find((e) => e.type === 'session_ended');
  const why = ended && ended.data && ended.data.detail;
  const wall = s.ended ? dur(new Date(s.ended) - new Date(s.started)) : '';
  return `${start}${from} Ended after ${wall}: ${outcomeWords(s.outcome) || 'ended'}${why ? ` (${why})` : ''}.`;
}

// ---------- a copy with the board ----------
// seedView says where a copy with the board came from: what it carried over
// from which session and when, with a link to it, and that session's goals
// and answers as they were at the copy (folded). Nothing links the two
// afterwards.
const sessLink = (id) => {
  const g = (S.goals || []).find((x) => x.kind === 'session' && x.session === id);
  return g ? h('button', { type: 'button', class: 'linkbtn wk-seedlink', data: { session: id }, title: 'Show that session', onclick: () => goWork(g.key) }, id) : h('b', { class: 'wk-seedlink', data: { session: id } }, id);
};
function seedView(d) {
  const sd = d.session.seeded_from;
  if (!sd || !sd.session) return null;
  const goals = sd.goals || [];
  return h('div', { class: 'wk-seed', data: { seededFrom: sd.session } },
    h('div', { class: 'wk-seedl' }, 'Carried over ', plural(sd.findings || 0, 'finding'), ' and ', plural(sd.tasks || 0, 'finished task'), ' from session ', sessLink(sd.session),
      sd.at ? ` as it was at ${when(sd.at)}` : '', sd.by ? ` (copied by ${sd.by})` : '', '. ',
      h('span', { class: 'wk-seedn' }, 'Nothing links the two now: that session can carry on, and nothing done here reaches it.')),
    goals.length ? h('details', { class: 'wk-seedgoals', open: W.open.has('seedgoals') || undefined, ontoggle: (e) => { if (e.target.open) W.open.add('seedgoals'); else W.open.delete('seedgoals'); } },
      h('summary', null, `What session ${sd.session} was asked, and its answers at the copy (${plural(goals.length, 'goal')})`),
      h('ol', { class: 'wk-seedgl' }, goals.map((x) => h('li', null,
        h('div', { class: 'wk-gh' }, h('b', null, `Goal ${x.n}`), x.outcome ? h('span', { class: 'wk-gst st-' + outcomeClass(x.outcome) }, outcomeWords(x.outcome)) : h('span', { class: 'wk-gst st-running' }, 'not ended at the copy')),
        h('div', { class: 'wk-gtext' }, x.text || ''),
        x.answer ? h('details', { class: 'wk-dctx' }, h('summary', null, 'Its answer'), h('div', { class: 'wk-answer md' }, mdNodes(x.answer, h))) : h('div', { class: 'wk-cm' }, 'No answer.'))))) : null);
}

// goalsLine says where a session of several goals stands: the goal on now,
// or how the last one ended and what is ready.
function goalsLine(d, gs) {
  const cur = gs.find((x) => ['running', 'parked', 'starting'].includes(x.state));
  const ready = gs.filter((x) => x.state === 'ready');
  if (cur) {
    const p = d.park || {};
    const what = cur.state === 'starting' ? 'is starting: waiting for its runner.'
      : p.parked ? (p.runner_gone ? 'waits for you, and its runner is gone: answer, then resume it (below).' : 'waits for you: nothing else can proceed until you answer.')
        : d.stalled ? 'is running, but the runner has stopped responding.' : 'is running: the team is working.';
    return `Goal ${cur.n} of ${gs.length} ${what}`;
  }
  const done = gs.filter((x) => x.state === 'done');
  const last = done[done.length - 1];
  const ended = last ? `Goal ${last.n} ended${last.started_at && last.ended_at ? ` after ${dur(new Date(last.ended_at) - new Date(last.started_at))}` : ''}: ${outcomeWords(last.outcome) || 'ended'}${last.detail && last.outcome !== 'goal_met' ? ` (${last.detail})` : ''}.` : '';
  return `${ended}${ready.length ? ` Goal ${ready[0].n} is ready to run.` : ''}`.trim();
}

// redrawn shows what the person did, and then the session as it is.
const redrawn = () => { draw(); return reloadSession(); };

HOST.draw = (o) => draw(o);
HOST.reload = () => reloadSession();
HOST.rejectReason = (d) => rejectReason(d);

// ---------- (a) the answer ----------
// With no final answer, the planner's report (report_version above 0) is
// what there is to read; with one, it is folded beneath.
const reportSummary = (x) => (x && x.report_version ? `report so far (version ${x.report_version}): ` + clipText(firstLine(String(x.report || '').replace(/^#.*$/gm, '').replace(/^[>*\-\s]+/gm, '')), 110) : '');
function answerSection(d, kind) {
  const gs = goalsOf(d);
  const cur = gs && gs.length ? gs[gs.length - 1] : {};
  const rep = reportSummary(cur);
  const summary = d.answer ? clipText(firstLine(d.answer.replace(/^[#>*\-\s]+/gm, '')), 140)
    : d.ended ? `ended (${outcomeWords(d.session.outcome) || 'ended'}) without an answer${rep ? '; ' + rep : ''}` : rep ? rep : d.park && d.park.parked ? 'no answer yet; the team waits for you' : 'no answer yet; the team is still working';
  return fold('answer', 'Answer', summary, secOpen(kind, 'answer', kind === 'ended'), () => answerBody(d,
    { answer: d.answer, outcome: d.session.outcome, ended: !!d.ended, parked: !!(d.park && d.park.parked), what: 'The session', proposed: cur.last_proposed, rejection: cur.last_rejection, report: cur }, d.events, true));
}

// reportView is the planner's report on a goal (the goal's report,
// report_version and report_updated), rendered as the answer is; null when
// it wrote none. folded: beneath a final answer, opened on request.
function reportView(d, x, folded) {
  if (!x || !x.report_version) return null;
  const key = 'report:' + (x.n || 1);
  const open = !folded || W.open.has(key);
  return h('div', { class: 'wk-report', data: { report: String(x.report_version) } },
    h('div', { class: 'wk-reporth' }, h('b', null, 'Report so far'),
      h('span', { class: 'wk-hint' }, ` version ${x.report_version}${x.report_updated ? `, written at ${clock(x.report_updated)}` : ''}, by the planner`),
      folded ? h('button', { type: 'button', class: 'linkbtn', 'aria-expanded': open ? 'true' : 'false', data: { toggle: key } }, open ? ' hide' : ' show') : null),
    open ? [h('div', { class: 'wk-answer md' }, mdNodes(x.report || '', h)), namedFindings(d, x.report || '')] : null);
}

// namedFindings: the facts a text names, as links; null when it names none.
function namedFindings(d, text) {
  const ids = new Set(d.findings.map((f) => f.id));
  const named = [...new Set((text.match(/\bF\d+\b/g) || []).filter((x) => ids.has(x)))];
  return named.length ? h('div', { class: 'wk-evidence' }, 'It names ', named.map((x, i) => [i ? ', ' : '', h('button', { type: 'button', class: 'linkbtn', data: { ref: x }, title: `Show fact ${x}` }, x)]), '.') : null;
}

// answerBody is one answer: the session's (one goal), or one goal's of
// several. a: {answer, outcome, ended, parked, what, proposed, rejection,
// report}, report being the goal that carries the planner's report; evs: the
// events it draws its notes from (the session's, or the goal's share of
// them); crit: show the success criteria (they belong to goal 1).
// a.proposed is the goal's last_proposed: the planner's last proposed
// answer, which a not-approved goal shows in place of an answer. The
// server works it out before the event window is cut; a server without it
// leaves it undefined and the events are looked in. a.rejection, the goal's
// last_rejection, is the reviewer's last reason, the same way.
function answerBody(d, a, evs, crit) {
  const cv = crit ? criteriaView(d) : null;
  const fin = [...evs].reverse().find((e) => e.type === 'goal_finished' && e.run);
  let proposed = '';
  if (!a.answer && a.outcome === 'not_approved') {
    if (typeof a.proposed === 'string') proposed = a.proposed;
    else { const e = lastOf(evs, 'goal_proposed'); proposed = (e && e.data && e.data.summary) || ''; }
  }
  if (proposed) {
    return [rejectedNote(evs, a.rejection), h('div', { class: 'wk-answer md' }, mdNodes(proposed, h)), reportView(d, a.report, true), cv];
  }
  if (!a.answer) return [h('div', { class: 'wk-noanswer' }, a.ended ? `${a.what} ended (${outcomeWords(a.outcome) || 'ended'}) without an answer.` : a.parked ? 'No answer yet. The team waits for your answer to carry on.' : 'No answer yet. The team is still working.'), reportView(d, a.report), cv];
  const not = a.outcome === 'no_answer' ? h('div', { class: 'wk-anote' }, 'The reviewer approved an answer that says the goal could not be answered; it says why.')
    : a.outcome === 'not_approved' ? rejectedNote(evs, a.rejection) : a.outcome === 'goal_met' ? acceptedNote(evs) : null;
  return [not, h('div', { class: 'wk-answer md' }, mdNodes(a.answer, h)),
    namedFindings(d, a.answer),
    fin ? h('div', { class: 'wk-acts' }, lookBtn(fin.run, 'Inspect the run that gave the answer'), h('span', { class: 'wk-hint' }, `given by ${fin.agent || 'the planner'} at ${clock(fin.at)}`)) : null,
    reportView(d, a.report, true), cv];
}

// lastOf is the latest event of a type in a list, or null; lastEvent the
// session's.
const lastOf = (evs, type) => [...(evs || [])].reverse().find((e) => e.type === type) || null;
const lastEvent = (d, type) => lastOf(d.events, type);
// rejectedNote: the reviewer's last reason, beside the planner's answer it
// would not approve. rejectReason is the current goal's: its last_rejection,
// or on a server without it the latest goal_rejected event.
const rejectReason = (d) => {
  const gs = goalsOf(d);
  const cur = gs && gs.length ? [...gs].reverse().find((x) => x.state !== 'ready' && x.state !== 'waiting') : null;
  if (cur && typeof cur.last_rejection === 'string') return cur.last_rejection;
  const r = lastEvent(d, 'goal_rejected');
  return (r && r.data && r.data.reason) || '';
};
// acceptedNote: the answer was accepted over the reviewer's rejections, by
// whoever answered the review-limit decision (the person, or the chat on
// their say-so): goal_approved then names them in "by".
function acceptedNote(evs) {
  const a = lastOf(evs, 'goal_approved');
  const x = (a && a.data) || {};
  if (!x.by) return null;
  return h('div', { class: 'wk-anote' }, `Approved by ${x.by}${x.decision ? ` (decision ${x.decision})` : ''}, over the reviewer's rejections.`);
}
function rejectedNote(evs, rejection) {
  const r = typeof rejection === 'string' ? null : lastOf(evs, 'goal_rejected');
  const why = typeof rejection === 'string' ? rejection : (r && r.data && r.data.reason) || '';
  return h('div', { class: 'wk-anote fail' }, h('b', null, 'Not approved. '),
    why ? ['The reviewer\'s last reason: ', why] : 'The reviewer rejected the planner\'s answer at its limit.', ' The planner\'s answer follows.');
}

// ---------- (b2) goals: the session's goal and its follow-on goals ----------
// A session can be given follow-on goals that work on the same board, one
// at a time, in order. With one goal the panel is as it always was (the
// Answer section); with more, a Goals section takes the Answer's place: each
// goal with its state and its own answer, the latest answer open. A server
// or database without goals has no session.goals: nothing here shows.
export const goalsOf = (d) => (d && d.session && Array.isArray(d.session.goals) ? d.session.goals : null);
const multiGoal = (d) => { const gs = goalsOf(d); return !!gs && gs.length > 1; };
const canAddGoal = (g, d) => S.write && !isDraft(g, d) && !!goalsOf(d) && d.session.state !== 'deleted';

// eventsOfGoal is the share of the session's events that belong to goal n:
// from its goal_started (goal 1: from the start) to the next goal_started.
export function eventsOfGoal(evs, n) {
  let cur = 1;
  const out = [];
  for (const e of evs || []) {
    if (e.type === 'goal_started' && e.data && e.data.goal) cur = Number(e.data.goal);
    if (cur === n) out.push(e);
  }
  return out;
}

// goalWords is a goal's state in words and as a class.
function goalWords(x, gs) {
  switch (x.state) {
    case 'done': return [outcomeWords(x.outcome) || 'ended', outcomeClass(x.outcome)];
    case 'running': return ['running', 'running'];
    case 'parked': return ['parked: waiting for you', 'waiting'];
    case 'starting': return ['starting', 'running'];
    case 'ready': return ['ready to run', 'ready'];
    case 'waiting': { const cur = gs.find((y) => ['running', 'parked', 'starting'].includes(y.state)); return [cur ? `waits for goal ${cur.n}` : 'waiting', 'queued']; }
    default: return [x.state || '', ''];
  }
}

function goalsSummary(gs) {
  const done = gs.filter((x) => x.state === 'done').length;
  const parts = [];
  if (done) parts.push(`${done} done`);
  for (const x of gs) if (['running', 'parked', 'starting'].includes(x.state)) parts.push(`goal ${x.n} ${goalWords(x, gs)[0]}`);
  const ready = gs.filter((x) => x.state === 'ready');
  if (ready.length) parts.push(ready.length === 1 ? `goal ${ready[0].n} ready to run` : `${ready.length} ready to run`);
  const waiting = gs.filter((x) => x.state === 'waiting').length;
  if (waiting) parts.push(`${waiting} waiting`);
  return `${plural(gs.length, 'goal')}${parts.length ? ': ' + parts.join(', ') : ''}`;
}

// goalSt is the page's state for one goal's controls (Run, Remove).
function goalSt(n) {
  if (!W.goalSt.has(n)) W.goalSt.set(n, { arm: false, busy: false, err: null });
  return W.goalSt.get(n);
}
// addSt is the add-a-goal form's state, for the session on show.
function addSt(sid) {
  if (!W.add || W.add.sid !== sid) W.add = { sid, open: false, text: '', sending: false, err: null, field: '' };
  return W.add;
}

function goalsSection(g, d, kind) {
  const gs = goalsOf(d) || [];
  if (gs.length < 2) {
    // One goal and the person is adding another: the form alone, below the
    // Answer.
    return fold('goals', 'A follow-on goal', 'works on this board: the tasks and findings so far carry over', true,
      () => addGoalForm(g, d), { fixed: true, cls: 'wk-goalsec' });
  }
  // The latest answer is open: the latest goal that ended. While a goal is
  // on, the earlier answers start folded, so the goal on now is in view.
  const done = gs.filter((x) => x.state === 'done');
  const on = gs.some((x) => ['running', 'parked', 'starting'].includes(x.state));
  const latest = done.length && !on ? done[done.length - 1].n : 0;
  return fold('goals', 'Goals', goalsSummary(gs), secOpen(kind, 'goals', true),
    () => [h('ol', { class: 'wk-goals' }, gs.map((x) => goalCard(d, x, gs, latest))), addGoalForm(g, d)], { cls: 'wk-goalsec' });
}

function goalCard(d, x, gs, latest) {
  const [words, cls] = goalWords(x, gs);
  const st = goalSt(x.n);
  const tk = 'gtext:' + x.n;
  // Goal 1 is the session's title already: a shorter clip.
  const clipAt = x.n === 1 ? 160 : 320;
  const long = (x.text || '').length > clipAt;
  const meta = [];
  if (x.n > 1) meta.push(`added by ${x.added_by || 'someone'}${x.added_at ? ' at ' + hhmm(x.added_at) : ''}`);
  if (x.started_at && x.ended_at) meta.push(`ran ${hhmm(x.started_at)} to ${hhmm(x.ended_at)} (${dur(new Date(x.ended_at) - new Date(x.started_at))})`);
  else if (x.started_at) meta.push(`started at ${hhmm(x.started_at)}`);
  if (x.tasks) meta.push(plural(x.tasks, 'task') + ' added under it');
  const body = [];
  if (x.state === 'done') {
    const ak = 'gans:' + x.n;
    const open = W.open.has(ak) ? true : W.open.has('-' + ak) ? false : x.n === latest;
    const sum = x.answer ? clipText(firstLine(x.answer.replace(/^[#>*\-\s]+/gm, '')), 140) : x.report_version ? 'no answer; ' + reportSummary(x) : 'no answer';
    body.push(h('div', { class: 'wk-gans' + (open ? ' open' : '') },
      h('button', { type: 'button', class: 'wk-gans-h', 'aria-expanded': open ? 'true' : 'false', onclick: () => { W.open.delete(ak); W.open.delete('-' + ak); W.open.add(open ? '-' + ak : ak); draw(); } },
        h('span', { class: 'wk-chev', 'aria-hidden': 'true' }), h('b', null, 'Answer'), h('span', { class: 'wk-fold-s' }, sum)),
      open ? h('div', { class: 'wk-gans-b' },
        x.detail && x.outcome !== 'goal_met' ? h('div', { class: 'wk-cm' }, 'Why it ended: ' + x.detail) : null,
        answerBody(d, { answer: x.answer, outcome: x.outcome, ended: true, what: `Goal ${x.n}`, proposed: x.last_proposed, rejection: x.last_rejection, report: x }, eventsOfGoal(d.events, x.n), x.n === 1)) : null));
  } else if (x.state === 'running' || x.state === 'parked') {
    body.push(h('div', { class: 'wk-cm' }, x.state === 'parked' ? 'The team waits for your answer to carry on (see above).' : 'The team is working on it. Its answer appears here.'), reportView(d, x));
  } else if (x.state === 'starting') {
    body.push(h('div', { class: 'wk-cm' }, 'Run was pressed; waiting for its runner to start.'));
  } else if (x.state === 'ready' || x.state === 'waiting') {
    const firstReady = gs.find((y) => y.state === 'ready');
    const cur = gs.find((y) => ['running', 'parked', 'starting'].includes(y.state));
    const note = x.state === 'waiting' ? `It waits for goal ${cur ? cur.n : 'the current goal'} to end, then it is ready to run. It never starts by itself.`
      : firstReady && firstReady.n !== x.n ? `Ready. It runs after goal ${firstReady.n}: goals run one at a time, in order.`
        : 'Ready to run on this board. It never starts by itself.';
    const acts = [];
    if (S.write && x.state === 'ready' && firstReady && firstReady.n === x.n) {
      acts.push(h('button', { type: 'button', class: 'btn-primary wk-grun', data: { runGoal: x.n }, disabled: goalBusy(st), onclick: () => runGoal(d, x) }, goalBusy(st) === 'run' ? 'Starting...' : `Run goal ${x.n}`));
    }
    if (S.write) {
      acts.push(st.arm
        ? h('span', { class: 'wk-confirm', role: 'group', 'aria-label': `Confirm removing goal ${x.n}` },
          h('span', { class: 'dnote' }, `Remove goal ${x.n}? It has not run, so only its text is lost.`),
          h('button', { type: 'button', class: 'btn-danger wk-gdel', disabled: st.busy, onclick: () => { st.arm = false; removeGoal(d, x); } }, 'Yes, remove'),
          h('button', { type: 'button', class: 'btn-ghost', onclick: () => { st.arm = false; draw(); } }, 'Keep it'))
        : h('button', { type: 'button', class: 'linkbtn wk-gdel', disabled: st.busy, onclick: () => { st.arm = true; st.err = null; draw(); } }, st.busy === 'del' ? 'Removing...' : 'Remove'));
    }
    body.push(h('div', { class: 'wk-cm' }, note));
    if (acts.length) body.push(h('div', { class: 'wk-gacts' }, ...acts));
    else if (!S.write && x.state === 'ready' && firstReady && firstReady.n === x.n) body.push(h('div', { class: 'dnote' }, `Read-only viewer. Run it with: af board run ${d.session.id} --detach`));
  }
  if (st.err) body.push(h('div', { class: 'derr', role: 'alert' }, st.err));
  return h('li', { class: `wk-goal gs-${x.state}` + (['running', 'parked', 'starting'].includes(x.state) ? ' current' : ''), data: { goalN: String(x.n) }, 'aria-label': `Goal ${x.n}` },
    h('div', { class: 'wk-gh' }, h('b', null, `Goal ${x.n}`), h('span', { class: 'wk-gst st-' + cls }, words), meta.length ? h('span', { class: 'wk-gmeta' }, meta.join('; ')) : null),
    h('div', { class: 'wk-gtext' + (long && !W.open.has(tk) ? ' clip' : '') }, long && !W.open.has(tk) ? clipText(x.text, clipAt) : x.text,
      long ? h('button', { type: 'button', class: 'linkbtn', data: { toggle: tk } }, W.open.has(tk) ? ' less' : ' more') : null),
    x.person_said ? h('div', { class: 'wk-said', title: 'Your words, as the chat agent quoted them when it added this goal' }, h('div', { class: 'wk-saidl' }, 'You said: ' + x.person_said)) : null,
    body);
}

function addGoalForm(g, d) {
  if (!canAddGoal(g, d)) return null;
  const st = addSt(d.session.id);
  if (!st.open) return null; // opened from the link by the session's origin line
  const box = h('textarea', { class: 'wk-gaddtext' + (st.field === 'text' ? ' bad' : ''), rows: '3', maxlength: '4000', 'data-k': 'goal-add', 'aria-label': 'The follow-on goal',
    placeholder: 'What the team should do next, on this board. For example: now list every place the physics engine is configured.',
    oninput: (e) => {
      st.text = e.target.value;
      if (st.err) { st.err = null; st.field = ''; draw(); return; }
      const btn = e.target.closest('.wk-gadd').querySelector('.wk-gadd-btn');
      if (btn) btn.disabled = st.sending || !st.text.trim();
    } });
  box.value = st.text;
  const running = !d.ended;
  return h('div', { class: 'wk-gadd', role: 'group', 'aria-label': 'Add a follow-on goal' },
    h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'A follow-on goal'), box),
    h('div', { class: 'wk-gaddfoot' },
      h('span', { class: 'dnote' }, running ? 'Adding does not start it: it waits for the current goal to end, then you run it.' : 'Adding does not start it: you run it from here when you are ready.'),
      h('span', { class: 'spacer' }),
      h('button', { type: 'button', class: 'btn-ghost', disabled: st.sending, onclick: () => { st.open = false; st.err = null; st.field = ''; draw(); } }, 'Cancel'),
      h('button', { type: 'button', class: 'btn-primary wk-gadd-btn', disabled: st.sending || !st.text.trim(), onclick: () => addGoal(d, st) }, st.sending ? 'Adding...' : 'Add')),
    st.err ? h('div', { class: 'derr', role: 'alert' }, st.err) : null);
}

// openAddGoal shows the add-a-goal form (opening the Goals section when it
// is folded) and puts the cursor in it.
function openAddGoal() {
  const d = W.sess;
  if (!d) return;
  addSt(d.session.id).open = true;
  const kind = kindOf(goalByKey(W.key), d);
  if (multiGoal(d) && !secOpen(kind, 'goals', true)) { W.secs[kind + ':goals'] = true; store.set('secs', W.secs); }
  draw();
  const el = document.querySelector('#workPane [data-k="goal-add"]');
  if (el) { el.focus({ preventScroll: true }); el.scrollIntoView({ block: 'nearest', behavior: 'smooth' }); }
}

async function addGoal(d, st) {
  const text = st.text.trim();
  if (!text) return;
  st.sending = true; st.err = null; st.field = ''; draw();
  try {
    await apiSend('POST', `/api/board/sessions/${enc(d.session.id)}/goals`, { text });
    st.text = ''; st.open = false;
  } catch (e) {
    // The server's own words: the cap it hit, or what is wrong with the text.
    st.err = 'Not added: ' + busyWords(e);
    st.field = e.field || '';
  }
  st.sending = false;
  await reloadSession();
}

async function runGoal(d, x) {
  const st = goalSt(x.n);
  st.busy = 'run'; st.err = null; draw();
  try {
    await apiSend('POST', `/api/board/sessions/${enc(d.session.id)}/run`, {});
    // The session may read "ready" for a moment after the 202 (the job
    // marks the goal started, then its runner starts): the button stays
    // at "Starting..." until it does, and the session is asked often.
    st.startedAt = Date.now();
    W.goalStarting = Date.now();
  } catch (e) {
    st.err = e.code === 'not_ready' || e.code === 'locked' || e.status === 409 ? 'Not started: ' + e.message : 'Not started: ' + limitMessage(e);
  }
  st.busy = false;
  await reloadSession();
}

// goalBusy is what a goal's Run button shows as busy: a request on its way,
// or a Run the session has not caught up with yet (at most 30 s).
function goalBusy(st) {
  if (st.busy) return st.busy;
  return st.startedAt && Date.now() - st.startedAt < 30000 ? 'run' : false;
}

// busyWords: a write refused because another write to the session is in
// flight (409 busy) is said plainly.
const busyWords = (e) => (e.code === 'busy' ? 'Another change to this session is being recorded. Try again in a moment.' : e.message);

async function removeGoal(d, x) {
  const st = goalSt(x.n);
  st.busy = 'del'; st.err = null; draw();
  try {
    await apiSend('DELETE', `/api/board/sessions/${enc(d.session.id)}/goals/${x.n}`);
    W.goalSt.delete(x.n);
  } catch (e) {
    st.busy = false;
    st.err = 'Not removed: ' + busyWords(e);
  }
  await reloadSession();
}

// ---------- (c) settings ----------
// The form is drawn from the options the server returns (GET
// /api/board/sessions/{id}/settings): editable while the session is a
// draft, saved as it changes, with Run at its foot; read-only once it has
// started, with Copy to a new draft.
function settingsState(sid) {
  if (!W.set || W.set.sid !== sid) {
    W.set = { sid, data: null, err: null, missing: false, loading: false, values: {}, dirty: new Set(), touched: new Set(), fieldErr: {}, saving: false, saveErr: null, savedAt: 0, timer: null, running: false, runErr: null, copying: false,
      estOld: false }; // the estimate is of the settings before a change not saved yet
  }
  return W.set;
}

async function loadSettings(sid) {
  const st = settingsState(sid);
  // A missing route is not asked again for this session; a failure is
  // retried at most every 30 s, so a draw never starts a request storm.
  if (st.loading || st.data || st.missing || (st.failedAt && Date.now() - st.failedAt < 30000)) return;
  st.loading = true;
  try {
    const res = await api(`/api/board/sessions/${enc(sid)}/settings`);
    if (W.set !== st) return;
    st.data = res; st.values = { ...(res.settings || {}) }; st.err = null; st.advisedAt = Date.now();
  } catch (e) {
    if (W.set !== st) return;
    if (e.status === 404 || e.status === 405) st.missing = true; else { st.err = e.message; st.failedAt = Date.now(); }
  }
  st.loading = false;
  draw();
}

// adviceOf is what the server says running the session may cost at most, with
// the settings it has now: advice, shown beside Run, which it never stops.
const adviceOf = (d) => (W.set && W.set.sid === d.session.id && W.set.data && W.set.data.advisory) || null;

// refreshAdvice asks for it again while the session waits to be run: what is
// left changes as other work ends. Only the advice is taken from the answer.
async function refreshAdvice(d) {
  const st = W.set, was = st && st.data;
  if (!S.write || !was || st.sid !== d.session.id || !(was.editable || d.session.state === 'ready')) return;
  if (st.asking || st.saving || st.dirty.size || Date.now() - st.advisedAt < (was.advisory ? 15000 : 5000)) return;
  st.asking = true;
  try {
    const now = (await api(`/api/board/sessions/${enc(st.sid)}/settings`)).advisory || null;
    if (W.set === st && st.data === was && JSON.stringify(now) !== JSON.stringify(was.advisory || null)) { was.advisory = now; draw(); }
  } catch (e) { /* asked again later */ }
  st.advisedAt = Date.now(); st.asking = false;
}

function settingsSection(g, d, kind) {
  const draft = kind === 'draft';
  const st = settingsState(d.session.id);
  const summary = draft ? 'a draft: review these, then Run' : [settingsSummary(d.session.config || {}), workText(d.work_budget)].filter(Boolean).join('; ');
  const open = secOpen(kind, 'settings', draft);
  if (open) loadSettings(d.session.id);
  return fold('settings', 'Session settings', summary, open, () => {
    if (st.err) return [h('div', { class: 'derr' }, 'The settings could not be read: ' + st.err)];
    if (st.missing) return [h('div', { class: 'dnote' }, 'This server does not offer the settings form yet; these are the settings the session recorded.'), configFields(d)];
    if (!st.data) return [h('div', { class: 'dnote' }, 'Loading the settings...')];
    // The server says whether the settings may change (only while a draft).
    const editable = S.write && (typeof st.data.editable === 'boolean' ? st.data.editable : draft);
    // The server says which groups there are, in what order, and which of
    // them are advanced (board/settings.go).
    const all = st.data.groups || [], more = all.filter((gr) => gr.advanced);
    const groups = [h('div', { class: 'dnote wk-setscope' }, 'This session only.' + (S.write ? ' The endpoints, models, prices and folders to choose from are in Server settings, at the top right.' : '')),
      all.filter((gr) => !gr.advanced).map((gr) => settingsGroup(gr, st, editable)), more.length ? advancedSettings(more, st, editable) : null];
    const foot = editable
      ? h('div', { class: 'wk-setfoot' },
        h('span', { class: 'wk-savest', role: 'status' }, st.saving ? 'Saving...' : st.saveErr ? '' : st.savedAt ? 'Saved' : 'Changes are saved as you make them'),
        st.saveErr ? h('span', { class: 'derr' }, st.saveErr) : null,
        h('span', { class: 'spacer' }),
        // Confirmed in the page, not with window.confirm (which freezes the
        // page for an agent driving it): the first press asks.
        st.delArm
          ? h('span', { class: 'wk-confirm', role: 'group', 'aria-label': 'Confirm delete' },
            h('span', { class: 'dnote' }, 'Delete this draft? It has not run, so nothing else is lost.'),
            h('button', { type: 'button', class: 'btn-danger wk-delete', onclick: () => { st.delArm = false; deleteDraft(d); } }, 'Yes, delete'),
            h('button', { type: 'button', class: 'btn-ghost', onclick: () => { st.delArm = false; draw(); } }, 'Keep it'))
          : h('button', { type: 'button', class: 'linkbtn wk-delete', onclick: () => { st.delArm = true; draw(); } }, 'Delete draft'),
        h('span', { class: 'wk-runwrap' }, adviceOf(d) ? h('span', { class: 'start-worst' + (adviceOf(d).over ? ' over' : ''), title: adviceOf(d).text },
          `worst case about ${usdText(adviceOf(d).estimate_usd)}${adviceOf(d).over ? ', over the budget' : ''}`) : null,
        runButton(d, 'foot')))
      : h('div', { class: 'wk-setfoot' }, h('span', { class: 'dnote' }, draft ? (S.write ? 'This draft cannot be changed.' : 'Read-only viewer.')
        : 'The session has started, so its settings are fixed. A copy starts as a new draft you can change and run: a plain copy starts with an empty board; a copy with the board starts with what this session has found so far, in the same folder. This session is not changed either way.'),
        h('span', { class: 'spacer' }),
        !draft && S.write ? h('button', { type: 'button', class: 'btn-ghost wk-copy', disabled: !!st.copying, onclick: () => copyDraft(d, false) }, st.copying === 'plain' ? 'Copying...' : 'Copy to a new draft') : null,
        !draft && S.write ? h('button', { type: 'button', class: 'btn-ghost wk-copyboard', disabled: !!st.copying, title: 'A new draft that starts with this session\'s findings and finished tasks, as they are now, so it does not find them again. Change one thing and run it beside this one.',
          onclick: () => copyDraft(d, true) }, st.copying === 'board' ? 'Copying...' : 'Copy with the board') : null);
    return [h('div', { class: 'wk-settings' + (editable ? '' : ' ro') }, groups), foot, st.runErr ? h('div', { class: 'derr', role: 'alert' }, st.runErr) : null];
  }, { cls: 'wk-setsec' });
}

function runButton(d, where) {
  const st = settingsState(d.session.id);
  return h('button', { type: 'button', class: 'btn-primary wk-run' + (where === 'head' ? ' head' : ''), disabled: st.running || st.saving,
    title: 'Start the team on this session with these settings', onclick: () => runDraft(d) }, st.running ? 'Starting...' : 'Run');
}

function settingsSummary(cfg) {
  const parts = [teamText(cfg)];
  const m = cfg.planner && cfg.planner.model;
  if (m) parts.push('model ' + m);
  if (cfg.limits) parts.push(`${cfg.limits.max_model_calls} work calls, ${cfg.limits.max_wall_time}`);
  if (cfg.root) parts.push(cfg.root.split('/').filter(Boolean).slice(-1)[0] || cfg.root);
  return parts.join(', ');
}

// advancedSettings holds the groups that do not move the estimate, folded.
function advancedSettings(groups, st, editable) {
  const all = { fields: groups.flatMap((gr) => gr.fields || []) };
  const bad = all.fields.some((f) => st.fieldErr[f.key]);
  return h('details', { class: 'wk-advset', open: bad || W.open.has('setadv') || undefined,
    ontoggle: (e) => { if (e.target.open) W.open.add('setadv'); else W.open.delete('setadv'); } },
  h('summary', null, h('span', { class: 'wk-advl' }, 'Advanced'), h('span', { class: 'wk-advsum', title: groupSummary(all, st, 0) }, groupSummary(all, st, 160))),
  h('div', { class: 'dnote' }, 'These settings control what the team may do and how it works. None of them changes the cost estimate.'),
  groups.map((gr) => settingsGroup(gr, st, editable)));
}

// ---------- the estimate ----------
// What the settings of the group "cost" come to: the server's worst case
// (advisory in the settings), in the parts it adds up (advisory.parts). None
// of it is worked out here. It comes back with each save; until then the
// figures are marked as those of the settings before the change.
const COST = 'cost';
const costKeys = (st) => ((st.data.groups || []).find((gr) => gr.id === COST) || { fields: [] }).fields.map((f) => f.key);
const estimateState = (st) => (!st.estOld ? '' : st.saveErr ? 'before your last change, which was not saved' : 'working it out again...');
function markEstimate(st, key) {
  if (!costKeys(st).includes(key)) return;
  st.estOld = true;
  const el = $('#workPane .wk-est'), at = el && el.querySelector('.wk-est-st');
  if (at) { el.classList.add('old'); at.textContent = estimateState(st); }
}
// refusedWhy names the setting at fault as the form does.
function refusedWhy(st) {
  const f = (st.data.groups || []).flatMap((gr) => (gr.fields || []).map((x) => [gr, x])).find(([, x]) => x.key === st.data.no_estimate_field);
  return (f ? `${f[1].label}${f[0].advanced ? ' (under Advanced, ' + f[0].label + ')' : ''}: ` : '') + st.data.no_estimate;
}
// One call is often cents: enough digits that calls times it is the total.
const callUsd = (n) => (n > 0 && n < 1 ? '$' + n.toFixed(4) : usdText(n));
const rolesText = (roles) => roles.join(' and ');
function estimateView(st) {
  const a = st.data.advisory;
  if (!a) return h('div', { class: 'wk-est none' }, h('div', { class: 'dnote' }, st.data.no_estimate ? `No estimate, because Run would be refused: ${refusedWhy(st)}` : 'No estimate: the server gave none.'), h('span', { class: 'wk-est-st' }, estimateState(st)));
  const row = (p) => h('tr', { data: { part: p.part } },
    h('th', { scope: 'row' }, p.label, p.note ? h('div', { class: 'fn' }, p.note) : null),
    h('td', null, thousands(p.calls)),
    h('td', null, callUsd(p.per_call_usd), h('div', { class: 'fn' }, `${thousands(p.input_tokens_per_call)} tokens in, ${thousands(p.output_tokens_per_call)} out`)),
    h('td', null, p.model || 'the default model', p.roles.length > 1 ? ` (${rolesText(p.priced_roles)})` : null,
      h('div', { class: 'fn' + (p.unpriced ? ' warn' : '') }, `${p.unpriced ? 'no price set, counted at ' : ''}$${p.input_price_per_mtok} in, $${p.output_price_per_mtok} out per million`)),
    h('td', { class: 'wk-est-usd' }, usdText(p.estimate_usd)));
  return h('div', { class: 'wk-est' + (a.over ? ' over' : '') + (st.estOld ? ' old' : '') },
    h('div', { class: 'wk-est-h' }, h('b', null, `Worst case about ${usdText(a.estimate_usd)}`), h('span', { class: 'wk-est-st', role: 'status' }, estimateState(st))),
    h('div', { class: 'fn' }, 'What it comes to if every call is made and every call is as large as it may be. It advises and stops nothing.'),
    (a.parts || []).length ? h('table', { class: 'wk-est-t' },
      h('thead', null, h('tr', null, ['Part', 'Calls', 'Each call, at most', 'Counted at', 'Comes to'].map((x) => h('th', { scope: 'col' }, x)))),
      h('tbody', null, a.parts.map(row))) : null);
}

function settingsGroup(gr, st, editable) {
  const fields = (gr.fields || []).map((f) => settingField(f, st, editable));
  const label = gr.label || gr.id;
  if (gr.advanced) {
    // A folded group opens by itself when one of its settings is refused.
    const bad = (gr.fields || []).some((f) => st.fieldErr[f.key]);
    return h('details', { class: 'wk-sgroup adv', open: bad || W.open.has('setgrp:' + gr.id) || undefined, data: { group: gr.id },
      ontoggle: (e) => { if (e.target.open) W.open.add('setgrp:' + gr.id); else W.open.delete('setgrp:' + gr.id); } },
    h('summary', null, h('span', { class: 'wk-sgl' }, label), h('span', { class: 'wk-sgsum', title: groupSummary(gr, st, 0) }, groupSummary(gr, st, 160))),
    h('div', { class: 'wk-sfields' }, fields));
  }
  return h('fieldset', { class: 'wk-sgroup', data: { group: gr.id } }, h('legend', null, label), gr.note ? h('div', { class: 'dnote' }, gr.note) : null,
    // A session that has run has no estimate to show: only its settings.
    gr.id === COST && (editable || st.data.advisory) ? estimateView(st) : null, h('div', { class: 'wk-sfields' }, fields));
}

// factNote: a value filled from the model's facts says so, until the person
// changes it (trackD lists such keys in from_facts while the value equals
// the fact clamped to this server's ceiling, with the fact's true value and
// the value). A fact above the value it was clamped to says both.
const thousands = (n) => Number(n).toLocaleString('en-GB');
function factNote(f, st) {
  const x = st.data && st.data.from_facts && st.data.from_facts[f.key];
  if (!x || st.touched.has(f.key)) return null;
  const cap = x.value != null ? x.value : f.max;
  const over = cap != null && x.fact != null && Number(x.fact) > Number(cap);
  return h('span', { class: 'fn wk-fact' }, over
    ? `model window ${thousands(x.fact)}; this server allows up to ${thousands(cap)}`
    : `from the model's facts${x.model ? ` (${x.model})` : ''}`);
}

// groupSummary says in one line what is set in a folded group: the
// settings that differ from their defaults, or that all are at them.
function groupSummary(gr, st, max) {
  const set = (gr.fields || []).filter((f) => {
    const v = st.values[f.key];
    if (v == null || v === '' || (Array.isArray(v) && !v.length)) return false;
    return f.default == null || JSON.stringify(v) !== JSON.stringify(f.default);
  }).map((f) => `${f.label || f.key}: ${shownValue(f, st.values[f.key])}`);
  if (!set.length) return `${plural((gr.fields || []).length, 'setting')}, all at their defaults`;
  const text = set.join('; ');
  return max && text.length > max ? `${clipText(text, max)} (${set.length} set)` : text;
}

// ---------- model choices ----------
// The role models list the models of the endpoint chosen in the form
// (trackD: models_by_endpoint, keyed by the endpoint field's value, "" for
// the default endpoint). Changing the endpoint refills the lists in the
// page; the endpoint and the three models are then saved together, as the
// server checks them together.
const MODEL_KEYS = ['planner.model', 'worker.model', 'reviewer.model'];
function endpointValue(st) {
  const v = st.values.endpoint;
  return v == null ? '' : String(v);
}
// modelList: {models, def} for a role model when the server lists models by
// endpoint (models [] means free text), else null (the field as sent).
function modelList(f, st) {
  if (!MODEL_KEYS.includes(f.key) || !st.data || !st.data.models_by_endpoint) return null;
  const e = st.data.models_by_endpoint[endpointValue(st)] || { models: [], default: '' };
  return { models: e.models || [], def: e.default || '' };
}
function refillModels(st) {
  for (const k of MODEL_KEYS) {
    const ml = modelList({ key: k }, st);
    const v = st.values[k];
    if (ml && ml.models.length && v && !ml.models.includes(String(v))) st.values[k] = '';
    st.dirty.add(k);
    delete st.fieldErr[k];
  }
  st.dirty.add('endpoint');
  markEstimate(st, 'endpoint');
  scheduleSave(st);
  draw();
}

function shownValue(f, v) {
  if (v == null || v === '') return f.default != null && f.default !== '' ? `default (${shownValue(f, f.default)})` : 'not set';
  if (f.kind === 'bool') return v ? 'yes' : 'no';
  if (Array.isArray(v)) return v.length ? v.map((x) => { const c = (f.choices || []).find((y) => String(y.value) === String(x)); return c ? c.label || String(c.value) : String(x); }).join('; ') : 'none';
  if (f.kind === 'choice' && f.choices) { const c = f.choices.find((x) => String(x.value) === String(v)); if (c) return c.label || String(c.value); }
  return String(v) + (f.unit ? ' ' + f.unit : '');
}

function settingField(f, st, editable) {
  const v = st.values[f.key];
  const err = st.fieldErr[f.key];
  const fact = factNote(f, st);
  const help = f.help || fact ? [fact, f.help ? h('span', { class: 'fn' }, f.help) : null] : null;
  if (!editable) {
    return h('div', { class: 'wk-sf ro', data: { setting: f.key } }, h('span', { class: 'wk-bl' }, f.label || f.key), h('span', { class: 'wk-bv' }, shownValue(f, v)));
  }
  // A field the server locks (a copy with the board keeps its folder): its
  // value, shown fixed, with the server's reason, and any refusal.
  if (f.locked) {
    return h('div', { class: 'fld wk-sf locked' + (err ? ' bad' : ''), data: { setting: f.key } },
      h('span', { class: 'fl' }, f.label || f.key, h('span', { class: 'wk-lock' }, ' (fixed)')), h('span', { class: 'wk-bv' }, shownValue(f, v)),
      f.help ? h('span', { class: 'fn' }, f.help) : h('span', { class: 'fn' }, 'This setting cannot be changed on this draft.'), err ? h('span', { class: 'derr' }, err) : null);
  }
  const set = (x) => { st.values[f.key] = x; st.dirty.add(f.key); st.touched.add(f.key); delete st.fieldErr[f.key]; markEstimate(st, f.key); scheduleSave(st); };
  const k = 'set-' + f.key;
  let input;
  const ml = modelList(f, st);
  if (ml && ml.models.length) {
    // The endpoint's models; empty means its default; a stored value it
    // does not list stays, marked (saving it is refused, with the field).
    const cur = v == null ? '' : String(v);
    const opts = [h('option', { value: '', selected: cur === '' }, ml.def ? `default (${ml.def})` : 'not set: choose a model')];
    if (cur && !ml.models.includes(cur)) opts.push(h('option', { value: cur, selected: true }, `${cur} (not listed)`));
    for (const m of ml.models) opts.push(h('option', { value: m, selected: m === cur }, m === ml.def ? `${m} (the endpoint's default)` : m));
    input = h('select', { 'data-k': k, onchange: (e) => set(e.target.value) }, opts);
    return h('label', { class: 'fld wk-sf' + (err ? ' bad' : ''), data: { setting: f.key } },
      h('span', { class: 'fl' }, f.label || f.key), input, help, err ? h('span', { class: 'derr' }, err) : null);
  }
  if (ml) {
    // The endpoint lists no models: any plain model name.
    input = h('input', { type: 'text', 'data-k': k, placeholder: ml.def ? `default (${ml.def})` : 'not set: type a model name', oninput: (e) => set(e.target.value) });
    input.value = v == null ? '' : String(v);
    return h('label', { class: 'fld wk-sf' + (err ? ' bad' : ''), data: { setting: f.key } },
      h('span', { class: 'fl' }, f.label || f.key), input, help, err ? h('span', { class: 'derr' }, err) : null);
  }
  switch (f.kind) {
    case 'bool':
      input = h('input', { type: 'checkbox', 'data-k': k, checked: !!v, onchange: (e) => set(e.target.checked) });
      return h('div', { class: 'wk-sf bool' + (err ? ' bad' : ''), data: { setting: f.key } }, h('label', { class: 'ch-chk' }, input, ' ', f.label || f.key), help, err ? h('span', { class: 'derr' }, err) : null);
    case 'multi': {
      // Several of the choices; the value is the chosen values, in the
      // choices' order.
      const on = new Set(Array.isArray(v) ? v.map(String) : Array.isArray(f.default) ? f.default.map(String) : []);
      const pick = () => (f.choices || []).map((c) => String(c.value)).filter((x) => on.has(x));
      return h('fieldset', { class: 'wk-sf multi wide' + (err ? ' bad' : ''), data: { setting: f.key } },
        h('legend', { class: 'fl' }, f.label || f.key),
        h('div', { class: 'wk-multi' }, (f.choices || []).map((c) => h('label', { class: 'ch-chk' },
          h('input', { type: 'checkbox', 'data-k': `${k}-${c.value}`, value: String(c.value), checked: on.has(String(c.value)),
            onchange: (e) => { if (e.target.checked) on.add(String(c.value)); else on.delete(String(c.value)); set(pick()); } }),
          ' ', c.label || String(c.value)))),
        help, err ? h('span', { class: 'derr' }, err) : null);
    }
    case 'choice':
      input = h('select', { 'data-k': k, onchange: (e) => { set(e.target.value); if (f.key === 'endpoint' && st.data && st.data.models_by_endpoint) refillModels(st); } },
        (f.choices || []).map((c) => h('option', { value: String(c.value), selected: String(c.value) === String(v ?? f.default ?? '') }, c.label || String(c.value))));
      break;
    case 'number':
      input = h('input', { type: 'number', 'data-k': k, min: f.min, max: f.max, step: f.step || 'any', placeholder: f.default != null ? String(f.default) : '',
        oninput: (e) => set(e.target.value === '' ? null : Number(e.target.value)) });
      input.value = v == null ? '' : String(v);
      break;
    case 'textarea':
    case 'list':
      input = h('textarea', { rows: f.kind === 'list' ? '3' : '4', 'data-k': k, placeholder: f.kind === 'list' ? 'One per line' : f.default ? String(f.default) : '',
        oninput: (e) => set(f.kind === 'list' ? e.target.value.split('\n').map((l) => l.trim()).filter(Boolean) : e.target.value) });
      input.value = Array.isArray(v) ? v.join('\n') : v == null ? '' : String(v);
      break;
    default:
      input = h('input', { type: 'text', 'data-k': k, placeholder: f.default != null ? String(f.default) : '', oninput: (e) => set(e.target.value) });
      input.value = v == null ? '' : String(v);
  }
  return h('label', { class: 'fld wk-sf' + (err ? ' bad' : '') + (f.kind === 'textarea' || f.kind === 'list' ? ' wide' : ''), data: { setting: f.key } },
    h('span', { class: 'fl' }, f.label || f.key, f.unit && f.kind === 'number' ? ` (${f.unit})` : ''), input, help, err ? h('span', { class: 'derr' }, err) : null);
}

function scheduleSave(st) {
  clearTimeout(st.timer);
  st.timer = setTimeout(() => saveSettings(st), 700);
}

async function saveSettings(st) {
  clearTimeout(st.timer);
  if (!st.dirty.size) return true;
  const keys = [...st.dirty];
  const body = { settings: Object.fromEntries(keys.map((k) => [k, st.values[k]])) };
  st.dirty.clear();
  st.saving = true; st.saveErr = null;
  redrawSetFoot();
  try {
    const res = await apiSend('PUT', `/api/board/sessions/${enc(st.sid)}/settings`, body);
    if (res && res.settings) {
      st.data = res; st.advisedAt = Date.now(); st.estOld = costKeys(st).some((k) => st.dirty.has(k));
      for (const [k, v] of Object.entries(res.settings)) if (!st.dirty.has(k)) st.values[k] = v;
    }
    st.savedAt = Date.now();
    st.saving = false;
    draw();
    return true;
  } catch (e) {
    st.saving = false;
    if (e.status === 409) {
      // No longer a draft (it was run, perhaps from another tab): its
      // settings are read again, fixed.
      W.set = null;
      await reloadSession();
      return false;
    }
    for (const k of keys) st.dirty.add(k);
    if (e.field) st.fieldErr[e.field] = e.message;
    // A folder outside the allowed list is refused as locked, with its field.
    st.saveErr = e.field ? 'Not saved: see the setting marked.' : e.status === 403 ? 'Not saved: ' + (e.message || 'this viewer is read-only.') : 'Not saved: ' + e.message;
    draw();
    return false;
  }
}
// While typing, only the save state is redrawn, so the field keeps its caret.
function redrawSetFoot() {
  const el = $('#workPane .wk-savest');
  if (el && W.set) el.textContent = W.set.saving ? 'Saving...' : 'Saved';
}

async function runDraft(d) {
  const st = settingsState(d.session.id);
  st.runErr = null;
  st.running = true;
  draw();
  if (!(await saveSettings(st))) { st.running = false; st.runErr = 'Fix the settings first: they could not be saved.'; draw(); return; }
  try {
    // The job only marks the draft run and starts its runner; the page
    // follows the session itself.
    await apiSend('POST', `/api/board/sessions/${enc(d.session.id)}/run`, {});
    st.running = false;
    W.set = null; // read again: it is fixed now
  } catch (e) {
    st.running = false;
    if (e.status === 409) { W.set = null; await reloadSession(); return; } // already run
    if (e.field) st.fieldErr[e.field] = e.message;
    st.runErr = e.field ? `Not started: ${e.message} (see the setting marked).`
      : e.code === 'locked' ? `Not started: ${e.message}`
        : 'Not started: ' + limitMessage(e);
  }
  await reloadSession();
}

async function deleteDraft(d) {
  const st = settingsState(d.session.id);
  try {
    await apiSend('DELETE', `/api/board/sessions/${enc(d.session.id)}`);
  } catch (e) {
    st.runErr = 'Not deleted: ' + e.message;
    draw();
    return;
  }
  W.set = null;
  await loadGoals();
  const next = (S.goals || []).find((g) => g.kind === 'session');
  goWork(next ? next.key : 'new');
}

// copyDraft makes a new draft from the session: plain, or with the board
// (its findings and finished tasks as they are now: a seeded copy). The
// new draft opens selected either way.
async function copyDraft(d, withBoard) {
  const st = settingsState(d.session.id);
  st.copying = withBoard ? 'board' : 'plain'; st.runErr = null; draw();
  try {
    const res = await apiSend('POST', `/api/board/sessions/${enc(d.session.id)}/copy`, withBoard ? { with_board: true } : {});
    const id = res && (res.id || (res.session && res.session.id));
    st.copying = false;
    await loadGoals();
    if (id) goWork('session:' + id);
  } catch (e) {
    st.copying = false;
    st.runErr = 'Not copied: ' + e.message;
    draw();
  }
}

// plain renders a recorded value: text, a list, or an object of either.
function plain(v) {
  if (v == null || v === '') return '';
  if (Array.isArray(v)) return v.map(plain).filter(Boolean).join(', ');
  if (typeof v === 'object') return Object.entries(v).map(([k, x]) => { const t = plain(x); return t ? `${k}: ${t}` : ''; }).filter(Boolean).join('; ');
  if (typeof v === 'boolean') return v ? 'yes' : 'no';
  return String(v);
}

// configFields shows the settings a session recorded (its config), for a
// server without the settings form.
function configFields(d) {
  const cfg = d.session.config || {};
  const fields = [];
  const add = (label, v) => { const t = plain(v); if (t) fields.push(h('div', { class: 'wk-sf ro' }, h('span', { class: 'wk-bl' }, label), h('span', { class: 'wk-bv' }, t))); };
  const roles = {};
  for (const r of ['planner', 'worker', 'reviewer']) if (cfg[r]) roles[r] = cfg[r].model || 'default';
  add('Models', roles);
  add('Team', `${cfg.workers || '?'} workers, ${cfg.decomposition || 'medium'} tasks${cfg.workers_may_add_tasks ? ', workers may add tasks' : ''}`);
  add('Planning', `planner wakes ${cfg.wake_rule === 'queue_empty' ? 'when no task is left' : cfg.wake_rule ? cfg.wake_rule.replace(/_/g, ' ') : 'when tasks finish'}; the ${cfg.goal_decider || 'planner'} decides when the goal is met`);
  add('Context', `workers see ${cfg.worker_visibility || 'all'} of the board, the planner ${cfg.planner_visibility || 'all'}`);
  if (cfg.limits) add('Limits', `${cfg.limits.max_tasks} tasks, ${cfg.limits.max_planner_wakes} planner wakes${cfg.limits.max_planner_calls ? ` (${cfg.limits.max_planner_calls} planner calls)` : ''}, ${cfg.limits.max_model_calls} work calls (workers and reviewer)${cfg.limits.closing_calls ? ` and ${cfg.limits.closing_calls} for the closing report` : ''}, ${cfg.limits.max_attempts} attempts per task, ${cfg.limits.max_wall_time}`);
  add('Scope', cfg.root ? `the folder ${cfg.root}` : '');
  add('Sites the team may read', (cfg.web && cfg.web.sites) || []);
  add('Running commands', cfg.box && cfg.box.enabled ? 'workers may run commands in the box' + (cfg.box.network ? ', which may reach the sites above and nothing else' : '') : '');
  return h('div', { class: 'wk-settings ro' }, h('div', { class: 'wk-sfields' }, fields));
}

// ---------- (e) who is doing what ----------
const EVENT_WORDS = {
  task_added: (x) => `added ${x.task_id || 'a task'}`,
  task_claimed: (x) => `took ${x.task_id || 'a task'}`,
  // A read cut to fit: "shown lines A to M of N".
  read_shortened: (x) => `read ${x.path || 'a file'}: shown lines ${x.shown_from} to ${x.shown_to}${x.lines ? ' of ' + x.lines : ''}`,
  site_closed: (x) => `${x.host} was closed for this session after ${x.failures} failures in a row`,
  site_reopened: (x) => `${x.host} was opened again by ${x.by || 'you'}`,
  site_needed: (x) => `needs ${x.site} too (${x.decision_id})`,
  site_needs_seen: (x) => `${x.by || 'you'} saw what was added to ${x.decision_id}`,
  web_fetch: (x) => `${x.refused ? 'was refused' : x.failed ? 'could not read' : 'read'} ${x.url || 'a page'}`,
  dns_lookup: (x) => `looked up ${plural((x.rows || []).length, 'name')}: ${lookupWords(x)}`,
  host_check: (x) => `checked ${plural((x.rows || []).length, 'host')}: ${checkWords(x)}`,
  web_connection: (x) => (x.more ? 'was refused more connections from commands' : `${x.refused ? 'was refused a connection' : x.failed ? 'could not connect' : 'connected'} from a command to ${x.host || 'a site'}`),
  run_command: (x) => `${x.refused ? 'was refused the command' : x.failed ? 'could not run' : x.timed_out ? 'ran out of time with' : 'ran'} ${clipText(x.command || 'a command', 120)}`,
  finding_posted: (x) => `posted ${x.finding_id || 'a finding'}`,
  task_completed: (x) => (x.status === 'failed' ? `gave up on ${x.task_id}` : `finished ${x.task_id || 'a task'}`),
  task_auto_completed: (x) => `finished ${x.task_id || 'a task'}`,
  task_dropped: (x) => `dropped ${x.task_id || 'a task'}`,
  task_released: (x) => `let go of ${x.task_id || 'a task'}`,
  goal_finished: () => 'declared the goal met',
  goal_proposed: () => 'proposed an answer',
  goal_approved: () => 'approved the answer',
  goal_rejected: () => 'sent the answer back',
  report_updated: (x) => `updated the report${x.version ? ` (version ${x.version})` : ''}`,
};
const QUIET = new Set(['run_started', 'run_ended', 'planner_woken', 'runner_heartbeat', 'session_created', 'session_started', 'session_ended', 'runner_launched', 'goal_posted',
  'goal_added', 'goal_deleted', 'goal_started', 'goal_ended']);

// durWords says a Go duration as a limit: "10m0s" is "10-minute".
export function durWords(s) {
  const m = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+(?:\.\d+)?)s)?$/.exec(String(s || ''));
  if (!m || !s) return '';
  const hh = +(m[1] || 0), mm = +(m[2] || 0), ss = +(m[3] || 0);
  if (hh && !mm && !ss) return `${hh}-hour`;
  if (!hh && mm && !ss) return `${mm}-minute`;
  if (!hh && !mm && ss) return `${ss}-second`;
  return `${hh ? hh + 'h ' : ''}${mm ? mm + 'm ' : ''}${ss ? ss + 's' : ''}`.trim();
}

// actionWords turns a recorded action into plain words: a run that ended on
// a limit says which limit, never the internal reason or error text.
export function actionWords(s, role, cfg) {
  const m = /^run ended: ?(\w*)/.exec(s || '');
  if (!m) return s || '';
  const rc = (cfg && cfg[role]) || {};
  switch (m[1]) {
    case 'completed': return 'finished its run';
    case 'max_duration': return `stopped: reached its ${durWords(rc.max_duration) || 'time'} limit`;
    case 'max_turns': return `stopped: reached its limit of ${rc.max_turns ? rc.max_turns + ' turns' : 'turns'}`;
    case 'cancelled': return 'stopped when the session was stopped';
    case 'error': return 'stopped by an error (Look inside for the details)';
    case '': return 'its run ended';
    default: return 'stopped: ' + endingWords(m[1]);
  }
}

// nowRows is one row per agent: what it is on, since when, and the last
// thing it did on the board. A working agent either holds the model call
// (in_call) or waits its turn for it.
function nowRows(d) {
  const cfg = d.session.config || {};
  const roleKey = (r) => (r === 'planner' || r === 'reviewer' ? r : 'worker');
  if (Array.isArray(d.now)) {
    return d.now.map((n) => {
      let state = n.state || '';
      if (state === 'working' && n.in_call === true) state = 'calling';
      else if (state === 'working' && (n.queued === true || (n.queued === undefined && n.in_call === false))) state = 'queued';
      return { agent: n.agent, role: n.role, state, run: n.run || '',
        what: n.state === 'finished' && n.title ? `${n.task_id ? n.task_id + ': ' : ''}${firstLine(n.title)}`
          : [n.doing !== n.state ? n.doing : '', n.title ? firstLine(n.title) : ''].filter(Boolean).join(': ') || (n.task_id || ''),
        since: n.since || '', last: n.stop || n.stopped || n.end_words || actionWords(n.last_action, roleKey(n.role), cfg), lastAt: n.last_at || '' };
    });
  }
  const titles = new Map(d.tasks.map((t) => [t.id, t.title]));
  const waiting = new Map();
  for (const x of d.decisions || []) if (x.status === 'pending') if (x.task) waiting.set(x.task, x.id);
  const A = new Map();
  const get = (name) => { if (!A.has(name)) A.set(name, { agent: name, role: '', run: '', open: false, what: '', task: '', since: '', last: '', lastAt: '' }); return A.get(name); };
  for (const e of d.events) {
    if (!e.agent || e.agent === 'runner' || e.agent === 'chat') continue;
    const a = get(e.agent);
    const x = e.data || {};
    if (e.type === 'run_started') {
      a.role = x.role || a.role; a.run = e.run; a.open = true; a.since = e.at; a.task = x.task_id || '';
      a.what = x.task_id ? `${x.task_id}: ${titles.get(x.task_id) || ''}` : x.wake ? `planning, wake ${x.wake}` : x.closing ? 'writing the closing report' : x.role || '';
    } else if (e.type === 'run_ended') {
      if (e.run === a.run) { a.open = false; a.since = e.at; a.last = actionWords('run ended: ' + (x.reason || ''), roleKey(a.role), cfg); a.lastAt = e.at; }
    } else if (!QUIET.has(e.type)) {
      const f = EVENT_WORDS[e.type];
      a.last = f ? f(x) : e.type.replace(/_/g, ' ');
      a.lastAt = e.at;
    }
  }
  return [...A.values()].map((a) => {
    let state = a.open ? 'working' : d.ended ? 'finished' : a.role === 'planner' ? 'asleep' : 'idle';
    let what = a.what;
    if (a.open && a.task && waiting.has(a.task)) { state = 'waiting'; what = `${a.task}: waiting on decision ${waiting.get(a.task)}`; }
    if (!a.open) what = !a.what ? 'no task yet' : a.role === 'planner' ? `last: ${a.what}` : `finished ${a.task || a.what}`;
    return { agent: a.agent, role: a.role, state, run: a.run, what, since: a.since, last: a.last, lastAt: a.lastAt };
  });
}

const STATE_ORDER = { calling: 0, working: 1, queued: 2, waiting: 3, idle: 4, asleep: 4, finished: 5 };
const STATE_WORDS = { calling: 'has the model call', queued: 'waiting its turn', waiting: 'waiting for you' };
const agentOrder = (a) => (a.role === 'planner' || a.agent === 'planner' ? '0' : a.role === 'reviewer' ? '2' : '1') + a.agent.replace(/(\d+)/, (m) => m.padStart(4, '0'));

function nowList(rows) {
  rows.sort((a, b) => (STATE_ORDER[a.state] ?? 6) - (STATE_ORDER[b.state] ?? 6) || agentOrder(a).localeCompare(agentOrder(b)));
  return h('div', { class: 'wk-now' }, rows.map((r) => h('div', { class: 'wk-nrow st-' + r.state },
    h('span', { class: 'wk-dot', 'aria-hidden': 'true' }),
    h('b', { class: 'wk-agent' }, r.agent),
    h('span', { class: 'wk-state' }, STATE_WORDS[r.state] || r.state),
    h('span', { class: 'wk-what', title: r.what }, r.what),
    h('span', { class: 'wk-since', title: r.since ? whenFull(r.since) : '' }, ['working', 'calling', 'queued', 'waiting'].includes(r.state) ? since(r.since) : r.since ? 'since ' + clock(r.since) : ''),
    h('span', { class: 'wk-last', title: r.last ? `${r.last}${r.lastAt ? ' at ' + clock(r.lastAt) : ''}` : '' }, r.last),
    r.run ? lookBtn(r.run, `Inspect ${r.agent}'s ${r.state === 'finished' || r.state === 'idle' ? 'last' : 'current'} run`) : h('span'))));
}

function nowSummary(rows) {
  if (!rows.length) return 'no agent has started yet';
  const counts = {};
  for (const r of rows) counts[r.state] = (counts[r.state] || 0) + 1;
  return `${plural(rows.length, 'agent')}: ` + Object.entries(counts).sort((a, b) => (STATE_ORDER[a[0]] ?? 6) - (STATE_ORDER[b[0]] ?? 6))
    .map(([k, n]) => `${n} ${STATE_WORDS[k] || k}`).join(', ');
}

function nowSection(d, kind) {
  const rows = nowRows(d);
  return fold('now', d.ended ? 'Who did what' : 'Who is doing what', nowSummary(rows), secOpen(kind, 'now', kind === 'running'), () => nowList(rows), { cls: 'wk-nowsec' });
}

// ---------- (f) give a direction, (g) the brief ----------
function directionsSection(d, kind) {
  const list = d.directions || [];
  const canWrite = S.write && !d.ended;
  const summary = list.length ? `${plural(list.length, 'direction')} given` : canWrite ? 'tell the team to change course, replan, cancel or reopen a task' : 'none given';
  return fold('directions', canWrite ? 'Give a direction' : 'Directions', summary, secOpen(kind, 'directions', false), () => directionsView(d, pieceOpts()) || h('div', { class: 'dnote' }, 'None given.'));
}

function briefSection(d, kind) {
  const b = d.brief && d.brief.recorded !== false ? d.brief : null;
  const crit = b && b.success_criteria ? b.success_criteria.length : 0;
  const summary = b ? (crit ? `${plural(crit, 'success criterion', 'success criteria')}, models, tools, scope and limits, as agreed before work started` : 'models, tools, scope and limits, as agreed before work started')
    : 'no brief was recorded for this session';
  return fold('brief', 'Brief', summary, secOpen(kind, 'brief', false), () => briefView(d));
}

// ---------- a chat that posted no goal ----------
function chatView(g) {
  const c = W.conv;
  const last = c && c.turns.length ? c.turns[c.turns.length - 1] : null;
  return [h('h1', { class: 'wk-title' }, g.title),
    h('div', { class: 'wk-origin' }, `A conversation with the chat agent, ${plural(g.turns || 1, 'turn')}. It did not create a session, so there is no board. The conversation is in the chat on the left.`),
    fold('answer', 'Answer', last ? 'the chat agent\'s last reply' : '', true, () => [
      last ? h('div', { class: 'wk-answer md' }, last.reply ? mdNodes(last.reply, h) : (last.ended ? '(no reply text)' : 'The chat agent is still working.')) : h('div', { class: 'wk-noanswer' }, 'Loading...'),
      last ? h('div', { class: 'wk-acts' }, lookBtn(last.run, 'Inspect this turn of the chat')) : null], { fixed: true })];
}

// ---------- a goal worked by single agents ----------
function runsView(g) {
  const n = g.starts.length;
  const policies = new Set(g.starts.map((s) => s.policy));
  const out = [h('h1', { class: 'wk-title' }, g.title),
    h('div', { class: 'wk-origin' }, n > 1
      ? `Started ${n} times, one agent each, ${policies.size === n ? 'with a different policy each' : policies.size > 1 ? 'with different policies' : 'with the same settings'}. No board: each agent worked alone.`
      : `One agent, started ${whenFull(g.started)}. No board: it worked alone.`)];
  const cards = g.starts.map((s, i) => {
    const k = 'start:' + s.run;
    const open = W.open.has(k);
    const ans = W.answers.get(s.run);
    const how = !s.ended ? 'still working' : endingWords(s.terminal_reason) + (s.error ? `: ${firstLine(s.error)}` : '');
    return h('div', { class: 'wk-card wk-start', data: { open: k }, tabindex: '0', role: 'button', 'aria-expanded': open ? 'true' : 'false' },
      h('div', { class: 'wk-ch' }, h('b', null, n > 1 ? `Start ${i + 1}` : 'The agent'), h('span', { class: 'wk-st' + (s.terminal_reason === 'completed' ? ' st-done' : s.ended ? ' st-failed' : ' st-claimed') }, how),
        h('span', { class: 'wk-ct' }, `policy ${s.policy}`)),
      ans == null ? (s.ended ? h('div', { class: 'wk-cm' }, 'Loading its answer...') : null)
        : h('div', { class: 'wk-ctext' + (open ? '' : ' clip') }, ans ? (open ? ans : clipText(ans, 400)) : 'It gave no final answer.'),
      h('div', { class: 'wk-acts' }, lookBtn(s.run, `Inspect ${n > 1 ? 'start ' + (i + 1) : 'the run'}`)));
  });
  out.push(fold('answer', n > 1 ? 'Answers' : 'Answer', n > 1 ? 'one per start' : '', true, () => h('div', { class: 'wk-starts' }, cards), { fixed: true }));
  return out;
}

// ---------- keeping it current ----------
async function refresh() {
  const g = goalByKey(W.key);
  if (!g || W.busy) return;
  const key = W.key;
  W.busy = true;
  try {
    if (g.kind === 'session') {
      // An ended session is asked too, less often: a follow-on goal can be
      // added to it (from the chat, or another page).
      const starting = W.goalStarting && Date.now() - W.goalStarting < 30000;
      const stale = !W.sess || Date.now() - W.sessAt > (W.sess.ended && !starting ? 6000 : 1800);
      if (stale) {
        let changed = !W.sess;
        if (!changed) changed = (await api(`/api/board/sessions/${enc(g.session)}/version`)).version !== W.sessVer;
        if (changed) {
          const d = await api(`/api/board/sessions/${enc(g.session)}`);
          if (W.key !== key) return;
          W.sess = d; W.sessVer = d.version; W.err = null;
          W.sessAt = Date.now();
          draw();
        } else {
          W.sessAt = Date.now();
        }
      }
    } else if (g.kind === 'chat') {
      const last = W.conv && W.conv.turns.length ? W.conv.turns[W.conv.turns.length - 1] : null;
      if (!W.conv || W.convFor !== g.conversation || (last && !last.ended && Date.now() - W.convAt > 1800)) {
        const c = await api(`/api/chat/conversations/${enc(g.conversation)}`);
        if (W.key !== key) return;
        W.conv = c; W.convFor = g.conversation; W.convAt = Date.now(); W.err = null;
        draw();
      }
    } else {
      for (const s of g.starts) {
        if (!s.ended || W.answers.has(s.run)) continue;
        const d = await api(`/api/runs/${enc(s.run)}`);
        W.answers.set(s.run, d.run.final_text || '');
        if (W.key === key) draw();
      }
    }
  } catch (e) {
    if (W.key === key) { W.err = e.message; draw(); }
  } finally {
    W.busy = false;
  }
}

// A new conversation sent from the chat column: once its goal is in the
// list, the page (and its address) moves to it, unless the person has gone
// elsewhere since sending. The chat already shows the conversation, so it
// is not pointed at it again.
S.onChatStarted = async (run, from) => {
  for (let i = 0; i < 10; i++) {
    if (S.mode !== 'work' || S.groupId || S.goal !== from) return;
    await loadGoals();
    const g = (S.goals || []).find((x) => x.key === 'chat:' + run || (x.turn_runs || []).includes(run));
    if (g) {
      if (S.goal !== from || g.key === S.goal) return;
      if (g.kind === 'chat') W.chatKey = g.key;
      goWork(g.key);
      return;
    }
    await new Promise((r) => setTimeout(r, 1500));
  }
};

// renderWaiting shows the count of decisions waiting on the person in the
// browser tab's title (the mode bar shows it too, modes.js).
export function renderWaiting() {
  const n = waitingTotal();
  const base = document.title.replace(/^\(\d+ waiting\) /, '');
  document.title = n ? `(${n} waiting) ${base}` : base;
  if ($('#workPane') && S.mode === 'work' && !S.groupId) renderSessions();
}

setInterval(() => {
  const pane = $('#workPane');
  if (!pane || S.mode !== 'work' || S.groupId || pane.hidden) return;
  refresh();
  if (W.sess) refreshAdvice(W.sess);
  // Running sessions show how long agents have been on their tasks: only
  // the agents' list and what else says a time are redrawn.
  if (W.sess && !W.sess.ended) {
    const old = pane.querySelector('.wk-nowsec .wk-now');
    if (old) old.replaceWith(nowList(nowRows(W.sess)));
    tick();
  }
}, 2000);

// Settings being edited are saved before the page goes.
window.addEventListener('beforeunload', () => { if (W.set && W.set.dirty.size) saveSettings(W.set); });
