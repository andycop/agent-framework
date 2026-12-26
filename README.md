# agent-framework

A test bench for experimenting with how an LLM agent's context is managed. An
agent works through a read-heavy task with a few read-only tools, and every
piece of its conversation is recorded. A swappable context policy decides, for
each model request, what the model actually sees. Runs are stored in SQLite so
different policies can be compared on the same history.

Later this repo is meant to grow into a planner/worker agent framework. This
first increment is only the bench: the ledger, the policy seam, two reference
policies, the storage, three read-only tools and a small CLI.

## The idea: a context ledger plus a policy

- **Ledger.** Every content block in the conversation (the task, each assistant
  text or tool call, each tool result) is a row with a stable id (`r0`, `r1`,
  ...), a sequence number, the message it belongs to, the step that produced it,
  a role and kind, the tool name where relevant, a token size, and its original
  content kept losslessly. Rows are append-only and never edited.
- **Policy.** Before each model request a `ContextPolicy` returns per-row
  decisions: `full`, `masked` (short placeholder) or `summary`, each with a
  reason. Rows without a decision are sent full. The policy is told the step and
  the token budget. It only projects a view; the ledger is never changed.
- **Invariants** (checked by `policy.Validate`, a failing or panicking policy
  falls back to a full view and the error is recorded on the call; a policy is
  handed a deep copy of the rows, so writing into them changes nothing): the first user message is
  always full, tool calls are always full, only text, thinking and tool-result
  rows may be replaced, and no state drops a row, so a tool call is never
  separated from its result.

```go
type ContextPolicy interface {
    Name() string
    Decide(ctx context.Context, req Request) ([]Decision, error)
}
```

Built in: `none` (send everything) and `mask` (tool results older than the last
N are replaced by a placeholder naming the tool and its arguments; `--mask-keep`,
default 3).

Token sizes per row are an **estimate** (characters / 4). Where the provider
reports usage, each call also stores the reported input, output and cached
token counts; a local server that reports nothing leaves those NULL.

`af replay` re-projects a recorded run through any policy, step by step, with
no model calls. It shows what a policy would have sent for that history, not
how the model would have responded to it.

## Running

Go is not needed on the host. `./dev` runs any command in a
`golang:1.26-bookworm` container (Podman or Docker) with this repo mounted and
a persistent module/build cache volume. Modules are downloaded on first use.

```sh
./dev go vet ./...
./dev go test ./...
./dev go build -o bin/af ./cmd/af

export AF_BASE_URL=http://localhost:8080/v1   # any OpenAI-compatible endpoint
export AF_MODEL=your-model-name
export AF_API_KEY=...                          # optional for local servers

./dev bin/af run --task "Which service logged the most errors yesterday?" --root ./some-logs --policy mask
./dev bin/af runs
./dev bin/af show <run-id>
./dev bin/af replay <run-id> --policy mask --mask-keep 1
```

Paths given to `af` are inside the container, so `--root` must be under the
parent directory (for example `../some-logs`). The default database is `af.db`
in the current directory; use `--db` to change it (a plain path; Windows paths
with drive letters, backslashes, spaces or `#` are fine, but a `?` ends the
file name). It holds full prompts and file contents, so on Linux and macOS it
is created (or narrowed) to mode 0600. Windows has no such mode bits; there the
file gets the permissions of the folder it is in, so keep it in a folder only
you can read. The container uses the host network, so a model server on
localhost is reachable.

### Watching runs: `af serve`

```sh
af serve --db data/af.db              # prints the URL and opens the browser
af serve --db af.db --no-open --addr 127.0.0.1:47821
```

A read-only web viewer for the runs in a database. The page is embedded in the
binary (one HTML, CSS and JavaScript file, no build step) and makes no request
to anything but the viewer itself, so it works offline.

- **Runs** on the left, newest first; the selected run is kept in the URL.
- **Timeline** tab: the task at the top, then one block per model call (time
  runs downward) with what the model produced (thinking, text, tool calls)
  and each tool call's result beside it, colour coded by activity. Each call
  shows reported input and output tokens, duration and how many rows were
  sent full, masked or summarised. Calls collapse; a compact density helps
  on long runs. Up and down move through the nodes, Esc clears.
- **Context** tab: one column per call, the rows that were sent stacked and
  sized by tokens, coloured by state (full, masked, summary) or by activity.
  The hatched base is input the provider reported that no ledger row
  accounts for (system prompt, tool schemas, and the error of the chars/4
  estimate). "Original" size shows masked rows at their original size.
  Hovering a row highlights it in every column.
- **Detail panel**: any row's ids, tokens, the calls it was sent in and in
  which state, its full content and any policy replacement text; or a call's
  numbers and policy error.
