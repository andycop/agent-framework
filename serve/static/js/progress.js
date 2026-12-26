// What a task went through, told two ways from the session's events: its
// milestones, with the work between two of them added up in one line (the
// task summary), and what each turn did, in order, with like actions next to
// each other folded into one (the detail). Nothing here touches the page.
import { ms, plural, span, siteOf, cutWords, taskOfEvent } from './session.js';

const cap = (s) => s.slice(0, 1).toUpperCase() + s.slice(1);
const WORK = { web_fetch: 'page', web_connection: 'conn', dns_lookup: 'dns', host_check: 'check', run_command: 'cmd' };

// okPage: a page that came back. okConn: a connection that was made and, where
// the reply code is known, got a good reply. Unknown is not called a success.
const okPage = (x) => !x.refused && !x.failed && x.status >= 200 && x.status < 400;
const badConn = (x) => !!(x.refused || x.failed || (x.status && x.status >= 400));

// workLine is the work between two milestones: [main sentence, quieter detail].
export function workLine(m, buf) {
  const main = [], sub = [], pages = new Map();
  for (const x of buf.page) { const s = siteOf(m, x.url); if (!pages.has(s)) pages.set(s, []); pages.get(s).push(x); }
  for (const [s, xs] of pages) {
    const ok = xs.filter(okPage).length, away = xs.filter((x) => x.refused).length, gone = xs.length - ok - away;
    if (ok) main.push(`read ${plural(ok, 'page')} on ${s}`);
    if (away) (ok ? sub : main).push(`${plural(away, 'page')} on ${s} ${away === 1 ? 'was' : 'were'} refused`);
    if (gone) (ok ? sub : main).push(ok ? `${gone} more could not be read` : `could not read ${plural(gone, 'page')} on ${s}`);
  }
  const sum = (xs, k) => xs.reduce((n, x) => n + (Array.isArray(x[k]) ? x[k].length : x[k] || 0), 0);
  if (buf.dns.length) main.push(`looked up ${plural(sum(buf.dns, 'sent') || sum(buf.dns, 'rows'), 'name')} (${sum(buf.dns, 'found') || 'none'} exist)`);
  if (buf.check.length) main.push(`checked ${plural(sum(buf.check, 'rows'), 'host')} (${sum(buf.check, 'answered') || 'none'} answered)`);
  if (buf.cmd.length) {
    const took = sum(buf.cmd, 'ms');
    (main.length ? sub : main).push(`ran ${plural(buf.cmd.length, 'command')}${took >= 20000 ? `, ${span(took)} in all` : ''}`);
    const late = buf.cmd.filter((x) => x.timed_out).length, off = buf.cmd.filter((x) => x.refused || x.failed).length;
    if (late) sub.push(`${late} stopped at the time limit`);
    if (off) sub.push(`${off} could not be run`);
  }
  const hosts = new Map();
  for (const x of buf.conn) { const s = siteOf(m, x.host); const o = hosts.get(s) || { n: 0, bad: 0 }; o.n++; if (badConn(x)) o.bad++; hosts.set(s, o); }
  for (const [s, o] of hosts) (main.length ? sub : main).push(`${plural(o.n, 'request')} to ${s}${o.bad ? `, ${o.bad === o.n ? (o.n === 1 ? 'which failed' : 'all failed') : o.bad + ' failed'}` : ''}`);
  return [cap(main.join(', ')), sub.join('; ')];
}

const fresh = () => ({ page: [], conn: [], dns: [], check: [], cmd: [], at: null });

