// A small document for the page tests: enough of elements, text, events and
// selectors for the viewer's own modules to draw into. Nothing is laid out.
class Text {
  constructor(t) { this.data = String(t); this.parentNode = null; }
  get textContent() { return this.data; }
  isEqualNode(o) { return o instanceof Text && o.data === this.data; }
  remove() { if (this.parentNode) this.parentNode.take(this); }
  replaceWith(n) { this.parentNode.swap(this, n); }
}
const kebab = (s) => s.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase());
const camel = (s) => s.replace(/-([a-z])/g, (m, c) => c.toUpperCase());

export class Element {
  constructor(tag) {
    this.tagName = tag.toUpperCase(); this.attrs = new Map(); this.childNodes = []; this.parentNode = null; this.on = {}; this.style = {};
    this.scrollTop = 0; this.scrollLeft = 0; this.clientWidth = 1000; this.clientHeight = 600; this.scrollHeight = 600; this.own = {};
    this.dataset = new Proxy({}, {
      get: (t, k) => (typeof k === 'string' ? this.attrs.get('data-' + kebab(k)) : undefined), has: (t, k) => this.attrs.has('data-' + kebab(k)),
      set: (t, k, v) => { this.attrs.set('data-' + kebab(k), String(v)); return true; },
      ownKeys: () => [...this.attrs.keys()].filter((k) => k.startsWith('data-')).map((k) => camel(k.slice(5))), getOwnPropertyDescriptor: () => ({ enumerable: true, configurable: true }) });
    const list = () => (this.className ? this.className.split(/\s+/).filter(Boolean) : []);
    this.classList = { contains: (c) => list().includes(c), add: (c) => { if (!list().includes(c)) this.className = [...list(), c].join(' '); }, remove: (c) => { this.className = list().filter((x) => x !== c).join(' '); },
      toggle: (c, v) => { const on = v === undefined ? !list().includes(c) : !!v; if (on) this.classList.add(c); else this.classList.remove(c); return on; } };
  }
  get offsetWidth() { return parseFloat(this.style.width) || 1000; } // a width set in px, or the page's
  get className() { return this.attrs.get('class') || ''; } set className(v) { if (v) this.attrs.set('class', v); else this.attrs.delete('class'); }
  get id() { return this.attrs.get('id') || ''; }
  setAttribute(k, v) { this.attrs.set(k, String(v)); } getAttribute(k) { return this.attrs.has(k) ? this.attrs.get(k) : null; } hasAttribute(k) { return this.attrs.has(k); } removeAttribute(k) { this.attrs.delete(k); }
  get value() { return this.own.value != null ? this.own.value : this.tagName === 'SELECT' ? '' : this.attrs.get('value') || ''; } set value(v) { this.own.value = String(v); }
  get checked() { return this.own.checked != null ? this.own.checked : this.attrs.has('checked'); } set checked(v) { this.own.checked = !!v; }
  get tabIndex() { return Number(this.attrs.get('tabindex') || 0); } set tabIndex(v) { this.attrs.set('tabindex', String(v)); }
  // children
  append(...xs) { for (const x of xs) { const n = typeof x === 'string' ? new Text(x) : x; if (n.parentNode) n.parentNode.take(n); n.parentNode = this; this.childNodes.push(n); } }
  appendChild(x) { this.append(x); return x; }
  take(n) { this.childNodes = this.childNodes.filter((x) => x !== n); n.parentNode = null; }
  swap(o, n) { if (n.parentNode) n.parentNode.take(n); this.childNodes[this.childNodes.indexOf(o)] = n; o.parentNode = null; n.parentNode = this; }
  replaceChildren(...xs) { for (const c of [...this.childNodes]) this.take(c); this.append(...xs); }
  replaceWith(n) { this.parentNode.swap(this, n); } remove() { if (this.parentNode) this.parentNode.take(this); }
  get children() { return this.childNodes.filter((x) => x instanceof Element); } get firstElementChild() { return this.children[0] || null; } get lastElementChild() { return this.children.at(-1) || null; } get firstChild() { return this.childNodes[0] || null; }
  get textContent() { return this.childNodes.map((x) => x.textContent).join(''); } set textContent(t) { this.replaceChildren(...(t === '' ? [] : [new Text(t)])); }
  contains(x) { for (let n = x; n; n = n.parentNode) if (n === this) return true; return false; }
  get isConnected() { return document.body.contains(this); } get offsetParent() { return this.isConnected && !this.closest('[hidden]') ? document.body : null; }
  isEqualNode(o) {
    return o instanceof Element && o.tagName === this.tagName && o.attrs.size === this.attrs.size && [...this.attrs].every(([k, v]) => o.attrs.get(k) === v)
      && JSON.stringify(o.style) === JSON.stringify(this.style) && o.childNodes.length === this.childNodes.length && this.childNodes.every((c, i) => c.isEqualNode(o.childNodes[i]));
  }
  // selectors: tag, #id, .class, [attr], [attr="v"], :not(...), :checked, lists, and descendants
  matches(q) { return parts(q, ',').some((s) => chain(this, parts(s.trim(), ' ').filter(Boolean))); }
  closest(q) { for (let n = this; n instanceof Element; n = n.parentNode) if (n.matches(q)) return n; return null; }
  querySelectorAll(q) { const out = []; const walk = (n) => { for (const c of n.children) { if (c.matches(q)) out.push(c); walk(c); } }; walk(this); return out; }
  querySelector(q) { return this.querySelectorAll(q)[0] || null; }
  // events
  addEventListener(t, f, o) { (this.on[t] ||= []).push([f, o === true || !!(o && o.capture)]); }
  dispatch(type, props = {}) {
    const path = []; for (let n = this; n; n = n.parentNode) path.push(n);
    const e = { type, target: this, button: 0, buttons: 0, isTrusted: true, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() { this.stopped = true; }, stopImmediatePropagation() { this.stopped = this.now = true; }, ...props };
    const all = [...path, document, window], run = (n, cap) => { for (const [f, c] of (n.on && n.on[type]) || []) if (c === cap && !e.now) { e.currentTarget = n; f.call(n, e); } };
    for (const n of [...all].reverse()) { if (e.stopped) break; run(n, true); }
    for (const n of all) { if (e.stopped) break; run(n, false); }
    if (type === 'click' && !e.defaultPrevented) { const s = this.closest('summary'), d = s && s.parentNode; if (d && d.tagName === 'DETAILS') { if (d.attrs.has('open')) d.attrs.delete('open'); else d.attrs.set('open', ''); } }
    return e;
  }
  click(props) { return this.dispatch('click', props); }
  focus() { document.activeElement = this; } blur() { document.activeElement = document.body; } setSelectionRange(a, b) { this.selectionStart = a; this.selectionEnd = b; }
  setPointerCapture() {} scrollIntoView() { this.brought = (this.brought || 0) + 1; }
  getBoundingClientRect() { return { left: 0, top: 0, right: 1000, bottom: 600, width: 1000, height: 600 }; } getClientRects() { return this.offsetParent ? [1] : []; }
}
for (const k of ['hidden', 'disabled', 'open']) Object.defineProperty(Element.prototype, k, { get() { return this.attrs.has(k); }, set(v) { if (v) this.attrs.set(k, ''); else this.attrs.delete(k); } });