- A run that has not ended is polled every two seconds and updated in place.

Safety: the database is opened with SQLite's `mode=ro` (plus `query_only`),
so the viewer cannot change a run, and it reads while `af run` is writing
(WAL). If no writer has the file open, SQLite creates the empty `-wal` and
`-shm` files beside it, as it must to read a WAL database; the database file
itself is not touched. The server binds to loopback only (`--addr` defaults to
`127.0.0.1:0`, a free port), answers only requests whose Host header is
localhost or a loopback address on that port (DNS rebinding), serves GET only,
and sends a strict Content-Security-Policy. All content shown is model output
or file content and is placed as text, never as HTML. A non-loopback `--addr`
is refused unless `--allow-remote` is given; there is no login, so anyone who
can reach it sees every prompt and file, and only IP-literal Host headers are
accepted. The browser is opened with `xdg-open`, `open` or `rundll32`;
`--no-open` skips it and a failure to open is only reported. If the database
does not exist yet, the page says so and picks it up when it appears.

JSON API (all GET): `/api/runs?limit=&offset=` (summaries with call, turn
and token totals), `/api/runs/{id}` (run, config, rows with a 200-character
preview, calls with their view items, decisions; read in one transaction),
`/api/runs/{id}/version` (cheap change check used for polling) and
`/api/runs/{id}/rows/{row}` (full content and decisions for one row).

### Board sessions: limits, budget and the living report

`af board run --goal "..." --root DIR` runs a planner and a pool of workers
that share a board of tasks and findings (`af board run -h` lists every
setting; `af board show ID` prints a session, and `af board export ID --out DIR`,
or `--all`, writes it to files: report, board, runs with their estimated cost,
refused requests and settings, without keys). A goal ends when the planner
calls `finish_goal`, or at a limit: `--max-model-calls`, `--max-wall-time`,
`--max-planner-wakes`, or with nothing left to do once `--max-tasks` is used
up. Each follow-on goal has the limits afresh.

- **Work budget.** `--max-model-calls` (default 300) counts work calls: the
  model calls of the workers and the reviewer. The planner's own calls are shown
  but not counted; they have their own limit, `--max-planner-calls` (default 60),
  and the closing turn its allowance. The same number in
  a session stored before this now means work calls too.
- **af serve's own budget** is money: `budget_usd` in the settings (default 100),
  for all it starts until it is restarted, by the prices per million tokens set
  for each model in Settings. A start holds the most it could cost and gives back
  what it did not use; a job that recorded no model call gets all of it back. It is
  an estimate that trusts what each job records: the firm limit on spending is a cap
  on the gateway's key, so set one there. With no
  prices set, models count as expensive ($10 in, $50
  out) and a default board session does not fit: set the prices first (0 is
  free). A start that does not fit is refused, and the person may add a fifth of
  the budget, then a fifth of that, and so on.
- **The planner divides it.** Every `add_task` names `calls`, the most model
  calls its worker may spend (2 to 100), and may name a `scope`, a folder or file
  inside `--root` that the task is confined to. A share the budget cannot give is
  refused with the figures. Shares of tasks in flight are reserved; what a task
  does not use comes back when it ends, and a retry takes a fresh share of the
  same size or is not made. `invalidate_task` with a replacement, and a worker's
  `add_task`, need `calls` too. How the budget is spent is the planner's choice.
- **Workers are held to their share**, whatever `--worker-max-turns` says. A
  worker is told its allowance, and again before its last call. If it ends
  without `complete_task`, the task's result says it ended at its allocation; the
  findings it posted stay.
- **What the planner sees.** Every wake states the budget (total, spent,
  reserved, free), the most a review can take when there is a reviewer, what each
  ended task was given, used and found, the average per finished task, and what
  is used and left of the other limits. `af board show ID` prints the same
  figures.
- **Living report.** The planner keeps a report with its `update_report` tool:
  reasoning, findings, progress and planned next steps, at most 20,000
  characters, replaced as a whole. Each wake shows it the current one. Every
  version is kept, per goal. It is what there is to read when a goal ends
  without a final answer; the viewer shows it under Answer.
- **What rests on what.** A finding is posted with a `headline`, the fact in one
  line of at most 90 characters. The planner names the findings a task builds on
  (`uses` on `add_task`), a worker those of other tasks it relied on (`used` on
  `complete_task`), and the planner those a report or the answer rests on
  (`uses`). All but the headline are optional, and what was not said stays
  unknown, apart from an empty list.
- **Why the planner woke** is recorded with each wake, in words and as causes
  (tasks finished, an answer, a late or changed answer, a time-out, a direction,
  nothing left to do), with the budget it was shown. Until database version 15
  an answer given late was recorded as "tasks finished".
