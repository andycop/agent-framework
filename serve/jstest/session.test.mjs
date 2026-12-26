// The model the tabs of a session are drawn from, the filters and the strings
// of the board: no page here beyond what the modules need to load.
import test from 'node:test';
import assert from 'node:assert/strict';
import { oldSession, live, at } from './dom.mjs';
const { modelOf, budgetAt, axisOf, lanesOf, factsIn, wakeTitle, whyOf } = await import('../static/js/session.js');
const { newFilter, taskRows, findTask, eventRows, newLogFilter, filterParams, readFilter, boardMatch, lit } = await import('../static/js/filters.js');
const { linksOf, layoutOf, heldBy } = await import('../static/js/boardgraph.js');
const { diffLines } = await import('../static/js/reports.js');
const { stepsOf, tallyOf } = await import('../static/js/progress.js');

const strings = (m, kind) => linksOf(m).filter((l) => l.kind === kind).map((l) => `${l.a}>${l.b}`).sort();

test('strings: a session that recorded no uses has them worked out from the ids its texts name', () => {
  const m = modelOf(oldSession());
  assert.deepEqual(strings(m, 'made'), ['T1>F1', 'T1>F4', 'T2>F2', 'T2>F3']);
  assert.deepEqual(strings(m, 'used'), ['F1>T2']); // T1's own F1 in its result is not a use
  assert.deepEqual(strings(m, 'rests'), ['F1>A1', 'F3>A1']);
  assert.equal(m.linksSaid, false); // so the page marks them
  assert.equal(m.A.get('A1').said, false);
});

test('strings: recorded lists win over what the texts name', () => {
  const m = modelOf(oldSession((d) => {
    for (const t of d.tasks) { t.uses = []; t.used = []; }
    d.tasks[1].uses = ['F4']; // its brief still names F1
    d.answer_uses = d.session.goals[0].answer_uses = ['F2'];
  }));
  assert.deepEqual(strings(m, 'used'), ['F4>T2']);
  assert.deepEqual(strings(m, 'rests'), ['F2>A1']);
  assert.equal(m.linksSaid, true);
  assert.equal(m.A.get('A1').said, true);
  assert.deepEqual(m.T.get('T2').used.map((u) => [u.id, u.brief]), [['F4', true]]);
});

test('strings: one list recorded is enough not to read the texts', () => {
  const m = modelOf(oldSession((d) => { d.tasks[1].uses = null; d.tasks[1].used = ['F4']; }));
  assert.deepEqual(strings(m, 'used'), ['F4>T2']);
});

test('facts: used, only in the answer, used nowhere, retracted', () => {
  const fate = (m, id) => m.F.get(id).fate;
  const m = modelOf(oldSession());
  // F2 and F4 came after the last report was begun; while it runs they are only unused so far.
  assert.deepEqual(['F1', 'F2', 'F3', 'F4'].map((f) => fate(m, f)), ['used', 'late', 'report', 'late']);
  assert.deepEqual(['F2', 'F4'].map((f) => fate(modelOf(live(oldSession())), f)), ['loose', 'loose']);
  assert.equal(fate(modelOf(oldSession((d) => { d.findings[0].retracted = true; })), 'F1'), 'gone');
  // Hiding what nothing used takes those notes off the board, no others.
  const all = layoutOf(m, false).pos, few = layoutOf(m, true).pos;
  assert.deepEqual([...all.keys()].filter((k) => !few.has(k)).sort(), ['F2', 'F4']);
});

test('headlines: the recorded one, or the start of the text', () => {
  const m = modelOf(oldSession((d) => { d.findings[0].headline = 'Acme runs the site'; }));
  assert.deepEqual([m.F.get('F1').head, m.F.get('F1').headSaid], ['Acme runs the site', true]);
  assert.equal(m.F.get('F2').headSaid, false);
  assert.match(m.F.get('F2').head, /^The certificate names Acme/);
});