// stepsOf are a task's milestones: {k, at, text, sub, facts, ask, wake}.
export function stepsOf(m, t) {
  const out = [];
  let buf = fresh(), worker = null, calls = 0;
  const flush = () => { if (buf.at != null) { const [text, sub] = workLine(m, buf); if (text) out.push({ k: 'work', at: buf.at, text, sub }); } buf = fresh(); };
  const push = (k, at, text, sub, more) => out.push({ k, at, text, sub: sub || '', ...(more || {}) });
  for (const e of m.d.events || []) {
    if (taskOfEvent(e) !== t.id) continue;
    const x = e.data || {}, at = ms(e.at);
    if (WORK[e.type]) { buf[WORK[e.type]].push(x); if (buf.at == null) buf.at = at; continue; }
    const q = x.decision_id ? m.reqOf.get(x.decision_id) : null, d = q && q.asks.find((y) => y.id === x.decision_id);
    const what = d ? (d.site ? d.site : clipQ(d.question)) : '';
    switch (e.type) {
      case 'run_started': case 'run_ended': case 'task_waiting': case 'read_shortened': case 'site_needs_seen': case 'finding_retracted': continue;
      case 'task_reopened': if (x.decision_id) continue; flush(); push('take', at, 'It was opened again', ''); break;
      case 'task_calls_renewed': calls = x.calls || 0; continue;
      case 'task_added':
        flush();
        push('plan', at, t.wake ? `The planner made it${t.round ? ` in round ${t.round.n}` : ''}` : `${cap(e.agent || 'an agent')} added it`, x.calls ? `with ${x.calls} calls to spend` : '', { wake: t.wake && t.wake.id });
        break;
      case 'task_claimed': {
        flush();
        const w = x.worker || e.agent;
        push('take', at, worker == null ? `${w} took it` : w === worker ? `${w} carried on with it` : `${w} took over from ${worker}`, calls ? `with ${calls} fresh calls` : '');
        worker = w; calls = 0;
        break;
      }
      case 'task_released': flush(); push('cut', at, `Its turn ${cutWords(x.reason)}`, 'not finished, so it went back on the board'); break;
      case 'decision_needed': flush(); push('ask', at, d && d.site ? `Asked you to allow ${what}, and paused` : `Asked you: ${what}`, '', { ask: q && q.id }); break;
      case 'decision_defaulted': flush(); push('late', at, d && d.site ? `No answer in time: went on without ${what}` : `No answer in time: the default applied (${x.answer || 'none'})`, '', { ask: q && q.id }); break;
      case 'decision_answered': {
        flush();
        const said = (x.note || (d && d.note)) ? `with the note: "${x.note || d.note}"` : '', who = d && d.answered_by_agent ? 'An agent' : 'You';
        if (d && d.site) push(x.answer === 'allow' ? 'answer' : 'refused', at, `${who} ${x.answer === 'allow' ? 'allowed' : 'refused'} ${what}${x.late ? ', after the team had gone on without it' : ''}`, said, { ask: q.id });
        else push('answer', at, `${who} answered: ${x.answer || ''}${x.late ? ', after the default had applied' : ''}`, said, { ask: q && q.id });
        break;
      }
      case 'decision_cancelled': flush(); push('late', at, d && d.site ? `The request for ${what} was dropped, never answered` : 'The question was dropped, never answered', '', { ask: q && q.id }); break;
      case 'site_needed': flush(); push('ask', at, `Needs ${x.site} too`, 'added to the request already made', { ask: q && q.id }); break;
      case 'finding_posted': {
        flush();
        const last = out[out.length - 1];
        if (last && last.k === 'fact') last.facts.push(x.finding_id); else push('fact', at, '', '', { facts: [x.finding_id] });
        break;
      }
      case 'task_completed': case 'task_auto_completed':
        flush();
        if (x.status === 'failed') push('failed', at, 'Gave up: it could not do what was asked');
        else push('done', at, e.type === 'task_completed' ? 'Finished and wrote its result' : 'Finished: its last reply was taken as the result');
        break;
      case 'task_dropped': flush(); push('cut', at, 'Dropped', x.reason || ''); break;
      case 'task_invalidated': flush(); push('failed', at, `Declared invalid by ${x.by || 'the planner'}`, x.reason || ''); break;
      default: flush(); push('note', at, e.summary || cap(e.type.replace(/_/g, ' ')));
    }
  }
  flush();
  return out;
}
const clipQ = (s) => { const t = String(s || '').replace(/\s+/g, ' ').trim(); return t.length > 110 ? t.slice(0, 109) + '\u2026' : t; };

