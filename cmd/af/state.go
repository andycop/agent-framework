package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/store"
)

func init() {
	register("state", cmdState, "state report|save: how an instance differs from its known state (settings, files, refused requests), and keeping that state")
}

const stateUsage = `usage:
  af state report --db FILE [--settings FILE] [--known DIR] [--json]
        what differs from the known state: settings, files in the data folder that af did not put there, settings
        changed through the viewer, and the requests that were refused. It changes nothing.
  af state save --db FILE [--settings FILE] --known DIR [--with-db] [--replace]
        keep the settings, and with --with-db the database, as the known state (settings.json, af.db). Run it with
        --with-db only while no server uses the database.
./run app known save and ./run app reset use these for the app container.`

func cmdState(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(out, stateUsage)
		return errors.New("state: missing subcommand")
	}
	if c, err := jobstore.Inherited(); c != nil || err != nil {
		return errors.New("this command reads the database itself, which a job of af serve cannot")
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprintln(out, stateUsage)
		return nil
	case "report", "save":
	default:
		fmt.Fprintln(out, stateUsage)
		return fmt.Errorf("state: unknown subcommand %q", args[0])
	}
	fs := flag.NewFlagSet("state "+args[0], flag.ContinueOnError)
	db := fs.String("db", defaultDB, "SQLite database path; its folder is the data folder")
	settings := fs.String("settings", "", "the settings file (default: settings.json beside the database)")
	known := fs.String("known", "", "the known state folder")
	var asJSON, withDB, replace *bool
	if args[0] == "report" {
		asJSON = fs.Bool("json", false, "print JSON")
	} else {
		withDB = fs.Bool("with-db", false, "keep the database too")
		replace = fs.Bool("replace", false, "replace a known state that is there (the old files are kept beside it)")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("state %s: unexpected argument %q", args[0], fs.Arg(0))
	}
	if *settings == "" {
		*settings = filepath.Join(filepath.Dir(*db), "settings.json")
	}
	if args[0] == "save" {
		did, err := serve.SaveKnownState(serve.SaveOptions{DB: *db, Settings: *settings, Known: *known, WithDatabase: *withDB, Replace: *replace,
			Getenv: os.Getenv, Now: time.Now()})
		for _, l := range did {
			fmt.Fprintln(out, l)
		}
		if err != nil {
			return fmt.Errorf("state save: %w", err)
		}
		return nil
	}
	r := serve.State(ctx, serve.StateOptions{DB: *db, Settings: *settings, Known: *known, Getenv: os.Getenv})
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	fmt.Fprint(out, r.Text())
	return nil
}

// cmdBoardExport is af board export.
func cmdBoardExport(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("board export", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDB, "SQLite database path (only read)")
	dir := fs.String("out", "", "the folder to write to: each session gets a new folder in it")
	all := fs.Bool("all", false, "every session")
	settings := fs.String("settings", "", "the viewer's settings file, for the models' prices (default: settings.json beside the database, else the user's)")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if id == "" {
		id = fs.Arg(0)
	}
	if *dir == "" {
		return errors.New("board export: say where with --out DIR")
	}
	if (id == "") == !*all {
		return errors.New("board export: give a session id, or --all")
	}
	if c, err := jobstore.Inherited(); c != nil || err != nil {
		return errors.New("this command reads the database itself, which a job of af serve cannot")
	}
	if _, err := os.Stat(*dbPath); err != nil {
		return fmt.Errorf("database %s: %w", *dbPath, err)
	}
	db, err := store.OpenReadOnly(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	ids := []string{id}
	if *all {
		ids = nil
		for {
			list, total, err := db.ListSessions(ctx, 500, len(ids))
			if err != nil {
				return err
			}
			for _, s := range list {
				ids = append(ids, s.Session.ID)
			}
			if len(list) == 0 || len(ids) >= total {
				break
			}
		}
	}
	o := serve.ExportOptions{DB: db, DBPath: *dbPath, Settings: settingsFor(ctx, db, *settings), Getenv: os.Getenv, Out: *dir}
	failed := 0
	for _, id := range ids {
		p, err := serve.ExportSession(ctx, o, id)
		if err != nil {
			if !*all {
				return fmt.Errorf("board export: %s: %w", id, err)
			}
			failed++
			fmt.Fprintf(out, "session %s was not exported: %v\n", id, err)
			continue
		}
		fmt.Fprintln(out, p)
	}
	if *all {
		fmt.Fprintf(out, "%d of %d sessions exported\n", len(ids)-failed, len(ids))
	}
	if failed > 0 {
		return fmt.Errorf("board export: %d sessions were not exported", failed)
	}
	return nil
}
