// The websites a session's team may read, the pages it asked for and the
// connections its commands made (the key "web" of a session's payload; null
// for a session without any). An address is what an agent wrote or a site
// redirected to: it is shown as text, never as a link.
import { h, S, apiSend, enc, clipText, whenFull } from './core.js';

const hhmm = (iso) => { const d = new Date(iso); return isNaN(d) ? '' : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }); };

// linked is a text with the addresses in it marked as links. They show where
// they lead and are not followed: an agent or a site wrote them.
export function linked(text) {
  return String(text || '').split(/(https?:\/\/[^\s<>"']+)/).map((p, i) => i % 2
    ? h('span', { class: 'md-link', title: 'Link (not opened from here): ' + p }, p) : p).filter(Boolean);
}

// neededBy says how many tasks need the site of a request ("" for none).
export const neededBy = (x) => (x.needed_by ? `needed by ${x.needed_by} task${x.needed_by === 1 ? '' : 's'}` : '');

// The first entry that was new when the person opened a request, by session
// and decision: its marks stay while they read it, though it has been seen.
const fresh = new Map();
const reqKey = (d, x) => `${d && d.session ? d.session.id : ''}/${x.id}`;

// siteRequest is a request for a website: the site, why, what points to it,
// small who asked, and the other tasks that need it, those new since the
// person answered marked. One from before these were apart has one reason.
export function siteRequest(x, d) {
  if (!x || !x.site) return null;
  const line = (what, text) => (text ? h('div', { class: 'sr-line' }, h('span', { class: 'sr-what' }, what + ' '), linked(text)) : null);
  const more = x.entries || [], key = reqKey(d, x);
  if (x.new_since_answer) fresh.delete(key);
  const isNew = (n, i) => n.new || i >= (fresh.has(key) ? fresh.get(key) : more.length);
  return h('div', { class: 'sr' },
    h('div', { class: 'sr-site' }, h('b', null, x.site), h('span', { class: 'sr-who' }, ' with its subdomains, for the rest of this session'),
      more.length && x.needed_by ? h('span', { class: 'sr-need' }, neededBy(x)) : null),
    line('Why:', x.why), line('Evidence:', x.evidence), line('Reason:', x.reason),
    h('div', { class: 'sr-who' }, `asked by ${x.asked_by}${x.task ? ` for task ${x.task}` : ''}`),
    more.length ? h('div', { class: 'sr-more' }, h('div', { class: 'sr-what' }, 'Also needed by'),
      more.map((n, i) => h('div', { class: 'sr-entry' + (isNew(n, i) ? ' new' : '') },
        h('div', null, h('b', null, n.task || n.agent), h('span', { class: 'sr-who' }, `${n.task ? ` ${n.agent}` : ''} at ${hhmm(n.at)}`), isNew(n, i) ? h('span', { class: 'sr-new' }, 'new') : null),
        line('Why:', n.why), line('Evidence:', n.evidence)))) : null);
}

// siteOutcome says what came of a request for a website, every answer the
// person gave in turn.
export function siteOutcome(x) {
  const said = (n) => (n ? `, saying: ${n}` : '');
  const word = (a) => (a === 'allow' ? 'allowed' : 'refused');
  switch (x.status) {
    case 'answered': {
      const last = `${word(x.answer)} by ${x.answered_by} at ${hhmm(x.answered)}${x.late && (x.answers || []).length < 2 ? ', after the team had gone on without it' : ''}${said(x.note)}`;
      const all = [...(x.answers || []).slice(0, -1).map((a) => `${word(a.answer)} by ${a.by} at ${hhmm(a.at)}${said(a.note)}`), last].join('; then ');
      return all[0].toUpperCase() + all.slice(1);
    }
    case 'defaulted': return `No answer by ${hhmm(x.defaulted_at)}: the team goes on without it. You can still answer, and it can use the site from then on.`;
    case 'cancelled': return `Never answered${x.note ? ` (${x.note})` : ''}.`;
  }
  return x.held ? 'It waits for your answer, with no time limit.' : x.wait_until ? `If nobody answers by ${hhmm(x.wait_until)}, the team goes on without it; you can still answer after that.` : '';
}

// What the person does from here, by session and host or decision:
// {sending, err}.
const doing = new Map();

// notes are what they are writing with a changed answer, by the same key.
const notes = new Map();

function act(key, label, title, path, body, done) {
  const st = doing.get(key) || {};
  return [h('button', { type: 'button', class: 'btn-ghost', title, disabled: !!st.sending, onclick: async () => {
    doing.set(key, { sending: true }); if (done) await done();
    try { await apiSend('POST', path, typeof body === 'function' ? body() : body); doing.delete(key); notes.delete(key); } catch (e) {
      doing.set(key, { err: e.code === 'busy' ? 'Another answer for this session is being recorded. Try again in a moment.' : e.message });
    }
    if (done) await done();
  } }, st.sending ? 'Recording...' : label), st.err ? h('span', { class: 'derr', role: 'alert' }, st.err) : null];
}

// siteChange lets the person give a request for a website another answer, on
// a session that runs or has ended; null where there is nothing to change, or
// where the request still has its own form for an answer.
export function siteChange(d, x, done) {
  if (!x.changeable || !S.write || (x.status === 'defaulted' && !d.ended)) return null;
  const key = reqKey(d, x), now = x.status === 'answered' ? x.answer : '';
  const label = (o) => (o === 'allow' ? (now ? 'Allow it after all' : 'Allow it') : now ? 'Withdraw it' : 'Refuse it');
  const title = (o) => (o === 'allow' ? `Lets the team read ${x.site} from now on` : `The team may no longer read ${x.site}`);
  const note = h('input', { type: 'text', class: 'sr-note', maxlength: '2000', placeholder: 'Optional: why. The team reads it.', 'aria-label': `Why, for ${x.site}`, 'data-k': `srnote-${key}`,
    oninput: (e) => { notes.set(key, e.target.value); } });
  note.value = notes.get(key) || '';
  return h('div', { class: 'sr-act' }, note, (x.options || []).filter((o) => o !== now).map((o) => act(key, label(o), title(o),
    `/api/board/sessions/${enc(d.session.id)}/decisions/${enc(x.id)}/answer`, () => ({ answer: o, note: (notes.get(key) || '').trim() }), done)),
  d.ended ? h('span', { class: 'sr-who' }, 'It holds for the goals you run in this session from now on.') : null);
}

// ---------- updated since the person answered ----------
// A request they have answered can be needed by more tasks later. Nobody
// waits for them there, so it is told apart from what waits for an answer.

// updated are the requests of a session with entries they have not seen.
export const updated = (d) => ((d && d.decisions) || []).filter((x) => x.new_since_answer > 0);

// updateLine is one of them in words: also for a row of the waiting route
// ({site, tasks, new}).
export function updateLine(x) {
  const tasks = x.tasks != null ? x.tasks : x.needed_by, n = x.new != null ? x.new : x.new_since_answer;
  return `${x.site}, ${tasks ? `now needed by ${tasks} task${tasks === 1 ? '' : 's'}` : 'asked for again'} (${n} new)`;
}

// markSeen records that the person has the entries of a request before them.
// e is what they did: a script's click is not theirs.
export async function markSeen(d, x, e, done) {
  const key = 'seen ' + reqKey(d, x);
  if (!e || !e.isTrusted || !S.write || !x.new_since_answer || (doing.get(key) || {}).sending) return;
  const n = (x.entries || []).length, first = n - x.new_since_answer;
  doing.set(key, { sending: true });
  try {
    await apiSend('POST', `/api/board/sessions/${enc(d.session.id)}/decisions/${enc(x.id)}/seen`, { entries: n });
    doing.delete(key);
    x.new_since_answer = 0; // until the session is read again
    fresh.set(reqKey(d, x), first);
  } catch (err) {
    doing.set(key, { err: err.code === 'busy' ? 'Something else is being recorded for this session. Try again in a moment.' : err.message });
  }
  if (done) await done();
}

// updatesView is the quiet notice of them; show, when given, brings a request
// on screen. null when there is none.
export function updatesView(d, done, show) {
  const list = updated(d);
  if (!list.length) return null;
  return h('div', { class: 'sr-updates' }, list.map((x) => {
    const st = doing.get('seen ' + reqKey(d, x)) || {};
    return h('div', { class: 'sr-update', data: { update: x.id } }, h('b', null, x.id), ' ', updateLine(x), ' ',
      show ? h('button', { type: 'button', class: 'linkbtn', title: 'Shows the request, with what is new marked', onclick: (e) => { show(x); markSeen(d, x, e, done); } }, 'Show it') : null,
      S.write ? h('button', { type: 'button', class: 'linkbtn', title: 'Takes this notice away until another task needs it', onclick: (e) => markSeen(d, x, e, done) }, 'Mark as seen')
        : h('span', { class: 'sr-who' }, `Read-only viewer. Mark as seen with: af board seen ${d.session.id} ${x.id}`),
      st.err ? h('span', { class: 'derr', role: 'alert' }, st.err) : null);
  }));
}

function closedSites(d, w, done) {
  if (!(w.closed || []).length) return null;
  return h('div', { class: 'wb-closed' }, h('b', null, 'Closed for failing: '), 'nothing more is sent to these in this session.',
    w.closed.map((c) => h('div', { class: 'wb-shut' }, h('b', null, c.host), ` failed ${c.failures} times in a row since ${hhmm(c.since)}, closed at ${hhmm(c.at)}${c.task_id ? ` (task ${c.task_id})` : ''} `,
      !d.ended && d.session && S.write ? act(`${d.session.id} ${c.host}`, 'Open again', `Lets the team ask ${c.host} again; its failures are counted from nought`,
        `/api/board/sessions/${enc(d.session.id)}/sites/${enc(c.host)}/reopen`, {}, done) : null)));
}

// webText is one line: the sites, and what came of the fetches.
export function webText(w) {
  if (!w) return '';
  const sites = [...new Set([...(w.sites || []), ...(w.approved || []).map((a) => a.site)])];
  const n = w.fetched + w.refused + w.failed;
  const parts = [`${sites.length} site${sites.length === 1 ? '' : 's'}`, n ? `${w.fetched} page${w.fetched === 1 ? '' : 's'} read` : 'no page read yet'];
  if (w.refused) parts.push(`${w.refused} refused`);
  if (w.failed) parts.push(`${w.failed} failed`);
  const nm = w.names || {}, ho = w.hosts || {};
  const looked = (nm.found || 0) + (nm.missing || 0) + (nm.failed || 0), checked = (ho.answered || 0) + (ho.failed || 0);
  if (looked) parts.push(`${looked} name${looked === 1 ? '' : 's'} looked up`);
  if (checked) parts.push(`${checked} host${checked === 1 ? '' : 's'} checked`);
  if (nm.refused || ho.refused) { const n = (nm.refused || 0) + (ho.refused || 0); parts.push(`${n} name${n === 1 ? '' : 's'} or host${n === 1 ? '' : 's'} refused`); };
  const c = w.commands || {};
  if (c.made) parts.push(`${c.made} connection${c.made === 1 ? '' : 's'} by commands`);
  if (c.refused) parts.push(`${c.refused} refused to commands`);
  if (c.failed) parts.push(`${c.failed} of commands failed`);
  if ((w.closed || []).length) parts.push(`${w.closed.length} closed for failing`);
  return parts.join(', ');
}

const size = (n) => n < 1e6 ? `${(n || 0).toLocaleString('en-GB')} bytes` : `${(n / 1e6).toFixed(1)} MB`;

// connectionWords says what came of one connection of a command.
export function connectionWords(c) {
  const moved = c.bytes_up || c.bytes_down ? `${size(c.bytes_down)} down, ${size(c.bytes_up)} up, ${((c.ms || 0) / 1000).toFixed(1)} s` : '';
  const what = c.refused ? 'refused: ' + c.refused : c.failed ? 'failed: ' + c.failed : 'connected';
  return [what, moved].filter(Boolean).join('; ');
}

// fetchWords says what came of one fetch.
export function fetchWords(f) {
  if (f.refused) return 'refused: ' + f.refused;
  if (f.failed) return 'failed: ' + f.failed;
  return [String(f.status || '?'), f.type, `${(f.bytes || 0).toLocaleString('en-GB')} bytes${f.cut ? ' (cut)' : ''}`].filter(Boolean).join(', ');
}

// Lists opened by the person stay open when the page is drawn again.
const opened = new Set();

// lookupWords and checkWords say what came of one call for many names or hosts.
const some = (pairs) => pairs.filter(([n]) => n).map(([n, t]) => `${n} ${t}`).join(', ');
export function lookupWords(l) {
  return some([[l.found, 'found'], [l.missing, 'do not exist'], [l.refused, 'refused'], [l.failed, 'without an answer']]) || 'nothing';
}
export function checkWords(c) {
  return some([[c.answered, 'answered'], [c.refused, 'refused'], [c.failed, 'did not answer'], [c.fetches, 'page fetches used']]) || 'nothing';
}

// webView is the sites and the table of fetches, lookups, checks and
// connections, newest first.
export function webView(d, done) {
  const w = d && d.web;
  if (!w) return null;
  const c = w.commands || {};
  const fetches = (w.fetches || []).map((f) => ({ f, at: f.at }));
  const conns = (w.connections || []).map((n) => ({ n, at: n.at }));
  const lookups = (w.lookups || []).map((l) => ({ many: l, what: 'names', words: lookupWords(l), at: l.at }));
  const checks = (w.checks || []).map((k) => ({ many: k, what: 'hosts', words: checkWords(k), at: k.at }));
  const rows = [...fetches, ...lookups, ...checks, ...conns].sort((a, b) => Date.parse(b.at) - Date.parse(a.at));
  const all = w.fetched + w.refused + w.failed;
  const net = c.network || c.made || c.refused || c.failed;
  return h('div', { class: 'wb' },
    h('div', { class: 'wb-sites' }, h('b', null, 'In the settings: '), (w.sites || []).join(', ') || 'none'),
    (w.approved || []).length ? h('div', { class: 'wb-sites' }, h('b', null, 'You allowed since: '),
      w.approved.map((a, i) => [i ? ', ' : '', h('span', { title: `Decision ${a.decision}, answered by ${a.by} at ${whenFull(a.at)}` }, `${a.site} (${a.decision})`)])) : null,
    closedSites(d, w, done),
    h('div', { class: 'dnote' }, `${w.sent} of at most ${w.max_fetches} page fetches used${w.hosts && w.hosts.fetches ? ` (${w.hosts.fetches} by checks of hosts)` : ''}` +
      `${w.names ? `, ${w.names.sent} of at most ${w.names.max_lookups} names looked up` : ''}. Each site covers its subdomains.` +
      (w.site_failures ? ` A host is closed after ${w.site_failures} failures in a row; a task may make ${w.max_site_requests_per_task} requests to one site.` : '')),
    net ? h('div', { class: 'dnote wb-net' }, `${c.network ? 'Commands may reach these sites too, and nothing else' : 'Commands may not reach them'}: ${c.sent} of at most ${c.max_connections} connections used, ` +
      `${size(c.bytes_down)} of at most ${c.max_download_mb} MB downloaded, ${size(c.bytes_up)} sent. For a connection the host and the volume are known, not what went through it.`) : null,
    rows.length ? h('div', { class: 'wb-wrap' }, h('table', { class: 'wb-table' },
      h('thead', null, h('tr', null, ['Ended', 'Agent', 'Task', 'Address', 'What came of it'].map((t) => h('th', { scope: 'col' }, t)))),
      h('tbody', null, rows.map(({ f, n, many, what, words }) => {
        if (many) {
          const key = `${what} ${many.at} ${many.run_id || ''}`;
          const list = many.rows || [], done = list.length - (many.refused || 0);
          return h('tr', { class: 'by-probe' + (!done ? ' refused' : many.failed === list.length ? ' failed' : '') },
            h('td', null, whenFull(many.at)), h('td', null, many.agent || ''), h('td', null, many.task_id || ''),
            h('td', { class: 'wb-url' }, h('details', { open: opened.has(key) || undefined, ontoggle: (e) => { if (e.target.open) opened.add(key); else opened.delete(key); } }, h('summary', null, `${list.length} ${what} ${what === 'names' ? 'looked up' + ((many.types || []).length ? ' (' + many.types.join(', ') + ')' : '') : 'checked'}`),
              list.map((r) => h('div', { class: 'dnote' }, r)))),
            h('td', null, words));
        }
        if (n) {
          return h('tr', { class: 'by-command' + (n.refused ? ' refused' : n.failed ? ' failed' : '') },
            h('td', null, whenFull(n.at)), h('td', null, n.agent || ''), h('td', null, n.task_id || ''),
            h('td', { class: 'wb-url', title: n.host }, n.host ? clipText(n.host + (n.port ? ':' + n.port : ''), 160) : '', h('div', { class: 'dnote' }, 'from a command')),
            h('td', null, connectionWords(n)));
        }
        const to = f.final_url && f.final_url !== f.url ? f.final_url : '';
        return h('tr', { class: f.refused ? 'refused' : f.failed ? 'failed' : '' },
          h('td', null, whenFull(f.at)), h('td', null, f.agent || ''), h('td', null, f.task_id || ''),
          h('td', { class: 'wb-url', title: f.url }, clipText(f.url, 160), to ? h('div', { class: 'dnote', title: to }, 'led to ' + clipText(to, 160)) : null),
          h('td', null, fetchWords(f)));
      })))) : null,
    w.truncated ? h('div', { class: 'dnote' }, `The newest ${fetches.length} of ${all}${net ? ' page fetches' : ''}; af board export writes them all.`) : null,
    w.lookups_truncated || w.checks_truncated ? h('div', { class: 'dnote' }, 'Only the newest lookups and checks are listed; af board export writes them all.') : null,
    w.connections_truncated ? h('div', { class: 'dnote' }, `The newest ${conns.length} of ${c.made + c.refused + c.failed} connections; af board export writes them all.`) : null);
}
