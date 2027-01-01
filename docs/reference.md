# Reference

## Commands

`af <command> -h` lists the flags of a command. `--db` names the database everywhere (default
`af.db` in the current directory).

| Command | What it does |
|---|---|
| `af board ...` | sessions of a planner and workers: see below |
| `af chat` | the chat agent in a terminal, or one turn with `--message`. It prepares goals as draft sessions |
| `af serve` | the web viewer, read-only unless `--write` |
| `af run` | one agent on one task, with the file tools |
| `af runs`, `af show ID` | list the runs; print one |
| `af replay ID` | show what another context policy would have sent, without model calls |
| `af fork`, `af groups`, `af group ID` | re-run a recorded run from one call under other settings; list and show the results |
| `af settings` | the model settings in effect and where each comes from, never a key. `--endpoints` lists the endpoints |
| `af state report`, `af state save` | how an instance differs from its known state; keep that state |
| `af selftest` | check that this binary behaves on this machine, without a model or network |

`af jail`, `af jail-probe` and `af jail-check` are the internals of the job sandbox.

### `af board`

| Command | What it does |
|---|---|
| `run --goal "..." --root DIR [flags]` | create a session and run it. `--brief FILE` reads the goal and settings from JSON |
| `run SESSION [--detach]` | run a draft, or the next follow-on goal of an ended session |
| `run --resume SESSION` | carry on a session parked waiting for you whose runner is gone |
| `run --from SESSION [flags]` | a new session with the same goal and changed settings |
| `draft --goal "..." --root DIR [flags]` | create a draft; nothing runs |
| `copy SESSION [--with-board]` | a new draft with the same settings, and with its findings and finished tasks if asked |
| `settings SESSION [--set JSON]` | print a session's settings, or change a draft's |
| `delete SESSION` | delete a draft that was never run |
| `goal SESSION "GOAL"`, `goal SESSION --delete N` | add a follow-on goal; delete one that has not run |
| `list`, `show SESSION` | the sessions; one session with its tasks, findings, runs and last events |
| `export SESSION --out DIR`, `export --all --out DIR` | write sessions to files |
| `decide SESSION D1 --answer OPTION [--note TEXT]` | answer a question of the team, or change the answer to a website request |
| `seen SESSION D1` | mark what was added to a website request since you answered as seen |
| `reopen-site SESSION HOST` | let the team ask a host again that was closed for failing |
| `direct SESSION --text TEXT [--task T1] [--to planner] [--action replan\|cancel\|reopen]` | give a running session a direction |
| `stop SESSION [--force]` | stop a session. `--force` ends one whose runner is gone |

## Session settings

The key is the one in the viewer, the API and `af board settings`. The flag is the one of `af board run`,
`af board draft` and `af chat`. "Most" is the viewer's ceiling for sessions run from it; the shell has most of
these limits higher or not at all.

