# agent-framework

A small team of LLM agents that works on one goal through a shared board, with
a person in control of what it may spend and reach. Written in Go, with a web
viewer built into the binary and all state in one SQLite file.

You set a broad goal. A **planner** breaks it into tasks, **workers** carry them
out and post what they find to the board, and the planner decides what to look
at next and when the goal is met. You can watch it happen, answer the team's
questions, and afterwards see which facts an answer rests on and which task
found each one.

![Summary tab of a session](docs/img/summary.png)

*The Summary tab: the goal and its answer, and the list of work, which holds the
planner's wakes, the team's tasks and the person's decisions.*

It is one person's experiment bench, not a product. See
[Status and limitations](#status-and-limitations).

## How it works

```
  you: goal, answers, directions
        |
        v
  +-----------+  tasks, each with a share of   +---------+   claim a task   +---------+
  |  planner  |  the budget                    |  board  | ---------------> | workers |
  |           | -----------------------------> |         |                  |         |
  |  a fresh  |                                |  tasks  | <--------------- |  files, |
  |  run at   | <----------------------------- |  facts  |  findings and    |  web,   |
  |  each wake|  what is new, what is left     |  events |  results         |  shell  |
  +-----------+                                +---------+                  +---------+
        |
        v
  the answer, or at a limit a report of what was found and what to do next
```

- **The board is the only channel.** Agents never talk to each other. They read
  and write tasks and findings, and every change is an event in the database.
- **The planner has no memory of its own.** Each time it wakes it is a new model
  run. It gets the goal, the board, the budget, and the *living report* it
  keeps for itself: reasoning, findings, progress and next steps.
- **It plans in rounds.** By default it wakes when tasks finish, reads the new
  facts, and adds, replaces or drops tasks. It has tools to see which files
  exist, not to read them.
- **Workers do the reading and the running.** There are 2 by default, each taking
  one task at a time. A finding is one fact with a one-line headline.
- **A reviewer is optional.** It checks the proposed answer, against your success
  criteria if you gave any, and can send it back with a reason.
- **A chat agent sits in front.** You describe what you want in the viewer; it
  prepares a draft session. Nothing runs until you have looked at the draft's
  settings and pressed Run.

The loop each agent runs in is [Norma](#norma)'s.

## What you need

- Linux with [Podman](https://podman.io/), rootless. Docker is used if Podman is
  not there, but only the Podman setup has been tested. The app container's job
  sandbox needs kernel 6.12 or later (Landlock version 6).
- A model endpoint that speaks the **OpenAI chat completions API**, with tool
  calls: a hosted one, a gateway, or a local server.
- `git` and `bash`. Go is not needed on the host: `./dev` runs it in a container.

## Quick start

Build the two binaries, and copy the committed files of a repository you want to
ask about into `corpus/`:

```sh
git clone https://github.com/andycop/agent-framework.git
cd agent-framework
./dev go build -o bin/af ./cmd/af
./dev go build -o bin/affwd ./cmd/affwd
./run snapshot ../my-project          # makes corpus/my-project, read-only
```

### A session from the shell

The shortest way to see it work. The team can only read files here.

```sh
export AF_BASE_URL=http://localhost:8080/v1   # your endpoint
export AF_MODEL=your-model-name
export AF_API_KEY=your-key                    # leave out if it needs none

mkdir -p data
./dev bin/af board run --db data/af.db --root corpus/my-project \
    --goal "How does this project handle configuration, and what is undocumented?"

./dev bin/af serve --db data/af.db --addr 127.0.0.1:47821 --no-open
```

The last command prints an address for the viewer, read-only in this form. `./dev`
sees only this folder, so `--root` and `--db` must be inside it.

### The app, in a container

This is the way to use everything: the chat, drafts, approvals, web pages and
commands. Put the endpoint in a `.env` file beside `./run`:

```sh
AF_BASE_URL=http://gateway.example:4000/v1
AF_GATEWAY_TARGET=gateway.example:4000        # the one address the app may reach
AF_MODEL=your-model-name
AF_API_KEY=your-key
```

```sh
./run gateway up            # the forwarder to that address
./run app box-image         # optional: the image commands run in, with curl, python3, ripgrep...
./run app up --setup        # prints the viewer's address
./run app check             # optional: tries what the containers must not reach
```

Then, in the viewer:

1. **Set your model's prices first**: in Server settings (top right), name the
   model under "Models to offer" and give its input and output price (0 is free). A model without a
   price counts as an expensive one, so the worst case shown beside Run comes out
   far too high.
2. Write what you want to know in the chat. It prepares a draft session.
3. Open the draft and look at its Session settings: "Size and cost" holds what moves
   the worst case, and the rest is under Advanced. Press Run.

`--setup` unlocks prices, endpoints and folders in Server settings. When they are
right, run `./run app down` and `./run app up` to lock them again.

The forwarder address must be reachable from a container, so a server that listens
only on this machine's loopback address will not do, and `AF_BASE_URL` must be
plain http. For an https endpoint add a named endpoint instead: see
[docs/running.md](docs/running.md#endpoints).

## Goals and budgets

A goal can be exploratory ("find out how this works and what is wrong with it").
What keeps it in hand is a budget the planner has to manage:

- **Work calls** (default 300) are the model calls of the workers and the
  reviewer. Every task the planner adds must name how many it may use. A worker
  is stopped at its share, and what it leaves comes back.
- **The planner's own calls** have a separate cap for each goal (default 60).
- **A closing turn.** When a limit ends the goal, the workers stop and the
  planner gets a few more calls (default 6) to bring its report up to date. You
  get its reasoning, the findings and the next steps in place of an answer.
- **Other limits**: wall time, tasks, planner wakes, attempts per task.
- **Follow-on goals.** A session that has run can take further goals on the same
  board, each with a fresh budget of calls and time. You can also copy a session,
  with or without its board, change one setting and run both.

The server that starts sessions from the viewer has a budget of its own in US
dollars (default 100, until it is restarted). Each start reserves the most it
could cost at the prices you set, and gets back what it did not use. The budget
only advises: a start that may go past it says by how much, and starts. The limit
that holds is a hard cap on the API key, so set one.

Details: [docs/sessions.md](docs/sessions.md#budgets-and-the-living-report).

## Tools and approvals

| Tools | What they do | Where they run |
|---|---|---|
| `read_file`, `grep`, `list_dir`, `glob`, `file_info`, `tail` and others | Read files under the session's folder. Nothing outside it, and never write | In the job |
| `web_fetch`, `dns_lookup`, `host_check` | Read pages, look up names and take a first look at hosts, on the session's sites only | In the app: a separate fetcher container |
| `run_command` | Run a shell command on a private copy of the folder | In the app only: a separate box container with no key and no network |

### Reading websites

Each session has a list of sites, empty by default. When an agent needs another
one it calls `ask_site` with the site, why it is wanted, and the evidence that
points to it. Only the person can answer. An allowed site stays allowed for the
session, you can change your answer later, and silence is never approval.

A host that keeps failing is closed until you open it again, and one task may
make only so many requests to one site. There is no search tool, and pages are
only ever fetched, never posted to.

### Running commands

Off by default, and a setting on the draft. Workers can then run tests, builds and
scripts they write. The originals never change, and the copies are thrown away
when the goal ends. A second switch lets commands reach the session's sites
through a proxy that refuses every other address and records every connection.

Any site you list is also a place data can be sent to. List only sites you would
be content to hand the folder's contents to.

### Other questions

The team can also bring you a choice the goal leaves open, or a task that failed.
A question can wait for you without a time limit, or fall back to its default
after a while. You can give a direction to a running session, or stop it, at any
time.

Details: [docs/sessions.md](docs/sessions.md).

## Containment

The approach is to limit from outside what an agent can do, not to trust it to
behave:

- `./run app up` runs the whole app in containers with a read-only root file system
  and resource limits. The app container has no capabilities and reaches the model
  endpoints through forwarders and nothing else: not the internet, your network
  or the host.
- Every job the server starts runs in a sandbox of its own (Landlock and seccomp).
  It cannot read the server's keys, another job, the settings or the database.
  Only the server writes the database; a job asks it over a private channel.
- What executes code is the box, and what reaches the internet is the fetcher.
  Neither holds a model key.
- Requests that were refused are on record and shown to you, not to the agents.
- You can save a known state of the settings, see how the instance differs from
  it, and reset to it. A reset archives everything and deletes nothing.
- `./run app check` tries, from inside the containers, what must not work, and
  prints a PASS or FAIL for each.

How to run it: [docs/running.md](docs/running.md). What it does and does not hold
against: [docs/job-isolation.md](docs/job-isolation.md).

## The viewer

Work mode has three columns: the chat, the sessions, and the session you opened.
A session has four tabs:

- **Summary**: the answer or the report, the budget, what waits for you, and the
  list of work shown at the top of this page.
- **Activity**: the session over time, with a lane for each agent. Open a turn to
  see what it was asked and what it did.
- **Board**: the tasks as notes, a column for each round of planning, with the
  facts each one found. Strings show which tasks used a fact and which facts the
  answer rests on.
- **Event log**: every event, which you can filter.

![Board tab of a session](docs/img/board.png)

*The Board tab: which task made which fact, and which facts the answer rests on.*

![Activity tab of a session](docs/img/activity.png)

*The Activity tab: the timeline, with a task open in two panes.*

"Look inside" on a task opens **Inspect** mode: every model call of that run, and
what was in its context each time. From there **Experiment** mode re-runs one call
under other settings and compares the results.

An agent in your browser can use the page too, through a JavaScript API
(`window.af`, described in [llms.txt](serve/static/llms.txt)). It can read and
point at things. It cannot start anything unless you allow that when you start the
server.

## The context bench

The project began as a bench for one question: what should an agent's model see of
its own history? That bench still runs underneath, and every agent goes through
it.

- **The ledger** keeps each piece of a conversation as a row that is never changed.
- **A context policy** decides before each model call how each row is sent: in
  full, masked by a short placeholder, or as a summary. It changes only the view.
  Built in are `none`, `mask`, `window`, `summarise` and `curate`, chosen for each
  role. A policy can also be a small script (a proof of concept).
- **`af replay`** shows what another policy would have sent for a recorded run,
  with no model calls.
- **`af fork`** re-runs a recorded run from one call with another policy, model,
  endpoint or temperature, and lists the results side by side. Nothing is scored.

```sh
./dev bin/af run --db data/af.db --root corpus/my-project --policy mask \
    --task "Which files read environment variables?"
./dev bin/af runs --db data/af.db
./dev bin/af replay RUN_ID --db data/af.db --policy mask --mask-keep 1
```

Details: [docs/context-bench.md](docs/context-bench.md).

## Reference

- [docs/reference.md](docs/reference.md): commands, environment variables, every
  session setting with its default, and the layout of the code.
- [docs/sessions.md](docs/sessions.md): budgets, questions, websites and commands.
- [docs/running.md](docs/running.md): the containers, endpoints and keys, reset,
  and running without the containers.
- [docs/context-bench.md](docs/context-bench.md): the ledger, policies, replay
  and forks.
- [docs/job-isolation.md](docs/job-isolation.md): the sandbox and its known limits.
- [docs/contracts/](docs/contracts/): the HTTP API behind the viewer, by feature.

`af <command> -h` lists the flags of a command. To check a change:

```sh
./dev go vet ./...
./dev go test ./...
```

## Status and limitations

This is an experiment by one person. It works and is in use, and anything may
change without notice, including settings and the database schema. Databases are
upgraded in place; there is no way back to an older version.

- **There is no evaluation method**, and that is deliberately undecided. Nothing
  here measures whether one setting is better than another. It records and shows,
  and you judge.
- **An answer is as good as its model.** A finding is what an agent says it
  established. The board shows where a claim came from, not that it is true.
- **What agents read can mislead them.** Pages and command output are marked as
  untrusted, which a model may ignore. The outside limits are there for that.
- **No users or roles.** One token opens the viewer, and whoever has it can do
  everything. It is meant for a machine only you use, on loopback.
- **"Only the person" relies on a header.** A caller that says it is an agent is
  refused; one with the token that does not say so counts as the person.
- **The dollar budget is an estimate** from token counts the jobs themselves
  report. The cap on your API key is the real limit.
- **The box is shared, and it is a container.** Sessions share its memory and
  CPU, and a kernel flaw reachable from a container is reachable from a command.
- **Sessions run from the viewer have fixed ceilings**, such as 30 minutes and 300
  work calls for each goal, which are constants in the code.
- **Tested with rootless Podman on Linux only.** `af` is also built for macOS and
  Windows, but the containers are unverified there, and so is Docker anywhere.

## Norma

The agent loop is [Norma](https://github.com/BaaRai/Norma) (Apache-2.0). Its
module path is `github.com/Autumn-27/norma`, so `go.mod` pins it with `replace
github.com/Autumn-27/norma => github.com/BaaRai/Norma v0.4.14`. To work against a
local checkout, point that replace at its folder. The adapter uses `harness.Query`
directly, with a `harness.Recorder` to write ledger rows and a `harness.Compactor`
that also implements `harness.ContextView` to project each request. Norma's `noa`,
`subagent` and `coordinator` packages are not used.

## Licence

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
