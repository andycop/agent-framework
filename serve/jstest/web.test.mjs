// The websites of a session: the line, the words for a fetch, the table.
import test from 'node:test';
import assert from 'node:assert/strict';

class Node {
  constructor(tag, text) { this.tag = tag; this.text = text || ''; this.kids = []; this.attrs = {}; this.dataset = {}; }
  append(...ks) { this.kids.push(...ks); }
  setAttribute(k, v) { this.attrs[k] = v; }
  addEventListener() {}
  get textContent() { return this.text + this.kids.map((k) => k.textContent).join(''); }
  all(tag) { return [...(this.tag === tag ? [this] : []), ...this.kids.flatMap((k) => k.all(tag))]; }
}
globalThis.Node = Node;
globalThis.document = { getElementById: () => null, querySelector: () => null, addEventListener() {}, createElement: (t) => new Node(t), createTextNode: (t) => new Node('#text', t) };
globalThis.window = globalThis;
globalThis.location = { hash: '', href: '' };
globalThis.addEventListener ||= () => {};
const { webText, fetchWords, connectionWords, webView, lookupWords, checkWords } = await import('../static/js/web.js');

const w = {
  sites: ['example.org', 'example.com'], approved: [{ site: 'other.test', decision: 'D2', by: 'Andy', at: '2026-12-25T10:00:00Z' }], max_fetches: 200, sent: 3, fetched: 2, refused: 1, failed: 1, truncated: false,
  fetches: [
    { at: '2026-12-25T10:00:00Z', agent: 'worker-1', task_id: 'T1', url: 'https://example.org/a', status: 200, type: 'text/html', bytes: 12345, sent: true },
    { at: '2026-12-25T10:01:00Z', agent: 'worker-2', url: 'https://example.org/b', final_url: 'https://www.example.org/b', status: 404, type: 'text/html', bytes: 10, cut: true, sent: true },
    { at: '2026-12-25T10:02:00Z', agent: 'worker-2', url: 'javascript:alert(1)', refused: 'only http', bytes: 0, sent: false },
  ],
};

test('one line for the sites and what came of the fetches', () => {
  assert.equal(webText(w), '3 sites, 2 pages read, 1 refused, 1 failed');
  assert.equal(webText({ sites: ['a.b'], approved: [], fetched: 0, refused: 0, failed: 0 }), '1 site, no page read yet');
  assert.equal(webText(null), '');
  assert.equal(fetchWords(w.fetches[0]), '200, text/html, 12,345 bytes');
  assert.equal(fetchWords(w.fetches[1]), '404, text/html, 10 bytes (cut)');
  assert.equal(fetchWords({ failed: 'no answer' }), 'failed: no answer');
});

test('the view lists the sites and the fetches, newest first, and makes no link of an address', () => {
  const v = webView({ web: w });
  assert.match(v.textContent, /example\.org, example\.com/);
  assert.match(v.textContent, /You allowed since: other\.test \(D2\)/);
  assert.match(v.textContent, /3 of at most 200 page fetches used/);
  const rows = v.all('tr').slice(1);
  assert.equal(rows.length, 3);
  assert.match(rows[0].textContent, /refused: only http/);
  assert.match(rows[1].textContent, /led to https:\/\/www\.example\.org\/b/);
  assert.equal(v.all('a').length, 0);
  assert.equal(webView({ web: null }), null);
});

const net = {
  ...w,
  commands: { network: true, max_connections: 2000, max_download_mb: 200, sent: 2, made: 1, refused: 3, failed: 1, bytes_up: 900, bytes_down: 2500000 },
  connections: [
    { at: '2026-12-25T10:00:30Z', agent: 'worker-3', task_id: 'T2', host: 'example.org', port: '443', bytes_up: 900, bytes_down: 2500000, ms: 1500, sent: true },
    { at: '2026-12-25T10:03:00Z', agent: 'worker-3', host: 'evil.test', port: '443', bytes_up: 0, bytes_down: 0, ms: 0, refused: 'evil.test is not one of this session\'s sites', sent: false },
  ],
  connections_truncated: true,
};

