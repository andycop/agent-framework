// Write mode: start a run from the page, follow the job it starts, and edit
// the model settings. In read-only mode none of these controls exist; the
// header says how to turn them on.
import { $, h, S, api, apiSend, session, firstLine, whenFull, usdText } from './core.js';
import { loadRuns, selectRun } from './runs.js';
import { renderActiveTab } from './view.js';
import { openGroup } from './grid.js';
import { NOT_LISTED, endpointByName, endpointLabel, modelGroups, modelIds, preferredModel, listNote } from './modelpick.js';

let jobTimer = 0;
let lastJob = null;
const clampedOf = new Map(); // job id -> values the server lowered to its ceilings

// noteStart remembers what the server lowered for a job it just started.
export function noteStart(res) {
  if (res && res.job && res.clamped) clampedOf.set(res.job.id, res.clamped);
}

// limitMessage words a start refused by the server's limits, with what is
// left, for the person.
export function limitMessage(ex) {
  if (ex.code === 'busy') return 'A job is already running. Stop it or wait for it to finish.';
  if (ex.code === 'budget_reached') {
    return ex.message + (ex.next_extension_usd ? `. Or add ${usdText(ex.next_extension_usd)} to the budget: the button at the top of the page asks you.` : '.');
  }
  if (ex.code !== 'limit' || !ex.limits) return ex.message;
  const l = ex.limits;
  return `${ex.message}. Left: ${l.starts_this_hour_left} starts this hour, ${l.starts_left} in all, ${l.calls_left} model calls, ` +
    `${l.input_tokens_left} input tokens${l.held_for && l.held_for.length ? ` (more held until board session ${l.held_for[0]} ends)` : ''} (${l.resets}).`;
}
const followed = new Set(); // job ids whose run has been selected already

export async function initWrite() {
  const bar = $('#actions');
  let s;
  try {
    s = await session();
  } catch (e) {
    return; // the connection warning already shows
  }
  if (!s.write) {
    bar.replaceChildren(h('span', { class: 'rohint', title: 'Restart the viewer as: af serve --write' },
      'Read-only. To start runs from here, restart with ', h('code', null, 'af serve --write')));
    return;
  }
  $('.apptitle span').textContent = s.setup ? 'agent-framework runs, write mode, SETUP' : 'agent-framework runs, write mode';
  // Without a peer check (off Linux) the key alone allows changes.
  const agentNote = s.agent_may_start ? h('span', { class: 'rohint warn', title: 'Started with --agent-may-start: a script or AI agent in this page may start runs and forks, within the viewer\'s limits. Every start is printed in af serve\'s terminal.' },
    'Agents may start runs') : null;
  const noPeer = s.peer_checked ? null : h('span', { class: 'rohint warn', title: 'On this system the viewer cannot check which local user sends a change, so anyone who learns the key can make changes' },
    'No local-user check: the key alone allows changes');
  S.write = true;
  if (S.detail) { S.dirty.add('timeline'); renderActiveTab(true); }
  bar.replaceChildren(
    h('button', { id: 'jobPill', class: 'jobpill', type: 'button', hidden: true, onclick: openJob }),
    h('button', { class: 'btn-ghost', type: 'button', onclick: openLaunch }, 'New run'),
    h('button', { class: 'btn-ghost', type: 'button', onclick: () => openSettings() }, 'Settings'),
    ...(noPeer ? [noPeer] : []),
    ...(agentNote ? [agentNote] : []),
  );
  pollJob();
}

// ---------- dialogs ----------
export function dialog(id, title) {
  let d = document.getElementById(id);
  if (d) d.remove();
  d = h('dialog', { id, class: 'dlg', 'aria-label': title });
  d.addEventListener('close', () => d.remove());
  return d;
}
function dlgHead(d, title) {
  return h('div', { class: 'dlg-h' }, h('h2', null, title),
    h('button', { class: 'dlg-x', type: 'button', 'aria-label': 'Close', onclick: () => d.close() }, '\u00D7'));
}
// fill replaces a dialog's content with its header and a padded body.
export function fill(d, title, ...kids) {
  d.replaceChildren(dlgHead(d, title), h('div', { class: 'dlg-body' }, kids));
}
export const field = (label, control, note) => h('label', { class: 'fld' }, h('span', { class: 'fl' }, label), control, note ? h('span', { class: 'fn' }, note) : null);
export const errBox = () => h('div', { class: 'derr', hidden: true, role: 'alert' });
export function showErr(box, msg) { box.hidden = !msg; box.textContent = msg || ''; }
export const jobRunning = () => !!(lastJob && lastJob.state === 'running');

