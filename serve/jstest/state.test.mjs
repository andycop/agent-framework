// The person's view of the known state and of refused requests: how a
// difference is worded, that nothing is drawn without a refusal, and that
// what an agent can read of the page's helpers does not mention any of it.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
const el = (tag) => ({ tag, dataset: {}, style: {}, kids: [], attrs: {}, addEventListener() {}, setAttribute(k, v) { this.attrs[k] = v; }, append(...k) { this.kids.push(...k); }, appendChild(k) { this.kids.push(k); }, replaceChildren(...k) { this.kids = k; } });
globalThis.document = { getElementById: () => el('div'), querySelector: () => el('div'), querySelectorAll: () => [], addEventListener() {}, createElement: el,
  createTextNode: (t) => t };
globalThis.Node = class {};
globalThis.setInterval = () => 0; // the page's timers would keep the test running
globalThis.MutationObserver = class { observe() {} };
globalThis.window = globalThis;
globalThis.location = { hash: '', href: '', pathname: '/', search: '' };
globalThis.addEventListener ||= () => {};
const { diffText, refusedButton } = await import('../static/js/write.js');

test('a difference says what, from what to what, and who', () => {
  assert.equal(diffText({ field: 'model', what: 'changed', old: 'a', new: 'b', changed_by: 'person' }), 'model: a is now b (changed by person)');
  assert.equal(diffText({ field: 'budget_usd', what: 'added', new: '900' }), 'budget_usd added: 900 (no change of it through this page is on record)');
  assert.match(diffText({ field: 'model', what: 'removed', old: 'a' }), /^model removed: was a \(/);
  assert.match(diffText({ field: 'api_key', what: 'set' }), /^api_key set \(/);
});

test('refused requests show only when there are some', () => {
  assert.equal(refusedButton({ id: 's' }), null);
  assert.equal(refusedButton({ id: 's', refusals: 0 }), null);
  assert.ok(JSON.stringify(refusedButton({ id: 's', refusals: 14 })).includes('refused: 14'));
});

test('no helper or text for agents mentions the known state or the record of refusals', () => {
  const watched = /known[- _]?state|\bdrift(ed|s)?\b|api\/state|\/refusals|\.refusals|refusal[- _]?(record|log|list|count)|\btamper/i;
  for (const f of ['js/agent.js', 'js/afdata.js', 'js/pins.js', 'js/formfill.js', 'js/navigator.js', 'llms.txt', 'index.html']) {
    const m = watched.exec(readFileSync(new URL('../static/' + f, import.meta.url), 'utf8'));
    assert.equal(m, null, `${f}: ${m && m[0]}`);
  }
  // A Settings window that an agent opened is not the person's.
  const w = readFileSync(new URL('../static/js/write.js', import.meta.url), 'utf8');
  assert.match(w, /export function openSettingsForm\(\) \{ return openSettings\(false\); \}/);
  assert.match(w, /person \? knownStateView\(\) : null/);
});
