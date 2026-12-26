package fork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// ToolCall is one tool call of an action.
type ToolCall struct {
	Name string `json:"name"`
	// Args is the call's input as compact JSON with object keys sorted, so
	// two calls with the same arguments in a different order compare equal.
	// Input that is not valid JSON is kept as recorded, trimmed.
	Args string `json:"args"`
}

// Action is what a run did at one model call: the tool calls of its reply,
// or, when there are none, the reply's text. Thinking is not part of it.
type Action struct {
	Step  int        `json:"step"`
	Tools []ToolCall `json:"tools,omitempty"`
	Text  string     `json:"text,omitempty"`
	// Missing means no reply is recorded for that call: it failed, or the
	// run has not got there yet.
	Missing bool `json:"missing,omitempty"`
	// Empty means a reply is recorded but has no text and no tool call
	// (for example only a thinking block).
	Empty bool `json:"empty,omitempty"`
}

// ActionAt returns the action in rows at step: the assistant rows recorded
// for that model call.
func ActionAt(rows []ledger.Row, step int) Action {
	a := Action{Step: step, Missing: true}
	var text []string
	for _, r := range rows {
		if r.Step != step || r.Role != llm.RoleAssistant {
			continue
		}
		a.Missing = false
		switch r.Kind {
		case ledger.KindToolUse:
			a.Tools = append(a.Tools, ToolCall{Name: r.Block.Name, Args: canonicalJSON(r.Block.Input)})
		case ledger.KindText:
			if t := strings.TrimSpace(r.Block.Text); t != "" {
				text = append(text, t)
			}
		}
	}
	a.Text = strings.Join(text, "\n")
	a.Empty = !a.Missing && len(a.Tools) == 0 && a.Text == ""
	return a
}

// Equal reports whether a and b are the same action: the same tool calls,
// by name and arguments, in the same order (tool-call ids are ignored, and
// text beside tool calls is not compared); or, with no tool calls, the same
// text after trimming. A missing action equals nothing.
func (a Action) Equal(b Action) bool {
	if a.Missing || b.Missing {
		return false
	}
	if len(a.Tools) > 0 || len(b.Tools) > 0 {
		return reflect.DeepEqual(a.Tools, b.Tools)
	}
	return a.Text == b.Text
}

// Summary renders the action on one line of at most maxChars characters
// (0 means no limit): "tool name {args}; ..." or the text.
func (a Action) Summary(maxChars int) string {
	var s string
	switch {
	case a.Missing:
		s = "(no reply recorded)"
	case a.Empty:
		s = "(no text and no tool call)"
	case len(a.Tools) > 0:
		parts := make([]string, len(a.Tools))
		for i, t := range a.Tools {
			parts[i] = t.Name + " " + t.Args
		}
		s = strings.Join(parts, "; ")
	default:
		s = "text: " + strings.Join(strings.Fields(a.Text), " ")
	}
	if r := []rune(s); maxChars > 0 && len(r) > maxChars {
		s = string(r[:maxChars]) + "..."
	}
	return s
}

func canonicalJSON(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return strings.TrimSpace(string(raw))
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return strings.TrimSpace(string(raw))
	}
	return strings.TrimSpace(buf.String())
}

// Source is the read access LoadGroup needs. *store.DB, including one opened
// read-only, implements it.
type Source interface {
	GetGroup(ctx context.Context, id string) (store.Group, error)
	GroupRuns(ctx context.Context, groupID string, taskChars int) ([]store.RunSummary, error)
	FindRun(ctx context.Context, id string) (store.Run, error)
	RowsAtStep(ctx context.Context, runID string, step int) ([]ledger.Row, error)
}

// RunView is one run of a group with its next action.
type RunView struct {
	Run store.RunSummary
	// Axes is the run's axes_json, decoded.
	Axes map[string]any
	// Action is what the run did at its first call (its fork step).
	Action Action
	// SameAsParent reports whether Action equals the parent's recorded
	// action at that call; nil when either is missing.
	SameAsParent *bool
	// View is the run's recorded view check (see ViewCheck); nil when the
	// run has none.
	View *ViewCheck
	// Prime is the run's recorded policy_prime note (see Outcome.Prime).
	Prime string
	// Edit is the run's context edit name (NoEdit for none, "" for runs
	// recorded before edits) and EditSummary what it did to the seed.
	Edit        string
	EditSummary string
}

