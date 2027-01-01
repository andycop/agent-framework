// Chat tab: conversations with the chat agent. Each user message is one
// chat run continuing the previous one; a turn that posted a goal links to
// its board session. In write mode an input sends the next message, which
// launches "af chat" through the viewer's launcher (one job at a time).
//
// Like the Board tab, this tab does not need a run to be selected and draws
// itself. Messages and replies are untrusted text: only placed with
// textContent (h()).
import { $, h, S, registerTab, api, apiSend, session, enc, when, whenFull, dur, firstLine, clipText } from './core.js';
import { navigateRun } from './runs.js';
import { showSession, ESCALATION_TEXT } from './board.js';
import { limitMessage, adviceNote, loadEndpoints, modelPicker } from './write.js';
import { endpointByName, modelIds } from './modelpick.js';
import { mdNodes } from './md.js';
import { siteRequest, siteOutcome } from './web.js';

const C = {
  list: null, listErr: null, listAt: 0,
  run: null, // the latest turn of the conversation shown; null for a new one
  picked: false,
  conv: null, err: null, sendErr: null,
  // pending: the message just sent, shown at once until the record has its
  // turn: {message, raw, since, sending (no answer from the server yet),
  // jobId, run (once the job reports it)}.
  pending: null,
  busyDrawn: null, // what the buttons were last drawn for (busySig)
  // Following the conversation: stick scrolls to the end on the next draw;
  // unseen is set when something arrived while the person had scrolled up.
  // pinned: the person is at the end, so a resize keeps them there.
  stick: true, unseen: false, lastSig: null, focusMsg: false, pinned: true,
  draft: '', root: '', workers: '', decomposition: '',
  // wake and visibility: the planner's wake rule and what workers see of
  // the board; '' sends nothing, so the server defaults apply
  // (on_completion, all).
  wake: '', visibility: '',
  write: false,
  // Endpoint and models for a new conversation: eps is the /api/endpoints
  // answer (undefined until asked for, null when unavailable).
  eps: undefined, endpoint: '', model: '', roles: { planner: '', worker: '', reviewer: '' },
  // The brief of goals the next message posts: success criteria (one per
  // line), extra kinds of thing that come back to the person (the defaults
  // always do), and how long a question waits, in minutes ('' = default).
  criteria: '', escalate: new Set(), wait: '', unanswered: 'hold', briefOpen: false,
  // review: whether a reviewer checks the criteria. null is the default
  // (yes when the goal has criteria); true or false once the person ticks.
  review: null,
  // Answers being chosen for pending decisions, by "session/id".
  answers: new Map(),
};

// The kinds that come back to the person whatever is chosen
// (board.DefaultEscalation), and the ones a message may add.
const ESC_DEFAULT = ['planner_decision', 'task_failed', 'gate_ask'];
const ESC_EXTRA = ['worker_decision'];

const ROLES = [['planner', 'Planner'], ['worker', 'Workers'], ['reviewer', 'Reviewer']];

// The first ask can fail when the page opened on a one-time address and has
// no session yet, so load() asks again until the answer is in.
let writeKnown = false;
const refreshWrite = () => session().then((s) => {
  writeKnown = true;
  if (C.write !== !!s.write) { C.write = !!s.write; if (shown()) draw(); }
}).catch(() => {});
refreshWrite();

// The chat draws into the element mountChat gave it (Work mode), else into
// the Chat tab's view while that tab is shown.
let mountEl = null;
const mounted = () => !!(mountEl && mountEl.isConnected);
const shown = () => mounted() || S.tab === 'chat';
const viewEl = () => (mounted() ? mountEl : $('#view-chat'));

// mountChat draws the chat into el and keeps it current (polling) until
// unmountChat, whatever tab is shown. run is the conversation's latest
// turn to show, or null for a new conversation; undefined keeps the one
// shown. Mounted, the chat has no conversation picker of its own. With
// o.same, run is a later turn of the conversation already shown: the turns
// shown and the reading position stay.
export function mountChat(el, run, o = {}) {
  mountEl = el;
  if (run && o.same && run !== C.run && C.conv) {
    C.run = run; C.picked = true;
  } else if (run !== undefined && run !== C.run) {
    C.run = run || null; C.picked = true; C.conv = null; C.err = null; C.sendErr = null;
    C.stick = true; C.unseen = false; C.lastSig = null;
  }
  draw();
  load();
}

// chatInfo is what the host (Work) needs to know before pointing the chat
// elsewhere: the conversation shown (its latest turn and all its turns),
// whether a message is half written or on its way, and the job of a
// message it sent itself.
export function chatInfo() {
  return {
    run: C.run, turns: C.conv ? C.conv.turns.map((t) => t.run) : [],
    typing: !!(C.draft && C.draft.trim()), pending: !!C.pending, jobId: C.pending ? C.pending.jobId || null : null,
  };
}

export function unmountChat() {
  mountEl = null;
}
const drawn = () => { const v = viewEl(); return !!(v && v.querySelector('.ch-root')); };

async function loadList() {
  try {
    C.list = (await api('/api/chat/conversations?limit=100')).conversations;
    C.listErr = null;
  } catch (e) {
    C.listErr = e.message;
  }
  C.listAt = Date.now();
}