// ---------- advanced options ----------
// advanced builds the collapsed Advanced section shared by the New run box
// and the fork form: the model for a policy's own calls and the policies'
// tuning options (from /api/launch/options). Blank means the default, and
// nothing is sent. extra holds more fields to show first; hint(o) may give
// an option's placeholder. values() returns the request fields that are set,
// or throws on a bad number.
export function advanced(opts, st, auxDefault, extra = [], hint = null) {
  const listId = 'auxChoices' + Math.random().toString(36).slice(2, 8);
  const aux = h('input', { type: 'text', name: 'aux_model', spellcheck: 'false', list: listId, placeholder: auxDefault });
  const choices = h('datalist', { id: listId }, (st.models || []).map((m) => h('option', { value: m })));
  // setChoices offers the models of the endpoint chosen in the form.
  const setChoices = (ids) => choices.replaceChildren(...ids.map((m) => h('option', { value: m })));
  const inputs = (opts.policy_options || []).map((o) => ({
    o, el: h('input', { type: 'number', name: o.key, min: '0', max: String(o.max), step: '1', placeholder: (hint && hint(o)) || `default ${o.default}`, 'aria-label': `${o.policy}: ${o.label}` }),
  }));
  const groups = [...new Set(inputs.map((x) => x.o.policy))].map((p) => h('fieldset', { class: 'fld' },
    h('legend', { class: 'fl' }, `${p} policy`),
    h('div', { class: 'grid4' }, inputs.filter((x) => x.o.policy === p).map((x) => field(x.o.label, x.el, x.o.help)))));
  const summary = h('summary', null, 'Advanced');
  const el = h('details', { class: 'adv' }, summary,
    h('div', { class: 'advbody' },
      extra.length ? h('div', { class: 'grid2' }, extra) : null,
      field('Model for policy calls', h('div', null, aux, choices), 'The model summarise and curate call, on the same endpoint.'),
      groups,
      h('div', { class: 'fn' }, hint ? 'Blank = the parent\'s value, else the policy default. Options for a policy not in use are ignored.'
        : 'Blank = the policy default. Options for a policy not in use are ignored.')));
  function values() {
    const q = {};
    const m = aux.value.trim();
    if (m) q.aux_model = m;
    for (const { o, el: input } of inputs) {
      const t = input.value.trim();
      if (t === '') continue;
      const n = Number(t);
      if (!Number.isInteger(n) || n < 0 || n > o.max) throw new Error(`${o.label}: "${t}" must be a whole number from 0 to ${o.max} (blank = default ${o.default}).`);
      if (n > 0) q[o.key] = n;
    }
    return q;
  }
  // The summary says how many options are set, so a collapsed section still
  // shows that it changes something.
  el.addEventListener('input', () => {
    const n = (aux.value.trim() ? 1 : 0) + inputs.filter((x) => x.el.value.trim() !== '').length +
      extra.filter((f) => [...f.querySelectorAll('input')].some((i) => i.value.trim() !== '')).length;
    summary.textContent = n ? `Advanced (${n} set)` : 'Advanced';
  });
  return { el, values, setChoices };
}

// ---------- endpoint and model choices ----------
// loadEndpoints fetches the endpoints in effect and their models (the
// server asks each endpoint with its own key; the page never sees one).
// It resolves to null when the list cannot be had, and the forms fall back
// to typing a model name.
export async function loadEndpoints(refresh) {
  try {
    return await api('/api/endpoints' + (refresh ? '?refresh=1' : ''));
  } catch (e) {
    return null;
  }
}

// modelPicker builds an endpoint dropdown and a dropdown of that
// endpoint's models, grouped by the server's guess of their kind, with a
// "Not listed" choice that shows a text box for any other name. eps is a
// /api/endpoints answer (or null: then only the text box). opts.endpoint
// and opts.model preselect; opts.onChange runs after either changes;
// opts.allowBlank adds a first model choice meaning the default (its
// label). It returns { el, endpoint(), model(), endpointRecord() }.
export function modelPicker(eps, opts = {}) {
  const list = (eps && eps.endpoints) || [];
  const epSel = h('select', { name: 'endpoint', 'aria-label': opts.endpointLabel || 'Endpoint' },
    list.map((e) => h('option', { value: e.name }, endpointLabel(e))));
  if (!list.length) epSel.append(h('option', { value: '' }, eps ? 'no endpoint is configured' : 'endpoint list unavailable'));
  epSel.value = endpointByName(eps, opts.endpoint) ? opts.endpoint : (eps && eps.default_endpoint) || (list[0] && list[0].name) || '';
  const modelSel = h('select', { name: 'model', 'aria-label': opts.modelLabel || 'Model' });
  const typed = h('input', { type: 'text', name: 'model_not_listed', spellcheck: 'false', placeholder: 'type the model name', 'aria-label': (opts.modelLabel || 'Model') + ', not listed' });
  const note = h('span', { class: 'fn' });
  let wanted = opts.model || '';
  function fillModels() {
    const ep = endpointByName(eps, epSel.value);
    const g = modelGroups(ep);
    const kids = [];
    if (opts.allowBlank) kids.push(h('option', { value: '' }, opts.allowBlank));
    const group = (label, items) => (items.length ? h('optgroup', { label }, items.map((m) => h('option', { value: m.id }, m.label))) : null);
    kids.push(group('Chat models', g.chat), group('May be aliases (the real model is hidden, so runs are harder to compare)', g.alias),
      group('Probably not chat models (a guess from the name)', g.other));
    kids.push(h('option', { value: NOT_LISTED }, 'Not listed: type a name...'));
    modelSel.replaceChildren(...kids.filter(Boolean));
    const ids = modelIds(ep);
    if (wanted && !ids.includes(wanted)) { modelSel.value = NOT_LISTED; typed.value = wanted; }
    else modelSel.value = wanted || (opts.allowBlank ? '' : preferredModel(eps, ep, '') || NOT_LISTED);
    typed.hidden = modelSel.value !== NOT_LISTED;
    note.textContent = eps ? listNote(ep) : 'The endpoint list could not be loaded: type a model name.';
  }
  epSel.addEventListener('change', () => { wanted = ''; fillModels(); if (opts.onChange) opts.onChange(); });
  modelSel.addEventListener('change', () => {
    typed.hidden = modelSel.value !== NOT_LISTED;
    if (!typed.hidden) typed.focus();
    if (opts.onChange) opts.onChange();
  });
  typed.addEventListener('input', () => { if (opts.onChange) opts.onChange(); });
  fillModels();
  const el = h('div', { class: 'modelpick' }, h('div', { class: 'row2' }, epSel, modelSel), typed, note);
  return {
    el,
    endpoint: () => epSel.value,
    model: () => (modelSel.value === NOT_LISTED ? typed.value.trim() : modelSel.value),
    endpointRecord: () => endpointByName(eps, epSel.value),
  };
}