function parts(s, sep) { // split outside brackets and quotes
  const out = ['']; let depth = 0, quote = false;
  for (const c of s) { if (c === '"') quote = !quote; if (!quote && (c === '(' || c === '[')) depth++; if (!quote && (c === ')' || c === ']')) depth--; if (c === sep && !depth && !quote) out.push(''); else out[out.length - 1] += c; }
  return out;
}
function simple(el, s) {
  for (const [t] of s.matchAll(/:not\([^)]*\)|\[[^\]]*\]|:[a-z-]+|[.#]?[A-Za-z][\w-]*|\*/g)) {
    const ok = t[0] === '.' ? el.classList.contains(t.slice(1)) : t[0] === '#' ? el.id === t.slice(1) : t.startsWith(':not(') ? !el.matches(t.slice(5, -1)) : t === ':checked' ? el.checked : t[0] === ':' ? false
      : t[0] === '[' ? (([, k, v]) => (v === undefined ? el.attrs.has(k) : el.attrs.get(k) === v))(/^\[([\w-]+)(?:="?(.*?)"?)?\]$/.exec(t)) : t === '*' || el.tagName === t.toUpperCase();
    if (!ok) return false;
  }
  return true;
}
function chain(el, ss) {
  if (!simple(el, ss[ss.length - 1])) return false;
  if (ss.length === 1) return true;
  const rest = ss[ss.length - 2] === '>' ? ss.slice(0, -2) : ss.slice(0, -1);
  if (rest.length < ss.length - 1) return el.parentNode instanceof Element && chain(el.parentNode, rest);
  for (let n = el.parentNode; n instanceof Element; n = n.parentNode) if (chain(n, rest)) return true;
  return false;
}

