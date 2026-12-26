package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/andycop/agent-framework/adapter"
)

func init() { register("runs", cmdRuns, "list the runs in the database") }

func cmdRuns(ctx context.Context, args []string, out io.Writer) error {
	db, err := openDB(flag.NewFlagSet("runs", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	defer db.Close()
	runs, err := db.Runs(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTARTED\tPOLICY\tMODEL\tREASON\tTASK")
	for _, r := range runs {
		reason := r.TerminalReason
		if emptyReply(r.ConfigJSON) {
			reason += " (empty reply)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.StartedAt.Local().Format(time.DateTime),
			r.Policy, r.Model, reason, clip(r.Task, 50))
	}
	return tw.Flush()
}

// emptyReplyNote is printed for a run whose final reply was empty.
const emptyReplyNote = "note: the final reply had no text and no tool call, so the run ended without an answer"

// emptyReply reports whether a run recorded an empty final reply.
func emptyReply(configJSON string) bool {
	var c struct {
		FinalReply string `json:"final_reply"`
	}
	_ = json.Unmarshal([]byte(configJSON), &c)
	return c.FinalReply == adapter.FinalReplyEmpty
}
