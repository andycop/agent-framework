# Data for the tabbed viewer: contract (2026-12-26)

Everything here is added to `GET /api/board/sessions/{id}` unless it says otherwise. No field
the current page reads is changed or removed. Schema 15.

Read this first:

- `null` means "not recorded" (an old session, or the agent did not say). `[]` means "said: none".
  Fall back to your own reading of the text only on `null`.
- All text (headlines, notes, summaries, reasons) was written by agents or websites. Show it as
  text, never as HTML, and never follow a link in it.
- Wake numbers start again at 1 with each follow-on goal. The key of a wake is its `run`; every
  event, report version and round can be joined on that.
- Ids in the lists below are ids in this payload (`tasks`, `findings`, `decisions`, `directions`).

## 1. Headline of a fact

`findings[].headline`: one line, at most 90 characters, plain words. "" on old findings: fall
back to the start of `text`.

## 2. Facts a task used

| Field | Who says it | When | Meaning |
|---|---|---|---|
| `tasks[].uses` | the planner | when it adds the task | the facts the task builds on: why it exists |
| `tasks[].used` | the worker | when it completes the task | the facts it actually relied on, its own left out |

Both are `null` or a list of finding ids that exist. `used` stays `null` until the task ends, and
for a task the runner completed for the worker (`auto_completed`). A string from a fact to a task:
draw the union, and tell them apart if you like. Both `null`: fall back to the ids named in the text.
A fact in a list may have been retracted since (`findings[].retracted`).

## 3. What an answer rests on

- `answer_uses` (beside `answer`): `null` or a list of finding ids, for the answer shown there.
- `session.goals[].answer_uses`: the same for each goal's `answer`.
- `session.goals[].report_uses`: the same for the goal's current `report`.
- `report_versions[].uses`: the same for every version (section 6).

A goal that ended without an answer has a report only: draw the last note from `report_uses`.

## 4. Planner wakes

`wakes`: one per planner run, oldest first, over all goals. `[]` for a session that has not run.

```
{ "goal": 1, "wake": 7, "run": "20261226-101941.1-planner",
  "started": "...", "ended": "",          // "" while it runs
  "end_reason": "completed",              // as run_ended has it; "" while it runs
  "calls": 4,                             // model calls of this run
  "closing": false,                       // true: the closing turn, not a wake; it has no reason
  "reason": "tasks finished",             // as recorded, for people
  "causes": [{"kind": "task_finished", "ids": ["T3", "T5"]}],   // null on old sessions
  "reason_holds": true,                   // false: the record cannot be right (see below)
  "open": 2, "claimed": 1,                // tasks when it woke
  "round": 4,                             // the 1st, 2nd, ... round of this goal, 0: it planned no round
  "round_note": "Round 4: ...",
  "changed": { ... }, "decided": { ... },
  "budget": { ... } }                     // null on old sessions
```

`causes[].kind`, what set the planner off:

| kind | ids | |
|---|---|---|
| `started` | | the goal has just started |
| `idle` | | no task is open or being worked on |
| `task_finished` | tasks | done or failed |
| `fact_posted` | findings | under the wake rule `new_facts` only |
| `decision_answered` | decisions | the person answered in time |
| `decision_answered_late` | decisions | the person answered after the default had applied |
| `decision_timed_out` | decisions | nobody answered in time |
| `site_answer_changed` | decisions | the person gave a website request another answer |
| `direction` | directions | the person wrote to the team |
| `answer_rejected` | | the reviewer sent the answer back |
| `retry` | | the wake before failed |

`ids` is always a list, empty where the table has none. There can be several, and the list can be empty. `reason_holds` is false only where `reason` says "tasks finished" and no task
had ended since the wake before (a fault in the record until this version, see `changed` for what
had happened).

`changed`: what happened since the wake before this one STARTED (since the session started, for the
very first). The first wake of a follow-on goal counts from the last planner run of the goal before, so an answer
given between the two goals is there.
The planner reads the board when it starts, so what lands while it thinks belongs to the next wake.
Worked out from the events, for old sessions too.

```
{ "since": "...",
  "tasks_done": ["T3"], "tasks_failed": ["T5"], "findings": ["F9", "F10"],
  "decisions": [{"id": "D6", "task": "T7", "how": "answered_late", "answer": "allow", "by": "person (viewer)"}],
  "directions": ["P1"],
  "reopened": ["T7"],                        // by an answer, a time-out or a direction of the person
  "renewed": [{"task": "T8", "calls": 24}] } // a fresh share of calls for another attempt
```

`how`: `answered`, `answered_late`, `changed`, `timed_out`.

`decided`: what the planner did in this wake.

```
{ "tasks_added": [{"id": "T9", "calls": 24, "uses": ["F3"], "replaces": ""}],   // calls: 0 when not recorded
  "tasks_dropped": ["T4"], "tasks_invalidated": ["T2"], "findings_retracted": ["F1"],
  "asked": ["D3"],            // questions and website requests to the person
  "reports": [6, 7],          // versions written
  "goal": "",                 // "", "met", "no_answer", or "proposed" (with a reviewer)
  "verdict": "" }             // of the reviewer on that proposal: "", "approved", "rejected"
```