- **Closing turn.** When a limit ends a goal, the workers stop and the planner
  gets one last run to bring the report up to date, able only to read the board
  and write the report. It has its own allowance, `--closing-calls` (default 6,
  0 turns it off), not counted against `--max-model-calls`, and at most five
  minutes. The outcome stays the limit. There is none when the goal was
  answered or not approved, after a stop by the person, or after an error.

### Reading websites

A team can read pages of public websites the person has named, and of no other.
There is no search tool, and only GET requests.

```sh
af board run --goal "..." --root DIR --site go.dev,example.org   # and their subdomains
```

- **Sites are listed per session**: `--site` (repeat it or use commas; `none` for
  no web access), "Sites the team may read" on a draft in the viewer, `web.sites`
  through the API, or `sites` in a chat agent's `post_goal`, whose draft you
  review before it runs. Plain host names only: no scheme, path, port, wildcard
  or address. At most 50. A session with none has no web tool at all.
- **An agent that needs another site asks** (`ask_site`), in three parts, and a request
  that lacks one is sent back to it: the site, why it is wanted (one line, at most 160
  characters) and the evidence, which is what points to the site (at most 300). You
  get a question like the others, "refuse" or "allow", and only the person can
  answer it: not the chat agent, nor any caller that says it is an agent. An
  allowed site stays allowed for the rest of the session, follow-on goals
  included; a copied session starts with the listed sites only. Silence is never
  approval: with an answer time set (`--unanswered default_after`), the default is
  refuse, and the agent goes on without the site and says so in its result. A
  worker's task waits meanwhile; the rest of the team goes on.
- **You are asked for a site once a session**, its subdomains included. An agent that asks
  for one that already has a request adds its task's need to it instead: why, and what
  points to the site. That raises no new question and nobody waits for it: the agent is
  told at once how the request stands (refused, with what you typed; unanswered since
  when; still open) and carries on without the site. Each task can add its need once a
  site, whoever works on it, and a request holds 20 besides the first. The request shows
  them under "Also needed by", with "needed by 3 tasks" beside the site.
- **You can change your answer at any time**, while the session runs or after it has
  ended: "Allow it after all" or "Withdraw it" under the decisions answered, or `af board
  decide` once more. Nobody else can. On an ended session it holds for the goals you run
  there from then on, so a site you refused can be allowed and used by a follow-on goal.
  Every answer stays on the record, with who and when. A withdrawn site is refused to new
  requests and connections within about a second; a download already under way finishes.
- **What was added after you answered is shown apart from what waits for you.** "Updated
  since you answered: no answer needed" on the session names the site, how many tasks
  need it now and how many are new, and the session's row in the list says "1 website
  request updated", also after the session has ended. It goes when you open the request
  or mark it as seen (`af board seen SESSION D1`), and comes back when another task needs
  the site. Every agent reads which sites are allowed, refused, unanswered and closed.
- **What an agent gets** from `web_fetch`: the status, the address it ended at, the
  type, and the page as text (title, description, headings, text, and a list of its
  links), 200 lines at a time with `offset`, marked as untrusted. JSON and plain text
  come as they are; other types give only their type and size. A page is read to 2 MiB and
  its text cut at 512 KiB.
- **Which names exist** (`dns_lookup`): up to 50 host names in one call, a line for each
  with its records (A, AAAA and CNAME, or MX, TXT and NS when asked for), "does not
  exist", "no record", or "no answer", which means it is not known. "No record" is no
  proof that a name exists: some name servers say it of every name they do not have. Only the listed and allowed
  sites and names below them, since a name one looks up is told to whoever runs its
  domain. An address inside a private network is shown and marked, and never connected to.
- **A first look at many hosts** (`host_check`): up to 20 in one call, a line for each: its
  answers over https and http, whether http leads to https, where it ends up (a redirect
  to a site that is not listed is reported, not followed), the first page's title,
  whether it looks like a sign-in and why, its addresses, some response headers, the names
  of the cookies it sets (never their values), and its certificate: for whom, by whom, until
  when and for which names (the first 30). A certificate that is not trusted is described,
  and nothing is asked over it. The rules and the pace are those of a page. **Each host
  counts as 2 page fetches**, whatever comes of it. One call takes at most 5 minutes:
  with a long `--site-delay` ask for fewer hosts at a time, since those left over have failed.
