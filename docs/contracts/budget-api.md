# Work budget and task shares: contract (2026-12-25)

For the viewer and window.af. Schema version 12 (columns `calls`,
`calls_allocated`, `calls_used`, `scope` on `tasks`).

## Meaning

`limits.max_model_calls` counts **work calls**: the model calls of the workers
and the reviewer, for one goal. The planner's own calls (its wakes and the
closing turn) are not counted. The settings key and the outcome
`limit_model_calls` keep their names. A session stored before this reads the
same number as its work calls; its tasks have no share (0) and ran, or run, with
the worker's own `max_turns`.

## `GET /api/board/sessions/{id}`

Top level, for the session's current goal; null when the session's
configuration cannot be read:

```
"work_budget": {
  "goal": 1, "total": 300, "spent": 41, "reserved": 20, "free": 239,
  "planner_calls": 12,   // the planner's wakes, not part of the budget
  "closing_calls": 0     // the closing turn, not part of the budget
}
```

`reserved` is what is set aside for tasks in flight and not used yet (0 once the
session has ended). `free = total - spent - reserved`, never below 0.

Each task gains:

```
"calls_allocated": 20,  // its share, over all attempts; 0: none recorded
"calls_used": 7,        // calls its workers have made, live while one runs
"scope": "logs"         // folder or file it is confined to, "" for none
```

`calls` of a session in `GET /api/board/sessions`, and of an agent in `now`,
still count every call of those runs, the planner's included.

## Events

