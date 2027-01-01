// The worst case of a start is advice beside Run: said, marked when it is over
// the budget, and never in the way of the one click that starts the session.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { document } from './dom.mjs';
// The page's own elements, by id: its modules look for them as they load.
for (const [, tag, id] of readFileSync(new URL('../static/index.html', import.meta.url), 'utf8').matchAll(/<(\w+)[^>]*? id="([^"]+)"/g)) {
  const el = document.createElement(tag); el.setAttribute('id', id); document.body.append(el);
}
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
const { S } = await import('../static/js/core.js');
const { adviceNote, limitMessage, advisor } = await import('../static/js/write.js');

const pane = document.getElementById('workPane');
const over = { over: true, estimate_usd: 164, text: 'Worst case about $164.00; $100.00 left of the $100.00 budget set for this server, so up to $64.00 over.' };
const sent = [];
const sv = { advisory: over };
const draft = { version: 'v1', ended: false, events: [], tasks: [], findings: [], decisions: [], runs: [], session: { id: 'S1', state: 'draft', draft: true, goal: 'g', config: {}, goals: [] } };
globalThis.fetch = async (path, init = {}) => {
  let b = {}, status = 200;
  if (path === '/api/session') b = { write: true };
  else if (path === '/api/board/waiting') b = { total: 0, sessions: [], updated: [] };
  else if (path.startsWith('/api/chat/conversations')) b = { conversations: [] };
  else if (path.startsWith('/api/launch/options')) b = { corpus: [] };
  else if (path === '/api/goals') b = { goals: S.goals, total: 1 };
  else if (path.endsWith('/settings')) b = { session: 'S1', state: 'draft', editable: true, settings: {}, groups: [], advisory: sv.advisory };
  else if (path === '/api/board/sessions/S1/run') { sent.push([init.method, path]); status = 202; b = { job: { id: '1' }, advisory: sv.advisory }; }
  else if (path === '/api/launch/preview/run') { sent.push(JSON.parse(init.body)); b = { advisory: sv.advisory }; }
  else if (path === '/api/board/sessions/S1') b = draft;
  return { ok: status < 400, status, headers: { get: () => 'application/json' }, json: async () => b, text: async () => JSON.stringify(b) };
};
const { renderWork } = await import('../static/js/work.js');
const settled = () => new Promise((r) => setTimeout(r, 30));

test('the advice is text, marked only when it is over', () => {
  assert.equal(adviceNote(null), null);
  assert.equal(adviceNote(over).className, 'start-advice over');
  assert.equal(adviceNote({ ...over, over: false }).className, 'start-advice');
  assert.equal(adviceNote(over).textContent, over.text);
});

test('a draft over the budget says so by Run, and one click starts it', async () => {
  S.write = true; S.mode = 'work'; S.goal = 'session:S1';
  S.goals = [{ key: 'session:S1', kind: 'session', session: 'S1', title: 'g', draft: true, state: 'draft', running: false, experiments: [], starts: [] }];
  renderWork(); await settled(); renderWork(); await settled();
  assert.equal(pane.querySelector('.wk-main .start-advice.over').textContent, over.text);
  assert.equal(pane.querySelector('.wk-setfoot .start-worst.over').textContent, 'worst case about $164.00, over the budget');
  const run = pane.querySelector('.wk-setfoot .wk-run');
  assert.equal(run.disabled, false);
  run.click(); await settled();
  assert.deepEqual(sent, [['POST', '/api/board/sessions/S1/run']]);
  assert.equal(document.querySelectorAll('dialog').length, 0);
});

test('a form asks for the advice as it is filled in, and shows none until it is complete', async () => {
  sent.length = 0;
  let body = () => { throw new Error('not complete'); };
  const a = advisor('/api/launch/preview/run', () => body());
  a.ask(); await new Promise((r) => setTimeout(r, 450));
  assert.deepEqual([sent.length, a.el.textContent], [0, '']);
  body = () => ({ task: 't' });
  a.ask(); a.ask(); await new Promise((r) => setTimeout(r, 450));
  assert.deepEqual(sent, [{ task: 't' }]);
  assert.equal(a.el.textContent, over.text);
});

test('a start refused by a rate limit says what is left of the starts', () => {
  const m = limitMessage({ code: 'limit', message: 'too many', limits: { starts_this_hour_left: 0, starts_left: 40, calls_left: 5, resets: 'later' } });
  assert.equal(m, 'too many. Left: 0 starts this hour, 40 in all (later).');
});
