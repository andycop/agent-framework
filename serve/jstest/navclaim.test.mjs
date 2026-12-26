// The one-time claim code (#c=) af serve opens the browser with: core.js
// takes it out of the address before anything else runs, so it never stays
// in history, and trades it once for the token.
// Run with: node --test serve/jstest/
import { test } from 'node:test';
import assert from 'node:assert/strict';

const CODE = 'c'.repeat(32);
const TOKEN = 'd'.repeat(64);
const entries = [];
const loc = { pathname: '/', search: '', hash: '#c=' + CODE };
const setUrl = (url) => { const i = url.indexOf('#'); loc.hash = i < 0 ? '' : url.slice(i); };
globalThis.location = loc;
globalThis.history = {
  state: null,
  pushState(state, title, url) { setUrl(url); entries.push(loc.hash); },
  replaceState(state, title, url) { setUrl(url); entries[entries.length - 1] = loc.hash; },
};
entries.push(loc.hash);
const store = new Map();
globalThis.window = {
  addEventListener() {},
  sessionStorage: { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k) },
};
globalThis.document = { getElementById: () => null };
const claims = [];
globalThis.fetch = async (url, init) => {
  claims.push([url, JSON.parse(init.body)]);
  return { ok: true, status: 200, json: async () => ({ token: TOKEN }) };
};

const C = await import('../static/js/core.js');

test('the claim code leaves the address at once and is traded once', async () => {
  // Removed during import, before the claim request has even answered.
  assert.equal(loc.hash, '');
  assert.deepEqual(entries, ['']);
  assert.equal(await C.tokenReady, true);
  assert.deepEqual(claims, [['/api/session/claim', { code: CODE }]]);
  assert.equal(store.get('af-token'), TOKEN);
  // Later moves never bring it back.
  C.bootDone();
  C.S.runId = 'r1';
  C.writeHash();
  assert.ok(!entries.some((e) => e.includes('c=')), entries.join(' '));
});
