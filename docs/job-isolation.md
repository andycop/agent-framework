# Job isolation in the app container

`./run app up` runs `af serve --write` in a rootless Podman container. The
container has every capability dropped, no-new-privileges, a read-only root
and one uid (`--userns=keep-id`). Every run, fork, chat and board runner the
page starts is a child process of that server in the same container. This
note covers separating those jobs from the server and from each other.

Status: built, and on by default (`AF_APP_JAIL=off` turns it off). It was
verified on this machine on 2026-12-23 (kernel 7.3.9, Podman 6.2.1, Landlock
version 11). A real run, a chat, and the board runner that chat started all
completed sandboxed against a fake endpoint.

Since 2026-12-25 a job has no access to the database file at all: it reads
and writes through its own channel to the server, which checks each request
("The server as the only database writer" below). The probe behind
`./run app check` has 50 sandbox properties, each compared with an
unsandboxed job as the negative control, and five more lines for the
channel, the viewer's port, a draft's folder and the process cap. They were
run on 2026-12-25 (Landlock version 12) in a throwaway container with the
app's limits, where none failed (the database-copy and DNS lines skip there);
they have not been run in the live app container with this version. The web
fetcher added two (a job connects to the fetcher, and to an address on the
internet), and the box one (a job connects to the box's socket), run the same day in
a scratch app container.

An independent review (2026-12-23) judged it sound as the wall in front of
web fetch with read-only tools, and **not** sound as the only wall for
arbitrary code: the database was shared, and there is one container's kernel
attack surface. The first is closed; the second stands, and so does what a
program running inside a job could do as that job (Open, below). A second
review read the change itself (2026-12-25, `tmp/phase4/jobstore-review.md`,
by reading only), a third the fixes to that (`tmp/phase4/jobstore-review2.md`),
and a fourth the fixes to those (`tmp/phase4/jobstore-review3.md`). Each finding
fixed was reproduced with a hostile client; the tests are named under "What a
hostile job meets". What was left is under "Known limits".

**What the job sandbox is rated for: read-only tools only.** A program running
inside a job can leave processes the server does not find, and can use up the
tasks all jobs share (Known limits). Andy decided on 2026-12-25 that the wall for
tools that execute anything will be a separate container, not this one. That
container is the box ("Running commands: the box" below).

## What a job must not do

1. Read the server's or another job's environment (keys), memory (token) or
   command line (chat text, tasks).
2. Write, replace or lock the server out of the settings file.
3. Touch the database beyond what it needs.
4. Signal the server or another job, or starve it of processes or memory.
5. Reach the claim socket (a one-time address is full write access), or
   listen anywhere.

## Options considered

- **A separate uid per job.** Rejected. It needs `CAP_SETUID`, or a setuid
  helper, inside the container. Every capability is dropped and
  no-new-privileges is set, and granting the capability would let a
  compromised server become any mapped uid.
- **A container per job.** Deferred. The server sits inside a container with
  no engine access, so this needs a privileged launcher on the host with an
  authenticated channel, plus seconds of start latency for every run and
  board runner. Board processes would still share one SQLite file. It is the
  right step if jobs ever run untrusted code.
- **Landlock plus seccomp, per job (chosen).** Both are unprivileged: they
  need only no_new_privs, which the container already sets. Each job enters
  its own Landlock domain, which it can never leave and which everything it
  starts inherits. Jobs are siblings, so none can reach the others.

## What was built

- `container/` (Linux amd64 and arm64; stubs elsewhere so cross vets stay
  clean):
  - `Restrict` (Landlock from raw system calls) and the seccomp filter.
  - `af jail ... -- <program>`, the hidden entry. It:
    - sets `RLIMIT_NPROC` and `RLIMIT_AS`;
    - raises its OOM score to 1000;
    - locks the OS thread, restricts it, and execs the job from that thread.
  - `af jail-probe`, the probe.
- `serve/launcher.go`: with a `JobJail` set, every job starts as
  `af jail <policy> -- af <subcommand> ...` with its own `TMPDIR`/`HOME`
  under `/tmp/af-jobs/job-*`. That folder is removed when the job ends,
  except a chat's, and that of a job that starts a detached board runner,
  which may outlive it.
- **The channel.** `serve/jobchannel.go` gives each job its store as an
  inherited descriptor, which survives `af jail` and the exec (Landlock
  governs what a job opens, not what it was handed).
- **A fresh data folder.** af serve, started in the container with
  `--write`, creates a missing or empty database itself, at the current
  schema and in WAL mode, before it listens (`serve.InitDatabase`).
  `af jail-check` starts from such a folder: a sandboxed run is recorded
  through its channel, and the same job without a channel fails.
- **An older database.** The viewer reads with a read-only handle, which
  cannot upgrade, so an older database would leave every data route
  answering 503. So af serve, started in the container with `--write`,
  upgrades it before it listens (`serve.PrepareDatabase`): it first writes a
  consistent copy (`VACUUM INTO`, private) to `af.db.before-v<N>` beside it,
  never over an existing file, then runs the same one-transaction upgrade as
  any writing command, and prints "database upgraded from version A to B; a
  copy of the old file is at ...". `./run app up` repeats that line. If the
  copy file already exists, the copy fails, the upgrade fails, or the server
  is read-only, the file is left as it was, the start goes on, and both the
  start-up output ("DATABASE NOT UPGRADED: ...") and the page's `fix` say
  what to do. A database newer than the program, or a file that is not an af
  database, stops the start and is not touched. `af jail-check` has a line
  that the page can read the database, and one that a job cannot read the
  copy (skipped when there is none).
- `af serve --in-container --write --jail-jobs` turns it on, and it fails
  closed:
  - Below Landlock version 6, the server refuses to start (tested with a
    seccomp profile that blocks Landlock).
  - An endpoint on the viewer's port also refuses the start, and refuses
    each job that would use one saved later in setup mode.
  - `./run app up` passes the flag unless `AF_APP_JAIL=off`.
- `af jail-check` runs inside the container; `./run app check` calls it. It
  starts the probe through the real launcher code, sandboxed and not, beside
  a second sandboxed job, with the server's pid and the viewer's port.

### A job's policy

Everything not listed is refused.

| Access | Granted |
|---|---|
| Read | its own `-root` folder (the whole corpus only for a fork or continued chat started without one, which read their root from the database), `/etc`, `/sys`, zoneinfo, `/dev/urandom`, its own `/proc/<pid>` |
| Execute | the af binary only (and `/tmp` is mounted noexec) |
| Read and write, no create, remove or rename | `/dev/null` |
| The database (`af.db`, `-wal`, `-shm`) and the rest of the data folder | none, to read or to write; only requests on the inherited channel |
| Make, write, remove plain files | its own `<data>/logs/job-*` folder, chat jobs only (the server makes it and names it in `AF_BOARD_LOG_DIR`; the board runners a chat starts log there) |
| Anything but execute | its own `/tmp/af-jobs/job-*` |
| TCP connect | the ports of `AF_BASE_URL` and `AF_ENDPOINT_n_URL` in its own environment, and 53, never the viewer's port |
| Sockets | Unix, plus IPv4/IPv6 stream or datagram with protocol 0, TCP or UDP. No netlink, packet or MPTCP sockets. No `bind` at all |
| Signal, ptrace, other processes' `/proc` | none (Landlock scope, ptrace rule, no `/proc` read) |
| Pathname Unix socket connect (Landlock 9+) | none |
| chmod | only through an open file (`fchmod`), only to 0600 or 0700; never by path |
| chown, set or remove xattrs, `file_setattr` | none |
| memfd_create, memfd_secret, execveat, io_uring | none |
| Processes | `RLIMIT_NPROC` = the container's pids limit less 96 (160 of 256), counting every task of the uid |
| Memory | `RLIMIT_AS` 8 GiB per process; OOM score 1000 |

### Why each seccomp rule exists

Each was found or confirmed on this kernel:
- **Multipath TCP.** Landlock's port rules cover TCP only. A Multipath TCP
  socket bound any port and reached the viewer while plain TCP was refused.
- **chmod.** Landlock does not restrict it. `chmod("/app/data", 0600)`
  removes the search bit and locks the server out of its settings and
  database. Refusing chmod by path and limiting `fchmod` to 0600 and 0700
  closes that. A job can only `fchmod` what it can open, and it cannot open
  `/app/data`, `/tmp/af-serve` or `/tmp/af-jobs`. The board's log folder
  uses `fchmod` for this reason (`board/chat.go`).
- **ACLs.** A `system.posix_acl_access` attribute rewrites mode bits, so
  setting or removing extended attributes is refused.
- **Netlink.** `sock_diag` lists every socket in the container (the
  unsandboxed control does), so netlink is refused.

## Each property, honestly

1. **Environment, memory, command lines.** This holds.
   - Landlock refuses ptrace-class access to anything outside the domain.
   - `/proc` is not readable except the job's own `/proc/<pid>`, so other
     processes' `cmdline`, `environ` and `status` are refused. The server is
     also not dumpable.
   - I hid `/proc` rather than moving free text to stdin. It is one rule,
     needs no change to the jobs' flags, and the kernel enforces it.
   - Command lines are still readable from the host by any account there
     (host `/proc`). That matters only on a shared machine; moving free
     text to stdin would fix it.
2. **Settings file.** This holds. A job cannot read, write, replace,
   chmod, chown or ACL it, and cannot remove the data folder's search bit.
   The same holds for the durable viewer token file (`viewer-token` in the
   data folder). `af jail-check` reads it from a sandboxed job (denied) and
   an unsandboxed one (allowed).
3. **Database.** This holds. A job cannot open `af.db`, `-wal` or `-shm`,
   to read or to write (`af jail-check` tries each, and a SQLite write
   transaction). So it cannot corrupt the file, hold its lock, or read or
   change a record the server does not let it. What the server does let it
   do is the table under "The server as the only database writer". The
   limits of that:
   - A job decides what its own records say. The server acts on some of
     them: `chatEndpointOf` picks which configured endpoint (and so which
     key) and model a continued chat uses from the earlier turn's own
     config, and a fork's token reserve uses the parent run's stored context
     window. A job can shape that for its own runs, no longer for others'.
   - A chat may act on any session, because that is its work.
   - A job can put up to 256 MiB of its own records on the data disk. It
     cannot hold the others up: reads have connections of their own, and each request
     has a deadline.
   - Without the sandbox (plain `af serve` on a desktop, or
     `AF_APP_JAIL=off`) a job uses the channel all the same, but nothing
     stops a process of that account from opening the file itself.
4. **Signals and starvation.** Signals: this holds; Landlock version 6
   refuses any signal outside the domain. Starvation: mitigated, not
   isolated.
   - `RLIMIT_NPROC` stops the jobs together at 160 tasks, leaving 96 of the
     container's 256 for the server. Tested: a job forked until refused (24
     processes, about 160 tasks) and af serve answered HTTP 200 meanwhile.
   - Memory is shared: the container has one 2 GB limit, and a per-job
     cgroup is not available (the container's cgroup is mounted read-only).
     What protects the server is that every job's OOM score is 1000, so the
     kernel kills a job first.
   - `RLIMIT_AS` (8 GiB) only bounds runaway mappings. A Go process reserves
     about 5 GB of address space (af serve shows 5.2 GB), so a lower limit
     breaks jobs.
5. **Claim socket and listening.** This holds. The kernel refuses the
   connect (Landlock 9 `RESOLVE_UNIX`), the peer rule refuses an address
   anyway, and the folder is not writable. `bind` is refused for every
   socket, so no TCP, UDP or Unix listener. UDP is kept for DNS (the probe's
   lookup works in the sandbox). A job can still send UDP to any host on the
   internal network, which holds only the forwarders, the gateway and the
   DNS server, none listening for anything but DNS on UDP. Landlock has no
   UDP rules yet.

## Stopping a job

What the page's Stop (and af serve's shutdown) guarantees, by platform
(`serve/launcher.go`, `launcher_unix.go`, `launcher_linux.go`,
`launcher_other.go`):

