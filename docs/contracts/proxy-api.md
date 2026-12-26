# Commands that reach websites: contract (2026-12-25)

A connection is an event, dated when it ended. The sites are `web.sites` and the answered
site requests (web-api.md): one list per session.

## Settings

In the group `box` ("Running commands") of a draft:

- `box.network` (`bool`, default false, "Commands may reach the listed sites"). Needs
  `box.enabled` and at least one site: a 400 on this field otherwise. Where the server has no
  proxy, turning it on is a 400 and the field's `help` starts with "Not possible here".
  Turning the box off, or removing the last site, turns it off too.
- `box.max_download_mb` (`number`): default 200, ceiling 5000. MB (1,000,000 bytes) from the
  sites, for all goals together. A connection that passes it is cut.
- `box.max_connections` (`number`): default 2000, ceiling 10000. For all goals together.

`af board` flags: `--box-network`, `--max-download-mb`, `--max-connections`, and for the
fetcher `--site-delay`, `--fetch-timeout`. The brief has `"commands_reach_sites": true` where
it is on.

## `GET /api/board/sessions/{id}`: in `web`

```
"commands": {
  "network": true, "max_connections": 2000, "max_download_mb": 200,
  "sent": 5,                                  // counted against max_connections
  "made": 5, "refused": 4, "failed": 0,       // all, not only those listed below
  "bytes_up": 499, "bytes_down": 1901
},
"connections": [ connection, ... ],           // the newest 200, oldest first
"connections_truncated": false

connection = {
  "at": "...", "agent": "worker-1", "run_id": "...", "task_id": "T1",
  "host": "example.org", "port": "443",
  "bytes_up": 97, "bytes_down": 383, "ms": 1488,   // ms includes the wait for its turn
  "refused": "other.test is not one of this session's sites; ...",  // or
  "failed": "no such host",                                         // or neither: it was made
  "sent": true,                                    // it counts against max_connections
  "more": 12                                       // only on a record that stands for so many refused ones
}
```

A connection is recorded once it has ended. One cut at the download limit is `refused` with
`sent` true. `host` and the reasons hold text an agent chose: show them as text, never as a link.

The same as events: kind `web_connection`, with those fields as its data. A refused one is also
a row in the refusals record, method `web_connection`. `af board export` has them all in
`web.json`.

A command of a session with `box.network` that cannot be given its way out is refused, not run:
`commands cannot be run now: ...`.

## What a command sees

`HTTP_PROXY`, `HTTPS_PROXY` and their lower-case forms: `http://af:<key>@127.0.0.1:<port>`;
`NO_PROXY` and `no_proxy`: `localhost,127.0.0.1,::1`. Without `box.network`, none of them.

| answer | when |
|---|---|
| 407 | no key, or one that is not known |
| 403 | a rule: the site, the port, the address, a limit, a host closed for failing, a task's requests to the site used up. The reason is the body, and the status line of a `CONNECT` |
| 502 | it failed: no such host, no connection, 64 open already |

What the 403 said is also told to the agent with the outcome of the command ("A website was
refused to it: ..."), since most programs hide it.

## Server to proxy

`web.Gate` in Go: `Allow(grant)`, `Drop(keys)`, `Connections(after, wait)`. Over HTTP on the
fetcher's own port, with its token: `POST /proxy/allow`, `/proxy/drop`, `/proxy/connections`
(`{"after": seq, "wait": true}` waits up to 20 s for a record; asking with a higher `after`
is what lets the proxy forget those before it). `./run` tells af serve that there is a proxy with
`AF_FETCHER_PROXY`, and shares its socket with the box in the volume `<app name>-proxy`.
