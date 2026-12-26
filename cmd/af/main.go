// Command af is the agent-framework test bench CLI.
//
//	af run --task "..." --root <dir> [--policy none|mask] [--tools a,b,c] [--temperature T] [--db path] ...
//	af runs [--db path]
//	af show <run-id> [--db path]
//	af replay <run-id> --policy <name> [--db path]
//	af serve [--db path] [--addr 127.0.0.1:0] [--no-open] [--allow-remote]
//
// Each command lives in its own file and registers itself (see commands.go).
// The model endpoint comes from the environment: AF_BASE_URL (OpenAI-compatible
// base URL, e.g. ending in /v1), AF_MODEL, and optionally AF_API_KEY.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"

	// The script policy (proof of concept) registers itself with package
	// policy, and its init turns this binary into the script worker when
	// it is started with the worker argument as its only argument. Nothing
	// af or the viewer's launcher builds has that shape: every launch puts
	// a subcommand first.
	_ "github.com/andycop/agent-framework/scriptpolicy"
)

const defaultDB = "af.db"

func main() {
	// Every built-in tool registered itself in an init (packages tools and
	// board); nothing may add one from here on.
	capability.Tools.Freeze()
	// Ctrl+C, a container stop (SIGTERM) or, on Windows, closing the console
	// (delivered as SIGTERM) cancels the run, which is then recorded as ended.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "af:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		usage(out)
		return errors.New("missing command")
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage(out)
		return nil
	}
	if c, ok := commands[args[0]]; ok {
		return c.fn(ctx, args[1:], out)
	}
	usage(out)
	return fmt.Errorf("unknown command %q", args[0])
}

// splitPositional lets "<id> --flag" and "--flag <id>" both work.
func splitPositional(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// openDB adds --db to fs, parses args and opens an existing database.
func openDB(fs *flag.FlagSet, args []string) (*store.DB, error) {
	dbPath := fs.String("db", defaultDB, "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if c, err := jobstore.Inherited(); c != nil || err != nil {
		return nil, errors.New("this command reads the database itself, which a job of af serve cannot")
	}
	if _, err := os.Stat(*dbPath); err != nil {
		return nil, fmt.Errorf("database %s: %w", *dbPath, err)
	}
	return store.Open(*dbPath)
}

// openStore opens the store for a command that may be a job of af serve
// (run, fork, chat, board run). For a job, that is the channel it inherited
// from the server (package jobstore), and the database path is only a name;
// for a person at a shell it is the database, created if needed.
//
// The context it returns also ends when a job's server goes away: the job can
// record nothing more, so it stops.
func openStore(ctx context.Context, dbPath string) (store.JobStore, context.Context, error) {
	return openStoreWith(ctx, dbPath, store.Open)
}

// openForkStore is openStore for af fork, whose database must exist; a dry
// run writes nothing, so it opens it read-only.
func openForkStore(ctx context.Context, dbPath string, dryRun bool) (store.JobStore, context.Context, error) {
	return openStoreWith(ctx, dbPath, func(path string) (*store.DB, error) {
		if _, err := os.Stat(path); err != nil && !strings.HasPrefix(path, "file:") {
			return nil, fmt.Errorf("database %s: %w", path, err)
		}
		if dryRun {
			return store.OpenReadOnly(path)
		}
		return store.Open(path)
	})
}

func openStoreWith(ctx context.Context, dbPath string, open func(string) (*store.DB, error)) (store.JobStore, context.Context, error) {
	c, err := jobstore.Inherited()
	if err != nil {
		return nil, ctx, err // a job never falls back to the file
	}
	if c == nil {
		db, err := open(dbPath)
		if err != nil {
			return nil, ctx, err // not a nil *store.DB in the interface
		}
		db.UseWeb(&web.Fetcher{}) // nobody else is there to fetch pages for it
		return db, ctx, nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		<-c.Gone()
		cancel(jobstore.ErrServerGone)
	}()
	return c, ctx, nil
}

// noBox reports whether nothing here can run a session's commands: a job is
// told by af serve, and a command in a shell has no box.
func noBox(db store.JobStore) bool {
	_, direct := db.(*store.DB)
	return direct || os.Getenv(box.EnvOff) != ""
}

func opt(p *int) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprint(*p)
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