// ---------- new run ----------
// openRunForm opens the New run form; the promise resolves with the dialog
// once the form is drawn. Starting still takes the person's click on Start.
export function openRunForm() { return openLaunch(); }

async function openLaunch() {
  const d = dialog('dlgLaunch', 'New run');
  fill(d, 'New run', h('div', { class: 'dnote' }, 'Loading...'));
  document.body.append(d);
  d.showModal();
  let opts, st, eps;
  try {
    [opts, st, eps] = await Promise.all([api('/api/launch/options'), api('/api/settings'), loadEndpoints()]);
  } catch (e) {
    fill(d, 'New run', h('div', { class: 'derr' }, 'Could not load the form: ' + e.message));
    return;
  }
  const err = errBox();
  const root = h('input', { type: 'text', name: 'root', required: true, spellcheck: 'false', placeholder: 'folder the agent may read' });
  const pick = h('select', { name: 'corpus_pick', 'aria-label': 'Folders in corpus' }, h('option', { value: '' }, opts.corpus.length ? 'Pick a corpus folder...' : 'no corpus folders'));
  for (const c of opts.corpus) pick.append(h('option', { value: c.path }, c.name));
  pick.disabled = !opts.corpus.length;
  pick.addEventListener('change', () => { if (pick.value) root.value = pick.value; });
  const task = h('textarea', { name: 'task', rows: '4', required: true, placeholder: 'What should the agent do?' });
  const policy = h('select', { name: 'policy' }, opts.policies.map((p) => h('option', { value: p, selected: p === opts.defaults.policy }, p)));
  const toolBoxes = opts.tools.map((t) => h('label', { class: 'chk' },
    h('input', { type: 'checkbox', name: 'tools', value: t, checked: opts.defaults.tools.includes(t) }), t));
  const num = (name, value, min) => h('input', { type: 'number', name, value: String(value), min: String(min), step: '1' });
  const turns = num('max_turns', opts.defaults.max_turns, 1);
  const durIn = h('input', { type: 'text', name: 'max_duration', value: opts.defaults.max_duration, spellcheck: 'false' });
  const target = num('target', opts.defaults.target, 0);
  const windowIn = num('window', opts.defaults.window, 0);
  const temp = h('input', { type: 'text', name: 'temperature', placeholder: 'server default', inputmode: 'decimal' });
  const submit = h('button', { class: 'btn-primary', type: 'submit' }, 'Start run');
  const busy = h('div', { class: 'dnote', hidden: true }, 'A job is running. Stop it or wait for it to finish before starting another.');
  const adv = advanced(opts, st, "the run's model");
  // The model for policy calls is on the run's endpoint, so its choices follow it.
  const picker = modelPicker(eps, { model: st.model || '', onChange: () => adv.setChoices(modelIds(picker.endpointRecord())) });
  adv.setChoices(modelIds(picker.endpointRecord()));

  const endpoint = eps && !eps.endpoints.length
    ? h('div', { class: 'derr' }, st.setup ? 'No endpoint is set. Open Settings and enter a base URL first.' : (st.setup_hint || 'No endpoint is set.'))
    : null;

  const form = h('form', { class: 'dlg-form', novalidate: true },
    endpoint,
    !opts.can_launch ? h('div', { class: 'derr' }, opts.problem || 'This server cannot launch programs.') : null,
    field('Root folder', h('div', { class: 'row2' }, root, pick), opts.roots_hint || 'The agent can only read inside this folder.'),
    field('Task', task),
    field('Endpoint and model', picker.el, 'Pick the endpoint first; its key stays on the server and goes only to that endpoint.'),
    field('Context policy', policy),
    h('fieldset', { class: 'fld' }, h('legend', { class: 'fl' }, 'Tools'), h('div', { class: 'chks' }, toolBoxes)),
    h('div', { class: 'grid4' },
      field('Max turns', turns), field('Max duration', durIn, 'e.g. 90s, 15m'),
      field('Target tokens', target, '0 = none'), field('Context window', windowIn, '0 = unknown')),
    h('div', { class: 'grid4' }, field('Temperature', temp, 'empty = server default')),
    adv.el,
    err, busy,
    h('div', { class: 'dlg-b' }, h('button', { class: 'btn-ghost', type: 'button', onclick: () => d.close() }, 'Cancel'), submit));

  const running = lastJob && lastJob.state === 'running';
  busy.hidden = !running;
  submit.disabled = running || !opts.can_launch;

  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    showErr(err, '');
    let extra;
    try { extra = adv.values(); } catch (ex) { showErr(err, ex.message); return; }
    const body = {
      root: root.value, task: task.value, endpoint: picker.endpoint(), model: picker.model(), policy: policy.value,
      tools: toolBoxes.map((l) => l.querySelector('input')).filter((c) => c.checked).map((c) => c.value),
      max_turns: Number(turns.value), max_duration: durIn.value.trim(),
      target: Number(target.value || 0), window: Number(windowIn.value || 0),
      ...extra,
    };
    if (temp.value.trim() !== '') {
      const t = Number(temp.value);
      if (!Number.isFinite(t)) { showErr(err, 'Temperature must be a number.'); return; }
      body.temperature = t;
    }
    submit.disabled = true;
    try {
      const res = await apiSend('POST', '/api/launch/run', body);
      noteStart(res);
      d.close();
      setJob(res.job);
      openJob();
      pollJob();
    } catch (ex) {
      showErr(err, limitMessage(ex));
      submit.disabled = false;
    }
  });
  fill(d, 'New run', form);
  task.focus();
  return d;
}

