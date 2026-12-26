// Tests for serve/static/js/modelpick.js, the endpoint and model choices.
// Run with: node --test serve/jstest/
import { test } from 'node:test';
import assert from 'node:assert/strict';
import * as M from '../static/js/modelpick.js';

const eps = {
  default_endpoint: 'default', default_model: 'chat-b-2',
  endpoints: [
    { name: 'default', base_url: 'http://gw/v1', default: true, key_set: true, source: 'endpoint', models: [
      { id: 'chat-a-1', kind: 'chat', alias: false }, { id: 'chat-b-2', kind: 'chat', alias: false },
      { id: 'summarisation', kind: 'chat', alias: true }, { id: 'embed-3', kind: 'embedding', alias: false },
    ] },
    { name: 'other', base_url: 'https://o/v1', key_set: false, key_problem: 'AF_KEY_O is not set', source: 'hand-written', problem: 'could not list: 500', models: [
      { id: 'image-gen', kind: 'image', alias: true },
    ] },
    { name: 'bare', base_url: 'http://b/v1', key_set: false, source: 'none', problem: 'could not list: refused', models: [] },
  ],
};

test('groups and labels follow the server tags, and nothing is dropped', () => {
  const g = M.modelGroups(eps.endpoints[0]);
  assert.deepEqual(g.chat.map((m) => m.id), ['chat-a-1', 'chat-b-2']);
  assert.deepEqual(g.alias.map((m) => m.id), ['summarisation']);
  assert.deepEqual(g.other.map((m) => m.id), ['embed-3']);
  assert.match(g.other[0].label, /probably embeddings, not chat/);
  assert.match(g.alias[0].label, /may be an alias/);
  assert.deepEqual(M.modelIds(eps.endpoints[0]), ['chat-a-1', 'chat-b-2', 'summarisation', 'embed-3']);
  assert.match(M.modelGroups(eps.endpoints[1]).other[0].label, /image generation/);
});

test('the preselected model', () => {
  const [d, o, b] = eps.endpoints;
  assert.equal(M.preferredModel(eps, d, ''), 'chat-b-2'); // the default model
  assert.equal(M.preferredModel(eps, d, 'embed-3'), 'embed-3'); // a wanted model is kept, whatever its kind
  assert.equal(M.preferredModel(eps, d, 'gone'), 'chat-b-2');
  assert.equal(M.preferredModel(eps, o, ''), 'image-gen'); // no chat model: the first one
  assert.equal(M.preferredModel(eps, b, ''), '');
  assert.equal(M.preferredModel({ ...eps, default_model: 'missing' }, d, ''), 'chat-a-1');
});

test('labels and notes say where the list comes from and what is missing', () => {
  const [d, o, b] = eps.endpoints;
  assert.equal(M.endpointLabel(d), 'default (http://gw/v1)');
  assert.equal(M.endpointLabel(o), 'other (https://o/v1, key missing)');
  assert.equal(M.endpointLabel(b), 'bare (http://b/v1, no key)');
  assert.match(M.listNote(d), /listed by the endpoint/);
  assert.match(M.listNote(o), /written by hand/);
  assert.match(M.listNote(o), /AF_KEY_O is not set/);
  assert.match(M.listNote(b), /Not listed/);
  assert.equal(M.endpointByName(eps, 'other'), o);
  assert.equal(M.endpointByName(eps, 'nope'), null);
  assert.equal(M.endpointByName(null, 'x'), null);
});

test('pairs toggle and count', () => {
  let p = [];
  p = M.togglePair(p, { endpoint: 'default', model: 'a' }, true);
  p = M.togglePair(p, { endpoint: 'other', model: 'a' }, true);
  p = M.togglePair(p, { endpoint: 'default', model: 'a' }, true); // no repeat
  assert.equal(p.length, 2);
  p = M.togglePair(p, { endpoint: 'default', model: 'a' }, false);
  assert.deepEqual(p, [{ endpoint: 'other', model: 'a' }]);
  assert.equal(M.pairLabel(p[0]), 'a on other');

  assert.equal(M.forkRunCount({}), 1);
  assert.equal(M.forkRunCount({ pairs: [{}, {}, {}], policies: ['a', 'b'], repeats: 2, control: true }), 3 * 2 * 2 + 2);
  assert.equal(M.forkRunCount({ models: ['a', 'b'], base_urls: ['x', 'y'], temperatures: [0] }), 4);
  assert.equal(M.forkRunCount({ pairs: [], models: ['a', 'b'] }), 2);
});

test('a command line naming endpoints needs their variables', () => {
  assert.equal(M.pairsNeedNames(['-from=x', '-pairs=default=m1,default=m2']), false);
  assert.equal(M.pairsNeedNames(['-pairs=default=m1,other=m2']), true);
  assert.equal(M.pairsNeedNames(['-pairs=http://h:1/v1=m']), false);
  assert.equal(M.pairsNeedNames(['-model=a']), false);
});