let loading = false;
async function load() {
  if (!writeKnown) refreshWrite();
  if (C.write && !C.folders && !(C.foldersFailedAt && Date.now() - C.foldersFailedAt < 30000)) {
    C.folders = [];
    api('/api/launch/options').then((o) => {
      C.folders = o.corpus || [];
      if (typeof o.root_needed === 'boolean') C.rootNeeded = o.root_needed;
      // The folder last used, when the server still allows it.
      if (!C.root) { const last = lastRoot(); if (C.folders.some((f) => f.path === last)) C.root = last; }
      if (shown() && !C.run) draw();
    }).catch(() => { C.folders = null; C.foldersFailedAt = Date.now(); });
  }
  if (loading) return;
  loading = true;
  try {
    if (!C.list || Date.now() - C.listAt > 5000) await loadList();
    // Follow a sent message: the launcher reports the run it started. The
    // message stays shown (pending) until the record has its turn, and the
    // earlier turns stay shown meanwhile.
    if (C.pending && C.pending.jobId && !C.pending.run) {
      const j = S.job;
      if (j && j.id === C.pending.jobId && j.runs && j.runs.length) {
        C.pending.run = j.runs[0];
        C.run = j.runs[0]; C.picked = true; C.listAt = 0;
        // A new conversation: the host (Work) moves the address to its goal.
        if (C.pending.fresh && mounted() && S.onChatStarted) S.onChatStarted(j.runs[0], C.pending.from);
      } else if (j && j.id === C.pending.jobId && j.state !== 'running') {
        C.sendErr = `af chat ended (${j.state}${j.exit_code != null ? ', exit ' + j.exit_code : ''}) before its run appeared. Your message is back in the box. Open the job for its output.`;
        if (!C.draft) C.draft = C.pending.raw;
        C.pending = null;
        draw();
      }
    }
    // The person moved to another conversation once the message had its run:
    // it is in the record there, and nothing here would ever show its turn.
    if (C.pending && C.pending.run && C.pending.run !== C.run) { C.pending = null; draw(); }
    if (!C.picked && C.list && C.list.length && !C.run) C.run = C.list[0].run;
    const last = C.conv && C.conv.turns.length ? C.conv.turns[C.conv.turns.length - 1] : null;
    const stale = C.run && (!C.conv || !last || last.run !== C.run || !last.ended ||
      last.sessions.some((x) => !x.ended) || C.conv.next.length);
    if (stale) {
      let conv;
      try {
        conv = await api(`/api/chat/conversations/${enc(C.run)}`);
      } catch (e) {
        // A turn just started may not be in the record yet: keep waiting
        // for it (two minutes) rather than showing an error.
        if (C.pending && C.pending.run === C.run && Date.now() - C.pending.since < 120000) return;
        throw e;
      }
      // A conversation shown by an earlier turn moves on to its latest turn.
      if (conv.next.length === 1 && !C.pending) { C.run = conv.next[0]; C.conv = null; loading = false; return load(); }
      let landed = false;
      if (C.pending && C.pending.run && conv.turns.some((t) => t.run === C.pending.run)) { C.pending = null; landed = true; }
      const sig = JSON.stringify(conv);
      if (landed || sig !== JSON.stringify(C.conv)) { C.conv = conv; C.err = null; draw(); }
    }
    if (C.pending && C.pending.run && C.conv && C.conv.turns.some((t) => t.run === C.pending.run)) { C.pending = null; draw(); }
    // A draft session created by the message just sent opens in the panel
    // by itself, once; the card in the conversation opens it again.
    if (C.autoSel && C.conv && mounted()) {
      const t = C.conv.turns[C.conv.turns.length - 1];
      if (t && new Date(t.started).getTime() >= C.autoSel.since) {
        const dr = t.sessions.find((x) => x.state === 'draft' || x.status === 'draft' || x.draft);
        if (dr) { C.autoSel = null; (S.showSession || showSession)(dr.id); } else if (t.ended) C.autoSel = null;
      }
    }
    if (!drawn()) draw();
  } catch (e) {
    C.err = e.message;
    draw();
  } finally {
    loading = false;
  }
}

// jobBusy: a message on its way, or the launcher's one job still running.
// busyNow: nothing can be sent now, the last turn's own end included.
const jobBusy = () => !!C.pending || !!(S.job && S.job.state === 'running');
const busyNow = () => {
  const last = C.conv && C.conv.turns.length ? C.conv.turns[C.conv.turns.length - 1] : null;
  return jobBusy() || !!(last && !last.ended);
};
const busySig = () => `${jobBusy()}|${busyNow()}`;

function tick() {
  if (!mounted() && (S.tab !== 'chat' || S.groupId)) return;
  // The job is polled apart from the conversation (write.js), so it can be
  // seen to end after the turn's end was drawn, when nothing in the
  // conversation changes any more: the buttons are drawn again then.
  if (drawn() && C.busyDrawn !== busySig()) draw();
  load();
}
setInterval(tick, 1500);
setTimeout(tick, 0);
new MutationObserver(() => {
  if (mounted()) return;
  const v = viewEl();
  if (v && !v.hidden && S.tab === 'chat' && !drawn()) { draw(); load(); }
}).observe($('#views'), { childList: true, subtree: true, attributes: true, attributeFilter: ['hidden'] });

