// The words for money: an estimated cost, one with no price set, none.
import test from 'node:test';
import assert from 'node:assert/strict';
globalThis.document = { getElementById: () => null, querySelector: () => null, addEventListener() {} };
globalThis.window = globalThis;
globalThis.location = { hash: '', href: '' };
globalThis.addEventListener ||= () => {};
const { usdText, costText, costTitle } = await import('../static/js/core.js');

test('a cost is worded by what is known of it', () => {
  assert.equal(usdText(64.816), '$64.82');
  assert.equal(usdText(0), '$0.00');
  assert.equal(usdText(0.004), 'less than $0.01');
  assert.equal(costText({ estimated_cost_usd: 0 }), 'cost: about $0.00');
  assert.equal(costText({ estimated_cost_usd: 0.004 }), 'cost: less than $0.01');
  const note = 'priced at the fallback rate: no price set for m';
  const un = { estimated_cost_usd: null, cost_at_fallback_rate: true, cost_usd_at_fallback_rate: 1.5, price_note: note };
  assert.equal(costText(un), 'cost: about $1.50, no price set');
  assert.ok(costTitle(un).endsWith(note));
  assert.equal(costText({ estimated_cost_usd: null }), '');
  assert.equal(costText(null), '');
});
