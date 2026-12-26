// Selection and the detail panel on the right: the run, a call, or a row.
import { $, h, put, S, api, enc, sel, num, tok, dur, whenFull, runStatus, typeOf, rowLabel, TYPE_LABEL, CHIP, callTokens, fmtFactor, auxTotals, fmtAxis, axisLabel, editLabel } from './core.js';

// ---------- selection ----------
export function select(s, opts = {}) {
  S.sel = s;
  applySelection();
  renderDetail();
  if (opts.focus) focusSelected(opts.scroll !== false);
}

export function applySelection() {
  // window.af's highlights live on the same elements and are re-applied
  // after every render, like the selection.
  if (S.afterSelection) S.afterSelection();
  for (const el of document.querySelectorAll('.selected:not(.runitem)')) el.classList.remove('selected');
  for (const el of document.querySelectorAll('.cx-col.sel')) el.classList.remove('sel');
  const s = S.sel;
  const tl = $('#view-timeline');
  if (tl) for (const el of tl.querySelectorAll('.tl-node[tabindex="0"]')) el.tabIndex = -1;
  if (!s) {
    const first = tl && tl.querySelector('.tl-node');
    if (first) first.tabIndex = 0;
    return;
  }
  if (s.kind === 'row') {
    if (!s.run || s.run === S.runId) for (const el of document.querySelectorAll(`.tl-node${sel('data-row', s.id)}, .cx-seg${sel('data-row', s.id)}`)) el.classList.add('selected');
    for (const el of document.querySelectorAll(`.cmp-item${sel('data-row', s.id)}${sel('data-run', s.run || S.runId || '')}`)) el.classList.add('selected');
  } else if (s.kind === 'call') {
    for (const el of document.querySelectorAll(`.tl-callhead${sel('data-step', String(s.step))}`)) el.classList.add('selected');
    for (const el of document.querySelectorAll(`.cx-col${sel('data-step', String(s.step))}`)) el.classList.add('sel');
  } else if (s.kind === 'run') {
    for (const el of document.querySelectorAll('.tl-end')) el.classList.add('selected');
  }
  const cur = tl && tl.querySelector('.tl-node.selected');
  if (cur) cur.tabIndex = 0;
  else if (tl && tl.querySelector('.tl-node')) tl.querySelector('.tl-node').tabIndex = 0;
}

function focusSelected(scroll) {
  const el = $('#view-timeline .tl-node.selected');
  if (el) { el.focus({ preventScroll: true }); if (scroll) el.scrollIntoView({ block: 'nearest' }); }
}

// runCtx is the run a selection belongs to: the selected run, or another
// loaded run (Compare's B) when the selection names one. null when that
// run is not loaded.
function runCtx(s) {
  if (s && s.run && s.run !== S.runId) {
    const x = S.extraRuns.get(s.run);
    return x ? { runId: s.run, detail: x.detail, ix: x.ix, other: true } : null;
  }
  return { runId: S.runId, detail: S.detail, ix: S.ix, other: false };
}

export function selFromEl(el) {
  const k = el.dataset.kind;
  if (k === 'row') return { kind: 'row', id: el.dataset.row };
  if (k === 'call') return { kind: 'call', step: Number(el.dataset.step) };
  if (k === 'run') return { kind: 'run' };
  return null;
}

// ---------- detail panel ----------
function kv(pairs) {
  const dl = h('dl', { class: 'kv' });
  for (const [k, v, cls] of pairs) {
    if (v == null || v === '') continue;
    dl.append(h('dt', null, k), h('dd', { class: cls || null }, v));
  }
  return dl;
}
const dlabel = (t) => h('div', { class: 'dl' }, t);
const pre = (text, small) => h('pre', { class: 'content' + (small ? ' small' : ''), tabindex: '0' }, text);

// Group consecutive calls with the same state: "2-8 full, 9-13 masked".
function sentRanges(list) {
  const out = [];
  for (const s of list) {
    const last = out[out.length - 1];
    if (last && last.state === s.state && s.step === last.to + 1) last.to = s.step;
    else out.push({ from: s.step, to: s.step, state: s.state });
  }
  return out;
}