test('board: a column a round, the answer after its goal\'s last round, and what a held note lights', () => {
  const m = modelOf(oldSession()), { pos, cols } = layoutOf(m, false);
  assert.deepEqual(cols.map((c) => (c.a ? c.a.id : 'R' + c.r.n)), ['R1', 'R2', 'A1']);
  assert.ok(pos.get('T1').x < pos.get('T2').x && pos.get('T2').x < pos.get('A1').x);
  for (const [i, a] of [...pos.values()].entries()) for (const b of [...pos.values()].slice(i + 1)) assert.ok(a.x + a.w <= b.x || b.x + b.w <= a.x || a.y + a.h <= b.y || b.y + b.h <= a.y, 'notes overlap');
  const links = linksOf(m);
  assert.deepEqual([...heldBy(m, links, 'F1')].sort(), ['A1', 'F1', 'T1', 'T2']);
  assert.deepEqual([...heldBy(m, links, 'W2')].sort(), ['T2', 'T3']);
  assert.equal(heldBy(m, links, null).size, 0);
});

test('requests: one per website, under the task that asked first', () => {
  const m = modelOf(oldSession());
  assert.deepEqual(m.requests.map((q) => [q.id, q.site, q.task, q.asks.length]), [['D1', 'acme.test', 'T1', 1], ['D2', 'registry.test', 'T3', 1]]);
  assert.deepEqual(m.T.get('T2').needs.map((q) => q.id), ['D1']); // a pointer, not a second row
  assert.deepEqual(m.T.get('T1').needs, []);
  // An older session asked again for the same site from another task: joined.
  const two = modelOf(oldSession((d) => { d.decisions[0].entries = []; d.decisions.push({ ...d.decisions[0], id: 'D3', task: 'T2', created: at(130) }); }));
  assert.equal(two.requests.filter((q) => q.site === 'acme.test').length, 1);
  assert.equal(two.reqOf.get('D3').id, 'D1');
});

const at2 = (m, q) => taskRows(m, q).rows.map((r) => (r.under ? '  ' : '') + r.id);
test('list of work: wakes and tasks are peers in the order they began', () => {
  const m = modelOf(oldSession()), q = newFilter(), got = taskRows(m, q);
  assert.deepEqual(at2(m, q), ['W1', 'T1', 'W2', 'T2', 'T3']); // all three are shown to start with
  assert.deepEqual([got.wakes, got.tasks, got.asks, got.all], [2, 3, 2, 5]);
  assert.deepEqual(got.rows.map((r) => r.asks.map((a) => a.id)), [[], ['D1'], [], [], ['D2']]);
  assert.ok(got.rows.every((r) => !r.under && !r.fold && !r.from));
  // A task that began while no wake ran takes its place by time.
  const late = modelOf(oldSession((d) => { d.tasks[0].created = at(105); d.wakes[0].decided.tasks_added = []; }));
  assert.deepEqual(at2(late, q), ['W1', 'W2', 'T1', 'T2', 'T3']);
});

test('list of work: whose work, each hidden or shown', () => {
  const m = modelOf(oldSession()), q = newFilter();
  q.planner = false; assert.deepEqual(at2(m, q), ['T1', 'T2', 'T3']);
  assert.ok(taskRows(m, q).rows.every((r) => !r.from)); // the person hid the planner: no word of it
  q.team = false; assert.deepEqual(at2(m, q), ['asks-T1', 'asks-T3']); // only the person's, each with who asked
  assert.deepEqual(taskRows(m, q).rows.map((r) => [r.of, r.asks[0].id]), [['T1', 'D1'], ['T3', 'D2']]);
  q.planner = true; q.yours = false; assert.deepEqual(at2(m, q), ['W1', 'W2']);
  q.planner = false; assert.deepEqual(at2(m, q), []);
});