test('the connections of commands stand among the fetches, marked, with their limits', () => {
  assert.equal(webText(net), '3 sites, 2 pages read, 1 refused, 1 failed, 1 connection by commands, 3 refused to commands, 1 of commands failed');
  assert.equal(connectionWords(net.connections[0]), 'connected; 2.5 MB down, 900 bytes up, 1.5 s');
  assert.equal(connectionWords(net.connections[1]), "refused: evil.test is not one of this session's sites");
  const v = webView({ web: net });
  assert.match(v.textContent, /Commands may reach these sites too, and nothing else: 2 of at most 2000 connections used, 2\.5 MB of at most 200 MB downloaded, 900 bytes sent/);
  const rows = v.all('tr').slice(1).map((r) => r.textContent);
  assert.equal(rows.length, 5);
  assert.match(rows[0], /evil\.test:443from a commandrefused/);
  assert.match(rows[3], /example\.org:443from a commandconnected/);
  assert.ok(!rows[1].includes('from a command'));
  assert.match(v.textContent, /The newest 2 of 5 connections/);
  assert.equal(v.all('a').length, 0);
});

test('lookups and checks of hosts are rows of their own, with a line for each name', () => {
  const p = {
    ...w, sent: 7,
    names: { max_lookups: 2000, sent: 3, found: 1, missing: 2, refused: 1, failed: 0 }, hosts: { answered: 1, refused: 0, failed: 1, fetches: 4 },
    lookups: [{ at: '2026-12-25T10:05:00Z', agent: 'worker-1', task_id: 'T1', types: ['A', 'TXT'], sent: 3, found: 1, missing: 2, refused: 1, failed: 0, rows: ['a.example.org: A 10.0.0.7 (not a public address)', 'b.example.org: does not exist', 'c.example.org: does not exist', '<b>x</b>: refused: no'] }],
    checks: [{ at: '2026-12-25T10:06:00Z', agent: 'worker-1', answered: 1, refused: 0, failed: 1, fetches: 4, rows: ['www.example.org: https 200', 'x.example.org: does not exist'] }],
    lookups_truncated: true,
  };
  assert.equal(webText(p), '3 sites, 2 pages read, 1 refused, 1 failed, 3 names looked up, 2 hosts checked, 1 name or host refused');
  assert.equal(lookupWords(p.lookups[0]), '1 found, 2 do not exist, 1 refused');
  assert.equal(checkWords(p.checks[0]), '1 answered, 1 did not answer, 4 page fetches used');
  const v = webView({ web: p });
  assert.match(v.textContent, /7 of at most 200 page fetches used \(4 by checks of hosts\), 3 of at most 2000 names looked up/);
  assert.match(v.textContent, /Only the newest lookups and checks are listed/);
  const rows = v.all('tr').slice(1).map((r) => r.textContent);
  assert.equal(rows.length, 5);
  assert.match(rows[0], /2 hosts checkedwww\.example\.org: https 200/);
  assert.match(rows[1], /4 names looked up \(A, TXT\)a\.example\.org: A 10\.0\.0\.7 \(not a public address\)/);
  assert.equal(v.all('b').length, 1 + 1); // the two headings: no markup from a name
  assert.equal(v.all('a').length, 0);
});

test('a session whose commands reach nothing says nothing of them', () => {
  assert.doesNotMatch(webView({ web: w }).textContent, /[Cc]ommand/);
});

const { siteRequest, siteOutcome, siteChange } = await import('../static/js/web.js');
const core = await import('../static/js/core.js');
const ask = { id: 'D3', site: 'crt.sh', why: 'look for host names', evidence: 'https://example.org/a names it, and dns_lookup of www', asked_by: 'worker-2', task: 'T9', entries: [], needed_by: 1, new_since_answer: 0, answers: [], options: ['refuse', 'allow'], status: 'pending', held: false, wait_until: '2026-12-26T10:15:00Z' };

