package fork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// Config keys under which a fork run records its view check.
const (
	ConfigViewSame       = "view_same_as_parent"
	ConfigViewDifference = "view_difference"
	// ConfigPolicyPrime is whether the run's policy was primed from the
	// parent's recorded state (see PrimeNote).
	ConfigPolicyPrime = "policy_prime"
	// ConfigEdit and the keys after it describe a run's context edit: its
	// name, the sha256 of its file, a one-line summary of what it did, and
	// the parent row ids it dropped.
	ConfigEdit        = "edit"
	ConfigEditSHA256  = "edit_sha256"
	ConfigEditSummary = "edit_summary"
	ConfigEditDropped = "edit_dropped_rows"
	// ConfigPolicyScriptSHA256 is the full sha256 of a script policy's
	// source (proof of concept); the source itself is in policy_options.
	ConfigPolicyScriptSHA256 = "policy_script_sha256"
	// ConfigStartedBy records who started a run or group (a label such as
	// "viewer"), in config_json and a fork group's spec_json.
	ConfigStartedBy = "started_by"
	// ConfigViewWhere is ViewCheck.Where.
	ConfigViewWhere = "view_difference_where"
)

// Where a view difference lies (ViewCheck.Where).
const (
	// WhereEdits: the views differ only in rows a context edit dropped,
	// changed or inserted.
	WhereEdits = "edits"
	// WhereElsewhere: they differ in rows no edit touched (as well).
	WhereElsewhere = "elsewhere"
)

// Prime notes, as recorded in config_json policy_prime. A note that starts
// with PrimeColdPrefix and is none of the fixed ones says why priming failed.
const (
	// PrimePrimed: Prime accepted the parent's record (the adapter's note).
	// A fork refines it after the first call, for policies that report
	// whether the pinned decisions were used, to PrimePrimedUsed or
	// PrimePrimedUnusedPrefix plus why.
	PrimePrimed = "primed"
	// PrimePrimedUsed: primed, and the first request got the parent's
	// fork-step decisions.
	PrimePrimedUsed = "primed, used"
	// PrimePrimedUnusedPrefix starts the note of a policy that was primed
	// but whose first request did not match the parent's (the rest says
	// why); it decided afresh from the primed state.
	PrimePrimedUnusedPrefix = "primed, not used: "
	// PrimeStateless: the parent's policy keeps no state across calls, so
	// it needs no priming to decide as the parent's did.
	PrimeStateless = "stateless"
	// PrimeColdPolicy: cold by necessity, the run varies the policy or its
	// options, so there is no state of it to continue.
	PrimeColdPolicy = "cold: the policy differs from the parent's"
	// PrimeColdOff: cold because priming was turned off (af fork --cold).
	PrimeColdOff = "cold: priming turned off"
	// PrimeColdEdit: cold because a context edit changed the seed. The
	// Primer contract replays the parent's fork-step decisions for the exact
	// rows it is primed with, which on an edited seed would apply the
	// parent's choices (a mask, say) to rows the edit changed; so an edited
	// run's policy decides afresh from a cold start.
	PrimeColdEdit = "cold: the seed was edited"
	// PrimeColdPrefix starts every cold note.
	PrimeColdPrefix = "cold: "
)

// PrimeKind sorts a prime note into "primed", "primed-unused",
// "stateless", "cold-policy", "cold-off", "cold-edit" or "cold-failed"; ""
// for an empty note.
func PrimeKind(note string) string {
	switch {
	case note == "":
		return ""
	case note == PrimePrimed || note == PrimePrimedUsed:
		return "primed"
	case strings.HasPrefix(note, PrimePrimedUnusedPrefix):
		return "primed-unused"
	case note == PrimeStateless:
		return "stateless"
	case note == PrimeColdPolicy:
		return "cold-policy"
	case note == PrimeColdOff:
		return "cold-off"
	case note == PrimeColdEdit:
		return "cold-edit"
	}
	return "cold-failed"
}

// ParseEditSummary reads a run's context edit summary from its
// config_json; "" for a run without an edit.
func ParseEditSummary(configJSON string) string {
	var raw struct {
		Summary string `json:"edit_summary"`
	}
	_ = json.Unmarshal([]byte(configJSON), &raw)
	return raw.Summary
}

// ParseStartedBy reads started_by from a run's config_json or a group's
// spec_json; "" when absent.
func ParseStartedBy(js string) string {
	var raw struct {
		StartedBy string `json:"started_by"`
	}
	_ = json.Unmarshal([]byte(js), &raw)
	return raw.StartedBy
}

