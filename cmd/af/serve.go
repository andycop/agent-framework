package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	neturl "net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/container"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// openBrowser and peerChecked are variables so tests can stand in for them.
var (
	openBrowser = serve.OpenBrowser
	// peerChecked reports whether the server checks that a request comes
	// from this user (only Linux, through /proc/net/tcp).
	peerChecked = func(srv *serve.Server) bool { return srv.PeerChecked() }
	// containerMarkers are files a container engine creates inside every
	// container: Podman's /run/.containerenv and Docker's /.dockerenv.
	// --in-container refuses to start without one.
	containerMarkers = []string{"/run/.containerenv", "/.dockerenv"}
	// makeUndumpable is serve.MakeUndumpable; tests stand in for it so the
	// test process itself is not changed.
	makeUndumpable = serve.MakeUndumpable
)

// viewerTokenEnv carries the durable viewer token into af serve
// --in-container (./run app up hands it over with the keys, never on a
// command line or in the container's stored configuration).
const viewerTokenEnv = "AF_VIEWER_TOKEN"

// containerFetcher is the web fetcher ./run app up gave this container
// (web.EnvAddress, web.EnvToken), nil when it gave none: the container itself
// has no way out, so there is no other. gate is the proxy the box has through
// it, when ./run says there is one (web.EnvProxy). All of it leaves the
// environment, so that no job inherits it.
func containerFetcher() (f web.Reader, gate web.Gate, port int, err error) {
	addr, token, proxy := os.Getenv(web.EnvAddress), os.Getenv(web.EnvToken), os.Getenv(web.EnvProxy)
	os.Unsetenv(web.EnvAddress)
	os.Unsetenv(web.EnvToken)
	os.Unsetenv(web.EnvProxy)
	if addr == "" {
		return nil, nil, 0, nil
	}
	r, err := web.NewRemote(addr, token)
	if err != nil {
		return nil, nil, 0, err
	}
	if proxy != "" {
		gate = r
	}
	_, p, _ := net.SplitHostPort(addr)
	port, err = strconv.Atoi(p)
	return r, gate, port, err
}

// containerBox is the box ./run app up gave this container (box.EnvAddress,
// box.EnvToken), nil when it gave none. Both leave the environment too.
func containerBox() (box.Box, error) {
	socket, token := os.Getenv(box.EnvAddress), os.Getenv(box.EnvToken)
	os.Unsetenv(box.EnvAddress)
	os.Unsetenv(box.EnvToken)
	if socket == "" {
		return nil, nil
	}
	r, err := box.NewRemote(socket, token)
	if err != nil {
		return nil, err // not a nil *Remote in the interface
	}
	return r, nil
}

// inContainer reports whether one of containerMarkers exists.
func inContainer() bool {
	for _, m := range containerMarkers {
		if _, err := os.Stat(m); err == nil {
			return true
		}
	}
	return false
}

func init() {
	register("serve", cmdServe, "web viewer for the runs in the database (read-only unless --write)")
	register("jail", func(_ context.Context, args []string, _ io.Writer) error { return container.JailMain(args) },
		"internal: enter the job sandbox and run a job in it (af serve --jail-jobs starts every job this way)")
	register("jail-probe", func(_ context.Context, args []string, out io.Writer) error { return container.ProbeMain(args, out) },
		"internal: try, as a job, what a job must not do; used by af jail-check")
	register("jail-check", cmdJailCheck, "inside the app container: prove the job sandbox holds, with an unsandboxed job as the control "+
		"(./run app check runs it)")
}

