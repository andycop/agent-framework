# Known state, refusals and settings changes: contract (2026-12-25)

For the viewer. Schema version 13 (tables `refusals`, `settings_changes`). All
of it is for the person: a caller with `X-AF-Actor: agent` gets 403
`{"code":"person_only","error":"only the person may see this"}` from both routes,
and no `refusals` field. window.af must not mention any of it.

## `GET /api/state` (write mode only)

```
{
  "verdict": "2 settings differ; 14 refusals in 1 session",
  "at": "...", "known_set": true, "known_dir": "/app/known", "known_database": false,
  "settings": [
    {"field": "model", "what": "changed", "old": "a", "new": "b", "changed_by": "agent helper"},
    {"field": "api_key", "what": "set"}      // a secret: no values
  ],
  "settings_problem": "...",                 // could not be compared; left out when fine
  "files": [{"name": "notes.txt", "kind": "file|folder|link|other", "size": 38, "modified": "..."}],
  "files_problem": "...",
  "settings_changes": [{"at": "...", "by": "person", "changes": [ ...as settings... ]}],
  "refusals": 14,
  "refusals_by_session": [{"kind": "job|http", "name": "S1", "count": 14}],  // name "": not known
  "refusals_by_agent":   [{"kind": "job", "name": "worker-1", "count": 14}],
  "recent_refusals": [ ...the newest 50, as below... ],
  "database_problem": "...",
  "cut": ["files"]                           // lists cut to their limit
}
```

`what` is `added`, `removed` or `changed`; for a secret `set`, `removed` or
`changed`. `field` is a path (`model_endpoints.NAME.base_url`,
`model_facts.MODEL.input_price_per_mtok`). `changed_by` is left out when no change
to the present value through the viewer is on record. `af state report --json`
prints the same object.

## `GET /api/board/sessions/{id}/refusals`

Newest first, at most 500 rows; `total` counts all.

```
{"session": "S1", "total": 14, "refusals": [
  {"at": "...", "kind": "job", "job": "7", "job_kind": "session runner", "session": "S1", "goal": 1,
   "run": "...", "agent": "worker-1", "method": "AddTask", "reason": "...", "count": 1}
]}
```

A row with `count` above 1 or no `method` stands for the requests past the first
100 of its source.

## Sessions

`GET /api/board/sessions` (each item) and `GET /api/board/sessions/{id}`
(`session`) carry `"refusals": N`, 0 included, for the person only.