- **Linux (the app container).** Every job starts in its own process
  group. Stop sends SIGTERM to the group, and SIGKILL to the group after
  the grace (5 s) if the job's process is still there. If the job's process
  ends at the SIGTERM while something it started ignores it, the rest of
  the group gets SIGKILL as soon as the job's process has exited, before it
  is reaped (`waitid` with `WNOWAIT`, so the group's ID cannot have been
  reused). Guaranteed: nothing left in the job's process group outlives the
  stop. Tested by `TestStopKillsProcessGroup` (both cases; the "orphan"
  case fails with this kill removed).
- **macOS and the BSDs.** The same SIGTERM and SIGKILL to the group, but
  without the kill after the job's process exits: if the job's process ends
  at the SIGTERM, a child that ignores SIGTERM keeps running. Guaranteed:
  the job's own process ends, and so does every child that honours SIGTERM
  or is still in the group when the SIGKILL goes out; not guaranteed: a
  child that ignores SIGTERM after its parent has gone.
- **Windows.** No process groups are used: Stop kills the job's own process
  at once (`Process.Kill`). Children it started are not reached and keep
  running. af run starts none; a chat's board runner is detached on purpose
  (below).
- **Not reached by a job's stop, by design:** the detached session runner a
  draft or goal run starts. `board.ExecLauncher` starts it in a session of its
  own (`Setsid`, `board/detach_unix.go`; on Windows its own process group
  without a console), so it outlives the job that started it; `af board stop`
  stops a session. `TestStopSparesTheDetachedRunner`.
