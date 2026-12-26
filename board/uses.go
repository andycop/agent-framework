package board

// The findings a task, a result, a report or an answer rests on, as the
// agent that makes it names them (store/uses.go).

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/andycop/agent-framework/store"
)

func usesProp(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

// findingIDs reads the ids an agent named: those of findings on the board, each
// once, without those of the task own, and the names that are of none. nil, not
// said, stays nil.
func (b *Board) findingIDs(ctx context.Context, names []string, own string) (ids, unknown []string, err error) {
	if names == nil {
		return nil, nil, nil
	}
	ids = []string{}
	if len(names) == 0 {
		return ids, nil, nil
	}
	st, err := b.DB.GetBoard(ctx, b.SessionID)
	if err != nil {
		return nil, nil, err
	}
	of := map[string]string{}
	for _, f := range st.Findings {
		of[f.ID] = f.TaskID
	}
	for _, name := range names {
		id, _ := normID("F", name)
		task, ok := of[id]
		switch {
		case !ok || len(ids) >= store.MaxUses:
			unknown = append(unknown, clipText(oneLine(name), 40))
		case !slices.Contains(ids, id) && (own == "" || task != own):
			ids = append(ids, id)
		}
	}
	return ids, unknown, nil
}

// notFindings tells an agent which of the ids it named were left out. What it
// did stands: a wrong id is no reason to lose a report, a result or an answer.
func notFindings(field string, unknown []string) string {
	if len(unknown) == 0 {
		return ""
	}
	return fmt.Sprintf(" Left out of %s, as they are not findings on the board: %s.", field, strings.Join(unknown[:min(len(unknown), 20)], ", "))
}