test('list of work: status and words match wakes and tasks alike', () => {
  const m = modelOf(oldSession()), q = newFilter(), hit = (t) => { q.text = t; return taskRows(m, q).rows.map((r) => [r.id, r.from || null]); };
  assert.deepEqual(hit('REGISTRY.test'), [['T3', 'W2']]); // the wake that made it does not match: the task says where it is from
  assert.deepEqual(hit('just started'), [['W1', null]]); // why it woke
  assert.deepEqual(hit('check it'), [['W2', null]]); // the note of its round
  assert.deepEqual(hit('added t2'), [['W2', null]]); // what it decided
  assert.deepEqual(hit('nothing like it'), []);
  assert.equal(findTask(m.T.get('T2'), 'look further').where, 'brief');
  q.text = ''; q.show.add('waiting'); assert.deepEqual(at2(m, q), ['T3']); assert.equal(taskRows(m, q).rows[0].from, 'W2');
  q.show.clear(); q.show.add('done'); assert.deepEqual(at2(m, q), ['W1', 'T1', 'W2', 'T2']);
  assert.deepEqual(Object.fromEntries(taskRows(m, q).chips.map(([k, , n]) => [k, n])), { open: 0, claimed: 0, waiting: 1, done: 4, failed: 0 });
  const run = modelOf(live(oldSession((d) => { Object.assign(d.wakes[1], { ended: '', end_reason: '' }); }))), bad = modelOf(oldSession((d) => { d.wakes[1].end_reason = 'model_error'; }));
  assert.deepEqual([run.W.get('W2').status, bad.W.get('W2').status], ['claimed', 'failed']);
});

test('list of work grouped by wake: nested, and folded at each level', () => {
  const m = modelOf(oldSession((d) => { d.wakes.push({ ...d.wakes[1], wake: 3, run: 'p3', started: at(200), ended: at(210), round: 0, round_note: '', decided: { ...d.wakes[0].decided, tasks_added: [], reports: [2] } }); })), q = newFilter(); q.group = true;
  assert.deepEqual(at2(m, q), ['W1', '  T1', 'W2', '  T2', '  T3', 'W3']);
  assert.deepEqual(taskRows(m, q).rows.map((r) => [r.fold, !!r.thin]), [['open', false], ['open', false], ['open', false], [null, false], ['open', false], [null, true]]); // a wake that made nothing is thin
  q.shut.add('W2'); assert.deepEqual(at2(m, q), ['W1', '  T1', 'W2', 'W3']);
  const w2 = taskRows(m, q).rows[2]; assert.deepEqual([w2.fold, w2.inside], ['shut', 2]); assert.equal(taskRows(m, q).tasks, 3); // folded, not filtered away
  q.shut.add('T1'); assert.deepEqual(taskRows(m, q).rows[1].asks, []);
  q.text = 'registry'; assert.deepEqual(taskRows(m, q).rows.map((r) => [r.id, r.fold, r.from]), [['T3', null, 'W2']]); // a fold never hides what is looked for
  q.text = ''; q.planner = false; assert.deepEqual(at2(m, q), ['T1', 'T2', 'T3']); // flat again
  assert.ok(taskRows(modelOf(live(oldSession())), Object.assign(newFilter(), { group: true, shut: new Set(['W2']) })).rows.find((r) => r.id === 'W2').needs); // it says a question waits inside
});

test('two goals: wake numbers start again, and the first wake counts from the goal before', () => {
  const m = modelOf(oldSession((d) => { d.session.goals.push({ ...d.session.goals[0], n: 2, text: 'And then?' }); d.wakes.push({ ...d.wakes[1], goal: 2, wake: 1, run: 'q1', started: at(400), ended: at(410), decided: { ...d.wakes[1].decided, tasks_added: [{ id: 'T9', calls: 5, uses: null, replaces: '' }] } }); d.tasks.push({ ...d.tasks[1], id: 'T9', goal: 2, created: at(405) }); }));
  assert.deepEqual(at2(m, newFilter()), ['goal-1', 'W1', 'T1', 'W2', 'T2', 'T3', 'goal-2', 'W2.1', 'T9']);
  assert.deepEqual([m.W.get('W2').callsSoFar, m.W.get('W2.1').callsSoFar, budgetAt(m, m.W.get('W2.1')).spent], [4, 2, 0]); // limits are for each goal
  assert.deepEqual([m.W.get('W2.1').prev, m.W.get('W1').prev, m.wakeOfRun.get('q1').id], ['W2', null, 'W2.1']);
});