- **The runner itself is followed by the server** (`serve/procs_linux.go`,
  Linux only). It is found as the process that holds its channel, and what it
  starts by process session, group and parent, looked at every 2 s. When its
  channel closes, for whatever reason, its processes have 5 s to end (3 s when
  the server stops) and are then killed. A session counts as running, and what
  it reserved stays held, until they are gone. The same looking ends what a run,
  a fork or a chat leaves behind when its process ends, in its group or out of
  it. The short job that starts a session's runner is not followed this way: of
  what it leaves, only its process group is ended. Tests:
  `serve/runner_linux_test.go`.
- **This finds what does not hide, and no more.** A process can escape it
  whenever it wants to, not only by luck of timing. It leaves the job's session,
  gives up the channel and lets its parent end, which takes about a millisecond,
  and the server looks every 2 s. Or a runner makes itself undumpable, after
  which the server cannot see that it holds the channel, and counts it as gone
  when the channel closes. The sandbox still holds such a process (it inherits
  the Landlock domain, the seccomp filter and the limits), and `./run app down`
  ends them all. Off Linux the server waits only for the channel to close.

## The server as the only database writer

As built 2026-12-25 (Andy accepted the proposal, and decided that jobs read
through the server too). Packages `jobstore/` (protocol, client, server,
authorisation) and `serve/jobchannel.go`; no schema change.

- **Who uses it.** Every job the launcher starts: `af run`, `af fork`,
  `af chat`, `af board run`, in or out of the container. The same commands
  typed at a shell, with no server, open the database themselves as before.
  A process finds out from the variable `AF_JOB_STORE_FD`, which only the
  launcher sets. When it is set and the channel does not work, the process
  stops; it never falls back to the file.
- **Channel.** One end of a Unix socket pair per job, as descriptor 3. The
  server knows which job it gave it to, so there is no token and no path.
- **Protocol.** A 4-byte length and that much JSON. A request is an id, a
  method and its arguments; a response has the id, the results and any
  error, with the store's error kinds by name so callers can test them. One
  channel's requests are applied in order, one at a time; many goroutines
  in the job may send at once. End of file ends it. Tool input that is not
  JSON and text that is not UTF-8 arrive byte for byte.
- **Requests.** The methods of `store.JobStore` and nothing else: 80 named
  operations, no SQL. A claim, a completion and a heartbeat are each one
  operation on the server, so jobs no longer coordinate through SQLite's
  locks.
