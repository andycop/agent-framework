// Write mode: fork a run at one of its calls. The form builds an af fork
// request: each axis is a list of values to try (empty means the parent's
// value). Preview runs af fork --dry-run through the launcher and shows the
// planned runs; Start launches it and opens the group's grid, which fills as
// the runs finish.
import { h, S, api, apiSend, firstLine, clipText, rowLabel } from './core.js';
import { dialog, fill, field, errBox, showErr, setJob, pollJob, jobRunning, advanced, noteStart, limitMessage, advisor, loadEndpoints } from './write.js';
import { endpointByName, endpointLabel, modelGroups, modelIds, listNote, pairKey, pairLabel, togglePair, forkRunCount, pairsNeedNames } from './modelpick.js';

const split = (s) => s.split(',').map((x) => x.trim()).filter(Boolean);

function numbers(text, what, whole) {
  const out = [];
  for (const item of split(text)) {
    const n = Number(item);
    if (!Number.isFinite(n) || n < 0 || (whole && !Number.isInteger(n))) throw new Error(`${what}: "${item}" is not ${whole ? 'a whole number' : 'a number'} of at least 0`);
    out.push(n);
  }
  return out;
}

function parentAction(step) {
  const rows = (S.ix.stepRows.get(step) || []).filter((r) => r.role === 'assistant' && r.kind !== 'thinking');
  if (!rows.length) return 'no reply recorded';
  return rows.map((r) => rowLabel(r)).join('; ');
}