test('a request for a site is three lines, the site first, and then who asked', () => {
  const v = siteRequest(ask);
  const rows = v.kids.map((k) => k.textContent);
  assert.match(rows[0], /^crt\.sh with its subdomains/);
  assert.equal(v.kids[0].all('b')[0].textContent, 'crt.sh');
  assert.equal(rows[1], 'Why: look for host names');
  assert.equal(rows[2], 'Evidence: https://example.org/a names it, and dns_lookup of www');
  assert.equal(rows[3], 'asked by worker-2 for task T9');
  assert.equal(rows.length, 4);
  // An address is marked as a link and is not one.
  assert.equal(v.all('a').length + v.all('img').length, 0);
  assert.equal(v.all('span').filter((s) => /Link \(not opened/.test(s.attrs.title || '')).map((s) => s.textContent).join(), 'https://example.org/a');
  assert.equal(siteRequest({ id: 'D1', question: 'q' }), null);
});

test('a request from before has its one reason', () => {
  const v = siteRequest({ site: 'docs.test', reason: 'the manual is there', asked_by: 'planner' });
  assert.deepEqual(v.kids.map((k) => k.textContent).slice(1), ['Reason: the manual is there', 'asked by planner']);
});

test('what came of a request for a site', () => {
  assert.match(siteOutcome(ask), /the team goes on without it; you can still answer after that/);
  assert.match(siteOutcome({ ...ask, held: true }), /no time limit/);
  assert.match(siteOutcome({ ...ask, status: 'defaulted' }), /You can still answer/);
  const no = { ...ask, status: 'answered', answer: 'refuse', answered_by: 'Andy', note: 'not one of ours' };
  assert.match(siteOutcome(no), /^Refused by Andy at .*, saying: not one of ours$/);
  assert.match(siteOutcome({ ...no, answer: 'allow', late: true, note: '' }), /^Allowed by Andy at .*, after the team had gone on without it$/);
  // Every answer they gave, in turn.
  assert.match(siteOutcome({ ...no, answer: 'allow', note: 'looked again', late: true, answers: [{ answer: 'refuse', by: 'Andy', at: '2026-12-26T10:20:00Z', note: 'not one of ours' }, { answer: 'allow', by: 'Andy', at: '2026-12-26T11:00:00Z', note: 'looked again' }] }),
    /^Refused by Andy at .*, saying: not one of ours; then allowed by Andy at .*, saying: looked again$/);
  assert.equal(siteOutcome({ ...ask, status: 'cancelled', note: 'the goal ended' }), 'Never answered (the goal ended).');
});

test('the person can change any answer, also after the session has ended', () => {
  const d = { session: { id: 'S1' } }, x = { ...ask, status: 'answered', answer: 'refuse', changeable: true };
  const labels = (v) => (v ? v.all('button').map((b) => b.textContent) : null);
  core.S.write = false;
  assert.equal(siteChange(d, x), null);
  core.S.write = true;
  assert.deepEqual(labels(siteChange(d, x)), ['Allow it after all']);
  assert.deepEqual(labels(siteChange(d, { ...x, answer: 'allow' })), ['Withdraw it']);
  assert.equal(siteChange(d, ask), null);
  assert.equal(siteChange(d, { ...x, status: 'defaulted' }), null); // it has its form
  const over = { ...d, ended: true };
  assert.match(siteChange(over, x).textContent, /Allow it after all.*holds for the goals you run in this session from now on/);
  assert.deepEqual(labels(siteChange(over, { ...x, status: 'defaulted' })), ['Refuse it', 'Allow it']);
  assert.deepEqual(labels(siteChange(over, { ...x, status: 'cancelled', answer: '' })), ['Refuse it', 'Allow it']);
  core.S.write = false;
});

test('closed sites are listed, and the person can open one again', () => {
  const shut = { ...w, site_failures: 5, max_site_requests_per_task: 25, closed: [{ host: 'crt.sh', failures: 5, since: '2026-12-26T10:14:00Z', at: '2026-12-26T10:20:00Z', task_id: 'T8' }] };
  const d = { web: shut, session: { id: 'S1' } };
  assert.match(webText(shut), /1 closed for failing$/);
  core.S.write = false;
  let v = webView(d);
  assert.match(v.textContent, /Closed for failing: .*crt\.sh failed 5 times in a row since .*\(task T8\)/);
  assert.match(v.textContent, /closed after 5 failures in a row; a task may make 25 requests to one site/);
  assert.equal(v.all('button').length, 0);
  core.S.write = true;
  v = webView(d);
  assert.equal(v.all('button')[0].textContent, 'Open again');
  core.S.write = false;
});
