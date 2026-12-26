package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// endpointNameRe is what an endpoint name may look like (empty allowed).
var endpointNameRe = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,63})?$`)

// runBy is who a draft is recorded as run by, from a --started-by label:
// the person using the viewer, or an in-page agent on their behalf.
func runBy(startedBy string) string {
	return store.StarterBy(startedBy)
}

// cmdBoardDraft creates a draft session from flags or a brief file, as
// af board run would create it, without running it.
func cmdBoardDraft(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("board draft", flag.ContinueOnError)
	goal := fs.String("goal", "", "the goal for the planner")
	from := fs.String("from", "", "start from this session's goal and config, with the given flags changed (see also af board copy)")
	dbPath := fs.String("db", defaultDB, "SQLite database path")
	startedBy := addStartedByFlag(fs)
	bf := addBoardFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("board draft: unexpected argument %q", fs.Arg(0))
	}
	if err := checkStartedBy(*startedBy); err != nil {
		return fmt.Errorf("board draft: %w", err)
	}
	db, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	sess, err := createBoardSession(ctx, db, *goal, *from, "", "", *startedBy, true, bf)
	if err != nil {
		return errors.New(strings.Replace(err.Error(), "board run:", "board draft:", 1))
	}
	fmt.Fprintf(out, "session: %s\ndraft: nothing runs until: af board run %s\n", sess.ID, sess.ID)
	return nil
}

// cmdBoardCopy makes a new draft from any session.
func cmdBoardCopy(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("board copy", flag.ContinueOnError)
	by := fs.String("by", "person (af board copy)", "who asked for the copy, recorded with it")
	withBoard := fs.Bool("with-board", false, "start the copy with a snapshot of the session's board: its findings, finished tasks, and goals with their answers")
	goal := fs.String("goal", "", "with --with-board: the copy's goal (default: the session's current goal)")
	personSaid := fs.String("person-said", "", "with --with-board: the person's words asking for the copy, when an agent asks on their behalf")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" || fs.NArg() > 0 {
		return errors.New("board copy: give one session id")
	}
	if !*withBoard && (*goal != "" || *personSaid != "") {
		return errors.New("board copy: --goal and --person-said go with --with-board")
	}
	if *withBoard {
		sess, sd, err := board.CopySeeded(ctx, db, id, clip(strings.TrimSpace(*by), store.MaxDecisionBy),
			board.SeedOptions{Goal: *goal, PersonSaid: *personSaid}, store.Actor{Agent: "af board copy"})
		if err != nil {
			if code := store.GoalRefusalCode(err); code != "" {
				fmt.Fprintf(out, "refused: %s\n", code)
			}
			return fmt.Errorf("board copy: %w", err)
		}
		fmt.Fprintf(out, "session: %s\ncopied from: %s\nseeded from: %s at event %d: %d findings, %d tasks carried\ndraft: nothing runs until: af board run %s\n",
			sess.ID, id, id, sd.SourceSeq, sd.Findings, sd.Tasks, sess.ID)
		return nil
	}
	sess, err := board.CopySession(ctx, db, id, clip(strings.TrimSpace(*by), store.MaxDecisionBy), store.Actor{Agent: "af board copy"})
	if err != nil {
		return fmt.Errorf("board copy: %w", err)
	}
	fmt.Fprintf(out, "session: %s\ncopied from: %s\ndraft: nothing runs until: af board run %s\n", sess.ID, id, sess.ID)
	return nil
}

// cmdBoardSettings prints a session's settings as JSON, or with --set
// changes a draft's (a JSON object of setting keys to values).
func cmdBoardSettings(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("board settings", flag.ContinueOnError)
	set := fs.String("set", "", `change a draft: a JSON object of setting keys to values, e.g. {"workers":3,"escalation.unanswered":"hold"}`)
	by := fs.String("by", "person (af board settings)", "who made the change, recorded with it")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" || fs.NArg() > 0 {
		return errors.New("board settings: give one session id")
	}
	if *set != "" {
		var in map[string]any
		if err := json.Unmarshal([]byte(*set), &in); err != nil {
			return fmt.Errorf("board settings: --set is not a JSON object: %w", err)
		}
		_, changed, err := board.UpdateDraft(ctx, db, id, in, clip(strings.TrimSpace(*by), store.MaxDecisionBy), store.Actor{Agent: "af board settings"})
		if err != nil {
			return fmt.Errorf("board settings: %w", err)
		}
		if len(changed) == 0 {
			fmt.Fprintln(out, "changed: nothing")
		} else {
			fmt.Fprintf(out, "changed: %s\n", strings.Join(changed, ", "))
		}
	}
	sess, err := db.GetSession(ctx, id)
	if err != nil {
		return fmt.Errorf("board settings: session %s: %w", id, err)
	}
	cfg, err := board.ParseConfig(sess.ConfigJSON)
	if err != nil {
		return fmt.Errorf("board settings: %w", err)
	}
	b, _ := json.MarshalIndent(board.SettingsOf(sess.Goal, cfg), "", "  ")
	fmt.Fprintln(out, string(b))
	return nil
}

// cmdBoardDelete deletes a draft that was never run.
func cmdBoardDelete(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("board delete", flag.ContinueOnError)
	by := fs.String("by", "person (af board delete)", "who deleted it, recorded with the chat turn that created it")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" || fs.NArg() > 0 {
		return errors.New("board delete: give one session id")
	}
	if err := board.DeleteDraft(ctx, db, id, clip(strings.TrimSpace(*by), store.MaxDecisionBy)); err != nil {
		return fmt.Errorf("board delete: %w", err)
	}
	fmt.Fprintf(out, "deleted draft %s\n", id)
	return nil
}
