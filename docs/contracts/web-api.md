# Reading websites: contract (2026-12-25)

Schema 14 since 2026-12-26 (`board_decisions` has the columns `why` and `evidence`). A fetch
is an event, an approval is an answered decision; a closed host, a further need for a
site, a changed answer and what the person has seen are events.

## Settings

Seven fields, on a draft like the others (`GET` and `PUT
/api/board/sessions/{id}/settings`):

- `web.sites` (group `goal`, kind `list`): plain host names, at most 50, each with its
  subdomains. A scheme, path, port, wildcard, address or a name without a dot is a
  400 with the reason. Empty: no web access.
- `web.max_fetches` (group `limits`, kind `number`): default 200, server ceiling 1000. Each host
  checked with `host_check` counts as 2.
- `web.max_lookups` (group `limits`, kind `number`): default 2000, server ceiling 20000. Names
  looked up with `dns_lookup`.
- `web.timeout_seconds` (group `limits`, kind `number`): default 20, ceiling 120. The longest
  one page may take.
- `web.site_delay_seconds` (group `limits`, kind `text`): the least seconds between two
  requests of the session to one site. Takes a number, an object by site (`"*"` for the
  others) or text such as `example.org=5, 2`; reads back as that text. 1 to 60, default `1`.
- `web.site_failures` (group `limits`, kind `number`): default 5, ceiling 100. Failures in a
  row that close a host.
- `web.max_site_requests_per_task` (group `limits`, kind `number`): default 40, ceiling 2000.

`af board` flags of the last two: `--site-failures`, `--max-site-requests`.

Adding the first site gives workers and the reviewer the tool `web_fetch`; removing
the last takes it from every role. `dns_lookup` and `host_check` come with `web_fetch`
and have no name of their own in a role's tools. In the stored config:
`"web": {"sites": ["example.org"], "max_fetches": 200}`, left out when empty.

A chat's `post_goal` takes `"sites": ["example.org"]` for the draft it makes. The
brief (`brief.json` for `af board run --brief`) takes `"sites"` too.

## `GET /api/board/sessions/{id}`: `web`

Null for a session that lists no site and has used none.

```
"web": {
  "sites": ["go.dev"],                       // listed in the settings
  "approved": [{"site": "example.org", "decision": "D1", "by": "person (viewer)", "at": "..."}],
  "closed": [{"host": "crt.sh", "failures": 5, "since": "...", "at": "...", "task_id": "T8"}],  // never null; not those opened again
  "site_failures": 5, "max_site_requests_per_task": 40,
  "max_fetches": 200,
  "sent": 8,                                 // counted against max_fetches, hosts.fetches included
  "fetched": 2, "refused": 4, "failed": 0,   // all, not only those listed below
  "fetches": [ fetch, ... ],                 // the newest 200, oldest first
  "truncated": false,
  "names": {"max_lookups": 2000, "sent": 3, "found": 1, "missing": 2, "refused": 1, "failed": 0},  // names, over all calls
  "hosts": {"answered": 1, "refused": 0, "failed": 1, "fetches": 4},                               // hosts, over all calls
  "lookups": [ lookup, ... ], "lookups_truncated": false,   // calls: the newest 200, oldest first
  "checks": [ check, ... ], "checks_truncated": false,
  "commands": { ... }, "connections": [ ... ], "connections_truncated": false   // proxy-api.md
}

fetch = {
  "at": "...", "agent": "worker-1", "run_id": "...", "task_id": "T1",
  "url": "http://site/", "final_url": "...",  // final_url only when a redirect led elsewhere
  "status": 200, "type": "text/html", "bytes": 220, "cut": false,
  "refused": "other.test is not one of this session's sites",  // or
  "failed": "no complete answer within 20s",                   // or neither
  "sent": true, "ms": 3                       // sent false: refused before the fetcher was asked
}
```

```
lookup = {
  "at": "...", "agent": "worker-1", "run_id": "...", "task_id": "T1", "types": ["A", "AAAA", "CNAME"],
  "rows": ["www.example.org: CNAME example.org, A 93.184.216.34",      // a line of text for each name,
           "in.example.org: A 10.0.0.7 (not a public address)",        // in the order asked, at most 400 bytes
           "gone.example.org: does not exist",
           "slow.example.org: no answer (timed out); whether it exists is not known",
           "evil.test: refused: evil.test is not one of this session's sites"],
  "sent": 4, "found": 2, "missing": 1, "refused": 1, "failed": 1, "ms": 12
}
check = {
  "at": "...", "agent": "worker-1", "run_id": "...", "task_id": "T1",
  "rows": ["www.example.org: https 200; http 301, redirects to https; title: \"Example\"; dns: A 93.184.216.34; ..."],  // at most 1200 bytes each
  "answered": 1, "refused": 0, "failed": 0, "fetches": 2, "ms": 900
}
```

A lookup or check that the server refuses in whole is there too, with `sent` or `fetches` 0. The
refused names of one call make one row in the refusals record, with method `dns_lookup` or
`host_check`. As events: kinds `dns_lookup` and `host_check`, with those fields as data.

`url`, `rows` and the reasons hold text an agent or a site chose. Show them as text, never as
a link.

The same as events: kind `web_fetch`, with those fields as its data.

