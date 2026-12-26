# Script policies (proof of concept)

A script policy lets you try a context-management idea without recompiling:
you write a Starlark function that looks at the conversation's rows and says
how each one should be sent. Starlark is a small, Python-like language
(https://github.com/google/starlark-go/blob/master/doc/spec.md).

It is off by default. The CLI enables it with `--allow-script` and takes the
script with `--policy script --policy-script FILE`.

## The shape of a script

```python
def decide(req):
    out = []
    for r in req.rows:
        if r.kind == "tool_result" and r.tokens > 500 and r.step < req.last_step:
            out.append({"row": r.id, "state": "masked", "reason": "large and old"})
    return out
```

The script must define `decide(req)`. It is called once per model request,
with a fresh interpreter each time: nothing survives from one call to the
next.

### The request

`req` is read-only (frozen) data:

| field | meaning |
|---|---|
| `req.step` | the model request number, from 1 |
| `req.budget.target` | the view size to aim for, in tokens; 0 means unknown |
| `req.budget.context_window` | the model's window; 0 means unknown |
| `req.budget.overhead` | estimated tokens of system prompt and tool definitions; 0 means unknown |
| `req.full_tokens` | the size of all rows sent full |
| `req.last_step` | the highest `step` among the rows (the latest turn) |
| `req.rows` | the rows, oldest first |

Each row:

| field | meaning |
|---|---|
| `id` | the row id to use in a decision, for example `"r12"` |
| `seq` | position in the run, from 0 |
| `msg` | message index; rows of one message share it |
| `step` | 0 for the task, k for the reply to request k and the tool results after it |
| `role` | `"user"` or `"assistant"` |
| `kind` | `"text"`, `"thinking"`, `"tool_use"`, `"tool_result"` or `"other"` |
| `tool_name` | for `tool_use` and `tool_result` rows |
| `call_id` | the tool call id; a result carries the id of the call it answers |
| `tokens` | the row's size as the run measured it |
| `text` | the row's text (for `tool_use`: the tool name and arguments) |
| `input` | for `tool_use`: the arguments as JSON text |
| `origin` | for rows copied into a fork, the parent's row id |
| `truncated` | true when `text` was cut to the input limits below |

### Decisions

Return a list (or tuple) of decisions, each a dict or a `struct(...)` with:

- `row`: a row id from the request (required);
- `state`: `"full"`, `"masked"` or `"summary"` (required);
- `text`: the replacement text for `masked` or `summary` (optional for
  `masked`, where empty means a generic placeholder; required for `summary`;
  not allowed with `full`, where it would be stored but never sent);
- `reason`: a short explanation, recorded with the run (optional, but please
  give one).

Rows you return nothing for are sent full. Returning `None` means no
decisions. Any other field, type or state is an error.

### Helpers

| helper | what it does |
|---|---|
| `tokens(text)` | estimated tokens of a string (characters / 4, the bench's default) |
| `clip(text, n)` | keeps the head and tail of `text` within `n` bytes, marking the cut |
| `re_search(pattern, text)` | `True` if the regular expression matches (Go RE2 syntax, linear time) |
| `re_find(pattern, text)` | the first match, or `None` |
| `re_findall(pattern, text, limit=100)` | up to `limit` matches (at most 10000) |
| `json.decode(s)`, `json.encode(x)` | JSON |
| `struct(**fields)` | build a struct (an alternative to dicts for decisions) |
| `fail(msg)` | stop with an error |

Patterns are capped at 1000 bytes, and a call may use at most 100 distinct
patterns. Nothing else is available. There is no `load`, no files, network,
clock, randomness, environment, processes, or model. `print` is accepted and
discarded.

Starlark's own restrictions apply as well: no `while` loops, no recursion,
no `if` or `for` at the top level (put them inside functions), no `set`, and
no reassigning globals.

## Rules

**Enforced.** Every decision goes through the same check as a compiled
policy (`policy.Validate`). If it fails, the request is sent with every row
full and the error is recorded as a policy error:

- the row must exist, with at most one decision per row;
- the first user message (the task) must stay full;
- `tool_use` rows must stay full, since a tool result needs its call;
- only `text`, `thinking` and `tool_result` rows may be masked or summarised;
- a `summary` needs text.

**Recommended, not enforced.** The compiled policies also never touch the
latest turn (`row.step == req.last_step`) or the latest user question (the
last `role == "user"`, `kind == "text"` message). They never reduce thinking
rows either, because a masked thinking block turns into visible assistant
text. Breaking these rules can be a legitimate experiment, so they are left
to you. `examples/task_terms.star` shows how to keep them.

## Limits

Each call runs in a separate worker process (a copy of the same program),
with:

- 5,000,000 interpreter steps;
- a 2 second timeout inside the interpreter, and the worker killed after 5
  seconds if a built-in function ignores it;
- on Linux, a 1 GiB data limit and a CPU-time limit on the worker. On every
  platform, a 512 MiB soft Go memory limit;
- at most 10,000 decisions, 4000 bytes of text and 300 bytes of reason per
  decision, and 4 MiB of output;
- across all the decisions of one call: at most 1000 decisions carrying
  text, and at most 256 KiB of text and reasons together. Decisions are
  stored for every model request, so this bounds what one request can add
  to the database (measured worst case: about 380 KB per request for a
  5000-row run, against about 4 MB before these caps);
- input: each row's text cut to 32 KiB, and 4 MiB of text across all rows;
- a script of at most 64 KiB.

Any failure (syntax, runtime error, a limit, a malformed result) becomes a
policy error for that request, and the run carries on.

Start-up costs a few milliseconds per request, because each call is a new
process.

## Reproducibility

The policy's name is `script(sha256=<first 12 hex digits>)`. The full script
text is stored in the run's recorded options (`policy_options.ScriptSource`),
so a fork can rebuild the same policy from the record. It still needs
`--allow-script` again: the consent is not recorded. The same script on the
same rows gives the same decisions. The only exception is a script running so
close to the time limit that the machine's speed decides whether it finishes.

## Trying a script offline

The cheapest way to iterate is to replay a recorded run through your script.
No model is called:

```
af replay RUN_ID --policy script --policy-script my.star --allow-script --target 8000
```

Each step shows the view size and which rows changed state. A script error
shows as a policy error on that step.

## Examples

- `examples/keep_last_n.star`: keep the last N tool results, mask older ones.
- `examples/mask_large_old.star`: mask results over a size unless they come
  from the last K turns.
- `examples/task_terms.star`: keep rows that mention terms from the task,
  mask the rest.