let detailSeq = 0;
export function renderDetail() {
  const body = $('#detailBody');
  const seq = ++detailSeq;
  body.replaceChildren();
  const d = S.detail;
  if (!d) {
    if (S.loadErr) body.append(h('div', { class: 'derr' }, S.loadErr.message));
    else body.append(h('div', { class: 'dnote' }, S.runId ? 'Loading...' : 'Select a run on the left.'));
    return;
  }
  const s = S.sel;
  if (s && s.kind === 'row') {
    const c = runCtx(s);
    if (c && c.ix && c.ix.rows.has(s.id)) return renderRowDetail(body, c.ix.rows.get(s.id), seq, c);
  }
  if (s && s.kind === 'call') return renderCallDetail(body, s.step);
  return renderRunDetail(body);
}

function renderRunDetail(body) {
  const d = S.detail, r = d.run;
  const [cls, label] = runStatus({ ended: d.ended ? 'y' : '', terminal_reason: r.terminal_reason, error: r.error });
  let inT = 0, outT = 0, cached = 0, rep = 0, est = 0, overhead = 0;
  for (const c of d.calls) {
    if (c.input_tokens != null) { inT += c.input_tokens; rep++; }
    outT += c.output_tokens || 0;
    cached += c.cached_tokens || 0;
    est += c.est_view_tokens;
    overhead += c.est_overhead_tokens || 0;
  }
  const aux = auxTotals(d.aux_calls);
  put(body,
    h('div', { class: 'dh' }, h('h2', null, 'Run'), h('span', { class: 'status ' + cls }, label)),
    r.error ? h('div', { class: 'derr' }, r.error) : null,
    dlabel('Overview'),
    kv([
      ['id', r.id], ['model', r.model], ['policy', r.policy], ['counter', r.token_counter],
      ['started', whenFull(r.started)], ['ended', r.ended ? whenFull(r.ended) : 'still running'],
      ['wall time', r.ended ? dur(new Date(r.ended) - new Date(r.started)) : null],
      ['reason', r.terminal_reason || null, cls === 'fail' ? 'err' : null],
    ]),
    dlabel('Cost'),
    kv([
      ['calls', num(d.calls.length)], ['rows', num(d.rows.length)],
      ['input', rep ? num(inT) + ' reported' : 'not reported'], ['output', rep ? num(outT) : null],
      ['cached', rep ? num(cached) : null], ['estimated', num(est) + ' (ledger rows, summed over calls)'],
      ['overhead', overhead ? num(overhead) + ' est (system prompt and tool definitions, summed)' : 'not measured (run recorded before it was)'],
      ['calibration', d.calibration ? `${fmtFactor(d.calibration.factor)} (reported / estimated, call ${d.calibration.step})` : null],
      ['policy calls', aux.n ? `${aux.n}: ${aux.inT != null ? num(aux.inT) + ' in / ' + num(aux.outT) + ' out' : 'usage not reported'}${aux.errs ? ', ' + aux.errs + ' failed' : ''}` : null],
    ]),
    links(r),
    d.rows_truncated || d.calls_truncated ? h('div', { class: 'derr' }, 'This run is larger than the viewer loads at once; later rows or calls are not shown.') : null,
    scriptBlock(r),
    dlabel('Task'), pre(r.task),
    r.final_text ? [dlabel('Final answer'), pre(r.final_text)] : null,
    dlabel('Configuration'), pre(JSON.stringify(r.config, null, 2), true),
    h('p', { class: 'dnote' }, 'Click a node in the timeline or a segment in the context view for details. Up and down move through the timeline, Esc clears the selection.'),
  );
}

// scriptBlock shows, read-only, the script of a run that used the scripted
// policy, as the server sends it for display (run.script: text, sha256).
function scriptBlock(r) {
  const sc = r.script;
  if (!sc || !sc.text) return null;
  return [dlabel('Script (read-only)'),
    h('div', { class: 'dnote' }, 'The scripted policy decided this run\'s context with this code, as recorded with the run. sha256 ' + (sc.sha256 || '-')),
    pre(sc.text, true),
    sc.clipped ? h('div', { class: 'dnote' }, 'The script is longer than shown here.') : null];
}