- **The detached runner.** A session's runner outlives the job that starts
  it, so it cannot use that job's channel. The server makes the runner's
  channel together with the starting job's, scoped to that one session, and
  passes it as descriptor 4 (`AF_JOB_STORE_RUNNER_FD`). The starting job
  hands it on unread, and the server answers it until the session's goal ends.
  Neither may write before the session is theirs: the starting job until it has
  run the draft or the goal, the runner until it has started or resumed the
  session. A channel that has not got there after a minute is closed.
- **When the server goes.** Every call fails at once, the job's work is
  cancelled, and it exits; an unanswered call gives up after 60 seconds. The
  run or session is left as last recorded and shows as stalled, as after any
  lost job. A parked session is carried on with
  `af board run --resume`, as before.

What each kind of job may do. Anything else is refused with a clear error,
changes nothing, and is logged on the server's terminal (at most 20 lines a
job, each cut to 500 characters).

| Job | Reads | Writes |
|---|---|---|
| run | model calibration ratios | the runs it creates |
| fork | the parent run, that run's session (its settings), its own runs, the group | the runs and group it creates; new runs in the group it was asked to join |
| chat | the turns of its conversation, **any session** | its own run; new drafts; a direction, an answer or a goal on **any session** |
| session start | its session | running the draft or next goal, then one launch record, or a failed start |
| session runner | its session | its session's board and runs, for the goal it was started for |

Also refused: naming another job's run as the actor; a runner answering,
directing or adding goals as the person; and an event sent on its own that
claims to be one the store writes itself (an answer, a stop, a completed
task).

### What a hostile job meets

The server takes nothing a job sends on trust. Tests:
`jobstore/hostile_test.go`, `jobstore/flood_test.go`, `store/hostile_test.go`,
`serve/hostile_unix_test.go`, and two fuzz targets in `jobstore/fuzz_test.go`.

- **Ids.** A run's parent must exist and be one the job could read already, so
  naming a parent widens nothing. Run, session and group ids are the job's to
  choose but each is new to the database, a deleted session's included. Task,
  finding, decision and direction ids and goal numbers are given out by the
  store in the write itself.
- **Size.** A request is at most 4 MiB (a tool result is far smaller, and the
  client sends rows in parts of 512 KiB); over 64 KiB, eight are read at once
  for all jobs, each within 10 s. At most 100,000 values and 1000 records in a
  request, counted before it is decoded. A read that would come to over 16 MiB
  is refused before it is built, every text in it counted; two large ones run at
  a time, and each keeps its place until its answer has been written (3 s for a
  job that does not read it).
- **Length.** Every text field has a cap (`jobstore/sizes.go`): 500 bytes for
  names, ids and labels, 16 KiB for notes and errors, 96 KiB for goals, details
  and results, 1 MiB for a row's or a prompt's text, 256 KiB for an event. A
  runner writes at most 16 MiB to its board and makes 3000 runs; any other job
  makes 200 runs, and a fork 10 groups. A job of any kind writes at most 256 MiB
  in all, what a runner may still send after its session's end included; past
  that it can only end its session. A record that says little counts as what the
  database keeps of it.
- **The server's own reads** of what jobs stored are clipped in the database or
  bounded: a page gets at most 10,000 events and 8 MiB of them, and one request
  reads at most 64 MiB in all, two of over 8 MiB at a time. Beyond that the page
  gets an error, not the server.
- **Time.** 30 s for a request, then it is cancelled. Reads use 16 connections
  of their own (WAL), so a slow read does not hold a write up. The server stops
  without waiting for a job.
- **Numbers.** None negative; 100M tokens and 24 h at most for a call, 1e12 for
  any other. Sums cannot overflow. One run is one sample of a model's
  calibration, held to 0.5 to 4.
- **Counts.** 1000 tasks, 50,000 events and 200 agents a session, an event of
  256 KiB, a heartbeat every 200 ms; the session's own task limit is read from
  its settings, not from the request.
- **What the server writes itself.** Start and end times, event times,
  heartbeats, when a decision's default is due and when a runner counts as gone
  (90 s); the actor, `started_by`, who set the brief, `copied_from`, and
  `price_note`. A chat's answer, direction or goal is always "chat agent, on the
  person's behalf (run ID)", and a chat makes drafts only, as many as its turn
  allows. One message gives a session at most 3 directions, of the 20 the session
  takes in its lifetime. A session ended by the job that was to start its runner
  is recorded as ended by `af board run`. What it says the person said is kept only if it is in the message the
  person sent; otherwise the message itself is recorded. The earlier goals and
  answers a seeded copy carries are read from the source by the server.
- **Names.** A runner names only the agents its session's settings define
  (planner, reviewer, runner, worker-1 up to the number of workers), never a
  person, and a run's role must match its agent's name.
- **After the end.** A job's channel closes with the job. A runner's closes when
  its session ends or is stopped, after 30 s in which only the last records of
  that goal's own runs are taken (rows, calls, how they ended), within the same
  caps. Every other write by a runner needs the session's goal to be open. A
  person's late answer, and a chat's writes to a session that has ended, are
  left: they are features.