test('a wake in a few words: what it decided, and why it woke', () => {
  const m = modelOf(oldSession()), w = (did, over) => ({ ...m.W.get('W2'), roundNo: 0, ...over, did: { ...m.W.get('W2').did, tasks_added: [], ...did } }), add = (...ids) => ({ tasks_added: ids.map((id) => ({ id })) });
  assert.equal(wakeTitle(m.W.get('W2')), 'Round 2: added T2 and T3');
  assert.equal(wakeTitle(w({ ...add('T8', 'T9', 'T10', 'T11'), reports: [3] }, { roundNo: 3 })), 'Round 3: added T8 to T11 and updated the report');
  assert.equal(wakeTitle(w({ reports: [4], goal: 'met' })), 'Declared the goal met and updated the report');
  assert.deepEqual([wakeTitle(w({})), wakeTitle(w({}, { status: 'claimed' }))], ['Changed nothing', 'Thinking now']);
  assert.deepEqual(whyOf(m, m.W.get('W2')), { text: 'tasks finished', worked: false });
  const said = modelOf(oldSession((d) => { d.wakes[1].causes = [{ kind: 'task_finished', ids: ['T1'] }, { kind: 'decision_answered_late', ids: ['D1'] }, { kind: 'idle', ids: [] }]; }));
  assert.equal(whyOf(said, said.W.get('W2')).text, 'T1 ended; you answered late about acme.test; no task was open or in hand');
  const wrong = modelOf(oldSession((d) => { d.wakes[1].reason_holds = false; }));
  assert.deepEqual(whyOf(wrong, wrong.W.get('W2')), { text: 'you answered about acme.test', worked: true }); // what had changed, not the record
});

test('the report: what one version changed from the one before', () => {
  assert.deepEqual(diffLines('a\nb\nc\nd', 'a\nB\nc\nd\ne'), [[' ', 'a'], ['-', 'b'], ['+', 'B'], [' ', 'c'], [' ', 'd'], ['+', 'e']]);
  assert.deepEqual(diffLines('same', 'same'), [[' ', 'same']]);
  for (const [a, b] of [['x\ny\nz\nx', 'y\nx\nx'], ['', 'new'], ['q\nq\nq', 'q']]) { const d = diffLines(a, b); assert.equal(d.filter((r) => r[0] !== '+').map((r) => r[1]).join('\n'), a); assert.equal(d.filter((r) => r[0] !== '-').map((r) => r[1]).join('\n'), b); }
});

test('filters in the address and back', () => {
  const q = newFilter(); q.show.add('failed'); q.text = 'crt.sh'; q.planner = false; q.goal = '2'; q.newOnly = true; q.group = true; q.shut.add('W2.1').add('T7');
  const back = readFilter(new URLSearchParams(filterParams(q)));
  assert.deepEqual([[...back.show], back.text, back.planner, back.team, back.yours, back.goal, back.newOnly, back.group, [...back.shut]], [['failed'], 'crt.sh', false, true, true, '2', true, true, ['W2.1', 'T7']]);
  assert.deepEqual(filterParams(newFilter()), []); // nothing in the address until something is changed
  assert.equal(readFilter(new URLSearchParams('show=nonsense,done&ofgoal=x&shut=%3Cb%3E')).show.size, 1);
  assert.deepEqual(lit('a Crt b', 'crt'), [['a ', false], ['Crt', true], [' b', false]]);
  assert.ok(boardMatch('acme').finding({ id: 'F1', text: 'Acme' })); // Inspect's board filter, as before
});

test('event log: by kind, agent, task and words, with counts', () => {
  const m = modelOf(oldSession()), q = newLogFilter(), seqs = () => eventRows(m, q).rows.map((e) => e.seq);
  assert.equal(seqs().length, 12);
  q.who = 'worker-2'; assert.deepEqual(seqs(), [11, 12]);
  q.who = ''; q.task = 'T1'; q.text = 'posted'; assert.deepEqual(seqs(), [5]);
  q.off.add('facts'); assert.deepEqual(seqs(), []);
  assert.equal(eventRows(m, q).counts.facts, 1); // a chip switched off still says how many
});