function openRun(id) {
  (S.navigateRun || navigateRun)(id, { tab: 'timeline' });
}

function draw() {
  const view = viewEl();
  if (!view || !shown()) return;
  const focused = document.activeElement;
  const refocus = focused && view.contains(focused) && focused.dataset.k ? focused.dataset.k : null;
  const caret = refocus && 'selectionStart' in focused ? focused.selectionStart : null;
  // The conversation scrolls on its own (Work) and follows new messages:
  // it stays at the end when it was there, otherwise it keeps its place and
  // a cue says something new arrived below.
  const log = view.querySelector('.ch-log');
  const comp = view.querySelector('.ch-compose');
  const prevTop = log ? log.scrollTop : 0;
  const compTop = comp ? comp.scrollTop : 0;
  const atBottom = C.stick || !log || log.scrollTop + log.clientHeight >= log.scrollHeight - 24;
  C.stick = false;
  const sig = logSig();
  if (atBottom) C.unseen = false;
  else if (C.lastSig !== null && sig !== C.lastSig) C.unseen = true;
  C.lastSig = sig;
  C.busyDrawn = busySig();
  const root = h('div', { class: 'ch-root' + (mounted() ? ' mounted' : '') + (!C.run ? ' new' : '') }, mounted() ? head() : picker());
  if (C.err) root.append(h('div', { class: 'derr' }, C.err));
  root.append(conversation());
  root.append(C.write ? composer() : h('div', { class: 'dnote ch-ro' },
    'Read-only. To chat from here, restart with af serve --write, or use af chat in a terminal.'));
  view.replaceChildren(root);
  const nlog = view.querySelector('.ch-log');
  if (nlog) { nlog.scrollTop = atBottom ? nlog.scrollHeight : prevTop; C.pinned = atBottom; }
  const ncomp = view.querySelector('.ch-compose');
  if (ncomp) ncomp.scrollTop = compTop;
  if (C.focusMsg) {
    C.focusMsg = false;
    const ta = view.querySelector('[data-k="msg"]');
    if (ta) { ta.focus(); ta.scrollIntoView({ block: 'nearest' }); }
  } else if (refocus) {
    const el = view.querySelector(`[data-k="${refocus}"]`);
    if (el) { el.focus({ preventScroll: true }); if (caret != null && 'setSelectionRange' in el) try { el.setSelectionRange(caret, caret); } catch (e) { /* not a text field */ } }
  }
}

// logSig changes when a message or a reply arrives, or a turn ends.
function logSig() {
  const turns = C.run && C.conv ? C.conv.turns : [];
  return [C.run, turns.map((t) => `${t.run}:${(t.reply || '').length}:${t.ended ? 1 : 0}:${t.sessions.length}:${t.sessions.reduce((n, x) => n + (x.pending || []).length, 0)}`).join(','),
    C.pending ? C.pending.message : ''].join('|');
}

function picker() {
  const sel = h('select', { class: 'bd-pick', 'aria-label': 'Conversation', onchange: (e) => {
    const v = e.target.value;
    C.run = v || null; C.picked = true; C.conv = null; C.err = null; C.sendErr = null;
    C.stick = true; C.unseen = false; C.lastSig = null;
    draw(); load();
  } });
  sel.append(h('option', { value: '', selected: !C.run }, 'New conversation'));
  const list = C.list || [];
  if (C.run && !list.some((c) => c.run === C.run) && !(C.conv && C.conv.turns.some((t) => t.run === C.run))) {
    sel.append(h('option', { value: C.run, selected: true }, C.run));
  }
  const shownLatest = C.conv && C.conv.turns.length ? C.conv.turns[C.conv.turns.length - 1].run : C.run;
  for (const c of list) {
    sel.append(h('option', { value: c.run, selected: c.run === shownLatest },
      `${when(c.updated)}  ${c.turns} turn${c.turns === 1 ? '' : 's'}  ${clipText(firstLine(c.first_message), 70)}`));
  }
  return h('div', { class: 'bd-bar' }, h('span', { class: 'tbl' }, 'Conversation'), sel,
    h('span', { class: 'bd-count' }, C.listErr ? 'list unavailable: ' + C.listErr : `${list.length} conversation${list.length === 1 ? '' : 's'}`));
}

// head is the mounted chat's own header (Work): which conversation, a new
// one, and the chat agent's model. Everything else a goal needs is set on
// its session, not here.
function head() {
  const sel = h('select', { class: 'ch-conv', 'aria-label': 'Conversation', 'data-k': 'conv', onchange: (e) => pickConversation(e.target.value || null) });
  sel.append(h('option', { value: '', selected: !C.run }, 'New conversation'));
  const list = C.list || [];
  const shownLatest = C.conv && C.conv.turns.length ? C.conv.turns[C.conv.turns.length - 1].run : C.run;
  if (C.run && !list.some((c) => c.run === shownLatest)) sel.append(h('option', { value: C.run, selected: true }, 'This conversation'));
  for (const c of list) {
    sel.append(h('option', { value: c.run, selected: c.run === shownLatest },
      `${when(c.updated)}: ${clipText(firstLine(c.first_message), 60)}`));
  }
  const newBtn = h('button', { type: 'button', class: 'btn-ghost lh-btn', disabled: !C.run, title: 'Start a new conversation', onclick: () => pickConversation(null) }, 'New');
  return h('div', { class: 'ch-head' }, sel, newBtn, C.write ? modelControl() : null);
}

