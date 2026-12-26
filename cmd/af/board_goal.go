package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/andycop/agent-framework/store"
)

// goalRefused reports a refused goal change: a "refused: CODE" line on
// out for af serve (the API code: goal_cap, goal_started, draft,
// not_found), then the error, whose text is one plain sentence.
func goalRefused(out io.Writer, err error) error {
	if code := store.GoalRefusalCode(err); code != "" {
		fmt.Fprintf(out, "refused: %s\n", code)
	}
	return fmt.Errorf("board goal: %w", err)
}

// cmdBoardGoal adds a follow-on goal to a session that was run, or deletes
// one not yet run (--delete N). A follow-on goal works on the same board
// after the current goal ends, and runs only when af board run SESSION
// (or Run in the viewer) runs it.
func cmdBoardGoal(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	text, rest := splitPositional(rest)
	fs := flag.NewFlagSet("board goal", flag.ContinueOnError)
	textFlag := fs.String("text", "", "the goal (instead of giving it after the session id)")
	del := fs.Int("delete", 0, "delete this goal (a goal not yet run) instead of adding one")
	by := fs.String("by", "person (af board goal)", "who added or deleted it")
	said := fs.String("person-said", "", "when an agent adds it on the person's behalf: the person's own words")
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if text == "" && fs.NArg() == 1 {
		text = fs.Arg(0)
	} else if fs.NArg() > 0 {
		return fmt.Errorf("board goal: unexpected argument %q (quote the goal)", fs.Arg(0))
	}
	if *textFlag != "" {
		if text != "" {
			return errors.New("board goal: give the goal once (after the session id, or --text)")
		}
		text = *textFlag
	}
	if id == "" {
		return errors.New("board goal: give a session id")
	}
	who := clip(strings.TrimSpace(*by), store.MaxDecisionBy)
	if *del != 0 {
		if text != "" || *said != "" {
			return errors.New("board goal: --delete takes no goal text and no --person-said")
		}
		if err := db.DeleteGoal(ctx, id, *del, who, store.Actor{Agent: "af board goal"}); err != nil {
			return goalRefused(out, err)
		}
		fmt.Fprintf(out, "deleted goal %d of session %s\n", *del, id)
		return nil
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("board goal: give the goal: af board goal SESSION \"...\"")
	}
	g, err := db.AddGoal(ctx, id, text, who, *said, store.Actor{Agent: "af board goal"})
	if err != nil {
		return goalRefused(out, err)
	}
	fmt.Fprintf(out, "goal: %d\nsession: %s\nstate: %s\n", g.N, id, g.State)
	if g.State == store.GoalReady {
		fmt.Fprintf(out, "it is ready: af board run %s runs it\n", id)
	} else {
		fmt.Fprintf(out, "it waits for the current goal to end, then af board run %s runs it\n", id)
	}
	return nil
}