// ParsePrimeNote reads a run's policy_prime from its config_json.
func ParsePrimeNote(configJSON string) string {
	var raw struct {
		Note string `json:"policy_prime"`
	}
	_ = json.Unmarshal([]byte(configJSON), &raw)
	return raw.Note
}

// ViewCheck says whether a fork's first request showed the model the same
// context as the parent's request at the fork step: the same rows, in the
// same order, each in the same state with the same replacement text.
//
// A fork's policy starts cold, so a policy that keeps state across calls
// (summarise's cache, curate's verdicts) can project a different view at
// the fork step even when nothing was varied. When the control run's view
// differs, the fork point itself was not reproduced, and differences between
// the runs cannot be put down to the axes alone.
type ViewCheck struct {
	// Same is true or false, or nil when it is unknown (the parent recorded
	// no view at that call, or the fork made no call).
	Same *bool `json:"view_same_as_parent"`
	// Difference describes the difference, or why it is unknown; "" when
	// the views are the same.
	Difference string `json:"view_difference"`
	// Where, for a run with a context edit whose view differs, is
	// WhereEdits when it differs only where the edit changed the history
	// and WhereElsewhere when it differs in untouched rows too. Empty for
	// runs without an edit.
	Where string `json:"view_difference_where,omitempty"`
}

// Text renders the check for a table cell: "same", "differs", "edits
// only" (an edited run that differs only where edited) or "unknown".
func (c *ViewCheck) Text() string {
	switch {
	case c == nil:
		return "-"
	case c.Same == nil:
		return "unknown"
	case *c.Same:
		return "same"
	case c.Where == WhereEdits:
		return "edits only"
	}
	return "differs"
}

// viewEntry is one row of a view, in parent row ids.
type viewEntry struct {
	row   string
	state ledger.State
	text  string
	// edit is the fork row's edit marker; inserted rows have no parent row.
	edit string
}

// CheckView compares the fork run's view at step with the parent's.
func CheckView(ctx context.Context, db store.JobStore, parentID, forkID string, step int) (ViewCheck, error) {
	unknown := func(why string) (ViewCheck, error) { return ViewCheck{Difference: why}, nil }
	pc, err := db.CallAt(ctx, parentID, step)
	if errors.Is(err, store.ErrNotFound) {
		return unknown(fmt.Sprintf("the parent recorded no call %d", step))
	}
	if err != nil {
		return ViewCheck{}, err
	}
	fc, err := db.CallAt(ctx, forkID, step)
	if errors.Is(err, store.ErrNotFound) {
		return unknown("the fork made no call")
	}
	if err != nil {
		return ViewCheck{}, err
	}
	if len(pc.View) == 0 {
		return unknown(fmt.Sprintf("the parent's call %d recorded no view", step))
	}
	pd, err := db.Decisions(ctx, parentID, step)
	if err != nil {
		return ViewCheck{}, err
	}
	fd, err := db.Decisions(ctx, forkID, step)
	if err != nil {
		return ViewCheck{}, err
	}
	forkRows, err := db.Rows(ctx, forkID)
	if err != nil {
		return ViewCheck{}, err
	}
	origin, marks := map[string]string{}, map[string]string{}
	for _, r := range forkRows {
		if r.Origin != "" {
			origin[r.ID] = r.Origin
		}
		if r.Edit != "" {
			marks[r.ID] = r.Edit
		}
	}
	parent := viewEntries(pc.View, pd, nil, nil)
	fork := viewEntries(fc.View, fd, origin, marks)
	fr, err := db.GetRun(ctx, forkID)
	if err != nil {
		return ViewCheck{}, err
	}
	var conf struct {
		Edit    string   `json:"edit"`
		Dropped []string `json:"edit_dropped_rows"`
	}
	_ = json.Unmarshal([]byte(fr.ConfigJSON), &conf)
	if conf.Edit == "" {
		return compareEntries(parent, fork), nil
	}
	return compareEdited(parent, fork, conf.Dropped), nil
}

