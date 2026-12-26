// The commands a session's team ran in the box (the key "commands" of a
// session's payload; null for a session without any). A command and its output
// are what an agent wrote and what a program printed: shown as text.
import { h, clipText, whenFull } from './core.js';

const all = (c) => c.ok + c.nonzero + c.timed_out + c.refused + c.failed;

// commandsText is one line: what came of the commands.
export function commandsText(c) {
  if (!c) return '';
  const n = all(c);
  if (!n) return 'none run yet';
  const ran = c.ok + c.nonzero + c.timed_out;
  const parts = [`${ran} command${ran === 1 ? '' : 's'} run`];
  if (c.nonzero) parts.push(`${c.nonzero} ended with an error code`);
  if (c.timed_out) parts.push(`${c.timed_out} timed out`);
  if (c.refused) parts.push(`${c.refused} refused`);
  if (c.failed) parts.push(`${c.failed} failed`);
  return parts.join(', ');
}

// commandWords says what came of one command.
export function commandWords(c) {
  if (c.refused) return 'refused: ' + c.refused;
  if (c.failed) return 'failed: ' + c.failed;
  const ms = c.ms || 0;
  const took = ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`;
  return [c.timed_out ? 'timed out' : `exit ${c.exit_code}`, took, `${(c.output_bytes || 0).toLocaleString('en-GB')} bytes of output`].join(', ');
}

// Outputs opened by the person stay open when the page is drawn again.
const opened = new Set();

function output(sid, c) {
  if (!c.output) return null;
  const key = sid + '/' + c.id;
  return h('details', { class: 'bx-out', open: opened.has(key) || undefined, ontoggle: (e) => { if (e.target.open) opened.add(key); else opened.delete(key); } },
    h('summary', null, 'Output'), h('pre', null, c.output));
}

// commandsView is the counts and the table of commands, newest first.
export function commandsView(d) {
  const c = d && d.commands;
  if (!c) return null;
  const rows = [...(c.commands || [])].reverse();
  const sid = (d.session && d.session.id) || '';
  return h('div', { class: 'wb bx' },
    h('div', { class: 'dnote' }, `${c.sent} of at most ${c.max_commands} commands used, each of at most ${c.timeout_seconds} s. ` +
      `They run in a box ${d.web && d.web.commands && d.web.commands.network ? 'that reaches the listed websites and nothing else' : 'with no network'}, each worker on a private copy of the folder` +
      (c.keep ? '; the copies are kept until the app goes down.' : ', which is thrown away when the session ends.') + (c.enabled ? '' : ' This session may not run any.')),
    rows.length ? h('div', { class: 'wb-wrap' }, h('table', { class: 'wb-table' },
      h('thead', null, h('tr', null, ['When', 'Agent', 'Task', 'Command', 'What came of it'].map((t) => h('th', { scope: 'col' }, t)))),
      h('tbody', null, rows.map((x) => h('tr', { class: x.refused ? 'refused' : x.failed ? 'failed' : '' },
        h('td', null, whenFull(x.at)), h('td', null, x.agent || ''), h('td', null, x.task_id || ''),
        h('td', { class: 'wb-url bx-cmd', title: x.command }, `${x.id}  `, h('code', null, clipText(x.command || '', 300)), output(sid, x)),
        h('td', null, commandWords(x))))))) : null,
    c.truncated ? h('div', { class: 'dnote' }, `The newest ${rows.length} of ${all(c)}; af board export writes them all.`) : null);
}
