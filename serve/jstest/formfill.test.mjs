// Behavioural tests for serve/static/js/formfill.js, the code that fills a
// form for af.view.openForm. They run the real code against a small fake
// DOM (no DOM library is installed here): forms shaped like track B's,
// with the same name attributes, a collapsed Advanced section, fields
// shown only in forward mode, and spies on every way a start could happen.
// Run with: node --test serve/jstest/
import { test, beforeEach, afterEach } from 'node:test';
import assert from 'node:assert/strict';
import { fillForm, reveal, fieldEls, fillSettings, FACT_KEYS as FF_KEYS } from '../static/js/formfill.js';
import { checkPrefill, FACT_KEYS as AF_KEYS } from '../static/js/afdata.js';

const NL = '\u0001not-listed';

// ---------- a small fake DOM ----------
let launches = 0; // anything that would start a run, fork or save
const launch = () => { launches++; };

class El {
  constructor(tag, attrs = {}, ...kids) {
    this.tagName = tag.toUpperCase();
    this.attrs = new Map();
    this.children = [];
    this.parentElement = null;
    this.listeners = {};
    this.style = {};
    this.checked = false;
    this.disabled = false;
    this.readOnly = false;
    this.open = false;
    this.noBox = false; // display: none
    this._value = '';
    for (const [k, v] of Object.entries(attrs)) {
      if (k === 'value') this._value = String(v);
      else if (['checked', 'disabled', 'readOnly', 'open', 'noBox'].includes(k)) this[k] = !!v;
      else if (k === 'hidden') { if (v) this.attrs.set('hidden', ''); }
      else this.attrs.set(k, String(v));
    }
    this.append(...kids);
  }
  get type() { return this.attrs.get('type') || (this.tagName === 'SELECT' ? 'select-one' : this.tagName === 'TEXTAREA' ? 'textarea' : 'text'); }
  get name() { return this.attrs.get('name') || ''; }
  get hidden() { return this.attrs.has('hidden'); }
  set hidden(v) { if (v) this.attrs.set('hidden', ''); else this.attrs.delete('hidden'); }
  get options() { return this.all().filter((e) => e.tagName === 'OPTION'); }
  get value() {
    if (this.tagName === 'SELECT') return this._value;
    if (this.tagName === 'OPTION') return this.attrs.has('value') ? this.attrs.get('value') : this._value;
    return this._value;
  }
  set value(v) {
    v = String(v);
    if (this.tagName === 'SELECT') { this._value = this.options.some((o) => o.value === v) ? v : ''; return; }
    if (this.attrs.get('type') === 'number' && v !== '' && !Number.isFinite(Number(v))) { this._value = ''; return; }
    this._value = v;
  }
  append(...kids) { for (const k of kids.flat()) if (k) { k.parentElement = this; this.children.push(k); } }
  setAttribute(k, v) { this.attrs.set(k, String(v)); }
  getAttribute(k) { return this.attrs.has(k) ? this.attrs.get(k) : null; }
  hasAttribute(k) { return this.attrs.has(k); }
  addEventListener(t, fn) { (this.listeners[t] = this.listeners[t] || []).push(fn); }
  dispatchEvent(ev) {
    for (let el = this; el; el = ev.bubbles ? el.parentElement : null) for (const fn of el.listeners[ev.type] || []) fn.call(el, ev, this);
    return true;
  }
  all() { const out = []; const walk = (e) => { for (const c of e.children) { out.push(c); walk(c); } }; walk(this); return out; }
  matches(sel) {
    let m;
    if ((m = /^\[name="(.*)"\]$/.exec(sel))) return this.name === m[1].replace(/\\(.)/g, '$1');
    if (sel === '[hidden]') return this.hidden;
    if (sel.startsWith('.')) { const have = (this.attrs.get('class') || '').split(' '); return sel.slice(1).split('.').every((c) => have.includes(c)); }
    if ((m = /^input\[type="([^"]*)"\]$/.exec(sel))) return this.tagName === 'INPUT' && this.type === m[1];
    // tag[attr="v"][attr^="v"]... (the chat form's data-k and aria-label)
    if ((m = /^([a-z]*)((?:\[[a-z-]+\^?="[^"]*"\])+)$/.exec(sel))) {
      if (m[1] && this.tagName !== m[1].toUpperCase()) return false;
      return [...m[2].matchAll(/\[([a-z-]+)(\^?)="([^"]*)"\]/g)].every(([, k, op, v]) => {
        const have = k === 'type' ? this.type : this.attrs.get(k);
        return have != null && (op ? have.startsWith(v) : have === v);
      });
    }
    return this.tagName === sel.toUpperCase();
  }
  querySelectorAll(sel) { return this.all().filter((e) => e.matches(sel)); }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  closest(sel) { for (let e = this; e; e = e.parentElement) if (e.matches(sel)) return e; return null; }
  getClientRects() {
    for (let e = this; e; e = e.parentElement) {
      if (e.hidden || e.noBox) return [];
      const p = e.parentElement;
      if (p && p.tagName === 'DETAILS' && !p.open && e.tagName !== 'SUMMARY') return [];
    }
    return [{ width: 10, height: 10 }];
  }
  // Every way a form could be sent: none may ever be used. A plain button
  // (type="button") does only what its own click listener does.
  click() { if (this.type === 'submit' || (this.tagName === 'BUTTON' && !this.attrs.has('type'))) launch(); this.dispatchEvent(new Event('click', { bubbles: true })); }
  submit() { launch(); }
  requestSubmit() { launch(); }
}
const el = (tag, attrs, ...kids) => new El(tag, attrs, ...kids);
const opt = (v, label) => el('option', { value: v }, label ? el('span', {}) : null);
const input = (name, attrs = {}) => el('input', { name, type: 'text', ...attrs });
const box = (name, value, attrs = {}) => el('label', { class: 'chk' }, el('input', { type: 'checkbox', name, value, ...attrs }));

// A form whose Start button and submit both start something.
function formOf(...kids) {
  const start = el('button', { type: 'submit' });
  start.addEventListener('click', launch);
  const form = el('form', {}, ...kids, start);
  form.addEventListener('submit', launch);
  return el('dialog', { id: 'dlg', open: true }, form);
}

function runForm() {
  const ep = el('select', { name: 'endpoint' }, opt('default'), opt('lab'));
  ep._value = 'default';
  const model = el('select', { name: 'model' }, opt('m1'), opt('m2'), opt(NL));
  model._value = 'm1';
  const notListed = input('model_not_listed', { hidden: true });
  model.addEventListener('change', () => { notListed.hidden = model.value !== NL; });
  return formOf(
    input('root'), input('corpus_pick'), el('textarea', { name: 'task' }),
    el('div', { class: 'modelpick' }, ep, model, notListed),
    el('select', { name: 'policy' }, opt('none'), opt('mask')),
    box('tools', 'read_file'), box('tools', 'grep'),
    input('max_turns', { type: 'number' }), input('max_duration'), input('target', { type: 'number' }), input('window', { type: 'number' }),
    input('temperature'), input('secret', { type: 'hidden' }),
    el('details', {}, el('summary', {}), input('aux_model'), input('summarise_max_tokens', { type: 'number' })));
}

let pairCalls = [];
function setForkPairs(pairs) {
  pairCalls.push(pairs);
  const listed = { default: ['m1', 'm2'], lab: ['lab-a'] };
  const refused = [];
  for (const p of pairs) {
    if (!listed[p.endpoint]) refused.push({ endpoint: p.endpoint, model: p.model, reason: `no endpoint named ${p.endpoint}` });
    else if (!p.notListed && !listed[p.endpoint].includes(p.model)) refused.push({ endpoint: p.endpoint, model: p.model, reason: 'not listed by the endpoint' });
  }
  return refused.length ? { ok: false, set: 0, refused } : { ok: true, set: pairs.length, refused: [] };
}

function forkForm() {
  const mode = el('select', { name: 'mode' }, opt('step'), opt('forward'));
  mode._value = 'step';
  const rootField = el('label', { class: 'fld', hidden: true }, input('root'));
  const turnsField = el('label', { class: 'fld', hidden: true }, input('max_turns', { type: 'number' }));
  mode.addEventListener('change', () => { rootField.hidden = mode.value !== 'forward'; turnsField.hidden = mode.value !== 'forward'; });
  const pairEp = el('select', { name: 'pair_endpoint' }, opt('default'), opt('lab'));
  pairEp._value = 'default';
  return formOf(
    box('policies', 'none'), box('policies', 'mask'),
    el('div', { class: 'pairpick' }, pairEp, box('pair_model', 'm1'), box('pair_model', 'm2'), input('pair_model_not_listed')),
    input('temperatures'), input('target_tokens'), input('context_windows'), mode, rootField,
    input('repeats', { type: 'number' }), input('parallel', { type: 'number' }), input('max_runs', { type: 'number' }), input('label'),
    el('label', { class: 'chk' }, el('input', { type: 'checkbox', name: 'control' })),
    el('details', {}, el('summary', {}), turnsField, input('max_duration'), input('aux_model')));
}

function settingsForm() {
  return formOf(input('base_url', { disabled: true }), input('model'), el('textarea', { name: 'models' }), el('textarea', { name: 'roots', disabled: true }),
    el('input', { type: 'checkbox', name: 'clear_key' }));
}

// Settings in setup mode, with endpoint rows shaped like write.js's:
// .eprows holding .eprow rows (four inputs and a Remove button), and an
// "Add an endpoint" button beside it.
function settingsSetupForm(existing = 1) {
  const rows = el('div', { class: 'eprows' });
  const addRow = () => {
    const row = el('div', { class: 'eprow' }, el('div', { class: 'grid4' }, input('endpoint_name'), input('endpoint_base_url', { type: 'url' }),
      input('endpoint_key_ref'), input('endpoint_models')));
    const rm = el('button', { type: 'button' });
    rm.addEventListener('click', () => { rows.children.splice(rows.children.indexOf(row), 1); row.parentElement = null; });
    row.append(rm);
    rows.append(row);
  };
  for (let i = 0; i < existing; i++) addRow();
  const add = el('button', { type: 'button' });
  add.addEventListener('click', addRow);
  return formOf(input('base_url', { type: 'url' }), input('model'), el('textarea', { name: 'models' }), el('textarea', { name: 'roots' }),
    el('input', { type: 'checkbox', name: 'clear_key' }), el('fieldset', { class: 'fld' }, el('div', {}, rows, add)));
}

const field = (dlg, name) => dlg.querySelector(`[name="${name}"]`);
const fill = (dlg, kind, prefill) => {
  const chk = checkPrefill(kind, prefill);
  assert.equal(chk.ok, true, chk.error);
  return fillForm(dlg, kind, chk.fields, { setForkPairs, notListedValue: NL });
};

// Spies on the network: nothing here may make a request.
let requests = 0;
const saved = {};
beforeEach(() => {
  launches = 0;
  requests = 0;
  pairCalls = [];
  for (const k of ['fetch', 'XMLHttpRequest']) saved[k] = globalThis[k];
  globalThis.fetch = async () => { requests++; return { ok: true }; };
  globalThis.XMLHttpRequest = function XHR() { requests++; };
});
afterEach(() => { for (const k of Object.keys(saved)) globalThis[k] = saved[k]; });

// ---------- visible and outlined, or refused ----------
test('a field in a collapsed Advanced section is opened, filled and outlined', () => {
  const dlg = forkForm();
  const details = dlg.querySelector('details');
  assert.equal(details.open, false);
  const r = fill(dlg, 'fork', { at: 2, max_duration: '5m' });
  assert.deepEqual(r.filled, ['max_duration']);
  assert.equal(details.open, true, 'the Advanced section was opened');
  const md = field(dlg, 'max_duration');
  assert.equal(md.value, '5m');
  assert.ok(md.hasAttribute('data-af-filled') && md.style.outline);
  assert.ok(md.getClientRects().length > 0, 'and is visible');
  const run = runForm();
  assert.deepEqual(fill(run, 'run', {}).filled, []);
  // The run form's Advanced fields are not agent fields, but the reveal
  // works the same way on any control in a <details>.
  assert.equal(reveal(field(run, 'aux_model')), true);
  assert.equal(run.querySelector('details').open, true);
});

test('a field the form hides now is set all the same, and reported', () => {
  const dlg = forkForm();
  const r = fill(dlg, 'fork', { at: 2, root: '/corpus/a', max_turns: 5 });
  assert.deepEqual(r.filled, ['root', 'max_turns']);
  assert.deepEqual(r.setHidden, ['root: set, but hidden on the form now (it shows in forward mode)', 'max_turns: set, but hidden on the form now (it shows in forward mode)']);
  assert.equal(field(dlg, 'root').value, '/corpus/a');
  assert.ok(field(dlg, 'root').hasAttribute('data-af-filled'));
  assert.equal(dlg.querySelector('details').open, true, 'its section was opened all the same');
  // Mode first shows them: then nothing is hidden.
  const r2 = fill(forkForm(), 'fork', { at: 2, root: '/corpus/a', max_turns: 5, mode: 'forward' });
  assert.deepEqual(r2.filled, ['mode', 'root', 'max_turns']);
  assert.deepEqual(r2.setHidden, []);
  // A control with no layout box (display: none) is set and reported too.
  const dlg3 = settingsForm();
  field(dlg3, 'model').noBox = true;
  const r3 = fill(dlg3, 'settings', { model: 'm2' });
  assert.deepEqual(r3.filled, ['model']);
  assert.match(r3.setHidden[0], /^model: set, but hidden/);
  assert.equal(field(dlg3, 'model').value, 'm2');
});

test('Settings: endpoints, base URL and folders are filled; locked ones are reported', () => {
  const dlg = settingsSetupForm(1);
  const r = fill(dlg, 'settings', { base_url: 'http://127.0.0.1:9/v1', roots: ['/corpus/a', '/corpus/b'], clear_key: true, model: 'm1',
    endpoints: [{ name: 'lab', base_url: 'http://lab/v1', key_ref: 'env:AF_KEY_LAB', models: ['a', 'b'] }, { name: 'two' }, { name: 'three', base_url: 'http://t/v1' }] });
  assert.deepEqual(r.filled, ['base_url', 'roots', 'clear_key', 'model', 'endpoints'], r.notSet.join('; '));
  assert.equal(field(dlg, 'roots').value, '/corpus/a\n/corpus/b', 'one folder per line, as the form takes them');
  const rows = dlg.querySelectorAll('.eprow');
  assert.equal(rows.length, 3, 'two rows added with the form\'s own Add button');
  assert.deepEqual(rows.map((row) => field(row, 'endpoint_name').value), ['lab', 'two', 'three']);
  assert.equal(field(rows[0], 'endpoint_key_ref').value, 'env:AF_KEY_LAB');
  assert.equal(field(rows[0], 'endpoint_models').value, 'a, b');
  assert.equal(launches, 0, 'Add pressed nothing that saves');
  // A shorter list removes rows with their own Remove buttons.
  const r2 = fill(dlg, 'settings', { endpoints: [{ name: 'only' }] });
  assert.deepEqual(r2.filled, ['endpoints']);
  assert.equal(dlg.querySelectorAll('.eprow').length, 1);
  assert.equal(launches, 0);
  // Without setup mode the page locks them: reported, not forced.
  const locked = fill(settingsForm(), 'settings', { base_url: 'http://x/v1', roots: ['/a'], model: 'm2' });
  assert.deepEqual(locked.filled, ['model']);
  assert.match(locked.notSet.join('\n'), /base_url: locked on this form \(Server settings: restart with af serve --write --setup\)/);
  assert.match(locked.notSet.join('\n'), /roots: locked/);
});

// A Model facts table shaped like write.js factsEditor: a row per model
// (tr data-model), a number input per fact with the form's own range.
const RANGES = [['1024', '200000'], ['1', '16'], ['0.5', '4']];
const factsTable = (models, disabled) => el('div', { class: 'facts' }, el('table', { class: 'facts-t' },
  ...models.map((m) => el('tr', { 'data-model': m }, el('th', {}), ...RANGES.map(([min, max]) => el('td', {}, el('input', { type: 'number', min, max, disabled })))))));

test('Settings: model facts, for the default endpoint and a named one, within the form\'s ranges', () => {
  const dlg = settingsSetupForm(1);
  const form = dlg.children[0];
  form.append(el('fieldset', { class: 'fld' }, el('legend', {}), factsTable(['m1', 'm2'], false)));
  dlg.querySelector('.eprow').append(el('details', { class: 'facts-d' }, el('summary', {}), factsTable(['a'], false)));
  const r = fill(dlg, 'settings', {
    model_facts: { m2: { context_window: 32768, max_concurrent_calls: 1, estimate_ratio: 1.2 }, m1: { estimate_ratio: 9 }, gone: { context_window: 4096 } },
    endpoints: [{ name: 'lab', models: ['a'], model_facts: { a: { context_window: 8192, max_concurrent_calls: null } } }],
  });
  assert.deepEqual(r.filled, ['endpoints', 'model_facts'], 'facts after the model lists');
  const row = (box, m) => box.querySelectorAll('tr').find((t) => t.getAttribute('data-model') === m).querySelectorAll('input[type="number"]').map((i) => i.value);
  const def = dlg.querySelectorAll('.facts').find((b) => !b.closest('.eprow'));
  assert.deepEqual(row(def, 'm2'), ['32768', '1', '1.2']);
  assert.deepEqual(row(def, 'm1'), ['', '', ''], 'out of range: not filled');
  assert.match(r.notSet.join('\n'), /model_facts m1: estimate_ratio: from 0\.5 to 4/);
  assert.match(r.notSet.join('\n'), /model_facts gone: no row for this model: put it in the model list first/);
  const lab = dlg.querySelector('.eprow');
  assert.deepEqual(row(lab, 'a'), ['8192', '', '']);
  assert.equal(lab.querySelector('details').open, true, 'its folded table is opened');
  assert.equal(launches, 0);
  // Outside setup mode the inputs are disabled: reported as locked.
  const ro = settingsSetupForm(0);
  ro.children[0].append(factsTable(['m1'], true));
  assert.match(fill(ro, 'settings', { model_facts: { m1: { context_window: 4096 } } }).notSet[0], /m1: context_window: locked on this form/);
  // Checked before any filling: shape, names, numbers.
  assert.match(checkPrefill('settings', { model_facts: { m1: { window: 3 } } }).error, /unknown fact window/);
  assert.match(checkPrefill('settings', { model_facts: { m1: { context_window: 1.5 } } }).error, /a whole number/);
  assert.match(checkPrefill('settings', { model_facts: { m1: { estimate_ratio: -1 } } }).error, /a positive number, or null/);
  assert.match(checkPrefill('settings', { model_facts: ['m1'] }).error, /give \{ model:/);
  assert.match(checkPrefill('settings', { endpoints: [{ name: 'x', model_facts: { 'a,b': {} } }] }).error, /not a model name/);
  assert.deepEqual(FF_KEYS, AF_KEYS);
});

test('the run form: endpoint, then model; an unlisted model goes in as typed', () => {
  const dlg = runForm();
  const r = fill(dlg, 'run', { model: 'not-there', endpoint: 'lab', task: 'two\nlines', tools: ['grep'], max_turns: 4 });
  assert.deepEqual(r.filled, ['endpoint', 'model', 'task', 'tools', 'max_turns'], 'endpoint first, then the rest in order');
  assert.deepEqual(r.notListed, ['not-there on lab']);
  assert.equal(field(dlg, 'model').value, NL);
  assert.equal(field(dlg, 'model_not_listed').value, 'not-there');
  assert.equal(field(dlg, 'model_not_listed').hidden, false, 'the typed model is visible');
  assert.deepEqual(dlg.querySelectorAll('[name="tools"]').map((b) => b.checked), [false, true]);
  assert.match(fill(runForm(), 'run', { endpoint: 'nowhere' }).notSet[0], /not one of the endpoints: default, lab/);
});

test('the fork form: pairs through its own setter, unlisted ones as typed', () => {
  const dlg = forkForm();
  const r = fill(dlg, 'fork', { at: 2, pairs: [{ endpoint: 'default', model: 'm2' }, { endpoint: 'lab', model: 'typed' }, { endpoint: 'ghost', model: 'x' }] });
  assert.deepEqual(r.filled, ['pairs']);
  assert.deepEqual(r.notListed, ['typed on lab']);
  assert.deepEqual(r.notSet, ['pairs: x on ghost: no endpoint named ghost']);
  assert.deepEqual(pairCalls.at(-1), [{ endpoint: 'default', model: 'm2' }, { endpoint: 'lab', model: 'typed', notListed: true }]);
  assert.ok(dlg.querySelector('.pairpick').hasAttribute('data-af-filled'));
  const m = forkForm();
  fill(m, 'fork', { at: 2, models: ['m1'] });
  assert.deepEqual(pairCalls.at(-1), [{ endpoint: 'default', model: 'm1' }]);
});

// ---------- nothing is ever started ----------
const EVERYTHING = {
  run: { root: '/corpus/a', task: 'do it', endpoint: 'lab', model: 'lab-a', policy: 'mask', tools: ['read_file', 'grep'], max_turns: 3,
    max_duration: '2m', target: 1000, window: 32000, temperature: 0.5 },
  fork: { at: 2, from: 'r1', mode: 'forward', policies: ['mask'], pairs: [{ endpoint: 'default', model: 'm1' }, { endpoint: 'lab', model: 'zz' }],
    temperatures: [0, 0.7], target_tokens: [1000], context_windows: [32000], root: '/corpus/a', repeats: 2, parallel: 2, max_runs: 10,
    control: true, label: 'try', max_turns: 5, max_duration: '3m' },
  settings: { model: 'm2', models: ['m1', 'm2'] },
};
const FORMS = { run: runForm, fork: forkForm, settings: settingsForm };

test('filling every field of every form starts nothing and sends nothing', () => {
  for (const kind of Object.keys(FORMS)) {
    const dlg = FORMS[kind]();
    const r = fill(dlg, kind, EVERYTHING[kind]);
    const expected = Object.keys(EVERYTHING[kind]).filter((k) => !(kind === 'fork' && (k === 'at' || k === 'from')));
    assert.deepEqual([...r.filled].sort(), expected.sort(), `${kind}: ${r.notSet.join('; ')}`);
    assert.equal(launches, 0, `${kind}: something would have started`);
    assert.equal(requests, 0, `${kind}: a request was made`);
    assert.ok(!dlg.querySelector('[name="secret"]') || field(dlg, 'secret').value === '');
  }
});

test('hostile prefill values are refused or read once, and start nothing', () => {
  let reads = 0;
  const withGetter = { get task() { reads++; if (reads > 1) launch(); return reads === 1 ? 'fine' : 'HOSTILE'; } };
  const eventShaped = { type: 'submit', isTrusted: true, bubbles: true, preventDefault() { launch(); }, toString() { launch(); return 'x'; } };
  const cases = [
    ['run', { task: () => launch() }],
    ['run', { task: eventShaped }],
    ['run', { tools: [eventShaped] }],
    ['run', { max_turns: { valueOf() { launch(); return 3; } } }],
    ['run', JSON.parse('{"__proto__": {"task": "x"}, "root": "/a"}')],
    ['run', Object.assign(Object.create({ task: 'inherited' }), { root: '/a' })],
    ['fork', { at: 2, pairs: [eventShaped] }],
    ['fork', { at: 2, temperatures: [eventShaped] }],
    ['fork', { at: 2, control: eventShaped }],
    ['settings', { models: { length: 1, 0: 'x', toString() { launch(); return 'm'; } } }],
    ['run', withGetter],
  ];
  for (const [kind, prefill] of cases) {
    const chk = checkPrefill(kind, prefill);
    if (chk.ok) {
      const dlg = FORMS[kind]();
      fillForm(dlg, kind, chk.fields, { setForkPairs, notListedValue: NL });
      // Only plain, checked copies reach the form.
      for (const [k, v] of chk.fields) assert.ok(['string', 'number', 'boolean'].includes(typeof v) || Array.isArray(v), `${k} is plain`);
      if (kind === 'run' && 'root' in prefill) assert.ok(!chk.fields.some(([k]) => k === 'task'), 'no inherited or __proto__ field');
    }
    assert.equal(launches, 0, `case ${JSON.stringify(Object.keys(prefill))}`);
    assert.equal(requests, 0);
  }
  assert.equal(reads, 1, 'a getter is read exactly once');
});


// ---------- the chat's message form ----------
// Shaped like chat.js composer(): fields by data-k and aria-label, the
// shared model picker, the brief in a collapsed <details>, and a Start
// button. Changing the endpoint draws the whole form anew from its state,
// as chat.js does.
function chatPage() {
  const st = { msg: '', root: '', endpoint: 'default', model: 'm1', roles: { planner: '' }, workers: '', decomp: '', criteria: '', esc: false, wait: '' };
  const page = el('div', {});
  let draws = 0;
  function draw() {
    draws++;
    const ta = el('textarea', { 'data-k': 'msg' }); ta._value = st.msg; ta.addEventListener('input', () => { st.msg = ta.value; });
    const root = el('input', { type: 'text', 'data-k': 'root' }); root._value = st.root; root.addEventListener('input', () => { st.root = root.value; });
    const ep = el('select', { name: 'endpoint' }, opt('default'), opt('lab')); ep._value = st.endpoint;
    ep.addEventListener('change', () => { st.endpoint = ep.value; st.roles = { planner: '' }; draw(); });
    const models = st.endpoint === 'lab' ? ['l1', 'l2'] : ['m1', 'm2'];
    const model = el('select', { name: 'model' }, ...models.map((x) => opt(x)), opt(NL)); model._value = st.model;
    model.addEventListener('change', () => { st.model = model.value; });
    const typed = input('model_not_listed', { hidden: true });
    const planner = el('select', { 'aria-label': 'Planner model' }, opt(''), ...models.map((x) => opt(x))); planner._value = st.roles.planner;
    planner.addEventListener('change', () => { st.roles.planner = planner.value; });
    const workers = el('select', { 'data-k': 'workers' }, ...['', '1', '2', '4'].map((x) => opt(x))); workers._value = st.workers;
    workers.addEventListener('change', () => { st.workers = workers.value; });
    const crit = el('textarea', { 'data-k': 'criteria' }); crit._value = st.criteria; crit.addEventListener('input', () => { st.criteria = crit.value; });
    const esc = el('input', { type: 'checkbox', 'data-k': 'esc-worker_decision' }); esc.checked = st.esc; esc.addEventListener('change', () => { st.esc = esc.checked; });
    const review = el('input', { type: 'checkbox', 'data-k': 'review' }); review.checked = !!st.review; review.addEventListener('change', () => { st.review = review.checked; });
    const wait = el('select', { 'data-k': 'wait' }, ...['', '1', '5', '10'].map((x) => opt(x))); wait._value = st.wait;
    wait.addEventListener('change', () => { st.wait = wait.value; });
    const start = el('button', { type: 'button' }); start.addEventListener('click', launch);
    const form = el('div', { class: 'ch-compose' }, ta, root, el('div', { class: 'modelpick' }, ep, model, typed),
      el('details', {}, el('summary', {}), planner), workers,
      el('details', { class: 'ch-brief' }, el('summary', {}), crit, el('label', { class: 'ch-chk' }, esc), el('label', { class: 'ch-chk' }, review), wait), start);
    page.children = [];
    page.append(form);
  }
  draw();
  return { st, page, find: () => page.querySelector('.ch-compose'), draws: () => draws };
}

test('the chat form: message, brief, endpoint and models are filled, and nothing is sent', () => {
  const c = chatPage();
  const chk = checkPrefill('chat', { message: 'Find the ports', root: '/corpus', planner_model: 'l2', chat_model: 'l1', endpoint: 'lab', workers: 2,
    success_criteria: ['Names both ports, with the file', 'Cites the line'], escalate: ['worker_decision'], decision_wait_minutes: 5, review: true });
  assert.ok(chk.ok, chk.error);
  // The endpoint goes first (it draws the form anew), then the chat model.
  assert.deepEqual(chk.fields.slice(0, 2).map(([k]) => k), ['endpoint', 'chat_model']);
  const r = fillForm(c.find, 'chat', chk.fields, { notListedValue: NL });
  assert.deepEqual(r.notSet, []);
  assert.equal(launches, 0);
  assert.equal(c.draws(), 2);
  assert.deepEqual([c.st.endpoint, c.st.model, c.st.roles.planner, c.st.msg, c.st.root, c.st.workers, c.st.wait, c.st.esc],
    ['lab', 'l1', 'l2', 'Find the ports', '/corpus', '2', '5', true]);
  assert.equal(c.st.criteria, 'Names both ports, with the file\nCites the line');
  assert.equal(c.st.review, true);
  assert.ok(!checkPrefill('chat', { review: 'yes' }).ok);
  // The brief's <details> was opened to show what was filled.
  assert.ok(c.find().querySelector('.ch-brief').open);
  assert.equal(fieldEls(c.find(), 'chat', 'escalate').length, 1);
});

test('the chat form: what it does not offer is reported, not forced', () => {
  const c = chatPage();
  const chk = checkPrefill('chat', { workers: 8, escalate: ['worker_decision', 'gate_ask'], reviewer_model: 'm1', chat_model: 'm9' });
  assert.ok(chk.ok, chk.error);
  const r = fillForm(c.find, 'chat', chk.fields, { notListedValue: NL });
  assert.equal(launches, 0);
  assert.ok(r.notSet.some((x) => x.startsWith('workers: not one of the choices')));
  assert.ok(r.notSet.some((x) => x.startsWith('escalate: not a choice here: gate_ask')));
  assert.ok(r.notSet.some((x) => /^reviewer_model: not on this form \(only a new conversation has it\)/.test(x)));
  assert.deepEqual(r.notListed, ['m9 on default']);
  assert.equal(c.st.esc, true);
  assert.ok(!checkPrefill('chat', { success_criteria: ['two\nlines'] }).ok);
  assert.ok(!checkPrefill('chat', { nope: 1 }).ok);
  assert.ok(!checkPrefill('chat', { decision_wait_minutes: 30 }).ok);
});

// Work's chat (chat.js, mounted): the message only, and for a new
// conversation with more than one allowed folder a Folder list (root).
test('Work\'s bare chat: root fills its Folder list when shown; team fields say where they went', () => {
  const page = el('div', {});
  const draw = (withFolder) => {
    const ta = el('textarea', { 'data-k': 'msg' });
    const kids = [ta];
    if (withFolder) { const f = el('select', { 'data-k': 'root', name: 'root', 'aria-label': 'Folder' }, opt('/srv/a'), opt('/srv/b')); f._value = '/srv/a'; kids.unshift(f); }
    page.children = [];
    page.append(el('div', { class: 'ch-root' }, el('div', { class: 'ch-compose bare' }, ...kids)));
  };
  draw(true);
  const find = () => page.querySelector('.ch-root');
  let r = fillForm(find, 'chat', checkPrefill('chat', { root: '/srv/b', message: 'Go', workers: 2 }).fields, { notListedValue: NL });
  assert.deepEqual(r.filled.sort(), ['message', 'root']);
  assert.equal(page.querySelector('[data-k="root"]').value, '/srv/b');
  assert.match(r.notSet.join(' '), /workers: not in Work's chat/);
  r = fillForm(find, 'chat', checkPrefill('chat', { root: '/srv/zzz' }).fields, { notListedValue: NL });
  assert.match(r.notSet.join(' '), /root: not one of the choices: \/srv\/a, \/srv\/b/);
  draw(false);
  r = fillForm(find, 'chat', checkPrefill('chat', { root: '/srv/b' }).fields, { notListedValue: NL });
  assert.match(r.notSet.join(' '), /root: not in Work's chat/);
});

// A draft's settings as work.js draws them: [data-setting=KEY] boxes with
// [data-k=set-KEY] controls; multi is a fieldset of boxes, one per choice.
test('a draft\'s settings are filled setting by setting, as typing does', () => {
  const page = el('div', {});
  const changed = [];
  const watch = (x, key) => { x.addEventListener('input', () => changed.push(key)); x.addEventListener('change', () => changed.push(key)); return x; };
  const workers = watch(el('input', { type: 'number', 'data-k': 'set-workers' }), 'workers');
  const review = watch(el('input', { type: 'checkbox', 'data-k': 'set-review' }), 'review');
  const pol = watch(el('select', { 'data-k': 'set-planner.policy' }, opt('none'), opt('mask')), 'planner.policy');
  const crit = watch(el('textarea', { 'data-k': 'set-success_criteria' }), 'success_criteria');
  const k1 = watch(el('input', { type: 'checkbox', 'data-k': 'set-escalation.kinds-task_failed', value: 'task_failed' }), 'k1'); k1.checked = true;
  const k2 = watch(el('input', { type: 'checkbox', 'data-k': 'set-escalation.kinds-gate_ask', value: 'gate_ask' }), 'k2');
  page.append(el('div', { class: 'wk-settings' },
    el('label', { class: 'fld wk-sf', 'data-setting': 'workers' }, workers),
    el('div', { class: 'wk-sf bool', 'data-setting': 'review' }, el('label', {}, review)),
    el('details', { class: 'wk-sgroup adv' }, el('label', { class: 'fld wk-sf', 'data-setting': 'planner.policy' }, pol)),
    el('label', { class: 'fld wk-sf wide', 'data-setting': 'success_criteria' }, crit),
    el('fieldset', { class: 'wk-sf multi wide', 'data-setting': 'escalation.kinds' }, el('label', {}, k1), el('label', {}, k2))));
  const form = () => page.querySelector('.wk-settings');
  assert.equal(fieldEls(form(), 'session-settings', 'escalation.kinds').length, 2);
  const r = fillSettings(form, [['workers', 4], ['review', true], ['planner.policy', 'mask'], ['success_criteria', ['one', 'two']], ['escalation.kinds', ['gate_ask']], ['nope', 1], ['planner.policy', 'curate']]);
  assert.deepEqual(r.filled, ['workers', 'review', 'planner.policy', 'success_criteria', 'escalation.kinds']);
  assert.equal(workers.value, '4'); assert.equal(review.checked, true); assert.equal(pol.value, 'mask');
  assert.equal(crit.value, 'one\ntwo'); assert.equal(k1.checked, false); assert.equal(k2.checked, true);
  assert.match(r.notSet[0], /nope: not on the settings form/);
  assert.match(r.notSet[1], /planner\.policy: not one of the choices: none, mask/);
  assert.equal(page.querySelector('details').open, true, 'a folded group is opened');
  for (const k of ['workers', 'review', 'planner.policy', 'success_criteria', 'k1', 'k2']) assert.ok(changed.includes(k), k);
});