// ---------- the job ----------
export async function pollJob() {
  clearTimeout(jobTimer);
  let res;
  try {
    res = await api('/api/launch/job');
  } catch (e) {
    jobTimer = setTimeout(pollJob, 3000);
    return;
  }
  setJob(res.job);
  // Fast while a job runs; slowly otherwise, so a job started from another
  // tab shows up here too.
  jobTimer = setTimeout(pollJob, res.job && res.job.state === 'running' ? 1000 : 5000);
}

let seenFirst = false;
export function setJob(j) {
  lastJob = j;
  S.job = j;
  // A job that had already finished when the page opened is not followed:
  // opening the page should not jump away from the run in the address.
  if (!seenFirst) {
    seenFirst = true;
    if (j && j.state !== 'running') followed.add(j.id);
  }
  const pill = $('#jobPill');
  if (pill) {
    pill.hidden = !j;
    if (j) {
      pill.className = 'jobpill ' + j.state;
      pill.textContent = `af ${j.command}: ${j.state}`;
    }
  }
  // A fork job: open its group's grid as soon as af fork reports the group;
  // the grid then fills as the runs finish. A dry run reports none.
  if (j && j.command === 'fork') {
    if (j.group && !followed.has(j.id)) {
      followed.add(j.id);
      loadRuns();
      openGroup(j.group);
    }
  } else if (j && j.runs.length && !followed.has(j.id)) {
    // Select the run the job created as soon as it is in the database; the
    // run view then follows it live as it does for any running run.

    // A chat sent from Work's chat column, or a draft session run from
    // Work, is followed there (chat.js, work.js), so the page stays in Work
    // rather than moving to Inspect.
    followed.add(j.id);
    loadRuns();
    if (!((j.command === 'chat' || j.command === 'board') && S.mode === 'work')) selectRun(j.runs[0]);
    // A chat started elsewhere (an in-page agent's af.write.start): Work's
    // chat column moves to it.
    else if (j.command === 'chat' && S.followChatJob) S.followChatJob(j);
  }
  const d = document.getElementById('dlgJob');
  if (d) renderJob(d, j);
}

export function openJob() {
  const d = dialog('dlgJob', 'Job');
  document.body.append(d);
  renderJob(d, lastJob);
  d.showModal();
}

function renderJob(d, j) {
  const outEl = d.querySelector('pre.joblog');
  const atBottom = !outEl || outEl.scrollTop + outEl.clientHeight >= outEl.scrollHeight - 8;
  const keepTop = outEl ? outEl.scrollTop : 0;
  if (!j) {
    fill(d, 'Job', h('div', { class: 'dnote' }, 'No job has been started.'));
    return;
  }
  const err = errBox();
  const stop = j.state === 'running' ? h('button', { class: 'btn-danger', type: 'button', onclick: async () => {
    stop.disabled = true;
    stop.textContent = 'Stopping...';
    try { setJob((await apiSend('POST', '/api/launch/stop')).job); } catch (e) { showErr(err, e.message); stop.disabled = false; }
  } }, 'Stop') : null;
  const runs = j.group
    ? [h('button', { class: 'btn-ghost', type: 'button', onclick: () => { openGroup(j.group); d.close(); } }, `Open group ${j.group} (${j.runs.length} run${j.runs.length === 1 ? '' : 's'} so far)`)]
    : j.runs.slice(0, 3).map((id) => h('button', { class: 'btn-ghost', type: 'button', onclick: () => { selectRun(id); d.close(); } }, 'Open run ' + id));
  const log = h('pre', { class: 'content joblog', tabindex: '0' }, j.output || '(no output yet)');
  fill(d, `Job ${j.id}: af ${j.command}`,
    h('div', { class: 'dh' }, h('span', { class: 'status ' + (j.state === 'running' ? 'running' : j.state === 'exited' ? 'ok' : 'fail') }, j.state),
      h('span', { class: 'dnote' }, `started ${whenFull(j.started)}`, j.ended ? `, ended ${whenFull(j.ended)}` : '', j.exit_code != null ? `, exit code ${j.exit_code}` : '')),
    j.error ? h('div', { class: 'derr' }, j.error) : null,
    clampedOf.has(j.id) ? h('div', { class: 'dnote' }, 'Lowered to this viewer\'s ceilings (restart with af serve --write --setup to go higher): ',
      Object.entries(clampedOf.get(j.id)).map(([k, v]) => `${k.replace(/_/g, ' ')} ${v}`).join(', ')) : null,
    h('div', { class: 'dl' }, 'Command'),
    h('pre', { class: 'content small' }, ['af', j.command, ...j.args].map((a) => (a.includes('\n') ? firstLine(a) + ' ...' : a)).join('\n')),
    h('div', { class: 'dl' }, 'Output', j.output_dropped ? h('span', { class: 'fn' }, ` (first ${j.output_dropped} bytes dropped)`) : null),
    log,
    err,
    h('div', { class: 'dlg-b' }, runs.length ? runs : h('span', { class: 'dnote' }, j.state === 'running' ? 'Waiting for the run to appear in the database...' : 'No run was recorded.'),
      h('span', { class: 'spacer' }), stop, h('button', { class: 'btn-ghost', type: 'button', onclick: () => d.close() }, 'Close')));
  if (!runs.length && j.command === 'fork' && j.args.includes('-dry-run')) d.querySelector('.dlg-b .dnote').textContent = 'A dry run: nothing was called or written.';
  log.scrollTop = atBottom ? log.scrollHeight : keepTop;
}

// ---------- settings ----------
// openSettingsForm opens Settings; the promise resolves with the dialog once
// the form is drawn. Saving still takes the person's click on Save.
export function openSettingsForm() { return openSettings(false); }