| Key | Flag | Default | Most |
|---|---|---|---|
| `goal` | `--goal` | | |
| `success_criteria` | `--criterion` (repeat) | none | 10 |
| `root` | `--root` | | an allowed folder |
| `endpoint` | | the default endpoint | |
| `planner.model`, `worker.model`, `reviewer.model` | `--planner-model`, ... | the endpoint's default model: in the viewer, the one in Server settings; in the shell, `AF_MODEL` | |
| `workers` | `--workers` | 2 | 8 (32 from the shell) |
| `review` | `--decider planner\|reviewer`; `af chat`: `--review` | off; from the chat, on when there are success criteria | |
| `max_concurrent_calls` | `--max-concurrent-calls` | 1 | 16 |
| `decomposition` | `--decomposition` | `medium` | |
| `wake_rule` | `--wake` | `on_completion` | |
| `worker_visibility` | `--worker-visibility` | `all` | |
| `limits.max_tasks_per_wake` | `--max-tasks-per-wake` | the workers, at least 4 | 50 |
| `limits.max_tasks` | `--max-tasks` | 30 | 500 |
| `limits.max_model_calls` | `--max-model-calls` | 300 | 300 |
| `limits.max_planner_calls` | `--max-planner-calls` | 60 | 200 |
| `limits.max_planner_wakes` | `--max-planner-wakes` | 30 | 30 |
| `limits.closing_calls` | `--closing-calls` | 6 | 20 |
| `limits.max_wall_time_minutes` | `--max-wall-time` (a duration) | 30 in the viewer, 60 from the shell | 30 |
| `limits.max_attempts` | `--max-attempts` | 2 | 10 |
| `limits.max_rejections` | | 3 | 20 |
| `planner.max_duration_minutes`, ... | `--planner-timeout`, ... (a duration) | 10 | 30 |
| `web.sites` | `--site` (repeat, or commas) | none | 50 |
| `web.max_fetches` | `--max-fetches` | 200 | 1000 |
| `web.max_lookups` | `--max-lookups` | 2000 | 20000 |
| `web.timeout_seconds` | `--fetch-timeout` | 20 | 120 |
| `web.site_delay_seconds` | `--site-delay` | 1 | 60 |
| `web.site_failures` | `--site-failures` | 5 | 100 |
| `web.max_site_requests_per_task` | `--max-site-requests` | 40 | 2000 |
| `box.enabled` | `--box` | off | |
| `box.network` | `--box-network` | off | |
| `box.max_commands` | `--max-commands` | 200 | 2000 |
| `box.timeout_seconds` | `--command-timeout` | 60 | 600 |
| `box.max_download_mb` | `--max-download-mb` | 200 | 5000 |
| `box.max_connections` | `--max-connections` | 2000 | 10000 |
| `box.keep` | `--keep-box` | off | |
| `escalation.kinds` | `--escalate` | `planner_decision,task_failed,gate_ask` | |
| `escalation.unanswered` | `--unanswered` | `hold` in the viewer and the chat, `default_after` from the shell | |
| `escalation.decision_wait_minutes` | `--decision-wait` (a duration) | 5 | |
| `planner.policy`, ... | `--planner-policy`, ... | `none` | |
| `planner.context_window`, ... | `--window` (all roles) | what Server settings says of the model, else unknown | 200000 |
| `planner.target_tokens`, ... | `--target` (all roles) | none | 200000 |
| `planner.mask_keep`, ... | `--mask-keep` (all roles) | 3 | 100 |
| `planner.max_tokens`, ... | `--max-tokens` (all roles) | 4096 | 200000 |

"..." stands for the same of the worker and the reviewer. Run times, windows and targets can go above the
ceiling in setup mode.

Only from the shell: `--planner-tools`, `--worker-tools`, `--reviewer-tools`, `--planner-max-turns` and the
like, `--planner-visibility`, `--wake-every`, `--wake-settle`, `--max-planner-failures`, `--strict-completion`,
`--workers-add-tasks`, `--temperature` and `--non-streaming`.

Wake rules: `on_completion` (tasks that finish close together give one wake), `new_facts` (also at every
finding), `queue_empty`, `every_completion`, and `every_n` with `--wake-every`.

**Speed.** One model call is in flight at a time by default, whatever the number of workers, because local
servers often serve only one. With an endpoint that takes more, raise `max_concurrent_calls`.

## Environment variables

### The model endpoint

| Variable | Meaning |
|---|---|
| `AF_BASE_URL` | base URL of an OpenAI-compatible endpoint, usually ending in `/v1` |
| `AF_MODEL` | the endpoint's default model: what runs where no other model is chosen, such as a session role without one |
| `AF_API_KEY` | bearer key; optional, a placeholder is sent when unset |
| `AF_KEY_<NAME>` | key of a named endpoint, for `af serve` |
| `AF_ENDPOINT_<n>_NAME`, `_URL`, `_KEY` | more endpoints for `af fork`, counted from 1 |

Nothing about the endpoint, key or model is hard-coded. `af run`, `af chat` and `af board run` need the first two,
except that `af board run SESSION` needs no `AF_MODEL` when every role that runs has a model of its own.

