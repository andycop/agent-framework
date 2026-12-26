// A session in tabs: the address, the task list with the person's decisions in
// it, the side panel and the two panes, the board, and what stays put while
// the session goes on.
import test from 'node:test';
import assert from 'node:assert/strict';
import { oldSession, live, at, document, window, moves } from './dom.mjs';
const { S, hashFor, h, bootDone } = await import('../static/js/core.js');
const { V, go } = await import('../static/js/workstate.js');
const { drawSession, tick } = await import('../static/js/worktabs.js');
const { HOST } = await import('../static/js/asks.js');
const { newFilter } = await import('../static/js/filters.js');
bootDone();

const main = h('section', { class: 'wk-main' }); document.body.append(main);
let d, read = null, n = 0;
const parts = () => ({ key: S.goal, tabs: ['summary', 'activity', 'board', 'log'], head: () => [h('h1', null, 'The goal')], top: () => [], left: () => [h('p', { class: 'answer' }, d.answer || 'none yet')], read: (x) => { read = x; } });
HOST.draw = (o) => drawSession(main, d, parts(), o); HOST.reload = async () => {};
const $ = (q) => main.querySelector(q), $$ = (q) => main.querySelectorAll(q);
const open = (x, hash = '') => { S.mode = 'work'; S.write = true; d = x; S.goal = 'session:S' + ++n; S.readWork(S.goal, new URLSearchParams(hash)); HOST.draw({}); };
const side = () => $('.wt-side'), key = (k, on = document.activeElement) => on.dispatch('keydown', { key: k });
const update = (x) => { d = x; HOST.draw({}); };
const settled = () => new Promise((r) => setTimeout(r, 1));

