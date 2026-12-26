# Running commands: contract (2026-12-25)

A command is an event. Since 2026-12-26 nothing outlives its command: the box kills what it left
running before it answers, and a worker's commands run one at a time.

## Settings

A group `box` ("Running commands") on a draft (`GET` and `PUT
/api/board/sessions/{id}/settings`):

- `box.enabled` (`bool`, default false): workers get the tool `run_command`. Where the
  server has no box, turning it on is a 400 (`only the app container has one`), and the
  field's `help` starts its last part with "Not possible here". A draft that already has
  it on can still be run there, without the tool.
- `box.max_commands` (`number`): default 200, server ceiling 2000. For all goals together.
- `box.timeout_seconds` (`number`): default 60, server ceiling 600. The longest one command
  may take, and what it gets when the agent asks for nothing else.
- `box.keep` (`bool`, default false): leave the files when a goal ends, until the app goes
  down.

- `box.network`, `box.max_download_mb`, `box.max_connections`: proxy-api.md.

In the stored config: `"box": {"enabled": true, "max_commands": 200, "timeout_seconds": 60}`,
left out when empty. `af board` flags: `--box`, `--max-commands`, `--command-timeout`,
`--keep-box`.

## `GET /api/board/sessions/{id}`: `commands`

Null for a session that may run none and never asked to.

```
"commands": {
  "enabled": true, "max_commands": 200, "timeout_seconds": 60, "keep": false,
  "sent": 12,                                // counted against max_commands
  "ok": 8, "nonzero": 2, "timed_out": 2, "refused": 0, "failed": 0,   // every command is one of these
  "commands": [ command, ... ],              // the newest 200, oldest first
  "truncated": false
}

command = {
  "at": "...", "agent": "worker-1", "run_id": "...", "task_id": "T1", "id": "C1",
  "command": "go test ./...",                // clipped
  "exit_code": 0, "timed_out": true,         // timed_out only when it was
  "ms": 1500,
  "output_bytes": 23893, "output": "...",    // all there was; the start and end of it, at most 4000 bytes
  "refused": "this session has used all of its 200 commands",   // or
  "failed": "the session ended before the command did",         // or neither
  "sent": true                               // false: refused before the box was asked
}
```

`command`, `output` and the reasons hold text an agent or a program chose. Show them as text.

The same as events: kind `run_command`, with those fields as its data, without `output`
(it is in `commands` only).

## Refusals

A refused command (not enabled, over the cap, the box unreachable) is also a row in the
refusals record, method `run_command`. Unreachable reads `commands cannot be run now: the box
could not be reached`.

## Export

`af board export` writes `commands.json`: the object above with every command (`null` when there
is none).

## The job channel

Three operations, each held to the caller's own session: `StartCommand(session, task, command,
seconds, actor)` gives an id, `CommandResult(session, id)` the outcome once done, and
`EndCommands(session, task, actor)` stops a command that a task has running still.

## Server to box

`box.Box` in Go: Prepare, Exec, End, Flush, Status. The container behind it answers the same over
HTTP on a Unix socket, with a bearer token (`box/remote.go`).
