package board

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// ratioSamples is how many earlier calls of a model the starting ratio is
// taken from (their median).
const ratioSamples = 21

// runWindow works out a run's context: its window (the role's
// context_window, else the model's facts; 0 when unknown), the reply
// reserve, and the ratio of actual to estimated tokens to start from
// (the model's facts, else the median calibration of the model's recent
// calls in earlier runs, else 1). Calls in the run then calibrate it.
func (s *session) runWindow(ctx context.Context, rc RoleConfig, model, runID string) windowState {
	f, ok := s.r.Facts.Lookup(s.cfg.Endpoint, model)
	if !ok && rc.Model == "" {
		f, _ = s.r.Facts.Lookup(s.cfg.Endpoint, "")
	}
	w := windowState{window: rc.Window, most: s.r.MaxInput, reserve: rc.MaxTokens, ratio: 1, from: "none"}
	if w.window == 0 {
		w.window = ClampWindow(f.ContextWindow, s.r.Ceiling)
	}
	if w.reserve <= 0 {
		w.reserve = DefaultReplyReserve
	}
	if f.EstimateRatio > 0 {
		w.ratio, w.from = f.EstimateRatio, "model facts"
		return w
	}
	if model == "" {
		return w
	}
	cs, err := s.db.ModelCalibrations(ctx, model, runID, ratioSamples)
	if err != nil {
		return w
	}
	var ok2 []float64
	for _, c := range cs {
		if c >= MinFactsRatio && c <= MaxFactsRatio {
			ok2 = append(ok2, c)
		}
	}
	if len(ok2) > 0 {
		slices.Sort(ok2)
		w.ratio, w.from = ok2[len(ok2)/2], "earlier runs"
	}
	return w
}

// truncNotes collects suspected silent truncations for the planner's next
// wake.
type truncNotes struct {
	mu    sync.Mutex
	lines []string
	runs  map[string]bool // runs already noted: one line per run
}

// noteTruncation records a suspected truncation for the planner.
func (s *session) noteTruncation(a *Agent, data map[string]any) {
	who := a.Name
	if a.TaskID != "" {
		who += " (task " + a.TaskID + ")"
	}
	line := fmt.Sprintf("- %s: the model server reported %v input tokens after %v before, although more was sent; "+
		"it most likely cut the context to fit the model's window without saying so", who, data["reported_input"], data["reported_input_before"])
	s.trunc.mu.Lock()
	defer s.trunc.mu.Unlock()
	if s.trunc.runs == nil {
		s.trunc.runs = map[string]bool{}
	}
	if !s.trunc.runs[a.RunID] && len(s.trunc.lines) < 10 {
		s.trunc.runs[a.RunID] = true
		s.trunc.lines = append(s.trunc.lines, line)
	}
}

// truncationText is what the planner's wake says about truncations since
// the last wake; "" when none.
func (s *session) truncationText() string {
	s.trunc.mu.Lock()
	defer s.trunc.mu.Unlock()
	if len(s.trunc.lines) == 0 {
		return ""
	}
	out := "\n\nCONTEXT CUT BY THE MODEL SERVER (since your last wake):\n" + strings.Join(s.trunc.lines, "\n") +
		"\nThat agent worked with part of its context missing, so check its result. Smaller tasks, and tasks that say to search and read ranges, fit better.\n"
	s.trunc.lines = nil
	return out
}
