// The chat's composer after a message: it is off while the job runs and
// comes back when the job ends, whichever of the job and the conversation is
// seen to end first.
// Run with: node --test serve/jstest/
import test from 'node:test';
import assert from 'node:assert/strict';

// ---------- a small page ----------
class Node {}
class Text extends Node { constructor(t) { super(); this.textContent = String(t); } }
class El extends Node {
  constructor(tag) { super(); this.tag = tag; this.kids = []; this.attrs = {}; this.dataset = {}; this.on = {}; this.style = {}; this.className = ''; this.value = ''; }
  setAttribute(k, v) { this.attrs[k] = v; if (k === 'disabled') this.disabled = true; if (k === 'id') this.id = v; }
  addEventListener(t, fn) { this.on[t] = fn; }
  append(...k) { this.kids.push(...k); }
  appendChild(k) { this.kids.push(k); return k; }
  replaceChildren(...k) { this.kids = k; }
  get textContent() { return this.kids.map((k) => k.textContent).join(''); }
  set textContent(t) { this.kids = [new Text(t)]; }
  get isConnected() { return true; }
  contains() { return false; }
  focus() {}
  scrollIntoView() {}
  all(sel) {
    const k = /^\[data-k="(.*)"\]$/.exec(sel);
    const hit = (e) => (k ? e.attrs['data-k'] === k[1] : e.className.split(' ').includes(sel.slice(1)));
    return this.kids.flatMap((e) => (e instanceof El ? [...(hit(e) ? [e] : []), ...e.all(sel)] : []));
  }
  querySelector(sel) { return this.all(sel)[0] || null; }
  querySelectorAll(sel) { return this.all(sel); }
}
globalThis.Node = Node;
const any = new El('div');
globalThis.document = { body: any, activeElement: null, getElementById: () => null, addEventListener() {},
  querySelector: () => any, querySelectorAll: () => [], createElement: (t) => new El(t), createTextNode: (t) => new Text(t) };
globalThis.window = globalThis;
globalThis.addEventListener = () => {};
globalThis.MutationObserver = class { observe() {} };
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
globalThis.location = { hash: '#t=' + 'a'.repeat(64), pathname: '/', search: '' };
globalThis.history = { state: null, replaceState() {}, pushState() {} };
// The page's timers do not run by themselves: the test calls the chat's own.
const later = globalThis.setTimeout;
const settle = () => new Promise((r) => later(r, 20));
const every = new Map();
globalThis.setInterval = (fn, ms) => { every.set(ms, fn); return 0; };
globalThis.setTimeout = () => 0;

// ---------- a small server ----------
const turn = (run, o = {}) => ({ run, message: 'say ' + run, reply: 'answer ' + run, started: '2026-12-25T10:00:00Z', ended: '2026-12-25T10:00:04Z', reason: 'completed', error: '', sessions: [], ...o });
const sv = { job: null, convs: {}, sent: [] };
globalThis.fetch = async (path, init = {}) => {
  let b = {};
  if (path === '/api/session') b = { write: true };
  else if (path.startsWith('/api/chat/conversations?')) b = { conversations: [] };
  else if (path.startsWith('/api/chat/conversations/')) b = sv.convs[path.split('/').pop()];
  else if (path === '/api/launch/job') b = { job: sv.job };
  else if (path === '/api/launch/options') b = { corpus: [] };
  else if (path === '/api/chat/send') { sv.sent.push(JSON.parse(init.body)); b = { job: sv.job }; }
  else if (path.startsWith('/api/runs')) b = { runs: [], total: 0 };
  return b ? { ok: true, status: 200, json: async () => structuredClone(b) } : { ok: false, status: 404, json: async () => ({ error: 'no run' }) };
};

const { pollJob } = await import('../static/js/write.js');
const { mountChat } = await import('../static/js/chat.js');
const slot = new El('div');
const job = (id, state, runs) => ({ id, command: 'chat', args: [], state, exit_code: state === 'exited' ? 0 : null, runs, output: '' });
const poll = async () => { await pollJob(); await settle(); };
const chat = async () => { every.get(1500)(); await settle(); };
const sendBtn = () => slot.querySelector('.ch-send').querySelector('.btn-primary');
const note = () => slot.querySelector('.ch-send').querySelector('.dnote').textContent;
const answers = () => slot.all('.agent').length;
async function say(text) {
  slot.querySelector('[data-k="msg"]').on.input({ target: { value: text } });
  sendBtn().on.click();
  await settle();
}

const old = ['r1', 'r2', 'r3', 'r4'].map((r) => turn(r));

test('a continued conversation: the turn is seen to end before the job, and the composer comes back', async () => {
  sv.convs.r4 = { turns: old, next: [] };
  mountChat(slot, 'r4');
  await settle();
  await chat();
  assert.equal(answers(), 4);
  assert.ok(!sendBtn().disabled);

  sv.job = job('1', 'running', []);
  await say('and then?');
  assert.equal(sv.sent.at(-1).continue, 'r4');
  assert.ok(sendBtn().disabled);

  // The job names its run; its turn is in the record, not ended.
  sv.job = job('1', 'running', ['r5']);
  sv.convs.r4 = { turns: old, next: ['r5'] };
  sv.convs.r5 = { turns: [...old, turn('r5', { ended: '', reason: '', reply: '' })], next: [] };
  await poll();
  await chat();
  assert.equal(answers(), 5);
  assert.ok(sendBtn().disabled);

  // The turn has ended, and the page last heard that the job runs.
  sv.convs.r5 = { turns: [...old, turn('r5')], next: [] };
  await chat();
  assert.match(slot.textContent, /answer r5/);
  assert.ok(sendBtn().disabled);

  // The job is seen to end: nothing in the conversation changes any more.
  sv.job = job('1', 'exited', ['r5']);
  await poll();
  await chat();
  assert.equal(answers(), 5);
  assert.equal(note(), 'Ctrl+Enter sends');
  assert.ok(!sendBtn().disabled, 'the composer is still off after the job ended');
});

test('another conversation opened while a message is answered is not left waiting for it', async () => {
  sv.job = job('2', 'running', []);
  await say('one more');
  sv.job = job('2', 'running', ['r6']);
  sv.convs.r6 = null; // not in the record yet
  await poll();
  await chat();
  assert.equal(slot.all('.pending').length, 1);

  sv.convs.x1 = { turns: [turn('x1')], next: [] };
  mountChat(slot, 'x1');
  await settle();
  sv.job = job('2', 'exited', ['r6']);
  await poll();
  await chat();
  assert.match(slot.textContent, /answer x1/);
  assert.equal(slot.all('.pending').length, 0);
  assert.ok(!sendBtn().disabled, 'the composer waits for a turn of another conversation');
});