- **Limits**: `--max-fetches` (`web.max_fetches`, default 200) for the whole
  session, `--max-lookups` (`web.max_lookups`, default 2000, at most 20000) names looked
  up, 5 redirects a page, 20 seconds a page (`--fetch-timeout`,
  `web.timeout_seconds`, at most 120), and one request a second to a host. For a site
  that answers "too many requests" (429), ask for more time between requests:
  `--site-delay 5` for every site, or `--site-delay example.org=5,go.dev=2`
  (`web.site_delay_seconds`, 1 to 60). All workers of the session share it, pages and
  the connections of commands alike. The planner reads in every wake what is left of
  the fetches, the lookups and, if commands may download, the megabytes.
- **A host that keeps failing is closed for the session**: after `--site-failures`
  (`web.site_failures`, default 5, at most 100) failures in a row, over the whole team,
  nothing more is sent to it, and whoever asks is told since when it fails. A failure is
  a connection that is not made, no answer in time or, for a page and a host check, a
  server error (5xx). An answer starts the count again. "Too many requests" is no failure:
  the agent is told to slow down, and for how long if the site says so. **A command's https
  connections show only whether they were made**, so a site that answers a command's
  requests with errors is not closed for that; the next limit is what stops those. It is
  the host that is closed, not its site: `old.example.org` can be down while `example.org`
  works. Open one again under Websites, or with `af board reopen-site SESSION HOST`; only
  the person can.
- **One task may make so many requests to one site**: `--max-site-requests`
  (`web.max_site_requests_per_task`, default 40, at most 2000), subdomains included: pages,
  hosts checked and connections of commands together. Past that it is refused, and told to
  go on without. A survey of many hosts of one site needs more: raise it on the draft.
- **Who has it**: workers and the reviewer, when there is a site. A tool list of your
  own replaces that: name `web_fetch` in `--worker-tools`, `--planner-tools` or
  `--reviewer-tools`. The other two come with it.
- **On record**: every request, lookup and check, with who asked, for what, and what came
  of it or why it was refused. See Websites in a session, `af board show`, and `web.json` in
  an export.

An agent can put any text into the address it asks a listed site for, and so tell
that site what it has read. List only sites you are content to send requests to.
What enforces all this, and where, is in `docs/job-isolation.md`.

### Running commands

A team can run shell commands (tests, builds, scripts it writes) in the box: a
container of its own, on no network, with no key and no access to the board. Off by
default, per session. Only the app container has a box (`./run app up`); a desktop
`af serve` and `af board run` from a shell have none, and offer no such tool.

- **Turn it on**: "Let the team run commands" on a draft in the viewer (block
  "Running commands"), `box.enabled` through the API, or `--box` for `af board`.
- **Where a command runs**: in the worker's own copy of the session's folder, or of the
  task's scope when the planner set one. The originals are read-only there and never
  change. Workers cannot see each other's copies. A worker keeps its copy from one task
  to the next.
- **Nothing outlives its command.** When a command returns or its time is up, everything it
  started is killed, however it was put in the background. A worker's commands run one at a
  time.
- **Thrown away at the end**: when the goal ends, whatever the outcome, its copies are
  removed. A follow-on goal starts from a fresh copy. What is worth keeping must be in a
  finding or a task result, and the agents are told so. "Keep the files"
  (`box.keep`, `--keep-box`) leaves them until the app goes down, to look at:
  `podman exec -it af-app-box ls /work` (the container is `<app name>-box`).
- **Reaching websites** is a second switch, also off: "Commands may reach the listed
  sites" (`box.network`, `--box-network`). Commands can then connect to the session's
  sites, those you allow when asked included, over http and https, and to nothing else:
  not your home network, not this machine, not another site. The way is a proxy named in
  `HTTP_PROXY` and `HTTPS_PROXY`, which curl, wget, git, pip, Go and most programs use by
  themselves; a program that ignores them reaches nothing, and names cannot be looked up
  without it. An agent that needs another site asks with `ask_site`, and a site you allow
  works at once, also for a command that is running. Every connection is on record under
  Websites: who, which host, how much went each way, or why it was refused. **Any site you
  list is also somewhere data can be sent**: a command can upload to it whatever it has
  read. The proxy sees hosts and volumes, not content.
- **What an agent gets** from `run_command`: the exit code, the time, and stdout and
  stderr together, at most 200 lines: the start and the end of a longer output. It reads
  the rest with `output_of` and `offset`, without running anything again. 256 KiB of an
  output are kept, half from each end.
- **Limits**: `--max-commands` (`box.max_commands`, default 200, at most 2000 in the
  viewer) for the whole session; `--command-timeout` (`box.timeout_seconds`, default 60,
  at most 600) for one command, which is then killed with all it started. An agent can
  ask for less time, not more. For commands that reach websites, over the whole session:
  `--max-download-mb` (`box.max_download_mb`, default 200, at most 5000) and
  `--max-connections` (`box.max_connections`, default 2000, at most 10000).