// shellQuote quotes one argument for a POSIX shell: bare when it holds only
// safe characters, otherwise in single quotes.
export function shellQuote(a) {
  if (/^[A-Za-z0-9_\-=.,:/@%+]+$/.test(a)) return a;
  return "'" + a.replace(/'/g, "'\\''") + "'";
}

// forkCommand is the af fork command line for a job's arguments, without
// --dry-run. The arguments never hold the key: the launcher passes it, the
// endpoint and the default model in the environment.
export function forkCommand(args) {
  return ['af', 'fork', ...args.filter((a) => a !== '-dry-run')].map(shellQuote).join(' ');
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// waitJob polls the job until it is no longer running (dry runs are quick).
async function waitJob(id, limitMs) {
  const until = Date.now() + limitMs;
  for (;;) {
    const res = await api('/api/launch/job');
    const j = res.job;
    if (!j || j.id !== id || j.state !== 'running' || Date.now() > until) return j;
    await sleep(300);
  }
}

// The pair picker of the fork form on screen, for setForkPairs.
let currentPairs = null;

// setForkPairs fills the open fork form's endpoint-and-model pairs from
// code (af.view.openForm), validated exactly as the person's clicks are: the
// endpoint must be one in effect, and the model one that endpoint lists,
// unless the pair says notListed: true, the explicit "type a model not
// listed" path. All or nothing: when any pair is refused none is set. It
// replaces the chosen pairs, never submits, and starts nothing.
// Returns { ok, set, refused: [{ endpoint, model, reason }] }.
export function setForkPairs(pairs) {
  const d = document.getElementById('dlgFork');
  if (!currentPairs || !d || !d.open || !d.contains(currentPairs.el)) return { ok: false, set: 0, refused: [{ reason: 'the fork form is not open' }] };
  return currentPairs.setPairs(pairs);
}

export async function openForkForm(run, step) {
  const title = `Fork at call ${step}`;
  const d = dialog('dlgFork', title);
  fill(d, title, h('div', { class: 'dnote' }, 'Loading...'));
  // In the viewer the form opens in Experiment's workspace for a new
  // experiment (still a <dialog>, shown without a backdrop, so af.view's
  // form filling finds it the same way); elsewhere as a modal dialog.
  const host = S.forkHost ? S.forkHost(run, step) : null;
  if (host) {
    d.classList.add('dlg-inline');
    host.replaceChildren(d);
    d.show();
    d.addEventListener('close', () => { if (S.forkClosed) S.forkClosed(d); });
  } else {
    document.body.append(d);
    d.showModal();
  }
  let opts, st, eps;
  try {
    [opts, st, eps] = await Promise.all([api('/api/launch/options'), api('/api/settings'), loadEndpoints()]);
  } catch (e) {
    fill(d, title, h('div', { class: 'derr' }, 'Could not load the form: ' + e.message));
    return;
  }
  const cfg = run.config || {};
  const err = errBox();

  // Axes.
  const polBoxes = opts.policies.map((p) => h('label', { class: 'chk' }, h('input', { type: 'checkbox', name: 'policies', value: p }), p));
  const pairsUI = pairPicker(eps, () => update());
  currentPairs = pairsUI;
  const temps = h('input', { type: 'text', name: 'temperatures', spellcheck: 'false', inputmode: 'decimal', placeholder: `parent's: ${cfg.temperature != null ? cfg.temperature : 'server default'}` });
  const targets = h('input', { type: 'text', name: 'target_tokens', spellcheck: 'false', inputmode: 'numeric', placeholder: `parent's: ${cfg.target_tokens || 0}` });
  const windows = h('input', { type: 'text', name: 'context_windows', spellcheck: 'false', inputmode: 'numeric', placeholder: `parent's: ${cfg.context_window || 0}` });

  // How.
  const mode = h('select', { name: 'mode' }, h('option', { value: 'step' }, 'step: one model call, no tools run'), h('option', { value: 'forward' }, 'forward: run on, executing tools'));
  const root = h('input', { type: 'text', name: 'root', spellcheck: 'false', value: cfg.root || '', placeholder: "the parent's corpus folder" });
  const pick = h('select', { name: 'corpus_pick', 'aria-label': 'Folders in corpus' }, h('option', { value: '' }, opts.corpus.length ? 'Pick a corpus folder...' : 'no corpus folders'));
  for (const c of opts.corpus) pick.append(h('option', { value: c.path }, c.name));
  pick.disabled = !opts.corpus.length;
  pick.addEventListener('change', () => { if (pick.value) root.value = pick.value; });
  const rootField = field('Root folder (forward mode)', h('div', { class: 'row2' }, root, pick), cfg.root ? `The parent ran in ${cfg.root}. Forward mode runs tools, so this must hold the same corpus.` : 'Forward mode runs tools, so this must hold the parent\'s corpus.');
  if (opts.roots_hint && !opts.setup) rootField.append(h('span', { class: 'fn' }, opts.roots_hint));
  const num = (name, value, min, max) => h('input', { type: 'number', name, value: String(value), min: String(min), max: String(max), step: '1' });
  const repeats = num('repeats', 1, 1, 100);
  const parallel = num('parallel', 1, 1, 16);
  const maxRuns = num('max_runs', 12, 1, 200);
  const control = h('input', { type: 'checkbox', name: 'control' });
  const label = h('input', { type: 'text', name: 'label', maxlength: '200', placeholder: 'optional, shown on the grid' });
  const maxTurns = h('input', { type: 'number', name: 'max_turns', min: '1', max: '1000', step: '1', placeholder: `parent's: ${cfg.max_turns || 'its own'}` });
  const maxDur = h('input', { type: 'text', name: 'max_duration', spellcheck: 'false', placeholder: cfg.max_duration ? `parent's: ${cfg.max_duration}` : "parent's, else 15m" });
  const turnsField = field('Max turns (forward mode)', maxTurns, 'tool turns per run');
  // The parent's policy options are recorded under Go field names
  // (summarise_max_tokens is SummariseMaxTokens); 0 means it used the default.
  const parentOpt = (o) => {
    const v = (cfg.policy_options || {})[o.key.split('_').map((w) => w[0].toUpperCase() + w.slice(1)).join('')];
    return v > 0 ? `parent's: ${v}` : `default ${o.default}`;
  };
  const adv = advanced(opts, st, cfg.aux_model ? `parent's: ${cfg.aux_model}` : "each run's model",
    [turnsField, field('Max duration', maxDur, 'per run, e.g. 90s, 15m')], parentOpt);

  const count = h('div', { class: 'forkcount', role: 'status' });
  const preview = h('div', { class: 'forkprev', hidden: true });
  const previewBtn = h('button', { class: 'btn-ghost', type: 'button' }, 'Preview');
  const submit = h('button', { class: 'btn-primary', type: 'submit' }, 'Start');
  const busy = h('div', { class: 'dnote', hidden: true }, 'A job is running. Stop it or wait for it to finish first.');

  function body(dry) {
    const q = {
      from: run.id, at: step, mode: mode.value,
      policies: polBoxes.map((l) => l.querySelector('input')).filter((c) => c.checked).map((c) => c.value),
      pairs: pairsUI.pairs(),
      temperatures: numbers(temps.value, 'Temperatures', false),
      target_tokens: numbers(targets.value, 'Target tokens', true),
      context_windows: numbers(windows.value, 'Context windows', true),
      repeats: Number(repeats.value), parallel: Number(parallel.value), max_runs: Number(maxRuns.value),
      control: control.checked, label: label.value.trim(), dry_run: dry,
      ...adv.values(),
    };
    if (maxDur.value.trim()) q.max_duration = maxDur.value.trim();
    // Step mode runs no tools, so it needs no corpus: af fork gives the
    // tools an empty folder for their definitions.
    if (mode.value === 'forward') {
      q.root = root.value.trim();
      if (maxTurns.value.trim()) {
        const n = Number(maxTurns.value);
        if (!Number.isInteger(n) || n < 1 || n > 1000) throw new Error('Max turns must be a whole number from 1 to 1000, or blank for the parent\'s.');
        q.max_turns = n;
      }
    }
    return q;
  }

  // What Start may cost at most, as the server advises.
  const advice = advisor('/api/launch/preview/fork', () => body(false));

  // The planned count, as af fork works it out (forkRunCount): the cross
  // product of the axis lists, the endpoint-and-model pairs being one list,
  // times repeats, plus repeats more for the control.
  function update() {
    advice.ask();
    rootField.hidden = turnsField.hidden = mode.value !== 'forward';
    adv.setChoices(pairsUI.shownModels());
    let q;
    try { q = body(false); } catch (e) { count.replaceChildren(h('span', { class: 'warn' }, e.message)); return; }
    const n = forkRunCount(q);
    const max = q.max_runs || 12;
    count.replaceChildren(h('b', null, `${n} run${n === 1 ? '' : 's'} planned`),
      n > max ? h('span', { class: 'warn' }, ` - more than max runs (${max}), so af fork will refuse. Raise max runs or trim the lists.`) : ` (max runs ${max})`);
    const running = jobRunning();
    busy.hidden = !running;
    submit.disabled = running || !opts.can_launch;
    previewBtn.disabled = running || !opts.can_launch;
  }

  async function launch(dry) {
    showErr(err, '');
    let q;
    try { q = body(dry); } catch (e) { showErr(err, e.message); return; }
    submit.disabled = previewBtn.disabled = true;
    try {
      const res = await apiSend('POST', '/api/launch/fork', q);
      noteStart(res);
      if (!dry) {
        d.dataset.started = '1';
        d.close();
        setJob(res.job);
        pollJob();
        return;
      }
      preview.hidden = false;
      preview.replaceChildren(h('div', { class: 'dnote' }, 'Planning...'));
      const j = await waitJob(res.job.id, 30000);
      setJob(j);
      showPreview(j);
    } catch (ex) {
      showErr(err, limitMessage(ex));
    }
    update();
  }

  function showPreview(j) {
    preview.hidden = false;
    if (!j) { preview.replaceChildren(h('div', { class: 'derr' }, 'The preview job disappeared.')); return; }
    const out = (j.output || '').trim();
    const failed = j.state !== 'exited' || (j.exit_code != null && j.exit_code !== 0);
    if (j.state === 'running') {
      preview.replaceChildren(h('div', { class: 'derr' }, 'The preview is taking unusually long; see the job for its output.'));
      return;
    }
    if (failed) {
      // A refusal (too many runs, a bad seed, an unknown run) is printed by
      // af fork itself; show it as it said it.
      const refusal = out.split('\n').filter((l) => /too many runs|refuse|error|cannot|no run|must/i.test(l));
      preview.replaceChildren(h('div', { class: 'derr' }, h('b', null, 'af fork refused this plan. '), refusal.length ? refusal.join(' ') : firstLine(out) || j.error || 'It exited with code ' + j.exit_code + '.'),
        out && out.split('\n').length > refusal.length ? h('pre', { class: 'content small' }, out) : null);
      return;
    }
    const m = out.match(/(\d+) runs? planned/);
    preview.replaceChildren(h('div', { class: 'okbox' }, m ? `af fork plans ${m[1]} run${m[1] === '1' ? '' : 's'}. Nothing was called or written.` : 'Planned. Nothing was called or written.'),
      h('pre', { class: 'content small forkplan' }, out), commandBox(j.args || []));
  }

  // The same plan as a terminal command, to re-run the grid without the page.
  function commandBox(args) {
    const cmd = forkCommand(args);
    const code = h('pre', { class: 'content small forkcmd', tabindex: '0', 'aria-label': 'af fork command' }, cmd);
    const needs = pairsNeedNames(args)
      ? 'Needs AF_BASE_URL, AF_MODEL and AF_API_KEY set, as for af run, and for each endpoint named in --pairs its AF_ENDPOINT_<n>_NAME, _URL and _KEY (the viewer sets these itself), or put the base URL in place of the name.'
      : 'Needs AF_BASE_URL, AF_MODEL and AF_API_KEY set, as for af run.';
    const note = h('span', { class: 'fn', role: 'status' }, needs + ' The key is never shown here.');
    const copy = h('button', { type: 'button', class: 'btn-ghost' }, 'Copy as command');
    copy.addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText(cmd);
        note.textContent = 'Copied. ' + needs;
      } catch (e) {
        // No clipboard (an insecure origin or a refusal): select the text.
        const r = document.createRange();
        r.selectNodeContents(code);
        const sel = window.getSelection();
        sel.removeAllRanges();
        sel.addRange(r);
        note.textContent = 'The clipboard is not available here: the command is selected, press Ctrl+C.';
      }
    });
    return h('div', { class: 'forkcmdbox' }, h('div', { class: 'forkcmdhead' }, h('span', { class: 'fl' }, 'As a command'), copy), code, note);
  }

  const form = h('form', { class: 'dlg-form', novalidate: true },
    h('div', { class: 'forkhead' },
      h('div', null, h('span', { class: 'fl' }, 'Run '), h('b', null, clipText(firstLine(run.task) || run.id, 120)), h('span', { class: 'fn' }, ` ${run.id}`)),
      h('div', null, h('span', { class: 'fl' }, `Parent's action at call ${step}: `), h('span', { class: 'forkact' }, clipText(parentAction(step), 240))),
      h('div', { class: 'fn' }, `Everything before call ${step} is kept as the seed; each fork makes call ${step} again with the settings below. Leave a field empty to keep the parent's value (model ${run.model}, policy ${run.policy}).`)),
    !opts.can_launch ? h('div', { class: 'derr' }, opts.problem || 'This server cannot launch programs.') : null,
    h('fieldset', { class: 'fld' }, h('legend', { class: 'fl' }, 'Context policies to try'), h('div', { class: 'chks' }, polBoxes),
      h('span', { class: 'fn' }, 'None ticked = the parent\'s policy.')),
    h('fieldset', { class: 'fld' }, h('legend', { class: 'fl' }, 'Models to try, each on an endpoint'), pairsUI.el,
      h('span', { class: 'fn' }, `None chosen = the parent's model (${run.model}) on the default endpoint. Each endpoint is sent only its own key.`
        + (st.setup ? '' : ' Endpoints are set in Server settings; restart with af serve --write --setup to add one.'))),
    h('div', { class: 'grid2' },
      field('Temperatures', temps, 'Comma list, e.g. 0, 0.7'),
      field('Target tokens', targets, 'Comma list; 0 = none')),
    h('div', { class: 'grid2' },
      field('Context windows', windows, 'Comma list; 0 = unknown'),
      field('Mode', mode)),
    rootField,
    h('div', { class: 'grid4' },
      field('Repeats', repeats, 'runs per combination'),
      field('Runs at once', parallel, 'local servers: 1'),
      field('Max runs', maxRuns, 'refuse a bigger plan'),
      field('Label', label)),
    h('label', { class: 'chk' }, control, 'Also run the parent\'s settings unchanged (control), once per repeat'),
    adv.el,
    count, preview, err, busy, advice.el,
    h('div', { class: 'dlg-b' }, h('button', { class: 'btn-ghost', type: 'button', onclick: () => d.close() }, 'Cancel'), previewBtn, submit));

  form.addEventListener('input', update);
  form.addEventListener('change', update);
  previewBtn.addEventListener('click', () => launch(true));
  form.addEventListener('submit', (e) => { e.preventDefault(); launch(false); });
  fill(d, title, form);
  update();
  return d;
}