// links shows where a run came from: its fork parent, group, varied axes,
// mode, and board session.
function links(r) {
  if (!r.parent_run_id && !r.group_id && !r.session_id && !r.started_by) return null;
  const axes = r.axes ? Object.entries(r.axes).filter(([k]) => k !== 'dropped_thinking_rows' || r.axes[k]) : [];
  return [
    dlabel('Where it came from'),
    kv([
      ['parent', r.parent_run_id || null], ['fork at', r.fork_step ? 'call ' + r.fork_step : null],
      ['group', r.group_id || null], ['mode', r.mode || null],
      ['session', r.session_id || null], ['role', r.agent_role || null], ['agent', r.agent_name || null],
      ['endpoint', r.endpoint || null],
      // af --started-by: who started it ("viewer", or "viewer:agent:NAME"
      // with a self-reported name). A label, not proof.
      ['started by', r.started_by ? r.started_by + (r.started_by.startsWith('viewer:agent:') ? ' (name self-reported)' : '') : null],
      ...forkFidelity(r.config),
    ]),
    r.parent_run_id ? h('div', { class: 'dbtns' },
      h('button', { type: 'button', class: 'btn-ghost', title: `Open run ${r.parent_run_id} in the Timeline at call ${r.fork_step}`, onclick: () => S.navigateRun && S.navigateRun(r.parent_run_id, { tab: 'timeline', call: r.fork_step || null }) }, 'Open parent'),
      // Within its experiment, Compare stays in Experiment.
      h('button', { type: 'button', class: 'btn-ghost', onclick: () => { if (S.groupId && S.groupId === r.group_id && S.expCompare) S.expCompare(r.id, r.parent_run_id); else location.hash = new URLSearchParams({ run: r.id, tab: 'compare', b: r.parent_run_id }).toString(); } }, 'Compare with parent'),
      r.group_id && S.groupId !== r.group_id ? h('button', { type: 'button', class: 'btn-ghost', title: 'Open the experiment this run is a branch of', onclick: () => S.openGroup && S.openGroup(r.group_id) }, 'Open its experiment') : null) : null,
    axes.length ? [dlabel('Axes'), kv(axes.map(([k, v]) => [axisLabel(k), fmtAxis(v)]))] : null,
  ];
}

// forkFidelity reads a fork run's fidelity notes from its config: whether
// its context at the fork point matched the parent's, how its policy
// started, and its context edit.
function forkFidelity(c) {
  if (!c || typeof c !== 'object') return [];
  const out = [];
  if ('view_same_as_parent' in c) {
    const v = c.view_same_as_parent;
    const t = v === true ? 'same as the parent' : v === false ? (c.view_difference_where === 'edits' ? 'differs only where edited' : 'differs from the parent') : 'unknown';
    out.push(['context at fork', c.view_difference ? `${t}: ${c.view_difference}` : t]);
  }
  if (typeof c.policy_prime === 'string' && c.policy_prime) out.push(['policy start', c.policy_prime]);
  if (typeof c.edit === 'string' && c.edit && c.edit !== 'none') out.push(['context edit', c.edit_summary ? `${c.edit}: ${c.edit_summary}` : c.edit]);
  return out;
}