### `./dev` and `./run`

`./run` also reads `AF_*` lines from a `.env` file beside it; what your environment sets wins.

| Variable | Default | Meaning |
|---|---|---|
| `AF_GO_IMAGE` | `golang:1.26-bookworm` | image used by `./dev` |
| `AF_RUN_IMAGE` | the same | image used by `./run` |
| `AF_DATA` | `data/` | data folder of `./run NAME`, and of the app unless `AF_APP_DATA` is set |
| `AF_GATEWAY_TARGET` | | `host:port` of the model gateway, for `./run gateway up` |
| `AF_NETWORK` | `af-sandbox` | the internal network, made if missing |
| `AF_OUTSIDE_NETWORK` | `podman` | the network the forwarders and the fetcher get out by |
| `AF_MEMORY`, `AF_CPUS` | 2g, 2 | limits of the run and app containers |

### `./run app`

| Variable | Default | Meaning |
|---|---|---|
| `AF_APP_NAME` | `af-app` | name of the container; the others are named after it |
| `AF_APP_PORT` | 47821 | the viewer's port on 127.0.0.1 |
| `AF_APP_ADDRESS` | `durable` | `once` for addresses that work once |
| `AF_APP_BIN` | `bin/af` | the binary |
| `AF_APP_DATA` | `AF_DATA` | the data folder |
| `AF_APP_DB` | `af.db` | the database's file name in it |
| `AF_APP_KNOWN` | `known-state/` beside the data folder | the known state |
| `AF_APP_BASE_URL` | made from `AF_GATEWAY_TARGET` and `AF_BASE_URL` | the default endpoint as seen from inside |
| `AF_APP_RESOLVE` | | `host=ip,host=ip`: pins the address of an endpoint's host |
| `AF_APP_FETCHER_PORT` | 47799 | the fetcher's port on the internal network |
| `AF_APP_JAIL` | `on` | `off` starts jobs without the job sandbox |
| `AF_APP_BOX_IMAGE` | what `./run app box-image` built, else `AF_RUN_IMAGE` | the box's image |
| `AF_APP_BOX_MEMORY`, `AF_APP_BOX_WORK` | 2g, 2g | the box's memory for commands and for copies |
| `AF_APP_BOX_CPUS`, `AF_APP_BOX_PIDS` | 2, 512 | its CPUs and processes |
| `AF_CHECK_PORT` | a free one | host port `./run app check` listens on, to prove the host cannot be reached |
| `AF_CHECK_LAN_ADDR`, `AF_CHECK_LAN_NAME` | | a service (`host:port`) and a name on your network that the app must not reach or resolve |

## Layout

```
cmd/af/        the CLI, a file for each command
cmd/affwd/     Linux only: the forwarder, the web fetcher and the box's agent
board/         the planner, workers, reviewer and chat agent: runner, prompts, tools, budget, settings
store/         SQLite (modernc.org/sqlite, no CGO): runs, rows, calls, sessions, tasks, findings, events
jobstore/      the private channel through which jobs of af serve use the store
serve/         the viewer: HTTP API, job launcher, limits and budget; static/ is the page
web/           reading public websites: the rules, the fetcher, a page as text, the proxy for commands
box/           running commands: the interface to the box, and the agent inside it
container/     the job sandbox (Landlock and seccomp) and its probe
tools/         the read-only file tools, confined to a root through os.Root
capability/    what a tool is and may touch, and the gate every tool call passes
ledger/        the lossless record of a conversation
policy/        ContextPolicy, its checks, and the built-in policies
scriptpolicy/  policies written in Starlark (proof of concept)
adapter/       plugs the ledger and a policy into Norma's loop
fork/          planning, running and comparing forks
replay/        offline projection of a recorded run through a policy
module/        types for loadable tools and policies; there is no loader
selftest/      the checks behind af selftest
dev, run, build   the scripts: see running.md
```