func cmdServe(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDB, "SQLite database path (opened read-only)")
	addr := fs.String("addr", "127.0.0.1:0", "listen address; port 0 picks a free port")
	noOpen := fs.Bool("no-open", false, "do not open the system browser")
	singleUser := fs.Bool("single-user", false, "where the server cannot check which user a request comes from "+
		"(every platform but Linux): confirm that no one else uses this machine; needed there for --write, and lets "+
		"the opened page sign in by itself")
	allowRemote := fs.Bool("allow-remote", false, "allow a non-loopback --addr (no login: anyone who can reach it sees every run)")
	write := fs.Bool("write", false, "let the page change things: start runs, forks and chats as subprocesses of this binary "+
		"(model calls, using the endpoint and key in effect). Only from the viewer page itself; not with --allow-remote")
	setup := fs.Bool("setup", false, "with --write: also let the page change the named endpoints (each a base URL and the name of the "+
		"environment variable holding its key, never the key itself) and the folders runs may read, saved to the settings file")
	agentMayStart := fs.Bool(strings.TrimPrefix(serve.AgentMayStartFlag, "--"), false, "with --write: let starts that come from an agent in the page "+
		"(af.write.*) through, within the server's limits; for this process only, never saved")
	settingsPath := fs.String("settings", "", "settings file (default: the user config directory's agent-framework/settings.json)")
	known := fs.String("known", "", "the folder with this instance's known state (af state save), to compare with in Server settings; "+
		"in the app container "+serve.ContainerKnownDir+" when it is there")
	container := fs.Bool("in-container", false, "run as the server inside the app container (./run app up): --addr is the container's "+
		"own address and port, published by the engine on the host's 127.0.0.1 under the same port; no peer check (the published "+
		"port hides which account connects) and no --single-user needed; never opens a browser and never prints an address with "+
		"a token or claim code (the engine keeps the output in log files): one-time addresses come only from --claim-socket, "+
		"which it needs. Refused outside a container")
	claimSocket := fs.String("claim-socket", "", "with --in-container: a Unix socket that hands out a fresh one-time address to each "+
		"connection (read by --new-address, which ./run app url runs inside the container)")
	newAddress := fs.String("new-address", "", "print a fresh one-time address from a running server's --claim-socket and exit")
	jailJobs := fs.Bool("jail-jobs", false, "with --in-container --write: start every run, fork, chat and board runner in the job "+
		"sandbox (Landlock and seccomp; docs/job-isolation.md), so a job cannot read or signal this server or another job, write the "+
		"settings file, listen on a port or connect anywhere but its endpoints. Refused where the kernel cannot do it")
	checkSettings := fs.Bool("check-settings", false, "check the settings file as a start with the same flags would (with "+
		"--in-container: also that every root folder is inside the corpus mount), print the result and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("serve: unexpected argument %q", fs.Arg(0))
	}
	if *newAddress != "" {
		u, err := serve.NewAddress(*newAddress)
		if err != nil {
			return fmt.Errorf("serve: --new-address: %w", err)
		}
		fmt.Fprintln(out, u)
		return nil
	}
	if *checkSettings {
		srv := serve.NewWithOptions(*dbPath, serve.Options{Write: true, SettingsPath: *settingsPath, InContainer: *container})
		defer srv.Close()
		if err := srv.CheckSettings(); err != nil {
			return fmt.Errorf("serve: %w", err)
		}
		fmt.Fprintln(out, "settings file: passes the start check")
		return nil
	}
	if *container {
		return serveInContainer(ctx, out, *dbPath, *addr, *allowRemote, *claimSocket, serve.Options{Write: *write, Setup: *setup,
			AgentMayStart: *agentMayStart, SettingsPath: *settingsPath, InContainer: true, JailJobs: *jailJobs, KnownDir: *known})
	}
	if *jailJobs {
		return fmt.Errorf("serve: --jail-jobs needs --in-container")
	}
	if *claimSocket != "" {
		return fmt.Errorf("serve: --claim-socket needs --in-container")
	}
	if *setup && !*write {
		return fmt.Errorf("serve: --setup needs --write")
	}
	if *agentMayStart && !*write {
		return fmt.Errorf("serve: %s needs --write", serve.AgentMayStartFlag)
	}
	if *write && *allowRemote {
		// The token travels only in the printed URL, but over a network the
		// URL (and every request carrying the token) crosses in clear text,
		// and anyone who obtains it could start runs that spend the key.
		return fmt.Errorf("serve: --write cannot be combined with --allow-remote")
	}
	srv := serve.NewWithOptions(*dbPath, serve.Options{Write: *write, Setup: *setup, AgentMayStart: *agentMayStart,
		SettingsPath: *settingsPath, KnownDir: *known, Web: &web.Fetcher{}})
	defer srv.Close()
	if *write {
		// Settings only matter where the page can start things; a
		// read-only viewer never reads them, so a bad file does not stop it.
		if err := srv.CheckSettings(); err != nil {
			return fmt.Errorf("serve: refusing to start: %w", err)
		}
	}
	peer := peerChecked(srv)
	if *write && !peer && !*singleUser {
		// Without a same-user check the token alone grants write access, so
		// another account on this machine that learns it could spend the key.
		return fmt.Errorf("serve: --write on %s needs --single-user: this platform has no check that a request comes from "+
			"your own account, so anyone on this machine who obtains the address could start runs", runtime.GOOS)
	}
	ln, err := serve.Listen(*addr, *allowRemote)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	// The URL carries this process's token in its fragment; the page needs
	// it for every API request.
	url := srv.URL(ln.Addr())
	fmt.Fprintf(out, "af serve: %s\n", url)
	fmt.Fprintf(out, "database: %s (read-only)\n", *dbPath)
	if _, err := os.Stat(*dbPath); err != nil && !strings.HasPrefix(*dbPath, "file:") {
		fmt.Fprintf(out, "no database there yet; the page will show runs once af run creates it\n")
	}
	if *allowRemote {
		fmt.Fprintf(out, "listening on %s with --allow-remote: anyone who can reach it can read every run\n", ln.Addr())
	}
	if *write {
		fmt.Fprintln(out, "WRITE MODE: from this page you can start runs, forks and chats. They run as processes of this program, "+
			"read the folders allowed in the settings, and make model calls with the endpoint and API key in effect, which costs "+
			"money on a paid endpoint.")
		fmt.Fprintln(out, "The address above is a credential for this server while it runs: anyone with it can do the same. "+
			"Do not share or paste it; it stops working when af serve stops.")
		fmt.Fprintln(out, srv.LimitsBanner())
		if !peer {
			fmt.Fprintf(out, "NO PEER CHECK: on %s the server cannot tell which account a request comes from, so the address "+
				"alone grants write access (you confirmed with --single-user that no one else uses this machine).\n", runtime.GOOS)
		}
	}
	if srv.Setup() {
		fmt.Fprintln(out, "SETUP MODE: the page can also change the named endpoints (base URLs and the names of the variables "+
			"holding their keys, never a key) and the folders runs may read, and save them to the settings file. Restart without "+
			"--setup when done.")
	} else if *write {
		fmt.Fprintln(out, "The endpoint, key and root folders are locked; restart with --setup to change them.")
	}
	if srv.AgentMayStart() {
		fmt.Fprintln(out, "AGENTS MAY START: an agent working in the page can also start runs, forks and chats "+
			"(within the server's limits), each spending the key like one you start; this applies only because --write is on. "+
			"Restart without "+serve.AgentMayStartFlag+" to stop that.")
	}
	fmt.Fprintln(out, "press Ctrl+C to stop")
	if !*noOpen {
		// The browser gets a one-shot claim code, not the token: its command
		// line is readable by every account on this machine. Without a peer
		// check another account could race the page to that code, so unless
		// the user vouched with --single-user the bare address is opened and
		// the page asks for the printed one.
		open := srv.OpenURL(ln.Addr())
		if !peer && !*singleUser {
			open = serve.URL(ln.Addr())
			fmt.Fprintln(out, "The page opens without access: this platform cannot check which account a request comes "+
				"from, so it will ask you to paste the address printed above (or restart with --single-user).")
		}
		if err := openBrowser(open); err != nil {
			fmt.Fprintf(out, "could not open a browser (%v); open the address above yourself\n", err)
		}
	}
	return srv.Serve(ctx, ln, *allowRemote)
}

