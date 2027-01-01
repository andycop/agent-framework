// The session's own form: what moves the estimate is always in view with the
// estimate split into its parts, everything else is folded under Advanced, and
// the step in the mode bar keeps the whole goal in its title.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { document } from './dom.mjs';
for (const [, tag, id] of readFileSync(new URL('../static/index.html', import.meta.url), 'utf8').matchAll(/<(\w+)[^>]*? id="([^"]+)"/g)) {
  const el = document.createElement(tag); el.setAttribute('id', id); document.body.append(el);
}
globalThis.ResizeObserver = class { observe() {} disconnect() {} };
const { S } = await import('../static/js/core.js');

const part = (over) => ({ part: 'planner', label: 'Planner', note: '60 planner calls and 6 closing calls', calls: 66, roles: ['planner'], priced_roles: ['planner'], model: 'big', endpoint: '', unpriced: false,
  input_price_per_mtok: 4, output_price_per_mtok: 20, input_tokens_per_call: 200000, output_tokens_per_call: 4096, per_call_usd: 0.88192, estimate_usd: 58.21, ...over });
const advice = (calls, usd) => ({ over: false, estimate_usd: 58.21 + usd, text: `Worst case about ${58.21 + usd}.`, parts: [part(),
  part({ part: 'work', label: 'Work', note: '', calls, roles: ['worker', 'reviewer'], priced_roles: ['reviewer'], model: 'odd', unpriced: true, per_call_usd: usd / calls, estimate_usd: usd })] });
const num = (key, label, d) => ({ key, label, kind: 'number', default: d, help: 'h' });
const form = { session: 'S1', state: 'draft', editable: true, settings: { goal: 'g', 'limits.max_model_calls': 300, workers: 3 }, advisory: advice(300, 200),
  groups: [{ id: 'goal', label: 'Goal', advanced: false, fields: [{ key: 'goal', label: 'Goal', kind: 'textarea', default: '', help: 'h' }] },
    { id: 'cost', label: 'Size and cost', note: 'What moves it.', advanced: false, fields: [num('limits.max_model_calls', 'Work calls', 300)] },
    { id: 'team', label: 'Team', advanced: true, fields: [num('workers', 'Workers', 2)] },
    { id: 'limits', label: 'Limits', advanced: true, fields: [num('limits.max_tasks', 'Tasks', 30)] }] };
const draft = { version: 'v1', ended: false, events: [], tasks: [], findings: [], decisions: [], runs: [], session: { id: 'S1', state: 'draft', draft: true, goal: 'g', config: {}, goals: [] } };
const puts = [];
let answer = null; // what the next save is answered with
globalThis.fetch = async (path, init = {}) => {
  let b = {}, status = 200;
  if (path === '/api/session') b = { write: true };
  else if (path === '/api/board/waiting') b = { total: 0, sessions: [], updated: [] };
  else if (path.startsWith('/api/chat/conversations')) b = { conversations: [] };
  else if (path.startsWith('/api/launch/options')) b = { corpus: [] };
  else if (path === '/api/goals') b = { goals: S.goals, total: 1 };
  else if (path.endsWith('/settings') && init.method === 'PUT') { puts.push(JSON.parse(init.body).settings); [status, b] = answer; } else if (path.endsWith('/settings')) b = form;
  else if (path === '/api/board/sessions/S1') b = draft;
  return { ok: status < 400, status, headers: { get: () => 'application/json' }, json: async () => b, text: async () => JSON.stringify(b) };
};
const { renderWork } = await import('../static/js/work.js');
const { renderModeBar } = await import('../static/js/modes.js');
const settled = (ms = 30) => new Promise((r) => setTimeout(r, ms));
const pane = document.getElementById('workPane');
const $ = (q) => pane.querySelector('.wk-setsec ' + q);
const long = 'Find out which of the forty services in the logs folder fail most often and say why, with the lines that show it';

