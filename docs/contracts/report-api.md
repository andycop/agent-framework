# Living report and closing turn: contract (2026-12-25)

For the viewer and window.af. Schema version 11 (table `session_reports`,
append only). Goals and states are as in `followon-api.md`.

## Goal object

Wherever a goal is returned (`session.goals[]` in `GET /api/board/sessions`
and `GET /api/board/sessions/{id}`) it gains:

```
"report": "## Reasoning\n...",   // the planner's current report, markdown; "" when none
"report_version": 3,             // 0 when none
"report_updated": "2026-12-25T10:00:00Z"   // "" when none
```

`report` is clipped to 300 characters in the list and whole in the detail
(at most 20,000 characters). The session's current report is that of goal
`goal_n`. Reports are model output: render them as an answer is rendered.

`GET /api/board/sessions/{id}/goals/{n}/reports` lists every version, oldest
first: `{session, goal, reports: [{version, text, run, wake, closing, at}]}`.
404 for an unknown session or goal, an empty list when no report was written.

## Setting

`limits.closing_calls` (group limits): model calls kept for the planner's
closing turn, on top of `limits.max_model_calls`. Default 6, 0 turns it off,
server ceiling 20. CLI: `af board run --closing-calls N`. The server reserves
both, and the planner's own calls, for a session it starts (see `budget-api.md`).

## Events

- `report_updated` (planner): `goal, version, chars, wake`, and `closing:
  true` when the closing turn wrote it. The text is not in the event.
- `closing_started` (runner): `goal, limit` (the outcome), `detail, calls`
  (the allowance).
- `closing_ended` (runner): `goal, limit, calls` (used), `report_version`
  (0: it wrote none), `note`.
- `run_started` of the closing run has `role: "planner", closing: true` and no
  `wake`; its run's config_json has `"closing": true`, and its task text has a
  line starting `This is the CLOSING TURN `.

Order at the end of a goal: `limit_hit`, tasks released, `closing_started`,
the run, `closing_ended`, `goal_ended`, `session_ended`. The outcome is the
limit's; the detail ends with a note such as `; a closing report was written
(version 4)`.

A session whose runner died in the closing turn shows as stalled; `af board
stop` or `af board run --resume` ends it with the limit outcome, and no second
closing turn runs.

## window.af

- `af.session(id)`: `report` ("version 3, 5120 characters: ..."), only when the
  current goal has no answer.
- `af.session(id, { list: "goals" })`: the `answer` column says `none; report
  version 3: ...` for a goal with a report and no answer.
- `af.session(id, { goal: n })`: `report_version`, `report_updated`, and the
  whole `report` (paged) when the goal has no answer.
