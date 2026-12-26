//go:build !linux

package scriptpolicy

// applyLimits does nothing outside Linux: there the worker is bounded only
// by the Go memory limit (soft) and the parent's wall-clock kill.
func applyLimits(Limits) error { return nil }
