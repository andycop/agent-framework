# Seeded copies: API contract (track D, 2026-12-24)

Status: contract for the viewer (trackC) and window.af (trackE) to build
against. Track D is building it now. Names are final unless this file says
otherwise; changes will be announced by message and recorded at the bottom.

## Model

- A seeded copy is a new DRAFT made from any session (ended, ready,
  running or parked) that starts with a snapshot of the source's board:
  its findings and finished tasks as they are at copy time, plus the
  source's goals and answers as context. A plain copy is unchanged.
- The snapshot is a copy. Nothing links the two afterwards: the source may
  keep running or take further goals, and the copy's own work never
  reaches the source. The copy records where it came from and the fork
  point: the source session, the source's last event seq and the time,
  and what was carried.
- Findings keep their ids (F7 stays F7, so text that cites it reads true),
  marked carried, with the session they were made in (their origin). The
  copy's own findings continue after the source's highest id.
- Tasks: finished tasks (done, failed, dropped, invalidated) are carried
  with their ids, titles, results and status, marked carried, so a finding
  "on T3" can still be read. They are history only: no worker can claim
  one, they count against no limit, and they belong to no goal (goal 0).
  Tasks still open, claimed or waiting in the source are not carried
  (they are the source's live work). The copy's own tasks continue after
  the source's highest task id, so a task id never names two different
  tasks across the two sessions.
- Not carried: decisions, directions, runs, events, the source's rounds.
- The draft's goal defaults to the source's current goal (its latest
  goal), editable as any draft's. Its settings are the source's. Success
  criteria are kept only when the source's current goal is goal 1 (they
  were written for it).
- The draft's folder is the source's and cannot be changed: the carried
  findings name paths under it. Changing `root` on a seeded draft is
  refused (400, field `root`). Make a plain copy to use another folder.
- Running it is a draft run: the same limits, budget reservation, job
  sandbox and --agent-may-start rule. Its own model calls, time and tasks
  start from zero.
- When it first runs, the planner is told the session starts with N
  findings and M finished tasks carried over from session X (with X's
  goals and short answers), and to search the board before adding a task
  to find something out.
- A seeded draft can itself be given follow-on goals once run, and can be
  copied again (plain or seeded). A finding's origin stays the session it
  was made in, however many copies away.

## Routes

### Copy

```
POST /api/board/sessions/{id}/copy
{ "with_board": true }          // optional; absent, false or an empty body: a plain copy, as today
```

- 201 `{ "id": "S...", "copied_from": "S...", "seeded_from": <seed> }`
  (`seeded_from` only for a seeded copy).
- 404 no such session. 409 code `draft` when the source is a draft that
  never ran (it has no board to carry; copy it plainly).
- Other errors as the existing copy route.
- An in-page agent may copy (it starts nothing). For a seeded copy it must
  send `person_said` (the person's words asking for it), else 400 field
  `person_said`; it is recorded with the copy.

## Payloads

### seed object

```
"seeded_from": {
  "session": "S...",           // the source
  "seq": 1234,                 // the source's last event seq at copy time: the fork point
  "at": "2026-12-24T10:00:00Z",
  "findings": 12,              // findings carried (retracted ones included)
  "tasks": 9,                  // finished tasks carried
  "goals": [                   // the source's goals at copy time, in order
    { "n": 1, "text": "...", "outcome": "goal_met", "answer": "..." }
  ],
  "by": "person (viewer)"      // who made the copy
}
```

`seeded_from` is `null` for a session that is not a seeded copy. In the
session list, goal texts and answers in it are clipped to 300 characters.

### Where it appears

- Session payloads (`GET /api/board/sessions` items and `GET
  /api/board/sessions/{id}` `.session`) gain `seeded_from`.
- The settings payload (`GET /api/board/sessions/{id}/settings`) gains
  `seeded_from`, and its `root` field has `locked: true` with a help line
  saying why, when the draft is seeded.
- Findings in the detail payload gain `"carried": true|false` and
  `"origin": "S..."` ("" for the session's own findings).
- Tasks in the detail payload gain `"carried"` and `"origin"` the same
  way; a carried task has `"goal": 0`.
- Events: the copy gets `session_seeded` `{ "source", "source_seq",
  "findings", "tasks", "goals", "by", "person_said"? }` right after its
  `session_created`. The source gets nothing.

Old clients: every field is added; nothing is renamed or removed. A client
that ignores `carried` sees the carried findings and tasks as ordinary
ones on the copy's board.

## CLI

- `af board copy SESSION --with-board [--by WHO] [--person-said TEXT]`
  makes a seeded draft; without `--with-board` a plain copy, as today.
- `af board show SESSION` says "seeded from S at event N: F findings,
  T tasks carried".

## Chat agent

A tool `copy_session { session_id, goal?, person_said }` (person_said
required) makes a seeded draft of a session, with an optional changed
goal. The person changes the settings (model, workers, policy) in the
viewer and runs it, as for any draft. It counts against the conversation's
draft caps as a posted goal does (one per message, a few drafts not yet
run, a few sessions per conversation). Copies made in the viewer or the
CLI belong to no conversation and count against nothing, as plain copies
today.

## Changes to this contract

1. (built) The copy route also takes an optional `"goal"` with
   `with_board` (the chat tool needed it; the CLI has `--goal`). `goal` or
   `person_said` without `with_board` is 400 field `with_board`.
2. (built) `seeded_from.goals` lists only the source goals that had
   started at copy time. A follow-on goal still waiting to run has no work
   to carry, so it is left out. The draft's default goal is the latest
   goal that started.
3. (built) A carried finding keeps its `task` even when that task was not
   carried: a finding posted on a task the running source was still
   working on. The id then names no task on the copy's board. The viewer
   can show it as "on T4 (not carried: it was still open in the source)".
4. (built) A refused folder change is 400 `{error, field: "root"}`. The
   sentence starts "root: this draft was copied with the board of another
   session...". The CLI and the chat tool refuse it too, because the check
   is in board.UpdateDraft.
5. (built) The source's goal answers are not added to the copy's
   search_board results. The planner sees them in its first-wake block.
   Carried findings and task results that search_board returns are noted
   "carried over from session X".
6. (built) store.Session gains SeededFrom (the source session id, "" when
   none), read from session_seeds by every session query. Chat turn
   session references (`GET /api/chat/conversations/{id}`,
   `turns[].sessions[]`) gain `"seeded_from": "S..."` ("" when none), a
   string beside `copied_from`. /api/goals items should carry the same
   string. trackC owns serve/goals_api.go and adds it from
   `ss.SeededFrom`. The full seed object stays on the session list, detail
   and settings payloads.
7. (built) Every task in the detail payload gains `"runs": ["run id",
   ...]`: the agent runs that worked on it (run_started events naming the
   task), oldest first, [] when none. For a carried task they are read in
   `origin`, where the runs still live (same database). Open them as
   runs of session `origin`; a run since deleted is just not found. For
   the session's own tasks they are read in this session. This is the
   same list board.js derives today from run_started events.
