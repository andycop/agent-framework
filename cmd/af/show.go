package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

func init() { register("show", cmdShow, "print one run: rows, calls and the final answer") }

func cmdShow(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" {
		id = fs.Arg(0)
	}
	if id == "" {
		return errors.New("show: run id required")
	}
	r, err := db.GetRun(ctx, id)
	if err != nil {
		return err
	}
	rows, err := db.Rows(ctx, id)
	if err != nil {
		return err
	}
	calls, err := db.Calls(ctx, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "run %s  policy=%s  model=%s  counter=%s\n", r.ID, r.Policy, r.Model, r.TokenCounter)
	fmt.Fprintf(out, "task: %s\nreason: %s\n", r.Task, r.TerminalReason)
	if emptyReply(r.ConfigJSON) {
		fmt.Fprintln(out, emptyReplyNote)
	}
	if by := fork.ParseStartedBy(r.ConfigJSON); by != "" {
		fmt.Fprintf(out, "started by: %s\n", by)
	}
	if r.ParentRunID != "" {
		fmt.Fprintf(out, "forked from %s at call %d, mode %s, group %s, axes %s\n", r.ParentRunID, r.ForkStep, r.Mode, orDash(r.GroupID), r.AxesJSON)
	} else if r.Mode != "" && r.Mode != store.ModeForward {
		fmt.Fprintf(out, "mode: %s\n", r.Mode)
	}
	if r.Error != "" {
		fmt.Fprintf(out, "error: %s\n", r.Error)
	}

	fmt.Fprintf(out, "\nrows (%d, %d tokens estimated):\n", len(rows), ledger.TotalTokens(rows))
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTEP\tMSG\tROLE\tKIND\tTOOL\tTOKENS\tCONTENT")
	for _, row := range rows {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%s\t%d\t%s\n", row.ID, row.Step, row.Msg, row.Role, row.Kind,
			row.ToolName, row.Tokens, clip(row.Text(), 60))
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprintf(out, "\ncalls (%d):\n", len(calls))
	tw = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STEP\tLATENCY\tIN\tOUT\tCACHED\tEST_VIEW\tEST_OVERHEAD\tCALIB\tEST_FULL\tFULL/MASKED/SUMMARY\tNOTE")
	for _, c := range calls {
		var nf, nm, ns int
		for _, it := range c.View {
			switch it.State {
			case ledger.StateMasked:
				nm++
			case ledger.StateSummary:
				ns++
			default:
				nf++
			}
		}
		note := c.Error
		if c.PolicyError != "" {
			note = strings.TrimSpace(note + " policy: " + c.PolicyError)
		}
		calib := "-"
		if c.Calibration != nil {
			calib = fmt.Sprintf("%.2f", *c.Calibration)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%d\t%d/%d/%d\t%s\n", c.Step, c.Latency.Round(time.Millisecond),
			opt(c.InputTokens), opt(c.OutputTokens), opt(c.CachedTokens), c.EstViewTokens, c.EstOverheadTokens, calib,
			c.EstFullTokens, nf, nm, ns, clip(note, 60))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if r.FinalText != "" {
		fmt.Fprintf(out, "\nfinal answer:\n%s\n", r.FinalText)
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