- **Who has it**: the workers. A tool list of your own replaces that: name
  `run_command` in `--worker-tools`, `--planner-tools` or `--reviewer-tools`.
- **On record**: every command, with who ran it, its exit code, time and clipped output,
  or why it was refused. See Commands in a session, `af board show`, and
  `commands.json` in an export.
- **What can be run** is what the box's image has. `./run app box-image` builds one,
  `localhost/af-box:latest`, from `box/Containerfile`: the image `./run` uses for
  everything (a shell, Go and the usual Unix tools) with curl, jq, python3, git, wget
  and ripgrep (`rg`) in it, and nothing else added. It needs the network while it
  builds, and nothing of the repo goes into it. `./run app up` takes that image for the
  box when it is there and the plain one otherwise, and says which it took and whether
  the six tools are in it; `./run app check` runs each of them in the box. Build it
  again to bring it up to date; a running box changes only at the next `./run app down`
  and `up`. There are no Node or Python packages: point `AF_APP_BOX_IMAGE` at an image
  with your tooling and dependencies installed, since without the switch above nothing can be downloaded in the box (a Go
  project needs its modules vendored or in the image, and its first build compiles the
  standard library: half a minute here with two workers at it). It needs `sh`, and only its `PATH` is passed on to commands.

The read-only file tools go on reading the originals. What the box can and cannot reach
is in `docs/job-isolation.md`.

### The file tools