function renderCallDetail(body, step) {
  const ix = S.ix, c = ix.calls.get(step);
  put(body, h('div', { class: 'dh' }, h('h2', null, `Call ${step}`)));
  if (!c) { body.append(h('div', { class: 'dnote' }, 'No call record for this step; rows were recorded without one.'), auxList(step)); return; }
  const t = callTokens(c, S.detail.calibration);
  if (c.error) body.append(h('div', { class: 'derr' }, 'Model error: ' + c.error));
  if (c.policy_error) body.append(h('div', { class: 'derr' }, 'Policy error, so this request was sent in full: ' + c.policy_error));
  put(body,
    dlabel('Numbers'),
    kv([
      ['started', whenFull(c.started)], ['duration', dur(c.duration_ms)], ['stop reason', c.stop_reason || null],
      ['input', c.input_tokens != null ? num(c.input_tokens) + ' reported' : 'not reported'],
      ['output', c.output_tokens != null ? num(c.output_tokens) : null],
      ['cached', c.cached_tokens != null ? num(c.cached_tokens) : null],
      ['est view', num(c.est_view_tokens)], ['est full', num(c.est_full_tokens)],
      ['saved', c.est_full_tokens > c.est_view_tokens ? num(c.est_full_tokens - c.est_view_tokens) : null],
      ['overhead', t.overhead != null ? num(t.overhead) + ' est (system prompt and tool definitions)' : 'not measured for this run'],
      [t.overhead != null ? 'unexplained' : 'not in ledger', t.gap != null ? num(t.gap) : null],
      ['calibration', c.calibration != null ? fmtFactor(c.calibration) + ' (reported / estimated)' : null],
      ['calibrated', t.calibrated != null ? `~${num(t.calibrated)} (no usage reported; estimate ${fmtFactor(t.factor)})` : null],
      ['rows sent', `${c.counts.full} full, ${c.counts.masked} masked, ${c.counts.summary} summary`],
    ]),
    auxList(step),
  );
  const produced = ix.stepRows.get(step) || [];
  if (produced.length) {
    put(body, dlabel('Rows from this call'));
    const ul = h('ul', { class: 'dlist' });
    for (const r of produced) {
      const t = typeOf(r);
      ul.append(h('li', null, h('button', { type: 'button', onclick: () => select({ kind: 'row', id: r.id }) },
        h('span', { class: 'chip t-' + t }, CHIP[t]), h('span', { class: 'tl-label' }, rowLabel(r)), h('span', { class: 'tl-tok' }, tok(r.tokens)))));
    }
    put(body, ul);
  }
  const changed = c.view.filter((it) => it.state !== 'full');
  if (changed.length) {
    put(body, dlabel('Replaced by the policy'));
    const ul = h('ul', { class: 'dlist' });
    for (const it of changed) {
      const r = ix.rows.get(it.row);
      ul.append(h('li', null, h('button', { type: 'button', onclick: () => select({ kind: 'row', id: it.row }) },
        h('span', { class: 'chip s-' + it.state }, it.state), h('span', { class: 'tl-label' }, `${it.row} ${r ? rowLabel(r) : ''}`),
        h('span', { class: 'tl-tok' }, `${tok(r ? r.tokens : 0)} \u2192 ${tok(it.tokens)}`))));
    }
    put(body, ul);
  }
}