test('an old session opens on every tab, and says what was worked out', () => {
  open(oldSession());
  for (const t of ['summary', 'activity', 'board', 'log']) {
    $(`#wt-tab-${t}`).click();
    assert.deepEqual($$('.wt-view').filter((v) => !v.hidden).map((v) => v.id), ['wt-view-' + t]);
    assert.ok(!/undefined|NaN|\[object|null/.test($('#wt-view-' + t).textContent), t);
  }
  $('#wt-tab-board').click(); assert.ok($('.wt-key .wt-derived'));
  go('summary', 'T2'); assert.match(side().textContent, /Facts it used.*worked out/); assert.match(side().textContent, /F1The home page names Acme/);
  go('summary', 'W2'); assert.match(side().textContent, /Budget at that moment.*worked out/);
  assert.ok($$('.wt-lanes .wt-run').every((b) => b.dataset.tip));
});

test('recorded data is not marked as worked out', () => {
  open(oldSession((x) => { for (const t of x.tasks) { t.uses = []; t.used = []; } x.answer_uses = x.session.goals[0].answer_uses = ['F1']; x.wakes[1].causes = [{ kind: 'task_finished', ids: ['T1'] }]; }));
  $('#wt-tab-board').click(); assert.equal($('.wt-key .wt-derived'), null);
  go('summary', 'T2'); assert.ok(!/worked out/.test(side().textContent));
  go('summary', 'W2'); assert.match(side().textContent, /A task ended: T1/); assert.match($('.wt-task[data-ref="W2"]').textContent, /T1 ended/);
});

test('the address holds the tab, the selection and the filter, and brings them back', async () => {
  open(oldSession(), 'view=board&sel=F1&show=done');
  assert.equal(V.tab, 'board'); assert.match(side().textContent, /^FactF1/); assert.deepEqual([...V.q.show], ['done']);
  const p = new URLSearchParams(hashFor().slice(1));
  assert.deepEqual([p.get('mode'), p.get('goal'), p.get('view'), p.get('sel'), p.get('show')], ['work', S.goal, 'board', 'F1', 'done']);
  await settled(); moves.length = 0;
  $('#wt-tab-log').click(); await settled(); go(null, 'T1'); // a tab is a step back; a selection is not
  assert.deepEqual(moves.map((x) => x[0]), ['push', 'replace']);
  S.readWork(S.goal, new URLSearchParams('')); assert.deepEqual([V.tab, V.sel, V.q.show.size], ['summary', null, 0]); // an address without them
  S.readWork(S.goal, new URLSearchParams('view=nonsense&sel=%3Cb%3E')); assert.deepEqual([V.tab, V.sel], ['summary', null]);
  open(oldSession(), 'sel=T99'); assert.equal(side().hidden, true); // not in this session
});

test('tabs by keyboard: arrows, Home and End, one stop for Tab', () => {
  open(oldSession()); $('#wt-tab-summary').focus();
  key('ArrowRight'); assert.equal(V.tab, 'activity'); assert.equal(document.activeElement.id, 'wt-tab-activity');
  key('End'); assert.equal(V.tab, 'log'); key('ArrowRight'); assert.equal(V.tab, 'summary'); key('ArrowLeft'); assert.equal(V.tab, 'log'); key('Home'); assert.equal(V.tab, 'summary');
  assert.deepEqual($$('.wt-tabs [role="tab"]').map((b) => [b.getAttribute('aria-selected'), b.tabIndex]), [['true', 0], ['false', -1], ['false', -1], ['false', -1]]);
});

test('decisions stand under the task that asked, a shared request once', () => {
  open(live(oldSession()));
  const items = $$('.wt-item').map((x) => [x.querySelector('.wt-task').dataset.ref, x.querySelectorAll('.wt-ask').map((a) => a.dataset.ask), x.querySelectorAll('.wt-xref').map((a) => a.textContent)]);
  assert.deepEqual(items, [['W1', [], []], ['T1', ['D1'], []], ['W2', [], []], ['T2', [], ['acme.testsee the request under T1']], ['T3', ['D2'], []]]);
  const d2 = $('.wt-ask[data-ask="D2"]');
  assert.ok(d2.open && d2.querySelector('.wk-dcard[data-decision="D2"] textarea')); // what waits is open, with its form
  assert.ok(!$('.wt-ask[data-ask="D1"]').open);
  assert.equal($('.wt-h2').childNodes[0].textContent, 'Work'); $('[data-chip="yours"]').click(); assert.equal($$('.wt-ask').length + $$('.wt-xref').length, 0); $('[data-chip="yours"]').click();
  $('.wt-xref button').click(); assert.ok($('.wt-ask[data-ask="D1"]').open); assert.equal(V.sel, 'D1'); assert.equal(side().hidden, true);
});

test('the strip points to what waits and does not repeat it', () => {
  open(live(oldSession()));
  const need = $('.wt-need'); assert.match(need.textContent, /Needs your answer1 question.*registry\.test, asked for T3/);
  assert.equal($('.wt-strip').querySelectorAll('input, textarea, .wk-dcard').length, 0);
  assert.equal($$('.wk-dcard[data-decision="D2"]').length, 1); assert.match($('#wt-tab-summary').textContent, /1$/);
  V.q.show.add('done'); V.q.yours = false; HOST.draw({}); assert.equal($('.wt-ask[data-ask="D2"]'), null);
  need.click(); assert.ok($('.wt-ask[data-ask="D2"]').brought); assert.deepEqual([V.q.show.size, V.q.yours], [0, true]); // what hid it is undone
  V.q.group = true; V.q.shut.add('W2').add('T3'); HOST.draw({}); assert.equal($('.wt-ask[data-ask="D2"]'), null); assert.match($('.wt-task[data-ref="W2"]').textContent, /2 folded.*needs your answer/); $('.wt-need').click(); assert.ok($('.wt-ask[data-ask="D2"]')); // and a fold opened
  open(oldSession((x) => { x.decisions[0].new_since_answer = 0; x.decisions.pop(); })); assert.equal($('.wt-strip'), null);
});

test('chips and words narrow the list, and typing keeps its field', () => {
  open(oldSession()); const ids = () => $$('.wt-task').map((b) => b.dataset.ref);
  $('[data-chip="planner"]').click(); assert.deepEqual(ids(), ['T1', 'T2', 'T3']); $('[data-chip="planner"]').click();
  $('[data-chip="waiting"]').click(); assert.deepEqual(ids(), ['T3']); assert.match($('.wt-task').textContent, /from W2/); $('[data-chip="all"]').click();
  const f = $('[data-k="task-find"]'); f.focus(); f.value = 'certificate'; f.setSelectionRange(4, 4); f.dispatch('input');
  assert.equal(document.activeElement.dataset.k, 'task-find'); assert.equal(document.activeElement.value, 'certificate'); assert.equal(document.activeElement.selectionStart, 4);
  assert.deepEqual(ids(), ['T1', 'T2']); assert.ok($$('.wt-tasks mark').length); assert.match($('.wt-count').textContent, /^0 of 2 wakes, 2 of 3 tasks, 1 of 2 decisions/);
  $('[data-k="task-clear"]').click(); assert.equal(ids().length, 5);
});

test('a wake\'s row has the form of a task\'s, and opens the same panel', () => {
  open(oldSession((x) => { x.wakes[1].reason_holds = false; })); const parts = (id) => $(`.wt-task[data-ref="${id}"]`).children.map((c) => c.tagName + '.' + c.className.split(' ')[0]);
  assert.deepEqual(parts('W2'), parts('T2')); const w = $('.wt-task[data-ref="W2"]').textContent;
  assert.match(w, /^doneW2Round 2: added T2 and T32\d\d:\d\dplanneryou answered about acme\.testworked out$/); // the planner's mark is all that tells them apart
  $('.wt-task[data-ref="W2"]').click(); assert.match(side().textContent, /^Wake summary.*Open in Activity/); assert.match(side().textContent, /The record says "tasks finished", which does not fit/);
});

test('grouped by wake: folds stay as they are left', () => {
  open(live(oldSession())); const box = () => $('[data-k="task-group"]'), ids = () => $$('.wt-task').map((b) => b.dataset.ref); assert.equal(box().checked, false); assert.equal($$('.wt-fold').length, 0);
  box().checked = true; box().dispatch('change'); assert.equal($$('.wt-item.under').length, 3);
  $('.wt-fold[data-fold="W1"]').click(); assert.deepEqual(ids(), ['W1', 'W2', 'T2', 'T3']); assert.equal($('.wt-fold[data-fold="W1"]').getAttribute('aria-expanded'), 'false'); assert.equal(V.sel, null); // folding does not select
  update(live(oldSession((x) => { x.version = 'v2'; }))); $('#wt-tab-board').click(); $('#wt-tab-summary').click(); assert.deepEqual(ids(), ['W1', 'W2', 'T2', 'T3']);
  assert.match(hashFor(), /group=wake/); assert.match(hashFor(), /shut=W1/);
  box().checked = false; box().dispatch('change'); assert.equal(ids().length, 5); box().checked = true; box().dispatch('change'); assert.equal(ids().length, 4);
});

test('the report: read once when asked for, and shown as what changed', async () => {
  const asked = []; globalThis.fetch = async (url) => { asked.push(url); const body = { reports: [{ version: 1, text: 'Same line\nOld line' }, { version: 2, text: 'Same line\n<b>New</b> line' }] }; return { ok: true, status: 200, headers: { get: () => 'application/json' }, json: async () => body, text: async () => JSON.stringify(body) }; };
  open(oldSession((x) => { x.report_versions.push({ goal: 1, version: 2, wake: 2, run: 'p2', closing: false, at: at(114), chars: 950, uses: null }); x.wakes[1].decided.reports = [2]; })); go('summary', 'W2'); assert.equal(asked.length, 0);
  $('.wt-report summary').click(); HOST.draw({}); await new Promise((r) => setTimeout(r, 20)); HOST.draw({});
  assert.equal(asked.length, 1); assert.match(asked[0], /\/goals\/1\/reports$/); assert.match($('.wt-diffs').textContent, /1 line as beforeremoved Old lineadded <b>New<\/b> line/); assert.equal($$('.wt-diffs b').length, 0);
});

test('one summary: the side panel and the left pane say the same', () => {
  open(oldSession()); $('.wt-task[data-ref="T1"]').click();
  const beside = side().childNodes.slice(4).map((x) => x.textContent).join('|');
  $('.wt-side [data-act]').click(); assert.equal(V.tab, 'activity'); assert.equal(side().hidden, true);
  const left = $('.wt-pane.left'); assert.equal(left.childNodes.slice(1).map((x) => x.textContent).join('|'), beside); assert.ok(beside.length > 100);
  assert.match($('.wt-pane.right').textContent, /Turn 1: worker-1.*Posted fact: F1/); assert.ok($('.wt-pane.right [data-look="w1"]'));
  assert.match($('.wt-cue').textContent, /You opened T1 from Summary/); $('.wt-cue [data-tab]').click(); assert.deepEqual([V.tab, V.sel], ['summary', 'T1']);
});

test('a wake of the planner opens like a task', () => {
  open(oldSession()); $('.wt-task[data-ref="W2"]').click();
  for (const re of [/Why it woke.*Tasks finished/, /Tasks done: T1/, /New facts: F1, F4/, /You allowed: acme\.test/, /Round 2: Check it/, /T2Check the certificate/]) assert.match(side().textContent, re);
  $('#wt-tab-activity').click(); assert.match($('.wt-pane.left').textContent, /^Wake summary/); assert.ok($('.wt-pane.right [data-look="p2"]'));
});

test('Escape closes the panel and gives the focus back, but not from a field', () => {
  open(oldSession()); const row = $('.wt-task[data-ref="T2"]'); row.focus(); row.click(); assert.equal(side().hidden, false);
  $('[data-k="task-find"]').focus(); key('Escape'); assert.equal(side().hidden, false);
  $('.wt-side [data-shut]').focus(); key('Escape'); assert.equal(side().hidden, true); assert.equal(document.activeElement.dataset.ref, 'T2');
  $('.wt-task[data-ref="T2"]').click(); $('.wt-task[data-ref="T2"]').click(); assert.equal(V.sel, null); // the same row again
});

test('board: a click holds the strings, the round header opens its wake', () => {
  open(oldSession()); $('#wt-tab-board').click(); const note = (id) => $(`.wt-note[data-id="${id}"]`), lit = () => $$('.wt-note.hot').map((x) => x.dataset.id).sort();
  note('F1').dispatch('pointermove'); assert.deepEqual(lit(), ['A1', 'F1', 'T1', 'T2']); $('.wt-stage').dispatch('pointerleave'); assert.deepEqual(lit(), []);
  note('F1').click(); $('.wt-stage').dispatch('pointerleave'); assert.deepEqual(lit(), ['A1', 'F1', 'T1', 'T2']); assert.match(side().textContent, /Used by.*T2/);
  note('F1').click(); assert.deepEqual(lit(), []); assert.equal(side().hidden, true);
  $$('button.rh')[1].click(); assert.equal(V.sel, 'W2'); assert.deepEqual(lit(), ['T2', 'T3']);
  note('A1').click(); assert.match(side().textContent, /Rests on.*F1.*F3/);
  $('[data-set="mode:ledger"]').click(); assert.equal($$('.wt-lrow').length, 4); $('[data-set="mode:notes"]').click();
});

test('the right button drags the board and the timeline, and never opens the browser\'s menu', () => {
  open(oldSession()); $('#wt-tab-board').click(); const st = $('.wt-stage'), place = () => $('.wt-world').style.transform, was = place(), note = $('.wt-note[data-id="T1"]');
  const down = (el, b) => el.dispatch('pointerdown', { button: b, buttons: b === 2 ? 2 : 1, clientX: 300, clientY: 300, pointerId: 1 }), menu = (el) => el.dispatch('contextmenu').defaultPrevented;
  down(note, 2); assert.ok(menu(note)); st.dispatch('pointermove', { buttons: 2, clientX: 220, clientY: 280 }); assert.notEqual(place(), was); st.dispatch('pointerup', { button: 2 }); assert.equal(V.sel, null);
  const still = place(); down(st, 2); assert.ok(menu(st)); st.dispatch('pointerup', { button: 2 }); assert.equal(place(), still); assert.equal(V.sel, null); // held still: nothing
  $('#wt-tab-activity').click(); const sc = $('.wt-scroll'); sc.scrollLeft = 100; const b = $('.wt-run'); down(b, 2); assert.ok(menu(b)); sc.dispatch('pointermove', { buttons: 2, clientX: 250, clientY: 300 }); assert.equal(sc.scrollLeft, 150); sc.dispatch('pointerup', { button: 2 });
  down($('#wt-tab-log'), 2); assert.ok(!menu($('#wt-tab-log'))); // elsewhere the menu is the browser's
});

test('live: what is read, selected, typed and held stays while the session grows', () => {
  const grown = (x) => live(oldSession((y) => { y.version = 'v2'; y.findings.push({ ...y.findings[0], id: 'F9', task: 'T3', created: at(130) }); y.events.push({ seq: 13, at: at(130), type: 'finding_posted', agent: 'worker-2', run: 'w3', data: { finding_id: 'F9', task_id: 'T3' }, task: 'T3' }); if (x) x(y); }));
  open(live(oldSession())); const view = $('#wt-view-summary'); $('.wt-task[data-ref="T3"]').click(); view.scrollTop = 240; side().scrollTop = 90;
  const row = $('.wt-task[data-ref="T1"]'), ta = $('.wk-dcard textarea'); ta.focus(); ta.value = 'Only the public page'; ta.dispatch('input'); ta.setSelectionRange(5, 5);
  assert.ok(!/F9/.test(side().textContent)); update(grown());
  assert.match(side().textContent, /F9/); assert.deepEqual([view.scrollTop, side().scrollTop], [240, 90]); assert.equal($('.wt-task[data-ref="T1"]'), row); // not even redrawn
  assert.equal(document.activeElement.value, 'Only the public page'); assert.equal(document.activeElement.selectionStart, 5);
  $('#wt-tab-board').click(); $('.wt-note[data-id="F1"]').click(); update(live(oldSession())); update(grown());
  assert.deepEqual([V.sel, $('.wt-note.sel').dataset.id, $$('.wt-note.hot').length], ['F1', 'F1', 3]); assert.ok($('.wt-note[data-id="F9"]'));
  $('#wt-tab-log').click(); const first = $('.wt-erow'), count = $$('.wt-erow').length; update(grown((y) => y.events.push({ ...y.events[0], seq: 14, at: at(140) }))); assert.equal($('.wt-erow'), first); assert.equal($$('.wt-erow').length, count + 1);
  $('#wt-tab-activity').click(); $('[data-zoom="4"]').click(); $('.wt-scroll').scrollLeft = 300; tick(); assert.ok(Math.abs($('.wt-scroll').scrollLeft - 300) < 40);
});

test('event log: a row opens what it is about; filters keep the rest', () => {
  open(oldSession()); $('#wt-tab-log').click(); $('[data-k="ev:5"]').click(); assert.equal(V.sel, 'F1'); assert.match(side().textContent, /^FactF1/); assert.ok($('.wt-erow.sel'));
  $('[data-k="ev:7"]').click(); assert.equal(V.sel, 'W2'); $('[data-kind="planning"]').click(); assert.equal($$('.wt-erow.g-planning').length, 0); $('[data-k="log-clear"]').click(); assert.equal($$('.wt-erow').length, 12);
});

test('what an agent wrote is text, never markup or a link', () => {
  const evil = '<img src=x onerror=alert(1)> https://evil.test/x F1';
  open(oldSession((x) => { x.tasks[1].title = evil; x.tasks[1].result = evil; x.findings[0].text = evil; x.decisions[0].question = evil; x.rounds[0].note = evil; x.wakes[0].round_note = evil; x.events[4].summary = evil; }));
  for (const [t, sel] of [['summary', 'T2'], ['activity', 'T2'], ['board', 'F1'], ['log', 'W1']]) { go(t, sel); assert.equal($$('img, a, script, iframe').length, 0, t); assert.ok(main.textContent.includes('<img src=x'), t); }
});

test('a draft with a board has only Summary and Board; read answers through the page', () => {
  const x = oldSession((y) => { y.session.state = y.session.status = 'draft'; for (const t of y.tasks) t.carried = true; }); open(x);
  const p = parts(); p.tabs = ['summary', 'board']; drawSession(main, x, p, {}); assert.deepEqual($$('.wt-tabs [role="tab"]').filter((b) => !b.hidden).map((b) => b.dataset.tab), ['summary', 'board']); assert.match($('.wt-tasks').textContent, /Carried over/);
  open(oldSession()); go('board', 'A1'); $('.wt-side [data-read]').click(); assert.equal(read, 1); assert.ok(newFilter().planner && window);
});