`read_file`, `grep` and `list_dir` see only `--root`. Every open goes through
Go's `os.Root`, so the operating system refuses anything outside it. Paths are
relative to the root and use `/` on every platform (Windows also accepts `\`);
results show root-relative paths, and error messages do not reveal where the
root is on the host. Refused: `..` escapes, absolute paths outside the root, on
Windows drive-relative, UNC and device paths and reserved names such as `NUL`,
and any symbolic link inside the root (or, on Windows, junction), even one that
points inside it; `grep` does not follow them while walking. A symlink given as
`--root` itself is resolved and allowed. FIFOs, devices and other non-regular
files are not read; on Linux and macOS the open is non-blocking so a FIFO cannot
hang a run. Files with CRLF line endings are read without the CR.

`af run` limits: `--max-turns` (default 30, at least 1) and `--max-duration`
(default 15m, above zero). The duration bounds the whole run, including a model
call that has stalled; the run is still recorded with its end and reason. The
same holds for Ctrl+C, SIGTERM (for example a container stop) and, on Windows,
closing the console window.
Norma's request retries and empty-response re-requests are switched off, so
each recorded call is exactly one HTTP request and its reported usage is
complete; a failed request ends the run. If a store write fails, the run stops
at once with reason `bench_error`.

To get a run to replay without a model, the end-to-end test can keep its
database:

```sh
./dev sh -c 'AF_KEEP_DB=/src/agent-framework/tmp/demo.db go test -count=1 -run TestEndToEnd ./adapter'
./dev bin/af runs --db tmp/demo.db
```

### Release binaries

`./build` cross-compiles `af` through `./dev` into `dist/`: static (CGO off),
`-trimpath`, stripped. With no arguments it builds all six targets; name one or
more to build only those, and it prints each file with its size.

```sh
./build                 # dist/af-{linux,darwin}-{amd64,arm64}, dist/af-windows-{amd64,arm64}.exe
./build darwin/arm64    # just one
```

The binaries need nothing installed beside them. Run them directly on each
machine (`af run --root ...` with the `AF_*` variables set); `./dev` and `./run`
are only for this Linux development host. `cmd/affwd` is Linux-only sandbox
plumbing and is not part of `dist/`.

### Sandboxed runs against a code base

`./run` executes `af run` in a locked-down container: the binary and a
snapshot of a code base are mounted read-only, `data/` is the only writable
path, the root filesystem is read-only, capabilities are dropped, and the
container sits on an internal network that reaches other containers on it and
nothing else (no host, LAN or internet).

```
./run snapshot ../some-repo some-repo origin/main   # committed files only, into corpus/
./run check some-repo                               # probes what the sandbox can and cannot do
AF_GATEWAY_TARGET=host:port ./run gateway up        # forwarder to the model gateway, one address only
AF_BASE_URL=http://gateway:PORT/v1 AF_MODEL=... AF_API_KEY=... ./run some-repo --task "..."
./dev bin/af runs --db data/af.db                   # read results outside the sandbox
```

`./run gateway up` starts `affwd` (`cmd/affwd`), a TCP forwarder that sits on
both the sandbox network and an outside network and relays to the single
address in `AF_GATEWAY_TARGET`. It is the only way out of the sandbox. Without
it, runs fail closed. `./run gateway down` stops it.

### The whole app in a container: `./run app`

`./run app up` starts `af serve --write` inside a container with the same
lock-down as a run (rootless, read-only root filesystem, no capabilities,
no-new-privileges, your own uid, the internal network only). Every run, fork,
board session and chat started from the page is a process of that server, so
it runs inside the same container; the page cannot start anything on the host.

```
./run gateway up             # the forwarder: the app's only way to the model gateway
./run app up                 # prints the viewer's address, http://127.0.0.1:47821/#t=...
./run app url                # prints the same address again
./run app url --new          # replaces it with a new one (restarts a running app; the old one stops working)
./run app status             # running or not, and the published port
./run app check              # probes the sandbox from inside the app container, then af selftest
./run app down               # stops and removes the container
./run app known save         # keeps the settings as they are now as the known state (--db: the database too, app down;
                             # --replace: instead of the one there, which is kept beside it)
./run app reset              # archives everything and starts again from the known state (--seed: with its database;
                             # --no-export: without writing the sessions out)
```

- Viewer: published on the host's `127.0.0.1` only, port `AF_APP_PORT`
  (default 47821; 8700 to 8900 are refused).
- **The address is durable by default.** It carries the viewer's token
  (`#t=`), which works in any number of tabs, any number of times, and
  across `./run app down` and `up`, until `./run app url --new` replaces it.
  - **Where the token lives.** It is 32 random bytes, kept on the host in
    the data folder's `viewer-token` file (mode 0600). It is handed to af
    serve the same hidden way as the keys, so it is never on a command line,
    in `podman inspect`, or in the container log. Sandboxed jobs cannot read
    the file. `./run app check` proves all three, and that the address
    works and a wrong token does not.
  - **What that means.** Anyone on this machine who can read your browser's
    command line or history, or that file, can open the viewer. That is
    fine on a machine only you use.
  - **The stricter mode.** `AF_APP_ADDRESS=once ./run app up` brings back
    one-time addresses: each works once, within a minute, and
    `./run app url` mints the next.
- **One-time codes.** They come only from a socket inside the container.
  It answers only a process started by `podman exec` (parent pid 0 in the
  container), as `./run app up` and `./run app url` are, and refuses every
  process started inside the container.
- **No peer check.** A published port hides which local account connects,
  so the Linux same-user check is off in this mode (`af serve
  --in-container`), and access rests on the token. The Host header check,
  the token on every API route and the start limits all hold.
  `--in-container` refuses to start outside a container.
- Mounts: `/app/af` the binary (`bin/af`), read-only; `/app/corpus` the
  `corpus/` folder, read-only; `/app/data` the `data/` folder, read-write, with
  the database (`af.db`) and `settings.json`. Runs may read the snapshots under
  `corpus/`; make them with `./run snapshot`.
- Network: only forwarders. The default endpoint goes through `af-gateway`
  (`./run gateway up`): inside, `AF_BASE_URL` is `http://gateway:<port of
  AF_GATEWAY_TARGET>` plus the path of your `AF_BASE_URL` (or
  `AF_APP_BASE_URL` as given). Each named endpoint in `data/settings.json`
  (`model_endpoints`, listed with `af settings --endpoints`) gets a forwarder
  of its own, `<app name>-fwd-<host>`, started by `./run app up`: one per
  host, relaying each of that host's ports to the one address the host name
  resolved to on the host at start (or a pin in `AF_APP_RESOLVE`,
  `host=ip,host=ip`). On the internal network the forwarder carries the
  endpoint's own host name, so URLs need no rewriting and HTTPS names still
  match. An endpoint given by IP address, `localhost` or the host name
  `gateway` cannot be forwarded this way and is left out, with a note, and
  so is one whose name resolves to this machine (loopback, link-local,
  unspecified or a container bridge gateway) unless pinned in
  `AF_APP_RESOLVE`. Forwarders listen on their internal-network address
  only, so containers on the outside network cannot use them as relays
  (`af-gateway` started before this change listens everywhere until
  restarted with `./run gateway down` and `./run gateway up`). `./run app
  down` and `status` cover these forwarders too; a failed `./run app up`
  removes exactly the containers it started.
- Web pages: `./run app up` also starts `<app name>-fetcher`, the only container
  that asks websites for pages and looks names up ("Reading websites" above). It is `affwd -fetch`,
  on the outside network and the internal one, where it listens on port 47799
  (`AF_APP_FETCHER_PORT`). It answers only af serve, by a token made at each start
  and handed to both the way the keys are. Jobs cannot connect to it. It needs an
  up-to-date `bin/affwd` (`./dev go build -o bin/affwd ./cmd/affwd`). `./run app
  down`, `status` and `check` cover it. The same process is the proxy for commands
  ("Reaching websites" above), on a socket in the volume `<app name>-proxy`, which only
  it and the box have.
- Commands: `./run app up` also starts `<app name>-box`, where the commands of sessions
  that may run any are run ("Running commands" above). It is on no network, and the
  proxy's socket is its one way out. af serve
  asks it over a socket in a small volume of the same name, with a token made at each
  start. Read-only root file system, `corpus/` read-only, no key. Its own limits:
  `AF_APP_BOX_MEMORY` (default 2g, for the commands), `AF_APP_BOX_WORK` (2g, for all
  copies; they are kept in memory, so the container's limit is the two together),
  `AF_APP_BOX_CPUS` (2), `AF_APP_BOX_PIDS` (512) and `AF_APP_BOX_IMAGE` (default: the
  image `./run app box-image` built, if there is one). It is
  `affwd -box`, so it too needs an up-to-date `bin/affwd`. `./run app down`, `status`,
  `reset` and `check` cover it.
- Keys: `AF_API_KEY` and each `AF_KEY_<NAME>` an endpoint names (all from
  `.env`) are piped into the container after it starts as `VAR=value` lines,
  into memory, read into the server's environment and deleted. They are not
  in the image, not in any container's stored configuration (`./run app
  check` searches `podman inspect` of the app, its forwarders and
  `af-gateway`) and not on any disk the container sees. `./run <name>` and
  `./dev` also keep `AF_API_KEY` out of `podman inspect`: they pass it on a
  file descriptor (`--preserve-fds`). Docker has no such option, so there
  they still use `-e`.
- Setup mode is off unless asked for: `./run app up --setup` lets the page
  change the named endpoints (base URL and the name of the variable holding
  each key) and the run folders, saved to `data/settings.json`. The settings
  file never holds a key (saving one is refused). The forwarders and keys are
  fixed when the container starts, so a new or changed endpoint works only
  after `./run app down` and `./run app up`. Inside the container only
  `/app/corpus` holds code to read: do not add `/app` or `/app/data` as a run
  folder, since runs could then read the database.
- **Known state and reset.** The known state is a folder beside the data
  folder, `known-state/` (or `AF_APP_KNOWN`): `settings.json` and, if you
  want one, `af.db`. The container gets it read-only. `./run app reset`
  - stops the app (and any job it is running);
  - makes `archive/<UTC time>/` beside the data folder, with `report.txt` and
    `report.json` (what differed from the known state), `sessions/` (every
    session as files) and `data/`;
  - moves the database, its copies, `settings.json` and every file that is
    not af's into `data/` there. It deletes nothing. The viewer token and
    `logs/` stay (the logs are copied);
  - puts the known settings in place, starts the app with the options it had
    if it was running, and prints a one-line summary and the archive's path.

  It refuses when there is no known state, and nothing resets by itself: not
  `./run app up` either. The archive's `data/` is the old state as it was,
  so a key someone wrote into it is still there; the report and the sessions
  hold none.
- **What differs, and what was refused.** Settings shows a "Known state"
  block, and `af state report --db FILE --known DIR [--json]` prints the same
  and more: settings that differ and who changed them through the viewer,
  files in the data folder that are not af's, and the requests that were
  refused, by session and agent. A session's header shows "refused: N".
  Refusals and settings changes are counted from the start of the database,
  so a reset begins at zero.
- Overrides: `AF_APP_PORT`, `AF_APP_KNOWN`, `AF_APP_NAME`, `AF_APP_BIN`, `AF_APP_DATA`,
  `AF_APP_DB`, `AF_APP_BASE_URL`, `AF_APP_RESOLVE`, `AF_APP_FETCHER_PORT`, `AF_OUTSIDE_NETWORK`,
  `AF_APP_BOX_IMAGE`, `AF_APP_BOX_MEMORY`, `AF_APP_BOX_WORK`, `AF_APP_BOX_CPUS`, `AF_APP_BOX_PIDS`,
  `AF_CHECK_PORT` (the host port `./run app check` listens on to prove the
  host is unreachable; default a free one), `AF_CHECK_LAN_ADDR` (`host:port`)
  and `AF_CHECK_LAN_NAME` (a service and a name on your own network that
  `./run app check` proves the app cannot reach or resolve; both probes are
  skipped when unset), `AF_MEMORY`, `AF_CPUS`,
  `AF_APP_JAIL` (`off` starts jobs without the job sandbox), `AF_APP_ADDRESS`
  (`once` for one-time addresses instead of the durable one), `AF_DATA` (the
  data folder for `./run <name>` and, unless `AF_APP_DATA` is set, the app;
  default `data/`; use a scratch folder for tests); `./run app up` passes
  `--setup` and `--agent-may-start` on to `af serve`.

What separates the server from the jobs it starts. Every process in the
app container runs as one uid, so the separation comes from the kernel
(details, options weighed and limits: `docs/job-isolation.md`):

- The server marks itself not dumpable at start, so nothing can read its
  environment (every key) or memory (the token) through `/proc` or ptrace.
  The claim socket refuses every process started inside the container.
  Each job gets only the key of its own endpoint (`af fork`: the keys of
  the endpoints it uses).
- The job sandbox (on unless `AF_APP_JAIL=off`; `af serve --jail-jobs`) puts
  each run, fork, chat and board runner in its own Landlock domain with a
  seccomp filter and process limits. A job cannot:
  - read, signal or see the command line of the server or another job;
  - read, write, replace, re-mode or ACL `settings.json` or the database, or
    create anything in `/app/data`;
  - read the corpus outside its own root, write the container's `/tmp`, or
    connect to the claim socket;
  - bind any socket, or connect anywhere but its endpoints' ports;
  - run anything but af.

  Jobs together stop 96 processes short of the container's limit, and the
  OOM killer takes a job before af serve. Where the kernel cannot provide
  the sandbox (Landlock below version 6), af serve refuses to start.
  `./run app check` proves each property with an unsandboxed job as the
  control.
- Jobs do not open the database. Each has a private channel to af serve,
  which applies only what concerns that job's own runs and sessions (a chat
  may act on any session). This holds outside the container too. A job loses
  its store, and stops, when its server stops, and that includes a session's
  background runner.
- Still shared: one memory limit and one kernel. This is sound in front of
  read-only tools and web fetch, not as the only wall for arbitrary code. That
  is why commands run in the box and never in a job.
  `docs/job-isolation.md` has the limits.

Symlinks into other repos are not supported. A link inside `corpus/` that
points outside it names a path that does not exist in the container (only
`corpus/` is mounted), and the file tools refuse every symlink anyway. Use
`./run snapshot`, which copies a repo's committed files, so a working tree's
`.env` and other untracked files never reach the model.

Tested with rootless Podman on Linux only. Mac and Windows (Podman machine or
Docker Desktop) are unverified; Docker in particular may not publish ports
for a container whose only network is internal.

### Environment

| Variable      | Meaning                                                    |
|---------------|------------------------------------------------------------|
| `AF_BASE_URL` | OpenAI-compatible base URL (required for `af run`)         |
| `AF_MODEL`    | Model name sent to the endpoint (required for `af run`)    |
| `AF_API_KEY`  | Bearer key; optional, a placeholder is sent when unset     |
| `AF_GO_IMAGE` | Override the container image used by `./dev`              |

Nothing about the endpoint, key or model is hard-coded.

## Layout

```
cmd/af/     CLI: run, runs, show, replay, serve
ledger/     Row, State, Kind, TokenCounter (chars/4 estimate), Builder, Store interface
policy/     ContextPolicy, Decision, Validate, Project, CheckPairs; none and mask
store/      SQLite (modernc.org/sqlite, no CGO): runs, rows, calls, decisions
jobstore/   the private channel through which jobs of af serve use the store
adapter/    plugs the ledger and a policy into Norma's harness loop
replay/     offline re-projection of a recorded run through a policy
serve/      read-only web viewer (af serve): JSON API plus embedded static page
web/        reading public websites: the rules, the fetcher, a page as text, and the proxy for commands
box/        running commands: the interface to the box, and the agent inside it
tools/      read_file (paged), grep (capped), list_dir; all confined to --root via os.Root
dev         container wrapper for go and the CLI
build       release binaries for Linux, macOS and Windows into dist/
```

The tables are meant to be read directly, e.g.
`sqlite3 af.db 'select step, est_view_tokens, est_full_tokens, input_tokens from calls where run_id = ...'`.

## Norma

The agent loop is [Norma](https://github.com/BaaRai/Norma) (Apache-2.0). Its
module path is `github.com/Autumn-27/norma`, so `go.mod` pins it with `replace
github.com/Autumn-27/norma => github.com/BaaRai/Norma v0.4.14`. To work
against a local checkout, point that replace at its folder. The adapter uses `harness.Query` directly, with a
`harness.Recorder` to write ledger rows and a `harness.Compactor` that also
implements `harness.ContextView` to project each request. Norma's `noa`,
`subagent` and `coordinator` packages are not used.

## Not built yet

- LLM curator policies (a model weighing each row's token cost against its
  importance).
- A summarisation policy.
- An evaluation method. This is explicitly undecided.

## Licence

Apache License 2.0. See `LICENSE` and `NOTICE`.