const target = (o) => Object.assign(o, { on: {}, addEventListener: Element.prototype.addEventListener });
export const document = target({ title: 'af viewer', hidden: false, body: new Element('body'), createElement: (t) => new Element(t), createElementNS: (ns, t) => new Element(t), createTextNode: (t) => new Text(t),
  getElementById: (id) => document.body.querySelector('#' + id), querySelector: (q) => document.body.querySelector(q), querySelectorAll: (q) => document.body.querySelectorAll(q) });
document.activeElement = document.body; document.documentElement = document.body;
export const window = target({ innerWidth: 1600, innerHeight: 900, localStorage: { getItem: () => null, setItem() {} } });
document.parentNode = null; window.parentNode = null;
Object.assign(globalThis, { document, window, Node: class { static [Symbol.hasInstance](x) { return x instanceof Element || x instanceof Text; } }, ResizeObserver: class { observe() {} }, MutationObserver: class { observe() {} disconnect() {} },
  setInterval: () => 0, location: { hash: '#t=' + 'a'.repeat(64), pathname: '/', search: '', href: '', origin: '' }, addEventListener: (...a) => window.addEventListener(...a) });
export const moves = []; // what went into the browser's history: ['push' | 'replace', address]
const goTo = (how) => (st, t, url) => { moves.push([how, url]); location.hash = url.startsWith('#') ? url : ''; };
globalThis.history = { pushState: goTo('push'), replaceState: goTo('replace') };

// ---------- sessions to draw ----------
const T0 = Date.parse('2026-12-26T10:00:00Z');
export const at = (s) => new Date(T0 + s * 1000).toISOString();
const ev = (seq, s, type, agent, run, data = {}, more = {}) => ({ seq, at: at(s), type, agent, run, data, ...more });