// waitedOf is how long a task was paused for the person, in ms.
export function waitedOf(t, now) {
  if (t.prog && t.prog.waited_ms != null) return t.prog.waited_ms;
  let n = 0;
  for (const q of t.asks) for (const x of q.asks) { if (x.task !== t.id) continue; const a = ms(x.created), b = ms(x.defaulted_at) || ms(x.answered) || (x.status === 'pending' ? now : null); if (a != null && b != null) n += b - a; }
  return n;
}

// tallyOf is what a task did, counted, as short phrases; [] when nothing was.
export function tallyOf(t) {
  const p = t.prog, out = [];
  if (!p) return out;
  if (p.pages && p.pages.asked) out.push([`${p.pages.read} of ${p.pages.asked}`, 'pages read']);
  if (p.names && p.names.looked_up) out.push([`${p.names.found} of ${p.names.looked_up}`, 'names found']);
  if (p.hosts && p.hosts.checked) out.push([`${p.hosts.answered} of ${p.hosts.checked}`, 'hosts answered']);
  if (p.commands && p.commands.run) out.push([`${p.commands.ok} of ${p.commands.run}`, 'commands ended well']);
  if (p.connections && p.connections.made) out.push([String(p.connections.made), p.connections.made === 1 ? 'request from commands' : 'requests from commands']);
  if (p.findings) out.push([String(p.findings), p.findings === 1 ? 'fact posted' : 'facts posted']);
  return out;
}

// isWait: a command that only sleeps (and perhaps prints a file) is waiting.
export const isWait = (c) => /^(cd \S+ && )?sleep \d+(; (echo \w+|cat \S+( 2>\/dev\/null)?))?$/.test(String(c.command || '').trim());

// actionsOf is what one turn did, in order: rows of {k, site, items}, with
// like actions next to each other in one row. A connection is recorded when
// it closes, so it goes with the command that was running when it opened.
export function actionsOf(m, run) {
  const d = m.d, web = d.web || {}, items = [];
  let conn = (web.connections || []).filter((c) => c.run_id === run);
  const hostsOf = (xs) => { const o = {}; for (const x of xs) { const s = siteOf(m, x.host); o[s] = o[s] || { n: 0, bad: 0 }; o[s].n++; if (badConn(x)) o[s].bad++; } return o; };
  for (const c of ((d.commands || {}).commands || []).filter((x) => x.run_id === run).sort((a, b) => ms(a.at) - ms(b.at))) {
    const end = ms(c.at), mine = conn.filter((x) => ms(x.at) - (x.ms || 0) < end);
    conn = conn.filter((x) => !mine.includes(x));
    const hosts = hostsOf(mine), names = Object.keys(hosts);
    items.push({ k: 'cmd', at: end, site: names.sort((a, b) => hosts[b].n - hosts[a].n)[0] || '', wait: isWait(c), x: c, hosts });
  }
  if (conn.length) items.push({ k: 'conn', at: ms(conn[0].at), site: '', x: conn, hosts: hostsOf(conn) });
  for (const x of web.fetches || []) if (x.run_id === run) items.push({ k: 'page', at: ms(x.at), site: siteOf(m, x.url), x, ok: okPage(x) });
  for (const x of web.lookups || []) if (x.run_id === run) items.push({ k: 'dns', at: ms(x.at), site: '', x });
  for (const x of web.checks || []) if (x.run_id === run) items.push({ k: 'check', at: ms(x.at), site: '', x });
  const OWN = { finding_posted: 'fact', decision_needed: 'ask', site_needed: 'ask', task_completed: 'end', task_auto_completed: 'end', task_added: 'made', read_shortened: 'read' };
  for (const e of d.events || []) if (e.run === run && OWN[e.type]) items.push({ k: OWN[e.type], at: ms(e.at), site: '', x: e.data || {} });
  const rows = [];
  for (const it of items.sort((a, b) => a.at - b.at)) {
    const g = rows[rows.length - 1];
    const joins = g && g.k === it.k && it.k !== 'ask' && it.k !== 'end' && (it.wait || g.site === it.site || (it.k === 'cmd' && g.items.every((x) => x.wait)));
    if (joins) { g.items.push(it); if (!it.wait) g.site = it.site; } else rows.push({ k: it.k, site: it.site, items: [it] });
  }
  return rows;
}