test('timeline: planner first, idle time cut, times there and back', () => {
  const m = modelOf(oldSession((d) => { d.runs.push({ id: 'w4', agent_name: 'worker-2', agent_role: 'worker', started: at(4000), ended: at(4010), calls: 1 }); d.session.ended = at(4010); }));
  assert.equal(lanesOf(m)[0], 'planner');
  const ax = axisOf(m, Date.parse(at(4010)));
  assert.equal(ax.parts.filter((p) => p.idle).length, 1);
  assert.ok(ax.len < 600e3);
  for (const s of [20, 110, 4005]) assert.ok(Math.abs(ax.t(ax.x(Date.parse(at(s)))) - Date.parse(at(s))) < 50, String(s));
});

test('budget at a wake: what the planner was shown, or added up and said so', () => {
  const m = modelOf(oldSession()), b = budgetAt(m, m.W.get('W2'));
  assert.deepEqual([b.said, b.spent, b.total], [false, 4, 100]);
  const r = modelOf(oldSession((d) => { d.wakes[1].budget = { work_total: 100, work_spent: 9, work_reserved: 10, work_free: 81, in_flight: 0, planner_calls: 2, max_planner_calls: 60, wakes: 2, max_wakes: 30, tasks: 1, max_tasks: 60, wall_seconds: 100, max_wall_seconds: 7200, fetches_left: 0, max_fetches: 0, lookups_left: 0, max_lookups: 0 }; }));
  assert.deepEqual([budgetAt(r, r.W.get('W2')).said, budgetAt(r, r.W.get('W2')).spent, budgetAt(r, r.W.get('W2')).reserved], [true, 9, 10]);
});

test('progress: the steps of a task, growing while it runs', () => {
  const say = (seq, s, type, data) => ({ seq, at: at(s), type, agent: 'worker-1', run: 'w1', task: 'T1', data: { task_id: 'T1', ...data } });
  const m = modelOf(oldSession((x) => { x.events.push(say(20, 12, 'task_claimed'), say(21, 20, 'decision_needed', { decision_id: 'D1' }), say(22, 30, 'decision_answered', { decision_id: 'D1', answer: 'allow' }), say(23, 60, 'task_completed', { status: 'done' })); x.events.sort((a, b) => a.at.localeCompare(b.at)); }));
  assert.deepEqual(stepsOf(m, m.T.get('T1')).map((s) => s.k), ['plan', 'take', 'ask', 'answer', 'fact', 'done']);
  const d = live(oldSession()), before = stepsOf(modelOf(d), modelOf(d).T.get('T3')).length;
  const more = live(oldSession((x) => { x.findings.push({ ...x.findings[0], id: 'F9', task: 'T3', created: at(130) }); x.events.push({ seq: 13, at: at(130), type: 'finding_posted', agent: 'worker-2', run: 'w3', data: { finding_id: 'F9', task_id: 'T3' }, task: 'T3' }); }));
  assert.equal(stepsOf(modelOf(more), modelOf(more).T.get('T3')).length, before + 1);
  assert.deepEqual(tallyOf({ raw: {}, prog: null }), []);
});

test('a session with nothing yet, and one without rounds', () => {
  const m = modelOf(live(oldSession((d) => { d.tasks = []; d.findings = []; d.decisions = null; d.rounds = null; d.wakes = []; d.report_versions = []; d.events = []; })));
  assert.deepEqual([m.tasks.length, m.requests.length, taskRows(m, newFilter()).rows.length], [0, 0, 0]);
  const n = modelOf(oldSession((d) => { d.rounds = []; for (const t of d.tasks) t.round = 0; for (const w of d.wakes) w.round = 0; }));
  assert.equal(layoutOf(n, false).pos.size, 8);
  assert.deepEqual(factsIn('F12, F2 and F12'), ['F2', 'F12']);
});