- `task_added` (and a replacement's) also carries `calls`, and `scope` when set.
- `task_calls_renewed` (runner): `task_id, calls` (the fresh share), `allocated`
  (over all attempts), `used` (by the earlier ones).
- `run_started` and `run_ended` of a worker carry `allocated`; `run_started`
  carries `scope` when the task has one. The run's config has `task_scope`, and
  its `root` is the folder its tools were rooted at.
- `report_updated` and a report version written by the closing turn have the
  wake after the last one (wakes + 1) as `wake`.

## Reservation

A session holds, until it ends, the most calls it can make: `limits.max_model_calls
+ limits.max_planner_calls + limits.closing_calls`, each a hard limit in the
runner. Defaults: 300 + 60 + 6 = 366. Tokens are those calls times the context
window of the role that makes them (the 200,000 ceiling when unknown), and
dollars those tokens at the input price of the role's model, plus its calls times
its output cap (4096 when not set) at the output price. A chat holds only its own
calls: the drafts it makes hold theirs when run.

A board session's role windows count here because the runner refuses a larger call.
A run, a fork or a chat has no such gate, so its window setting lowers nothing: it
reserves the model's known window (model facts), else the 200,000 ceiling or a
larger window it asks for.

## Settlement

A job is charged by its records, and the rest of its reservation comes back. The
budget trusts those records: it is an estimate for honest jobs, and the cap on the
gateway's key is the firm limit.

- no call recorded at all, also for a draft its job never ran: the whole
  reservation comes back;
- otherwise a run without a call, a call without usage (a policy's own calls included), and a
  call counted against a task but not recorded: the most such a call can take. A
  main call without usage is charged its own input estimate when it has one, and the
  most output;
- each call at the dearest input and output price among the models reserved for its
  role, whatever model it names.

A session settles when it has ended and its runner's process has gone. Until then it
also counts as running.

A draft runs only with the settings its reservation was worked out from: while it is
being started, `PUT .../settings` and `DELETE` answer 409 `busy`.

| | calls | input tokens | times it fits in one server's call and token budgets |
|---|---|---|---|
| default session, windows unknown | 366 | 73.2M | 2 |
| default session, 32k windows | 366 | 12.0M | 8 (3 may run at once) |
| chat message, window unknown | 23 | 4.6M | |

| default session, dollars | windows unknown | 32k windows |
|---|---|---|
| planner 4 in / 20 out, others 0.10 / 0.50 | $64.82, 1 fits in $100 | $15.65, 6 fit |
| no price set on the endpoint (10 / 50) | $806.96, over $100 | $194.89, over $100 |
| all priced 0 | $0 | $0 |

## Prices

Two model facts per endpoint (Server settings, setup mode): `input_price_per_mtok` and
`output_price_per_mtok`, US dollars per million tokens, 0 to 10000, decimals
allowed, both or neither. 0 is free. A model with no price counts at the highest
prices set on its endpoint; with none set there, at 10 in and 50 out. A model has
one price: where the provider charges more for long prompts, set the higher one.
Jobs are not given prices.

## The server's budget in dollars

`budget_usd` in the settings (setup mode, 0 to 1000000, default 100). It counts
from the start of the af serve process: a restart starts the count again.
`GET /api/settings` has `budget` (below) and `saved_budget_usd`; `PUT
/api/settings` takes `budget_usd`. An agent (`X-AF-Actor: agent`) that changes
the budget or a price gets 403 `person_only`.

The budget only advises, and so do the server's counts of model calls (3000) and
input tokens (200 million): no start is refused for them. The firm limit on money is
the cap on the gateway's key. The accounting is as above: reserved at the start,
settled at the end. Starts are still refused (429, `code: "limit"`) for the starts in
an hour, the starts in all and the board sessions running.

The previews and answers of a start carry `reserve_usd`, `advisory` (below), and
`price_note` ("priced at the fallback rate: no price set for MODEL") when a model has
no price; the note is also in the run's config and in the session's event
`price_note`. `GET /api/budget` answers `{ "budget": {...} }`, and `limits` (in
`GET /api/launch/changes`, the previews, and with a refusal by a limit) has it too:

```
"budget": { "budget_usd": 100, "reserved_usd": 113.55, "spent_usd": 0,
  "left_usd": 0, "over_usd": 13.55, "resets": "..." }
```

Nothing that is left is ever below 0: `left_usd`, `calls_left` and `input_tokens_left`
stop at 0, and `over_usd`, `calls_over` and `input_tokens_over` (the last two in
`limits` only when above 0) say how far past it the reserved and the spent go.

### Advisory

What a start may take at most, beside what is left without it. It is in the previews
(`/api/launch/preview/run`, `.../fork`), in the 202 answer of every start (run, fork,
chat, board session; not a dry run), and in `GET` and `PUT
/api/board/sessions/{id}/settings` for a draft or a session with a goal ready to run.
There it is null when there is nothing to run or the settings would be refused;
`no_estimate` then says why Run would refuse them, and `no_estimate_field` which setting
is at fault (both left out otherwise, and for an agent).

A role whose model is empty runs on its endpoint's default model, never on another
role's, and the reservation, the parts below and the form's default all count it at that
model. `models_by_endpoint` in the settings has each endpoint's default; only the
default endpoint can have one. A role that would run with neither is refused by Run, and by
a change of its model or of the endpoint: 400 `{error, field}`, "no model is set for the planner, and this
server has no default model: choose one in Session settings, Size and cost", with the first
such role's model as `field`. The reviewer's may be missing while `review` is off.

```
"advisory": {
  "over": true,               // more than is left of the dollars, calls or tokens
  "text": "Worst case about $210.43; $100.00 left of ...",   // all of it in words
  "estimate_usd": 210.43, "budget_usd": 100, "left_usd": 100, "over_usd": 110.43,
  "estimate_calls": 366, "calls_left": 3000, "calls_over": 0,
  "estimate_input_tokens": 73200000, "input_tokens_left": 200000000, "input_tokens_over": 0,
  "unpriced": [ { "model": "typo-modle", "endpoint": "", "roles": ["planner"],
    "input_price_per_mtok": 10, "output_price_per_mtok": 50, "input_tokens_per_call": 200000 } ],
  "parts": [
    { "part": "planner", "label": "Planner", "note": "60 planner calls and 6 closing calls", "calls": 66,
      "roles": ["planner"], "priced_roles": ["planner"], "model": "typo-modle", "endpoint": "", "unpriced": true,
      "input_price_per_mtok": 10, "output_price_per_mtok": 50,
      "input_tokens_per_call": 200000, "output_tokens_per_call": 4096,
      "per_call_usd": 2.2048, "estimate_usd": 145.5168 },
    { "part": "work", "label": "Work", "calls": 300, "roles": ["worker", "reviewer"], "priced_roles": ["reviewer"], ... } ]
}
```

`over_usd` is how far past the budget this start would take it, so it includes what
was over already. `unpriced` ([] for none) are the models with no price, the prices
they are counted at and the most one call is counted to send. `endpoint` "" is the
default one; `roles` is [] for a run, a fork or a chat.

`parts` is what the estimate is made of, from the same shares, so `calls` and
`estimate_usd` of the parts add up to `estimate_calls` and `estimate_usd`. A session has
`planner` (its calls and the closing turn's) and `work` (the workers' and the
reviewer's); a run, a fork or a chat has one part, `calls`, with no roles. Every call of a
part is counted as the dearest that may be made there: `model` with its prices and the
most it can send and ask for, `per_call_usd` each. `priced_roles` are the roles that model
belongs to. For `work` it is the dearer of the worker's and the reviewer's. With `review`
off no reviewer runs, so `roles` is the worker alone and the reviewer's model, window and
output limit do not count. `note` says in words what the calls are made up of.

What it is worked out from is the settings group `cost` ("Size and cost") of `GET
/api/board/sessions/{id}/settings`: `endpoint`, `planner.model`, `worker.model`,
`reviewer.model`, `review`, `limits.max_model_calls`, `limits.max_planner_calls`,
`limits.max_planner_wakes` (when wakes times the planner's turns is less than its
calls), `limits.closing_calls`, and each role's `context_window` and `max_tokens`. No
setting in another group changes it. The groups marked `advanced` are drawn under
Advanced; `note` of a group, when it has one, says what the group is for.

When the settings file cannot be read no budget, price or endpoint is known: `budget_usd`
and `left_usd` are 0, there is no `advisory`, and a start gets 503,
`code: "settings"`. A file that is not there still means
the defaults.

### What an agent is shown

A caller that says it is an agent (`X-AF-Actor: agent`; window.af sends it with
every request) gets none of this. Its start past the budget goes ahead and does not
say so, `GET /api/budget` is 403 `person_only`, and these fields are left out
of the previews and answers of a start, `GET /api/launch/changes`,
`GET /api/launch/job` and `GET` and `PUT /api/settings`:
`budget`, `budget_usd`, `saved_budget_usd`, `reserve_usd`, `reserved_usd`,
`price_note`, `advisory` (null in a session's settings). `calls_over` and
`input_tokens_over` are left out of its `limits`. `price_note` is also
left out of the runs, sessions and groups, with a run's config key and a session's
event of that name. It still sees the
calls, tokens and starts that are left, and a run's own estimated cost.

No job channel method reaches the budget, and no prompt, wake, tool or tool result
mentions it.

## Estimated cost

Runs (`/api/runs`, `/api/runs/{id}`, groups) and sessions
(`/api/board/sessions`, `.../{id}`) gain, from the recorded tokens and the prices
now set:

```
"estimated_cost_usd": 3.12,         // null when a model has no price
"cost_at_fallback_rate": false,
"cost_usd_at_fallback_rate": 12.4,  // only when true
"price_note": "..."                 // only when true
```
