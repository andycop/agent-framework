// Tests for pins (serve/static/js/pins.js): af.view.pin and
// af.view.propose, driven with a small fake DOM, and the target checks in
// afdata.js that both take.
// Run with: node --test serve/jstest/
import { test } from 'node:test';
import assert from 'node:assert/strict';
import * as D from '../static/js/afdata.js';
import { makePins } from '../static/js/pins.js';

// ---------- a fake DOM ----------
class Text { constructor(t) { this.data = String(t); } get textContent() { return this.data; } }
class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase(); this.attrs = {}; this.kids = []; this.parent = null; this.listeners = {};
    this.style = { setProperty(k, v) { this[k] = v; } }; this.hidden = false; this.value = ''; this.checked = false; this.type = 'text';
    this.rect = { left: 100, top: 100, right: 200, bottom: 130, width: 100, height: 30 };
    this.connected = true;
  }
  get isConnected() { return this.connected; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(t, fn) { (this.listeners[t] ||= []).push(fn); }
  removeEventListener(t, fn) { this.listeners[t] = (this.listeners[t] || []).filter((f) => f !== fn); }
  append(...ks) { for (const k of ks) { k.parent = this; this.kids.push(k); } }
  remove() { if (this.parent) { this.parent.kids = this.parent.kids.filter((k) => k !== this); this.parent = null; } }
  get textContent() { return this.kids.map((k) => k.textContent).join(''); }
  set textContent(t) { this.kids = [new Text(t)]; }
  getBoundingClientRect() { return this.rect; }
  // A script's click: untrusted, and allowed.
  click() { this.fire('click', false); }
  fire(type, trusted) { for (const fn of this.listeners[type] || []) fn({ type, isTrusted: trusted, target: this }); }
  all() { return [this, ...this.kids.flatMap((k) => (k instanceof El ? k.all() : []))]; }
  find(fn) { return this.all().find(fn); }
  texts() { return this.kids.flatMap((k) => (k instanceof El ? k.texts() : [k])); }
}
const made = [];
function make(tag, props, ...kids) {
  const el = new El(tag);
  made.push(el);
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v);
  }
  for (const k of kids.flat(Infinity)) {
    if (k == null || k === false) continue;
    el.append(k instanceof El ? k : new Text(k));
  }
  return el;
}

function setup(opts = {}) {
  const body = new El('body');
  const win = new El('window');
  win.innerWidth = 1200;
  win.innerHeight = 800;
  const events = [];
  const sets = [];
  const p = makePins({
    make, win, mount: (el) => body.append(el), onEvent: (e) => events.push(e),
    setValue: opts.setValue || ((pin) => { sets.push([pin.field, pin.set]); pin.el.value = String(pin.set); return ''; }),
  });
  return { p, body, win, events, sets };
}
const target = (rect) => { const t = new El('div'); if (rect) t.rect = rect; return t; };
const bubble = (body, n) => body.kids.find((k) => k.attrs['data-af-pinbubble'] === String(n));
const btn = (b, kind) => b.find((e) => e.attrs['data-pin'] === kind);

// ---------- pins ----------
test('a pin: outlined target, numbered bubble beside it with the agent name and text', () => {
  const { p, body } = setup();
  const t = target();
  assert.deepEqual(p.add({ el: t, what: 'legend', text: 'This band is the system prompt.', agent: 'Claude' }), { n: 1 });
  assert.equal(t.attrs['data-af-pin'], '1');
  assert.ok(t.style.outline && t.style.outline.includes('solid'));
  const b = bubble(body, 1);
  assert.match(b.textContent, /AI 1/);
  assert.match(b.textContent, /Claude/);
  assert.match(b.textContent, /This band is the system prompt\./);
  // Beside, not over: to the right of the target.
  assert.equal(b.style.left, '210px');
  assert.equal(b.style.top, '100px');
  assert.deepEqual(p.list(), [{ n: 1, kind: 'pin', what: 'legend', field: undefined, value: undefined, shown: true }]);
});