function pickConversation(run) {
  C.run = run; C.picked = true; C.conv = null; C.err = null; C.sendErr = null;
  C.stick = true; C.unseen = false; C.lastSig = null;
  draw(); load();
}

// modelControl is the chat agent's model: a small control in the header.
// A new conversation may choose its endpoint and model (the defaults are
// the server's); a conversation under way keeps the one it started with.
function modelControl() {
  if (C.run) return h('span', { class: 'ch-modelnote', title: 'A conversation keeps the endpoint and model it started with' }, 'model: as started');
  const label = C.model ? `model: ${clipText(C.model, 24)}` : 'model: default';
  return h('details', { class: 'ch-modelctl', open: C.modelOpen || undefined, ontoggle: (e) => { C.modelOpen = e.target.open; } },
    h('summary', { title: 'The chat agent\'s endpoint and model for this new conversation' }, label),
    h('div', { class: 'ch-modelpop' }, modelChoices({ roles: false }),
      h('div', { class: 'fn' }, 'Only the chat agent\'s own model. The team\'s models are part of each session\'s settings.')));
}

// The folder a new conversation's team may read. Until sessions are
// created as drafts (whose settings hold the folder), the send route needs
// it: with several allowed folders the person picks one above the message
// (needFolder); with one it is sent without asking. The choice is kept in
// the page's storage for the next new conversation.
const lastRoot = () => { try { return window.localStorage.getItem('af.chat.root') || ''; } catch (e) { return ''; } };
const keepRoot = (v) => { try { window.localStorage.setItem('af.chat.root', v); } catch (e) { /* storage off */ } };
// The send route still needs the folder for a new conversation (it becomes
// the draft's folder), so the list stays while the route asks for it; a
// server whose send says it does not (launch options root_needed false)
// hides it.
const needFolder = () => C.write && !C.run && (C.folders || []).length > 1 && C.rootNeeded !== false;
const FOLDER_HINT = 'Choose a folder for the team to read: the Folder list above the message.';

function folderRow() {
  const folders = C.folders || [];
  const sel = h('select', { class: 'ch-folder', 'data-k': 'root', name: 'root', 'aria-label': 'Folder',
    title: 'The folder the team may read. Until sessions have their own settings, it is chosen here.',
    onchange: (e) => { C.root = e.target.value; if (C.root) keepRoot(C.root); if (C.sendErr === FOLDER_HINT) { C.sendErr = null; draw(); } } },
  h('option', { value: '', selected: !C.root }, 'Choose a folder...'),
  folders.map((f) => h('option', { value: f.path, selected: f.path === C.root, title: f.path }, f.name)));
  return h('label', { class: 'ch-folderrow' + (C.sendErr === FOLDER_HINT ? ' bad' : '') }, h('span', { class: 'ch-folderl' }, 'Folder'), sel);
}

// seedOf is the session a copy with the board came from: chat turn session
// refs carry its id as a string; session payloads carry the seed object.
const seedOf = (x) => (typeof x.seeded_from === 'string' ? x.seeded_from : (x.seeded_from && x.seeded_from.session) || '');

// draftCard is a session the chat created as a draft: it is reviewed and
// run in the panel, and the card opens it there.
function draftCard(x) {
  return h('button', { type: 'button', class: 'ch-draft', data: { session: x.id }, title: 'Open this session to review its settings and run it',
    onclick: () => (S.showSession || showSession)(x.id) },
  // A copy with the board (the copy_session tool) says what it was copied from.
  h('span', { class: 'ch-draft-h' }, seedOf(x) ? `Copy of ${seedOf(x)} created, with its board` : 'Draft session created'), h('span', { class: 'ch-draft-g' }, clipText(firstLine(x.goal || ''), 140)),
  h('span', { class: 'ch-draft-a' }, 'Review and run'));
}

function sessionLink(x) {
  if (x.state === 'deleted') {
    return h('span', { class: 'ch-sess deleted', title: 'You deleted this draft before it ran' }, h('span', { class: 'status' }, 'draft deleted'), ' ', clipText(firstLine(x.goal || ''), 120));
  }
  if (x.state === 'draft' || x.status === 'draft' || x.draft) return draftCard(x);
  // Ended with a follow-on goal ready to run: said so, not as plain ended.
  const ready = x.state === 'ready';
  const state = ready ? 'goal ready to run' : x.outcome ? ({ goal_met: 'goal met', no_answer: 'no answer', not_approved: 'not approved' }[x.outcome] || x.outcome.replace(/_/g, ' ')) : 'running';
  return h('button', { type: 'button', class: 'ch-sess', title: 'Open this session in the Board tab', onclick: () => (S.showSession || showSession)(x.id) },
    h('span', { class: 'status ' + (ready ? 'ready' : !x.outcome ? 'running' : x.outcome === 'goal_met' ? 'ok' : x.outcome === 'no_answer' ? 'note' : 'fail') }, state),
    ' ', h('b', null, x.id), ' ', clipText(firstLine(x.goal || ''), 120));
}

