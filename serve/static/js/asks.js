// What the person was asked: one row per request, under the task that asked.
// An open one holds the form to answer it; an answered one says what came of
// it and, for a website, lets them change the answer. The rows are drawn in
// the task list of Summary (summary.js).
import { h, S, apiSend, enc } from './core.js';
import { mdNodes } from './md.js';
import { lit } from './filters.js';
import { ms, waits, clip, flat } from './session.js';
import { hhmm, kids, opener } from './ui.js';
import { linked, neededBy, siteRequest, siteOutcome, siteChange, markSeen, updated } from './web.js';

// How the page draws again and reads the session again, set by work.js.
export const HOST = { draw() {}, async reload() {}, rejectReason: () => '' };
const redrawn = () => { HOST.draw(); return HOST.reload(); };

const doing = new Map(); // decision id -> {answer, note, sending, err}

const marked = (text, words) => lit(text, words || '').map(([s, on]) => (on ? h('mark', null, s) : s));

// decisionForm is one decision still open for the person: what is asked, what
// happens if nobody answers, the options, a note, and Answer.
export function decisionForm(d, x) {
  const key = `${d.session.id}/${x.id}`, st = doing.get(key) || { answer: '', note: '', sending: false, err: null };
  doing.set(key, st);
  const late = x.status === 'defaulted';
  const about = !x.task ? '' : late ? ` Its default applied to task ${x.task}.` : ` Task ${x.task} waits for it.`;
  const timing = x.site ? h('div', { class: 'wk-dtime' + (late ? ' late' : x.held ? ' held' : '') }, siteOutcome(x)) : late
    ? h('div', { class: 'wk-dtime late' }, `Its default (${x.answer || x.default}) applied at ${hhmm(ms(x.defaulted_at))}. You can still answer: a different answer reopens ${x.task ? 'task ' + x.task : 'the task'} with it.`)
    : x.held ? h('div', { class: 'wk-dtime held' }, 'It waits for your answer, with no time limit.')
      : x.wait_until ? h('div', { class: 'wk-dtime' }, `If nobody answers by ${hhmm(ms(x.wait_until))}, the default (${x.default}) applies.`) : null;
  const reason = x.kind === 'review_limit' ? HOST.rejectReason(d) : '';
  const card = h('div', { class: 'wk-dcard' + (late ? ' late' : x.held ? ' held' : ''), data: { decision: x.id }, role: 'group', 'aria-label': `Decision ${x.id}` },
    h('div', { class: 'wk-ch' }, h('b', null, x.id), h('span', { class: 'wk-who' }, x.site ? 'The team wants one more website.' : `asked by ${x.asked_by}.${about}`)),
    x.site ? siteRequest(x, d) : h('div', { class: 'wk-dq' }, linked(x.question)),
    reason ? h('div', { class: 'wk-anote fail' }, h('b', null, 'The reviewer\'s last reason: '), reason) : null,
    // A review limit puts the planner's answer to the person: shown open.
    x.context && !x.site ? opener(`ctx:${key}`, 'wk-dctx', h('summary', null, x.kind === 'review_limit' ? 'The planner\'s answer the reviewer would not approve' : 'Context'),
      () => (x.kind === 'review_limit' ? h('div', { class: 'wk-ctext md' }, mdNodes(x.context.replace(/^The planner's answer:\s*/, ''), h)) : h('div', { class: 'wk-ctext' }, linked(x.context))), x.kind === 'review_limit') : null,
    timing);
  if (!S.write) {
    card.append(h('div', { class: 'wk-dopts' }, x.options.map((o) => h('span', { class: 'wk-opt' + (o === x.default ? ' chosen' : '') }, o, o === x.default ? ' (default)' : ''))),
      h('div', { class: 'dnote' }, `Read-only viewer. Answer with: af board decide ${d.session.id} ${x.id} --answer "${x.default}"`));
    return card;
  }
  card.append(h('div', { class: 'wk-dradios', role: 'radiogroup', 'aria-label': 'Your answer' }, x.options.map((o, i) => h('label', { class: 'wk-dradio' + (st.answer === o ? ' on' : '') },
    h('input', { type: 'radio', name: `wkd-${d.session.id}-${x.id}`, value: o, checked: st.answer === o, 'data-k': `dans-${x.id}-${i}`, onchange: () => { st.answer = o; st.err = null; HOST.draw(); } }),
    ' ', o, o === x.default ? h('span', { class: 'wk-def' }, ' (the default)') : null))));
  const note = h('textarea', { class: 'wk-dnote', rows: '3', maxlength: '2000', 'data-k': `dnote-${x.id}`, 'aria-label': 'Tell it what to do differently',
    placeholder: 'Optional. Anything the agent should do differently, or know, when it carries on.', oninput: (e) => { st.note = e.target.value; } });
  note.value = st.note;
  card.append(h('label', { class: 'fld wk-dnotef' }, h('span', { class: 'fl' }, 'Tell it what to do differently'), note),
    h('div', { class: 'wk-dfoot' }, h('span'),
      h('button', { type: 'button', class: 'btn-primary', disabled: st.sending, 'data-k': `dgo-${x.id}`, onclick: () => answer(d, x, st, key) }, st.sending ? 'Recording...' : late ? 'Answer late' : 'Answer')));
  if (st.err) card.append(h('div', { class: 'derr', role: 'alert' }, st.err));
  return card;
}

async function answer(d, x, st, key) {
  if (!st.answer) { st.err = 'Choose one of the options first.'; HOST.draw(); return; }
  st.sending = true; st.err = null; HOST.draw();
  try {
    await apiSend('POST', `/api/board/sessions/${enc(d.session.id)}/decisions/${enc(x.id)}/answer`, { answer: st.answer, note: st.note.trim() });
    doing.delete(key);
  } catch (e) {
    st.sending = false;
    st.err = e.code === 'busy' ? 'Another answer for this session is being recorded. Try again in a moment.' : e.message;
  }
  await HOST.reload();
}

// closedAsk is a decision that no longer waits: the request, what came of it,
// and for a website another answer.
function closedAsk(d, x) {
  const by = x.answered_by_agent ? 'answered by an agent' : x.answered_by_chat ? 'answered in the chat' : '';
  const at = x.defaulted_at ? ' at ' + hhmm(ms(x.defaulted_at)) : '';
  return h('div', { class: 'wk-dec wt-closed', data: { answered: x.id } },
    h('div', { class: 'wk-ch' }, h('b', null, x.id), h('span', { class: 'wk-who' }, x.site ? 'a website' : `asked by ${x.asked_by}`), by ? h('span', { class: 'bd-byagent' }, by) : null),
    x.site ? siteRequest(x, d) : h('div', { class: 'wk-ctext' }, linked(x.question)),
    x.context && !x.site ? opener(`ctx:${d.session.id}/${x.id}`, 'wk-dctx', h('summary', null, 'Context'), () => h('div', { class: 'wk-ctext' }, linked(x.context))) : null,
    h('div', { class: 'wk-cm' }, x.site ? siteOutcome(x) : [x.status === 'answered' ? (x.late ? `Answered after its default applied${at}: ${x.answer}` : `Answer: ${x.answer}`)
      : x.status === 'defaulted' ? `Nobody answered in time; the default applied${at}: ${x.answer}` : x.state || x.status, x.note ? ` (note: ${x.note})` : '']),
    x.site ? siteChange(d, x, redrawn) : null);
}

// askState is a request's state in words and as a class.
export function askState(d, q) {
  if (q.asks.some((x) => waits(d, x) && x.status === 'pending')) return ['need', 'needs your answer'];
  if (q.waiting) return ['need', 'the default applied; you can still answer'];
  const x = q.asks[q.asks.length - 1], word = x.site ? (x.answer === 'allow' ? 'allowed' : 'refused') : clip(flat(x.answer), 40);
  if (x.status === 'answered') return [x.site && x.answer !== 'allow' ? 'no' : '', (q.asks.some((y) => y.late) ? 'answered late: ' : 'answered: ') + word];
  if (x.status === 'defaulted') return ['', x.site ? 'timed out, refused by default' : `timed out, the default applied: ${word}`];
  if (x.status === 'cancelled') return ['', 'never answered'];
  return ['', x.state || x.status];
}

// askRow is one request as a row that opens. Opening one that was needed by
// more tasks since the person answered marks that as seen.
export function askRow(d, q, words, start) {
  const [cls, word] = askState(d, q), x = q.asks[0], need = q.asks.map(neededBy).find(Boolean);
  const head = h('summary', null, h('span', { class: 'wt-you' }, 'you'), h('b', null, marked(q.site || clip(flat(x.question), 110), words)),
    q.updated ? h('span', { class: 'wt-upd' }, `updated since you answered (${q.updated} new)`) : need && x.answer !== 'allow' ? h('span', { class: 'wt-sub' }, need) : null,
    h('span', { class: 'wt-state ' + cls }, word));
  head.addEventListener('click', (e) => { for (const y of updated(d)) if (q.asks.some((z) => z.id === y.id)) markSeen(d, y, e, redrawn); });
  const el = opener('ask:' + q.id, 'wt-ask' + (q.waiting ? ' waiting' : ''), head, () => kids(q.asks.map((y, i) => [
    i ? h('div', { class: 'wt-again' }, `Asked again${y.asked_by ? ` by ${y.asked_by}` : ''}${y.task ? ` for ${y.task}` : ''}`) : null,
    waits(d, y) ? decisionForm(d, y) : closedAsk(d, y)])), start);
  el.dataset.ask = q.id;
  return el;
}

// askLink stands under a task that needs what another task asked for first.
export const askLink = (q) => h('div', { class: 'wt-xref' }, h('b', null, q.site), h('button', { type: 'button', class: 'linkbtn', data: { ask: q.id } }, `see the request${q.task ? ` under ${q.task}` : ''}`));

