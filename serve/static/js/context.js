// Context tab: one column per model call, stacked by the rows sent in it.
import { $, h, S, registerTab, num, tok, typeOf, rowLabel, TYPE_LABEL, callTokens, fmtFactor, auxTotals, editLabel } from './core.js';
import { segGroup, renderToolbar, renderLegend, renderActiveTab, encItem, swatch, legendTypes } from './view.js';
import { select } from './detail.js';

function toolbar(tb) {
  tb.append(
    segGroup('Colour', [['state', 'State'], ['type', 'Activity']], S.cxColour, (v) => {
      S.cxColour = v;
      const plot = $('#view-context .cx-plot');
      if (plot) { plot.classList.toggle('by-state', v === 'state'); plot.classList.toggle('by-type', v === 'type'); }
      renderToolbar();
      renderLegend();
    }),
    segGroup('Size', [['sent', 'As sent'], ['original', 'Original']], S.cxSize, (v) => {
      S.cxSize = v;
      S.dirty.add('context');
      renderActiveTab(true);
    }),
  );
}

let cx = null; // live references for hover: {plot, segs: Map(row -> [el]), status}

function niceStep(max, lines) {
  const raw = max / lines;
  const p = Math.pow(10, Math.floor(Math.log10(raw || 1)));
  for (const m of [1, 2, 2.5, 5, 10]) if (raw <= m * p) return m * p;
  return 10 * p;
}

function render(view) {
  const d = S.detail, ix = S.ix;
  if (!d.calls.length) {
    view.replaceChildren(h('div', { class: 'empty' }, h('b', null, 'No context to show'), d.ended ? 'No model calls were recorded, so nothing was sent.' : 'Waiting for the first model call...'));
    cx = null;
    return;
  }
  const wrap = h('div', { class: 'cx' });
  const status = h('div', { class: 'cx-status', 'aria-live': 'polite' });
  const scroller = h('div', { class: 'cx-scroll cga-scroll' });
  const plot = h('div', { class: 'cx-plot ' + (S.cxColour === 'state' ? 'by-state' : 'by-type') });
  scroller.append(plot);
  wrap.append(status, scroller);
  view.replaceChildren(wrap);

  const original = S.cxSize === 'original';
  // Per call: ledger total (as sent or original), the overhead estimate
  // (system prompt and tool definitions; null for runs recorded before it
  // was measured), and what is left of the reported input after both.
  const cols = d.calls.map((c) => {
    let ledgerT = 0;
    for (const it of c.view) {
      const row = ix.rows.get(it.row);
      ledgerT += original && it.state !== 'full' && row ? row.tokens : it.tokens;
    }
    const t = callTokens(c, d.calibration);
    return { c, ledgerT, t, gap: t.gap, overhead: t.overhead || 0 };
  });
  const maxT = Math.max(1, ...cols.map((x) => x.ledgerT + x.overhead + Math.max(0, x.gap || 0), ...cols.map((x) => x.t.calibrated || 0)));
  const plotH = Math.max(160, scroller.clientHeight - 16 - 25 - 8);
  const scale = plotH / maxT;
  const n = cols.length;
  const avail = Math.max(200, scroller.clientWidth - 46 - 8);
  const gapPx = n > 60 ? 1 : n > 30 ? 2 : 4;
  const colW = Math.max(6, Math.min(64, Math.floor(avail / n) - gapPx));
  plot.style.setProperty('--gap', gapPx + 'px');

  const step = niceStep(maxT, 4);
  for (let v = 0; v <= maxT; v += step) {
    const g = h('div', { class: 'cx-grid' }, h('span', null, tok(v)));
    g.style.bottom = (25 + v * scale) + 'px';
    plot.append(g);
  }

  const segs = new Map();
  for (const { c, gap, overhead, t } of cols) {
    const col = h('div', { class: 'cx-col', data: { kind: 'call', step: c.step } });
    col.style.width = colW + 'px';
    const topText = c.input_tokens != null ? tok(c.input_tokens) : t.calibrated != null ? '~' + tok(t.calibrated) : tok(t.est);
    const top = h('div', { class: 'cx-top', title: c.input_tokens != null ? 'Reported input' : t.calibrated != null ? 'Calibrated estimate (no usage reported)' : 'Estimate (no usage reported)' }, colW >= 24 ? topText : '');
    const stack = h('div', { class: 'cx-stack' });
    let y = 0;
    const frag = document.createDocumentFragment();
    if (overhead > 0) {
      const o = h('div', { class: 'cx-seg s-overhead', data: { overhead: c.step } });
      o.style.bottom = '0px';
      o.style.height = overhead * scale + 'px';
      frag.append(o);
      y += overhead * scale;
    }
    for (const it of c.view) {
      const row = ix.rows.get(it.row);
      const t = row ? typeOf(row) : 'other';
      const tokens = original && it.state !== 'full' && row ? row.tokens : it.tokens;
      const px = tokens * scale;
      const seg = h('div', {
        class: `cx-seg s-${it.state} t-${t}` + (px >= 4 ? ' sep' : '') + (original && it.state !== 'full' ? ' saved' : '') + (row && row.edit ? ' edited' : ''),
        data: { row: it.row, step: c.step },
      });
      seg.style.bottom = y + 'px';
      seg.style.height = px + 'px';
      y += px;
      frag.append(seg);
      if (!segs.has(it.row)) segs.set(it.row, []);
      segs.get(it.row).push(seg);
    }
    if (gap != null && gap > 0) {
      // On top of the rows, so the column's top edge is the reported input.
      const g = h('div', { class: 'cx-seg gap', title: `Token estimate error: ${num(gap)} reported tokens that the row and overhead estimates do not account for`, data: { gap: c.step } });
      g.style.bottom = y + 'px';
      g.style.height = gap * scale + 'px';
      frag.append(g);
      y += gap * scale;
    }
    if (t.calibrated != null && t.calibrated > t.est) {
      // Where the calibrated estimate would reach: a marker, not a measurement.
      const m = h('div', { class: 'cx-cal', title: `Calibrated estimate ${num(t.calibrated)} (${fmtFactor(t.factor)})` });
      m.style.bottom = t.calibrated * scale + 'px';
      frag.append(m);
    }
    stack.style.height = Math.max(y, t.calibrated != null ? t.calibrated * scale : 0) + 'px';
    stack.append(frag);
    col.append(top, stack, h('button', { class: 'cx-lbl', type: 'button', data: { call: c.step }, 'aria-label': `Call ${c.step}` }, String(c.step)));
    plot.append(col);
  }
  cx = { plot, segs, status, hover: null };
  setStatus(null);
}