test('bubbles move to the left or below when there is no room, and hide off screen', () => {
  const { p, body, win } = setup();
  p.add({ el: target({ left: 1100, top: 50, right: 1190, bottom: 80, width: 90, height: 30 }), what: 'a' });
  assert.equal(bubble(body, 1).style.left, '990px', 'left of a target at the right edge (the fake bubble is 100 wide)');
  const t2 = target({ left: 0, top: 50, right: 1200, bottom: 80, width: 1200, height: 30 });
  p.add({ el: t2, what: 'wide' });
  assert.equal(bubble(body, 2).style.top, '90px', 'below a target as wide as the page');
  // Scrolled off: hidden, and listed as not on screen.
  t2.rect = { left: 0, top: -400, right: 1200, bottom: -370, width: 1200, height: 30 };
  win.fire('scroll');
  assert.equal(bubble(body, 2).hidden, true);
  assert.equal(p.list()[1].shown, false);
  assert.match(D.pinsText(p.list())[1], /not on screen now/);
});

test('a redrawn target is found again', () => {
  const { p, body, win } = setup();
  const t1 = target();
  const t2 = target({ left: 300, top: 300, right: 400, bottom: 330, width: 100, height: 30 });
  p.add({ el: t1, what: 'x', resolve: () => t2 });
  t1.connected = false;
  win.fire('resize');
  assert.equal(t2.attrs['data-af-pin'], '1');
  assert.equal(bubble(body, 1).style.left, '410px');
});

test('hostile text stays text: no markup is made from it', () => {
  made.length = 0;
  const { p, body } = setup();
  const evil = '<img src=x onerror="alert(1)"><script>alert(2)</script>';
  p.add({ el: target(), what: 'x', text: evil, agent: '<b>Mallory</b>' });
  for (const e of made) for (const k of Object.keys(e.attrs)) assert.ok(!/^on|^href$|^src$|^style$/.test(k), k);
  const tags = new Set(made.map((e) => e.tagName));
  for (const tag of tags) assert.ok(['DIV', 'SPAN', 'BUTTON', 'P', 'UL', 'LI', 'B'].includes(tag), tag);
  const all = bubble(body, 1).texts().map((x) => x.data);
  assert.ok(all.includes(evil) && all.includes('<b>Mallory</b>'));
});