// sessionBlock is a posted session's link, its success criteria, and the
// decisions it waits on, each answerable from here (write mode).
function sessionBlock(x) {
  const crit = x.success_criteria || [];
  const pend = x.pending || [];
  if (!crit.length && !pend.length) return sessionLink(x);
  return h('div', { class: 'ch-sblock' }, sessionLink(x),
    crit.length ? h('div', { class: 'ch-crit' }, h('span', { class: 'fl' }, 'What success looks like'),
      h('ol', null, crit.map((c) => h('li', null, c))),
      h('div', { class: 'dnote' }, x.review ? 'Checked by a reviewer.' : 'Not checked: the review is off for this session.')) : null,
    pend.map((d) => pendingDecision(x, d)));
}

function pendingDecision(x, d) {
  const key = `${x.id}/${d.id}`;
  const st = C.answers.get(key) || { answer: '', note: '' };
  C.answers.set(key, st);
  const about = d.task ? ` Task ${d.task} waits for it.` : '';
  const box = h('div', { class: 'ch-dec', role: 'group', 'aria-label': `Decision ${d.id}` },
    h('div', { class: 'ch-who' }, h('span', { class: 'status running' }, 'decision needed'), ' ', h('b', null, d.id), ` from ${d.asked_by}.${about}`),
    d.site ? siteRequest(d) : h('div', { class: 'ch-text' }, d.question),
    h('div', { class: 'dnote' }, d.site ? siteOutcome(d) : d.held || !d.wait_until ? `Suggested default: ${d.default}. It waits for your answer with no time limit.`
      : `Default: ${d.default}. If nobody answers by ${whenFull(d.wait_until)}, the default applies.`));
  if (!C.write) {
    box.append(h('div', { class: 'dnote' }, `Read-only viewer. Answer with: af board decide ${x.id} ${d.id} --answer "${d.default}"`));
    return box;
  }
  const name = 'chdec-' + key.replace(/[^A-Za-z0-9]/g, '-');
  box.append(h('div', { class: 'bd-dradios', role: 'radiogroup', 'aria-label': 'Your answer' }, d.options.map((o) => h('label', { class: 'bd-dradio' },
    h('input', { type: 'radio', name, value: o, checked: st.answer === o, 'data-k': name + '-' + o, onchange: () => { st.answer = o; } }), ' ', o))));
  const note = h('input', { type: 'text', maxlength: '2000', 'data-k': name + '-note', placeholder: 'Optional instruction with it, e.g. "use grep to search"',
    'aria-label': 'Note', oninput: (e) => { st.note = e.target.value; } });
  note.value = st.note;
  const busy = jobBusy();
  box.append(h('div', { class: 'ch-row' }, note, h('button', { type: 'button', class: 'btn-primary', disabled: busy,
    title: 'Records your answer, then sends your message (if any) to the chat agent, telling it the answer',
    onclick: () => {
      if (!st.answer) { C.sendErr = `Choose an answer to ${d.id} first.`; draw(); return; }
      send({ session: x.id, id: d.id, answer: st.answer, note: st.note.trim() });
    } }, 'Answer and tell the chat')));
  return box;
}

let logRO = null;
function conversation() {
  const log = h('div', { class: 'ch-log', 'aria-live': 'polite' });
  const turns = C.run && C.conv ? C.conv.turns : [];
  if (!C.run && !C.pending) {
    log.append(h('div', { class: 'empty' }, h('b', null, 'New conversation'),
      C.write ? 'Ask a question about a folder. The chat agent can post it as a goal to a planner and workers, and report back.'
        : 'Start one with af chat, or pick a conversation above.'));
  } else if (C.run && !C.conv && !C.pending) {
    log.append(h('div', { class: 'empty' }, 'Loading conversation...'));
  }
  for (const t of turns) {
    log.append(h('div', { class: 'ch-msg user' }, h('div', { class: 'ch-who' }, 'You', h('span', { class: 'ch-at', title: whenFull(t.started) }, when(t.started))),
      h('div', { class: 'ch-text' }, t.message)));
    const reply = h('div', { class: 'ch-msg agent' + (t.ended && t.reason !== 'completed' ? ' failed' : '') },
      h('div', { class: 'ch-who' }, 'Chat agent',
        t.ended ? h('span', { class: 'ch-at' }, dur(new Date(t.ended) - new Date(t.started))) : h('span', { class: 'status running' }, 'thinking'),
        h('button', { type: 'button', class: 'linkbtn', title: 'Open this turn in the Timeline tab: ' + t.run, onclick: () => openRun(t.run) }, 'open run')));
    if (t.reply) reply.append(h('div', { class: 'ch-text md' }, mdNodes(t.reply, h)));
    else if (t.ended) reply.append(h('div', { class: 'ch-text dim' }, '(no reply text)'));
    if (t.ended && t.reason !== 'completed') reply.append(h('div', { class: 'derr' }, `Ended: ${t.reason || 'unknown'}${t.error ? ': ' + t.error : ''}`));
    if (t.sessions.length) reply.append(h('div', { class: 'ch-sessions' }, t.sessions.map(sessionBlock)));
    log.append(reply);
  }
  if (C.pending) {
    const state = C.pending.sending ? 'sending' : C.pending.run ? 'sent, waiting for the record' : 'starting af chat';
    log.append(h('div', { class: 'ch-msg user pending' }, h('div', { class: 'ch-who' }, 'You', h('span', { class: 'status running' }, state)),
      h('div', { class: 'ch-text' }, C.pending.message),
      C.pending.set ? h('div', { class: 'dnote', title: 'Caps the viewer set on this af chat start' },
        'limits: ' + Object.entries(C.pending.set).map(([k, v]) => `${k} ${v}`).join(', ')) : null,
      C.pending.advisory && C.pending.advisory.over ? adviceNote(C.pending.advisory) : null));
  }
  const cue = h('button', { type: 'button', class: 'ch-newcue', hidden: !C.unseen, title: 'Scroll to the latest message',
    onclick: () => { log.scrollTop = log.scrollHeight; } }, 'New message below');
  // A scroll the person makes decides whether the log follows the end; a
  // scroll caused by a resize (the window, or the form above) does not.
  let h0 = -1, w0 = -1;
  log.addEventListener('scroll', () => {
    if (log.clientHeight !== h0 || log.clientWidth !== w0) return;
    C.pinned = log.scrollTop + log.clientHeight >= log.scrollHeight - 24;
    if (C.unseen && C.pinned) { C.unseen = false; cue.hidden = true; }
  }, { passive: true });
  if (logRO) logRO.disconnect();
  logRO = new ResizeObserver(() => {
    h0 = log.clientHeight; w0 = log.clientWidth;
    if (C.pinned) log.scrollTop = log.scrollHeight;
  });
  logRO.observe(log);
  return h('div', { class: 'ch-logwrap' }, log, cue);
}

