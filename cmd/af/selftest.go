package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/andycop/agent-framework/selftest"
)

func init() {
	register("selftest", cmdSelftest, "check that this binary behaves on this machine (no model, no network, temp files only)")
}

func cmdSelftest(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("selftest", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the results as JSON (with OS, architecture and Go version)")
	only := fs.String("only", "", "comma-separated check names or group prefixes to run (for example confine,store-permissions)")
	keep := fs.Bool("keep", false, "keep the temporary directory for inspection and print its path")
	timeout := fs.Duration("timeout", selftest.DefaultTimeout, "time limit per check; a check still running after it fails as hung")
	list := fs.Bool("list", false, "list the checks and what a PASS of each shows, then exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("selftest: unexpected argument %q", fs.Arg(0))
	}
	var names []string
	if *only != "" {
		names = strings.Split(*only, ",")
	}
	if *list {
		checks, err := selftest.Select(names)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		for _, c := range checks {
			fmt.Fprintf(tw, "%s\t%s\n", c.Name, c.Doc)
		}
		return tw.Flush()
	}
	opts := selftest.Options{Only: names, Keep: *keep, Timeout: *timeout}
	if !*asJSON {
		opts.Progress = func(r selftest.Result) {
			line := fmt.Sprintf("%s %s (%.2fs)", r.Status, r.Name, r.Seconds)
			if r.Detail != "" {
				line += ": " + r.Detail
			}
			fmt.Fprintln(out, line)
		}
		// The header goes out before the first check so a hang shows where.
		checks, err := selftest.Select(names)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "af selftest: %d checks; each must finish within %s\n", len(checks), *timeout)
	}
	rep, err := selftest.Run(ctx, opts)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "\nplatform: %s/%s, %s", rep.OS, rep.Arch, rep.GoVersion)
		if rep.Build != "" {
			fmt.Fprintf(out, ", build %s", rep.Build)
		}
		fmt.Fprintln(out)
		if rep.Kept {
			fmt.Fprintf(out, "temporary directory kept: %s\n", rep.TempDir)
		}
		fmt.Fprintf(out, "%d passed, %d failed, %d skipped\n", rep.Passed, rep.Failed, rep.Skipped)
		fmt.Fprintln(out, "PASS: the property was exercised here and held. SKIP: not exercised here (reason given), no evidence either way.")
	}
	if rep.Failed > 0 {
		return fmt.Errorf("selftest: %d of %d checks failed", rep.Failed, len(rep.Results))
	}
	return nil
}
