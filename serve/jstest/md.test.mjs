// Tests for the safe markdown subset in serve/static/js/md.js: the blocks
// and spans it reads, and that the nodes it builds carry text only (no HTML
// is ever parsed, links are not followed).
// Run with: node --test serve/jstest/
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { parseMd, parseInline, mdNodes } from '../static/js/md.js';

test('headings, paragraphs with line breaks, rules', () => {
  const b = parseMd('# Title\n\nfirst line\nsecond line\n\n---\n### Small ###');
  assert.deepEqual(b, [
    { t: 'h', level: 1, text: 'Title' },
    { t: 'p', lines: ['first line', 'second line'] },
    { t: 'hr' },
    { t: 'h', level: 3, text: 'Small' },
  ]);
});

test('fenced code keeps its text as is', () => {
  const b = parseMd('```js\nconst x = "<b>";\n  y()\n```\nafter');
  assert.deepEqual(b[0], { t: 'code', lang: 'js', text: 'const x = "<b>";\n  y()' });
  assert.deepEqual(b[1], { t: 'p', lines: ['after'] });
});

test('lists: bulleted, numbered with a start, nested, continuation lines', () => {
  const b = parseMd('- one\n- two\n  - two a\n  - two b\n- three\n  more of three\n\n3. c\n4. d');
  assert.equal(b.length, 2);
  assert.equal(b[0].ordered, false);
  assert.deepEqual(b[0].items.map((x) => x.text), ['one', 'two', 'three\nmore of three']);
  assert.deepEqual(b[0].items[1].sub[0].items.map((x) => x.text), ['two a', 'two b']);
  assert.equal(b[1].ordered, true);
  assert.equal(b[1].start, 3);
  assert.deepEqual(b[1].items.map((x) => x.text), ['c', 'd']);
});

test('tables, with escaped pipes and short rows', () => {
  const b = parseMd('| File | Port |\n|---|:---:|\n| site/a.py | 8000 |\n| x \\| y |');
  assert.deepEqual(b, [{ t: 'table', head: ['File', 'Port'], rows: [['site/a.py', '8000'], ['x | y']] }]);
});

test('a line with a pipe but no separator is a paragraph', () => {
  assert.deepEqual(parseMd('a | b\nc'), [{ t: 'p', lines: ['a | b', 'c'] }]);
});

test('block quotes', () => {
  assert.deepEqual(parseMd('> quoted\n> **two**'), [{ t: 'quote', blocks: [{ t: 'p', lines: ['quoted', '**two**'] }] }]);
});

test('inline: bold, italic, code, links; underscores inside words stay', () => {
  assert.deepEqual(parseInline('a **b** _c_ `d*e*` [f](http://x/y) snake_case_name'), [
    { t: 'text', v: 'a ' }, { t: 'b', kids: [{ t: 'text', v: 'b' }] }, { t: 'text', v: ' ' },
    { t: 'i', kids: [{ t: 'text', v: 'c' }] }, { t: 'text', v: ' ' }, { t: 'code', v: 'd*e*' }, { t: 'text', v: ' ' },
    { t: 'link', kids: [{ t: 'text', v: 'f' }], url: 'http://x/y' }, { t: 'text', v: ' snake_case_name' },
  ]);
  assert.deepEqual(parseInline('2 * 3 * 4'), [{ t: 'text', v: '2 * 3 * 4' }]);
});

// A minimal element builder standing in for core.js h(): it records tags,
// attributes and text, and never parses markup.
const el = (tag, props, ...kids) => ({ tag, props: props || {}, kids: kids.flat(Infinity).filter((k) => k != null && k !== false) });
const text = (n) => (typeof n === 'string' ? n : n.kids.map(text).join(''));
const tags = (n, acc = []) => { if (typeof n !== 'string') { acc.push(n.tag); n.kids.forEach((k) => tags(k, acc)); } return acc; };

test('nodes carry markup as text, and links are not anchors', () => {
  const nodes = mdNodes('<script>alert(1)</script> and <img src=x onerror=y>\n\n[click](javascript:alert(1))', el);
  const all = nodes.flatMap((n) => tags(n));
  assert.ok(!all.includes('script') && !all.includes('img') && !all.includes('a'), all.join(','));
  assert.equal(text(nodes[0]), '<script>alert(1)</script> and <img src=x onerror=y>');
  assert.equal(text(nodes[1]), 'click (javascript:alert(1))');
});

test('nodes: a table has a head and a body; an ordered list keeps its start', () => {
  const [t] = mdNodes('| a | b |\n|-|-|\n| 1 | 2 |', el);
  assert.equal(t.kids[0].tag, 'table');
  assert.deepEqual(t.kids[0].kids.map((k) => k.tag), ['thead', 'tbody']);
  const [ol] = mdNodes('5. five\n6. six', el);
  assert.equal(ol.tag, 'ol');
  assert.equal(ol.props.start, '5');
});
