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
	"github.com/andycop/agent-framework/store"
)

func init() {
	register("groups", cmdGroups, "list fork groups")
	register("group", cmdGroup, "show a fork group: each run's axes, next action, tokens, and whether it matched the parent")
}

func cmdGroups(ctx context.Context, args []string, out io.Writer) error {
	db, err := openDB(flag.NewFlagSet("groups", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	defer db.Close()
	groups, err := db.ListGroups(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tCREATED\tPARENT\tAT\tRUNS\tLABEL")
	for _, g := range groups {
		runs, err := db.GroupRuns(ctx, g.ID, 1)
		if err != nil {
			return err
		}
		parent := g.ParentRunID
		if parent == "" {
			parent = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n", g.ID, g.CreatedAt.Local().Format(time.DateTime), parent, g.ForkStep,
			len(runs), clip(g.Label, 50))
	}
	return tw.Flush()
}

func cmdGroup(ctx context.Context, args []string, out io.Writer) error {
	id, rest := splitPositional(args)
	fs := flag.NewFlagSet("group", flag.ContinueOnError)
	db, err := openDB(fs, rest)
	if err != nil {
		return err
	}
	defer db.Close()
	if id == "" {
		id = fs.Arg(0)
	}
	if id == "" {
		return errors.New("group: group id required")
	}
	gv, err := fork.LoadGroup(ctx, db, id)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("group: no group %q", id)
	}
	if err != nil {
		return err
	}
	return printGroup(out, gv)
}

// printGroup renders a group as a table of differences. Nothing is scored or
// ranked: runs are listed oldest first.
func printGroup(out io.Writer, gv fork.GroupView) error {
	g := gv.Group
	fmt.Fprintf(out, "group %s", g.ID)
	if g.Label != "" {
		fmt.Fprintf(out, "  %q", g.Label)
	}
	fmt.Fprintf(out, "  (%d runs)\n", len(gv.Runs))
	groupBy := fork.ParseStartedBy(g.SpecJSON)
	if groupBy != "" {
		fmt.Fprintf(out, "started by: %s\n", groupBy)
	}
	for _, rv := range gv.Runs {
		// A run that joined the group later may have been started by
		// someone else.
		if rv.Run.StartedBy != groupBy {
			fmt.Fprintf(out, "run %s started by: %s\n", rv.Run.ID, orDash(rv.Run.StartedBy))
		}
	}
	if g.ParentRunID != "" {
		fmt.Fprintf(out, "forked from %s at call %d", g.ParentRunID, g.ForkStep)
		if !gv.ParentFound {
			fmt.Fprint(out, " (parent not in this database)")
		}
		fmt.Fprintln(out)
		if gv.ParentFound {
			fmt.Fprintf(out, "parent's action: %s\n", gv.ParentAction.Summary(160))
		}
	}
	varied := map[string]bool{}
	for _, k := range gv.Varied {
		varied[k] = true
	}
	var fixed []string
	for _, k := range gv.AxisKeys {
		if !varied[k] && len(gv.Runs) > 0 {
			fixed = append(fixed, k+"="+fork.FormatAxis(gv.Runs[0].Axes[k]))
		}
	}
	if len(fixed) > 0 {
		fmt.Fprintf(out, "same for every run: %s\n", strings.Join(fixed, "  "))
	}
	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	head := []string{"RUN"}
	for _, k := range gv.Varied {
		head = append(head, strings.ToUpper(k))
	}
	head = append(head, "REASON", "PRIME", "VIEW", "SAME", "IN", "EST", "NEXT ACTION")
	fmt.Fprintln(tw, strings.Join(head, "\t"))
	for _, rv := range gv.Runs {
		cells := []string{rv.Run.ID}
		for _, k := range gv.Varied {
			cells = append(cells, fork.FormatAxis(rv.Axes[k]))
		}
		in := "-"
		if rv.Run.ReportedCalls > 0 {
			in = fmt.Sprint(rv.Run.InputTokens)
		}
		reason := rv.Run.TerminalReason
		if reason == "" {
			reason = "running"
		}
		cells = append(cells, reason, orDash(fork.PrimeKind(rv.Prime)), rv.View.Text(), sameText(rv.SameAsParent), in, fmt.Sprint(rv.Run.EstViewTokens), rv.Action.Summary(80))
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(out, "\nPRIME is how the run's policy started: primed from the parent's state (primed-unused: primed, but its first")
	fmt.Fprintln(out, "request differed from the parent's, so it decided afresh), stateless (needs none), or cold")
	fmt.Fprintln(out, "(cold-policy: the policy differs; cold-off: --cold; cold-edit: the seed was edited; cold-failed: priming refused).")
	fmt.Fprintln(out, "VIEW is whether the run's first request showed the model the same context as the parent's at the fork step;")
	fmt.Fprintln(out, "SAME whether its next action matched the parent's. IN is reported input tokens, EST the estimated view")
	fmt.Fprintln(out, "(chars/4), both summed over the run's calls.")
	seenEdit := map[string]bool{}
	for _, rv := range gv.Runs {
		if rv.EditSummary == "" || seenEdit[rv.Edit] {
			continue
		}
		if len(seenEdit) == 0 {
			fmt.Fprintln(out, "\ncontext edits (proof of concept):")
		}
		seenEdit[rv.Edit] = true
		fmt.Fprintf(out, "  %s: %s\n", rv.Edit, rv.EditSummary)
	}
	header := false
	for _, rv := range gv.Runs {
		if rv.View == nil || rv.View.Difference == "" {
			continue
		}
		if !header {
			fmt.Fprintln(out, "\nview differences:")
			header = true
		}
		fmt.Fprintf(out, "  %s: %s\n", rv.Run.ID, rv.View.Difference)
	}
	for _, rv := range gv.Runs {
		if rv.Axes[fork.AxisControl] == true && rv.View != nil && (rv.View.Same == nil || !*rv.View.Same) {
			fmt.Fprintln(out)
			controlWarning(out, rv.Run.ID, rv.View)
		}
	}
	return nil
}
