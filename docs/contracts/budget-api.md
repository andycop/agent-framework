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

| | calls | input tokens | fit in one server's call and token budgets |
|---|---|---|---|
| default session, windows unknown | 366 | 73.2M | 2 |
| default session, 32k windows | 366 | 12.0M | 8 (3 may run at once) |
| chat message, window unknown | 23 | 4.6M | |

| default session, dollars | windows unknown | 32k windows |
|---|---|---|
| planner 4 in / 20 out, others 0.10 / 0.50 | $64.82, 1 fits in $100 | $15.65, 6 fit |
| no price set on the endpoint (10 / 50) | $806.96, refused | $194.89, refused |
| all priced 0 | $0 | $0 |

## Prices

Two model facts per endpoint (Settings, setup mode): `input_price_per_mtok` and
`output_price_per_mtok`, US dollars per million tokens, 0 to 10000, decimals
allowed, both or neither. 0 is free. A model with no price counts at the highest
prices set on its endpoint; with none set there, at 10 in and 50 out. A model has
one price: where the provider charges more for long prompts, set the higher one.
Jobs are not given prices.

## The server's budget in dollars

`budget_usd` in the settings (setup mode, 0 to 1000000, default 100). It counts
from the start of the af serve process: a restart sets it back and forgets the
extensions. `GET /api/settings` has `budget` (below) and `saved_budget_usd`; `PUT
/api/settings` takes `budget_usd`. An agent (`X-AF-Actor: agent`) that changes
the budget or a price gets 403 `person_only`.

The previews and answers of a start carry `reserve_usd`, and `price_note` ("priced
at the fallback rate: no price set for MODEL") when a model has no price; the note
is also in the run's config and in the session's event `price_note`. `limits` (in
`GET /api/launch/changes`, the previews, and with a refusal by a limit) has:

```
"budget": { "budget_usd": 100, "extended_usd": 20, "extensions": 1,
  "next_extension_usd": 4, "total_usd": 120, "reserved_usd": 64.8,
  "spent_usd": 3.1, "left_usd": 52.1, "resets": "..." }
```

A start that does not fit: 429, `code: "budget_reached"`, the figures in the
message, `next_extension_usd` and `request` (below).

When the settings file cannot be read there is no budget: `total_usd` and `left_usd`
are 0 and a start gets 503, `code: "settings"`. A file that is not there still means
the defaults.

### What an agent is shown

A caller that says it is an agent (`X-AF-Actor: agent`; window.af sends it with
every request) gets none of this. Its refusal is 429 `code: "limit"` in words that
name no money, `GET /api/budget` is 403 `person_only`, and these fields are left out
of the previews and answers of a start, `GET /api/launch/changes`,
`GET /api/launch/job`, `GET /api/board/waiting` and `GET` and `PUT /api/settings`:
`budget`, `budget_usd`, `saved_budget_usd`, `budget_requests`, `reserve_usd`,
`reserved_usd`, `price_note`, `request`, `next_extension_usd`. `price_note` is also
left out of the runs, sessions and groups, with a run's config key and a session's
event of that name. It still sees the
calls, tokens and starts that are left, and a run's own estimated cost.

### Extensions

A refused start leaves a pending request. The first step is 20% of the budget,
each next one 20% of the last (100: 20, 4, 0.80). Each needs its own approval. One
step is added at a time, also when it does not cover the start. The call and token
budgets grow by the same share. Approving starts nothing: the person runs it
again. Refusing changes nothing. A request lapses when there is room again or the
same start is asked again.

- `GET /api/budget`: `{ "budget": {...}, "requests": [ {
  "id": "B1", "at", "by": "person" | "agent NAME", "kind": "run|fork|chat|board",
  "for": "the task, message or session", "session", "needs_usd", "short_usd",
  "extension_usd", "covers": false, "text", "price_note",
  "state": "pending|approved|refused|lapsed", "answered" } ] }`
- `POST /api/budget/requests/{id}` with `{"approve": true|false}`: the same answer
  as GET. 403 `person_only` to an agent, 404 `not_found`, 409 `answered` or
  `no_extension`. Write mode only.
- `GET /api/board/waiting` gains `budget_requests`, the pending ones. They are not
  counted in `total`; the page adds them to its title and mode bar.

Requests, approvals and refusals are lines in the server's audit log. No job
channel method reaches the budget, and no prompt, wake, tool or tool result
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
