package store

import (
	"context"
	"slices"
	"strings"
	"time"
)

// MaxServedModel bounds a recorded served-model name.
const MaxServedModel = 200

// SetServedModel records the model the provider said it served for a run
// (runs.served_model). Several different models are joined with ", ".
func (s *DB) SetServedModel(ctx context.Context, runID string, models []string) error {
	var keep []string
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m != "" && len(m) <= MaxServedModel && !slices.Contains(keep, m) {
			keep = append(keep, m)
		}
	}
	if len(keep) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET served_model = ? WHERE id = ?`, strings.Join(keep, ", "), runID)
	return err
}

// ServedModel returns the model recorded as served for a run ("" when
// unknown).
func (s *DB) ServedModel(ctx context.Context, runID string) (string, error) {
	var m string
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT served_model FROM runs WHERE id = ?`, runID), &m)
	return m, err
}

// maxRunSamples is how many calls of one run count towards its model's
// calibration for others: one run cannot be the whole sample.
const maxRunSamples = 3

// ModelCalibrations returns the most recent calibration factors (reported
// input tokens over the estimate) of calls by model in earlier runs, newest
// first, at most limit and at most maxRunSamples of any one run, leaving out
// the run except (the current one).
func (s *DB) ModelCalibrations(ctx context.Context, model, except string, limit int) ([]float64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT calibration FROM (
			SELECT k.calibration, r.started_at, k.step, row_number() OVER (PARTITION BY r.id ORDER BY k.step DESC) AS n
			FROM calls k JOIN runs r ON r.id = k.run_id
			WHERE r.model = ? AND r.id <> ? AND k.calibration IS NOT NULL)
		WHERE n <= ? ORDER BY started_at DESC, step DESC LIMIT ?`, model, except, maxRunSamples, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []float64
	for rows.Next() {
		var f float64
		if err := scan(ctx, rows, &f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Calibration samples of one model: the median of its most recent calls'
// calibration factors, how many there were, and the newest call's run and
// time.
type ModelRatio struct {
	Ratio float64
	Calls int
	Run   string
	At    time.Time
}

// ModelRatioOf summarises a model's recent calibrations: at most limit of
// its newest calls whose factor lies in [lo, hi]. ok is false when none.
func (s *DB) ModelRatioOf(ctx context.Context, model string, limit int, lo, hi float64) (ModelRatio, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT k.calibration, r.id, k.started_at FROM calls k JOIN runs r ON r.id = k.run_id
		WHERE r.model = ? AND k.calibration IS NOT NULL AND k.calibration BETWEEN ? AND ?
		ORDER BY k.started_at DESC, k.step DESC LIMIT ?`, model, lo, hi, limit)
	if err != nil {
		return ModelRatio{}, false, err
	}
	defer rows.Close()
	var out ModelRatio
	var fs []float64
	for rows.Next() {
		var f float64
		var run, at string
		if err := scan(ctx, rows, &f, &run, &at); err != nil {
			return ModelRatio{}, false, err
		}
		if len(fs) == 0 {
			out.Run, out.At = run, parseTS(at)
		}
		fs = append(fs, f)
	}
	if err := rows.Err(); err != nil || len(fs) == 0 {
		return ModelRatio{}, false, err
	}
	slices.Sort(fs)
	out.Ratio, out.Calls = fs[len(fs)/2], len(fs)
	return out, true, nil
}

// CalibratedModels returns the models with at least one calibrated call,
// newest first, at most limit.
func (s *DB) CalibratedModels(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.model FROM calls k JOIN runs r ON r.id = k.run_id
		WHERE k.calibration IS NOT NULL AND r.model <> '' GROUP BY r.model ORDER BY MAX(k.started_at) DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := scan(ctx, rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