function composer() {
  const busy = busyNow();
  const isNew = !C.run;
  const err = h('div', { class: 'derr', role: 'alert', hidden: !C.sendErr }, C.sendErr || '');
  const ta = h('textarea', { class: 'ch-input', rows: '3', 'data-k': 'msg', placeholder: isNew ? 'Your first message' : 'Your reply',
    'aria-label': 'Message', oninput: (e) => { C.draft = e.target.value; },
    onkeydown: (e) => { if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); send(); } } });
  ta.value = C.draft;
  const btn0 = h('button', { type: 'button', class: 'btn-primary', disabled: busy, onclick: () => send() }, 'Send');
  if (mounted()) {
    // Work: the message and Send only. The settings belong to the session
    // the chat creates.
    return h('div', { class: 'ch-compose bare' }, needFolder() ? folderRow() : null, ta,
      h('div', { class: 'ch-sendbar' }, err, h('div', { class: 'ch-row ch-send' },
        h('span', { class: 'dnote' }, busy ? 'Waiting for the current job to finish' : 'Ctrl+Enter sends'), btn0)));
  }
  const opts = h('div', { class: 'ch-opts' });
  if (isNew) {
    const root = h('input', { type: 'text', 'data-k': 'root', placeholder: '/path/to/folder', 'aria-label': 'Root folder',
      oninput: (e) => { C.root = e.target.value; } });
    // The folders the server allows are offered by name, so nobody has to
    // know a path inside the container; one folder alone is filled in.
    const folders = C.folders || [];
    if (!C.root && folders.length === 1) C.root = folders[0].path;
    root.value = C.root;
    const pick = folders.length ? h('select', { class: 'ch-root-pick', 'aria-label': 'Folders the team may read',
      onchange: (e) => { if (e.target.value) { C.root = e.target.value; root.value = C.root; } } },
      h('option', { value: '' }, 'Pick a folder...'),
      folders.map((f) => h('option', { value: f.path, selected: f.path === C.root }, f.name))) : null;
    opts.append(h('label', { class: 'fld ch-root-f' }, h('span', { class: 'fl' }, 'Root folder the team may read'), pick, root));
    opts.append(modelChoices());
  }
  const workers = h('select', { 'data-k': 'workers', 'aria-label': 'Workers', onchange: (e) => { C.workers = e.target.value; } },
    ['', '1', '2', '3', '4', '6', '8'].map((v) => h('option', { value: v, selected: v === C.workers }, v || 'default')));
  const decomp = h('select', { 'data-k': 'decomp', 'aria-label': 'Decomposition', onchange: (e) => { C.decomposition = e.target.value; } },
    [['', 'default (medium)'], ['coarse', 'large'], ['medium', 'medium'], ['fine', 'small']]
      .map(([v, l]) => h('option', { value: v, selected: v === C.decomposition }, l)));
  opts.append(h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'Workers'), workers),
    h('label', { class: 'fld', title: 'How large each task is. When the planner plans in rounds this is the size of each task, not how many are posted at once.' },
      h('span', { class: 'fl' }, 'Task size'), decomp));
  const wake = h('select', { 'data-k': 'wake', 'aria-label': 'When the planner is woken', onchange: (e) => { C.wake = e.target.value; } },
    [['', 'when tasks finish, in rounds (default)'], ['queue_empty', 'when no task is left (plans up front)']]
      .map(([v, l]) => h('option', { value: v, selected: v === C.wake }, l)));
  const vis = h('select', { 'data-k': 'visibility', 'aria-label': 'What workers see of the board', onchange: (e) => { C.visibility = e.target.value; } },
    [['', 'the whole board (default)'], ['own', 'their own task in full'], ['titles', 'task titles only']]
      .map(([v, l]) => h('option', { value: v, selected: v === C.visibility }, l)));
  opts.append(h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'Planner wakes'), wake),
    h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'Workers see'), vis));
  opts.append(briefFields());
  const btn = h('button', { type: 'button', class: 'btn-primary', disabled: busy, onclick: () => send() }, isNew ? 'Start' : 'Send');
  // The send row stays in view at the foot of the form, which scrolls on
  // its own when it is taller than the space it has.
  return h('div', { class: 'ch-compose' }, ta, opts,
    h('div', { class: 'ch-sendbar' }, err, h('div', { class: 'ch-row ch-send' },
      h('span', { class: 'dnote' }, busy ? 'Waiting for the current job to finish' : 'Ctrl+Enter sends'), btn)));
}

