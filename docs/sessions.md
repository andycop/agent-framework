# Board sessions in detail

How a session spends its budget, asks for things, reads websites and runs
commands. The [README](../README.md) has the short version, and
[reference.md](reference.md#session-settings) lists every setting with its default.

A setting is written here as its command line flag, with its key in the viewer and
the API in brackets.

## Life of a session

`af board run --goal "..." --root DIR` creates a session and runs it. From the
viewer, the chat agent prepares a **draft**, whose settings you can change until you
press Run. `af board draft` makes a draft from the shell.

A goal ends in one of these ways:

- the planner calls `finish_goal`, and the reviewer, if there is one, approves;
- a limit: `--max-model-calls`, `--max-planner-calls`, `--max-planner-wakes` or
  `--max-wall-time`, or nothing left to do once `--max-tasks` is used up;
- the reviewer has rejected the answer `limits.max_rejections` times (default 3);
- you stop it, or it fails (three planner runs in a row that end in an error).

When it has ended you can:

- add a **follow-on goal** (`af board goal SESSION "..."`), worked on with the same
  board once you run it. Each goal has the limits on calls, time and wakes afresh;
  the limits on websites and commands are for the whole session. At most 10 goals a
  session. Success criteria apply to the first goal only;
- **copy** it to a new draft (`af board copy SESSION`), plainly, or with its findings
  and finished tasks (`--with-board`). The two are independent from then on;
- **export** it (`af board export SESSION --out DIR`, or `--all`): the report, the
  board, the runs with their estimated cost, refused requests, web requests,
  commands and settings, without keys.

`af board show SESSION` prints a session: tasks, findings, runs, budget and the end
of the event log.

## Budgets and the living report

- **Work budget.** `--max-model-calls` (default 300) counts work calls: the model
  calls of the workers and the reviewer. The planner's own calls are shown but not
  counted; they have their own limit, `--max-planner-calls` (default 60), and the
  closing turn its allowance.
- **The planner divides it.** Every `add_task` names `calls`, the most model calls
  its worker may spend (2 to 100), and may name a `scope`, a folder or file inside
  `--root` that the task is confined to. A share the budget cannot give is refused
  with the figures. Shares of tasks in flight are reserved; what a task does not use
  comes back when it ends, and a retry takes a fresh share of the same size or is not
  made. `invalidate_task` with a replacement, and a worker's `add_task` (only with
  `--workers-add-tasks`), need `calls` too. How the budget is spent is the planner's
  choice.
- **Workers are held to their share**, whatever `--worker-max-turns` says. A worker is
  told its allowance, and again before its last call. If it ends without
  `complete_task`, the task's result says it ended at its allocation; the findings it
  posted stay.
- **What the planner sees.** Every wake states the budget (total, spent, reserved,
  free), the most a review can take when there is a reviewer, what each ended task was
  given, used and found, the average per finished task, and what is used and left of
  the other limits. `af board show` prints the same figures.
- **Living report.** The planner keeps a report with its `update_report` tool:
  reasoning, findings, progress and planned next steps, at most 20,000 characters,
  replaced as a whole. Each wake shows it the current one. Every version is kept, per
  goal. It is what there is to read when a goal ends without a final answer.
- **What rests on what.** A finding is posted with a `headline`, the fact in one line
  of at most 90 characters. The planner names the findings a task builds on (`uses` on
  `add_task`), a worker those of other tasks it relied on (`used` on
  `complete_task`), and the planner those a report or the answer rests on (`uses`).
  All but the headline are optional, and what was not said is shown as unknown.
- **Why the planner woke** is recorded with each wake, in words and as causes (tasks
  finished, an answer, a late or changed answer, a time-out, a direction, nothing left
  to do), with the budget it was shown.
- **Closing turn.** When a limit ends a goal, the workers stop and the planner gets one
  last run to bring the report up to date, able only to read the board and write the
  report. It has its own allowance, `--closing-calls` (default 6, 0 turns it off), not
  counted against `--max-model-calls`, and at most five minutes. The outcome stays the
  limit. There is none when the goal was answered or not approved, after a stop by the
  person, or after an error.

### The server's budget in dollars

`af serve` has a budget for everything it starts until it is restarted: `budget_usd`
in its settings (default 100), counted by the prices per million tokens set for each
model in Server settings.