- **Budgets.** The budgets trust what a job records: they are an estimate of what
  honest jobs use, and the cap on the gateway's key is the firm limit on money.
  What a job is charged is between nothing and what it reserved. No model call
  recorded: nothing, all of it comes back, since most such jobs failed before
  their first call. Otherwise the most such a call can be for each call or
  policy's call without usage, each run without a call, and each call counted
  against a task but not recorded. A product too large to count is reserved as
  the most there is. Each call costs the dearest price among the models reserved for its role,
  whatever model it names. A session is settled only when its runner has gone.
  A start reserves the model's own window, or 200,000 tokens, unless the job's
  own gate enforces a smaller one (board sessions): a run's, fork's or chat's
  `--window` lowers nothing. A draft runs only with the settings that were
  reserved for. With a settings file that cannot be read nothing starts.
- **Agents.** A caller that says it is an agent (`X-AF-Actor: agent`, which
  window.af sends on every request) is not shown the budget, what a start
  reserves of it, requests to extend it, or which models have no price
  (`price_note`, also on sessions, runs and groups), and is refused in other
  words.

Not on this path:

- `af board stop`, `copy`, `delete`, `settings`, `decide`, `direct` and
  `goal`, which the server runs with fixed arguments outside the launcher
  and which open the database directly.
- Windows, where a child cannot be handed a socket pair: jobs open the
  database themselves, as before.

## Reading websites: the route out

Built 2026-12-25. A team may read the public websites its session lists, and
those the person allows when an agent asks (README, "Reading websites"). Andy's
rule for it: what limits the damage is outside the agent. So a job gets no
network route. It asks, over its channel, and two other processes decide.

```
job (web_fetch) -> channel -> af serve -> <app name>-fetcher -> the website
                              the session's   every address and
                              list, answers,  every redirect,
                              counts, record  after DNS
```

1. **The job** sends a session id and an address (`StartWebFetch`), then asks for
   the result (`WebFetchResult`), so a slow site does not hold up its channel.
   The scope rule is the other session methods': only the runner of that session,
   while its goal runs. `AskSite` asks the person. Nothing a job sends names the
   allowed sites.
2. **af serve** reads the sites from the session's own settings and from the
   decisions the person answered "allow" (`store/web.go`), refuses what is not
   covered, counts what it sends on against `web.max_fetches`, and records every
   request as an event, refused or not. A refusal is also a row in `refusals`. An
   answer that did not come from the person counts for nothing: a default is
   always "refuse", and a caller that says it is an agent gets a 403.
3. **The fetcher** (`affwd -fetch`, package `web`) is a container of its own:
   read-only, no capabilities, no-new-privileges, 256 MiB, 64 processes, no volume but
   its binary, no key. It is on the outside network and the internal one, and
   listens on the internal one only. It answers a request that carries the token
   ./run made at that start, and nothing else. It keeps no list: the server sends
   the allowed sites with each request, and the fetcher holds every step to them.

What the fetcher refuses, for the address asked and again for each redirect:

- a scheme other than http and https, a port other than 80 and 443, a user name
  or password in the address, and a numeric address in place of a name;
- a host that is not an allowed site or a name below one (`notexample.org` and
  `example.org.evil.test` are not `example.org`);
- a name with any address that is not public: loopback, private, link-local, CGNAT,
  unique-local, multicast, documentation and the like. It connects to the address
  it checked, with no second lookup, so a name cannot change in between. This is
  what keeps it off the home network it sits on;
- a sixth redirect.

It sends GET with a generic User-Agent, no cookie, no credentials and no body, once a
second to one host at most, for at most 20 seconds (`web.timeout_seconds`, up to 120), and
reads at most 2 MiB. A session can ask for more time between its requests to a site
(`web.site_delay_seconds`); the fetcher holds all its workers to it together, and the
connections of its commands with them.

**A site is not tried forever** (2026-12-26). Two limits, decided by the server from the
events of the session (`store/sitehealth.go`), so they hold for every way to a site
(`web_fetch`, `host_check`, commands), for every agent, and across a restart:

- **A host that fails `web.site_failures` times in a row (default 5) is closed** to the
  session. A failure is a connection that was not made, no answer in time or, for a page
  and a host check, an HTTP 5xx. These are none: a 429, a name that does not exist, a
  certificate that is not trusted, and what our own rules refuse. The server asks the
  fetcher for nothing more there, and tells the proxy, which answers new connections with
  the same reason (403); what is already on its way finishes. The event is `site_closed`.
  Only the person opens it again (`site_reopened`), and then the count starts from nought.
- **The proxy cannot see the status of an https request**, only whether the connection was
  made. So a site that answers a command's requests with 502 is not closed for that. A
  connection that is made ends a run of missing connections, but not one with a
  server error in it: a site that is up and broken takes connections all the time.
- It is the host that is closed and not its whole site, since a survey of a domain finds
  many dead names below one that works.
- **One task may make `web.max_site_requests_per_task` requests to one site** (default 40),
  its subdomains included: pages, hosts checked and connections of commands, over
  all attempts at the task. This is the limit that holds for a script retrying over https. An
  agent without a task (the planner, a reviewer of the whole goal) is not held to it.

Two more tools go the same way (2026-12-25): `dns_lookup` (which names exist) and
`host_check` (a first look at many hosts). The job names hosts, the server holds each to
the session's sites and counts it (`web.max_lookups`; a host is 2 of
`web.max_fetches`), and the fetcher holds each to them again. A lookup of a name of the
asker's choosing would carry data to that domain's name server, so names outside the
sites never reach a resolver. Names below a listed site do reach its own name server, as
an address on it would. The fetcher asks the name servers itself, since
the system's resolver does not tell "no such name" from "no such record". `./run` names
those of the outside network to it (`AF_FETCH_DNS`), for lookups, pages and commands
alike: Podman also lists the internal network's own server in the container's
`resolv.conf`, before or after them at random from one start to the next, and that one
says of every outside name that it does not exist. A private
address in an answer is reported and not connected to. A check of a host makes the
requests a fetch would, with the same rules, turns and timeout; it reads a certificate
that it does not trust, and sends nothing over that connection.

