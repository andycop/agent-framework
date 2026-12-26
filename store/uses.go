package store

// Which findings something rests on, as the agent that made it says: the
// findings a task builds on (the planner, when it adds it), those its worker
// relied on (when it completes it), and those a report or an answer rests on.
// nil is "not said", which an empty list is not.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

const (
	// MaxUses is how many findings one list may name.
	MaxUses = 200
	// MaxHeadline is the longest headline of a finding, in characters.
	MaxHeadline = 90
)

func usesJSON(ids []string) string {
	if ids == nil {
		return ""
	}
	b, _ := json.Marshal(ids)
	return string(b)
}

func usesOf(js string) []string {
	var ids []string
	if js != "" {
		json.Unmarshal([]byte(js), &ids)
	}
	return ids
}

// checkUses holds a list to findings the session has, each named once.
func checkUses(ctx context.Context, q querier, sessionID string, ids []string) error {
	if len(ids) > MaxUses {
		return fmt.Errorf("store: a list of findings may name at most %d, got %d", MaxUses, len(ids))
	}
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			return fmt.Errorf("store: finding %q is named twice", id)
		}
		var n int
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM findings WHERE session_id = ? AND id = ?`, sessionID, id), &n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: no finding %q in this session", ErrNotFound, id)
		}
	}
	return nil
}
