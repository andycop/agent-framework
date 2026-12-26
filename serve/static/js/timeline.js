// Timeline tab: the task, then each model call with the rows it produced,
// then the outcome.
import { $, h, put, S, registerTab, sel, tok, dur, whenFull, firstLine, clipText, typeOf, rowLabel, runStatus, auxTotals, TYPE_LABEL, CHIP, editLabel, EDIT_TITLE } from './core.js';
import { segGroup, renderToolbar, legendTypes, encItem } from './view.js';
import { select, selFromEl, applySelection, renderDetail } from './detail.js';
import { openForkForm } from './forkform.js';

function toolbar(tb) {
  tb.append(
    segGroup('Density', [['normal', 'Normal'], ['compact', 'Compact']], S.compact ? 'compact' : 'normal', (v) => {
      S.compact = v === 'compact';
      const tl = $('#view-timeline .tl');
      if (tl) tl.classList.toggle('compact', S.compact);
      renderToolbar();
    }),
    h('button', { class: 'btn-ghost', type: 'button', onclick: () => setAllCollapsed(true) }, 'Collapse all'),
    h('button', { class: 'btn-ghost', type: 'button', onclick: () => setAllCollapsed(false) }, 'Expand all'),
  );
}

function setAllCollapsed(on) {
  if (!S.ix) return;
  S.collapsed = on ? new Set(S.ix.steps) : new Set();
  for (const el of document.querySelectorAll('#view-timeline .tl-call')) setCollapsedClass(el, on);
}
function setCollapsedClass(block, on) {
  block.classList.toggle('collapsed', on);
  const head = block.querySelector('.tl-callhead');
  head.setAttribute('aria-expanded', on ? 'false' : 'true');
  block.querySelector('.tl-toggle').textContent = on ? '\u25B8' : '\u25BE';
}
function toggleCall(step) {
  const on = !S.collapsed.has(step);
  if (on) S.collapsed.add(step); else S.collapsed.delete(step);
  const block = $(`#view-timeline .tl-call${sel('data-step', String(step))}`);
  if (block) setCollapsedClass(block, on);
}

function rowNode(row, extraClass) {
  const t = typeOf(row);
  // The label shows the first line; the preview shows what follows it.
  let prev = '';
  if (t !== 'call') {
    const text = row.preview.replace(/^\s+/, '');
    const nl = text.indexOf('\n');
    prev = nl < 0 ? '' : text.slice(nl + 1).trim();
  }
  const edit = editLabel(row);
  return h('div', {
    class: `tl-node tl-row t-${t}` + (edit ? ' tl-edited' : '') + (extraClass ? ' ' + extraClass : ''), tabindex: '-1', role: 'button',
    data: { kind: 'row', row: row.id }, 'aria-label': `${TYPE_LABEL[t] || t} ${row.id}${edit ? ' (' + edit + ')' : ''}: ${rowLabel(row)}`,
  },
  h('span', { class: 'chip t-' + t }, CHIP[t] || t),
  edit ? h('span', { class: 'tl-edit', title: EDIT_TITLE }, edit) : null,
  h('span', { class: 'tl-label' }, rowLabel(row)),
  h('span', { class: 'tl-tok' }, tok(row.tokens) + ' tok'),
  prev && t !== 'task' ? h('div', { class: 'tl-prev' }, prev) : null);
}

function errNode(title, text, step) {
  return h('div', { class: 'tl-node tl-err', tabindex: '-1', role: 'button', data: { kind: 'call', step } },
    h('span', { class: 'chip t-error' }, 'error'),
    h('span', { class: 'tl-label' }, `${title}: ${clipText(firstLine(text), 300)}`));
}

function callMetrics(c, step) {
  const out = [];
  const aux = auxTotals(S.ix.aux.get(step));
  const auxChip = aux.n ? h('span', { class: 'm aux', title: "Model calls the policy made while deciding this call's view, and their tokens" },
    'policy calls ', h('b', null, String(aux.n)), aux.inT != null ? [' \u00B7 ', h('b', null, tok(aux.inT)), ' in / ', h('b', null, tok(aux.outT)), ' out'] : '') : null;
  if (!c) { out.push(h('span', { class: 'm' + (S.detail.run.fork_step > step ? '' : ' warn') }, S.detail.run.fork_step > step ? 'seed: copied from the parent' : 'no call record'), auxChip); return out; }
  out.push(h('span', { class: 'm', title: 'Duration of the model request' }, h('b', null, dur(c.duration_ms))));
  if (c.input_tokens != null) out.push(h('span', { class: 'm', title: 'Reported input tokens' }, 'in ', h('b', null, tok(c.input_tokens))));
  if (c.output_tokens != null) out.push(h('span', { class: 'm', title: 'Reported output tokens' }, 'out ', h('b', null, tok(c.output_tokens))));
  out.push(h('span', { class: 'm', title: 'Estimated tokens of the ledger rows sent (chars/4)' }, 'est ', h('b', null, tok(c.est_view_tokens))));
  out.push(h('span', { class: 'm', title: 'Rows sent full / masked / summary' }, 'sent ', h('b', null, `${c.counts.full}/${c.counts.masked}/${c.counts.summary}`)));
  if ((c.counts.masked || c.counts.summary) && c.est_full_tokens > c.est_view_tokens) {
    out.push(h('span', { class: 'm masked', title: 'Estimated tokens the policy saved on this call' }, 'saved ', h('b', null, tok(c.est_full_tokens - c.est_view_tokens))));
  }
  out.push(auxChip);
  if (c.error || c.policy_error) out.push(h('span', { class: 'm warn' }, c.error ? 'model error' : 'policy error'));
  return out;
}

