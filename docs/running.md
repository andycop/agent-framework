# Running it

The scripts, the containers, endpoints and keys, and running without the containers.
The [README](../README.md#quick-start) has the quick start, and
[reference.md](reference.md#environment-variables) every environment variable.

| Script | What it does |
|---|---|
| `./dev` | Runs any command in a Go container with this folder mounted, on the host's network. For building, tests and `af` commands |
| `./run` | Runs `af` locked down: one run against a snapshot, or the whole app |
| `./build` | Cross-compiles release binaries into `dist/` |

All three use Podman, or Docker when Podman is not there.

## `./dev`

`./dev` runs a command in a `golang:1.26-bookworm` container (`AF_GO_IMAGE` for another)
with this folder mounted read-write and a persistent volume for the module and build cache.
Modules are downloaded on first use. Nothing outside this folder is visible, so paths given
to `af` must be inside it. It uses the host's network, so a model server on localhost is
reachable. It passes on `AF_BASE_URL`, `AF_MODEL` and `AF_API_KEY` from your environment and
does not read `.env`.

The default database is `af.db` in the current directory; `--db` changes it. It holds full
prompts and file contents, so on Linux and macOS it is created (or narrowed) to mode 0600.
Windows has no such mode bits; there the file gets the permissions of the folder it is in, so
keep it in a folder only you can read. The path is a plain one; a `?` in it ends the file name.

## Snapshots

`./run snapshot REPO [NAME] [REF]` copies the committed files of a git repository into
`corpus/NAME`, read-only. A working tree's `.env` and other untracked files never get in, so
they never reach the model. It warns about committed files that look like secrets. A name may
be `group/part`, so that a team given `group` sees several repositories.

Links into other repositories are not supported: only `corpus/` is mounted in the containers,
and the file tools refuse every symlink.

## One sandboxed run

`./run NAME --task "..."` executes a single `af run` in a locked-down container: the binary and
the snapshot are mounted read-only, `data/` is the only writable path, the root file system is
read-only, capabilities are dropped, and the container sits on an internal network that reaches
other containers on it and nothing else (no host, LAN or internet).

```sh
./run snapshot ../some-repo some-repo origin/main   # committed files only, into corpus/
./run check some-repo                               # probes what the sandbox can and cannot do
AF_GATEWAY_TARGET=gateway.example:4000 ./run gateway up
AF_BASE_URL=http://gateway:4000/v1 AF_MODEL=... AF_API_KEY=... ./run some-repo --task "..."
./dev bin/af runs --db data/af.db                   # read results outside the sandbox
```

`./run gateway up` starts `affwd` (`cmd/affwd`), a TCP forwarder that sits on both the sandbox
network and an outside network, under the name `gateway`, and relays to the single address in
`AF_GATEWAY_TARGET`. It is the only way out of the sandbox. Without it, runs fail closed. `./run
gateway down` stops it. It is started from `bin/affwd`: `./dev go build -o bin/affwd
./cmd/affwd`.

`AF_DATA` names another data folder. Use a scratch folder for tests: a run writes its record into
the database there.

## The whole app in a container: `./run app`

`./run app up` starts `af serve --write` inside a container with the same lock-down as a run
(rootless, read-only root file system, no capabilities, no-new-privileges, your own uid, the
internal network only). Every run, fork, board session and chat started from the page is a process
of that server, so it runs inside the same container; the page cannot start anything on the host.

```sh
./run gateway up             # the forwarder to the model gateway
./run app up                 # prints the viewer's address, http://127.0.0.1:47821/#t=...
./run app url                # prints the same address again
./run app url --new          # replaces it with a new one (restarts a running app; the old one stops working)
./run app status             # running or not, and the published port
./run app check              # probes the sandbox from inside the containers, then af selftest
./run app down               # stops and removes the containers
./run app box-image          # builds the image commands run in
./run app known save         # keeps the settings as they are now as the known state (--db: the database too, app down;
                             # --replace: instead of the one there, which is kept beside it)
./run app reset              # archives everything and starts again from the known state (--seed: with its database;
                             # --no-export: without writing the sessions out)
```

`./run app up` takes `--setup` (below) and `--agent-may-start`, which lets an agent working in the page
start things within the server's limits. It needs a `corpus/` folder and an up-to-date `bin/af` and
`bin/affwd`.

What it starts:

| Container | What it is | Network |
|---|---|---|
| `af-app` | the server, the viewer and the jobs | internal only |
| `af-app-fetcher` | reads web pages, looks names up, and is the proxy for commands | internal and outside |
| `af-app-box` | runs commands | none |
| `af-app-fwd-<host>` | one forwarder for each named endpoint's host | internal and outside |
| `af-gateway` | the forwarder to the default endpoint, started by `./run gateway up` | internal and outside |

The names follow `AF_APP_NAME`. A failed `./run app up` removes exactly the containers it started.

### The viewer's address

The viewer is published on the host's `127.0.0.1` only, port `AF_APP_PORT` (default 47821; 8700 to 8900
are refused).

- **The address is durable by default.** It carries the viewer's token (`#t=`), which works in any number of
  tabs, any number of times, and across `./run app down` and `up`, until `./run app url --new` replaces it.
- **Where the token lives.** It is 32 random bytes, kept on the host in the data folder's `viewer-token` file
  (mode 0600). It is handed to the server the same hidden way as the keys, so it is never on a command line, in
  `podman inspect`, or in the container log. Sandboxed jobs cannot read the file. `./run app check` tests this.
- **What that means.** Anyone on this machine who can read your browser's command line or history, or that file,
  can open the viewer. That is fine on a machine only you use.
- **The stricter mode.** `AF_APP_ADDRESS=once ./run app up` gives one-time addresses: each works once, within a
  minute, and `./run app url` mints the next. They come only from a socket inside the container, which answers only a
  process started by `podman exec` and refuses every process started inside the container.
- **No peer check.** A published port hides which local account connects, so the Linux same-user check is off in this
  mode, and access rests on the token. The Host header check, the token on every API route and the start limits all
  hold.

### Mounts

`/app/af` is the binary (`bin/af`), read-only; `/app/corpus` the `corpus/` folder, read-only; `/app/data` the `data/`
folder, read-write, with the database (`af.db`) and `settings.json`; `/app/known` the known state, read-only. Jobs may
read the snapshots under `corpus/` only.

### Endpoints

- **The default endpoint** goes through `af-gateway`: inside, `AF_BASE_URL` is `http://gateway:<port of
  AF_GATEWAY_TARGET>` plus the path of your `AF_BASE_URL` (or `AF_APP_BASE_URL` as given). The scheme is always http.
- **Named endpoints** are added in Server settings in setup mode, or in `data/settings.json` (`model_endpoints`); `af settings
  --endpoints` lists them. Each needs a name, a base URL and, if it takes a key, the name of the variable that holds it,
  written `env:AF_KEY_<NAME>`. Put the key itself in `.env`. This is the way to use an https endpoint:

  ```json
  {
    "model_endpoints": [
      {
        "name": "hosted",
        "base_url": "https://models.example.com/v1",
        "key_ref": "env:AF_KEY_HOSTED",
        "models": ["your-model-name"],
        "model_facts": {
          "your-model-name": {
            "context_window": 128000,
            "input_price_per_mtok": 0,
            "output_price_per_mtok": 0
          }
        }
      }
    ]
  }
  ```

- **Each named endpoint's host gets a forwarder of its own**, started by `./run app up`, relaying each of that host's
  ports to the one address the name resolved to on the host at start (or a pin in `AF_APP_RESOLVE`, `host=ip,host=ip`). On
  the internal network the forwarder carries the endpoint's own host name, so URLs need no rewriting and HTTPS names still
  match.
- **Left out, with a note**: an endpoint given by IP address, `localhost` or the host name `gateway`, and one whose name
  resolves to this machine (loopback, link-local, unspecified or a container bridge gateway) unless it is pinned in
  `AF_APP_RESOLVE`.
- Forwarders listen on their internal address only, so containers on the outside network cannot use them as relays. The
  outside network is `podman` unless `AF_OUTSIDE_NETWORK` names another.

### Setup mode

`./run app up --setup` lets the page change the named endpoints, model prices and other facts, the server's budget and the run
folders, saved to `data/settings.json`. The settings file never holds a key (saving one is refused). The forwarders and keys are
fixed when the container starts, so a new or changed endpoint works only after `./run app down` and `./run app up`. Prices and the
budget take effect at once. Inside the container only `/app/corpus` and the folders in it can be run folders.

### Keys

`AF_API_KEY` and each `AF_KEY_<NAME>` an endpoint names (all from `.env`, or your environment) are piped into the container after it
starts, into memory, read into the server's environment and deleted. They are not in the image, not in any container's stored
configuration (`./run app check` searches `podman inspect` for them) and not on any disk the container sees. Each job gets only the
key of its own endpoint.

`./run NAME` and `./dev` also keep `AF_API_KEY` out of `podman inspect`: they pass it on a file descriptor (`--preserve-fds`). Docker
has no such option, so there they use `-e`.

### The fetcher

`<app name>-fetcher` is the only container that asks websites for pages and looks names up. It is `affwd -fetch`, on the outside
network and the internal one, where it listens on port 47799 (`AF_APP_FETCHER_PORT`). It answers only the server, by a token made at
each start. Jobs cannot connect to it. The same process is the proxy for commands, on a socket in the volume `<app name>-proxy`, which
only it and the box have.

### The box

`<app name>-box` runs the commands of sessions that may run any. It is on no network, and the proxy's socket is its one way out. The
server asks it over a socket in a small volume of the same name, with a token made at each start. It has a read-only root file system,
`corpus/` read-only, and no key. Its limits:

| Variable | Default | Meaning |
|---|---|---|
| `AF_APP_BOX_MEMORY` | 2g | memory for the commands |
| `AF_APP_BOX_WORK` | 2g | room for all copies. They are kept in memory, so the container's limit is the two together |
| `AF_APP_BOX_CPUS` | 2 | CPUs |
| `AF_APP_BOX_PIDS` | 512 | processes |
| `AF_APP_BOX_IMAGE` | see below | the image |

#### The box's image

What can be run is what the image has. `./run app box-image` builds one, `localhost/af-box:latest`, from `box/Containerfile`: the image
`./run` uses for everything (a shell, Go and the usual Unix tools) with curl, jq, python3, git, wget and ripgrep (`rg`) added where they
are missing. It needs the network while it builds, and nothing of the repo goes into it.

`./run app up` takes that image when it is there and the plain one otherwise, and says which it took and whether the six tools are in
it. A running box changes only at the next `./run app down` and `up`.

There are no Node or Python packages: point `AF_APP_BOX_IMAGE` at an image with your tooling and dependencies installed, since a command
cannot download anything unless the session lets it reach a site. A Go project needs its modules vendored or in the image, and its first
build compiles the standard library. The image needs `sh`, and only its `PATH` is passed on to commands.

### Known state and reset

The known state is a folder beside the data folder, `known-state/` (or `AF_APP_KNOWN`): `settings.json` and, if you want one, `af.db`.
`./run app reset`

- stops the app (and any job it is running);
- makes `archive/<UTC time>/` beside the data folder, with `report.txt` and `report.json` (what differed from the known state),
  `sessions/` (every session as files) and `data/`;
- moves the database, its copies, `settings.json` and every file that is not af's into `data/` there. It deletes nothing. The viewer
  token and `logs/` stay (the logs are copied);
- puts the known settings in place, starts the app with the options it had if it was running, and prints a one-line summary and the
  archive's path.

It refuses when there is no known state, and nothing resets by itself. The archive's `data/` is the old state as it was, so a key someone
wrote into it is still there; the report and the sessions hold none.

**What differs, and what was refused.** Server settings shows a "Known state" block, and `af state report --db FILE --known DIR [--json]` prints the
same and more: settings that differ and who changed them through the viewer, files in the data folder that are not af's, and the requests that
were refused, by session and agent. A session's header shows how many. Refusals and settings changes are counted from the start of the
database, so a reset begins at zero.

### Jobs in the app container

Every process in the app container runs as one uid, so what separates the server from the jobs it starts comes from the kernel. The options
weighed, the full policy and the limits are in [job-isolation.md](job-isolation.md). In short:

- The server marks itself not dumpable at start, so nothing can read its environment (every key) or memory (the token) through `/proc` or
  ptrace.
- The job sandbox (on unless `AF_APP_JAIL=off`) puts each run, fork, chat and board runner in its own Landlock domain with a seccomp filter
  and process limits. A job cannot:
  - read, signal or see the command line of the server or another job;
  - read, write, replace, re-mode or ACL `settings.json` or the database, or create anything in `/app/data`;
  - read the corpus outside its own root, write the container's `/tmp`, or connect to the claim socket;
  - bind any socket, or connect anywhere but its endpoints' ports;
  - run anything but af.
- Jobs together stop 96 processes short of the container's limit, and the OOM killer takes a job before the server. Where the kernel cannot
  provide the sandbox (Landlock below version 6), the server refuses to start.
- Jobs do not open the database. Each has a private channel to the server, which applies only what concerns that job's own runs and sessions (a
  chat may act on any session). This holds outside the container too. A job stops when its server stops, and that includes a session's
  background runner.