`af serve` on a desktop, with no container, fetches in its own process with the
same checks, and so does `af board run` typed at a shell. There the job sandbox is
missing too, so the rules bind the agents' tools, not a process that breaks out.

`./run app check` tries it: from the fetcher's container, a request without the token
and with a wrong one, an unlisted host, a look-alike, a listed name with a private
address, and a numeric address; from a sandboxed job, a connection to the fetcher
(refused, where an unsandboxed one succeeds) and to the internet. It also tries a lookup
and a host check outside the sites, whether the fetcher's name server says of a name
that it does not exist, and whether it finds a public name (`example.org`) that this
machine finds. The rules are
tried on a second fetcher in that container, since the running one's token is known
only to it and to af serve.

Limits:

- **An address carries text.** An agent can put what it has read, a line of your
  code for example, into the path or query of a request to an allowed site. That site,
  and whoever reads its logs, then has it. List only sites you are content to send
  requests to. A site where anyone may read what others post or request is a way out.
- **Names leave too.** A look-up of a name below an allowed site
  (`some-text.example.org`) reaches that domain's name servers.
- **A page can mislead.** Its text is marked as untrusted and the agents are told it is
  data, which a model may still ignore. What an agent can do then is what it could do
  before: read its folder, write to its board, and ask allowed sites for pages.
- **An open redirect** on an allowed site leads nowhere else, but what a site shows
  from elsewhere (a proxy, a cache, a translation page) is read as that site.
- **Sites on a draft are approved by running it.** With `--agent-may-start` an agent
  can run a draft, and the person may not have seen its list.
- **The fetcher parses what strangers send**, in Go, with no key and no volume to lose.
  One that was taken over could reach the home network: it has the route, and
  only its own checks keep it from using it.

## Running commands: the box

Built 2026-12-25. A session with `box.enabled` lets its workers run shell commands
(README, "Running commands"). Andy's rule: untrusted code never runs in a process that
holds the model key, and what limits the damage is outside the agent. So commands run
neither in the job nor in the server, but in a container apart, and **that container,
not the job sandbox, is the wall for executed code**.

```
job (run_command) -> channel -> af serve -> socket in a volume -> <app name>-box -> sh -c
                                the session's                      a user per worker,
                                setting, counts,                   a copy per worker
                                record
```

1. **The job** sends a session id, a task and a command (`StartCommand`), then asks for the
   result (`CommandResult`). `EndCommands` says that a task is over. The scope rule is
   the other session methods', and the actor must be an agent of that runner's session.
   A job cannot connect to the socket.
2. **af serve** reads from the session's own settings whether its team may run commands and
   how many, works out the folder from the session's root and the task's scope, asks
   the box, and records each command as an event, refused or not (`store/box.go`). A
   refusal is also a row in `refusals`. When the session's runner is gone it has
   the box remove that goal's files, unless `box.keep` is set.
3. **The box** (`affwd -box`, package `box`) answers requests that carry the token ./run
   made at that start, and nothing else.

What the box is:

- **No network** (`--network none`): no interface but loopback. The way in is a Unix socket
  in a volume that only the box and the app mount. A shared network would have let the
  box reach the viewer's port, which listens on every address of the app container. The
  one way out is another socket, to the proxy ("The way out" below).
- A read-only root file system, the corpus read-only, no database, no settings and no key.
  Its token is handed over the way the keys are, and the user a command runs as cannot
  read it, the corpus mount or the socket.
- Limits of its own: memory, cpus, processes, and the size of the work area
  (`AF_APP_BOX_*`). Core files are off. Out of memory, a command is killed before the
  box's agent.
- **Four capabilities** (CHOWN, SETUID, SETGID, KILL), held by the box's agent alone, to give
  each worker a Unix user of its own. A command has none and cannot gain any
  (no-new-privileges). The agent's root is your own uid outside, by rootless Podman.
- **A user and a copy per worker**, `/work/<session>/<worker>/`. The folder above a copy
  belongs to root and opens only to that worker's group, so a worker that makes its
  files world-readable still shows them to nobody. No user may hold more than half of the
  processes. That limit is put on each command and never on the box's agent, whose user
  the kernel counts together with every other rootless container of the account: with it,
  a busy container elsewhere ended the box.
- **Nothing outlives its command** (2026-12-26). When a command returns, or its time is
  up, everything the worker's user still runs is killed, again until nothing is left
  before the answer goes out: `nohup x &`, `setsid`, a double fork and `disown` alike, since
  the user is what they cannot change. A worker's commands therefore run one at a time. The
  box does this, not the agent, which is told of it in the tool's description. Where the box
  cannot give each worker a user (it lacks the four capabilities; `./run app up` always
  gives them), it finds the processes by their group and by a mark in their environment, and
  one that leaves the group and clears its environment is missed.
- **Removal** touches `/work/<session>` only. The names of sessions and workers are
  checked (letters, digits, `.`, `_` and `-`, no leading dot), and a folder that is not
  inside the corpus is refused.