function render(view) {
  const d = S.detail, ix = S.ix;
  const tl = h('div', { class: 'tl' + (S.compact ? ' compact' : '') });
  // The task: the first user message, at the top.
  const taskRows = ix.stepRows.get(0) || [];
  const t0 = taskRows[0];
  tl.append(h('div', {
    class: 'tl-node tl-task', tabindex: '0', role: 'button',
    data: t0 ? { kind: 'row', row: t0.id } : { kind: 'run' }, 'aria-label': 'Task',
  },
  h('div', { class: 'tk-h' }, 'Task', h('span', { class: 'tl-tok' }, `${t0 ? t0.id + ' \u00B7 ' : ''}${tok(taskRows.reduce((a, r) => a + r.tokens, 0))} tok`)),
  h('div', { class: 'tk-t' }, d.run.task)));
  for (const extra of taskRows.slice(1)) tl.append(rowNode(extra));

  if (!ix.steps.length) tl.append(h('div', { class: 'tl-note' }, d.ended ? 'No model calls were recorded for this run.' : 'Waiting for the first model call...'));

  const forkAt = d.run.parent_run_id ? d.run.fork_step : 0;
  // A step fork makes one model call and runs no tools: its tool calls
  // have no results by design, and the page says so where they appear.
  const stepFork = d.run.mode === 'step';
  if (forkAt > 1) {
    tl.append(h('div', { class: 'tl-note tl-seednote' }, `Forked from run ${d.run.parent_run_id} at call ${forkAt}: calls 1-${forkAt - 1} below are the parent's rows, copied as this run's seed.`));
  }
  for (const step of ix.steps) {
    const c = ix.calls.get(step);
    if (forkAt && step === forkAt) {
      tl.append(h('div', { class: 'tl-forkmark' }, h('span', null, `Fork point: from call ${forkAt} on, this run is its own`, d.run.mode ? ` (${d.run.mode} mode)` : '')));
      if (stepFork) {
        tl.append(h('div', { class: 'tl-note tl-stepnote' }, h('b', null, 'Step fork: '),
          `this run made one model call at call ${forkAt} and stopped. Any tool call it asked for was not run, so there is no result; it shows what the model chose to do next.`));
      }
    }
    const rows = ix.stepRows.get(step) || [];
    const collapsed = S.collapsed.has(step);
    const block = h('section', { class: 'tl-call' + (collapsed ? ' collapsed' : ''), data: { step } });
    const produced = rows.filter((r) => r.role === 'assistant');
    const summary = produced.map((r) => (r.kind === 'tool_use' ? r.tool : CHIP[typeOf(r)])).join(', ');
    block.append(h('div', {
      class: 'tl-node tl-callhead', tabindex: '-1', role: 'button', 'aria-expanded': collapsed ? 'false' : 'true',
      data: { kind: 'call', step }, 'aria-label': `Call ${step}`,
    },
    h('button', { class: 'tl-toggle', type: 'button', tabindex: '-1', 'aria-label': `Collapse or expand call ${step}`, data: { toggle: step } }, collapsed ? '\u25B8' : '\u25BE'),
    h('span', { class: 'tl-callno' }, `Call ${step}`),
    h('span', { class: 'tl-metrics' }, callMetrics(c, step)),
    h('span', { class: 'tl-summary' }, summary ? `produced: ${summary}` : 'produced nothing'),
    expMarker(d.run.id, step),
    S.write && c ? h('button', { class: 'tl-fork', type: 'button', tabindex: '-1', data: { fork: step }, title: `Fork this run at call ${step}: replay everything before it and vary the settings. The experiment opens in Experiment.` }, 'Fork here') : null));

    const body = h('div', { class: 'tl-body' });
    const used = new Set();
    for (const r of produced) {
      if (r.kind === 'tool_use') {
        const res = r.call_id ? ix.resultByCall.get(r.call_id) : null;
        if (res) used.add(res.id);
        const notRun = !res && stepFork && step >= forkAt;
        put(body, h('div', { class: 'tl-pair' }, rowNode(r), res ? rowNode(res)
          : notRun ? h('div', { class: 'tl-missing tl-notrun', title: 'Step mode makes one model call and runs no tools' }, 'not run: a step fork makes one model call and runs no tools')
            : h('div', { class: 'tl-missing' }, 'no result recorded')));
      } else {
        put(body, rowNode(r));
      }
    }
    for (const r of rows) {
      if (r.role === 'assistant' || used.has(r.id)) continue;
      put(body, rowNode(r));
    }
    if (c && c.error) body.append(errNode('Model error', c.error, step));
    if (c && c.policy_error) body.append(errNode('Policy error (sent in full instead)', c.policy_error, step));
    if (!body.childElementCount) body.append(h('div', { class: 'tl-note' }, 'This call produced no rows.'));
    block.append(body);
    tl.append(block);
  }

  // The outcome, at the bottom.
  const r = d.run;
  const [cls, label] = runStatus({ ended: d.ended ? 'y' : '', terminal_reason: r.terminal_reason, error: r.error });
  const endType = cls === 'fail' ? 't-error' : cls === 'ok' ? 't-result' : 't-injected';
  tl.append(h('div', { class: `tl-node tl-end ${endType}`, tabindex: '-1', role: 'button', data: { kind: 'run' }, 'aria-label': 'Outcome' },
    h('div', { class: 'end-h' }, h('span', { class: 'status ' + cls }, label), h('span', { class: 'end-t' }, d.ended ? `Ended ${whenFull(r.ended)}` : 'Still running')),
    r.error ? h('div', { class: 'end-e' }, r.error) : null,
    r.final_text ? h('div', { class: 'end-a' }, r.final_text) : null));
  view.replaceChildren(tl);
}