- A start holds the most it could cost and gives back what it did not use. A job that
  recorded no model call gets all of it back.
- A model with no price counts at the highest prices set on its endpoint. With none
  set there, it counts at $10 in and $50 out, and the estimate comes out far too high:
  set the prices first. 0 is free. The advice names the model, and the roles that use it.
- Giving a model's context window in Server settings lowers what a session reserves. An
  unknown window counts as 200,000 tokens for every call.
- The budget only advises. The worst case is shown beside Run, marked when it is more
  than is left, and the start goes ahead all the same.
- A draft's Session settings start with "Size and cost": the settings the worst case is
  worked out from, with the estimate split into the planner's part and the work's. The
  settings under Advanced do not change it.
- A role without a model of its own runs on the endpoint's default model, and is counted at
  it. A named endpoint has no default: choose a model for each role there. The reviewer's
  model counts only when a reviewer checks the answer.
- It is an estimate that trusts what each job records. The firm limit on spending is a
  cap on the endpoint's key, so set one there.

The server also counts model calls (3000) and input tokens (200 million), which advise
in the same way. What it does refuse is a start over its limits on starts (20 an hour, 60
in all until it is restarted) and running sessions (3). None of this holds
for `af board run` from a shell, which has only the session's own limits.

## Questions for the person

- **What comes back to you** (`--escalate`, `escalation.kinds`): by default a decision
  the planner cannot settle from the goal, and a task that failed its attempts.
  Questions from workers are off by default. A request for a website always comes to
  you.
- **When nobody answers** (`--unanswered`, `escalation.unanswered`):
  - `hold`, the default for sessions from the chat: the question waits with no time
    limit. Its task is paused and the rest goes on. When nothing else can go on, the
    session parks, with its wall time stopped.
  - `default_after`, the default from the shell: the question's own default applies
    after `--decision-wait` (default 5 minutes). It can still be answered late.
- **Answering**: in the viewer, or `af board decide SESSION D1 --answer OPTION`.
- **Directions**: `af board direct SESSION --text "..."`, or "Give a direction" in the
  viewer, tells the planner or one task something while the session runs. It can also
  cancel a task, reopen a failed one or ask for a new plan.
- **Stopping**: `af board stop SESSION`, or Stop in the viewer.

## Reading websites

A team can read pages of public websites the person has named, and of no other. There
is no search tool, and only GET requests.

```sh
af board run --goal "..." --root DIR --site example.org,example.com   # and their subdomains
```

- **Sites are listed per session**: `--site` (repeat it or use commas; `none` for no web
  access), "Sites the team may read" on a draft in the viewer, `web.sites` through the
  API, or `sites` in the chat agent's `post_goal`, whose draft you review before it
  runs. Plain host names only: no scheme, path, port, wildcard or address. At most 50. A
  session with none has no web tool at all.
- **An agent that needs another site asks** (`ask_site`), in three parts, and a request
  that lacks one is sent back to it: the site, why it is wanted (one line, at most 160
  characters) and the evidence, which is what points to the site (at most 300). You get
  a question like the others, "refuse" or "allow", and only the person can answer it:
  not the chat agent, nor any caller that says it is an agent. An allowed site stays
  allowed for the rest of the session, follow-on goals included; a copied session starts
  with the listed sites only. Silence is never approval: with an answer time set
  (`--unanswered default_after`), the default is refuse, and the agent goes on without
  the site and says so in its result. A worker's task waits meanwhile; the rest of the
  team goes on.
- **You are asked for a site once a session**, its subdomains included. An agent that
  asks for one that already has a request adds its task's need to it instead: why, and
  what points to the site. That raises no new question and nobody waits for it: the
  agent is told at once how the request stands (refused, with what you typed; unanswered
  since when; still open) and carries on without the site. Each task can add its need
  once a site, whoever works on it, and a request holds 20 besides the first. The request
  shows them under "Also needed by".
- **You can change your answer at any time**, while the session runs or after it has
  ended: "Allow it after all" or "Withdraw it" under the decisions answered, or `af board
  decide` once more. Nobody else can. On an ended session it holds for the goals you run
  there from then on, so a site you refused can be allowed and used by a follow-on goal.
  Every answer stays on the record, with who and when. A withdrawn site is refused to new
  requests and connections within about a second; a download already under way finishes.