The planner has no way to renew calls or reopen a task. The runner and the person's answers do that,
so those are in `changed`.

`budget`: what the planner was shown at that wake. The web ones are `null` when the session lists no sites.

```
{ "work_total": 300, "work_spent": 120, "work_reserved": 48, "work_free": 132, "in_flight": 2,
  "planner_calls": 31, "max_planner_calls": 200, "wakes": 7, "max_wakes": 40, "tasks": 14, "max_tasks": 60,
  "wall_seconds": 640, "max_wall_seconds": 3600,
  "fetches_left": 150, "max_fetches": 200, "lookups_left": 1900, "max_lookups": 2000 }
```

`rounds[]` gains `n`, the same ordinal as `wakes[].round`. (`rounds[].round` stays the wake number.)

## 5. The wake reason

See `causes` above and the report of this build. Nothing wakes the planner on a timer: a decision that times
out does.

## 6. Report versions

Every version's text has always been kept, for old sessions as well.

- `report_versions` in the payload, oldest first, without the texts:
  `{ "goal": 1, "version": 6, "wake": 7, "run": "...", "closing": false, "at": "...", "chars": 6087, "uses": null }`.
- The texts: `GET /api/board/sessions/{id}/goals/{n}/reports` (there already):
  `{ "session", "goal", "reports": [{ "version", "text", "run", "wake", "closing", "at", "uses" }] }`.

## 7. Progress of a task

`tasks[].progress`, counted by the server over the whole session. `null` for a task carried from another
session (its events are there).

```
{ "pages": {"asked": 9, "read": 7, "refused": 1, "failed": 1, "bytes": 120000},
  "names": {"looked_up": 40, "found": 31, "missing": 8, "refused": 0, "failed": 1},
  "hosts": {"checked": 12, "answered": 10, "refused": 0, "failed": 2},
  "commands": {"run": 7, "ok": 4, "nonzero": 1, "timed_out": 1, "refused": 0, "failed": 1, "ms": 84000},
  "connections": {"made": 37, "refused": 0, "failed": 0, "bytes_up": 100, "bytes_down": 200, "hosts": [
      {"host": "crt.sh", "made": 37, "refused": 0, "failed": 0, "bytes_up": 100, "bytes_down": 200, "ms": 412000,
       "statuses": {"200": 2}, "status_unknown": 35} ]},
  "sites": [{"site": "crt.sh", "pages": 4, "names": 0, "hosts": 1, "connections": 37, "refused": 0, "failed": 1}],
  "findings": 3,
  "decisions": [{"id": "D6", "status": "answered", "answer": "allow", "raised": true}],
  "claims": 2, "handovers": 1, "workers": ["worker-3", "worker-1"],
  "waited_ms": 61000, "waiting_since": "" }
```

- `pages.asked` = `read` + `refused` + `failed`. `read` is any answer of the site, a 404 included.
- `names` and `hosts` count names and hosts, not calls.
- `commands.run` is all of the others together. `failed`: the box could not run it.
- `connections`: made by programs inside commands. `made` says a connection was made, not that the site
  answered well. The reply code is known for plain http only (`statuses`, from this version on); every https
  connection, and every older one, is in `status_unknown`. Do not read success into it.
- `sites`: by the site the session lists or the person allowed, else by host. `names` counts names under a listed site only, and
  a host that failed is in `failed` only for sessions from the last builds (older ones did not record which one it was;
  `hosts.failed` has the number).
- `decisions[].raised`: this task raised it. false: it added its need to another task's request.
- `claims`: how often a worker took it. `handovers`: how often that was another worker than before.
- `waited_ms`: time it was paused for an answer, up to now if it still is; `waiting_since` is "" when it is not.
- `progress_cut` (top level, bool): the session has too many events to count them all, and the oldest are missing.

`web.connections[]` gains `status` (absent when not known).

## 8. Decisions under tasks

Confirmed, no change: `decisions[].task` is the task that raised it ("" for the planner or the reviewer), and
`decisions[].entries[].task` are the other tasks that need the same site, with `why`, `evidence`, `at` and
`new`. The entries of old sessions are `[]`.

## 9. Events

Each of `events[]` keeps `seq`, `at`, `run`, `agent`, `type`, `data` and gains:

- `task`: the task it is about, or the task of the run it came from; "" when there is none.
- `summary`: one short line for people, without the agent's name (you have `agent`). Never "".

`type` is the stable kind.

The payload holds the newest 5000 (`events_truncated` says there are more). For the rest:

`GET /api/board/sessions/{id}/events?after=SEQ&before=SEQ&limit=N&type=a,b`

`{ "events": [...], "more": true }`, oldest first, same shape. All parameters are optional: `after` gives the
first `limit` past it (use the last `seq` you have as the cursor), `before` or neither the newest `limit`. `limit` is
1 to 5000, by default 1000. `more` says there are others on that side. 400 for a bad parameter, 404 for no such session.
Heartbeats of the runner are never listed. A page may hold fewer than `limit` when the events are large: go by `more`.