// ---------- budget ----------
// openBudget shows the starts refused for want of money, each with the one
// step the person may add. Approving starts nothing: they run it again.
export async function openBudget(done) {
  const d = dialog('dlgBudget', 'Budget');
  document.body.append(d);
  d.showModal();
  const err = errBox();
  const show = (b, said) => {
    const wait = (b.requests || []).filter((q) => q.state === 'pending');
    fill(d, 'Budget reached',
      said ? h('div', { class: 'okbox', role: 'status' }, said) : null,
      h('div', { class: 'dnote' }, `${usdText(b.budget.spent_usd)} spent and ${usdText(b.budget.reserved_usd)} reserved of ${usdText(b.budget.total_usd)}; ${usdText(b.budget.left_usd)} left.`),
      wait.map((q) => h('div', { class: 'fld', data: { request: q.id } },
        h('span', { class: 'fl' }, `${q.kind}: ${q.for}`), h('div', null, `Asked by ${q.by}. ${q.text}`), q.price_note ? h('div', { class: 'fn' }, q.price_note) : null,
        h('div', { class: 'dlg-b' }, h('button', { type: 'button', class: 'btn-ghost', onclick: () => answer(q, false) }, 'Refuse'),
          h('button', { type: 'button', class: 'btn-primary', onclick: () => answer(q, true) }, `Add ${usdText(q.extension_usd)}`)))),
      wait.length ? null : h('div', { class: 'dnote' }, 'Nothing waits for you.'), err);
    if (done) done();
  };
  const answer = async (q, approve) => {
    showErr(err, '');
    try {
      const b = await apiSend('POST', '/api/budget/requests/' + encodeURIComponent(q.id), { approve });
      show(b, approve ? `The budget is now ${usdText(b.budget.total_usd)}. Nothing was started: start ${q.session ? `session ${q.session}` : 'it'} again when you are ready.` : 'Refused. The budget is as it was.');
    } catch (e) { showErr(err, e.message); }
  };
  try { show(await api('/api/budget'), ''); } catch (e) { fill(d, 'Budget reached', h('div', { class: 'derr' }, e.message)); }
}

// ---------- known state and refusals ----------
// For the person only: the server refuses both routes to an agent, and
// neither is drawn in a window an agent opened.

// diffText is one setting that differs from the known state.
export function diffText(x) {
  const by = x.changed_by ? ` (changed by ${x.changed_by})` : ' (no change of it through this page is on record)';
  if (!x.old && !x.new) return `${x.field} ${x.what}${by}`;
  if (!x.old) return `${x.field} added: ${x.new}${by}`;
  if (!x.new) return `${x.field} removed: was ${x.old}${by}`;
  return `${x.field}: ${x.old} is now ${x.new}${by}`;
}

// knownStateView is the Settings dialog's block: how this instance differs
// from the state the person saved, and how to go back to it. A reset
// restarts the container, so it is a command, not a button.
export function knownStateView() {
  const box = h('div', { class: 'dnote' }, 'Loading...');
  const show = (r) => box.replaceChildren(...[
    h('div', null, r.verdict),
    r.settings_problem ? h('div', null, r.settings_problem) : null,
    r.settings.length ? h('ul', { class: 'ks-list' }, r.settings.map((x) => h('li', null, diffText(x)))) : null,
    r.files.length ? h('div', null, 'In the data folder and not put there by af:') : null,
    r.files.length ? h('ul', { class: 'ks-list' }, r.files.map((x) => h('li', null, `${x.name} (${x.kind}, ${x.size} bytes, ${whenFull(x.modified)})`))) : null,
    r.known_set
      ? h('div', null, 'To move everything to an archive folder and start again from the known state: ', h('code', null, './run app reset'))
      : h('div', null, 'To keep the settings as they are now as the known state: ', h('code', null, './run app known save')),
  ].filter(Boolean));
  api('/api/state').then(show, (e) => box.replaceChildren('Could not load it: ' + e.message));
  return h('div', { class: 'fld' }, h('span', { class: 'fl' }, 'Known state'), box);
}

// refusedButton opens the list of what was refused in a session; null when
// nothing was.
export function refusedButton(session) {
  const n = (session && session.refusals) || 0;
  return n ? h('button', { type: 'button', class: 'linkbtn', title: 'Requests of this session\'s agents that the server refused', onclick: () => openRefusals(session.id) }, `refused: ${n}`) : null;
}

export async function openRefusals(id) {
  const title = 'Refused requests';
  const d = dialog('dlgPerson', title);
  document.body.append(d);
  d.showModal();
  try {
    const b = await api(`/api/board/sessions/${encodeURIComponent(id)}/refusals`);
    fill(d, title,
      h('div', { class: 'dnote' }, `${b.total} in session ${b.session}, newest first. A refusal says what was asked for and not why: it can come from a bug or a retry.`),
      h('ul', { class: 'ks-list' }, b.refusals.map((x) => h('li', null,
        h('b', null, x.method || 'more requests'), ` by ${x.agent || x.job_kind || 'not known'}, ${whenFull(x.at)}${x.count > 1 ? ` (${x.count} requests)` : ''}: ${x.reason}`))));
  } catch (e) { fill(d, title, h('div', { class: 'derr' }, e.message)); }
}