- **What was added after you answered is shown apart from what waits for you.** "Updated
  since you answered" on the session names the site, how many tasks need it now and how
  many are new, and the session's row in the list says so too, also after the session has
  ended. It goes when you open the request or mark it as seen (`af board seen SESSION
  D1`), and comes back when another task needs the site. Every agent reads which sites are
  allowed, refused, unanswered and closed.
- **What an agent gets** from `web_fetch`: the status, the address it ended at, the type,
  and the page as text (title, description, headings, text, and a list of its links), 200
  lines at a time with `offset`, marked as untrusted. JSON and plain text come as they
  are; other types give only their type and size. A page is read to 2 MiB and its text cut
  at 512 KiB.
- **Which names exist** (`dns_lookup`): up to 50 host names in one call, a line for each
  with its records (A, AAAA and CNAME, or MX, TXT and NS when asked for), "does not
  exist", "no record", or "no answer", which means it is not known. "No record" is no
  proof that a name exists: some name servers say it of every name they do not have. Only
  the listed and allowed sites and names below them, since a name one looks up is told to
  whoever runs its domain. An address inside a private network is shown and marked, and
  never connected to.
- **A first look at many hosts** (`host_check`): up to 20 in one call, a line for each: its
  answers over https and http, whether http leads to https, where it ends up (a redirect
  to a site that is not listed is reported, not followed), the first page's title, whether
  it looks like a sign-in and why, its addresses, some response headers, the names of the
  cookies it sets (never their values), and its certificate: for whom, by whom, until when
  and for which names (the first 30). A certificate that is not trusted is described, and
  nothing is asked over it. The rules and the pace are those of a page. **Each host counts
  as 2 page fetches**, whatever comes of it. One call takes at most 5 minutes: with a long
  `--site-delay` ask for fewer hosts at a time, since those left over have failed.
- **Limits**, for the whole session: `--max-fetches` (`web.max_fetches`, default 200) and
  `--max-lookups` (`web.max_lookups`, default 2000, at most 20000) names looked up; 5
  redirects a page, 20 seconds a page (`--fetch-timeout`, `web.timeout_seconds`, at most
  120), and one request a second to a host. For a site that answers "too many requests"
  (429), ask for more time between requests: `--site-delay 5` for every site, or
  `--site-delay example.org=5,example.com=2` (`web.site_delay_seconds`, 1 to 60). All
  workers of the session share it, pages and the connections of commands alike. The planner
  reads in every wake what is left of the fetches, the lookups and, if commands may
  download, the megabytes.
- **A host that keeps failing is closed for the session**: after `--site-failures`
  (`web.site_failures`, default 5, at most 100) failures in a row, over the whole team,
  nothing more is sent to it, and whoever asks is told since when it fails. A failure is a
  connection that is not made, no answer in time or, for a page and a host check, a server
  error (5xx). An answer starts the count again. "Too many requests" is no failure: the
  agent is told to slow down, and for how long if the site says so. **A command's https
  connections show only whether they were made**, so a site that answers a command's
  requests with errors is not closed for that; the next limit is what stops those. It is the
  host that is closed, not its site: `old.example.org` can be down while `example.org` works.
  Open one again under Websites, or with `af board reopen-site SESSION HOST`; only the person
  can.
- **One task may make so many requests to one site**: `--max-site-requests`
  (`web.max_site_requests_per_task`, default 40, at most 2000), subdomains included: pages,
  hosts checked and connections of commands together. Past that it is refused, and told to
  go on without. A survey of many hosts of one site needs more: raise it on the draft.
- **Who has it**: workers and the reviewer, when there is a site. A tool list of your own
  replaces that: name `web_fetch` in `--worker-tools`, `--planner-tools` or
  `--reviewer-tools`. The other two come with it.
- **On record**: every request, lookup and check, with who asked, for what, and what came of
  it or why it was refused. See Websites in a session, `af board show`, and `web.json` in an
  export.

An agent can put any text into the address it asks a listed site for, and so tell that
site what it has read. List only sites you are content to send requests to. What enforces
all this, and where, is in [job-isolation.md](job-isolation.md).