function setStatus(rowId, step) {
  if (!cx) return;
  const st = cx.status;
  st.replaceChildren();
  if (rowId) {
    const row = S.ix.rows.get(rowId);
    const sent = S.ix.sentIn.get(rowId) || [];
    const here = sent.find((s) => s.step === step);
    st.append(h('b', null, rowId), ` \u00B7 ${TYPE_LABEL[row ? typeOf(row) : 'other'] || ''} \u00B7 ${row ? rowLabel(row) : ''} \u00B7 `,
      h('b', null, num(here ? here.tokens : row && row.tokens)), ' tokens',
      here ? ` ${here.state} in call ${step}` : '', ` \u00B7 sent in ${sent.length} call${sent.length === 1 ? '' : 's'}`,
      row && row.edit ? ` \u00B7 ${editLabel(row)}` : '');
    return;
  }
  if (step != null) {
    const c = S.ix.calls.get(step);
    if (c) {
      st.append(h('b', null, `Call ${step}`), ' \u00B7 ', explainCall(c, S.detail.calibration));
      const aux = auxTotals(S.ix.aux.get(step));
      if (aux.n) st.append(` \u00B7 policy's own model calls: ${aux.n}, ${aux.inT != null ? num(aux.inT) + ' in / ' + num(aux.outT) + ' out' : 'usage not reported'}`);
      return;
    }
  }
  const measured = S.detail.calls.some((c) => c.est_overhead_tokens > 0);
  st.append('Each column is one model call; height is tokens. Hover a segment to find the same row in every call, click for details. ',
    measured
      ? 'The solid base is the estimated overhead (system prompt and tool definitions); the hatched part at the top is the token estimate error: reported input that neither the rows nor the overhead estimate account for. '
      : 'This run was recorded before overhead was measured, so the hatched part at the top is all reported input that no ledger row accounts for, system prompt and tool definitions included. ',
    calNote(S.detail));
}

// explainCall puts one call's input in words: rows sent, overhead, reported,
// the unexplained rest, and the calibrated figure when nothing was reported.
export function explainCall(c, runCal) {
  const t = callTokens(c, runCal);
  const parts = [`${c.view.length} rows, est ${num(t.sent)}`];
  parts.push(t.overhead != null ? ` + overhead est ${num(t.overhead)} = ${num(t.est)} estimated` : ' (overhead not measured for this run)');
  if (t.reported != null) {
    parts.push(` \u00B7 reported input ${num(t.reported)}`);
    parts.push(t.overhead != null ? ` \u00B7 unexplained ${num(t.gap)}` : ` \u00B7 not in ledger ${num(t.gap)}`);
    if (c.calibration != null) parts.push(` \u00B7 calibration ${fmtFactor(c.calibration)}`);
  } else if (t.calibrated != null) {
    parts.push(` \u00B7 no usage reported; calibrated estimate ~${num(t.calibrated)} (${fmtFactor(t.factor)})`);
  } else {
    parts.push(' \u00B7 no usage reported');
  }
  return parts.join('');
}