// ---------- model facts ----------
// factsEditor edits one endpoint's per-model facts (trackA): the context
// window, how many calls it serves at once, and the token estimate ratio.
// Blank means unknown. Rows follow the endpoint's model list as it is
// edited (getModels); a model with facts that the list no longer names is
// kept as a row, marked, so it is never dropped silently. With no list, the
// rows are free (a model name each). Setup mode only, else read-only.
// The window is the model's true one (it may be far above this server's
// ceiling, which drafts clamp to); the bounds are the server's
// (model_facts_bounds) when it sends them.
const FACTS = [
  { key: 'context_window', label: 'Context window', unit: 'tokens', min: 1024, max: null, step: 1, what: 'How many tokens the model can take in one call.' },
  { key: 'max_concurrent_calls', label: 'Calls at once', unit: '', min: 1, max: 16, step: 1, what: 'How many calls to this model may run at once.' },
  { key: 'estimate_ratio', label: 'Estimate ratio', unit: '', min: 0.5, max: 4, step: 0.01, what: 'How far our token estimate is off for this model: actual divided by estimated.' },
  // 0 is a price like any other (free); both prices or neither.
  { key: 'input_price_per_mtok', label: 'Input price', unit: '$ per million', min: 0, max: 10000, step: 'any', zero: true, what: 'US dollars per million input tokens; 0 is free.' },
  { key: 'output_price_per_mtok', label: 'Output price', unit: '$ per million', min: 0, max: 10000, step: 'any', zero: true, what: 'US dollars per million output tokens; 0 is free.' },
];
// measured: the ratios trackD's runs measured, keyed by model ({ratio,
// run, calls}), when the server says; nothing is computed here. bounds:
// model_facts_bounds ({key: [min, max]}), when sent.
function factsEditor(facts, getModels, setup, label, measured = {}, bounds = {}) {
  const vals = new Map(Object.entries(facts || {}).map(([m, f]) => [m, { ...f }]));
  const free = []; // model names typed in free rows, when the endpoint lists none
  const box = h('div', { class: 'facts' });
  let marks = new Map();
  const numIn = (m, f) => {
    const v = vals.get(m) && vals.get(m)[f.key];
    const [min, max] = bounds[f.key] || [f.min, f.max];
    const el = h('input', { type: 'number', min: String(min), max: max ? String(max) : null, step: String(f.step), value: v || (f.zero && v === 0) ? String(v) : '', placeholder: 'unknown',
      'aria-label': `${f.label} of ${m || 'this model'}${label ? ' on ' + label : ''}`, disabled: !setup,
      oninput: (e) => { const x = vals.get(m) || {}; const n = e.target.value === '' ? 0 : Number(e.target.value); if (n || (f.zero && e.target.value !== '')) x[f.key] = n; else delete x[f.key]; vals.set(m, x); } });
    return el;
  };
  function draw() {
    const listed = getModels();
    const rows = [];
    const names = listed.length ? listed : free;
    const extra = [...vals.keys()].filter((m) => !names.includes(m) && Object.keys(vals.get(m) || {}).length);
    for (const m of [...names, ...extra]) {
      const gone = listed.length && !listed.includes(m);
      const bad = marks.get(m);
      rows.push(h('tr', { class: (gone ? 'gone' : '') + (bad ? ' bad' : ''), data: { model: m } },
        h('th', { scope: 'row' }, m, gone ? h('span', { class: 'fn warn' }, ' not in the list: add it back, or clear these to drop them') : null),
        FACTS.map((f) => h('td', null, numIn(m, f),
          f.key === 'estimate_ratio' && measured[m] && measured[m].ratio ? h('span', { class: 'fn measured', title: measured[m].run ? `the newest of those calls: run ${measured[m].run}` : '' },
            ` measured ${Number(measured[m].ratio).toFixed(2)} (median of the last ${measured[m].calls ? measured[m].calls + ' ' : ''}call${measured[m].calls === 1 ? '' : 's'})`) : null)),
        bad ? h('td', { class: 'derr' }, bad) : h('td')));
    }
    if (!listed.length && setup) {
      const name = h('input', { type: 'text', spellcheck: 'false', placeholder: 'model name', 'aria-label': 'Model name for new facts' });
      rows.push(h('tr', { class: 'add' }, h('th', null, name), h('td', { colspan: '6' },
        h('button', { type: 'button', class: 'btn-ghost', onclick: () => { const m = name.value.trim(); if (m && !free.includes(m) && free.length < 50) { free.push(m); draw(); } } }, 'Add facts for this model'))));
    }
    box.replaceChildren(rows.length ? h('table', { class: 'facts-t' },
      h('thead', null, h('tr', null, h('th', null, 'Model'), FACTS.map((f) => h('th', { title: f.what }, f.label, f.unit ? h('span', { class: 'fn' }, ' ' + f.unit) : null,
        h('div', { class: 'facts-what' }, f.what))), h('th'))),
      h('tbody', null, rows)) : h('span', { class: 'fn' }, setup ? 'List the models first; each gets a row here.' : 'None saved.'));
  }
  draw();
  for (const m of Object.keys(facts || {})) if (!getModels().length && !free.includes(m)) free.push(m);
  draw();
  return {
    el: box, refresh: draw,
    mark(m, msg) { marks = new Map(m ? [[m, msg]] : []); draw(); return vals.has(m) || getModels().includes(m) || free.includes(m); },
    values() {
      const out = {};
      for (const [m, f] of vals) {
        const keep = {};
        for (const x of FACTS) if (f[x.key] || (x.zero && f[x.key] === 0)) keep[x.key] = f[x.key];
        if (Object.keys(keep).length) out[m] = keep;
      }
      return out;
    },
  };
}
// endpointRows edits the named endpoints: name, base URL, key reference and
// hand-written models per row. The older extra endpoints (base URLs only)
// are shown as rows named extra-<n> with no key, and saved as such.
function endpointRows(st, setup) {
  const box = h('div', { class: 'eprows' });
  const rows = [];
  const add = (e) => {
    const name = h('input', { type: 'text', name: 'endpoint_name', spellcheck: 'false', value: e.name || '', placeholder: 'name', 'aria-label': 'Endpoint name', disabled: !setup });
    const url = h('input', { type: 'url', name: 'endpoint_base_url', spellcheck: 'false', value: e.base_url || '', placeholder: 'https://host/v1', 'aria-label': 'Base URL', disabled: !setup });
    const ref = h('input', { type: 'text', name: 'endpoint_key_ref', spellcheck: 'false', autocomplete: 'off', value: e.key_ref || '', placeholder: 'env:AF_KEY_NAME, or blank for no key', 'aria-label': 'Key reference', disabled: !setup });
    const models = h('input', { type: 'text', name: 'endpoint_models', spellcheck: 'false', value: (e.models || []).join(', '), placeholder: 'models (blank: ask the endpoint)', 'aria-label': 'Models, comma list', disabled: !setup });
    const state = e.key_problem ? h('span', { class: 'fn warn' }, e.key_problem) : (e.key_ref ? h('span', { class: 'fn' }, e.key_set ? 'key set' : 'key not set') : null);
    const facts = factsEditor(e.model_facts, () => models.value.split(',').map((m) => m.trim()).filter(Boolean), setup, e.name,
      st.measured_ratios || {}, st.model_facts_bounds || {});
    models.addEventListener('input', () => facts.refresh());
    const nf = Object.keys(e.model_facts || {}).length;
    const row = h('div', { class: 'eprow' }, h('div', { class: 'grid4' }, name, url, ref, models), state,
      h('details', { class: 'facts-d' }, h('summary', null, 'Model facts', h('span', { class: 'fn' }, nf ? ` (${nf} saved)` : ' (none saved)')), facts.el));
    const entry = { row, name, url, ref, models, facts };
    row.append(h('button', { type: 'button', class: 'btn-ghost', disabled: !setup, onclick: () => { rows.splice(rows.indexOf(entry), 1); row.remove(); } }, 'Remove'));
    rows.push(entry);
    box.append(row);
  };
  for (const e of st.model_endpoints || []) add(e);
  const bare = (u) => String(u || '').replace(/\/+$/, '').toLowerCase();
  const taken = new Set([bare(st.base_url), ...(st.model_endpoints || []).map((e) => bare(e.base_url))]);
  let n = 0;
  for (const u of st.endpoints || []) {
    if (taken.has(bare(u))) continue;
    taken.add(bare(u));
    add({ name: `extra-${++n}`, base_url: u });
  }
  const more = h('button', { type: 'button', class: 'btn-ghost', disabled: !setup, onclick: () => add({}) }, 'Add an endpoint');
  if (!rows.length && !setup) box.append(h('span', { class: 'fn' }, 'None.'));
  return {
    el: h('div', null, box, setup ? more : null),
    values: () => rows.map((r) => ({
      name: r.name.value.trim(), base_url: r.url.value.trim(), key_ref: r.ref.value.trim(),
      models: r.models.value.split(',').map((m) => m.trim()).filter(Boolean),
      model_facts: r.facts.values(),
    })),
    facts: () => rows.map((r) => r.facts),
  };
}