// expMarker marks a call that experiments were forked from, with how many;
// opening it goes to Experiment (navigator.js keeps the list).
function expMarker(run, step) {
  const list = S.experimentsAt ? S.experimentsAt(run, step) : [];
  if (!list.length) return null;
  return h('button', { class: 'tl-exps', type: 'button', tabindex: '-1', data: { exps: JSON.stringify(list.map((x) => x.id)) },
    title: `${list.length} experiment${list.length === 1 ? '' : 's'} forked from this call. Opens in Experiment.` },
  `${list.length} experiment${list.length === 1 ? '' : 's'}`);
}

function onClick(e) {
  const ex = e.target.closest('.tl-exps');
  if (ex) { e.stopPropagation(); if (S.openExps) S.openExps(ex, JSON.parse(ex.dataset.exps)); return; }
  const fk = e.target.closest('.tl-fork');
  if (fk) { openForkForm(S.detail.run, Number(fk.dataset.fork)); return; }
  const tg = e.target.closest('.tl-toggle');
  if (tg) { toggleCall(Number(tg.dataset.toggle)); return; }
  const node = e.target.closest('.tl-node');
  if (node) { const s = selFromEl(node); if (s) select(s); }
}

// Up and down move through the timeline; Enter or space toggles a call or
// selects a node.
function onKey(e) {
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    if (document.activeElement && document.activeElement.closest('#runList, #toolbar, #detail')) return;
    const nodes = [...document.querySelectorAll('#view-timeline .tl-node')].filter((n) => n.offsetParent !== null);
    if (!nodes.length) return;
    let i = nodes.findIndex((n) => n.classList.contains('selected'));
    if (i < 0) i = e.key === 'ArrowDown' ? -1 : nodes.length;
    i = Math.max(0, Math.min(nodes.length - 1, i + (e.key === 'ArrowDown' ? 1 : -1)));
    const s = selFromEl(nodes[i]);
    if (s) {
      S.sel = s;
      applySelection();
      // Several nodes may match (a row is one node); focus the one we moved to.
      for (const el of document.querySelectorAll('#view-timeline .tl-node.selected')) el.classList.remove('selected');
      nodes[i].classList.add('selected');
      nodes[i].tabIndex = 0;
      nodes[i].focus({ preventScroll: true });
      nodes[i].scrollIntoView({ block: 'nearest' });
      renderDetail();
    }
    e.preventDefault();
    return;
  }
  if (e.key === 'Enter' || e.key === ' ') {
    const el = document.activeElement;
    if (el && el.classList.contains('tl-callhead')) { toggleCall(Number(el.dataset.step)); e.preventDefault(); return; }
    if (el && el.classList.contains('tl-node')) { const s = selFromEl(el); if (s) select(s); e.preventDefault(); }
  }
}

registerTab({
  id: 'timeline', label: 'Timeline', render, toolbar, onClick, onKey,
  legend: () => {
    const d = S.detail;
    const out = legendTypes();
    if (d && d.run.parent_run_id && d.run.fork_step) out.push(encItem('tl-fork', h('span', { class: 'lg-sample lg-fork' }, 'Fork point')));
    if (d && d.run.mode === 'step') out.push(encItem('tl-notrun', h('span', { class: 'lg-sample tl-notrun' }, 'not run')));
    if (d && d.rows.some((r) => r.edit)) out.push(encItem('tl-edited', h('span', { class: 'tl-edit' }, 'edited')));
    return out.filter(Boolean);
  },
});