// serveInContainer is af serve --in-container: the viewer inside the app
// container. The engine publishes --addr's port on the host's 127.0.0.1
// under the same number, so the Host header check (loopback names, this
// port) holds unchanged. What differs: the listener is the container's
// interface, there is no peer check, no browser, and no address carrying
// the token or a claim code is ever printed (the engine keeps the
// container's output in log files): one-time addresses come only from the
// claim socket (./run app up and ./run app url), so it is required.
// containerUpgradeHint is what to run on the host to start a viewer that
// upgrades the database (./run app up always starts af serve --write).
const containerUpgradeHint = "on the host, run ./run app down and then ./run app up"

func serveInContainer(ctx context.Context, out io.Writer, dbPath, addr string, allowRemote bool, claimSocket string,
	o serve.Options) error {
	// A durable token (./run app keeps it and hands it over with the keys)
	// leaves the environment at once, so no job inherits it.
	tok, haveTok := os.LookupEnv(viewerTokenEnv)
	os.Unsetenv(viewerTokenEnv)
	if haveTok {
		if !serve.ValidToken(tok) {
			return fmt.Errorf("serve: %s must be 64 lowercase hex digits (32 random bytes)", viewerTokenEnv)
		}
		o.Token = tok
	}
	var err error
	if o.Web, o.Proxy, o.FetcherPort, err = containerFetcher(); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	if o.Box, err = containerBox(); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	if !inContainer() {
		return fmt.Errorf("serve: --in-container turns off the peer check and listens on a non-loopback address, so it runs only "+
			"inside a container, and no container marker (%s) was found; use ./run app up", strings.Join(containerMarkers, " or "))
	}
	// First: no other process of this uid (runs, forks, chats and board
	// runners started from the page) may read this process's environment,
	// which holds every endpoint key, or its memory, which holds the token.
	if err := makeUndumpable(); err != nil {
		return fmt.Errorf("serve: cannot protect this process's environment and memory from its children: %w", err)
	}
	if allowRemote {
		return fmt.Errorf("serve: --in-container cannot be combined with --allow-remote")
	}
	if claimSocket == "" {
		return fmt.Errorf("serve: --in-container needs --claim-socket: it is the only way to get a one-time address, since none is printed")
	}
	if o.Setup && !o.Write {
		return fmt.Errorf("serve: --setup needs --write")
	}
	if o.AgentMayStart && !o.Write {
		return fmt.Errorf("serve: %s needs --write", serve.AgentMayStartFlag)
	}
	if o.JailJobs {
		if !o.Write {
			return fmt.Errorf("serve: --jail-jobs needs --write (a read-only viewer starts no jobs)")
		}
		// Fail closed: a sandbox that cannot be entered is a start refused,
		// not jobs started without it.
		if abi := container.ABI(); abi < container.MinABI {
			return fmt.Errorf("serve: --jail-jobs: Landlock version %d is what this container offers, and the job sandbox needs %d "+
				"(0 means none: a kernel before 6.12, landlock missing from the LSM list, or a seccomp profile that blocks it); "+
				"refusing to start jobs without it. To run unsandboxed: AF_APP_JAIL=off ./run app up", abi, container.MinABI)
		}
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" || port == "0" {
		return fmt.Errorf("serve: --in-container needs --addr with a fixed port, the one published on the host (for example 0.0.0.0:47821)")
	}
	o.ViewerPort, _ = strconv.Atoi(port)
	if o.KnownDir == "" {
		if st, err := os.Stat(serve.ContainerKnownDir); err == nil && st.IsDir() {
			o.KnownDir = serve.ContainerKnownDir
		}
	}
	srv := serve.NewWithOptions(dbPath, o)
	defer srv.Close()
	if o.JailJobs {
		if err := srv.CheckViewerPort(o.ViewerPort); err != nil {
			return fmt.Errorf("serve: refusing to start: %w", err)
		}
		if o.FetcherPort > 0 {
			if err := srv.CheckFetcherPort(o.FetcherPort); err != nil {
				return fmt.Errorf("serve: refusing to start: %w", err)
			}
		}
	}
	// The page can start jobs, and a sandboxed job cannot create the
	// database: make it now if it is missing or empty. An older one is
	// upgraded now (a copy kept), or the page could read nothing; a newer
	// one stops the start, untouched.
	dbs, err := serve.PrepareDatabase(dbPath, o.Write, containerUpgradeHint)
	if err != nil {
		return fmt.Errorf("serve: refusing to start: %w", err)
	}
	created := dbs.Created
	if dbs.Problem != "" {
		srv.SetUpgradeFix(dbs.Problem)
	}
	// Before listening or printing any address: a hand-edited file with a
	// root folder outside the corpus mount (or any other fault) stops the
	// start here, with the reason, rather than refusing the first run.
	if err := srv.CheckSettings(); err != nil {
		return fmt.Errorf("serve: refusing to start: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cln, err := serve.ListenClaimSocket(claimSocket)
	if err != nil {
		ln.Close()
		return fmt.Errorf("serve: --claim-socket: %w", err)
	}
	// Closed (and so removed) before this returns, not later by the
	// goroutine, so a restart never finds it still there.
	defer cln.Close()
	go srv.ServeClaimSocket(ctx, cln, ln.Addr())
	fmt.Fprintf(out, "af serve (in a container): listening on %s, published on the host at %s\n", ln.Addr(), serve.URL(ln.Addr()))
	fmt.Fprintf(out, "database: %s (read-only)\n", dbPath)
	if dbs.From > 0 {
		fmt.Fprintf(out, "database upgraded from version %d to %d; a copy of the old file is at %s (in the data folder)\n", dbs.From, dbs.To, dbs.Copy)
	}
	if dbs.Problem != "" {
		fmt.Fprintln(out, "DATABASE NOT UPGRADED: "+dbs.Problem)
	}
	if created {
		fmt.Fprintf(out, "created an empty database there (schema version %d) for the jobs started from the page\n", store.SchemaVersion)
	} else if _, err := os.Stat(dbPath); err != nil && !strings.HasPrefix(dbPath, "file:") {
		fmt.Fprintf(out, "no database there yet; the page will show runs once af run creates it\n")
	}
	if o.Token != "" {
		fmt.Fprintln(out, "NO PEER CHECK: the published port hides which account connects, so access is the token. DURABLE ADDRESS: "+
			"./run app url prints an address that carries it; it works in any number of tabs, any number of times, and across "+
			"restarts, until ./run app url --new replaces it. Anyone on this machine who can read your browser's command line or "+
			"history, or the viewer-token file in the data folder, can open the viewer: fine on a machine only you use. For "+
			"addresses that work once, within a minute, start with AF_APP_ADDRESS=once ./run app up.")
	} else {
		fmt.Fprintln(out, "NO PEER CHECK: the published port hides which account connects, so access is the token, which only a "+
			"one-time address hands out. Each one works once, within a minute.")
	}
	if o.Write {
		fmt.Fprintln(out, "WRITE MODE: from this page you can start runs, forks and chats. They run as processes of this program, "+
			"inside this container, read the folders allowed in the settings, and make model calls with the endpoint and API key "+
			"in effect, which costs money on a paid endpoint.")
		fmt.Fprintln(out, srv.LimitsBanner())
		if srv.JailJobs() {
			fmt.Fprintln(out, "JOB SANDBOX: every job starts sandboxed (Landlock version "+strconv.Itoa(container.ABI())+"): it cannot read or "+
				"signal this server or another job, read or write the settings file, listen on a port, or connect anywhere but its "+
				"endpoints. It cannot open the database: what it records goes through this server, which applies only what "+
				"concerns that job (docs/job-isolation.md).")
		} else {
			fmt.Fprintln(out, "NO JOB SANDBOX: jobs run as ordinary processes of this container; they cannot read this server's "+
				"environment or memory, but can read or signal one another and write the settings file.")
		}
	}
	if srv.Setup() {
		// The settings file only ever holds key references (the save
		// refuses a key), so setup here cannot write a key to disk.
		fmt.Fprintln(out, "SETUP MODE: the page can also change the named endpoints (base URLs and the names of the variables "+
			"holding their keys, never a key) and the folders runs may read, and save them to the settings file in the data "+
			"folder. The container's forwarders and keys are fixed when it starts: a new or changed endpoint is reachable, with "+
			"its key, only after ./run app down and ./run app up. Restart without --setup when done.")
	} else if o.Write {
		fmt.Fprintln(out, "The endpoints and root folders are locked: restart with ./run app up --setup to change them.")
	}
	if srv.AgentMayStart() {
		fmt.Fprintln(out, "AGENTS MAY START: an agent working in the page can also start runs, forks and chats "+
			"(within the server's limits), each spending the key like one you start.")
	}
	// No address here: this output is kept in the engine's log files.
	fmt.Fprintln(out, "To open the viewer, "+serve.ContainerURLHint+".")
	return srv.Serve(ctx, ln, false)
}

// cmdJailCheck is af jail-check: run inside the app container (./run app
// check does, with podman exec), it starts the sandbox probe as real jobs
// through the server's launcher code, once sandboxed exactly as af serve
// --jail-jobs would and once unsandboxed as the control, and prints one
// PASS or FAIL line per property. It changes nothing: the probe opens the
// settings file and the database for writing without writing, rolls back
// its database transaction, and signals with signal 0.
func cmdJailCheck(_ context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("jail-check", flag.ContinueOnError)
	dbPath := fs.String("db", "/app/data/af.db", "the database af serve uses")
	settings := fs.String("settings", "/app/data/settings.json", "the settings file")
	corpus := fs.String("corpus", "/app/corpus", "the corpus folder")
	claim := fs.String("claim-socket", "/tmp/af-serve/claim.sock", "the claim socket")
	tokenFile := fs.String("token-file", "/app/data/viewer-token", "the durable viewer token file (./run app keeps it)")
	appPort := fs.Int("app-port", 0, "the viewer's port inside the container")
	endpoint := fs.String("endpoint", "", "an endpoint base URL the probe job is given (and may reach)")
	fetcher := fs.String("fetcher", "", "host:port of the web fetcher, which a job may not reach")
	boxSocket := fs.String("box", "", "the socket of the box that runs commands, which a job may not reach")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if abi := container.ABI(); abi < container.MinABI {
		return fmt.Errorf("jail-check: Landlock version %d here; the job sandbox needs %d", abi, container.MinABI)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	jail, err := serve.ContainerJobJail(*dbPath, *corpus)
	if err != nil {
		return err
	}
	probe := []string{"--settings", *settings, "--db", *dbPath, "--corpus", *corpus, "--claim", *claim, "--token-file", *tokenFile,
		"--db-copy", serve.DatabaseCopyPath(*dbPath), "--known", filepath.Join(serve.ContainerKnownDir, "settings.json")}
	// The database the page reads: an older one (not upgraded at start)
	// would leave every data route answering 503 while the rest passes.
	dbLine, dbOK := serve.DatabaseCheck(*dbPath)
	fmt.Fprintln(out, map[bool]string{true: "PASS  ", false: "FAIL  "}[dbOK]+dbLine)
	if *appPort > 0 {
		probe = append(probe, "--app-port", strconv.Itoa(*appPort))
	}
	if *fetcher != "" {
		probe = append(probe, "--fetcher", *fetcher)
	}
	if *boxSocket != "" {
		probe = append(probe, "--box", *boxSocket)
	}
	if *endpoint != "" {
		u, err := neturl.Parse(*endpoint)
		if err != nil || u.Host == "" {
			return fmt.Errorf("jail-check: bad --endpoint %q", *endpoint)
		}
		host := u.Host
		if u.Port() == "" {
			port := "80"
			if u.Scheme == "https" {
				port = "443"
			}
			host = net.JoinHostPort(u.Hostname(), port)
		}
		probe = append(probe, "--endpoint", host)
	}
	jail.ViewerPort = *appPort
	// The model facts as af serve gives its planning jobs, from the same
	// settings file (none when it is missing).
	var extra []string
	if facts, err := serve.ModelFactsJSON(*settings, os.Getenv); err == nil {
		extra = append(extra, board.ModelFactsEnv+"="+facts)
	} else if _, serr := os.Stat(*settings); serr == nil {
		return fmt.Errorf("jail-check: the settings file: %w", err)
	}
	ok, err := serve.JailCheck(exe, jail, serverPID(), *appPort, probe, *endpoint, extra, out)
	if err != nil {
		return fmt.Errorf("jail-check: %w", err)
	}
	if !ok {
		return errors.New("jail-check: the job sandbox does not hold (FAIL lines above)")
	}
	if !dbOK {
		return errors.New("jail-check: " + dbLine)
	}
	return nil
}

// serverPID finds af serve --in-container in this container's process
// list (its command line stays readable though it is not dumpable); 0 if
// none.
func serverPID() int {
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil {
			continue
		}
		a := strings.Split(string(b), "\x00")
		if len(a) > 2 && a[1] == "serve" && slices.Contains(a, "--in-container") {
			return pid
		}
	}
	return 0
}
