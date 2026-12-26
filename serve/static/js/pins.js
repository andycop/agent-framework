// Pins for af.view.pin and af.view.propose (agent.js): a numbered comment
// bubble beside a part of the page, from the agent the person is working
// with in their own chat. A proposal is a pin on a form field that shows a
// value without setting it, with "Use this" and "No" as the person's quick
// answers.
//
// A bubble sits beside its target, not over it, and follows it on scroll
// and resize. Its text is built from text nodes only: nothing the agent
// writes becomes markup. Each pin is outlined and numbered (the lowest free
// number, so "pin 2" keeps meaning the same pin), and goes when the person
// closes it, answers it, or the agent clears it. Every outcome is passed to
// onEvent, which agent.js turns into af.changes lines.
//
// Built with the make() and win given, so serve/jstest/pins.test.mjs can
// drive it with a fake DOM. No network: setting a proposed value goes
// through setValue, which agent.js points at formfill.js (input and change
// events, as typing fires; never a submit).
import { PIN_MAX } from './afdata.js';

const GAP = 10;

// makePins({ make, win, mount, onEvent, setValue }):
//   make(tag, props, ...kids)  builds an element; string kids are text nodes
//   win                        the window: size, scroll and resize events
//   mount(el, target)          puts a bubble on the page (beside target)
//   onEvent(e)                 { n, kind, what, outcome, by, field?, value? }
//   setValue(pin)              sets pin.raw on pin.el's form; '' or why not
export function makePins(deps) {
  const { make, win, mount, onEvent, setValue } = deps;
  const pins = new Map(); // n -> pin
  let clearAll = null;
  let applying = false;

  // The page's Content-Security-Policy refuses style attributes, so looks
  // are set property by property (css: 'name:value;...', our own strings).
  const mk = (tag, props, ...kids) => {
    const { css, ...rest } = props || {};
    const el = make(tag, rest, ...kids);
    if (css) for (const decl of css.split(';')) { const i = decl.indexOf(':'); if (i > 0) el.style.setProperty(decl.slice(0, i).trim(), decl.slice(i + 1).trim()); }
    return el;
  };
  const BTN = 'font:inherit;font-size:11.5px;padding:2px 9px;border-radius:5px;cursor:pointer;border:1px solid var(--border-strong,#888);background:var(--surface,#fff);color:var(--fg,#222)';

  function outline(p) {
    const el = p.el;
    if (!el || !el.style) return;
    if (!p.prev) p.prev = { outline: el.style.outline, outlineOffset: el.style.outlineOffset };
    el.style.setProperty('outline', '3px solid var(--cga-orange, #f90)');
    el.style.setProperty('outline-offset', '2px');
    el.setAttribute('data-af-pin', String(p.n));
  }
  function unoutline(p) {
    const el = p.el;
    if (!el || !el.style) return;
    if (p.prev) { el.style.outline = p.prev.outline; el.style.outlineOffset = p.prev.outlineOffset; p.prev = null; }
    el.removeAttribute('data-af-pin');
  }

  function finish(n, outcome, by, extra) {
    const p = pins.get(n);
    if (!p) return false;
    pins.delete(n);
    unoutline(p);
    if (p.field && p.onField) p.el.removeEventListener('change', p.onField);
    p.bubble.remove();
    drawClearAll();
    if (onEvent) onEvent({ n, kind: p.kind, what: p.what, outcome, by, ...(p.kind === 'propose' ? { field: p.field, value: p.value } : {}), ...(extra || {}) });
    return true;
  }

  // apply sets a proposal's value through setValue. by is 'person' (Use
  // this) or 'agent' (af.view.applyProposal).
  function apply(n, by) {
    const p = pins.get(n);
    if (!p) return { why: `no pin ${n}` };
    if (p.kind !== 'propose') return { why: `pin ${n} is a comment, not a proposal` };
    applying = true;
    let why = '';
    try { why = setValue(p) || ''; } finally { applying = false; }
    if (why) return { why };
    finish(n, 'accepted', by);
    return {};
  }

  function valueBlock(p) {
    if (p.choices) {
      // A native select cannot be held open from script in every browser,
      // so the choices are shown expanded here, the proposed one marked.
      return mk('ul', { 'data-pin': 'choices', css: 'list-style:none;margin:6px 0;padding:0;max-height:160px;overflow:auto;border:1px solid var(--border-strong,#ccc);border-radius:5px' },
        p.choices.map((c) => mk('li', {
          'data-value': c.value,
          css: `padding:2px 8px;${c.value === p.raw ? 'background:color-mix(in srgb, var(--cga-orange, #f90) 22%, transparent);font-weight:700' : ''}`,
        }, c.label, c.value === p.raw ? '  (proposed)' : '', c.value === p.current && c.value !== p.raw ? '  (now)' : '')));
    }
    return mk('div', { 'data-pin': 'values', css: 'margin:6px 0;font-size:12px' },
      mk('div', null, 'Now: ', mk('b', null, p.current === '' ? '(empty)' : p.current)),
      mk('div', null, 'Proposed: ', mk('b', null, p.value === '' ? '(empty)' : p.value)));
  }

  function build(p) {
    const head = mk('div', { css: 'display:flex;align-items:center;gap:6px;font-size:11px' },
      mk('span', { css: 'font-weight:700;background:var(--cga-orange,#f90);color:#1D1A20;border-radius:4px;padding:0 6px' }, `AI ${p.n}`),
      mk('span', { css: 'flex:1;color:var(--fg-muted,#666)' }, p.agent || 'the agent'),
      mk('button', { type: 'button', 'data-pin': 'close', 'aria-label': `Close pin ${p.n}`, onclick: () => finish(p.n, 'dismissed', 'person'),
        css: 'font:inherit;border:0;background:none;cursor:pointer;color:inherit;font-size:14px;line-height:1' }, '\u00D7'));
    const kids = [head];
    if (p.text) kids.push(mk('p', { css: 'margin:4px 0 0;font-size:12.5px;line-height:1.4' }, p.text));
    if (p.kind === 'propose') {
      kids.push(valueBlock(p));
      kids.push(mk('div', { css: 'display:flex;gap:6px;justify-content:flex-end' },
        mk('button', { type: 'button', 'data-pin': 'no', onclick: () => finish(p.n, 'declined', 'person'), css: BTN }, 'No'),
        mk('button', { type: 'button', 'data-pin': 'use', onclick: () => apply(p.n, 'person'), css: BTN + ';background:var(--cga-orange,#f90);color:#1D1A20;font-weight:700' }, 'Use this')));
    }
    return mk('div', { role: 'note', 'aria-label': `Pin ${p.n} from ${p.agent || 'the agent'}`, 'data-af-pinbubble': String(p.n),
      css: 'position:fixed;z-index:9000;max-width:300px;min-width:180px;padding:6px 9px;background:var(--surface,#fff);color:var(--fg,#222);border:2px solid var(--cga-orange,#f90);border-radius:8px;box-shadow:0 4px 16px rgba(0,0,0,.22)' }, kids);
  }

  function drawClearAll() {
    if (pins.size < 2) { if (clearAll) { clearAll.remove(); clearAll = null; } return; }
    if (!clearAll) {
      clearAll = mk('button', { type: 'button', 'data-pin': 'clear-all', onclick: () => clear('person', 'dismissed'),
        css: BTN + ';position:fixed;z-index:9001;left:12px;bottom:12px;border-color:var(--cga-orange,#f90)' }, '');
      mount(clearAll, [...pins.values()][0].el);
    }
    clearAll.textContent = `Clear the agent's ${pins.size} pins`;
  }

  // place puts each bubble beside its target: right of it if there is
  // room, else left, else below; hidden while the target is off screen.
  function place() {
    const W = win.innerWidth;
    const H = win.innerHeight;
    for (const p of pins.values()) {
      if (!p.el || !p.el.isConnected) {
        const again = p.resolve ? p.resolve() : null;
        if (again && again !== p.el) {
          // A form drawn again (the chat's) gives the field a new element:
          // the proposal listens on that one now.
          if (p.onField && p.el) p.el.removeEventListener('change', p.onField);
          unoutline(p);
          p.el = again;
          outline(p);
          if (p.onField) p.el.addEventListener('change', p.onField);
        }
      }
      const r = p.el && p.el.isConnected ? p.el.getBoundingClientRect() : null;
      const visible = !!r && r.width + r.height > 0 && r.bottom > 0 && r.top < H && r.right > 0 && r.left < W;
      p.shown = visible;
      p.bubble.hidden = !visible;
      if (!visible) continue;
      const b = p.bubble.getBoundingClientRect();
      const bw = b.width || 240;
      const bh = b.height || 80;
      let left;
      let top = Math.min(Math.max(8, r.top), Math.max(8, H - bh - 8));
      if (r.right + GAP + bw <= W - 8) left = r.right + GAP;
      else if (r.left - GAP - bw >= 8) left = r.left - GAP - bw;
      else { left = Math.min(Math.max(8, r.left), Math.max(8, W - bw - 8)); top = r.bottom + GAP + bh <= H - 8 ? r.bottom + GAP : Math.max(8, r.top - GAP - bh); }
      p.bubble.style.left = Math.round(left) + 'px';
      p.bubble.style.top = Math.round(top) + 'px';
    }
  }
  let queued = false;
  const soon = () => {
    if (queued) return;
    queued = true;
    const run = () => { queued = false; place(); };
    if (typeof win.requestAnimationFrame === 'function') win.requestAnimationFrame(run); else run();
  };
  win.addEventListener('scroll', soon, true);
  win.addEventListener('resize', soon);

  // add pins a target. spec: { el, resolve, what, text, agent } and, for a
  // proposal, kind: 'propose' with field, value (as shown), raw (as set),
  // current, and choices [{ value, label }] for a select.
  function add(spec) {
    let n = 1;
    while (pins.has(n)) n++;
    if (n > PIN_MAX) return { why: `at most ${PIN_MAX} pins at once: clear one first (af.view.clear() or af.view.unpin(n))` };
    const p = { n, kind: spec.kind === 'propose' ? 'propose' : 'pin', el: spec.el, resolve: spec.resolve, what: spec.what, text: spec.text || '', agent: spec.agent || '',
      field: spec.field, value: spec.value, raw: spec.raw, set: spec.set, current: spec.current, choices: spec.choices, shown: true, prev: null };
    p.bubble = build(p);
    pins.set(n, p);
    outline(p);
    if (p.kind === 'propose') {
      // The person may simply pick something themselves.
      p.onField = () => {
        if (applying || !pins.has(n)) return;
        const v = p.el.type === 'checkbox' ? p.el.checked : p.el.value;
        if (v === p.raw) finish(n, 'accepted', 'person', { chose: 'themselves' });
        else finish(n, 'changed', 'person', { to: String(v) });
      };
      p.el.addEventListener('change', p.onField);
    }
    mount(p.bubble, p.el);
    drawClearAll();
    place();
    return { n };
  }

  function clear(by, outcome) {
    const ns = [...pins.keys()];
    for (const n of ns) finish(n, outcome || 'cleared', by);
    return ns.length;
  }

  return {
    add, apply, place, clear,
    remove: (n, by) => finish(n, by === 'person' ? 'dismissed' : 'cleared', by || 'agent'),
    clearWhere: (pred, outcome, by) => { let k = 0; for (const p of [...pins.values()]) if (pred(p)) { finish(p.n, outcome, by); k++; } return k; },
    list: () => [...pins.values()].map((p) => ({ n: p.n, kind: p.kind, what: p.what, field: p.field, value: p.value, shown: p.shown })),
    size: () => pins.size,
    // refresh places the bubbles again: agent.js calls it while pins show,
    // since a target can be drawn anew without a scroll.
    refresh: () => { if (pins.size) soon(); },
  };
}