test('up to six pins, numbered with the lowest free number; close and clear all', () => {
  const { p, body, events } = setup();
  for (let i = 1; i <= D.PIN_MAX; i++) assert.equal(p.add({ el: target(), what: 'p' + i }).n, i);
  assert.match(p.add({ el: target(), what: 'p7' }).why, /at most 6/);
  // The person closes pin 2 with its x.
  btn(bubble(body, 2), 'close').click();
  assert.deepEqual(events.at(-1), { n: 2, kind: 'pin', what: 'p2', outcome: 'dismissed', by: 'person' });
  assert.equal(p.add({ el: target(), what: 'again' }).n, 2, 'pin 2 is reused, so the others keep their numbers');
  const all = body.kids.find((k) => k.attrs['data-pin'] === 'clear-all');
  assert.match(all.textContent, /Clear the agent's 6 pins/);
  all.click();
  assert.equal(p.size(), 0);
  assert.equal(events.filter((e) => e.outcome === 'dismissed').length, 7);
  assert.equal(body.kids.length, 0);
});

test('the agent clears its own pins; outlines are put back', () => {
  const { p, events } = setup();
  const t = target();
  t.style.outline = '1px dotted blue';
  p.add({ el: t, what: 'x' });
  assert.equal(p.remove(1, 'agent'), true);
  assert.equal(t.style.outline, '1px dotted blue');
  assert.equal(t.attrs['data-af-pin'], undefined);
  assert.equal(events.at(-1).outcome, 'cleared');
  assert.equal(p.remove(1, 'agent'), false);
});

// ---------- proposals ----------
function select(value, options) {
  const s = target();
  s.tagName = 'SELECT';
  s.type = 'select-one';
  s.value = value;
  s.options = options;
  return s;
}
const MODELS = [{ value: 'm1', label: 'm1' }, { value: 'haiku-x', label: 'haiku-x' }, { value: 'opus-y', label: 'opus-y' }];

test('a proposal shows the value without setting it; a select is shown expanded with the choice marked', () => {
  const { p, body, sets } = setup();
  const s = select('m1', MODELS);
  p.add({ kind: 'propose', el: s, what: 'model on Settings', text: 'Did you mean haiku-x?', agent: 'Claude', field: 'model', value: 'haiku-x', raw: 'haiku-x', set: 'haiku-x', current: 'm1', choices: MODELS });
  assert.equal(s.value, 'm1', 'not set');
  assert.deepEqual(sets, []);
  const b = bubble(body, 1);
  const items = btn(b, 'choices').kids;
  assert.equal(items.length, 3);
  assert.match(items[1].textContent, /haiku-x\s+\(proposed\)/);
  assert.match(items[0].textContent, /m1\s+\(now\)/);
  assert.ok(btn(b, 'use') && btn(b, 'no'));
});

test('Use this sets the field through setValue, from a person or a script; No declines', () => {
  const s1 = setup();
  const sel = select('m1', MODELS);
  s1.p.add({ kind: 'propose', el: sel, what: 'model', field: 'model', value: 'haiku-x', raw: 'haiku-x', set: 'haiku-x', current: 'm1', choices: MODELS });
  btn(bubble(s1.body, 1), 'use').click(); // a synthetic click works too
  assert.deepEqual(s1.sets, [['model', 'haiku-x']]);
  assert.equal(sel.value, 'haiku-x');
  assert.deepEqual(s1.events.at(-1), { n: 1, kind: 'propose', what: 'model', outcome: 'accepted', by: 'person', field: 'model', value: 'haiku-x' });
  assert.equal(s1.p.size(), 0);
  // No declines and leaves the field alone.
  const s2 = setup();
  const sel2 = select('m1', MODELS);
  s2.p.add({ kind: 'propose', el: sel2, what: 'model', field: 'model', value: 'haiku-x', raw: 'haiku-x', set: 'haiku-x', current: 'm1', choices: MODELS });
  btn(bubble(s2.body, 1), 'no').click();
  assert.equal(sel2.value, 'm1');
  assert.equal(s2.events.at(-1).outcome, 'declined');
});

test('the agent can apply its own proposal; a refusal keeps the pin', () => {
  let ok = false;
  const s = setup({ setValue: () => (ok ? '' : 'not one of the choices') });
  s.p.add({ kind: 'propose', el: select('m1', MODELS), what: 'model', field: 'model', value: 'x', raw: 'x', set: 'x', current: 'm1', choices: MODELS });
  assert.deepEqual(s.p.apply(1, 'agent'), { why: 'not one of the choices' });
  assert.equal(s.p.size(), 1);
  ok = true;
  assert.deepEqual(s.p.apply(1, 'agent'), {});
  assert.equal(s.events.at(-1).by, 'agent');
  assert.equal(s.events.at(-1).outcome, 'accepted');
  assert.match(s.p.apply(1, 'agent').why, /no pin 1/);
  s.p.add({ el: target(), what: 'x' });
  assert.match(s.p.apply(1, 'agent').why, /a comment, not a proposal/);
});

test('the person picking a value themselves is reported as changed, or accepted', () => {
  const s = setup();
  const sel = select('m1', MODELS);
  s.p.add({ kind: 'propose', el: sel, what: 'model', field: 'model', value: 'haiku-x', raw: 'haiku-x', set: 'haiku-x', current: 'm1', choices: MODELS });
  sel.value = 'opus-y';
  sel.fire('change', true);
  assert.deepEqual(s.events.at(-1), { n: 1, kind: 'propose', what: 'model', outcome: 'changed', by: 'person', field: 'model', value: 'haiku-x', to: 'opus-y' });
  const sel2 = select('m1', MODELS);
  s.p.add({ kind: 'propose', el: sel2, what: 'model', field: 'model', value: 'haiku-x', raw: 'haiku-x', set: 'haiku-x', current: 'm1', choices: MODELS });
  sel2.value = 'haiku-x';
  sel2.fire('change', true);
  assert.equal(s.events.at(-1).outcome, 'accepted');
  assert.equal(s.events.at(-1).chose, 'themselves');
  // A text field shows now and proposed side by side.
  const t = target();
  t.value = 'old';
  s.p.add({ kind: 'propose', el: t, what: 'label', field: 'label', value: 'new', raw: 'new', set: 'new', current: 'old' });
  assert.match(btn(bubble(s.body, 1), 'values').textContent, /Now: oldProposed: new/);
});

test('pins make no request', () => {
  const calls = [];
  const saved = { fetch: globalThis.fetch, XHR: globalThis.XMLHttpRequest };
  globalThis.fetch = (...a) => { calls.push(a); return Promise.reject(new Error('no')); };
  globalThis.XMLHttpRequest = function () { calls.push('xhr'); };
  try {
    const s = setup();
    s.p.add({ el: target(), what: 'x', text: 'hi' });
    s.p.add({ kind: 'propose', el: select('m1', MODELS), what: 'model', field: 'model', value: 'opus-y', raw: 'opus-y', set: 'opus-y', current: 'm1', choices: MODELS });
    btn(bubble(s.body, 2), 'use').click();
    btn(bubble(s.body, 1), 'close').click();
    assert.deepEqual(calls, []);
  } finally {
    globalThis.fetch = saved.fetch;
    globalThis.XMLHttpRequest = saved.XHR;
  }
});

// ---------- afdata.js: what can be pointed at ----------
test('targets: names, CSS selectors, calls, rows, runs and form fields', () => {
  const run = (t) => D.checkTargets(t, 'run', 'timeline');
  assert.deepEqual(run(['legend', '#runs .runitem', { selector: 'dialog [name="model"]' }, { call: 3 }, { row: 'r7', run: 'abc' }, { run: 'abc' }, { field: 'model' },
    { target: 'tab', tab: 'context' }]).list, [
    { target: 'legend' }, { selector: '#runs .runitem' }, { selector: 'dialog [name="model"]' }, { call: 3 }, { row: 'r7', run: 'abc' }, { run: 'abc' },
    { field: 'model' }, { target: 'tab', tab: 'context' }]);
  // A string that is not a name is a selector; whether it is a valid one is
  // the page's querySelector's call (agent.js answers bad-input).
  assert.deepEqual(run('__proto__').list, [{ selector: '__proto__' }]);
  assert.match(run('').error, /CSS selector of 1 to 300/);
  assert.match(run('x'.repeat(301)).error, /CSS selector of 1 to 300/);
  assert.match(run({ call: 'three' }).error, /step number/);
  assert.match(run({ call: 1, row: 'r' }).error, /use one of/);
  assert.match(run({ field: '' }).error, /non-empty string/);
  assert.match(run({ target: 'nope' }).error, /no part named "nope".*\{ selector \}/);
  assert.match(run({ target: 'grid' }).error, /not on this view \(it is in Experiment, on a fork group\)/);
  assert.match(D.checkTargets({ target: 'grid-cell', row: 0, col: 1 }, 'group').error, /whole number from 1/);
  assert.match(run(Array(13).fill('legend')).error, /at most 12/);
  assert.equal(D.targetText({ selector: '.a' }), 'selector .a');
  assert.equal(D.targetText({ field: 'model' }), 'field model');
});

test('pin text: plain and short', () => {
  assert.deepEqual(D.pinText('  two\n lines ', 'text'), { v: 'two lines' });
  assert.match(D.pinText('x'.repeat(D.PIN_TEXT_MAX + 1), 'text').err, /at most 300/);
  assert.match(D.pinText({ toString: () => 'x' }, 'text').err, /plain text/);
  assert.deepEqual(D.pinText(undefined, 'text'), { v: '' });
});

test('every named part has words, a view and a selector', () => {
  const views = new Set(['any', 'run', 'group', 'work', ...D.TAB_IDS]);
  for (const [name, t] of Object.entries(D.TARGETS)) {
    assert.match(name, /^[a-z][a-z-]+$/, name);
    assert.ok(views.has(t.where), name);
    assert.ok(typeof t.q === 'string' && t.q.length > 1, name);
    assert.ok(t.what.length > 5 && !/[\u2013\u2014]/.test(t.what), name);
  }
  const o = D.targetsOut('run', 'compare', new Set(['legend']));
  assert.ok(o.lines.some((l) => l.startsWith('legend|') && l.endsWith('|yes')));
  assert.ok(o.lines.some((l) => l.startsWith('compare-fork-point|')));
  assert.match(o.note, /any CSS selector works too/);
});
