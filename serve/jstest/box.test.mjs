// The commands of a session: the line, the words for a command, the table.
import test from 'node:test';
import assert from 'node:assert/strict';

class Node {
  constructor(tag, text) { this.tag = tag; this.text = text || ''; this.kids = []; this.attrs = {}; this.on = {}; this.dataset = {}; }
  append(...ks) { this.kids.push(...ks); }
  setAttribute(k, v) { this.attrs[k] = v; }
  addEventListener(k, f) { this.on[k] = f; }
  get textContent() { return this.text + this.kids.map((k) => k.textContent).join(''); }
  all(tag) { return [...(this.tag === tag ? [this] : []), ...this.kids.flatMap((k) => k.all(tag))]; }
}
globalThis.Node = Node;
globalThis.document = { getElementById: () => null, querySelector: () => null, addEventListener() {}, createElement: (t) => new Node(t), createTextNode: (t) => new Node('#text', t) };
globalThis.window = globalThis;
globalThis.location = { hash: '', href: '' };
globalThis.addEventListener ||= () => {};
const { commandsText, commandWords, commandsView } = await import('../static/js/box.js');

const c = {
  enabled: true, max_commands: 200, timeout_seconds: 60, keep: false, sent: 3, ok: 1, nonzero: 1, timed_out: 1, refused: 1, failed: 0, truncated: false,
  commands: [
    { at: '2026-12-25T10:00:00Z', agent: 'worker-1', task_id: 'T1', id: 'C1', command: 'go test ./...', exit_code: 0, ms: 1500, output_bytes: 12345, output: 'ok <b>x</b>', sent: true },
    { at: '2026-12-25T10:01:00Z', agent: 'worker-2', id: 'C2', command: 'false', exit_code: 1, ms: 3, output_bytes: 0, sent: true },
    { at: '2026-12-25T10:02:00Z', agent: 'worker-2', id: 'C3', command: 'sleep 99', exit_code: 137, timed_out: true, ms: 60000, output_bytes: 0, sent: true },
    { at: '2026-12-25T10:03:00Z', agent: 'worker-2', id: 'C4', command: 'ls', refused: 'all used', output_bytes: 0, sent: false },
  ],
};

test('one line for what came of the commands', () => {
  assert.equal(commandsText(c), '3 commands run, 1 ended with an error code, 1 timed out, 1 refused');
  assert.equal(commandsText({ ok: 0, nonzero: 0, timed_out: 0, refused: 0, failed: 0 }), 'none run yet');
  assert.equal(commandsText(null), '');
  assert.deepEqual(c.commands.map(commandWords), ['exit 0, 1.5 s, 12,345 bytes of output', 'exit 1, 3 ms, 0 bytes of output', 'timed out, 60.0 s, 0 bytes of output', 'refused: all used']);
});

test('the view lists the commands, newest first, with the output of each to open, as text', () => {
  const v = commandsView({ session: { id: 'S1' }, commands: c });
  assert.match(v.textContent, /3 of at most 200 commands used, each of at most 60 s/);
  assert.match(v.textContent, /thrown away when the session ends/);
  assert.match(v.textContent, /in a box with no network,/);
  assert.match(commandsView({ session: { id: 'S1' }, commands: c, web: { commands: { network: true } } }).textContent, /in a box that reaches the listed websites and nothing else,/);
  const rows = v.all('tr').slice(1);
  assert.equal(rows.length, 4);
  assert.match(rows[0].textContent, /refused: all used/);
  assert.match(rows[3].textContent, /go test \.\/\.\.\./);
  assert.equal(v.all('details').length, 1);
  assert.equal(v.all('pre')[0].textContent, 'ok <b>x</b>');
  assert.equal(v.all('b').length, 0);
  assert.equal(commandsView({ commands: null }), null);
});

test('an output that was opened stays open when the page is drawn again', () => {
  const draw = () => commandsView({ session: { id: 'S2' }, commands: c }).all('details')[0];
  const d = draw();
  assert.ok(!d.attrs.open && !d.open);
  d.on.toggle({ target: { open: true } });
  assert.ok(draw().attrs.open !== undefined || draw().open);
});
