package main

import (
	"flag"
	"fmt"
	"regexp"
)

// --started-by labels who started a run, such as "viewer" or
// "viewer:agent:NAME"; it is recorded as fork.ConfigStartedBy
// (started_by) in config_json, and absent when not given.

const maxStartedBy = 80

var startedByPattern = regexp.MustCompile(`^[A-Za-z0-9 ._:-]+$`)

// addStartedByFlag declares --started-by on a command.
func addStartedByFlag(fs *flag.FlagSet) *string {
	return fs.String("started-by", "", fmt.Sprintf("who started this, recorded with the run as started_by (at most %d characters: "+
		"letters, digits, space and . _ : -), for example viewer", maxStartedBy))
}

// checkStartedBy refuses a --started-by value outside the label rules; ""
// (not given) is fine.
func checkStartedBy(v string) error {
	switch {
	case v == "":
		return nil
	case len(v) > maxStartedBy:
		return fmt.Errorf("--started-by is %d characters, at most %d", len(v), maxStartedBy)
	case !startedByPattern.MatchString(v):
		return fmt.Errorf("--started-by %q may hold only letters, digits, space and . _ : -", v)
	}
	return nil
}
