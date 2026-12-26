// A small, safe markdown subset for model output (answers, chat replies).
//
// parseMd turns text into plain block objects; mdNodes builds DOM nodes
// from them with the h() it is given, so text only ever lands through
// textContent: no HTML in the text is ever parsed. Supported: headings,
// paragraphs (line breaks kept), bold, italic, inline code, fenced code,
// bulleted and numbered lists (nested by indent), tables, block quotes,
// rules, and links, which are shown with their address and never followed
// by a click (the text is untrusted).
//
// No imports: the jstest suite loads it in node.

const FENCE = /^\s*(```|~~~)\s*([\w+-]*)\s*$/;
const HEADING = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const RULE = /^\s{0,3}([-*_])(\s*\1){2,}\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const QUOTE = /^\s{0,3}>\s?(.*)$/;
const TABLE_SEP = /^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)*\|?\s*$/;

const isTableRow = (l) => l.includes('|');

function splitRow(line) {
  let s = line.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
  const cells = [];
  let cur = '';
  for (let i = 0; i < s.length; i++) {
    if (s[i] === '\\' && s[i + 1] === '|') { cur += '|'; i++; continue; }
    if (s[i] === '|') { cells.push(cur.trim()); cur = ''; continue; }
    cur += s[i];
  }
  cells.push(cur.trim());
  return cells;
}

// parseMd returns blocks: {t:'h', level, text} | {t:'p', lines} |
// {t:'code', lang, text} | {t:'list', ordered, start, items: [{text, sub}]} |
// {t:'table', head, rows} | {t:'quote', blocks} | {t:'hr'}.
export function parseMd(text) {
  const lines = String(text == null ? '' : text).replace(/\r\n?/g, '\n').split('\n');
  return blocks(lines);
}

function blocks(lines) {
  const out = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (!line.trim()) { i++; continue; }
    let m = line.match(FENCE);
    if (m) {
      const body = [];
      i++;
      while (i < lines.length && !(lines[i].match(FENCE) && lines[i].trim().startsWith(m[1]))) body.push(lines[i++]);
      i++; // the closing fence (or the end)
      out.push({ t: 'code', lang: m[2] || '', text: body.join('\n') });
      continue;
    }
    if ((m = line.match(HEADING))) { out.push({ t: 'h', level: m[1].length, text: m[2] }); i++; continue; }
    if (RULE.test(line)) { out.push({ t: 'hr' }); i++; continue; }
    if (isTableRow(line) && i + 1 < lines.length && TABLE_SEP.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      const head = splitRow(line);
      const rows = [];
      i += 2;
      while (i < lines.length && lines[i].trim() && isTableRow(lines[i])) rows.push(splitRow(lines[i++]));
      out.push({ t: 'table', head, rows });
      continue;
    }
    if (QUOTE.test(line)) {
      const body = [];
      while (i < lines.length && (m = lines[i].match(QUOTE))) { body.push(m[1]); i++; }
      out.push({ t: 'quote', blocks: blocks(body) });
      continue;
    }
    if (ITEM.test(line)) {
      const { list, next } = parseList(lines, i);
      out.push(list);
      i = next;
      continue;
    }
    const para = [];
    while (i < lines.length && lines[i].trim() && !FENCE.test(lines[i]) && !HEADING.test(lines[i]) && !RULE.test(lines[i]) &&
      !QUOTE.test(lines[i]) && !ITEM.test(lines[i]) &&
      !(isTableRow(lines[i]) && i + 1 < lines.length && TABLE_SEP.test(lines[i + 1]) && lines[i + 1].includes('-'))) {
      para.push(lines[i].trim());
      i++;
    }
    out.push({ t: 'p', lines: para });
  }
  return out;
}

const indentOf = (s) => s.replace(/\t/g, '    ').length;

// parseList reads a list starting at lines[i]: items at the first item's
// indent, deeper items as a sub-list of the item before, and plain lines
// that follow an item as its continuation.
function parseList(lines, i) {
  const first = lines[i].match(ITEM);
  const base = indentOf(first[1]);
  const ordered = /\d/.test(first[2]);
  const list = { t: 'list', ordered, start: ordered ? parseInt(first[2], 10) : 1, items: [] };
  while (i < lines.length) {
    const line = lines[i];
    if (!line.trim()) {
      // A blank line ends the list unless another item of it follows.
      const nx = lines[i + 1];
      const nm = nx && nx.match(ITEM);
      if (nm && indentOf(nm[1]) >= base) { i++; continue; }
      break;
    }
    const m = line.match(ITEM);
    if (m) {
      const ind = indentOf(m[1]);
      if (ind < base) break;
      if (ind > base && list.items.length) {
        const { list: sub, next } = parseList(lines, i);
        const last = list.items[list.items.length - 1];
        last.sub = last.sub || [];
        last.sub.push(sub);
        i = next;
        continue;
      }
      if (/\d/.test(m[2]) !== ordered) break;
      list.items.push({ text: m[3], sub: null });
      i++;
      continue;
    }
    // A continuation line of the last item (indented, or lazy).
    if (FENCE.test(line) || HEADING.test(line) || QUOTE.test(line) || RULE.test(line)) break;
    if (!list.items.length) break;
    list.items[list.items.length - 1].text += '\n' + line.trim();
    i++;
  }
  return { list, next: i };
}

// parseInline returns spans: {t:'text', v} | {t:'code', v} | {t:'b', kids} |
// {t:'i', kids} | {t:'link', kids, url}.
const INLINE = [
  ['code', /`([^`\n]+)`/],
  ['link', /\[([^\]\n]+)\]\(\s*<?([^)\s>]+)>?(?:\s+"[^"]*")?\s*\)/],
  ['b', /\*\*(?=\S)([\s\S]*?\S)\*\*/],
  ['b', /(?<![\w_])__(?=\S)([\s\S]*?\S)__(?![\w_])/],
  ['i', /\*(?=[^\s*])([^*\n]*?[^\s*])\*/],
  ['i', /(?<![\w_])_(?=[^\s_])([^_\n]*?[^\s_])_(?![\w_])/],
];

export function parseInline(text) {
  const out = [];
  let s = String(text == null ? '' : text);
  while (s) {
    let best = null;
    for (const [t, re] of INLINE) {
      const m = re.exec(s);
      if (m && (!best || m.index < best.m.index)) best = { t, m };
    }
    if (!best) { out.push({ t: 'text', v: s }); break; }
    const { t, m } = best;
    if (m.index) out.push({ t: 'text', v: s.slice(0, m.index) });
    if (t === 'code') out.push({ t: 'code', v: m[1] });
    else if (t === 'link') out.push({ t: 'link', kids: parseInline(m[1]), url: m[2] });
    else out.push({ t, kids: parseInline(m[1]) });
    s = s.slice(m.index + m[0].length);
  }
  return out;
}

// plainText is the text of inline spans, for titles.
export function plainText(spans) {
  return spans.map((x) => (x.t === 'text' || x.t === 'code' ? x.v : plainText(x.kids))).join('');
}

// mdNodes builds the nodes of text with h(tag, attrs, ...kids), where kids
// that are strings become text nodes. o.linkTitle words a link's tooltip.
export function mdNodes(text, h) {
  const inl = (str) => {
    const parts = String(str).split('\n');
    const nodes = [];
    parts.forEach((p, n) => {
      if (n) nodes.push(h('br'));
      for (const x of parseInline(p)) nodes.push(span(x));
    });
    return nodes;
  };
  const span = (x) => {
    if (x.t === 'text') return x.v;
    if (x.t === 'code') return h('code', { class: 'md-code' }, x.v);
    if (x.t === 'b') return h('strong', null, ...x.kids.map(span));
    if (x.t === 'i') return h('em', null, ...x.kids.map(span));
    // A link shows its text and address; it is not followed on a click.
    return h('span', { class: 'md-link', title: 'Link (not opened from here): ' + x.url }, ...x.kids.map(span),
      plainText(x.kids) === x.url ? null : h('span', { class: 'md-url' }, ' (' + x.url + ')'));
  };
  const block = (b) => {
    switch (b.t) {
      case 'h': return h('div', { class: 'md-h md-h' + b.level, role: 'heading', 'aria-level': String(Math.min(6, b.level + 2)) }, ...inl(b.text));
      case 'p': return h('p', { class: 'md-p' }, ...inl(b.lines.join('\n')));
      case 'code': return h('pre', { class: 'md-pre' }, h('code', null, b.text));
      case 'hr': return h('hr', { class: 'md-hr' });
      case 'quote': return h('blockquote', { class: 'md-quote' }, ...b.blocks.map(block));
      case 'list': return list(b);
      case 'table': return h('div', { class: 'md-tablewrap' }, h('table', { class: 'md-table' },
        h('thead', null, h('tr', null, ...b.head.map((c) => h('th', null, ...inl(c))))),
        h('tbody', null, ...b.rows.map((r) => h('tr', null, ...b.head.map((_, n) => h('td', null, ...inl(r[n] || ''))))))));
      default: return null;
    }
  };
  const list = (b) => h(b.ordered ? 'ol' : 'ul', { class: 'md-list', start: b.ordered && b.start !== 1 ? String(b.start) : null },
    ...b.items.map((it) => h('li', null, ...inl(it.text), ...(it.sub || []).map(list))));
  return parseMd(text).map(block).filter(Boolean);
}