## A request for a site

A decision like the others, so it is in `decisions`, in `waiting` and in
`GET /api/board/waiting`:

```
{ "id": "D1", "kind": "site_request", "status": "open", "options": ["refuse", "allow"], "default": "refuse",
  "site": "other.test", "why": "read the release dates", "evidence": "https://example.org/a links to it",
  "reason": "",                 // the one text of a request from before the three parts; why and evidence are "" then
  "asked_by": "worker-1", "task_id": "T1",
  "entries": [{"agent": "worker-4", "task": "T7", "at": "...", "why": "...", "evidence": "...", "new": true}],   // who needs it too
  "needed_by": 2,               // tasks that need it, the first asker's included
  "new_since_answer": 1,        // entries since the person's answer that they have not seen; 0 while unanswered
  "answers": [{"answer": "refuse", "by": "Andy", "note": "...", "at": "..."}],   // all the person gave, the last one holds
  "changeable": true,           // the person can give it another answer, also once the session has ended
  "note": "",                   // what the person typed with the answer
  "question": "Allow the website other.test, with its subdomains, ...?\nWhy: ...\nEvidence: ...\nAsked by ...", ... }
```

`why` is one line of at most 160 characters, `evidence` at most 300. Both are an agent's text:
show an address in them as text, never as a link that is followed. The `why`
and `evidence` of an entry are held to the same. On any other decision `site`, `why`,
`evidence` and `reason` are "".

Answered by the route every decision has:
`POST /api/board/sessions/{id}/decisions/{D}/answer` with `{"answer": "allow"}`.

- A caller with `X-AF-Actor: agent` gets 403, there and in the `decision` of
  `POST /api/chat/send`. The chat agent's `answer_decision` refuses it as well.
- Only an answer "allow" allows. Defaulted, cancelled and refused do not. An answer
  "allow" that comes after the default applied counts from then on.
- An approval holds for the rest of the session, follow-on goals included. A copy
  (plain or with its board) starts with the listed sites only.
- A site is asked for once a session, its subdomains included. Asking again gives no new decision
  and no prompt, and pauses nothing: it adds one entry to the request (event `site_needed`:
  `decision_id`, `site`, `agent`, `task_id`, `why`, `evidence`) and returns at once with how the
  request stands. That holds for an open, a defaulted and a refused request; for an allowed site
  nothing is added. One entry a task a site, for good, the first asker's task included; an agent
  without a task (the planner) has one by its name, which `needed_by` does not count. At most 20 entries.
- The person can give a `changeable` request (answered, defaulted or cancelled) another answer by the
  same route, on a running or an ended session: 200, and event `decision_answered` with
  `changed_from`. The answer it already has is a 409, as is a second answer to any other kind of
  decision. On an ended session it holds for the next goal run there.
- A withdrawn "allow" stops new fetches at once and new connections of running commands within
  about a second. A connection that is open finishes.

## Updated since the person answered

Needs that arrive after the answer are a second tier: no agent waits, so they are never in
`waiting`, in `waiting_for_you` or in the `total` of the waiting route.

- Session: `site_updates`, the number of requests with `new_since_answer` above 0.
- `GET /api/board/waiting`: `"updated": [{"id": "S...", "goal": "...", "requests": [{"decision": "D7",
  "site": "other.test", "tasks": 3, "new": 2}]}]`, ended sessions included.
- `POST /api/board/sessions/{id}/decisions/{D}/seen` with `{"entries": 3}`, the number of entries the
  person had before them, so one that arrives meanwhile stays new: 200 with the session. 400 for a
  number below 1 or above the entries there are, 403 with `X-AF-Actor: agent`, 404 for no such session
  or decision. It runs `af board seen SESSION D7 --entries=3`; event `site_needs_seen` (`decision_id`,
  `site`, `needs`, `by`). An answer marks all entries of that moment as seen.
- The page sends it only for the person's own click, not for one a script makes.

## Opening a closed host

`POST /api/board/sessions/{id}/sites/{host}/reopen` with `{}`: 200 with the session. 400 for what
is no host name, 403 with `X-AF-Actor: agent`, 404 for no such session, 409 for a host that is not
closed or a session that is over. It runs `af board reopen-site SESSION HOST`.

Events: `site_closed` (`host`, `failures`, `since`, `task_id`) and `site_reopened` (`host`, `by`).

## Export

`af board export` writes `web.json`: the object above with every fetch (`null` when there is none).

## The job channel

Operations, each held to the caller's own session: `StartWebFetch(session, task,
url, actor)` gives an id, `WebFetchResult(session, id)` the page once done, and
`AskSite(decision, {Site, Why, Evidence}, worker, actor)`, which gives `{State, Decision}` with the state
`asked`, `open`, `unanswered`, `refused` or `allowed`, and in `Need` what came of its need (`added`, `held`
or `full`). `site_needed` and `site_needs_seen` are refused as events of a job. `SessionSites(session)` gives how the sites stand, for the prompts. `StartLookup(session, task, names, types,
actor)` with `LookupResult(session, id)`, and `StartHostCheck(session, task, hosts, actor)` with
`HostCheckResult(session, id)`, work like the first two. `WebAllowance(session)` gives what is left of
the limits, for the planner's budget.