- Still shared: one memory limit and one kernel. The sandbox is rated for read-only tools and web pages, not as the only wall for arbitrary
  code. That is why commands run in the box and never in a job.

### Checking it

`./run app check` needs the app running. It tries from inside each container what must fail (and what must work, as the control), and looks at
how the containers were started. `python3` and `curl` on the host allow a few more probes. To have it prove that the app cannot reach your own
network, name a service and a host name on it in `AF_CHECK_LAN_ADDR` (`host:port`) and `AF_CHECK_LAN_NAME`; without them those two are
skipped.

## The viewer without the containers

```sh
af serve --db data/af.db                       # read-only: prints the address and opens the browser
af serve --db data/af.db --write               # can start runs, sessions and chats
af serve --db data/af.db --no-open --addr 127.0.0.1:47821
```

The page is embedded in the binary, with no build step, and makes no request to anything but the viewer itself.

- **Read-only** is the default. The viewer opens the database read-only (SQLite's `mode=ro`), and reads while others write. SQLite creates
  `-wal` and `-shm` files beside the database, as it must to read it. If the database does not exist yet, the page says so and picks it up when it
  appears.
- **`--write`** takes the endpoint from `AF_BASE_URL`, `AF_MODEL` and `AF_API_KEY`, or from its settings file (`--settings`; by default
  `agent-framework/settings.json` in your user configuration folder). Jobs may read the folder `corpus` in the current directory, or those named in
  the settings. **`--setup`** unlocks endpoints, prices, folders and the budget. As in the container, set your model's prices before you run a
  session. Web pages work, fetched by the server process itself. Commands do not: there is no box.
- **Every API request needs the token** in the printed address, in both modes. Each start makes a new one. The browser is opened with a one-time
  code instead, since its command line can be read by others; `--no-open` skips it.
- **It listens on loopback only.** `--addr` defaults to `127.0.0.1:0`, a free port. It answers only requests whose Host header is localhost or a
  loopback address on that port, against DNS rebinding, and sends a strict Content-Security-Policy. All content shown is model output or file
  content and is placed as text, never as HTML.
- **Another address** is refused unless `--allow-remote` is given, which cannot be combined with `--write`. The token then crosses the network in
  clear text, and only IP addresses are accepted in the Host header.
- **In write mode** a change must come from the page itself and, on Linux, from your own account. Other platforms have no such check, so `--write`
  there needs `--single-user`, by which you confirm that no one else uses the machine.

A draft made with `af board draft` has a wall time of an hour unless you say otherwise, and the viewer runs none above 30 minutes: give
`--max-wall-time 30m`, or lower it on the draft.

## Release binaries

`./build` cross-compiles `af` through `./dev` into `dist/`: static (CGO off), `-trimpath`, stripped. With no arguments it builds all six targets;
name one or more to build only those.

```sh
./build                 # dist/af-{linux,darwin}-{amd64,arm64}, dist/af-windows-{amd64,arm64}.exe
./build darwin/arm64    # just one
```

The binaries need nothing installed beside them. Run them directly on each machine with the `AF_*` variables set; `./dev` and `./run` are for a
Linux host. `af selftest` checks that a binary behaves on a machine, with no model and no network. `cmd/affwd` is Linux-only and not part of
`dist/`.

## Platforms

The containers are tested with rootless Podman on Linux only. Mac and Windows (Podman machine or Docker Desktop) are unverified; Docker in
particular may not publish ports for a container whose only network is internal, and has no network named `podman`, so it needs
`AF_OUTSIDE_NETWORK`.
