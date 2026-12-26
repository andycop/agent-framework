package board

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// How long the block about websites in a message may get: entries in one
// list, and characters of what the person said about a site.
const (
	sitesListed = 15
	siteNoteLen = 100
)

// siteLines tells a run where the session's websites stand: allowed, refused,
// asked for without an answer yet, and closed for failing. The planner reads
// of every task a site holds up, a worker of its own.
func siteLines(s store.SessionSites, role, taskID string) string {
	var b strings.Builder
	list := func(what string, rows []string, sep string) {
		if len(rows) == 0 {
			return
		}
		if n := len(rows) - sitesListed; n > 0 {
			rows = append(slices.Clone(rows[:sitesListed]), fmt.Sprintf("and %d more", n))
		}
		fmt.Fprintf(&b, "- %s: %s\n", what, strings.Join(rows, sep))
	}
	list("allowed, each with its subdomains", s.Allowed, ", ")
	var refused, open, closed []string
	for _, n := range s.Refused {
		row := n.Site + " (" + web.Clock(n.At)
		if n.Note != "" {
			row += fmt.Sprintf(", they said: %q", clipText(oneLine(n.Note), siteNoteLen))
		}
		refused = append(refused, row+neededBy(n)+")")
	}
	for _, n := range s.Unanswered {
		open = append(open, n.Site+" (since "+web.Clock(n.At)+neededBy(n)+")")
	}
	for _, c := range s.Closed {
		closed = append(closed, c.Host+" (failing since "+web.Clock(c.Since)+")")
	}
	list("refused by the person", refused, "; ")
	list("asked for, no answer yet", open, "; ")
	if role != RolePlanner && len(refused)+len(open) > 0 {
		b.WriteString("- if your task needs one of those, you may add its need to the request once, with ask_site; do not expect an answer, and carry on without the site\n")
	}
	list("closed for this session, nothing more is sent there", closed, ", ")
	rows := 0
	for _, t := range s.Tasks {
		if role != RolePlanner && t.TaskID != taskID {
			continue
		}
		if row := heldUp(t, s); row != "" {
			if rows++; rows <= sitesListed {
				fmt.Fprintf(&b, "- %s\n", row)
			}
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\nWEBSITES (as they stand now):\n" + b.String()
}

// plural is a count with its noun.
func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// neededBy says how many tasks need a site that was asked for.
func neededBy(n store.SiteNote) string {
	if n.Tasks == 0 {
		return ""
	}
	return ", needed by " + plural(n.Tasks, "task")
}

// heldUp says how a site holds up a task: it fails, is closed, or has had all
// the requests a task may make. "": it does not.
func heldUp(t store.TaskSite, s store.SessionSites) string {
	i := slices.IndexFunc(s.Closed, func(c store.SiteClosure) bool { return web.Covered(c.Host, []string{t.Site}) })
	spent := s.PerTask > 0 && t.Requests >= s.PerTask
	if t.Failed == 0 && i < 0 && !spent {
		return ""
	}
	row := fmt.Sprintf("task %s and %s: %d of its %d requests failed", t.TaskID, t.Site, t.Failed, t.Requests)
	if t.Unseen > 0 {
		row += fmt.Sprintf(" (%d were made by commands over https, whose answers are not seen here)", t.Unseen)
	}
	if spent {
		row += fmt.Sprintf("; it may make no more than %d", s.PerTask)
	}
	if i >= 0 {
		row += "; " + s.Closed[i].Host + " is closed since " + web.Clock(s.Closed[i].At)
	}
	return row
}

// PlannerSitesSystem is added to the planner's system prompt in a session
// whose team can read websites.
const PlannerSitesSystem = "Your message lists the websites the team may read and those it was refused, has asked for or finds failing. " +
	"Do not give a worker a task that needs an unanswered site as its only work: plan other work until it is answered. " +
	"Do not plan work on a site that was refused or is closed."

// siteBlock is siteLines for a run, "" in a session without websites.
func (s *session) siteBlock(ctx context.Context, role, taskID string) (string, error) {
	if len(s.cfg.Web.Sites) == 0 {
		return "", nil
	}
	x, err := s.db.SessionSites(ctx, s.sess.ID)
	if err != nil {
		return "", err
	}
	return siteLines(x, role, taskID), nil
}
