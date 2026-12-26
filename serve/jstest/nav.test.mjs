// Tests for the viewer's navigation state in serve/static/js/core.js:
// which moves add a browser history entry, which only rewrite the current
// one, and that the token fragment never reaches history. Also the helpers
// that tell board agents' runs apart.
// Run with: node --test serve/jstest/
import { test } from 'node:test';
import assert from 'node:assert/strict';

// A small stand-in for the browser's address and history. The page is
// opened with a token in the fragment, as af serve prints it.
const TOKEN = 'a'.repeat(64);
const entries = [];
const loc = { pathname: '/', search: '', hash: '#run=r0&t=' + TOKEN };
const setUrl = (url) => { const i = url.indexOf('#'); loc.hash = i < 0 ? '' : url.slice(i); };
globalThis.location = loc;
globalThis.history = {
  state: null,
  pushState(state, title, url) { setUrl(url); entries.push(loc.hash); },
  replaceState(state, title, url) { setUrl(url); entries[entries.length - 1] = loc.hash; },
};
entries.push(loc.hash);
const store = new Map();
const listeners = [];
let reloads = 0;
loc.reload = () => { reloads++; };
globalThis.window = {
  addEventListener(type, fn) { listeners.push([type, fn]); },
  sessionStorage: { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k) },
};
globalThis.document = { getElementById: () => null };

const C = await import('../static/js/core.js');
const { S, writeHash, applyingAddress, bootDone } = C;
const tick = () => new Promise((r) => setTimeout(r, 0));

test('the token is taken from the address and never kept in history', () => {
  assert.equal(loc.hash, '#run=r0');
  assert.equal(entries.length, 1);
  assert.ok(!entries.some((e) => e.includes('t=')));
  assert.equal(store.get('af-token'), TOKEN);
});

test('moves push entries; defaults, restores and same-task writes replace', async () => {
  // During the first load every write replaces.
  S.mode = 'inspect';
  S.runId = 'r0';
  S.tab = 'timeline';
  S.groupId = 'g1';
  writeHash();
  assert.equal(entries.length, 1);
  assert.equal(loc.hash, '#mode=experiment&run=r0&group=g1');
  bootDone();

  // Leaving the group for a run: one move, one entry, even though two
  // writes happen in the same task (as selectRun then switchTab do).
  S.groupId = null;
  S.runId = 'r1';
  writeHash();
  S.tab = 'context';
  writeHash();
  assert.equal(entries.length, 2);
  assert.equal(loc.hash, '#mode=inspect&run=r1&tab=context');
  await tick();

  // A later move is a new entry.
  S.tab = 'compare';
  writeHash();
  assert.equal(entries.length, 3);
  await tick();

  // Following the address (back, forward, a link) never adds entries.
  S.tab = 'timeline';
  applyingAddress(() => writeHash());
  assert.equal(entries.length, 3);
  assert.equal(loc.hash, '#mode=inspect&run=r1');
  await tick();

  // An explicit replace, and an unchanged view, add nothing.
  S.runId = 'r2';
  writeHash({ replace: true });
  assert.equal(entries.length, 3);
  writeHash();
  assert.equal(entries.length, 3);
  await tick();

  // The same parameters in another order are the same view.
  loc.hash = '#tab=context&run=r2&mode=inspect';
  S.tab = 'context';
  writeHash();
  assert.equal(entries.length, 3);
  assert.equal(loc.hash, '#mode=inspect&run=r2&tab=context');
  await tick();

  // Work names only its goal: the run and tab Inspect last showed are
  // left out of the address.
  S.mode = 'work';
  S.goal = 'session:S1';
  writeHash();
  assert.equal(entries.length, 4);
  assert.equal(loc.hash, '#mode=work&goal=session%3AS1');
  await tick();
  S.mode = 'inspect';
  writeHash();
  assert.equal(entries.length, 5);
  assert.equal(loc.hash, '#mode=inspect&run=r2&tab=context');
  assert.ok(!entries.some((e) => e.includes('t=') && !e.includes('tab=')));
});

test('readHash names the mode, from the address or from what it names', () => {
  const at = (h) => { loc.hash = h; return C.readHash(); };
  assert.equal(at('').mode, 'work');
  assert.equal(at('#mode=work&goal=run%3Ar1').goal, 'run:r1');
  assert.equal(at('#run=r1').mode, 'inspect'); // addresses from before the modes
  assert.equal(at('#tab=board&session=S1').mode, 'inspect');
  assert.equal(at('#run=r1&group=g1').mode, 'experiment');
  assert.equal(at('#mode=experiment&run=r1').mode, 'inspect'); // no group to show
  assert.equal(at('#mode=bogus').mode, 'work');
  loc.hash = '#mode=inspect&run=r2&tab=context';
});

test('boardTask and teamGoal read a board agent\'s own task', () => {
  const worker = 'GOAL OF THE TEAM:\nFind the ports.\n\nYOUR TASK (T2): Find default port in site config\nLook at site/config.';
  assert.deepEqual(C.boardTask(worker), { kind: 'task', id: 'T2', title: 'Find default port in site config' });
  assert.equal(C.ownTaskText(C.boardTask(worker)), 'T2: Find default port in site config');
  assert.equal(C.teamGoal(worker), 'Find the ports.');
  const planner = 'GOAL:\nFind the ports.\n\nThis is wake 2 of at most 5. Why you were woken: no task is open.';
  assert.deepEqual(C.boardTask(planner), { kind: 'wake', wake: 2 });
  assert.equal(C.ownTaskText(C.boardTask(planner)), 'planner, wake 2');
  assert.equal(C.teamGoal(planner), 'Find the ports.');
  const closing = 'GOAL:\nFind the ports.\n\nThis is the CLOSING TURN (at most 6 model calls). The limit that was reached: max_model_calls 40 reached.';
  assert.equal(C.ownTaskText(C.boardTask(closing)), 'planner, closing report');
  assert.equal(C.boardTask('Count the errors in the log'), null);
  assert.equal(C.ownTaskText(null), '');
  // Clipped before the task line: nothing to read.
  assert.equal(C.boardTask('GOAL OF THE TEAM:\nFind the po'), null);
});

test('a key pasted into the address later is taken out of history too', () => {
  // Pasting a newly printed address only changes the fragment: the browser
  // adds an entry holding the key, and core.js's hashchange listener (the
  // first one registered) must rewrite that entry at once.
  const NEW = 'b'.repeat(64);
  history.pushState(null, '', '#run=r2&t=' + NEW);
  const onHash = listeners.find(([type]) => type === 'hashchange')[1];
  let stopped = false;
  onHash({ stopImmediatePropagation() { stopped = true; } });
  assert.ok(stopped, 'later hashchange handlers must not see the key');
  assert.equal(reloads, 1);
  assert.ok(!entries.some((e) => /(^#|&)t=/.test(e)), 'no history entry holds a key: ' + entries.join(' '));
  assert.equal(store.get('af-token'), NEW);
});