// briefFields is the brief of goals the next message posts: what success
// looks like, and what comes back to the person. The chat agent may add to
// these, never take away.
function briefFields() {
  const hasCrit = () => C.criteria.split('\n').some((l) => l.trim());
  const review = h('input', { type: 'checkbox', 'data-k': 'review', checked: C.review ?? hasCrit(),
    onchange: (e) => { C.review = e.target.checked; } });
  const crit = h('textarea', { rows: '3', 'data-k': 'criteria', placeholder: 'One plain statement per line, e.g. Names the number of errors',
    'aria-label': 'Success criteria', oninput: (e) => { C.criteria = e.target.value; if (C.review === null) review.checked = hasCrit(); } });
  crit.value = C.criteria;
  const esc = h('div', { class: 'ch-esc' },
    ESC_DEFAULT.map((k) => h('label', { class: 'ch-chk' }, h('input', { type: 'checkbox', checked: true, disabled: true }), ' ', ESCALATION_TEXT[k])),
    ESC_EXTRA.map((k) => h('label', { class: 'ch-chk' }, h('input', { type: 'checkbox', 'data-k': 'esc-' + k, checked: C.escalate.has(k),
      onchange: (e) => { if (e.target.checked) C.escalate.add(k); else C.escalate.delete(k); } }), ' ', ESCALATION_TEXT[k])));
  const wait = h('select', { 'data-k': 'wait', 'aria-label': 'How long a question waits', onchange: (e) => { C.wait = e.target.value; } },
    ['', '1', '2', '3', '5', '10'].map((v) => h('option', { value: v, selected: v === C.wait }, v ? `${v} min` : 'default (5 min)')));
  const unans = h('select', { 'data-k': 'unanswered', 'aria-label': 'When nobody answers a question', onchange: (e) => { C.unanswered = e.target.value; draw(); } },
    h('option', { value: 'hold', selected: C.unanswered === 'hold' }, 'it waits for me (default)'),
    h('option', { value: 'default_after', selected: C.unanswered === 'default_after' }, 'its default applies after a while'));
  const n = C.criteria.split('\n').filter((l) => l.trim()).length + C.escalate.size + (C.wait ? 1 : 0) + (C.review === null ? 0 : 1) +
    (C.unanswered !== 'hold' ? 1 : 0);
  return h('details', { class: 'adv ch-brief', open: n > 0 || C.briefOpen || undefined,
    ontoggle: (e) => { C.briefOpen = e.target.open; } }, h('summary', null, 'Brief for goals this message posts' + (n ? ` (${n} set)` : '')),
    h('div', { class: 'advbody' },
      h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'What success looks like'), crit),
      h('div', { class: 'fld ch-review' }, h('label', { class: 'ch-chk' }, review, ' A reviewer checks the criteria'),
        h('span', { class: 'fn' }, 'On by default when there are criteria. It adds reviewer model calls, counted in the session\'s call limit.')),
      h('div', { class: 'fld' }, h('span', { class: 'fl' }, 'Comes back to you'), esc),
      h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'When nobody answers a question'), unans),
      C.unanswered === 'hold'
        ? h('span', { class: 'fn' }, 'The question waits for you with no time limit: the task it concerns is paused and the rest goes on. ' +
          'When nothing else can go on, the session waits for you, with no model calls and its time limit paused. Answer whenever you come back.')
        : h('label', { class: 'fld' }, h('span', { class: 'fl' }, 'A question waits for your answer'), wait),
      C.unanswered === 'hold' ? null
        : h('span', { class: 'fn' }, 'When nobody answers in time, the default the agent named applies, and it is recorded that nobody answered. You can still answer it later.')));
}