`./run app check` tries it from inside the box: the internet, the viewer's port, the
fetcher, the gateway forwarder and this machine cannot be reached; a request without the
token and with a wrong one; the corpus and the root file system cannot be written; no key
in the container's environment or a command's; a command is not root, has no
capability, and cannot read the agent's environment, the socket or another worker's
files; a slow command is stopped; what a command left in the background is gone when it
has returned; a flushed session leaves nothing. From a sandboxed job
it tries the socket (refused, where an unsandboxed one connects).

Limits:

- **One box for all sessions.** A worker can fill the work area, or use all of the box's
  memory and cpu, and so make the commands of other workers and sessions fail. It cannot
  take more than the box has. Nothing else is held back.
- **One kernel.** The box is a container on this machine: a kernel hole reachable from a
  container is reachable from a command. A virtual machine behind the same Go interface
  (`box.Box`) is the way to close that.
- **`/tmp` and the process list are shared.** `/tmp` in the box is 64 MiB that every worker
  can write; `TMPDIR` points into the worker's own folder. A worker can see the command
  lines of others, not their files or environment. What a worker leaves in `/tmp` is
  removed with the session, and until then others can read it if it made it so.
- **Copies cost memory**, one of the folder for each worker (two workers on 500 MB: 1 GB). A
  copy that does not fit is refused, and the agent is told.
- **A box that restarts has lost its copies.** The next command starts from a fresh one.
- **Output is untrusted.** It is marked as data to the agent, which a model may still
  ignore. What it can do then is what it could do before.
- **What agents report is what they say a command printed.** The record has the clipped
  output to compare.

### The way out: the proxy

Built 2026-12-25. With `box.network` a session's commands can reach the websites the
session may read, and nothing else.

```
command -> HTTP_PROXY, a port on the box's own loopback -> affwd -box -> socket in a volume
        -> the proxy, in <app name>-fetcher -> the website
af serve -> <app name>-fetcher (token): this key is good for these sites, with these limits
```

- **The box stays on no network.** A network with only the box and the proxy on it was the
  first plan and does not hold: the engine puts this machine on every network it makes, at
  the gateway address, and lists the machine's own resolvers in the container. So the way
  out is a socket in the volume `<app name>-proxy`, which the fetcher and the box mount and
  the app does not. The box's agent passes what comes in on a loopback port to it, unread.
  There is no route, and no name can be looked up.
- **The proxy is in the fetcher's process** (`affwd -fetch -proxy SOCKET`, `web/proxy.go`).
  It is held to the same rules by the same code, one container has a route outside and not
  two, and pages and connections can share one delay per site.
- **What it takes**: `CONNECT host:port` for https, and plain http requests. The host must
  be a site of the session or below one; ports 80 and 443; no numeric address; the proxy
  looks the name up itself, refuses it if any of its addresses is not public, and connects
  to the address it checked. A refusal is a 403 with the reason.
- **Who is asking** is told by a key. af serve makes one of 32 random bytes for each worker
  and goal, tells the proxy whose it is, which sites it is good for and what is left of the
  session's limits, and gives it to the box with each command, which puts it into the
  command's proxy variables. Without a key that is known the answer is a 407. A command of
  a session without `box.network` gets no key and no variables. A site the person allows
  is added within about a second, also for a command that is running; a host that is
  closed, or a site the task has used up, is refused from then on in the same way. When the goal's work
  in the box is over the key is taken back and its open connections are closed. The key is
  cut out of a command's recorded output.
- **Limits**, for a session's workers together: `box.max_download_mb` (a connection that
  passes it is cut), `box.max_connections`, 64 open at a time, and 10 minutes on which
  nothing moves. If af serve cannot reach the proxy, the command is not run.
- **On record**: every connection is an event (`web_connection`) with the worker, the task,
  host, port, bytes each way and time, or why it was refused; a refusal is also in the
  refusals record. Past 300 refused ones of a goal the rest are counted in one record.
  A connection without a known key is not recorded: nothing says whose it is. The time
  of the event is when the connection ended.
- **The delay between requests** is taken before a connection is started, in one line
  with the pages of the session. Two connections can end a second apart that began
  far enough from each other.

What the proxy sees is the host, the port, the times and the volumes. It does not open
https, so it cannot say what was sent or fetched. Of a plain http request it passes on
everything but the proxy headers, and records no path.

`./run app check` tries it from inside the box: no name can be looked up; the running
proxy answers nobody without a key or with an unknown one; and on a second proxy, started
beside it for a minute with a key for one site, an unlisted host, a look-alike, a listed
name with a private address, a numeric address and another port are refused.

Limits:

- **Any listed site is a way out for data.** A command can upload to it whatever it has
  read, in any amount: only downloads are capped, and what went up is counted but not
  seen. List only sites you would hand the session's folder to. On a site where anyone
  can have an account (a code host, a paste site), that is anyone.
- **A site is a name at an address.** Where many sites share a server (a CDN), a command
  can connect to a listed one and then name another inside the encrypted connection. The
  record shows the listed one.
- **One connection can carry many requests.** The delay and the connection count hold for
  connections, and so does the cap on a task's requests to a site. A program that reuses one
  for a hundred requests is counted, and slowed, once.
- **Only programs that use the proxy variables get out.** ssh, and git over ssh, do not.
- **The proxy reads what commands send it**, in Go, in the container that has the route to
  the home network. A command that took it over would have that route: the fetcher's last
  limit above, with one more way to try.