// GroupView is a fork group ready to display.
type GroupView struct {
	Group store.Group
	// Parent is the run the group forked from; ParentFound is false when the
	// group names none or it is not in the database.
	Parent       store.Run
	ParentFound  bool
	ParentAction Action
	// AxisKeys is every key found in the runs' axes, AxisKeys order first,
	// then any others sorted. Varied is the subset whose values differ
	// between runs.
	AxisKeys []string
	Varied   []string
	Runs     []RunView
}

// LoadGroup reads a group, its runs oldest first, and each run's next action
// compared with the parent's. It returns store.ErrNotFound for an unknown
// group. This is a display of differences: nothing is scored or ranked.
func LoadGroup(ctx context.Context, src Source, groupID string) (GroupView, error) {
	g, err := src.GetGroup(ctx, groupID)
	if err != nil {
		return GroupView{}, err
	}
	gv := GroupView{Group: g}
	runs, err := src.GroupRuns(ctx, groupID, 200)
	if err != nil {
		return GroupView{}, err
	}
	parentActions := map[string]map[int]Action{} // parent id, step
	parentAction := func(id string, step int) (Action, error) {
		if a, ok := parentActions[id][step]; ok {
			return a, nil
		}
		rows, err := src.RowsAtStep(ctx, id, step)
		if err != nil {
			return Action{}, err
		}
		a := ActionAt(rows, step)
		if parentActions[id] == nil {
			parentActions[id] = map[int]Action{}
		}
		parentActions[id][step] = a
		return a, nil
	}
	if g.ParentRunID != "" {
		p, err := src.FindRun(ctx, g.ParentRunID)
		switch {
		case err == nil:
			gv.Parent, gv.ParentFound = p, true
			if gv.ParentAction, err = parentAction(p.ID, g.ForkStep); err != nil {
				return GroupView{}, err
			}
		case !errors.Is(err, store.ErrNotFound):
			return GroupView{}, err
		}
	}
	values := map[string]map[string]bool{} // key, JSON value
	for _, r := range runs {
		rv := RunView{Run: r, Axes: map[string]any{}}
		if err := json.Unmarshal([]byte(r.AxesJSON), &rv.Axes); err != nil {
			return GroupView{}, fmt.Errorf("fork: run %s axes: %w", r.ID, err)
		}
		step := r.ForkStep
		if step == 0 {
			step = 1
		}
		rows, err := src.RowsAtStep(ctx, r.ID, step)
		if err != nil {
			return GroupView{}, err
		}
		rv.Action = ActionAt(rows, step)
		rv.Edit, _ = rv.Axes[AxisEdit].(string)
		if full, err := src.FindRun(ctx, r.ID); err == nil {
			rv.View = ParseViewCheck(full.ConfigJSON)
			rv.Prime = ParsePrimeNote(full.ConfigJSON)
			rv.EditSummary = ParseEditSummary(full.ConfigJSON)
		} else if !errors.Is(err, store.ErrNotFound) {
			return GroupView{}, err
		}
		if r.ParentRunID != "" {
			pa, err := parentAction(r.ParentRunID, step)
			if err != nil {
				return GroupView{}, err
			}
			if !pa.Missing && !rv.Action.Missing {
				same := rv.Action.Equal(pa)
				rv.SameAsParent = &same
			}
		}
		for k, v := range rv.Axes {
			raw, _ := json.Marshal(v)
			if values[k] == nil {
				values[k] = map[string]bool{}
			}
			values[k][string(raw)] = true
		}
		gv.Runs = append(gv.Runs, rv)
	}
	known := map[string]bool{}
	for _, k := range AxisKeys {
		known[k] = true
		if values[k] != nil {
			gv.AxisKeys = append(gv.AxisKeys, k)
		}
	}
	var extra []string
	for k := range values {
		if !known[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	gv.AxisKeys = append(gv.AxisKeys, extra...)
	for _, k := range gv.AxisKeys {
		// A key is varied if runs disagree on it, or some runs lack it.
		missing := false
		for _, rv := range gv.Runs {
			if _, ok := rv.Axes[k]; !ok {
				missing = true
				break
			}
		}
		if len(values[k]) > 1 || missing {
			gv.Varied = append(gv.Varied, k)
		}
	}
	return gv, nil
}

// FormatAxis renders an axis value for a table cell.
func FormatAxis(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		if x == "" {
			return "-"
		}
		return x
	case bool:
		if x {
			return "yes"
		}
		return "no"
	case float64:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.4f", x), "0"), ".")
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}