// pairPicker chooses endpoint-and-model pairs: pick an endpoint, tick its
// models (grouped by the server's guess of their kind), or type one that is
// not listed; the chosen pairs show below with a button to drop each. A
// model is only ever paired with the endpoint it was picked on, so a fork
// cannot plan a model on an endpoint that does not offer it.
function pairPicker(eps, changed) {
  let chosen = [];
  const list = (eps && eps.endpoints) || [];
  const epSel = h('select', { name: 'pair_endpoint', 'aria-label': 'Endpoint' }, list.map((e) => h('option', { value: e.name }, endpointLabel(e))));
  if (!list.length) epSel.append(h('option', { value: 'default' }, eps ? 'no endpoint is configured' : 'default (endpoint list unavailable)'));
  epSel.value = (eps && eps.default_endpoint) || epSel.value;
  const boxes = h('div', { class: 'chks pairboxes' });
  const note = h('span', { class: 'fn' });
  const typed = h('input', { type: 'text', name: 'pair_model_not_listed', spellcheck: 'false', placeholder: 'a model not listed', 'aria-label': 'Model not listed' });
  const addTyped = h('button', { type: 'button', class: 'btn-ghost' }, 'Add');
  const shown = h('div', { class: 'picks' });
  function set(p, on) { chosen = togglePair(chosen, p, on); draw(); changed(); }
  function draw() {
    const ep = endpointByName(eps, epSel.value);
    const g = modelGroups(ep);
    const box = (m) => {
      const p = { endpoint: epSel.value, model: m.id };
      const c = h('input', { type: 'checkbox', name: 'pair_model', value: m.id, checked: chosen.some((x) => pairKey(x) === pairKey(p)) });
      c.addEventListener('change', () => set(p, c.checked));
      return h('label', { class: 'chk', title: m.label }, c, m.label);
    };
    const part = (label, items) => (items.length ? [h('span', { class: 'fn' }, label), ...items.map(box)] : []);
    boxes.replaceChildren(...part('Chat models:', g.chat), ...part('May be aliases (the real model is hidden):', g.alias),
      ...part('Probably not chat models (a guess from the name):', g.other));
    note.textContent = eps ? listNote(ep) : 'The endpoint list could not be loaded: type model names.';
    shown.replaceChildren(...(chosen.length ? [h('span', { class: 'fn' }, 'chosen:')] : []),
      ...chosen.map((p) => h('button', { type: 'button', class: 'pick', title: 'Remove', onclick: () => set(p, false) }, pairLabel(p) + ' \u00D7')));
  }
  epSel.addEventListener('change', draw);
  addTyped.addEventListener('click', () => {
    const m = typed.value.trim();
    if (!m) return;
    typed.value = '';
    set({ endpoint: epSel.value, model: m }, true);
  });
  typed.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); addTyped.click(); } });
  epSel.addEventListener('change', changed);
  draw();
  function setPairs(list) {
    const refused = [];
    const next = [];
    for (const p of Array.isArray(list) ? list : []) {
      const endpoint = String((p && p.endpoint) || '').trim();
      const model = String((p && p.model) || '').trim();
      const ep = endpointByName(eps, endpoint);
      const why = !endpoint || !model ? 'needs an endpoint and a model'
        : !ep && !(eps === null && endpoint === 'default') ? `no endpoint named ${endpoint}`
          : !(p && p.notListed === true) && !modelIds(ep).includes(model) ? `endpoint ${endpoint} does not list ${model} (say notListed: true to type it as the person can)`
            : /[\s,]/.test(model) ? 'a model name has no spaces or commas' : '';
      if (why) refused.push({ endpoint, model, reason: why });
      else next.push({ endpoint, model });
    }
    if (!Array.isArray(list)) refused.push({ reason: 'pairs must be a list of { endpoint, model }' });
    if (refused.length) return { ok: false, set: 0, refused };
    chosen = [];
    for (const p of next) chosen = togglePair(chosen, p, true);
    draw();
    changed();
    return { ok: true, set: chosen.length, refused: [] };
  }
  return {
    setPairs,
    el: h('div', { class: 'pairpick' }, epSel, boxes, h('div', { class: 'row2' }, typed, addTyped), note, shown),
    pairs: () => chosen.map((p) => ({ endpoint: p.endpoint, model: p.model })),
    // The models of the endpoint shown, for the policy-call model's choices.
    shownModels: () => modelIds(endpointByName(eps, epSel.value)),
  };
}