- **Workers of one session can share.** A key is in the environment of the worker's own
  processes, which other workers cannot read; nothing stops a worker from writing its
  own to the board or to `/tmp`. It is good for that session's sites only, and ends with
  the goal.

## Seeing what jobs and agents tried

The sandbox and the job channel refuse; this records. Nothing here blocks
anything new.

- **Refusals.** Every request a job's channel refuses is a row in the table
  `refusals` (schema 13): time, job, session, goal, the run and agent as far as
  the server can tell, the method, and the reason, at most 500 bytes. A channel
  closed because what came was not a request is one too. A request to the viewer
  that says it comes from an agent and gets a 403 is kept in the same table, with
  the name it gave. Only the server writes the table: it is not among the store's
  operations a job can ask for. Each channel, and each agent name, gets 100 rows;
  the rest are counted in one more. The reason says what was asked for, never
  why: a bug or a retry looks the same.
- **Settings.** A change through the viewer is recorded with who made it, secrets
  by name only. A setting that differs from the known state with no such record
  was changed some other way: the file was edited.
- **The known state.** `./run app up` mounts it at `/app/known`, read-only, so
  neither the server nor a job can change what the comparison rests on. A
  sandboxed job cannot read it either (`./run app check` tries both).
- **The reset** (`./run app reset`) writes the report, moves the whole state to an
  archive folder and starts from the known state. See the README.
- **Agents are not told.** The report and the lists are refused to a caller that
  says it is an agent, the counts are left out of what it reads, and no prompt,
  tool or window.af helper mentions them. Tests hold this.

What it does not see: the kernel's own refusals. A job that tries to open the
settings file or another port gets an error from Landlock or seccomp, and nothing
tells the server. "Agent" is what a caller says of itself, so a request with the
viewer's token and without the header counts as the person's. And a job that
manages to write the database file could change this record too; the known state
is what it could not reach.

## Known limits

- **A job can leave processes nobody tracks** (above, "This finds what does not
  hide"). Such a process keeps the job's sandbox and its endpoint key, so it can
  go on calling the model until the container goes down, after the job has been
  settled and its reservation given back.
- **A job can use up the tasks all jobs share.** `RLIMIT_NPROC` counts every task
  of the account (160), so one job that forks to the limit makes the others'
  starts fail. The server keeps its 96. A start that fails this way before its
  first call costs nothing.
- **So the job sandbox is rated for read-only tools only.** Nothing that executes
  a program of a model's choosing may run in it: that needs a container of its
  own.
- **A job writes its own records**, so it can report less use than it made: a
  call it records as one token is charged as one token, and a job that records
  none is charged nothing. The server's budgets (calls, tokens, dollars) rest on
  what the job says. The cap on the gateway's key is the only spending limit such
  a job cannot get round: set one. The runner also names the role of each of its
  runs, so it can have a planner's call charged as a worker's.
- **"Only the person" is a header.** The routes only a person may use (approving
  an extension, prices, the budget) refuse a caller that says it is an agent.
  Anything that has the page's token and leaves the header out counts as the
  person. A sandboxed job has neither the token nor a way to the viewer.
- **A board session's size gate is an estimate** (`board/window.go`): dense text
  can come to more tokens than it was judged to be, so one call can take more
  input than was reserved for it. The charge stops at the reservation, so the
  excess does not show.
- **Disk.** Each job is held to 256 MiB, but nothing caps what all jobs have
  written together, or says when the disk is nearly full.
- **Calibration.** Many runs together can still move a model's ratio within 0.5
  to 4.
- **A guessed run id** can be taken first, which makes the other job's start
  fail; it reads and changes nothing of that job's.
- **The chat agent's reach.** It can read, direct, answer and add goals to
  any session by id, recorded as on the person's behalf, as it could
  before. That is its work, but text it reads could steer it to a
  session the person did not mean.
- **Executing tools.** A program run inside a job has the job's rights,
  including, if it can reach the job's descriptors (same sandbox domain,
  same account), its channel. The descriptor is not passed to child
  processes, but a tool that runs untrusted code should get a sandbox of its
  own, without the channel.
- **A server that stops takes its detached runners with it.** In the
  container that was so already. For `af serve --write` on a desktop it is
  new: a runner used to go on after the viewer was closed.
- **`af board stop`** (`serve/board_api.go`, not my file) runs outside the
  launcher, so it is not sandboxed. The server starts it with fixed
  arguments and a scrubbed environment, so it is not a hole.
- **Runner logs** are per chat job, not per session. Session ids are made
  inside the chat job, after the server has built its sandbox, so the
  server makes one folder per chat (`board.LogDirFor` honours it only
  directly inside `<data>/logs`). The runners of one chat share it. Empty
  folders are left behind.
- **Chat jobs' temporary folders** stay in `/tmp/af-jobs` (64 MB of memory)
  until the container restarts.
- **Uncovered calls.** Landlock does not restrict `stat`, `utime`, `flock`
  or `fcntl`, and the filter does not cover them. A job can learn the sizes
  and times of files on known paths and change their times.
- **Newer rights.** Landlock rights added after version 11 are not handled,
  so they stay allowed until added. Rerun `./run app check` after a kernel
  upgrade.
- **Platforms.** Linux on amd64 and arm64 only. Docker Desktop or Podman
  machine on a Mac or Windows run a Linux VM whose kernel decides.
  Unverified.