// compareEdited compares the view of a run with a context edit. Same is
// false whenever the edit left a mark in the view; Where says whether the
// rows it did not touch match.
func compareEdited(parent, fork []viewEntry, dropped []string) ViewCheck {
	whole := compareEntries(parent, fork)
	gone := map[string]bool{}
	for _, id := range dropped {
		gone[id] = true
	}
	var p, f []viewEntry
	touched := false
	for _, e := range parent {
		if gone[e.row] {
			touched = true
			continue
		}
		p = append(p, e)
	}
	for _, e := range fork {
		switch {
		case strings.Contains(e.edit, ledger.EditInserted):
			touched = true
			continue
		case e.edit != "":
			// Changed by the edit: only its place in the order must match.
			touched = true
			e.state, e.text = "edited", "edited"
		}
		f = append(f, e)
	}
	for i := range p {
		for _, e := range fork {
			if e.row == p[i].row && e.edit != "" && !strings.Contains(e.edit, ledger.EditInserted) {
				p[i].state, p[i].text = "edited", "edited"
			}
		}
	}
	rest := compareEntries(p, f)
	no := false
	switch {
	case !*rest.Same:
		return ViewCheck{Same: &no, Where: WhereElsewhere,
			Difference: "differs outside the edit too: " + rest.Difference}
	case touched || !*whole.Same:
		d := whole.Difference
		if d == "" {
			d = "the edit changed rows' content"
		}
		return ViewCheck{Same: &no, Where: WhereEdits, Difference: "differs only where edited: " + d}
	}
	return whole
}

// viewEntries pairs view items with their decisions' replacement text, in
// parent row ids when origin is given. A fork row with no origin is marked
// as new.
func viewEntries(items []policy.ViewItem, ds []policy.Decision, origin, marks map[string]string) []viewEntry {
	text := map[string]string{}
	for _, d := range ds {
		text[d.RowID] = d.Text
	}
	out := make([]viewEntry, 0, len(items))
	for _, it := range items {
		e := viewEntry{row: it.RowID, state: it.State, edit: marks[it.RowID]}
		if it.State == ledger.StateMasked || it.State == ledger.StateSummary {
			e.text = text[it.RowID]
			if e.text == "" && it.State == ledger.StateMasked {
				e.text = policy.DefaultMaskText
			}
		}
		if origin != nil {
			if o, ok := origin[it.RowID]; ok {
				e.row = o
			} else if strings.Contains(e.edit, ledger.EditInserted) {
				e.row = "inserted row " + it.RowID
			} else {
				e.row = "new row " + it.RowID
			}
		}
		out = append(out, e)
	}
	return out
}

func compareEntries(parent, fork []viewEntry) ViewCheck {
	first := ""
	for i := 0; i < max(len(parent), len(fork)); i++ {
		switch {
		case i >= len(parent):
			first = fmt.Sprintf("the fork has an extra row %s", fork[i].row)
		case i >= len(fork):
			first = fmt.Sprintf("the fork lacks row %s", parent[i].row)
		case parent[i].row != fork[i].row:
			first = fmt.Sprintf("row %d is %s in the parent but %s in the fork", i+1, parent[i].row, fork[i].row)
		case parent[i].state != fork[i].state:
			first = fmt.Sprintf("row %s is %s in the parent but %s in the fork", parent[i].row, parent[i].state, fork[i].state)
		case parent[i].text != fork[i].text:
			first = fmt.Sprintf("row %s is %s in both but with different text", parent[i].row, parent[i].state)
		default:
			continue
		}
		break
	}
	same := first == ""
	c := ViewCheck{Same: &same}
	if !same {
		c.Difference = fmt.Sprintf("parent %s; fork %s; first difference: %s", stateCounts(parent), stateCounts(fork), first)
	}
	return c
}

// stateCounts renders "12 rows: 9 full, 3 masked".
func stateCounts(es []viewEntry) string {
	n := map[ledger.State]int{}
	for _, e := range es {
		n[e.state]++
	}
	var states []string
	for s := range n {
		states = append(states, string(s))
	}
	sort.Strings(states)
	parts := make([]string, len(states))
	for i, s := range states {
		parts[i] = fmt.Sprintf("%d %s", n[ledger.State(s)], s)
	}
	return fmt.Sprintf("%d rows: %s", len(es), strings.Join(parts, ", "))
}

// ParseViewCheck reads a run's recorded view check from its config_json;
// nil when the run has none (not a fork, or recorded before the check).
func ParseViewCheck(configJSON string) *ViewCheck {
	var raw map[string]any
	if err := json.Unmarshal([]byte(configJSON), &raw); err != nil {
		return nil
	}
	v, ok := raw[ConfigViewSame]
	if !ok {
		return nil
	}
	c := &ViewCheck{}
	if b, ok := v.(bool); ok {
		c.Same = &b
	}
	c.Difference, _ = raw[ConfigViewDifference].(string)
	c.Where, _ = raw[ConfigViewWhere].(string)
	return c
}
