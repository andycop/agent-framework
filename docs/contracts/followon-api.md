# Follow-on goals: API contract (track D, 2026-12-24)

Status: contract for the viewer (trackC) and window.af (trackE) to build
against. Track D is building it now. Names here are final unless this file
says otherwise; changes will be announced by message and recorded at the
bottom.

## Model

- A session holds an ordered list of goals, numbered from 1. Goal 1 is the
  goal the session was created with (`session.goal`, unchanged). Sessions
  from before this change read as having one goal (schema v9 adds the
  goals; the upgrade fills goal 1 from the session).
- One goal runs at a time, in order. Board, tasks and findings carry over
  from goal to goal; task ids (T1, T2, ...) and finding ids (F1, ...) keep
  counting up and are never reused. Each task records the goal it was
  added under.
- Each goal has its own outcome and answer. Starting goal 2 never changes
  goal 1's outcome or answer.
- `session.ended`, `session.outcome` and `session.state` describe the
  session as it stands now, that is its latest goal: when goal 2 starts,
  the session is open again (ended "" and outcome ""), and when goal 2
  ends they carry goal 2's end. Goal 1's end stays in `goals[0]`.
- A follow-on goal never starts by itself. Added to an ended session it is
  `ready`; added while a goal runs (or is parked) it is `waiting`, and
  becomes `ready` when that goal ends. Only Run starts it (the person, or
  an agent with --agent-may-start), through the existing run route.
- Each goal gets a fresh allowance of the session's limits: model calls,
  wall time, reviewer rejections, planner wakes. The settings themselves
  stay as the session has them (not editable between goals in this
  version).
- Success criteria set on the session apply to goal 1 only; follow-on
  goals have none (the reviewer, if the session has one, checks the answer
  against the follow-on goal itself).