// modelChoices is the endpoint and chat model of a new conversation, and
// the board roles' models on the same endpoint (blank: that endpoint's
// default model, as in the session's own settings).
// Every agent of the conversation calls that one endpoint, with its key.
function modelChoices(o = {}) {
  if (C.eps === undefined) {
    C.eps = null;
    C.epsLoading = true;
    loadEndpoints().then((e) => { C.eps = e; C.epsLoading = false; if (shown()) draw(); });
  }
  if (C.epsLoading) return h('div', { class: 'fld' }, h('span', { class: 'fl' }, 'Endpoint and model'), h('span', { class: 'dnote' }, 'Loading the endpoints...'));
  const pick = modelPicker(C.eps, {
    endpoint: C.endpoint, model: C.model, modelLabel: 'Chat model',
    onChange: () => {
      const moved = pick.endpoint() !== C.endpoint;
      C.endpoint = pick.endpoint();
      C.model = pick.model();
      if (moved) { C.roles = { planner: '', worker: '', reviewer: '' }; draw(); }
    },
  });
  C.endpoint = pick.endpoint();
  C.model = pick.model();
  const ids = modelIds(endpointByName(C.eps, C.endpoint));
  const def = ((ep) => (ep && ep.default && C.eps.default_model) || '')(endpointByName(C.eps, C.endpoint));
  const roleSel = (role, label) => {
    const sel = h('select', { 'aria-label': `${label} model`, onchange: (e) => { C.roles[role] = e.target.value; } },
      h('option', { value: '' }, def ? `default (${def})` : 'not set: choose one before you run it'),
      [...new Set([...ids, C.roles[role]].filter(Boolean))].map((m) => h('option', { value: m }, m)));
    sel.value = C.roles[role];
    return h('label', { class: 'fld' }, h('span', { class: 'fl' }, label), sel);
  };
  const roles = h('details', { class: 'adv' }, h('summary', null, 'Board role models'),
    h('div', { class: 'advbody' }, h('div', { class: 'grid4' }, ROLES.map(([r, l]) => roleSel(r, l))),
      h('span', { class: 'fn' }, 'The planner, workers and reviewer of the sessions this conversation starts, on the same endpoint.')));
  return h('div', { class: 'fld ch-model-f' }, h('span', { class: 'fl' }, 'Endpoint and chat model'), pick.el, o.roles === false ? null : roles);
}

async function send(decision) {
  const message = C.draft.trim();
  if (!message && !(decision && decision.answer)) { C.sendErr = 'Write a message first.'; draw(); return; }
  const body = { message };
  if (decision && decision.answer) body.decision = decision;
  if (C.run) body.continue = C.conv && C.conv.turns.length ? C.conv.turns[C.conv.turns.length - 1].run : C.run;
  else {
    // In Work the folder is a setting of the session; one folder the
    // server allows is still sent, for a server that wants it here.
    const folders = C.folders || [];
    if (!C.root && folders.length === 1) C.root = folders[0].path;
    if (needFolder() && !folders.some((f) => f.path === C.root.trim())) { C.sendErr = FOLDER_HINT; draw(); return; }
    if (C.root.trim()) body.root = C.root.trim();
    // A continued conversation stays on the endpoint it started on (the
    // server finds it); a new one names its endpoint and models.
    if (C.endpoint) body.endpoint = C.endpoint;
    if (C.model) body.chat_model = C.model;
    for (const [r] of ROLES) if (C.roles[r]) body[`${r}_model`] = C.roles[r];
  }
  if (C.workers) body.workers = Number(C.workers);
  if (C.decomposition) body.decomposition = C.decomposition;
  if (C.wake) body.wake_rule = C.wake;
  if (C.visibility) body.worker_visibility = C.visibility;
  const criteria = C.criteria.split('\n').map((l) => l.trim()).filter(Boolean);
  if (criteria.length) body.success_criteria = criteria;
  if (C.escalate.size) body.escalate = [...C.escalate];
  body.unanswered = C.unanswered;
  if (C.wait && C.unanswered !== 'hold') body.decision_wait_minutes = Number(C.wait);
  if (C.review !== null) body.review = C.review;
  // The message shows at once, marked as sending; a refused send puts the
  // text back in the box with the reason.
  const shown = decision && decision.answer ? `(answer to ${decision.id}: ${decision.answer})${message ? ' ' + message : ''}` : message;
  const raw = C.draft;
  C.sendErr = null;
  C.pending = { message: shown, raw, since: Date.now(), sending: true };
  C.draft = '';
  C.stick = true;
  draw();
  try {
    const res = await apiSend('POST', '/api/chat/send', body);
    C.pending = { message: shown, raw, since: C.pending ? C.pending.since : Date.now(), jobId: res.job && res.job.id, set: res.set || null, advisory: res.advisory || null,
      fresh: !body.continue, from: S.goal };
    if (!C.pending.jobId) C.pending = null; // nothing to follow
    C.autoSel = { since: Date.now() - 5000 };
    if (body.root) keepRoot(body.root);
    if (decision) C.answers.delete(`${decision.session}/${decision.id}`);
    if (res.job) S.job = res.job;
  } catch (e) {
    C.pending = null;
    if (!C.draft) C.draft = raw;
    C.sendErr = limitMessage(e); // a start limit (429 "limit") or a busy job, worded as the run and fork forms do
    // A refusal for want of a folder points at the Folder list.
    if (!body.continue && !body.root && /root|folder/i.test(e.message || '')) C.sendErr = FOLDER_HINT;
    C.focusMsg = true;
  }
  draw();
  load();
}

registerTab({
  id: 'chat',
  label: 'Chat',
  render(view) {
    if (view.id === 'view-chat') { draw(); load(); }
  },
  toolbar() {},
  legend() { return []; },
  hashParams() { return C.picked && C.run ? [['chat', C.run]] : []; },
  fromHash(p) {
    const id = p.get('chat');
    if (id && id !== C.run) { C.run = id; C.picked = true; C.conv = null; }
  },
});