test('what moves the estimate is open, with its parts; the rest is under Advanced', async () => {
  S.write = true; S.mode = 'work'; S.goal = 'session:S1';
  S.goals = [{ key: 'session:S1', kind: 'session', session: 'S1', title: long, draft: true, state: 'draft', running: false, experiments: [], starts: [] }];
  renderWork(); await settled(); renderWork(); await settled();
  assert.equal($('.wk-fold-t').textContent, 'Session settings');
  assert.match($('.wk-setscope').textContent, /^This session only\./);
  const open = pane.querySelectorAll('.wk-settings [data-setting]').filter((x) => !x.closest('details')).map((x) => x.dataset.setting);
  assert.deepEqual(open, ['goal', 'limits.max_model_calls']);
  const adv = $('details.wk-advset');
  assert.equal(adv.open, false);
  assert.deepEqual(adv.querySelectorAll('[data-setting]').map((x) => x.dataset.setting), ['workers', 'limits.max_tasks']);
  assert.deepEqual(adv.querySelectorAll('details.wk-sgroup.adv').map((x) => x.dataset.group), ['team', 'limits']);
  assert.match(adv.textContent, /None of them changes the cost estimate\./);
  assert.equal(adv.querySelector('.wk-advsum').textContent, 'Workers: 3');
  const rows = $('.wk-est').querySelectorAll('tr').slice(1).map((r) => r.children.map((x) => x.textContent));
  assert.deepEqual(rows, [
    ['Planner60 planner calls and 6 closing calls', '66', '$0.8819200,000 tokens in, 4,096 out', 'big$4 in, $20 out per million', '$58.21'],
    ['Work', '300', '$0.6667200,000 tokens in, 4,096 out', 'odd (reviewer)no price set, counted at $4 in, $20 out per million', '$200.00']]);
});

test('a change marks the estimate as old until the save brings the new one', async () => {
  const input = $('[data-k="set-limits.max_model_calls"]');
  answer = [200, { ...form, settings: { ...form.settings, 'limits.max_model_calls': 30 }, advisory: advice(30, 20) }];
  input.value = '30'; input.dispatch('input');
  assert.equal($('.wk-est').classList.contains('old'), true);
  assert.equal($('.wk-est-st').textContent, 'working it out again...');
  await settled(800);
  assert.deepEqual(puts, [{ 'limits.max_model_calls': 30 }]);
  assert.equal($('.wk-est').classList.contains('old'), false);
  assert.equal($('.wk-est-h b').textContent, 'Worst case about $78.21');
  // An advanced setting leaves it alone.
  $('[data-k="set-workers"]').value = '4'; $('[data-k="set-workers"]').dispatch('input');
  assert.equal($('.wk-est').classList.contains('old'), false);
  await settled(800);
});

test('a refused change says the estimate is of the settings before it', async () => {
  answer = [400, { error: 'must be at most 1000', field: 'limits.max_model_calls' }];
  const input = $('[data-k="set-limits.max_model_calls"]');
  input.value = '9999'; input.dispatch('input');
  await settled(800);
  assert.equal($('.wk-est-st').textContent, 'before your last change, which was not saved');
  assert.equal($('.wk-est').classList.contains('old'), true);
});

test('a role without a model shows the default it runs on, or that it has none', async () => {
  const model = (key, label) => ({ key, label, kind: 'text', default: '', help: 'h' });
  const save = async (def, more) => {
    answer = [200, { ...form, settings: { ...form.settings, 'planner.model': '', 'worker.model': '' }, models_by_endpoint: { '': { models: def === null ? [] : ['a', 'b'], default: def || '' } },
      groups: [form.groups[0], { ...form.groups[1], fields: [...form.groups[1].fields, model('planner.model', 'Planner model')] }], ...more }];
    const input = $('[data-k="set-limits.max_model_calls"]');
    input.value = String(Number(input.value) + 1); input.dispatch('input');
    await settled(800);
  };
  await save('a', {});
  assert.equal($('[data-k="set-planner.model"]').children[0].textContent, 'default (a)');
  const why = 'no model is set for the planner, and this server has no default model: choose one in Session settings, Size and cost';
  await save('', { advisory: null, no_estimate: why, no_estimate_field: 'planner.model' });
  assert.equal($('[data-k="set-planner.model"]').children[0].textContent, 'not set: choose a model');
  assert.equal($('.wk-est .dnote').textContent, `No estimate, because Run would be refused: Planner model: ${why}`);
  await save(null, { advisory: null, no_estimate: why, no_estimate_field: 'planner.model' });
  assert.equal($('[data-k="set-planner.model"]').getAttribute('placeholder'), 'not set: type a model name');
});

test('the step says the goal in short, and all of it in its title', () => {
  renderModeBar();
  const bar = document.getElementById('modebar'), work = bar.querySelector('[data-mode="work"]');
  assert.deepEqual(bar.querySelectorAll('.mb-step').map((x) => x.dataset.mode), ['work', 'inspect', 'experiment']);
  assert.ok(work.querySelector('.mb-subj').textContent.length < 60);
  assert.equal(work.getAttribute('title'), `You are in Work: ${long}`);
});
