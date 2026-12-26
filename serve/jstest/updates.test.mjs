// A request for a website that more tasks needed after the person answered it:
// a quiet notice, apart from what waits for an answer, until they have seen it.
// Run with: node --test serve/jstest/
import test from 'node:test';
import assert from 'node:assert/strict';

class Node {
  constructor(tag, text) { this.tag = tag; this.text = text || ''; this.kids = []; this.attrs = {}; this.dataset = {}; this.on = {}; this.className = ''; }
  append(...ks) { this.kids.push(...ks); }
  setAttribute(k, v) { this.attrs[k] = v; }
  addEventListener(t, fn) { this.on[t] = fn; }
  querySelector() { return any; }
  querySelectorAll() { return []; }
  replaceChildren(...k) { this.kids = k; }
  get classList() { return { toggle() {}, add() {}, remove() {}, contains: () => false }; }
  get textContent() { return this.text + this.kids.map((k) => k.textContent).join(''); }
  set textContent(t) { this.text = String(t); this.kids = []; }
  all(cls) { return [...(this.className.split(' ').includes(cls) || this.tag === cls ? [this] : []), ...this.kids.flatMap((k) => k.all(cls))]; }
}
globalThis.Node = Node;
const any = new Node('div');
globalThis.document = { title: 'af', hidden: false, body: new Node('body'), getElementById: (id) => (id === 'noToken' ? null : any), querySelector: () => any, querySelectorAll: () => [], addEventListener() {},
  createElement: (t) => new Node(t), createTextNode: (t) => new Node('#text', t) };
globalThis.window = globalThis;
globalThis.addEventListener = () => {};
globalThis.MutationObserver = class { observe() {} };
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
globalThis.location = { hash: '#t=' + 'a'.repeat(64), pathname: '/', search: '' };
globalThis.history = { state: null, replaceState() {}, pushState() {} };
globalThis.setInterval = () => 0;
globalThis.setTimeout = () => 0;

// ---------- a small server, which keeps what the person has seen ----------
const need = (task, at) => ({ agent: 'worker-' + task[1], task, at, why: 'for ' + task, evidence: 'https://example.org/' + task });
const sv = { entries: [], atAnswer: 0, seen: 0, ended: true, posts: [], fail: null };
const session = () => {
  const from = Math.max(sv.atAnswer, sv.seen);
  return { session: { id: 'S1' }, ended: sv.ended, decisions: [{ id: 'D7', kind: 'site_request', site: 'ripe.net', why: 'w', evidence: 'e', asked_by: 'worker-1', task: 'T1', status: 'answered', answer: 'refuse',
    answered_by: 'Andy', answered: '2026-12-26T10:20:00Z', note: 'not one of ours', options: ['refuse', 'allow'], changeable: true, answers: [],
    entries: sv.entries.map((e, i) => ({ ...e, new: i >= from })), needed_by: 1 + sv.entries.length, new_since_answer: sv.entries.length - from }] };
};
globalThis.fetch = async (path, init = {}) => {
  let b = {}, status = 200;
  if (path === '/api/session') b = { write: true };
  else if (path === '/api/board/waiting') {
    const x = session().decisions[0];
    b = { total: 0, sessions: [], budget_requests: [], updated: x.new_since_answer ? [{ id: 'S1', goal: 'g', requests: [{ decision: 'D7', site: x.site, tasks: x.needed_by, new: x.new_since_answer }] }] : [] };
  } else if (path.endsWith('/seen')) {
    if (sv.fail) { status = 409; b = sv.fail; } else { sv.posts.push([path, JSON.parse(init.body)]); sv.seen = JSON.parse(init.body).entries; }
  }
  return { ok: status < 400, status, headers: { get: () => 'application/json' }, json: async () => b, text: async () => JSON.stringify(b) };
};

const { siteRequest, updatesView, updateLine } = await import('../static/js/web.js');
const { S } = await import('../static/js/core.js');
const work = await import('../static/js/work.js');
S.write = true;
S.mode = 'inspect'; // no session on screen: only what is counted
const click = async (b, isTrusted = true) => { b.on.click({ isTrusted }); for (let i = 0; i < 20; i++) await null; await new Promise((r) => setImmediate(r)); };
const button = (v, label) => v.all('button').find((b) => b.textContent === label);
const goal = { key: 'session:S1', kind: 'session', session: 'S1', running: false };

test('entries from before the answer raise no notice', async () => {
  sv.entries = [need('T2', '2026-12-26T10:15:00Z')]; sv.atAnswer = 1;
  const d = session();
  assert.equal(updatesView(d), null);
  const v = siteRequest(d.decisions[0], d);
  assert.match(v.textContent, /needed by 2 tasks.*Also needed by.*T2 worker-2 at .*Why: for T2/);
  assert.equal(v.all('sr-new').length, 0);
  await work.pollWaiting();
  assert.equal(work.updatesOf(goal).length, 0);
});

test('a new entry raises a notice, which is no prompt, on a session that has ended too', async () => {
  sv.entries.push(need('T3', '2026-12-26T10:30:00Z'), need('T4', '2026-12-26T10:31:00Z'));
  const d = session(), v = updatesView(d);
  assert.match(v.textContent, /D7 ripe\.net, now needed by 4 tasks \(2 new\)/);
  assert.equal(v.all('input').length, 0);
  assert.deepEqual(siteRequest(d.decisions[0], d).all('sr-entry').map((e) => e.className.includes('new')), [false, true, true]);
  await work.pollWaiting();
  assert.equal(work.waitingTotal(), 0);
  assert.equal(work.firstWaiting(), null);
  assert.equal(work.waitOf(goal).waiting, 0);
  assert.equal(document.title, 'af'); // the tab counts only what waits
  assert.equal(work.updatesOf(goal).map(updateLine).join(), 'ripe.net, now needed by 4 tasks (2 new)');
});

test('it is there again after a reload', () => {
  assert.match(updatesView(session()).textContent, /2 new/);
});

test('only the person takes it away', async () => {
  const d = session();
  let shown = '';
  const v = updatesView(d, null, (x) => { shown = x.id; });
  await click(button(v, 'Mark as seen'), false);
  await click(button(v, 'Show it'), false); // a script's click shows it and says nothing for them
  assert.equal(shown, 'D7');
  assert.equal(sv.posts.length, 0);
  sv.fail = { error: 'busy', code: 'busy' };
  await click(button(v, 'Mark as seen'));
  assert.match(updatesView(d).textContent, /Try again in a moment/);
  sv.fail = null;
  S.write = false;
  assert.match(updatesView(d).textContent, /af board seen S1 D7/);
  assert.equal(updatesView(d).all('button').length, 0);
  S.write = true;
});

test('opening the request clears it, and its new entries stay marked while they read', async () => {
  let d = session();
  await click(button(updatesView(d, null, () => {}), 'Show it'));
  assert.deepEqual(sv.posts, [['/api/board/sessions/S1/decisions/D7/seen', { entries: 3 }]]);
  d = session();
  assert.equal(updatesView(d), null);
  assert.deepEqual(siteRequest(d.decisions[0], d).all('sr-entry').map((e) => e.className.includes('new')), [false, true, true]);
  await work.pollWaiting();
  assert.equal(work.updatesOf(goal).length, 0);
  // One more: a new notice, for that one alone.
  sv.entries.push(need('T5', '2026-12-26T11:00:00Z'));
  d = session();
  assert.match(updatesView(d).textContent, /now needed by 5 tasks \(1 new\)/);
  assert.deepEqual(siteRequest(d.decisions[0], d).all('sr-entry').map((e) => e.className.includes('new')), [false, false, false, true]);
});
