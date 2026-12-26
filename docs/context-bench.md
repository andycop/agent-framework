# The context bench

What an agent's model sees of its own history, and how to experiment with it. Every
agent goes through this: a single `af run`, and each planner wake, worker task,
review and chat turn of a board session.

## A ledger plus a policy

- **Ledger.** Every content block in the conversation (the task, each assistant text
  or tool call, each tool result) is a row with a stable id (`r0`, `r1`, ...), a
  sequence number, the message it belongs to, the step that produced it, a role and
  kind, the tool name where relevant, a token size, and its original content kept
  losslessly. Rows are append-only and never edited.
- **Policy.** Before each model request a `ContextPolicy` returns per-row decisions:
  `full`, `masked` (short placeholder) or `summary`, each with a reason. Rows without
  a decision are sent full. The policy is told the step and the token budget. It only
  projects a view; the ledger is never changed.
- **Invariants**, checked by `policy.Validate`: the first user message is always
  full, tool calls are always full, only text, thinking and tool-result rows may be
  replaced, and no state drops a row, so a tool call is never separated from its
  result. A failing or panicking policy falls back to a full view and the error is
  recorded on the call. A policy is handed a deep copy of the rows, so writing into
  them changes nothing.

```go
type ContextPolicy interface {
    Name() string
    Decide(ctx context.Context, req Request) ([]Decision, error)
}
```

| Policy | What it sends | Extra model calls |
|---|---|---|
| `none` | everything. The default | no |
| `mask` | tool results older than the last N (`--mask-keep`, default 3) as a placeholder naming the tool and its arguments | no |
| `window` | the most recent rows that fit the target; older ones masked | no |
| `summarise` | older turns as summaries | yes |
| `curate` | what a curator model says the agent still needs; the rest masked | yes |
| `script` | what a Starlark script decides. A proof of concept: see [scriptpolicy/README.md](../scriptpolicy/README.md) | no |

`window`, `summarise` and `curate` work towards a target size (`--target-tokens`; `--target` for
`af board`) and leave everything full without one. The calls that `summarise` and `curate` make
go to the run's own endpoint, with `--aux-model` if you name another model, and are recorded
apart. `script` needs `--allow-script`, and is not offered to board sessions.

Token sizes per row are an **estimate** (characters / 4). Where the provider reports usage, each
call also stores the reported input, output and cached token counts; a server that reports
nothing leaves those NULL.

## A single run: `af run`

```sh
./dev bin/af run --task "Which service logged the most errors yesterday?" --root corpus/some-logs --policy mask
./dev bin/af runs
./dev bin/af show RUN_ID
```

One agent, one task, the read-only file tools, no board. Limits: `--max-turns` (default 30, at
least 1) and `--max-duration` (default 15m, above zero). The duration bounds the whole run,
including a model call that has stalled; the run is still recorded with its end and reason. The
same holds for Ctrl+C, SIGTERM (for example a container stop) and, on Windows, closing the
console window.

Norma's request retries and empty-response re-requests are switched off, so each recorded call
is exactly one HTTP request and its reported usage is complete; a failed request ends the run.
If a store write fails, the run stops at once with reason `bench_error`.

## Replaying: `af replay`

```sh
./dev bin/af replay RUN_ID --policy mask --mask-keep 1
```

Projects a recorded run again through any policy, step by step, with no model calls. It shows
what a policy would have sent for that history, not how the model would have responded to it.
`summarise` and `curate` have no model to call here, so they fall back to masking and say so.

To get a run to replay without a model, the end-to-end test can keep its database:

```sh
./dev sh -c 'AF_KEEP_DB=/src/agent-framework/tmp/demo.db go test -count=1 -run TestEndToEnd ./adapter'
./dev bin/af runs --db tmp/demo.db
```

(`/src/agent-framework` is this folder inside the container, by the name of your checkout. `tmp/`
must exist.)

## Forking: `af fork`

```sh
./dev bin/af fork --from RUN_ID --at 4 --policy none,mask --repeats 3 --control --dry-run
```

Holds everything before call `--at` of a recorded run fixed and runs on from there with one
or more things changed: `--policy`, `--model`, `--base-url` or endpoint and model `--pairs`,
`--temperature`, `--target-tokens`, `--context-window`. Every combination is a run, and together
they are a group.

- `--mode step` (the default) makes one model call and runs no tools. `--mode forward` runs on,
  with the tools reading `--root`.
- `--control` also runs the parent's settings unchanged, to show how much the results vary by
  themselves.
- `--dry-run` prints the plan and calls nothing. A plan of more than `--max-runs` (default 12) is
  refused.

`af groups` lists groups, and `af group ID` shows one: what varied, each run's next action, and
whether it did the same as the parent. Nothing is scored or ranked.

## In the viewer

- **Inspect** mode shows one run. Its **Timeline** has a block for each model call, with what the
  model produced, each tool call's result beside it, tokens, duration, and how many rows were sent
  full, masked or summarised. Its **Context** tab has a column for each call: the rows that were
  sent, stacked and sized by tokens, coloured by state or by activity. The hatched band is input
  the provider reported that no ledger row accounts for (system prompt, tool schemas, and the
  error of the estimate). **Compare** sets two runs side by side.
- **Experiment** mode shows a fork group as a grid of what varied, with the spread of repeats.
  "Fork here" on a call starts a new one, in write mode.

## The tables

The database is meant to be read directly, for example:

```sh
sqlite3 af.db 'select step, est_view_tokens, est_full_tokens, input_tokens from calls where run_id = ...'
```
