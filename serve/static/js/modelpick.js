// Endpoint and model choices for the write-mode forms (New run, fork, chat).
// The server lists each endpoint's models (GET /api/endpoints) by asking
// the endpoint itself with its own key; the page never sees a key. This
// module is the pure part: grouping and wording, no page access, so it can
// be tested on its own (serve/jstest/modelpick.test.mjs).
//
// Kinds and aliases are the server's guess from the model's name only. They
// sort and label the choices and never block one: every model stays
// selectable, and "Not listed" lets the person type any name.

// NOT_LISTED is the value of the "type a name" choice in a model list.
export const NOT_LISTED = '\u0001not-listed';

const KIND_WORDS = {
  embedding: 'embeddings', image: 'image generation', audio: 'audio', rerank: 'reranking', moderation: 'moderation',
};

// endpointByName finds an endpoint in a /api/endpoints answer.
export function endpointByName(eps, name) {
  return ((eps && eps.endpoints) || []).find((e) => e.name === name) || null;
}

// endpointLabel is the text of an endpoint's option.
export function endpointLabel(ep) {
  const bits = [ep.base_url];
  if (ep.key_problem) bits.push('key missing');
  else if (!ep.key_set) bits.push('no key');
  return `${ep.name} (${bits.join(', ')})`;
}

// modelGroups sorts an endpoint's models into chat models, likely aliases
// and likely non-chat models, each with the label its option shows.
export function modelGroups(ep) {
  const groups = { chat: [], alias: [], other: [] };
  for (const m of (ep && ep.models) || []) {
    if (m.kind && m.kind !== 'chat') groups.other.push({ id: m.id, label: `${m.id} (probably ${KIND_WORDS[m.kind] || m.kind}, not chat)` });
    else if (m.alias) groups.alias.push({ id: m.id, label: `${m.id} (may be an alias)` });
    else groups.chat.push({ id: m.id, label: m.id });
  }
  return groups;
}

// modelIds lists an endpoint's model names, chat models first.
export function modelIds(ep) {
  const g = modelGroups(ep);
  return [...g.chat, ...g.alias, ...g.other].map((m) => m.id);
}

// preferredModel is the model a form preselects on an endpoint: the wanted
// one when listed, else the server's default model on the default endpoint
// when listed, else the first chat model, else the first model; "" when
// the endpoint lists none.
export function preferredModel(eps, ep, wanted) {
  const ids = modelIds(ep);
  if (wanted && ids.includes(wanted)) return wanted;
  if (ep && ep.default && eps && eps.default_model && ids.includes(eps.default_model)) return eps.default_model;
  const g = modelGroups(ep);
  if (g.chat.length) return g.chat[0].id;
  return ids[0] || '';
}

// listNote says where an endpoint's models come from, in plain words.
export function listNote(ep) {
  if (!ep) return 'Choose an endpoint first.';
  const key = ep.key_problem ? ` Its key is missing: ${ep.key_problem}.` : '';
  switch (ep.source) {
    case 'endpoint': return `Models as listed by the endpoint itself.${key}`;
    case 'hand-written': return `${ep.problem || 'The endpoint did not list its models'}. Showing the models written by hand in Server settings.${key}`;
    default: return `${ep.problem || 'No models are known for this endpoint'}. Choose "Not listed" and type a model name.${key}`;
  }
}

// pairKey and pairLabel identify and show one endpoint-and-model pair.
export const pairKey = (p) => `${p.endpoint}\u0000${p.model}`;
export const pairLabel = (p) => `${p.model} on ${p.endpoint}`;

// togglePair adds a pair to a list, or removes it when already there.
export function togglePair(pairs, p, on) {
  const k = pairKey(p);
  const rest = pairs.filter((x) => pairKey(x) !== k);
  return on ? [...rest, p] : rest;
}

// forkRunCount is the number of runs af fork plans for a fork request: the
// cross product of the axis lists (an empty list counts once; pairs
// replace models times endpoints) times repeats, plus repeats more for the
// control.
export function forkRunCount(q) {
  const n1 = (a) => Math.max(1, (a || []).length);
  const reps = Math.max(1, q.repeats || 1);
  const combos = (q.pairs || []).length ? q.pairs.length : n1(q.models) * n1(q.base_urls);
  return n1(q.policies) * combos * n1(q.temperatures) * n1(q.target_tokens) * n1(q.context_windows) * reps + (q.control ? reps : 0);
}

// pairsNeedNames reports whether af fork arguments name an endpoint other
// than the default in -pairs, which a terminal can run only with that
// endpoint's AF_ENDPOINT_<n>_ variables set.
export function pairsNeedNames(args) {
  const a = (args || []).find((x) => x.startsWith('-pairs='));
  if (!a) return false;
  return a.slice(7).split(',').some((p) => {
    const name = p.split('=')[0];
    return name !== 'default' && !name.includes('://');
  });
}