// calNote is the plain-language note on estimates and calibration.
export function calNote(d) {
  if (!d.calibration) return 'Estimates count characters / 4. No call reported usage, so there is no calibration factor for this run.';
  return `Estimates count characters / 4. Calibration ${fmtFactor(d.calibration.factor)} is what the provider reported divided by the estimate (rows plus overhead) on call ${d.calibration.step}, the latest that reported usage; `
    + 'calls without reported usage are shown multiplied by it (marked ~) as a closer guess, not a measurement.';
}

function setHover(rowId, step) {
  if (!cx) return;
  if (cx.hover !== rowId) {
    if (cx.hover) for (const el of cx.segs.get(cx.hover) || []) el.classList.remove('hl');
    cx.hover = rowId;
    if (rowId) for (const el of cx.segs.get(rowId) || []) el.classList.add('hl');
    cx.plot.classList.toggle('hovering', !!rowId);
  }
  setStatus(rowId, step);
}

document.addEventListener('mouseover', (e) => {
  if (!cx || !cx.plot.contains(e.target)) return;
  const seg = e.target.closest('.cx-seg');
  if (seg && seg.dataset.row) { setHover(seg.dataset.row, Number(seg.dataset.step)); return; }
  if (seg && seg.dataset.gap) { setHover(null, Number(seg.dataset.gap)); return; }
  if (seg && seg.dataset.overhead) { setHover(null, Number(seg.dataset.overhead)); return; }
  const col = e.target.closest('.cx-col');
  setHover(null, col ? Number(col.dataset.step) : null);
});
document.addEventListener('mouseout', (e) => {
  if (cx && cx.plot.contains(e.target) && !cx.plot.contains(e.relatedTarget)) setHover(null, null);
});

function onClick(e) {
  const lbl = e.target.closest('.cx-lbl');
  if (lbl) { select({ kind: 'call', step: Number(lbl.dataset.call) }); return; }
  const seg = e.target.closest('.cx-seg');
  if (seg) {
    if (seg.dataset.row) select({ kind: 'row', id: seg.dataset.row });
    else if (seg.dataset.gap) select({ kind: 'call', step: Number(seg.dataset.gap) });
    else if (seg.dataset.overhead) select({ kind: 'call', step: Number(seg.dataset.overhead) });
  }
}

// legend names every visual encoding the chart is using, each with a
// swatch drawn by the same CSS as the chart and its meaning from the shared
// ENCODINGS table: colours, the overhead base, the estimate-error band,
// rows a context edit changed, the striped part in Original size, the
// calibrated-estimate line and the number on top.
function legend() {
  const d = S.detail;
  if (!d) return [];
  const out = [h('span', { class: 'tbl' }, 'Legend')];
  if (S.cxColour === 'state') {
    out.push(encItem('st-full', swatch('sw s-full')), encItem('st-masked', swatch('sw s-masked')), encItem('st-summary', swatch('sw s-summary')));
  } else {
    out.push(...legendTypes(), encItem('cx-faded', swatch('sw sw-faded')));
  }
  const measured = d.calls.some((c) => c.est_overhead_tokens > 0);
  if (measured) out.push(encItem('cx-overhead', swatch('sw s-overhead')));
  out.push(encItem(measured ? 'cx-gap' : 'cx-gap-old', swatch('sw s-gap')));
  if (d.rows.some((r) => r.edit)) out.push(encItem('cx-edited', swatch('sw sw-edited')));
  if (S.cxSize === 'original' && d.calls.some((c) => c.view.some((it) => it.state !== 'full'))) out.push(encItem('cx-saved', swatch('sw sw-saved')));
  if (d.calls.some((c) => { const t = callTokens(c, d.calibration); return t.calibrated != null && t.calibrated > t.est; })) {
    out.push(encItem('cx-cal', swatch('sw-line')));
  }
  out.push(encItem('cx-top', h('span', { class: 'lg-sample' }, '4.7k')));
  return out.filter(Boolean);
}

registerTab({ id: 'context', label: 'Context', render, toolbar, onClick, relayout: true, legend });