## Running commands

A team can run shell commands (tests, builds, scripts it writes) in the box: a container
of its own, on no network, with no key and no access to the board. Off by default, per
session. Only the app container has a box (`./run app up`); a desktop `af serve` and `af
board run` from a shell have none, and offer no such tool.

- **Turn it on**: "Let the team run commands" on a draft in the viewer (block "Running
  commands"), `box.enabled` through the API, or `--box` for `af board`.
- **Where a command runs**: in the worker's own copy of the session's folder, or of the
  task's scope when the planner set one. The originals are read-only there and never change.
  Workers cannot see each other's copies. A worker keeps its copy from one task to the next.
  The read-only file tools go on reading the originals.
- **Nothing outlives its command.** When a command returns or its time is up, everything it
  started is killed, however it was put in the background. A worker's commands run one at a
  time.
- **Thrown away at the end**: when the goal ends, whatever the outcome, its copies are
  removed. A follow-on goal starts from a fresh copy. What is worth keeping must be in a
  finding or a task result, and the agents are told so. "Keep the files" (`box.keep`,
  `--keep-box`) leaves them until the app goes down, to look at: `podman exec -it af-app-box
  ls /work` (the container is `<app name>-box`).
- **Reaching websites** is a second switch, also off: "Commands may reach the listed sites"
  (`box.network`, `--box-network`). Commands can then connect to the session's sites, those
  you allow when asked included, over http and https, and to nothing else: not your own
  network, not this machine, not another site. The way is a proxy named in `HTTP_PROXY` and
  `HTTPS_PROXY`, which curl, wget, git, pip, Go and most programs use by themselves; a program
  that ignores them reaches nothing, and names cannot be looked up without it. An agent that
  needs another site asks with `ask_site`, and a site you allow works at once, also for a
  command that is running. Every connection is on record under Websites: who, which host, how
  much went each way, or why it was refused. **Any site you list is also somewhere data can be
  sent**: a command can upload to it whatever it has read. The proxy sees hosts and volumes,
  not content.
- **What an agent gets** from `run_command`: the exit code, the time, and stdout and stderr
  together, at most 200 lines: the start and the end of a longer output. It reads the rest with
  `output_of` and `offset`, without running anything again. 256 KiB of an output are kept, half
  from each end.
- **Limits**: `--max-commands` (`box.max_commands`, default 200, at most 2000 in the viewer) for
  the whole session; `--command-timeout` (`box.timeout_seconds`, default 60, at most 600) for one
  command, which is then killed with all it started. An agent can ask for less time, not more.
  For commands that reach websites, over the whole session: `--max-download-mb`
  (`box.max_download_mb`, default 200, at most 5000) and `--max-connections`
  (`box.max_connections`, default 2000, at most 10000).
- **Who has it**: the workers. A tool list of your own replaces that: name `run_command` in
  `--worker-tools`, `--planner-tools` or `--reviewer-tools`.
- **On record**: every command, with who ran it, its exit code, time and clipped output, or why it
  was refused. See Commands in a session, `af board show`, and `commands.json` in an export.
- **What can be run** is what the box's image has: see
  [the box's image](running.md#the-boxs-image).

What the box can and cannot reach is in [job-isolation.md](job-isolation.md).

## The file tools

By default workers and the reviewer have `read_file`, `grep`, `list_dir`, `glob`, `file_info` and
`tail`, and the planner `list_dir`, `glob` and `file_info`. `read_lines` and `count_matches` can be
named in a tool list.

They see only `--root`. Every open goes through Go's `os.Root`, so the operating system refuses
anything outside it. Paths are relative to the root and use `/` on every platform (Windows also
accepts `\`); results show root-relative paths, and error messages do not reveal where the root is
on the host. Refused: `..` escapes, absolute paths outside the root, on Windows drive-relative, UNC
and device paths and reserved names such as `NUL`, and any symbolic link inside the root (or, on
Windows, junction), even one that points inside it; `grep` does not follow them while walking. A
symlink given as `--root` itself is resolved and allowed. FIFOs, devices and other non-regular files
are not read; on Linux and macOS the open is non-blocking so a FIFO cannot hang a run. Files with
CRLF line endings are read without the CR.