- Caps: at most 10 goals per session (goal 1 included), and at most 3 not
  yet run (ready or waiting) at once. Drafts take no follow-on goals (run
  the draft first; change a draft's own goal in its settings).

## Session payload

Every place a session is returned (`GET /api/board/sessions` items, `GET
/api/board/sessions/{id}` `.session`, the settings payload's `state`)
keeps its fields and gains:

```
"state": "draft" | "starting" | "running" | "parked" | "ended" | "ready" | "deleted",
"goal_n": 2,               // the goal running now, or the last one that ran (0 for a draft)
"goals_ready": 1,          // goals ready to run now (0 unless state is "ready")
"goals": [ goal, ... ]     // in order; detail and list payloads
```

State names:

- `ended`: the latest goal ended and no goal is ready. As before.
- `ready`: the latest goal ended (`ended` and `outcome` are set, as for
  `ended`) and at least one follow-on goal is ready to run. NEW. A client
  that does not know `ready` should treat it as `ended`; `outcome` and
  `ended` are filled exactly as for an ended session.
- `starting`: Run was pressed (a draft, or the next goal) and its runner
  has not started yet. Now also used between a follow-on goal's Run and
  its runner starting.
- `running`, `parked`, `draft`, `deleted`: unchanged.

The list item (`GET /api/board/sessions`) carries `goals` with the same
fields but `answer` clipped to 300 characters.

## Goal object

```
{
  "n": 2,
  "text": "Now list every place the physics engine is configured",
  "state": "done" | "running" | "parked" | "starting" | "ready" | "waiting",
  "outcome": "",            // as session outcomes: goal_met, no_answer, not_approved, limit_*, no_progress, error, cancelled; "" until done
  "detail": "",             // why it ended, in words ("" until done)
  "answer": "",             // the goal's final answer ("" unless outcome is goal_met or no_answer)
  "last_proposed": "",      // the planner's last proposed answer for this goal, whatever the outcome
                            // (for not_approved: what the reviewer last rejected); clipped to 300 in the list
  "last_rejection": "",     // the reviewer's last reason for rejecting this goal's answer ("" if never rejected),
                            // whatever the outcome; clipped to 300 in the list
  "added_by": "person (viewer)" | "chat agent, on the person's behalf" | "cli" | ...,
  "person_said": "",        // when added by the chat agent: the person's words it quoted
  "added_at": "2026-12-24T10:00:00Z",
  "started_at": "",         // "" until run
  "ended_at": "",           // "" until done
  "tasks": 4                // tasks added under this goal
}
```

Goal states: `done` (ended, any outcome), `running`, `parked` (the
running goal waits for the person), `starting` (Run pressed, runner not
started), `ready` (can be run now: the session's latest goal has ended),
`waiting` (added while a goal runs; ready when it ends). Goal 1 of a draft
is `ready` while the session is a draft.

## Routes

All writes are write-mode routes with the usual Origin and token checks,
and go through af subprocesses as the other board writes do.

### Add a follow-on goal

```
POST /api/board/sessions/{id}/goals
{ "text": "the goal", "person_said": "optional: the person's words (agents)" }
```

- 201 `{ "session": "S...", "goal": <goal object> }`
- 400 `{ "error", "field": "text" }`: empty, or over 4000 characters.
- 404 no such session.
- 409 `{ "error", "code": "draft" }`: the session is a draft.
- 409 `{ "error", "code": "goal_cap" }`: 10 goals already, or 3 not yet
  run; the message says which.
- 403 `{ "code": "locked" }` as other writes when the server refuses
  writes.
- An in-page agent (X-AF-Actor: agent) must send `person_said`; it is
  recorded with the goal and `added_by` says "agent NAME, on the person's
  behalf". Adding never starts anything, so it needs no
  --agent-may-start.

### Delete a goal not yet run

```
DELETE /api/board/sessions/{id}/goals/{n}
```

- 200 `{ "session": "S...", "deleted": n }`
- 404 no such session or goal.
- 409 `{ "error", "code": "goal_started" }`: the goal has run or is
  running (only ready or waiting goals can be deleted). Goal 1 can never be
  deleted this way (delete the draft instead).
- Later goals keep their numbers (numbers are not reused; a gap stays).

### Run the next goal

```
POST /api/board/sessions/{id}/run
```

Unchanged for drafts. For a session in state `ready` it starts the next
ready goal (the lowest-numbered) as `af board run ID --detach`: the same
start as a draft run (in-page agent rule: 403 `locked` without
--agent-may-start; limits: 429; launcher reservation, job sandbox and
the session's folder as for a draft).

- 202 as a draft run, with `"goal": n` added.
- 409 `{ "error", "code": "not_ready" }`: the session is running or
  parked (its current goal has not ended), or it has ended with no goal
  ready. (A draft that is not a draft any more keeps its existing 409.)

### Read

No new read routes. Goals come in the session payloads above. Events for
Inspect, in the session's `events` (type, data):

- `goal_added` `{ "goal": n, "text", "by", "person_said"? }`
- `goal_deleted` `{ "goal": n, "by" }`
- `goal_started` `{ "goal": n, "text", "by" }` (goal 1 has none: its
  start is `session_started`)
- `goal_ended` `{ "goal": n, "outcome", "detail" }` (written just
  before `session_ended` at the end of every goal, goal 1 included)
- Tasks in the detail payload gain `"goal": n`.

## CLI (for reference)

- `af board goal SESSION "text" [--by WHO] [--person-said TEXT]` adds a goal.
- `af board goal SESSION --delete N [--by WHO]` deletes a goal not yet run.
- `af board show SESSION` (status) lists the goals.
- `af board run SESSION [--detach]` runs a draft, or the next ready goal.

## Chat agent

A tool `add_goal { session_id, goal, person_said }` (person_said required)
queues a follow-on goal, recorded as "chat agent, on the person's behalf".
It never runs it; the person runs it from the viewer.

## Changes to this contract

Built 2026-12-24. Differences from the first version above, and details
it left open:

1. `goal_ended` is written at the end of every goal, goal 1 included,
   just before `session_ended` (settled with the lead 2026-12-24 for
   uniform boundaries in Inspect). Goal 1 still has no `goal_started`: its
   start is `session_started`.
2. How a follow-on goal starts: `af board run ID` (the job the run route
   launches) marks the goal started (`goal_started`, the session reopens)
   and then launches its runner, as it marks a draft run before launching.
   So right after the 202 the session may still read `ready` for a moment,
   then `starting` until the runner takes it (its `session_started`), then
   `running`. A second Run in that moment cannot start a second runner:
   the job finds the goal already started and fails.
3. `started_by_runner` in the detail payload now means a runner took on
   the current goal (false while a follow-on goal is `starting`).
4. Rounds in the detail payload gain `"goal": n`; round numbers restart
   with each goal (they are its planner's wakes).
5. `added_by` values: "person (viewer)" from the page, "agent NAME, on the
   person's behalf (viewer)" from an in-page agent, "chat agent, on the
   person's behalf (chat run R)" from the chat tool, "person (af board
   goal)" or the --by value from the CLI. `goal_started.by` is "person
   (viewer)" or "agent NAME, on the person's behalf (viewer)" from the run
   route.
6. POST and DELETE on goals may also answer 409 `{ "code": "busy" }` while
   another write to the same session is in flight (the same gate as
   answers and directions).
7. Tasks of earlier goals still open, claimed or waiting when the next goal
   starts are dropped, with the reason "dropped: the goal it was added for
   has ended and goal N started".
8. `goal_n` is 0 for a draft; goal 1 of a draft reads `ready` in `goals`.
9. Goal states the server sends: `done`, `running`, `parked`, `starting`,
   `ready`, `waiting`. The store itself knows four (done, running, ready,
   waiting); the API turns the running goal into `parked` or `starting`
   when the session is parked or waiting for its runner, and goal 1 of a
   draft into `ready`.
10. Each goal carries `last_proposed` (see the goal object), in the detail
    and the list, so a not-approved goal's last answer does not depend on
    the event window (`events_truncated`).
11. Adding or deleting a goal changes the session's `/version` (each
    appends an event, and the version follows the latest event).
12. Each goal carries `last_rejection` (see the goal object), the
    reviewer's last reason for that goal, read the same way as
    `last_proposed`, so the "Not approved" note does not depend on the
    event window.
