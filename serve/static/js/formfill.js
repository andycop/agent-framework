// Filling a form for af.view.openForm (agent.js), apart so it can be tested
// on its own with a small fake DOM (serve/jstest/formfill.test.mjs).
//
// It never submits: no submit, no Start, Save or Preview press, no key
// press, no request. It finds each field by its name attribute and sets
// values, firing the input and change events a person's typing fires, so
// the form checks and counts them as it does typed values. The fork form's
// endpoint-and-model pairs go through the setter forkform.js exports
// (setForkPairs), which checks them as clicks are checked. The Settings
// form's endpoint rows are added and removed with its own Add and Remove
// buttons (plain buttons, never the form's submit).
//
// What it fills is outlined, and shown where it can be: it opens every
// enclosing <details> first. A control the form still hides (such as the
// fork form's root folder in step mode) is set all the same and reported
// as set while hidden. A disabled control is locked by the page (Settings
// without setup mode) and is left alone. Values arrive already checked by
// afdata.js checkPrefill, as plain copies, read once.
//
// No imports, no document, no network: it works only on the dialog given.

const escName = (s) => String(s).replace(/["\\]/g, '\\$&');
const byName = (dlg, name) => [...dlg.querySelectorAll(`[name="${escName(name)}"]`)];

// The chat's message form (chat.js composer(), in Work)
// is not a dialog and names its fields by data-k or label; its endpoint
// and chat model are the shared model picker's (name endpoint, model).
// Keys are the chat send's own (POST /api/chat/send).
const CHAT_SEL = {
  message: '[data-k="msg"]', root: '[data-k="root"]', workers: '[data-k="workers"]', decomposition: '[data-k="decomp"]',
  success_criteria: '[data-k="criteria"]', decision_wait_minutes: '[data-k="wait"]', review: '[data-k="review"]',
  planner_model: 'select[aria-label="Planner model"]', worker_model: 'select[aria-label="Workers model"]', reviewer_model: 'select[aria-label="Reviewer model"]',
};
// In Work the chat has the message (and, for a new conversation, the chat
// agent's own endpoint and model, and a Folder list, root, when more than
// one folder is allowed) only: the team's settings belong to the draft
// session the chat creates, set in its Session settings and run from there.
const TEAM_FIELDS = new Set(['root', 'workers', 'decomposition', 'success_criteria', 'escalate', 'decision_wait_minutes', 'review', 'planner_model', 'worker_model', 'reviewer_model']);
function notHere(root, kind, k) {
  if (kind !== 'chat') return 'not on this form';
  if (k === 'root' && root.querySelector('.ch-compose.bare')) return 'not in Work\'s chat now: its Folder list shows only for a new conversation when more than one folder is allowed (with one, that folder is sent by itself); otherwise the draft session\'s Settings hold it';
  if (TEAM_FIELDS.has(k) && root.querySelector('.ch-compose.bare')) return 'not in Work\'s chat: the team\'s settings belong to the draft session the chat creates (the person sets them in its Session settings, then Run); af.write.start({ kind: "chat" }) still carries it';
  if (k === 'endpoint' || k === 'chat_model' || TEAM_FIELDS.has(k)) return 'not on this form (only a new conversation has it)';
  return 'not on this form';
}
const escKind = (box) => String(box.getAttribute('data-k') || '').replace(/^esc-/, '');
// fieldEls finds a field's controls on a form of the given kind.
export function fieldEls(root, kind, name) {
  if (!root) return [];
  if (kind === 'session-settings') return settingEls(root, name);
  if (kind !== 'chat') return byName(root, name);
  if (name === 'escalate') return [...root.querySelectorAll('input[type="checkbox"][data-k^="esc-"]')];
  if (name === 'endpoint') return byName(root, 'endpoint');
  if (name === 'chat_model') return byName(root, 'model');
  return CHAT_SEL[name] ? [...root.querySelectorAll(CHAT_SEL[name])] : [];
}
export { escKind };

// setEscalate ticks the chat's optional "comes back to you" kinds listed
// and unticks the others. The default kinds always come back and are not
// choices.
function setEscalate(boxes, v) {
  const want = new Set(v);
  const offered = boxes.map(escKind);
  if (boxes.some((b) => b.disabled)) return LOCKED;
  const shown = boxes.map((b) => reveal(b)).every(Boolean);
  for (const b of boxes) {
    const on = want.has(escKind(b));
    if (b.checked !== on) { b.checked = on; typed(b); }
    if (on) markFilled(b.closest('label') || b);
  }
  const extra = [...want].filter((x) => !offered.includes(x));
  if (extra.length) return `not a choice here: ${extra.join(', ')} (choices: ${offered.join(', ') || 'none'}; the default kinds always come back)`;
  return shown ? '' : 'hidden';
}

// typed fires what typing fires: input, then change.
function typed(el) {
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
}

function markFilled(el) {
  el.setAttribute('data-af-filled', '');
  el.style.outline = '2px dashed var(--cga-orange)';
  el.style.outlineOffset = '2px';
}

// reveal opens every <details> around el, so a filled field is not tucked
// away, and reports whether el can then be seen.
export function reveal(el) {
  for (let d = el.closest('details'); d; d = d.parentElement ? d.parentElement.closest('details') : null) {
    if (!d.open) d.open = true;
  }
  return !el.closest('[hidden]') && el.getClientRects().length > 0;
}

const HIDDEN_HINT = {
  fork: { root: ' (it shows in forward mode)', max_turns: ' (it shows in forward mode)' },
};
const hiddenNote = (kind, key) => `${key}: set, but hidden on the form now${(HIDDEN_HINT[kind] || {})[key] || ''}`;
const LOCKED = 'locked on this form (Server settings: restart with af serve --write --setup)';

const hasOption = (sel, v) => [...sel.options].some((o) => o.value === v);
const pairText = (p) => `${p.model} on ${p.endpoint}`;

function findControl(dlg, kind, key, v) {
  if (kind === 'chat') {
    if (key === 'endpoint' || key === 'chat_model') {
      const [ep] = byName(dlg, 'endpoint');
      const [model] = byName(dlg, 'model');
      const [text] = byName(dlg, 'model_not_listed');
      return ep && model && text ? { pick: key === 'endpoint' ? 'endpoint' : 'model', ep, model, text } : null;
    }
    const els = fieldEls(dlg, kind, key);
    if (!els.length) return null;
    return key === 'escalate' ? { esc: els } : { el: els[0], lines: key === 'success_criteria' };
  }
  if (kind === 'run' && (key === 'endpoint' || key === 'model')) {
    const [ep] = byName(dlg, 'endpoint');
    const [model] = byName(dlg, 'model');
    const [text] = byName(dlg, 'model_not_listed');
    return ep && model && text ? { pick: key, ep, model, text } : null;
  }
  const els = byName(dlg, key);
  if (!els.length) return null;
  if (els[0].type === 'checkbox' && (els.length > 1 || Array.isArray(v))) return { boxes: els.filter((x) => x.type === 'checkbox') };
  return { el: els[0], lines: kind === 'settings' && (key === 'models' || key === 'roots') };
}

// setPairs puts endpoint-and-model pairs on the fork form through its own
// setter (models alone go on the endpoint it shows first, the default). A
// model its endpoint does not list is set as "not listed", the form's own
// way to type one, and reported. Pairs still refused (an endpoint not in
// effect) are left out and reported.
function setPairs(dlg, key, v, setForkPairs) {
  const [ep] = byName(dlg, 'pair_endpoint');
  if (typeof setForkPairs !== 'function' || !ep) return { done: [], notListed: [], missing: [`${key}: not on this form`] };
  const hidden = !reveal(ep);
  let pairs = key === 'models' ? v.map((m) => ({ endpoint: ep.value, model: m })) : v.map((p) => ({ endpoint: p.endpoint, model: p.model }));
  const keyOf = (p) => `${p.endpoint}\u0000${p.model}`;
  const refusedOf = (r) => new Map(((r && r.refused) || []).map((x) => [`${x.endpoint}\u0000${x.model}`, String(x.reason || 'refused')]));
  let r = setForkPairs(pairs);
  if (!r || !r.ok) {
    const refused = refusedOf(r);
    pairs = pairs.map((p) => (refused.has(keyOf(p)) && hasOption(ep, p.endpoint) ? { ...p, notListed: true } : p));
    r = setForkPairs(pairs);
  }
  const missing = [];
  if (!r || !r.ok) {
    const refused = refusedOf(r);
    for (const p of pairs) if (refused.has(keyOf(p))) missing.push(`${key}: ${pairText(p)}: ${refused.get(keyOf(p))}`);
    for (const x of (r && r.refused) || []) if (!x.model) missing.push(`${key}: ${x.reason}`);
    pairs = pairs.filter((p) => !refused.has(keyOf(p)));
    r = pairs.length ? setForkPairs(pairs) : null;
    if (!r || !r.ok) pairs = [];
  }
  if (pairs.length) markFilled(ep.closest('.pairpick') || ep.parentElement || ep);
  return { done: pairs.map(pairText), notListed: pairs.filter((p) => p.notListed).map(pairText), missing, hidden: hidden && pairs.length > 0 };
}

// setPick fills the New run form's endpoint, then model. A model the
// endpoint does not list goes in through the "Not listed" choice and its
// text box, and is reported as not listed.
function setPick(kind, f, v, notListedValue) {
  if (f.pick === 'endpoint') {
    const hidden = !reveal(f.ep);
    if (f.ep.disabled) return { why: LOCKED };
    if (!hasOption(f.ep, v)) return { why: `not one of the endpoints: ${[...f.ep.options].map((o) => o.value).filter(Boolean).join(', ') || 'none'}` };
    if (f.ep.value !== v) { f.ep.value = v; typed(f.ep); }
    markFilled(f.ep);
    return { hidden };
  }
  const hidden = !reveal(f.model);
  if (f.model.disabled) return { why: LOCKED };
  if (hasOption(f.model, v) && v !== notListedValue) {
    f.model.value = v;
    typed(f.model);
    markFilled(f.model);
    return { hidden };
  }
  if (!hasOption(f.model, notListedValue)) return { why: 'not one of the models offered' };
  f.model.value = notListedValue;
  typed(f.model);
  const hiddenText = !reveal(f.text);
  f.text.value = v;
  typed(f.text);
  markFilled(f.text);
  return { notListed: `${v} on ${f.ep.value}`, hidden: hiddenText };
}

// setField puts one value in one control. It returns why not, '' when
// set, or 'hidden' when set on a control the form hides now.
function setField(kind, key, f, v) {
  if (f.esc) return setEscalate(f.esc, v);
  if (f.boxes) {
    const want = new Set(Array.isArray(v) ? v : [v]);
    const offered = f.boxes.map((b) => b.value);
    const missing = [...want].filter((x) => !offered.includes(x));
    if (missing.length) return `not offered here: ${missing.join(', ')} (offered: ${offered.join(', ') || 'none'})`;
    if (f.boxes.some((b) => b.disabled)) return LOCKED;
    const shown = f.boxes.map((b) => reveal(b)).every(Boolean);
    for (const b of f.boxes) {
      if (b.checked !== want.has(b.value)) { b.checked = want.has(b.value); typed(b); }
      if (b.checked) markFilled(b.closest('label') || b);
    }
    return shown ? '' : 'hidden';
  }
  const el = f.el;
  // These hold no value to type: they are pressed or pick files.
  if (['file', 'submit', 'button', 'image', 'reset'].includes(el.type)) return 'not a field that holds a value';
  if (el.disabled || el.readOnly) return LOCKED;
  const shown = reveal(el);
  if (el.type === 'checkbox') {
    if (typeof v !== 'boolean') return 'give true or false';
    if (el.checked !== v) { el.checked = v; typed(el); }
    markFilled(el.closest('label') || el);
    return shown ? '' : 'hidden';
  }
  const text = Array.isArray(v) ? v.join(f.lines ? '\n' : ', ') : String(v);
  if (el.tagName === 'SELECT' && !hasOption(el, text)) {
    return `not one of the choices: ${[...el.options].map((o) => o.value).filter(Boolean).slice(0, 12).join(', ') || 'none'}`;
  }
  el.value = text;
  if (el.value !== text) return 'the form would not take this value';
  typed(el);
  markFilled(el);
  return shown ? '' : 'hidden';
}

// setEndpoints makes the Settings form's endpoint rows match the list, in
// order, with the form's own Add and Remove buttons, then types each row.
// FACT_KEYS: as afdata.js FACT_KEYS (this file imports nothing; a test
// holds the two the same).
export const FACT_KEYS = Object.freeze(['context_window', 'max_concurrent_calls', 'estimate_ratio']);
// setFacts fills a Model facts table (write.js factsEditor): one row per
// model (tr[data-model]), a number input per fact in FACT_KEYS order; empty
// clears one. Each input's own min and max hold its range. It answers what
// it could not fill, one line each.
function setFacts(box, facts, where) {
  const out = [];
  if (!box) return [`${where}: no Model facts table here`];
  reveal(box);
  for (const [m, f] of facts) {
    const row = [...box.querySelectorAll('tr')].find((r) => r.getAttribute('data-model') === m);
    if (!row) { out.push(`${where} ${m}: no row for this model: put it in the model list first`); continue; }
    const ins = [...row.querySelectorAll('input[type="number"]')];
    FACT_KEYS.forEach((k, i) => {
      if (f[k] === undefined) return;
      const el = ins[i];
      if (!el) { out.push(`${where} ${m}: ${k}: not on the form`); return; }
      if (el.disabled) { out.push(`${where} ${m}: ${k}: ${LOCKED}`); return; }
      const min = el.getAttribute('min');
      const max = el.getAttribute('max');
      if (f[k] !== null && ((min && f[k] < Number(min)) || (max && f[k] > Number(max)))) { out.push(`${where} ${m}: ${k}: from ${min || 'any'} to ${max || 'any'}`); return; }
      const val = f[k] === null ? '' : String(f[k]);
      if (el.value !== val) { el.value = val; typed(el); }
      markFilled(el);
    });
  }
  return out;
}
// defaultFacts is the default endpoint's Model facts table (not a named
// endpoint's, which sits in its row).
const defaultFacts = (dlg) => [...dlg.querySelectorAll('.facts')].find((b) => !b.closest('.eprow')) || null;

function setEndpoints(dlg, v, notes) {
  const box = dlg.querySelector('.eprows');
  if (!box) return 'not on this form';
  const rows = () => [...box.querySelectorAll('.eprow')];
  // Only plain buttons (type="button"): never anything that submits.
  const buttons = (el) => [...el.children].filter((c) => c.tagName === 'BUTTON' && c.type === 'button');
  const add = box.parentElement ? buttons(box.parentElement)[0] : null;
  if (!add || add.disabled) return LOCKED;
  let guard = 0;
  while (rows().length < v.length && guard++ < 40) add.click();
  while (rows().length > v.length && guard++ < 80) {
    const last = rows()[rows().length - 1];
    const rm = buttons(last)[0];
    if (!rm || rm.disabled) return LOCKED;
    rm.click();
  }
  if (rows().length !== v.length) return 'the form would not add or remove rows';
  rows().forEach((row, i) => {
    const e = v[i];
    for (const [name, val] of [['endpoint_name', e.name], ['endpoint_base_url', e.base_url], ['endpoint_key_ref', e.key_ref], ['endpoint_models', e.models.join(', ')]]) {
      const [el] = byName(row, name);
      if (!el) continue;
      if (el.value !== val) { el.value = val; typed(el); }
      markFilled(el);
    }
    if (e.model_facts && e.model_facts.length) notes.push(...setFacts(row.querySelector('.facts'), e.model_facts, `endpoints: ${e.name || 'row ' + (i + 1)}: model_facts`));
  });
  reveal(box);
  return '';
}

// fillForm fills the dialog's form from checked [key, value] fields, in
// order. deps: { setForkPairs, notListedValue }. It returns the keys
// filled, why each other one was not, and the models put in as typed.
export { byName };
export function fillForm(form, kind, fields, deps) {
  const d = deps || {};
  // form is the dialog, or (the chat's form, drawn anew when its endpoint
  // changes) a function that finds it again.
  let dlg = typeof form === 'function' ? form() : form;
  const filled = [];
  const notSet = [];
  const notListed = [];
  const setHidden = [];
  for (const [k, v] of fields) {
    if (typeof form === 'function') dlg = form();
    if (!dlg) { notSet.push(`${k}: the form is no longer shown`); continue; }
    if (kind === 'chat' && k === 'conversation') continue;
    if (kind === 'fork' && (k === 'from' || k === 'at')) continue;
    if (kind === 'fork' && (k === 'pairs' || k === 'models')) {
      const r = setPairs(dlg, k, v, d.setForkPairs);
      if (r.done.length) filled.push(k);
      if (r.hidden) setHidden.push(hiddenNote(kind, k));
      notListed.push(...r.notListed);
      notSet.push(...r.missing);
      continue;
    }
    if (kind === 'settings' && k === 'endpoints') {
      const notes = [];
      const why = setEndpoints(dlg, v, notes);
      if (why) notSet.push(`${k}: ${why}`); else filled.push(k);
      notSet.push(...notes);
      continue;
    }
    if (kind === 'settings' && k === 'model_facts') {
      const notes = setFacts(defaultFacts(dlg), v, k);
      if (notes.length) notSet.push(...notes);
      if (notes.length < v.length) filled.push(k);
      continue;
    }
    const f = findControl(dlg, kind, k, v);
    if (!f) { notSet.push(`${k}: ${notHere(dlg, kind, k)}`); continue; }
    if (f.pick) {
      const r = setPick(kind, f, v, d.notListedValue);
      if (r.why) notSet.push(`${k}: ${r.why}`); else filled.push(k);
      if (r.hidden) setHidden.push(hiddenNote(kind, k));
      if (r.notListed) notListed.push(r.notListed);
      continue;
    }
    const why = setField(kind, k, f, v);
    if (why === 'hidden') { filled.push(k); setHidden.push(hiddenNote(kind, k)); } else if (why) notSet.push(`${k}: ${why}`); else filled.push(k);
  }
  return { filled, notSet, notListed, setHidden };
}

// ---------- a draft session's settings (work.js settingsSection) ----------
// Each setting is [data-setting=KEY] in .wk-settings: a checkbox (bool),
// a box per choice (multi, value = the choice), or one control
// [data-k=set-KEY] (a select, a number or text input, or a textarea, one
// item per line for a list). The page saves 0.7 s after the last change.
const attr = (v) => String(v).replace(/["\\]/g, '\\$&');
export function settingEls(root, key) {
  if (!root || typeof key !== 'string') return [];
  const box = root.querySelector(`[data-setting="${attr(key)}"]`);
  if (!box) return [];
  if ((box.getAttribute('class') || '').split(' ').includes('multi')) return [...box.querySelectorAll('input[type="checkbox"]')];
  const c = box.querySelector(`[data-k="set-${attr(key)}"]`);
  return c ? [c] : [];
}

// fillSettings sets checked values (checkSettings) on the settings form, as
// typing does, and says what it filled and what it could not. form is a
// function that finds the form again (the page redraws it after a save).
export function fillSettings(form, fields) {
  const filled = [];
  const notSet = [];
  for (const [k, v] of fields) {
    const root = form();
    if (!root) { notSet.push(`${k}: the settings form is no longer shown`); continue; }
    const els = settingEls(root, k);
    if (!els.length) { notSet.push(`${k}: not on the settings form`); continue; }
    const el = els[0];
    if (el.disabled) { notSet.push(`${k}: the form does not let it change`); continue; }
    reveal(el);
    if (els.length > 1 || (el.type === 'checkbox' && Array.isArray(v))) {
      const want = new Set((Array.isArray(v) ? v : []).map(String));
      for (const b of els) { const on = want.has(String(b.value)); if (b.checked !== on) { b.checked = on; typed(b); } }
      markFilled(el.closest('fieldset') || el);
    } else if (el.type === 'checkbox') {
      if (el.checked !== !!v) { el.checked = !!v; typed(el); }
      markFilled(el.closest('label') || el);
    } else if (el.tagName === 'SELECT') {
      if (!hasOption(el, String(v))) { notSet.push(`${k}: not one of the choices: ${[...el.options].map((o) => o.value).filter(Boolean).slice(0, 12).join(', ') || 'none'}`); continue; }
      el.value = String(v); typed(el); markFilled(el);
    } else {
      el.value = v === null || v === undefined ? '' : Array.isArray(v) ? v.join('\n') : String(v);
      typed(el); markFilled(el);
    }
    filled.push(k);
  }
  return { filled, notSet };
}