// oldSession is one from before facts used, headlines and budgets were
// recorded: two rounds, a request joined by a second task, one still open.
export function oldSession(change) {
  const task = (id, title, detail, round, over) => ({ id, title, detail, status: 'done', created_by: 'planner', claimed_by: 'worker-1', created: at(10), claimed: at(12), done: at(60), result: '', round, goal: 1, person_said: [], runs: [], calls_allocated: 10, calls_used: 4, ...over });
  const finding = (id, t, s, text, over) => ({ id, task: t, author: 'worker-1', text, created: at(s), refs: [], retracted: false, ...over });
  const wake = (n, a, b, over) => ({ goal: 1, wake: n, run: 'p' + n, started: at(a), ended: at(b), end_reason: 'completed', calls: 2, closing: false, reason: 'tasks finished', causes: null, reason_holds: true, open: 0, claimed: 0, round: 0, round_note: '',
    changed: { since: '', tasks_done: [], tasks_failed: [], findings: [], decisions: [], directions: [], reopened: [], renewed: [] }, decided: { tasks_added: [], tasks_dropped: [], tasks_invalidated: [], findings_retracted: [], asked: [], reports: [], goal: '', verdict: '' }, budget: null, ...over });
  const none = wake(0, 0, 0).decided, same = wake(0, 0, 0).changed;
  const d = {
    session: { id: 'S1', goal: 'Find the owner', state: 'ended', status: 'ended', outcome: 'goal_met', started: at(0), ended: at(300), config: { workers: 2, limits: {} }, goals: [{ n: 1, text: 'Find the owner', state: 'done', outcome: 'goal_met', answer: 'It is Acme (F1, F3).', answer_uses: null, report: '', report_uses: null, report_version: 0, started_at: at(0), ended_at: at(300) }] },
    version: 'v1', ended: true, answer: 'It is Acme (F1, F3).', answer_uses: null, events_truncated: false, brief: null, criteria_checks: [], directions: [], now: [], web: null, commands: null, park: { parked: false }, work_budget: { total: 100, spent: 14, reserved: 0 }, progress_cut: false,
    tasks: [task('T1', 'Read the site', 'Read the home page.', 1, { result: 'Found F1.' }), task('T2', 'Check the certificate', 'Use F1 to look further.', 2, { created: at(110), claimed: at(112), done: at(180), result: 'Confirmed by F2.' }), task('T3', 'Ask the registry', 'Look the name up.', 2, { created: at(111), claimed: at(113), done: null, status: 'waiting' })],
    findings: [finding('F1', 'T1', 40, 'T1: The home page names Acme. More text.'), finding('F2', 'T2', 150, 'T2: The certificate names Acme too.'), finding('F3', 'T2', 160, 'T2: The mail goes to Acme.'), finding('F4', 'T1', 45, 'T1: The page has a blue header.')],
    decisions: [{ id: 'D1', task: 'T1', kind: 'site_request', site: 'acme.test', asked_by: 'worker-1', run: 'w1', question: 'May I?', options: ['refuse', 'allow'], default: 'refuse', status: 'answered', answer: 'allow', created: at(20), answered: at(30), entries: [{ task: 'T1', why: 'a link' }, { task: 'T2', why: 'its certificate' }], needed_by: 2, new_since_answer: 1 },
      { id: 'D2', task: 'T3', kind: 'site_request', site: 'registry.test', asked_by: 'worker-2', run: 'w3', question: 'May I?', options: ['refuse', 'allow'], default: 'refuse', status: 'pending', answer: '', created: at(120), entries: [], needed_by: 1, new_since_answer: 0 }],
    rounds: [{ round: 1, n: 1, note: 'Read what is there', at: at(9), tasks: ['T1'] }, { round: 2, n: 2, note: 'Check it', at: at(109), tasks: ['T2', 'T3'] }],
    wakes: [wake(1, 5, 15, { round: 1, round_note: 'Read what is there', reason: 'the session has just started', decided: { ...none, tasks_added: [{ id: 'T1', calls: 10, uses: null, replaces: '' }], reports: [1] } }),
      wake(2, 100, 115, { round: 2, round_note: 'Check it', changed: { ...same, since: 'p1', tasks_done: ['T1'], findings: ['F1', 'F4'], decisions: [{ id: 'D1', task: 'T1', how: 'answered', answer: 'allow', by: 'person' }] }, decided: { ...none, tasks_added: [{ id: 'T2', calls: 10, uses: null, replaces: '' }, { id: 'T3', calls: 10, uses: null, replaces: '' }] } })],
    report_versions: [{ goal: 1, version: 1, wake: 1, run: 'p1', closing: false, at: at(14), chars: 900, uses: null }],
    runs: [['p1', 'planner', 5, 15, 2], ['p2', 'planner', 100, 115, 2], ['w1', 'worker-1', 12, 60, 4], ['w2', 'worker-1', 112, 180, 4], ['w3', 'worker-2', 113, 121, 2]].map(([id, who, a, b, calls]) => ({ id, agent_name: who, agent_role: who.split('-')[0], started: at(a), ended: at(b), calls, terminal_reason: 'completed' })),
    events: [ev(1, 5, 'run_started', 'planner', 'p1', { role: 'planner', wake: 1 }), ev(2, 10, 'task_added', 'planner', 'p1', { task_id: 'T1', calls: 10 }, { task: 'T1', summary: 'added T1' }), ev(3, 15, 'run_ended', 'planner', 'p1', { reason: 'completed', calls: 2 }),
      ev(4, 12, 'run_started', 'worker-1', 'w1', { role: 'worker', task_id: 'T1' }, { task: 'T1' }), ev(5, 40, 'finding_posted', 'worker-1', 'w1', { finding_id: 'F1', task_id: 'T1' }, { task: 'T1', summary: 'posted F1' }), ev(6, 60, 'run_ended', 'worker-1', 'w1', { reason: 'completed', calls: 4 }, { task: 'T1' }),
      ev(7, 100, 'run_started', 'planner', 'p2', { role: 'planner', wake: 2 }), ev(8, 115, 'run_ended', 'planner', 'p2', { reason: 'completed', calls: 2 }), ev(9, 112, 'run_started', 'worker-1', 'w2', { role: 'worker', task_id: 'T2' }, { task: 'T2' }), ev(10, 180, 'run_ended', 'worker-1', 'w2', { reason: 'completed', calls: 4 }, { task: 'T2' }),
      ev(11, 113, 'run_started', 'worker-2', 'w3', { role: 'worker', task_id: 'T3' }, { task: 'T3' }), ev(12, 121, 'run_ended', 'worker-2', 'w3', { reason: 'completed', calls: 2 }, { task: 'T3' })],
  };
  if (change) change(d);
  return d;
}
// live makes it one that is still running.
export const live = (d) => { d.ended = false; d.answer = ''; Object.assign(d.session, { ended: null, outcome: '', state: 'running', status: 'running' }); Object.assign(d.session.goals[0], { state: 'running', answer: '', outcome: '', ended_at: null }); return d; };