async function renderRowDetail(body, row, seq, ctx) {
  const c = ctx || runCtx(null);
  const ix = c.ix, t = typeOf(row);
  const sent = ix.sentIn.get(row.id) || [];
  put(body,
    h('div', { class: 'dh' }, h('span', { class: 'chip t-' + t }, TYPE_LABEL[t] || t), h('h2', null, row.id)),
    c.other ? h('div', { class: 'dother', role: 'note' }, 'A row of run ', h('b', null, S.cmpB === c.runId ? 'B' : 'another run'), ` (${c.runId}), the run compared with in Compare. Run A is the selected run.`) : null,
    dlabel('Row'),
    kv([
      ['tool', row.tool || null], ['call id', row.call_id || null],
      ['role / kind', `${row.role} / ${row.kind}`],
      ['produced by', row.step === 0 ? 'the task (step 0)' : `call ${row.step}`],
      ['seq / msg', `${row.seq} / ${row.msg}`],
      ['tokens', num(row.tokens) + ' est'], ['chars', num(row.chars)],
      ['error', row.is_error ? 'tool reported an error' : null, 'err'],
      ['copied from', row.origin ? 'parent row ' + row.origin : null],
      ['context edit', row.edit ? editLabel(row) + (row.origin ? '; the parent\'s row is unchanged' : '') : null],
    ]),
    dlabel('Sent in'),
  );
  if (!sent.length) body.append(h('div', { class: 'dnote' }, row.step >= (c.detail.calls.length ? c.detail.calls[c.detail.calls.length - 1].step : 0) ? 'Not sent yet: no call after it.' : 'Never sent.'));
  else {
    const wrapS = h('div', { class: 'sentin' });
    for (const g of sentRanges(sent)) {
      wrapS.append(h('span', { class: 'chip s-' + g.state }, `${g.from === g.to ? 'call ' + g.from : 'calls ' + g.from + '-' + g.to} ${g.state}`));
    }
    put(body, wrapS);
  }
  const holder = h('div', null, dlabel('Content'), h('div', { class: 'dnote' }, 'Loading content...'));
  put(body, holder);
  const key = c.runId + '\u0000' + row.id;
  let rc = S.rowCache.get(key);
  if (!rc) {
    try {
      rc = await api(`/api/runs/${enc(c.runId)}/rows/${enc(row.id)}`);
      S.rowCache.set(key, rc);
      if (S.rowCache.size > 300) S.rowCache.delete(S.rowCache.keys().next().value);
    } catch (e) {
      if (seq === detailSeq) holder.replaceChildren(dlabel('Content'), h('div', { class: 'derr' }, 'Could not load content: ' + e.message));
      return;
    }
  }
  if (seq !== detailSeq) return;
  const parts = [dlabel('Content'), pre(rc.text || '(empty)')];
  if (rc.truncated) parts.push(h('div', { class: 'dnote' }, `Showing the first ${num(rc.text.length)} of ${num(rc.chars)} characters.`));
  if (rc.decisions && rc.decisions.length) {
    parts.push(dlabel('Policy decisions'));
    // Group consecutive steps with the same decision.
    const groups = [];
    for (const dd of rc.decisions) {
      const g = groups[groups.length - 1];
      if (g && g.state === dd.state && g.text === dd.text && g.reason === dd.reason && dd.step === g.to + 1) g.to = dd.step;
      else groups.push({ from: dd.step, to: dd.step, state: dd.state, text: dd.text, reason: dd.reason });
    }
    for (const g of groups) {
      parts.push(h('div', { class: 'dec s-' + g.state },
        h('div', { class: 'dech' }, h('span', { class: 'chip s-' + g.state }, g.state), ` ${g.from === g.to ? 'call ' + g.from : 'calls ' + g.from + '-' + g.to}`, g.reason ? ` \u00B7 ${g.reason}` : ''),
        g.text ? pre(g.text, true) : h('div', { class: 'dnote' }, g.state === 'masked' ? 'Replaced by the default placeholder.' : '')));
    }
  } else if (sent.some((x) => x.state !== 'full')) {
    parts.push(h('div', { class: 'dnote' }, 'Replaced in some calls, but no decision text was recorded.'));
  }
  holder.replaceChildren(...parts);
}

// auxList shows the model calls a policy made while deciding this call's
// view (a summariser, a curator), with their tokens, so their cost sits next
// to what the policy saved.
function auxList(step) {
  const list = S.ix.aux.get(step);
  if (!list || !list.length) return null;
  const tot = auxTotals(list);
  const c = S.ix.calls.get(step);
  const saved = c && c.est_full_tokens > c.est_view_tokens ? c.est_full_tokens - c.est_view_tokens : 0;
  const ul = h('ul', { class: 'dlist aux' });
  for (const a of list) {
    ul.append(h('li', null, h('div', { class: 'auxrow' },
      h('span', { class: 'chip s-summary' }, a.purpose || 'aux'),
      h('span', { class: 'tl-label' }, `${a.model || ''} \u00B7 ${dur(a.duration_ms)}`),
      h('span', { class: 'tl-tok' }, a.input_tokens != null ? `${tok(a.input_tokens)} in / ${tok(a.output_tokens)} out` : 'usage not reported')),
    a.error ? h('div', { class: 'derr' }, a.error) : null));
  }
  return [
    dlabel("Policy's own model calls"),
    h('div', { class: 'dnote' }, `${tot.n} call${tot.n === 1 ? '' : 's'} made while deciding this view`,
      tot.inT != null ? `: ${num(tot.inT)} in / ${num(tot.outT)} out` : '', saved ? `. The policy saved an estimated ${num(saved)} tokens on this call.` : '.'),
    ul,
  ];
}
