package policy

import (
	"context"
	"fmt"
)

// Window keeps the most recent rows that fit Budget.Target (less
// Budget.Overhead) and masks older ones. It needs no model: it is the cheap baseline for the reducing
// policies.
//
// When the full view exceeds the target it masks reducible rows (text and
// tool results outside the task and the latest turn, see shape.go) from the
// oldest on until the view fits, skipping any row whose placeholder would not
// be smaller. History only grows, so the masked prefix only grows from one
// request to the next. With no target it does nothing and says so; when the
// target cannot be met it masks all it may and says so.
type Window struct{}

func (Window) Name() string { return "window" }

func (Window) Decide(_ context.Context, req Request) ([]Decision, error) {
	if req.Budget.Target <= 0 {
		return noTarget("window", req.Rows), nil
	}
	target := rowTarget(req.Budget)
	l := newLayout(req.Rows)
	if l.total <= target {
		return nil, nil
	}
	ds, view := l.maskOldest(l.total, target, nil, windowReason(target))
	if view > target {
		ds = append(unreachable("window", req.Rows, req.Budget, view), ds...)
	}
	return ds, nil
}

func windowReason(target int) string {
	return fmt.Sprintf("window: older than the newest rows that fit the %d-token row target", target)
}