// person: the person opened it themselves, so it also shows what is only for
// them.
async function openSettings(person = true) {
  const d = dialog('dlgSettings', 'Settings');
  fill(d, 'Settings', h('div', { class: 'dnote' }, 'Loading...'));
  document.body.append(d);
  d.showModal();
  let st;
  try {
    st = await api('/api/settings');
  } catch (e) {
    fill(d, 'Settings', h('div', { class: 'derr' }, 'Could not load settings: ' + e.message));
    return;
  }
  renderSettings(d, st, '', person);
  return d;
}

const src = (s) => (s === 'unset' ? '' : ` (from the ${s})`);

function envNote(st, name, source) {
  if (source !== 'environment') return null;
  return `${name} is set in the environment af serve was started from, so it is used instead of the saved value.`;
}

// lockNote says why a field cannot be changed here and how to unlock it.
const lockNote = () => h('span', { class: 'lock-note' }, 'Locked. Restart with ', h('code', null, 'af serve --write --setup'), ' to change it.');
const lines = (t) => t.split('\n').map((m) => m.trim()).filter(Boolean);

function renderSettings(d, st, saved, person) {
  const err = errBox();
  const setup = !!st.setup;
  const base = h('input', { type: 'url', name: 'base_url', value: st.saved_base_url, spellcheck: 'false', placeholder: 'http://localhost:8080/v1', disabled: !setup });
  const model = h('input', { type: 'text', name: 'model', value: st.saved_model, spellcheck: 'false' });
  const models = h('textarea', { name: 'models', rows: '4', spellcheck: 'false' }, st.saved_models.join('\n'));
  const clear = h('input', { type: 'checkbox', name: 'clear_key', disabled: !setup || !st.saved_key_set });
  const roots = h('textarea', { name: 'roots', rows: '3', spellcheck: 'false', disabled: !setup }, st.roots_source === 'settings file' ? st.roots.join('\n') : '');
  const named = endpointRows(st, setup);
  const facts = factsEditor(st.saved_model_facts, () => lines(models.value), setup, 'the default endpoint', st.measured_ratios || {}, st.model_facts_bounds || {});
  models.addEventListener('input', () => facts.refresh());
  const bud = st.budget || {};
  const budget = h('input', { type: 'number', name: 'budget_usd', min: '0', max: '1000000', step: 'any', value: st.saved_budget_usd == null ? '' : String(st.saved_budget_usd), placeholder: '100', disabled: !setup });
  const submit = h('button', { class: 'btn-primary', type: 'submit' }, 'Save');
  const rootsNow = st.roots.length ? st.roots.join(', ') : 'none';
  const inEffect = h('dl', { class: 'kv' },
    h('dt', null, 'endpoint'), h('dd', null, st.base_url || 'not set', src(st.base_url_source)),
    h('dt', null, 'model'), h('dd', null, st.model || 'not set', src(st.model_source)),
    h('dt', null, 'key'), h('dd', null, st.key_set ? 'set' : 'not set', src(st.key_source)),
    h('dt', null, 'root folders'), h('dd', null, setup ? 'any folder (setup mode)' : rootsNow,
      !setup && st.roots_source === 'default' ? ' (the default: the corpus folder)' : '', !setup && st.roots_source === 'settings file' ? ' (from the settings file)' : ''));
  const rootsNote = setup
    ? 'One folder per line. Outside setup mode, runs, forks and chats may read only inside these. Blank means the corpus folder next to af serve, when there is one.'
    : lockNote();
  const form = h('form', { class: 'dlg-form', novalidate: true },
    h('div', { class: 'dl' }, 'In effect'), inEffect,
    setup
      ? h('div', { class: 'okbox', role: 'status' }, 'Setup mode: the endpoints, keys and root folders can be changed. Restart without --setup when done.')
      : (st.setup_hint ? h('div', { class: 'dnote lock-box' }, st.setup_hint) : null),
    saved ? h('div', { class: 'okbox', role: 'status' }, saved) : null,
    h('div', { class: 'dl' }, 'Saved settings'),
    field('Endpoint base URL', base, setup ? (envNote(st, 'AF_BASE_URL', st.base_url_source) || 'http or https, without a key in it') : lockNote()),
    field('Default model', model, envNote(st, 'AF_MODEL', st.model_source)),
    field('Models to offer', models, 'One per line.'),
    h('fieldset', { class: 'fld' }, h('legend', { class: 'fl' }, 'Model facts'), facts.el,
      h('span', { class: 'fn' }, setup
        ? 'What you know about each model, used to size its context and pace its calls. Blank means unknown. Give the model\'s true window, even above this server\'s ceiling: a draft takes the smaller of the two. Calls at once 1 to 16, estimate ratio 0.5 to 4. Saved with the model list.'
        : lockNote())),
    field('Budget in US dollars', budget, h('span', null,
      `${usdText(bud.spent_usd)} spent and ${usdText(bud.reserved_usd)} reserved of ${usdText(bud.total_usd)}` +
      `${bud.extended_usd ? ` (${usdText(bud.budget_usd)} and ${bud.extensions} extension${bud.extensions === 1 ? '' : 's'}, ${usdText(bud.extended_usd)})` : ''}, ${usdText(bud.left_usd)} left. ` +
      `The next extension you could approve is ${usdText(bud.next_extension_usd)}. What this server may spend until it is restarted; blank means 100. ` +
      'A model with no price counts at the highest price on its endpoint, or at $10 in and $50 out when none has one. ', setup ? null : lockNote())),
    h('div', { class: 'fld' }, h('span', { class: 'fl' }, 'API key'),
      h('span', { class: 'fn' }, st.key_set ? `Set${src(st.key_source)}. ` : 'Not set. ',
        'Keys are never typed or saved here: the default endpoint\'s key comes from AF_API_KEY (in .env, or the environment af serve starts from), and each endpoint below names its own variable.')),
    st.saved_key_set ? h('div', { class: 'dnote lock-box' }, 'This settings file still holds a key saved by an older version. It is still used, but nothing can be saved until it is removed: move it to AF_API_KEY, then, in setup mode (af serve --write --setup), tick this and save.',
      h('label', { class: 'chk' }, clear, 'Remove the saved key')) : null,
    field('Allowed root folders', roots, rootsNote),
    h('fieldset', { class: 'fld' }, h('legend', { class: 'fl' }, 'More endpoints'), named.el,
      h('span', { class: 'fn' }, setup
        ? 'The endpoint above is offered as "default". Each one here is offered by name in New run, the fork form and the chat. Its key comes from the environment variable you name, written env:AF_KEY_<NAME> (set it in .env or before starting af serve); the key itself is never typed or stored here. Leave Models blank to list them from the endpoint.'
        : lockNote())),
    h('div', { class: 'dnote' }, 'Saved in ', h('code', null, st.path), ', readable only by you.'),
    person ? knownStateView() : null,
    err,
    h('div', { class: 'dlg-b' }, h('button', { class: 'btn-ghost', type: 'button', onclick: () => d.close() }, 'Close'), submit));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    showErr(err, '');
    const body = { model: model.value.trim(), models: lines(models.value) };
    if (setup) {
      body.base_url = base.value.trim();
      body.roots = lines(roots.value);
      // The older extra endpoints are saved as named ones (no key), once.
      body.model_endpoints = named.values();
      body.model_facts = facts.values();
      body.endpoints = [];
      if (budget.value.trim() !== '') body.budget_usd = Number(budget.value);
      else if (st.saved_budget_usd != null) body.budget_usd = 100;
      if (clear.checked) body.clear_key = true;
    }
    submit.disabled = true;
    try {
      // submitForm (agent.js) marks a save it makes; the person's has no mark.
      const agent = form.dataset.actor === 'agent';
      delete form.dataset.actor;
      const next = await apiSend('PUT', '/api/settings', body, agent ? { 'X-AF-Actor': 'agent', 'X-AF-Agent': 'window.af' } : null);
      renderSettings(d, agent ? await api('/api/settings') : next, 'Saved.', person);
    } catch (ex) {
      showErr(err, ex.message);
      // A refused fact names its model ("model_facts gpt-x: ..."): marked at
      // its row too.
      const msg = ex.message || '';
      const m = /model_facts ([^:]+):\s*(.*)$/.exec(msg) || /(\S+) is not among them(.*)$/.exec(msg);
      if (m) for (const fe of [facts, ...named.facts()]) fe.mark(m[1].trim(), m[2].replace(/^[:,\s]+/, '') || msg);
      submit.disabled = false;
    }
  });
  fill(d, 'Settings', form);
}
